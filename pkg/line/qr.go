package line

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/util/shape"

	gen "github.com/beeper/line/pkg"
	"github.com/beeper/line/pkg/thrift"
)

type QRCodeResponse struct {
	CallbackURL                string `json:"callbackUrl"`
	LongPollingMaxCount        int    `json:"longPollingMaxCount"`
	LongPollingIntervalSeconds int    `json:"longPollingIntervalSec"`
	Nonce                      string `json:"nonce,omitempty"`
}

func (c *Client) StartQRLogin(ctx context.Context) (session string, qr *QRCodeResponse, err error) {
	if c.LoginAttempt != nil {
		c.LoginAttempt.Close()
	}
	if err = ctx.Err(); err != nil {
		return
	}
	runner, err := gen.NewRunner()
	if err != nil {
		return "", nil, err
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	attempt := &LoginAttempt{Runner: runner, Context: attemptCtx, cancel: cancel}
	c.LoginAttempt = attempt
	context.AfterFunc(attemptCtx, runner.Close)
	defer func() {
		if attemptCtx.Err() != nil {
			err = attemptCtx.Err()
		}
		if err != nil {
			attempt.Close()
			session, qr = "", nil
		}
	}()

	secret, err := runner.GenerateE2EESecret()
	if err != nil {
		return "", nil, err
	}

	sessReply, err := c.callQR(attemptCtx, "createSession", "", 0)
	if err != nil {
		return
	}
	sessStruct := sessReply.Struct(0)
	session = sessStruct.Str(1)
	if session == "" {
		return "", nil, errors.New("QR login returned an empty session")
	}

	qrReply, err := c.callQR(attemptCtx, "createQrCodeForSecure", "", 0, thrift.Field{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: session},
		},
	})
	if err != nil {
		return
	}
	qrStruct := qrReply.Struct(0)
	if qrStruct == nil {
		return "", nil, errors.New("QR login returned empty QR code response")
	}
	qr = &QRCodeResponse{
		CallbackURL:                qrStruct.Str(1),
		LongPollingMaxCount:        int(qrStruct.I32(2)),
		LongPollingIntervalSeconds: int(qrStruct.I32(3)),
		Nonce:                      qrStruct.Str(4),
	}
	if qr.LongPollingMaxCount <= 0 {
		qr.LongPollingMaxCount = 12
	}
	if qr.LongPollingIntervalSeconds <= 0 {
		qr.LongPollingIntervalSeconds = 30
	}
	attempt.QRNonce = qr.Nonce

	callback, parseErr := url.Parse(qr.CallbackURL)
	if parseErr != nil || callback.Scheme == "" || (callback.Host == "" && callback.Path == "") {
		c.logger(ctx).Warn().
			Str("callback_url_shape", shape.URL(qr.CallbackURL)).
			Msg("QR login returned an invalid callback URL")
		return "", nil, errors.New("QR login returned an invalid callback URL")
	}
	publicKey, err := hex.DecodeString(secret.PublicKeyHex)
	if err != nil || len(publicKey) != 32 {
		return "", nil, errors.New("QR login generated an invalid public key")
	}
	query := callback.Query()
	query.Set("secret", base64.StdEncoding.EncodeToString(publicKey))
	query.Set("e2eeVersion", "1")
	callback.RawQuery = query.Encode()
	qr.CallbackURL = callback.String()
	return
}

func (c *Client) CheckQRCodeVerifiedContext(ctx context.Context, session string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	_, err := c.callQR(ctx, "checkQrCodeVerified", session, timeout, thrift.Field{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: session},
		},
	})
	return err
}

func (c *Client) VerifyQRCertificate(ctx context.Context, session, certificate string) (bool, error) {
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeString, Value: session},
	}
	if certificate != "" {
		reqFields = append(reqFields, thrift.Field{ID: 2, Type: thrift.TypeString, Value: certificate})
	}
	_, err := c.callQR(ctx, "verifyCertificate", "", 0, thrift.Field{
		ID:    1,
		Type:  thrift.TypeStruct,
		Value: reqFields,
	})
	var response *QRError
	if errors.As(err, &response) && response.HTTPStatus == http.StatusBadRequest {
		return false, nil
	}
	return err == nil, err
}

type QRError struct {
	Method        string `json:"-"`
	HTTPStatus    int    `json:"-"`
	Code          int    `json:"-"`
	StatusCode    int    `json:"statusCode"`
	Name          string `json:"name"`
	ExceptionCode int    `json:"code"`
	Reason        string `json:"reason"`
	AlertMessage  string `json:"alertMessage"`
	poll          bool
}

func (e *QRError) Error() string {
	msg := fmt.Sprintf("QR %s failed: HTTP %d, code %d, status %d", e.Method, e.HTTPStatus, e.Code, e.StatusCode)
	if e.Name != "" || e.ExceptionCode != 0 {
		msg += fmt.Sprintf(", %s code %d", cmp.Or(e.Name, "exception"), e.ExceptionCode)
	}
	if e.Reason != "" {
		msg += ", reason " + strconv.Quote(e.Reason)
	}
	if e.AlertMessage != "" {
		msg += ", alert " + strconv.Quote(e.AlertMessage)
	}
	return msg
}

func IsQRLoginPollExpired(err error) bool {
	var response *QRError
	if errors.As(err, &response) {
		if response.Code == 10052 && (response.StatusCode == http.StatusGone || response.StatusCode == http.StatusRequestTimeout) {
			return true
		}
		if response.poll && response.ExceptionCode == 100 {
			return true
		}
	}
	return false
}

func IsQRLoginPollRejected(err error) bool {
	var response *QRError
	return errors.As(err, &response) && response.poll && response.Code == 10051
}

func (c *Client) CreatePinCode(ctx context.Context, session string) (string, error) {
	reply, err := c.callQR(ctx, "createPinCode", "", 0, thrift.Field{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: session},
		},
	})
	if err != nil {
		return "", err
	}
	pin := reply.Struct(0).Str(1)
	if pin == "" {
		return "", errors.New("QR login returned an empty PIN")
	}
	return pin, nil
}

func (c *Client) CheckPinCodeVerifiedContext(ctx context.Context, session string) error {
	_, err := c.callQR(ctx, "checkPinCodeVerified", session, 110*time.Second, thrift.Field{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: session},
		},
	})
	return err
}

func (c *Client) QRCodeLoginV2(ctx context.Context, session string) (*LoginResult, error) {
	if c.LoginAttempt == nil {
		return nil, errors.New("QR login has not started")
	}
	dev := c.device()
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeString, Value: session},
		{ID: 2, Type: thrift.TypeString, Value: dev.SystemName},
		{ID: 3, Type: thrift.TypeString, Value: dev.ModelName},
		{ID: 4, Type: thrift.TypeBool, Value: true},
	}
	method := "qrCodeLoginV2"
	if c.LoginAttempt.QRNonce != "" {
		method = "qrCodeLoginV2ForSecure"
		reqFields = append(reqFields, thrift.Field{ID: 5, Type: thrift.TypeString, Value: c.LoginAttempt.QRNonce})
	}
	reply, err := c.callQR(ctx, method, "", 0, thrift.Field{
		ID:    1,
		Type:  thrift.TypeStruct,
		Value: reqFields,
	})
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("QR login returned empty response")
	}

	res := &LoginResult{
		Attempt:     c.LoginAttempt,
		Certificate: st.Str(1),
		AuthToken:   st.Str(2),
		Mid:         st.Str(4),
	}
	if ts := st.I64(9); ts != 0 {
		res.LastPrimaryBindTime = strconv.FormatInt(ts, 10)
	} else if ts := st.I64(5); ts != 0 {
		res.LastPrimaryBindTime = strconv.FormatInt(ts, 10)
	}
	if v3 := st.Struct(3); v3 != nil {
		res.TokenV3IssueResult = decodeTokenV3IssueResult(v3)
		if res.TokenV3IssueResult.AccessToken != "" {
			res.AuthToken = res.TokenV3IssueResult.AccessToken
		}
	}
	meta10, meta6 := st.StringMap(10), st.StringMap(6)
	applyQRE2EEMeta(res, meta10)
	applyQRE2EEMeta(res, meta6)
	if res.EncryptedKeyChain == "" || res.E2EEPublicKey == "" {
		hasUnexpectedField := false
		for fid := range st {
			switch fid {
			case 1, 2, 3, 4, 5, 6, 9, 10:
			default:
				hasUnexpectedField = true
			}
		}
		if len(meta10) > 0 || len(meta6) > 0 || hasUnexpectedField {
			evt := c.logger(ctx).Warn().
				Ints("reply_field_ids", st.FieldIDs()).
				Strs("meta10_keys", shape.Keys(meta10)).
				Strs("meta6_keys", shape.Keys(meta6))
			if raw := cmp.Or(meta10["e2eeInfo"], meta6["e2eeInfo"]); raw != "" {
				evt = evt.Strs("e2ee_info_shape", shape.JSON([]byte(raw), 2))
			}
			evt.Msg("QR login E2EE metadata missing keychain or public key")
		}
	}
	if res.AuthToken == "" {
		return nil, errors.New("QR login returned no access token")
	}
	c.AccessToken = res.AuthToken
	return res, nil
}

func extractQRMetaScalar(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return strings.TrimSpace(x.String())
	default:
		return ""
	}
}

func applyQRE2EEMeta(res *LoginResult, meta map[string]string) {
	if len(meta) == 0 {
		return
	}
	if res.EncryptedKeyChain == "" {
		res.EncryptedKeyChain = meta["encryptedKeyChain"]
	}
	if res.E2EEPublicKey == "" {
		res.E2EEPublicKey = meta["publicKey"]
	}
	if res.E2EEVersion == "" {
		res.E2EEVersion = strings.TrimSpace(meta["e2eeVersion"])
	}
	if res.E2EEKeyID == "" {
		res.E2EEKeyID = strings.TrimSpace(meta["keyId"])
	}
	if raw := meta["e2eeInfo"]; raw != "" && (res.EncryptedKeyChain == "" || res.E2EEPublicKey == "" || res.E2EEKeyID == "" || res.E2EEVersion == "") {
		var nested map[string]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&nested) == nil && errors.Is(dec.Decode(&struct{}{}), io.EOF) {
			if s, ok := nested["encryptedKeyChain"].(string); ok && res.EncryptedKeyChain == "" {
				res.EncryptedKeyChain = s
			}
			if s, ok := nested["publicKey"].(string); ok && res.E2EEPublicKey == "" {
				res.E2EEPublicKey = s
			}
			if res.E2EEVersion == "" {
				res.E2EEVersion = extractQRMetaScalar(nested["e2eeVersion"])
			}
			if res.E2EEKeyID == "" {
				res.E2EEKeyID = extractQRMetaScalar(nested["keyId"])
			}
		}
	}
}

func (c *Client) callQR(ctx context.Context, method, session string, pollTimeout time.Duration, fields ...thrift.Field) (thrift.Struct, error) {
	if c.LoginAttempt == nil {
		return nil, errors.New("QR login has not started")
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.LoginAttempt.Context, cancel)
	defer stop()
	defer cancel()
	if err := c.LoginAttempt.Context.Err(); err != nil {
		return nil, err
	}

	path := QRLoginPath
	extra := map[string]string{"x-line-access": ""}
	var timeout time.Duration
	if pollTimeout > 0 {
		path = QRLoginPollPath
		extra["x-line-access"] = session
		extra["x-lst"] = strconv.FormatInt(pollTimeout.Milliseconds(), 10)
		timeout = pollTimeout + 10*time.Second
	}

	reply, err := c.callThrift(ctx, path, ProtocolCompact, method, fields, extra, timeout)
	if err != nil {
		if status := HTTPStatusCode(err); pollTimeout > 0 && (status == http.StatusGone || status == http.StatusRequestTimeout) {
			return nil, &QRError{
				Method:     method,
				HTTPStatus: status,
				Code:       10052,
				StatusCode: status,
				poll:       true,
			}
		}
		return nil, err
	}
	return reply, ctx.Err()
}
