package line

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/util/shape"

	"github.com/beeper/line/pkg/thrift"
)

type ThriftProtocol int

const (
	ProtocolBinary  ThriftProtocol = 3
	ProtocolCompact ThriftProtocol = 4
)

// DeviceProfile selects the LINE secondary device identity sent to LEGY.
type DeviceProfile struct {
	Name          string
	AppVersion    string
	SystemName    string
	SystemVersion string
	ModelName     string
	AuthPath      string
	AuthProtocol  ThriftProtocol
	PageInfoApp   string
}

func (p DeviceProfile) ApplicationHeader() string {
	return p.Name + "\t" + p.AppVersion + "\t" + p.SystemName + "\t" + p.SystemVersion
}

func (p DeviceProfile) UserAgent() string {
	return "Line/" + p.AppVersion
}

var (
	DeviceAndroidSecondary = DeviceProfile{
		Name:          "ANDROIDSECONDARY",
		AppVersion:    "26.6.2",
		SystemName:    "Android OS",
		SystemVersion: "16",
		ModelName:     "Pixel 8",
		AuthPath:      "/api/v4p/rs",
		AuthProtocol:  ProtocolCompact,
		PageInfoApp:   "LINE_ANDROID",
	}

	DeviceDesktopMac = DeviceProfile{
		Name:          "DESKTOPMAC",
		AppVersion:    "26.2.0",
		SystemName:    "MAC",
		SystemVersion: "13.0.0",
		ModelName:     "MacBookPro",
		AuthPath:      "/api/v3p/rs",
		AuthProtocol:  ProtocolBinary,
		PageInfoApp:   "LINE_DESKTOP",
	}

	DeviceDesktopWin = DeviceProfile{
		Name:          "DESKTOPWIN",
		AppVersion:    "9.7.0.3556",
		SystemName:    "WINDOWS",
		SystemVersion: "10.0.0-NT-x64",
		ModelName:     "Windows-PC",
		AuthPath:      "/api/v3p/rs",
		AuthProtocol:  ProtocolBinary,
		PageInfoApp:   "LINE_DESKTOP",
	}

	DefaultDevice = DeviceAndroidSecondary
)

const (
	LEGYHost         = "legy.line-apps.com"
	LEGYBaseURL      = "https://legy.line-apps.com"
	TalkPath         = "/S4"
	SyncPath         = "/SYNC4"
	ChannelPath      = "/CH4"
	ShopPath         = "/TSHOP4"
	BuddyPath        = "/BUDDY4"
	AuthServicePath  = "/AS4"
	LogoutZPath      = "/RS4"
	TokenRefreshPath = "/EXT/auth/tokenrefresh/v1"
	QRLoginPath      = "/acct/lgn/sq/v1"
	QRLoginPollPath  = "/acct/lp/lgn/sq/v1"
	RSAKeyPath       = "/api/v4/TalkService.do"
	PushPath         = "/PUSH/1/subs"
)

// TalkExceptionError represents a Thrift TalkException / ChannelException / ShopException.
type TalkExceptionError struct {
	Service      string
	Method       string
	Code         int
	Reason       string
	ParameterMap map[string]string
}

func (e *TalkExceptionError) Error() string {
	svc := e.Service
	if svc == "" {
		svc = "TalkException"
	}
	if e.Reason != "" {
		return fmt.Sprintf("LINE %s %s failed: %s code %d: %s", e.Method, svc, svc, e.Code, e.Reason)
	}
	return fmt.Sprintf("LINE %s %s failed: %s code %d", e.Method, svc, svc, e.Code)
}

// RefreshExceptionError represents an AccessTokenRefreshException from /EXT/auth/tokenrefresh/v1.
type RefreshExceptionError struct {
	ErrorCode  int
	ReasonCode int64
}

func (e *RefreshExceptionError) Error() string {
	if e.ErrorCode == 1000 {
		return fmt.Sprintf("refresh rejected: INVALID_REQUEST (code %d, reason %d): V3_TOKEN_CLIENT_LOGGED_OUT", e.ErrorCode, e.ReasonCode)
	}
	return fmt.Sprintf("refresh rejected: code %d (reason %d)", e.ErrorCode, e.ReasonCode)
}

func (c *Client) device() DeviceProfile {
	if c.Device.Name != "" {
		return c.Device
	}
	return DefaultDevice
}

func (c *Client) baseURL() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return LEGYBaseURL
}

func (c *Client) setLEGYHeaders(req *http.Request, method string, includeAccess bool) {
	dev := c.device()
	req.Header.Set("User-Agent", dev.UserAgent())
	req.Header.Set("x-line-application", dev.ApplicationHeader())
	req.Header.Set("Content-Type", "application/x-thrift")
	req.Header.Set("Accept", "application/x-thrift")
	req.Header.Set("x-lal", "en_US")
	req.Header.Set("x-lpv", "1")
	req.Header.Set("x-lhm", method)
	if includeAccess && c.AccessToken != "" {
		req.Header.Set("x-line-access", c.AccessToken)
	}
}

func (c *Client) callThrift(
	ctx context.Context,
	path string,
	proto ThriftProtocol,
	method string,
	fields []thrift.Field,
	extraHeaders map[string]string,
	timeoutOverride time.Duration,
) (thrift.Struct, error) {
	var body []byte
	var err error
	if proto == ProtocolBinary {
		body, err = thrift.WriteBinaryCall(method, 0, fields)
	} else {
		body, err = thrift.WriteCompactCall(method, 0, fields)
	}
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request %s: %w", method, err)
	}
	c.setLEGYHeaders(req, http.MethodPost, true)
	for k, v := range extraHeaders {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}

	resp, err := c.rpcHTTPClient(timeoutOverride).Do(req)
	if err != nil {
		return nil, fmt.Errorf("request %s failed: %w", method, err)
	}
	defer resp.Body.Close()

	if next := resp.Header.Get("x-line-next-access"); next != "" && c.OnNextAccessToken != nil {
		c.OnNextAccessToken(next)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newHTTPError(resp.StatusCode, "API error %d: %s", resp.StatusCode, string(respBody[:min(len(respBody), 512)]))
	}

	var reply thrift.Struct
	if proto == ProtocolBinary {
		_, reply, err = thrift.ReadBinaryReply(respBody)
	} else {
		_, reply, err = thrift.ReadCompactReply(respBody)
	}
	if err != nil {
		evt := c.logger(ctx).Warn().
			Err(err).
			Str("path", path).
			Str("method", method).
			Int("body_len", len(respBody)).
			Strs("header_keys", shape.Keys(resp.Header))
		if trimmed := bytes.TrimSpace(respBody); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			evt = evt.Strs("body_shape", shape.JSON(trimmed, 2))
		}
		evt.Msg("Failed to decode LINE Thrift response")
		return nil, fmt.Errorf("decode %s response (len=%d): %w", method, len(respBody), err)
	}

	if !reply.Has(0) && reply.Has(1) {
		exc := reply.Struct(1)
		if exc == nil {
			c.logger(ctx).Warn().
				Str("path", path).
				Str("method", method).
				Ints("reply_field_ids", reply.FieldIDs()).
				Msg("LINE Thrift reply had non-struct exception field")
		}
		return nil, decodeThriftException(path, method, exc)
	}
	if !reply.Has(0) && len(reply) > 0 {
		c.logger(ctx).Warn().
			Str("path", path).
			Str("method", method).
			Ints("reply_field_ids", reply.FieldIDs()).
			Msg("LINE Thrift reply contained unexpected non-zero field IDs")
	}
	return reply, nil
}

func decodeThriftException(path, method string, exc thrift.Struct) error {
	if exc == nil {
		return fmt.Errorf("LINE %s failed with unknown exception", method)
	}
	switch path {
	case TokenRefreshPath:
		return &RefreshExceptionError{
			ErrorCode:  int(exc.I32(1)),
			ReasonCode: exc.I64(2),
		}
	case QRLoginPath, QRLoginPollPath:
		return &QRError{
			Method:        method,
			HTTPStatus:    http.StatusBadRequest,
			Code:          10051,
			Name:          "SecondaryQrCodeException",
			ExceptionCode: int(exc.I32(1)),
			AlertMessage:  exc.Str(2),
			poll:          path == QRLoginPollPath,
		}
	}
	svc := "TalkException"
	switch path {
	case ChannelPath:
		svc = "ChannelException"
	case ShopPath:
		svc = "ShopException"
	}
	return &TalkExceptionError{
		Service:      svc,
		Method:       method,
		Code:         int(exc.I32(1)),
		Reason:       exc.Str(2),
		ParameterMap: exc.StringMap(3),
	}
}

func (c *Client) rpcHTTPClient(timeout time.Duration) *http.Client {
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = NewHTTPClient()
	}
	if timeout > 0 {
		copied := *httpClient
		copied.Timeout = timeout
		httpClient = &copied
	}
	return httpClient
}

func (c *Client) callTalk(ctx context.Context, method string, fields ...thrift.Field) (thrift.Struct, error) {
	return c.callThrift(ctx, TalkPath, ProtocolCompact, method, fields, nil, 0)
}

func (c *Client) callAuth(ctx context.Context, method string, fields ...thrift.Field) (thrift.Struct, error) {
	dev := c.device()
	return c.callThrift(ctx, dev.AuthPath, dev.AuthProtocol, method, fields, map[string]string{"x-line-access": ""}, 0)
}

func asTalkExceptionError(err error) (*TalkExceptionError, bool) {
	var te *TalkExceptionError
	if errors.As(err, &te) && te != nil {
		return te, true
	}
	return nil, false
}

func parseInt64String(s string) int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return v
}
