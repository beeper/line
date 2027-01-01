package line

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
)

var (
	ErrLoginVerificationExpired = errors.New("LINE login verification expired")
	ErrNoUsableE2EEPublicKey    = errors.New("no usable E2EE public key")
	ErrE2EEPublicKeyDisabled    = errors.New("letter sealing is disabled")
	ErrNoUsableE2EEGroupKey     = errors.New("no usable E2EE group key")
	ErrGroupKeyNotFound         = errors.New("group key not found")
	ErrMemberSettingsOff        = errors.New("member settings off")
)

// HTTPError is returned when a LINE endpoint answers with an unexpected HTTP status.
type HTTPError struct {
	StatusCode int
	text       string
}

func newHTTPError(statusCode int, format string, args ...any) *HTTPError {
	return &HTTPError{StatusCode: statusCode, text: fmt.Sprintf(format, args...)}
}

func (e *HTTPError) Error() string {
	return e.text
}

// HTTPStatusCode returns the HTTP status of a failed LINE request, or 0 if the
// request didn't get an HTTP response.
func HTTPStatusCode(err error) int {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode
	}
	return 0
}

// IsTalkException returns true when LINE rejected a Talk API call with a
// TalkException response.
func IsTalkException(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := asTalkExceptionError(err); ok {
		return true
	}
	msg := strings.ToLower(err.Error())
	return hasResponseErrorCode(msg) && strings.Contains(msg, "talkexception")
}

// IsRefreshRequired returns true when LINE reports that the access token must
// be refreshed before the request can be retried.
func IsRefreshRequired(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 119 || strings.Contains(strings.ToLower(te.Reason), "access token refresh required")
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "\"code\":119") ||
		strings.Contains(msg, "access token refresh required")
}

func IsLoggedOut(err error) bool {
	if err == nil {
		return false
	}
	var refreshExc *RefreshExceptionError
	if errors.As(err, &refreshExc) && refreshExc.ErrorCode == 1000 {
		return true
	}
	_, _, logout := LogoutReason(err)
	return logout ||
		strings.Contains(err.Error(), "V3_TOKEN_CLIENT_LOGGED_OUT") ||
		IsInvalidSenderKey(err) ||
		IsRequestNeedLogin(err)
}

func LogoutReason(err error) (int, string, bool) {
	if te, ok := asTalkExceptionError(err); ok {
		data := talkExceptionData{Name: te.Service, Code: te.Code, Reason: te.Reason}
		if isLogoutTalkException(data) {
			return te.Code, te.Reason, true
		}
	}
	talk, ok := parseTalkException(err)
	if !ok || !isLogoutTalkException(talk) {
		return 0, "", false
	}
	return talk.Code, talk.Reason, true
}

func isLogoutTalkException(talk talkExceptionData) bool {
	switch talk.Code {
	case TalkExceptionNotAvailableUser, TalkExceptionNotAuthorizedDevice:
		return true
	}
	return false
}

func IsInvalidSenderKey(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 83 && strings.Contains(strings.ToLower(te.Reason), "invalid sender key")
	}
	msg := strings.ToLower(err.Error())
	return hasResponseErrorCode(msg) &&
		strings.Contains(msg, "talkexception") &&
		strings.Contains(msg, "\"code\":83") &&
		strings.Contains(msg, "invalid sender key")
}

func IsRequestNeedLogin(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "request_need_login") ||
		hasJSONCode(msg, 10004)
}

func IsUnauthorizedStatus(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		switch te.Code {
		case talkExceptionAuthenticationFailed, talkExceptionNotAvailableSession,
			talkExceptionNotAuthorizedSession, talkExceptionNotAuthenticated:
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "api error 401") ||
		strings.Contains(msg, "api error 403") ||
		strings.Contains(msg, "http 401") ||
		strings.Contains(msg, "http 403") ||
		strings.Contains(msg, "sse error: 401") ||
		strings.Contains(msg, "sse error: 403") ||
		strings.Contains(msg, "obs upload failed (401)") ||
		strings.Contains(msg, "obs upload failed (403)") ||
		strings.Contains(msg, "obs object info failed (401)") ||
		strings.Contains(msg, "obs object info failed (403)") ||
		strings.Contains(msg, "obs download failed (401)") ||
		strings.Contains(msg, "obs download failed (403)")
}

func IsAuthError(err error) bool {
	return IsRefreshRequired(err) || IsLoggedOut(err) || IsUnauthorizedStatus(err)
}

// IsNoUsableE2EEPublicKey returns true when a peer has Letter Sealing disabled
// (negotiateE2EEPublicKey returns empty allowedTypes / specVersion -1, or no key data).
func IsNoUsableE2EEPublicKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNoUsableE2EEPublicKey) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "missing fields (pub=false keyID=-1") ||
		strings.Contains(msg, "missing fields (pub=false keyID=0") ||
		(strings.Contains(msg, "\"allowedTypes\":[]") && strings.Contains(msg, "\"specVersion\":-1"))
}

// IsGroupKeyNotFound returns true when the error is specifically code 5 "not found"
// from getE2EEGroupSharedKey / getLastE2EEGroupSharedKey — meaning no group key has been
// registered yet, but E2EE is supported. Callers should attempt to register a key.
// Matches both the processed error (ErrGroupKeyNotFound) and the raw HTTP 400 error
// from callRPC which contains the TalkException JSON payload.
func IsGroupKeyNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrGroupKeyNotFound) {
		return true
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 5
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "group key not found: not found") {
		return true
	}
	// Match raw API error: HTTP 400 with TalkException code 5 "not found"
	return strings.Contains(msg, "\"code\":10051") &&
		strings.Contains(msg, "talkexception") &&
		(strings.Contains(msg, "\"code\":5,") || strings.Contains(msg, "\"code\":5}"))
}

// IsNoUsableE2EEGroupKey returns true when a group has no shared E2EE key
// (at least one member has Letter Sealing disabled).
func IsNoUsableE2EEGroupKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNoUsableE2EEGroupKey) {
		return true
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 98 ||
			(te.Code == 100 && strings.EqualFold(strings.TrimSpace(te.Reason), "exceed max member"))
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no group key found") ||
		strings.Contains(msg, "no group shared key returned") {
		return true
	}
	// Detect TalkException codes in raw API error strings (HTTP 400 with code 10051).
	// Code 98 = member has LS off; Code 1 = auth failed;
	// Code 100 "exceed max member" = the group is too large for key registration.
	// NOTE: Code 5 "not found" is handled by IsGroupKeyNotFound (auto-register), NOT here.
	if hasResponseErrorCode(msg) && strings.Contains(msg, "talkexception") {
		if strings.Contains(msg, "\"code\":98,") || strings.Contains(msg, "\"code\":98}") ||
			strings.Contains(msg, "\"code\":1,") || strings.Contains(msg, "\"code\":1}") ||
			(hasJSONCode(msg, 100) && (strings.Contains(msg, `"reason":"exceed max member"`) ||
				strings.Contains(msg, `"reason": "exceed max member"`))) {
			return true
		}
	}
	return false
}

type talkExceptionData struct {
	Name    string `json:"name"`
	Message string `json:"message"`
	Code    int    `json:"code"`
	Reason  string `json:"reason"`
}

const (
	TalkExceptionNotAvailableUser    = 7
	TalkExceptionNotAuthorizedDevice = 8
)

const (
	talkExceptionAuthenticationFailed = 1
	talkExceptionDBFailed             = 2
	talkExceptionExcessiveAccess      = 4
	talkExceptionNotAvailableSession  = 13
	talkExceptionNotAuthorizedSession = 14
	talkExceptionSystemError          = 15
	talkExceptionNotAuthenticated     = 17
	talkExceptionInvalidCredential    = 18
	talkExceptionInternalError        = 20
	talkExceptionMaintenanceError     = 33

	talkExceptionE2EEUpdateReceiverKey  = 84
	talkExceptionE2EEInvalidVersion     = 86
	talkExceptionE2EESenderDisabled     = 87
	talkExceptionE2EEReceiverDisabled   = 88
	talkExceptionE2EEReceiverNotAllowed = 90
)

func loginPollingFailure(httpStatus int, body []byte) error {
	var response struct {
		Code    *int              `json:"code"`
		Message string            `json:"message"`
		Data    talkExceptionData `json:"data"`
	}
	decodeErr := json.Unmarshal(body, &response)
	if decodeErr == nil && response.Code != nil && *response.Code == 10052 {
		var httpError struct {
			Data struct {
				StatusCode int `json:"statusCode"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &httpError) == nil && httpError.Data.StatusCode == http.StatusGone {
			if httpStatus != http.StatusOK {
				return fmt.Errorf("LF1 polling failed: API error %d: LINE response code 10052, status 410: %w", httpStatus, ErrLoginVerificationExpired)
			}
			return fmt.Errorf("LF1 polling failed: LINE response code 10052, status 410: %w", ErrLoginVerificationExpired)
		}
	}
	details := "LINE response without a valid code"
	if decodeErr == nil && response.Code != nil {
		details = fmt.Sprintf("LINE response code %d", *response.Code)
	} else if bodyShape := shape.JSON(body, 3); len(bodyShape) > 0 {
		details = fmt.Sprintf("LINE response without a valid code (shape=%s)", strings.Join(bodyShape, ","))
	}
	if decodeErr == nil && response.Code != nil && *response.Code == 10051 && strings.EqualFold(response.Message, "RESPONSE_ERROR") && strings.EqualFold(response.Data.Name, "TalkException") {
		response.Message = "RESPONSE_ERROR"
		response.Data.Name = "TalkException"
		response.Data.Message = SafeLoginReason(response.Data.Message)
		response.Data.Reason = SafeLoginReason(response.Data.Reason)
		if sanitized, err := json.Marshal(response); err == nil {
			details = string(sanitized)
		}
	}
	if httpStatus != http.StatusOK {
		return newHTTPError(httpStatus, "LF1 polling failed: API error %d: %s", httpStatus, details)
	}
	return fmt.Errorf("LF1 polling failed: %s", details)
}

func SafeLoginReason(reason string) string {
	// Arbitrary provider text can echo secrets, so retain only fixed rejection messages.
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "authentication failed":
		return "authentication failed"
	case "failed to issue v3 token":
		return "Failed to issue V3 token"
	case "blocked user":
		return "blocked user"
	case "account id or password is invalid":
		return "Account ID or password is invalid"
	case "too many login attempts":
		return "Too many login attempts"
	default:
		return ""
	}
}

// IsE2EEGroupMemberMismatch identifies a rejected registration that needs a
// fresh server member/key snapshot, not a plaintext fallback.
func IsE2EEGroupMemberMismatch(err error) bool {
	talk, ok := parseTalkException(err)
	return ok && talk.Code == 99 && strings.EqualFold(strings.TrimSpace(talk.Reason), "member count mismatch")
}

func IsMemberSettingsOff(err error) bool {
	if errors.Is(err, ErrMemberSettingsOff) {
		return true
	}
	talk, ok := parseTalkException(err)
	return ok && talk.Code == 98 && strings.Contains(strings.ToLower(talk.Reason), "member settings off")
}

func IsE2EEReceiverKeyRejected(err error) bool {
	talk, ok := parseTalkException(err)
	if !ok {
		return false
	}
	switch talk.Code {
	case talkExceptionE2EEUpdateReceiverKey, talkExceptionE2EEInvalidVersion, talkExceptionE2EESenderDisabled,
		talkExceptionE2EEReceiverDisabled, talkExceptionE2EEReceiverNotAllowed:
		return true
	}
	return false
}

// IsE2EEUnavailable excludes E2EE_UPDATE_RECEIVER_KEY: a stale key doesn't mean
// the chat can't use E2EE, so it must not trigger a plaintext fallback.
func IsE2EEUnavailable(err error) bool {
	talk, ok := parseTalkException(err)
	if !ok {
		return false
	}
	switch talk.Code {
	case talkExceptionE2EEInvalidVersion, talkExceptionE2EESenderDisabled,
		talkExceptionE2EEReceiverDisabled, talkExceptionE2EEReceiverNotAllowed:
		return true
	}
	return false
}

// IsTalkExceptionRateLimited returns true when LINE rejected a Talk API call
// for excessive access.
func IsTalkExceptionRateLimited(err error) bool {
	talk, ok := parseTalkException(err)
	return ok && talk.Code == talkExceptionExcessiveAccess
}

func IsTalkExceptionInvalidCredential(err error) bool {
	talk, ok := parseTalkException(err)
	return ok && talk.Code == talkExceptionInvalidCredential
}

// IsTalkExceptionServerError returns true when a TalkException reports that
// LINE failed to handle a Talk API call, rather than rejecting it.
func IsTalkExceptionServerError(err error) bool {
	talk, ok := parseTalkException(err)
	if !ok {
		return false
	}
	switch talk.Code {
	case talkExceptionDBFailed, talkExceptionSystemError, talkExceptionInternalError, talkExceptionMaintenanceError:
		return true
	}
	return false
}

func parseTalkException(err error) (talkExceptionData, bool) {
	if err == nil {
		return talkExceptionData{}, false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return talkExceptionData{
			Name:    te.Service,
			Message: te.Reason,
			Code:    te.Code,
			Reason:  te.Reason,
		}, true
	}
	msg := err.Error()
	start := strings.IndexByte(msg, '{')
	if start < 0 {
		return talkExceptionData{}, false
	}
	var response struct {
		Code    int               `json:"code"`
		Message string            `json:"message"`
		Data    talkExceptionData `json:"data"`
	}
	if json.NewDecoder(strings.NewReader(msg[start:])).Decode(&response) != nil ||
		response.Code != 10051 || !strings.EqualFold(response.Message, "RESPONSE_ERROR") ||
		!strings.EqualFold(response.Data.Name, "TalkException") {
		return talkExceptionData{}, false
	}
	return response.Data, true
}

// IsGroupKeyNotRegisteredError returns true when SendMessage returns code 99
// "group key is not registered". This means a group key must be registered before
// sending any message (even plain text) to this group.
func IsGroupKeyNotRegisteredError(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 99 && strings.Contains(strings.ToLower(te.Reason), "group key is not registered")
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "\"code\":99,") &&
		strings.Contains(msg, "group key is not registered")
}

// IsTalkExceptionNotFound returns true when LINE wraps a TalkException code 5
// "not found" response. Callers must interpret the method context themselves:
// the same code can mean different missing resources for different Talk APIs.
func IsTalkExceptionNotFound(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 5 && strings.EqualFold(strings.TrimSpace(te.Reason), "not found")
	}
	msg := strings.ToLower(err.Error())
	return hasResponseErrorCode(msg) &&
		strings.Contains(msg, "talkexception") &&
		(strings.Contains(msg, "\"code\":5,") ||
			strings.Contains(msg, "\"code\":5}") ||
			strings.Contains(msg, "\"code\": 5,")) &&
		(strings.Contains(msg, "\"reason\":\"not found\"") ||
			strings.Contains(msg, "\"reason\": \"not found\""))
}

// IsNotAMemberError returns true when the API reports the user is not a member of a chat.
func IsNotAMemberError(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return te.Code == 10 && strings.Contains(strings.ToLower(te.Reason), "not a member")
	}
	msg := strings.ToLower(err.Error())
	return hasResponseErrorCode(msg) &&
		strings.Contains(msg, "talkexception") &&
		strings.Contains(msg, "\"code\":10,") &&
		strings.Contains(msg, "not a member")
}

func IsInvalidPaidReactionType(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := asTalkExceptionError(err); ok {
		return strings.Contains(strings.ToLower(te.Reason), "invalid paidreactiontype in reactiontype")
	}
	msg := strings.ToLower(err.Error())
	return hasResponseErrorCode(msg) &&
		strings.Contains(msg, "invalid paidreactiontype in reactiontype")
}

func IsSticonNotOwned(err error) bool {
	talk, ok := parseTalkException(err)
	return ok && talk.Code == 121 && strings.Contains(strings.ToLower(talk.Reason), "not owned")
}

func hasResponseErrorCode(msg string) bool {
	return strings.Contains(msg, "\"code\":10051") ||
		strings.Contains(msg, "\"code\": 10051") ||
		strings.Contains(msg, "code 10051")
}

func hasJSONCode(msg string, code int) bool {
	value := strconv.Itoa(code)
	for _, prefix := range []string{`"code":`, `"code": `} {
		codeStart := prefix + value
		for _, suffix := range []string{",", "}", " ", "\t", "\r", "\n"} {
			if strings.Contains(msg, codeStart+suffix) {
				return true
			}
		}
	}
	return false
}

func isNoUsableE2EEGroupKeyTalkException(message string, data talkExceptionData) bool {
	if !strings.EqualFold(message, "RESPONSE_ERROR") || !strings.EqualFold(data.Name, "TalkException") {
		return false
	}
	// Error 5 "not found" = no group shared key exists
	// Error 98 "member settings off" = at least one member has LS disabled
	// Error 100 "exceed max member" = the group is too large for key registration
	return (data.Code == 5 && strings.EqualFold(data.Reason, "not found")) ||
		(data.Code == 98 && strings.Contains(strings.ToLower(data.Reason), "member settings off")) ||
		(data.Code == 100 && strings.EqualFold(strings.TrimSpace(data.Reason), "exceed max member"))
}

func UnwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	if err != nil && strings.Contains(err.Error(), "failed to parse Location header") {
		return errors.New("failed to parse redirect Location header")
	}
	return err
}

func AddSafeUpperEnumField(evt *zerolog.Event, key, raw string, allowUnderscore bool, maxLen int) *zerolog.Event {
	val := strings.TrimSpace(raw)
	if val == "" {
		return evt
	}
	if isSafeUpperEnum(val, allowUnderscore, maxLen) {
		return evt.Str(key, val)
	}
	return evt.Int(key+"_len", len(val))
}

func isSafeUpperEnum(s string, allowUnderscore bool, maxLen int) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			continue
		}
		if allowUnderscore && c == '_' && i > 0 && i < len(s)-1 && s[i-1] != '_' {
			continue
		}
		return false
	}
	return true
}

func isSafeLowerEnum(s string, maxLen int) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}
