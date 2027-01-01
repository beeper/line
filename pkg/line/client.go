package line

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"

	gen "github.com/beeper/line/pkg"
	"github.com/beeper/line/pkg/line/password"
	"github.com/beeper/line/pkg/thrift"
)

const (
	rpcClientTimeout       = 30 * time.Second
	obsMaxRetries          = 5
	albumPreviewChannelID  = "1341209850"
	albumPreviewTID        = "f482x482"
	OBSBaseURL             = "https://obs.line-apps.com"
	AvatarHTTPTimeout      = 20 * time.Second
	MaxAvatarDownloadBytes = 20 * 1024 * 1024
)

var (
	lineApplicationHeader = DefaultDevice.ApplicationHeader()
	obsRetryDelay         = 2 * time.Second

	ErrOBSObjectNotFound     = errors.New("LINE OBS object not found")
	ErrOBSEncodingIncomplete = errors.New("LINE OBS object encoding incomplete")
	ErrOBSObjectValidation   = errors.New("LINE OBS object validation failed")
	ErrOBSObjectTooLarge     = errors.New("LINE OBS object exceeds the size limit")
)

type Client struct {
	LoginAttempt      *LoginAttempt
	Device            DeviceProfile
	BaseURL           string
	HTTPClient        *http.Client
	OBSClient         *http.Client
	AccessToken       string
	OBSTokenCache     *OBSTokenCache
	OnNextAccessToken func(string)
	Log               *zerolog.Logger

	channelTokenMu    sync.Mutex
	channelTokenCache map[string]cachedChannelAccessToken
}

func (c *Client) logger(ctx context.Context) *zerolog.Logger {
	if c != nil && c.Log != nil && c.Log.GetLevel() != zerolog.Disabled {
		return c.Log
	}
	if ctx != nil {
		return zerolog.Ctx(ctx)
	}
	return zerolog.Ctx(context.Background())
}

type LoginAttempt struct {
	Runner  *gen.Runner
	Context context.Context
	cancel  context.CancelFunc
	QRNonce string
}

func (a *LoginAttempt) Close() {
	if a == nil {
		return
	}
	a.cancel()
	a.Runner.Close()
}

func (c *Client) requestContext() context.Context {
	if c.LoginAttempt != nil {
		return c.LoginAttempt.Context
	}
	return context.Background()
}

type OBSDownloadOptions struct {
	TID    string
	OBSPop string
}

type cachedChannelAccessToken struct {
	token     string
	expiresAt time.Time
}

func NewHTTPClient() *http.Client {
	return &http.Client{Timeout: rpcClientTimeout, Transport: http.DefaultTransport.(*http.Transport).Clone()}
}

func NewClient(token string) *Client {
	return &Client{
		Device:        DefaultDevice,
		HTTPClient:    NewHTTPClient(),
		OBSClient:     &http.Client{},
		AccessToken:   token,
		OBSTokenCache: &OBSTokenCache{},
	}
}

func (c *Client) obsHTTPClient() *http.Client {
	if c.OBSClient != nil {
		return c.OBSClient
	}
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{}
}

func (c *Client) Login(email, pass, certificate string) (*LoginResult, error) {
	return c.LoginContext(context.Background(), email, pass, certificate)
}

func (c *Client) LoginContext(ctx context.Context, email, pass, certificate string) (result *LoginResult, err error) {
	if c.LoginAttempt != nil {
		c.LoginAttempt.Close()
	}
	r, err := gen.NewRunner()
	if err != nil {
		return nil, err
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	attempt := &LoginAttempt{Runner: r, Context: attemptCtx, cancel: cancel}
	c.LoginAttempt = attempt
	defer func() {
		if ctx.Err() != nil {
			result = nil
			err = ctx.Err()
		}
		if result == nil {
			attempt.Close()
		} else {
			result.Attempt = attempt
		}
	}()

	rsaKey, err := c.GetRSAKeyInfo()
	if err != nil {
		return nil, fmt.Errorf("failed to get RSA key info: %w", err)
	}

	encryptedPass, err := password.EncryptPassword(email, pass, rsaKey.SessionKey, rsaKey.NValue, rsaKey.EValue)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt password: %w", err)
	}

	secretRes, err := attempt.Runner.GenerateE2EESecret()
	if err != nil {
		return nil, fmt.Errorf("failed to generate e2ee secret: %w", err)
	}

	noE2EE := false
	res, err := c.loginV2RPC(attemptCtx, 2, rsaKey.KeyName, encryptedPass, certificate, "", secretRes.Secret)
	if err != nil && isLoginNotSupported(err) {
		log.Printf("[LINE] E2EE login not supported, retrying without secret (LSOFF)")
		noE2EE = true
		rsaKey2, err2 := c.GetRSAKeyInfo()
		if err2 != nil {
			return nil, fmt.Errorf("failed to get RSA key info for LSOFF retry: %w", err2)
		}
		encryptedPass2, err2 := password.EncryptPassword(email, pass, rsaKey2.SessionKey, rsaKey2.NValue, rsaKey2.EValue)
		if err2 != nil {
			return nil, fmt.Errorf("failed to encrypt password for LSOFF retry: %w", err2)
		}
		res, err = c.loginV2RPC(attemptCtx, 0, rsaKey2.KeyName, encryptedPass2, "", "", "")
	}
	if err != nil {
		return nil, fmt.Errorf("login failed: %w", err)
	}

	if res.PinCode != "" {
		res.Pin = res.PinCode
	} else {
		res.Pin = secretRes.Pin
	}
	res.NoE2EE = noE2EE
	if noE2EE {
		attempt.Runner.Close()
	}

	if res.TokenV3IssueResult != nil && res.TokenV3IssueResult.AccessToken != "" {
		res.AuthToken = res.TokenV3IssueResult.AccessToken
		c.AccessToken = res.TokenV3IssueResult.AccessToken
	} else if res.AuthToken != "" {
		c.AccessToken = res.AuthToken
	}
	return res, nil
}

func isLoginNotSupported(err error) bool {
	talk, ok := parseTalkException(err)
	return ok && talk.Code == 89
}

func (c *Client) WaitForLogin(verifier string, noE2EE bool) (res *LoginResult, err error) {
	defer func() {
		if c.requestContext().Err() != nil {
			res = nil
			err = c.requestContext().Err()
		}
		if err != nil && c.LoginAttempt != nil {
			c.LoginAttempt.Close()
		}
		if res != nil {
			res.Attempt = c.LoginAttempt
			res.NoE2EE = noE2EE
		}
	}()

	if noE2EE {
		return c.waitForLoginJQ(verifier)
	}
	return c.waitForLoginLF1(verifier)
}

func (c *Client) waitForLoginJQ(verifier string) (*LoginResult, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, c.baseURL()+"/Q", nil)
	if err != nil {
		return nil, err
	}
	c.setLEGYHeaders(req, http.MethodGet, false)
	req.Header.Set("x-line-access", verifier)
	req.Header.Set("x-lst", "180000")

	pollClient := c.rpcHTTPClient(200 * time.Second)
	resp, err := pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read Q polling response: %w", err)
	}
	if resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusRequestTimeout {
		return nil, fmt.Errorf("%w: %w", newHTTPError(resp.StatusCode, "login Q polling expired (%d)", resp.StatusCode), ErrLoginVerificationExpired)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newHTTPError(resp.StatusCode, "login Q polling failed: HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 512)]))
	}

	var parsed struct {
		Result struct {
			Verifier  string `json:"verifier"`
			AuthPhase string `json:"authPhase"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		c.logger(c.requestContext()).Warn().
			Err(err).
			Strs("body_shape", shape.JSON(body, 3)).
			Msg("Failed to parse LINE Q login polling response")
		return nil, fmt.Errorf("failed to parse login Q polling response: %w", err)
	}
	if parsed.Result.AuthPhase != "QRCODE_VERIFIED" {
		AddSafeUpperEnumField(
			c.logger(c.requestContext()).Warn().Strs("body_shape", shape.JSON(body, 3)),
			"auth_phase", parsed.Result.AuthPhase, true, 24,
		).Msg("Unexpected authPhase in LINE Q login polling response")
		return nil, fmt.Errorf("login Q polling: unexpected authPhase %q", parsed.Result.AuthPhase)
	}
	if parsed.Result.Verifier == "" {
		return nil, errors.New("login Q polling returned an empty verifier")
	}

	res, err := c.LoginV2WithVerifier(parsed.Result.Verifier)
	if err != nil {
		return nil, fmt.Errorf("non-E2EE login finalization failed: %w", err)
	}
	res.NoE2EE = true
	return res, nil
}

func (c *Client) waitForLoginLF1(verifier string) (*LoginResult, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, c.baseURL()+"/LF1", nil)
	if err != nil {
		return nil, err
	}
	c.setLEGYHeaders(req, http.MethodGet, false)
	req.Header.Set("x-line-access", verifier)
	req.Header.Set("x-lst", "110000")

	pollClient := c.rpcHTTPClient(120 * time.Second)
	resp, err := pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read LF1 polling response: %w", err)
	}
	if resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusRequestTimeout {
		return nil, fmt.Errorf("%w: %w", newHTTPError(resp.StatusCode, "LF1 polling failed: API error %d", resp.StatusCode), ErrLoginVerificationExpired)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, loginPollingFailure(resp.StatusCode, body)
	}

	var parsed LoginPollingResult
	if err := json.Unmarshal(body, &parsed); err != nil {
		c.logger(c.requestContext()).Warn().
			Err(err).
			Strs("body_shape", shape.JSON(body, 3)).
			Msg("Failed to parse LINE LF1 polling response")
		return nil, fmt.Errorf("failed to parse LF1 polling response: %w", err)
	}

	meta := parsed.Result.Metadata
	if meta.EncryptedKeyChain != "" && meta.PublicKey != "" {
		confirmedVerifier, err := c.ConfirmE2EELogin(verifier, meta.PublicKey, meta.EncryptedKeyChain)
		if err != nil {
			return nil, fmt.Errorf("E2EE login confirmation failed: %w", err)
		}
		res, err := c.LoginV2WithVerifier(confirmedVerifier)
		if err != nil {
			return nil, fmt.Errorf("E2EE login finalization failed: %w", err)
		}
		res.EncryptedKeyChain = meta.EncryptedKeyChain
		res.E2EEPublicKey = meta.PublicKey
		res.E2EEVersion = meta.E2EEVersion
		res.E2EEKeyID = meta.KeyID
		return res, nil
	}

	if meta.AuthToken != "" || meta.Certificate != "" {
		return &LoginResult{
			AuthToken:   meta.AuthToken,
			Certificate: meta.Certificate,
		}, nil
	}

	res, err := c.LoginV2WithVerifier(verifier)
	if err != nil {
		return nil, fmt.Errorf("login finalization failed: %w", err)
	}
	return res, nil
}

func (c *Client) GetRSAKeyInfo() (*RSAKeyInfo, error) {
	reply, err := c.callThrift(
		c.requestContext(),
		RSAKeyPath,
		ProtocolCompact,
		"getRSAKeyInfo",
		[]thrift.Field{{ID: 2, Type: thrift.TypeI32, Value: int32(1)}},
		map[string]string{"x-line-access": ""},
		0,
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("getRSAKeyInfo returned empty result")
	}
	return &RSAKeyInfo{
		KeyName:    st.Str(1),
		NValue:     st.Str(2),
		EValue:     st.Str(3),
		SessionKey: st.Str(4),
	}, nil
}

// ConfirmE2EELogin completes the E2EE handshake after LF1 by hashing the encrypted key
// chain and posting it alongside the verifier.
func (c *Client) ConfirmE2EELogin(verifier, serverPublicKeyB64, encryptedKeyChainB64 string) (string, error) {
	if c.LoginAttempt == nil {
		return "", errors.New("missing E2EE login attempt")
	}
	hashB64, err := c.LoginAttempt.Runner.GenerateConfirmHash(serverPublicKeyB64, encryptedKeyChainB64)
	if err != nil {
		return "", fmt.Errorf("failed to derive confirm hash: %w", err)
	}
	hashBytes, err := base64.StdEncoding.DecodeString(hashB64)
	if err != nil {
		return "", fmt.Errorf("failed to decode confirm hash: %w", err)
	}

	reply, err := c.callAuth(
		c.requestContext(),
		"confirmE2EELogin",
		thrift.Field{ID: 1, Type: thrift.TypeString, Value: verifier},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: hashBytes},
	)
	if err != nil {
		return "", err
	}
	confirmed := reply.Str(0)
	if confirmed == "" {
		return "", errors.New("confirmE2EELogin returned an empty verifier")
	}
	return confirmed, nil
}

func (c *Client) UploadChatPicture(ctx context.Context, chatMid string, data []byte, contentType string) error {
	obsToken, err := c.AcquireEncryptedAccessToken()
	if err != nil {
		return fmt.Errorf("failed to acquire OBS token: %w", err)
	}

	fullURL := fmt.Sprintf("%s/r/talk/g/%s", OBSBaseURL, url.PathEscape(chatMid))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	obsParams := map[string]string{
		"ver":  "2.0",
		"name": "profile.jpg",
		"type": "image",
		"cat":  "original",
	}
	obsParamsJSON, _ := json.Marshal(obsParams)
	obsParamsB64 := base64.StdEncoding.EncodeToString(obsParamsJSON)

	dev := c.device()
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", dev.UserAgent())
	req.Header.Set("x-line-application", dev.ApplicationHeader())
	req.Header.Set("x-lal", "en_US")
	req.Header.Set("X-Obs-Params", obsParamsB64)
	req.Header.Set("x-line-access", obsToken)

	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return newHTTPError(resp.StatusCode, "uploadProfile failed (%d): %s", resp.StatusCode, string(respBody))
	}
	return nil
}

func IsOBSAvatarURL(rawURL string) bool {
	if rawURL == "" || strings.ContainsAny(rawURL, "\\\r\n\t ") {
		return false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || parsed.Path == "" || parsed.Path == "/" {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	obsBase, err := url.Parse(OBSBaseURL)
	if err != nil {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), obsBase.Hostname())
}

func ChatPictureOBSURL(chatMid string) (string, error) {
	if chatMid == "" {
		return "", errors.New("chat MID is required")
	}
	return fmt.Sprintf("%s/r/talk/g/%s", OBSBaseURL, url.PathEscape(chatMid)), nil
}

func (c *Client) DownloadOBSPictureURLWithToken(ctx context.Context, requestURL, obsToken string) ([]byte, error) {
	if !IsOBSAvatarURL(requestURL) {
		return nil, errPublicMediaPolicy
	}

	httpClient := *c.obsHTTPClient()
	if httpClient.Timeout == 0 || httpClient.Timeout > AvatarHTTPTimeout {
		httpClient.Timeout = AvatarHTTPTimeout
	}
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !IsOBSAvatarURL(req.URL.String()) {
			return errPublicMediaPolicy
		}
		return nil
	}

	req, err := c.newOBSDownloadRequest(ctx, requestURL, obsToken, "")
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxAvatarDownloadBytes+1))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("failed to read OBS response body: %w", readErr)
		}
		if int64(len(body)) > MaxAvatarDownloadBytes {
			return nil, ErrOBSObjectTooLarge
		}
		return body, nil
	}
	obsMiss := resp.Header.Get("X-Obs-Debug-Id") != ""
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("%w: %w", ErrOBSObjectNotFound, newHTTPError(resp.StatusCode, "chat picture OBS download failed (status=%d obs_miss=%t)", resp.StatusCode, obsMiss))
	}
	return nil, newHTTPError(resp.StatusCode, "chat picture OBS download failed (status=%d obs_miss=%t)", resp.StatusCode, obsMiss)
}

func (c *Client) RefreshAccessToken(refreshToken string) (*TokenV3IssueResult, error) {
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeString, Value: refreshToken},
	}
	reply, err := c.callThrift(
		c.requestContext(),
		TokenRefreshPath,
		ProtocolCompact,
		"refresh",
		[]thrift.Field{{ID: 1, Type: thrift.TypeStruct, Value: reqFields}},
		nil,
		0,
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		c.logger(c.requestContext()).Warn().
			Ints("reply_field_ids", reply.FieldIDs()).
			Msg("LINE token refresh returned empty result")
		return nil, errors.New("refresh response missing result")
	}
	res := &TokenV3IssueResult{
		AccessToken:             st.Str(1),
		DurationUntilRefreshSec: strconv.FormatInt(st.I64(2), 10),
		TokenIssueTimeEpochSec:  strconv.FormatInt(st.I64(4), 10),
		RefreshToken:            st.Str(5),
	}
	if rp := st.Struct(3); rp != nil {
		res.RefreshApiRetryPolicy = &RefreshApiRetryPolicy{
			InitialDelayInMillis: strconv.FormatInt(rp.I64(1), 10),
			MaxDelayInMillis:     strconv.FormatInt(rp.I64(2), 10),
			Multiplier:           rp.F64(3),
			JitterRate:           rp.F64(4),
		}
	}
	if res.AccessToken == "" {
		c.logger(c.requestContext()).Warn().
			Ints("result_field_ids", st.FieldIDs()).
			Msg("LINE token refresh response missing access token")
		return nil, errors.New("refresh response missing access token")
	}
	c.AccessToken = res.AccessToken
	return res, nil
}

// obsTypeFromSID maps the OBS SID to the correct "type" field in X-Obs-Params.
// Encrypted endpoints (emi/emv/emf/ema) expect "file" since the data is opaque binary.
// The plain "m" endpoint defaults to "image" — use UploadOBSPlain for other types.
func obsTypeFromSID(sid string) string {
	if sid == "m" {
		return "image"
	}
	return "file"
}

// UploadOBSPlain uploads plain (non-E2EE) media to a specific OID via the "m" endpoint.
// obsType should be "image", "video", "audio", or "file".
func (c *Client) UploadOBSPlain(data []byte, oid string, obsType string) error {
	obsToken, err := c.AcquireEncryptedAccessToken()
	if err != nil {
		return fmt.Errorf("failed to acquire OBS token: %w", err)
	}

	reqURL := fmt.Sprintf("%s/r/talk/m/%s", OBSBaseURL, oid)
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPost, reqURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to create OBS request: %w", err)
	}

	obsParams := map[string]string{
		"ver":  "2.0",
		"name": fmt.Sprintf("%d", time.Now().UnixMilli()),
		"type": obsType,
	}
	obsParamsJSON, _ := json.Marshal(obsParams)
	obsParamsB64 := base64.StdEncoding.EncodeToString(obsParamsJSON)

	dev := c.device()
	req.Header.Set("User-Agent", dev.UserAgent())
	req.Header.Set("x-line-application", dev.ApplicationHeader())
	req.Header.Set("x-lal", "en_US")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Obs-Params", obsParamsB64)
	req.Header.Set("x-line-access", obsToken)

	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("OBS upload request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return newHTTPError(resp.StatusCode, "OBS upload failed (%d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// UploadOBS uploads media to LINE's Object Storage and returns the Object ID (OID).
func (c *Client) UploadOBS(data []byte) (string, error) {
	return c.UploadOBSWithSID(data, "emi")
}

// UploadOBSWithSID uploads E2EE media to OBS (SID: emi, emv, ema, emf).
func (c *Client) UploadOBSWithSID(data []byte, sid string) (string, error) {
	obsToken, err := c.AcquireEncryptedAccessToken()
	if err != nil {
		return "", fmt.Errorf("failed to acquire OBS token: %w", err)
	}

	reqIDBytes := make([]byte, 16)
	if _, err := rand.Read(reqIDBytes); err != nil {
		return "", fmt.Errorf("failed to generate reqID: %w", err)
	}
	reqID := fmt.Sprintf("%x-%x-%x-%x-%x", reqIDBytes[0:4], reqIDBytes[4:6], reqIDBytes[6:8], reqIDBytes[8:10], reqIDBytes[10:])

	reqURL := fmt.Sprintf("%s/r/talk/%s/reqid-%s", OBSBaseURL, sid, reqID)
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPost, reqURL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("failed to create OBS request: %w", err)
	}

	obsParams := map[string]string{
		"ver":  "2.0",
		"name": fmt.Sprintf("%d", time.Now().UnixMilli()),
		"type": obsTypeFromSID(sid),
	}
	obsParamsJSON, _ := json.Marshal(obsParams)
	obsParamsB64 := base64.StdEncoding.EncodeToString(obsParamsJSON)

	dev := c.device()
	req.Header.Set("User-Agent", dev.UserAgent())
	req.Header.Set("x-line-application", dev.ApplicationHeader())
	req.Header.Set("x-lal", "en_US")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Obs-Params", obsParamsB64)
	req.Header.Set("x-line-access", obsToken)

	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("OBS upload request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", newHTTPError(resp.StatusCode, "OBS upload failed (%d): %s", resp.StatusCode, string(body))
	}

	oid := resp.Header.Get("x-obs-oid")
	if oid == "" {
		return "", fmt.Errorf("OBS upload succeeded but no x-obs-oid header returned (headers=%s)", strings.Join(shape.Keys(resp.Header), ","))
	}
	return oid, nil
}

// UploadOBSWithOID uploads data to a specific OID (used for preview/thumbnail uploads).
func (c *Client) UploadOBSWithOID(data []byte, oid string) error {
	return c.UploadOBSWithOIDAndSID(data, oid, "emi")
}

// UploadOBSWithOIDAndSID uploads data to a specific OID with a specific SID.
func (c *Client) UploadOBSWithOIDAndSID(data []byte, oid string, sid string) error {
	obsToken, err := c.AcquireEncryptedAccessToken()
	if err != nil {
		return fmt.Errorf("failed to acquire OBS token: %w", err)
	}

	reqURL := fmt.Sprintf("%s/r/talk/%s/%s", OBSBaseURL, sid, oid)
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPost, reqURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to create OBS request: %w", err)
	}

	obsParams := map[string]string{
		"ver":  "2.0",
		"name": fmt.Sprintf("%d", time.Now().UnixMilli()),
		"type": obsTypeFromSID(sid),
	}
	obsParamsJSON, _ := json.Marshal(obsParams)
	obsParamsB64 := base64.StdEncoding.EncodeToString(obsParamsJSON)

	dev := c.device()
	req.Header.Set("User-Agent", dev.UserAgent())
	req.Header.Set("x-line-application", dev.ApplicationHeader())
	req.Header.Set("x-lal", "en_US")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Obs-Params", obsParamsB64)
	req.Header.Set("x-line-access", obsToken)

	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("OBS upload request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return newHTTPError(resp.StatusCode, "OBS upload failed (%d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// DownloadOBS retrieves media from LINE's Object Storage using the OID.
func (c *Client) DownloadOBS(ctx context.Context, oid string, messageID string) ([]byte, error) {
	return c.DownloadOBSWithSID(ctx, oid, messageID, "emi")
}

func (c *Client) DownloadOBSWithOptions(ctx context.Context, oid string, messageID string, opts OBSDownloadOptions) ([]byte, error) {
	return c.DownloadOBSWithSIDOptions(ctx, oid, messageID, "emi", opts)
}

func (c *Client) DownloadOBSWithSID(ctx context.Context, oid string, messageID string, sid string) ([]byte, error) {
	return c.DownloadOBSWithSIDOptions(ctx, oid, messageID, sid, OBSDownloadOptions{})
}

func (c *Client) DownloadOBSWithSIDOptions(ctx context.Context, oid string, messageID string, sid string, opts OBSDownloadOptions) ([]byte, error) {
	return c.downloadOBSWithServiceAndSIDOptions(ctx, "talk", sid, oid, messageID, opts)
}

// DownloadOBSPublicResource downloads a public resource referenced by message content metadata.
func (c *Client) DownloadOBSPublicResource(ctx context.Context, resource string) ([]byte, error) {
	parsed, err := url.Parse(resource)
	if err != nil {
		innerErr := UnwrapURLError(err)
		c.logger(ctx).Warn().
			Err(innerErr).
			Str("url_shape", shape.URL(resource)).
			Msg("Failed to parse LINE public OBS resource URL")
		return nil, fmt.Errorf("failed to parse public OBS resource: %w", innerErr)
	}
	target := OBSBaseURL + resource
	httpClient := c.obsHTTPClient()
	if parsed.IsAbs() {
		target = resource
		httpClient = c.publicMediaHTTPClient()
	} else if parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") {
		c.logger(ctx).Warn().
			Str("url_shape", shape.URL(resource)).
			Msg("Rejected LINE public OBS resource URL")
		return nil, errPublicMediaPolicy
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create public OBS resource request: %w", err)
	}
	req.Header.Set("User-Agent", c.device().UserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("public OBS resource request failed: %w", err)
	}
	reader := io.Reader(resp.Body)
	if parsed.IsAbs() {
		reader = io.LimitReader(resp.Body, publicMediaMaxBytes+1)
	}
	body, readErr := io.ReadAll(reader)
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("failed to read public OBS resource response: %w", readErr)
	}
	if int64(len(body)) > publicMediaMaxBytes {
		return nil, ErrOBSObjectTooLarge
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusAccepted:
		return nil, ErrOBSEncodingIncomplete
	case http.StatusNotFound:
		return nil, ErrOBSObjectNotFound
	default:
		return nil, newHTTPError(resp.StatusCode, "public OBS resource download failed (%d): %s", resp.StatusCode, string(body[:min(len(body), 512)]))
	}
}

// DownloadOBSResource retrieves a non-talk resource using the service, SID, and OID supplied by LINE metadata.
func (c *Client) DownloadOBSResource(ctx context.Context, service, sid, oid, messageID string) ([]byte, error) {
	return c.downloadOBSWithServiceAndSIDOptions(ctx, service, sid, oid, messageID, OBSDownloadOptions{})
}

// DownloadAlbumPreview retrieves the thumbnail referenced by an album post notification.
func (c *Client) DownloadAlbumPreview(ctx context.Context, sid, oid, chatID, albumID string) ([]byte, error) {
	if sid == "" || oid == "" || chatID == "" {
		return nil, errors.New("album preview SID, OID and chat ID are required")
	}
	channelToken, err := c.AcquireChannelAccessToken(albumPreviewChannelID)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire album preview channel token: %w", err)
	}

	requestURL := fmt.Sprintf(
		"%s/r/album/%s/%s/%s",
		OBSBaseURL,
		url.PathEscape(sid),
		url.PathEscape(oid),
		albumPreviewTID,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create album preview request: %w", err)
	}
	req.Header.Set("User-Agent", c.device().UserAgent())
	req.Header.Set("X-Line-ChannelToken", channelToken)
	req.Header.Set("X-Line-Mid", chatID)
	if albumID != "" {
		req.Header.Set("X-Line-Album", albumID)
	}
	if c.AccessToken != "" {
		req.Header.Set("X-Line-Access", c.AccessToken)
	}

	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("OBS download request failed: %w", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("failed to read OBS response body: %w", readErr)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusAccepted:
		return nil, ErrOBSEncodingIncomplete
	case http.StatusNotFound:
		return nil, ErrOBSObjectNotFound
	default:
		return nil, newHTTPError(resp.StatusCode, "OBS download failed (%d): %s", resp.StatusCode, string(body))
	}
}

func (c *Client) downloadOBSWithServiceAndSIDOptions(ctx context.Context, service, sid, oid, messageID string, opts OBSDownloadOptions) ([]byte, error) {
	if service == "" || sid == "" || oid == "" {
		return nil, errors.New("OBS service, SID, and OID are required")
	}

	obsURL := fmt.Sprintf(
		"%s/r/%s/%s/%s",
		OBSBaseURL,
		url.PathEscape(service),
		url.PathEscape(sid),
		url.PathEscape(oid),
	)
	objectInfoURL := obsURL
	if opts.TID != "" {
		obsURL += "/" + url.PathEscape(opts.TID)
	}
	if opts.OBSPop != "" {
		query := "?p=" + url.QueryEscape(opts.OBSPop)
		objectInfoURL += query
		obsURL += query
	}

	obsToken, err := c.AcquireEncryptedAccessToken()
	if err != nil {
		return nil, fmt.Errorf("failed to acquire encrypted access token: %w", err)
	}

	for attempt := 0; attempt <= obsMaxRetries; attempt++ {
		err = c.checkOBSObjectReady(ctx, objectInfoURL, obsToken, messageID)
		if err == nil {
			var data []byte
			data, err = c.downloadOBSObject(ctx, obsURL, obsToken, messageID)
			if opts.TID == "original" && HTTPStatusCode(err) == http.StatusNotFound {
				zerolog.Ctx(ctx).Debug().Msg("Original OBS variant is missing, falling back to the default variant")
				data, err = c.downloadOBSObject(ctx, objectInfoURL, obsToken, messageID)
			}
			if err == nil {
				return data, nil
			}
		}
		if !errors.Is(err, ErrOBSEncodingIncomplete) {
			return nil, err
		}
		if attempt >= obsMaxRetries {
			return nil, fmt.Errorf("%w after %d retries", ErrOBSEncodingIncomplete, obsMaxRetries)
		}
		if err = waitForOBSRetry(ctx); err != nil {
			return nil, err
		}
	}

	return nil, fmt.Errorf("%w after %d retries", ErrOBSEncodingIncomplete, obsMaxRetries)
}

type obsObjectInfo struct {
	Status       string `json:"status"`
	EncodeStatus string `json:"encodeStatus"`
}

func (c *Client) checkOBSObjectReady(ctx context.Context, obsURL, obsToken, messageID string) error {
	parsedURL, err := url.Parse(obsURL)
	if err != nil {
		return fmt.Errorf("failed to parse OBS object URL: %w", err)
	}
	parsedURL.Path = strings.TrimSuffix(parsedURL.Path, "/") + "/object_info.obs"

	req, err := c.newOBSDownloadRequest(ctx, parsedURL.String(), obsToken, messageID)
	if err != nil {
		return fmt.Errorf("failed to create OBS object info request: %w", err)
	}
	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("OBS object info request failed: %w", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("failed to read OBS object info response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return newHTTPError(resp.StatusCode, "OBS object info failed (%d): %s", resp.StatusCode, string(body))
	}

	var info obsObjectInfo
	if err = json.Unmarshal(body, &info); err != nil {
		c.logger(ctx).Warn().
			Err(err).
			Strs("body_shape", shape.JSON(body, 2)).
			Msg("Failed to parse LINE OBS object info")
		return fmt.Errorf("%w: invalid response: %v", ErrOBSObjectValidation, err)
	}
	switch info.Status {
	case "notexist":
		return ErrOBSObjectNotFound
	case "exist":
		if info.EncodeStatus == "ing" {
			return ErrOBSEncodingIncomplete
		}
		return nil
	default:
		evt := c.logger(ctx).Warn().Strs("body_shape", shape.JSON(body, 2))
		if isSafeLowerEnum(info.Status, 16) {
			evt = evt.Str("obs_status", info.Status)
		} else if info.Status != "" {
			evt = evt.Int("obs_status_len", len(info.Status))
		}
		evt.Msg("Unexpected LINE OBS object info status")
		return fmt.Errorf("%w: unexpected status %q", ErrOBSObjectValidation, info.Status)
	}
}

func (c *Client) downloadOBSObject(ctx context.Context, obsURL, obsToken, messageID string) ([]byte, error) {
	req, err := c.newOBSDownloadRequest(ctx, obsURL, obsToken, messageID)
	if err != nil {
		return nil, fmt.Errorf("failed to create OBS download request: %w", err)
	}
	resp, err := c.obsHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("OBS download request failed: %w", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("failed to read OBS response body: %w", readErr)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusAccepted:
		return nil, ErrOBSEncodingIncomplete
	default:
		return nil, newHTTPError(resp.StatusCode, "OBS download failed (%d): %s", resp.StatusCode, string(body))
	}
}

func (c *Client) newOBSDownloadRequest(ctx context.Context, requestURL, obsToken, messageID string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	dev := c.device()
	req.Header.Set("User-Agent", dev.UserAgent())
	req.Header.Set("x-line-application", dev.ApplicationHeader())
	if obsToken != "" {
		req.Header.Set("x-line-access", obsToken)
	}
	if messageID != "" {
		req.Header.Set("x-talk-meta", c.constructTalkMeta(messageID))
	}
	return req, nil
}

func waitForOBSRetry(ctx context.Context) error {
	if obsRetryDelay <= 0 {
		return nil
	}
	timer := time.NewTimer(obsRetryDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// constructTalkMeta builds x-talk-meta: base64(json({"message": base64(thrift_message)})).
func (c *Client) constructTalkMeta(messageID string) string {
	var buf bytes.Buffer
	buf.WriteByte(0x0B)
	binary.Write(&buf, binary.BigEndian, uint16(4))
	binary.Write(&buf, binary.BigEndian, uint32(len(messageID)))
	buf.WriteString(messageID)
	buf.WriteByte(0x0F)
	binary.Write(&buf, binary.BigEndian, uint16(27))
	buf.WriteByte(0x0C)
	binary.Write(&buf, binary.BigEndian, uint32(0))
	buf.WriteByte(0x00)

	thriftB64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	metaJSON := map[string]string{"message": thriftB64}
	metaBytes, _ := json.Marshal(metaJSON)
	return base64.StdEncoding.EncodeToString(metaBytes)
}

func (c *Client) GetPageInfo(targetURL string) (*PageInfoResult, error) {
	apiURL := "https://legy-jp.line-apps.com/sc/api/v2/pageinfo/get"
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}

	dev := c.device()
	q := req.URL.Query()
	q.Add("url", targetURL)
	q.Add("caller", dev.PageInfoApp)
	req.URL.RawQuery = q.Encode()

	req.Header.Set("User-Agent", dev.UserAgent())
	if c.AccessToken != "" {
		req.Header.Set("x-line-access", c.AccessToken)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, newHTTPError(resp.StatusCode, "pageinfo request failed: %d", resp.StatusCode)
	}

	var wrapper PageInfoResponse
	if err := json.NewDecoder(resp.Body).Decode(&wrapper); err != nil {
		return nil, err
	}
	if wrapper.Code != 0 {
		return nil, fmt.Errorf("pageinfo API error: %s", wrapper.Message)
	}
	return &wrapper.Result, nil
}
