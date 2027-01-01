package connector

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/configupgrade"
	"go.mau.fi/util/l10n"
	"go.mau.fi/util/shape"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

const (
	loginTooManyAttemptsReason   = "Too many login attempts"
	loginInvalidCredentialReason = "Account ID or password is invalid"
	missingAvatarsKVKey          = database.Key("line_missing_avatars")
	missingAvatarTTL             = 7 * 24 * time.Hour
	missingAvatarLimit           = 512
	missingAvatarLoadRetryDelay  = 30 * time.Second
)

type LineConnector struct {
	Config                             Config
	br                                 *bridgev2.Bridge
	loginFinalizeMu                    sync.Mutex
	directMedia                        atomic.Bool
	syncSemOnce                        sync.Once
	syncSem                            chan struct{}
	avatarSemOnce                      sync.Once
	avatarSem                          chan struct{}
	missingAvatarsSaveLock             sync.Mutex
	missingAvatarsLock                 sync.Mutex
	missingAvatars                     map[string]int64
	missingAvatarsLoaded               bool
	missingAvatarsDirty                bool
	missingAvatarsPendingClears        map[string]struct{}
	missingAvatarsPendingClearPrefixes map[string]struct{}
	missingAvatarsLoadRetryAt          time.Time
}

func (lc *LineConnector) chatSyncSem() chan struct{} {
	lc.syncSemOnce.Do(func() {
		lc.syncSem = make(chan struct{}, startupChatSyncConcurrency)
	})
	return lc.syncSem
}

func (lc *LineConnector) avatarDownloadSem() chan struct{} {
	lc.avatarSemOnce.Do(func() {
		lc.avatarSem = make(chan struct{}, connectorAvatarDownloadConcurrency)
	})
	return lc.avatarSem
}

func (lc *LineConnector) hasKV() bool {
	return lc != nil && lc.br != nil && lc.br.DB != nil && lc.br.DB.KV != nil
}

func (lc *LineConnector) isPendingClearLocked(key string) bool {
	if _, cleared := lc.missingAvatarsPendingClears[key]; cleared {
		return true
	}
	for prefix := range lc.missingAvatarsPendingClearPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (lc *LineConnector) loadMissingAvatarsSaveLocked(ctx context.Context) {
	lc.missingAvatarsLock.Lock()
	loaded := lc.missingAvatarsLoaded
	retryAt := lc.missingAvatarsLoadRetryAt
	lc.missingAvatarsLock.Unlock()
	if loaded || (!retryAt.IsZero() && time.Now().Before(retryAt)) {
		return
	}
	if !lc.hasKV() {
		lc.missingAvatarsLock.Lock()
		if lc.missingAvatars == nil {
			lc.missingAvatars = make(map[string]int64)
		}
		lc.missingAvatarsLoaded = true
		lc.missingAvatarsDirty = false
		lc.missingAvatarsPendingClears = nil
		lc.missingAvatarsPendingClearPrefixes = nil
		lc.missingAvatarsLock.Unlock()
		return
	}
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	raw, err := lc.br.DB.KV.GetWithError(loadCtx, missingAvatarsKVKey)
	cancel()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		lc.missingAvatarsLock.Lock()
		lc.missingAvatarsLoadRetryAt = time.Now().Add(missingAvatarLoadRetryDelay)
		lc.missingAvatarsLock.Unlock()
		return
	}
	var saved map[string]int64
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &saved)
	}
	lc.missingAvatarsLock.Lock()
	now := time.Now().Unix()
	if lc.missingAvatars == nil {
		lc.missingAvatars = make(map[string]int64, len(saved))
	}
	for k, exp := range saved {
		if lc.isPendingClearLocked(k) {
			continue
		}
		if exp > now && exp > lc.missingAvatars[k] {
			lc.missingAvatars[k] = exp
		}
	}
	lc.evictMissingAvatarsLocked(now, "")
	lc.missingAvatarsLoaded = true
	lc.missingAvatarsLoadRetryAt = time.Time{}
	lc.missingAvatarsPendingClears = nil
	lc.missingAvatarsPendingClearPrefixes = nil
	var data []byte
	if lc.missingAvatarsDirty {
		data, _ = json.Marshal(lc.missingAvatars)
		lc.missingAvatarsDirty = false
	}
	lc.missingAvatarsLock.Unlock()

	if data != nil {
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		lc.br.DB.KV.Set(saveCtx, missingAvatarsKVKey, string(data))
		saveCancel()
	}
}

func (lc *LineConnector) evictMissingAvatarsLocked(now int64, keepKey string) {
	for k, exp := range lc.missingAvatars {
		if exp <= now {
			delete(lc.missingAvatars, k)
		}
	}
	for len(lc.missingAvatars) > missingAvatarLimit {
		var oldestKey string
		var oldestExp int64
		for k, exp := range lc.missingAvatars {
			if k == keepKey {
				continue
			}
			if oldestKey == "" || exp < oldestExp {
				oldestKey, oldestExp = k, exp
			}
		}
		if oldestKey == "" {
			break
		}
		delete(lc.missingAvatars, oldestKey)
	}
}

func (lc *LineConnector) isMissingAvatar(key string) bool {
	if lc == nil || key == "" {
		return false
	}
	lc.missingAvatarsLock.Lock()
	loaded := lc.missingAvatarsLoaded
	retryAt := lc.missingAvatarsLoadRetryAt
	lc.missingAvatarsLock.Unlock()
	if !loaded && (retryAt.IsZero() || !time.Now().Before(retryAt)) {
		lc.missingAvatarsSaveLock.Lock()
		lc.loadMissingAvatarsSaveLocked(context.Background())
		lc.missingAvatarsSaveLock.Unlock()
	}
	lc.missingAvatarsLock.Lock()
	defer lc.missingAvatarsLock.Unlock()
	now := time.Now().Unix()
	exp, ok := lc.missingAvatars[key]
	if !ok {
		return false
	}
	if exp <= now {
		delete(lc.missingAvatars, key)
		return false
	}
	return true
}

func (lc *LineConnector) markMissingAvatar(ctx context.Context, key string) {
	if lc == nil || key == "" {
		return
	}
	lc.missingAvatarsSaveLock.Lock()
	defer lc.missingAvatarsSaveLock.Unlock()
	lc.loadMissingAvatarsSaveLocked(ctx)

	lc.missingAvatarsLock.Lock()
	now := time.Now().Unix()
	if lc.missingAvatars == nil {
		lc.missingAvatars = make(map[string]int64)
	}
	if existingExp, exists := lc.missingAvatars[key]; exists && existingExp > now {
		lc.missingAvatarsLock.Unlock()
		return
	}
	lc.missingAvatars[key] = now + int64(missingAvatarTTL/time.Second)
	delete(lc.missingAvatarsPendingClears, key)
	lc.evictMissingAvatarsLocked(now, key)
	var data []byte
	if lc.missingAvatarsLoaded && lc.hasKV() {
		data, _ = json.Marshal(lc.missingAvatars)
	} else if !lc.missingAvatarsLoaded {
		lc.missingAvatarsDirty = true
	}
	lc.missingAvatarsLock.Unlock()

	if data != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		lc.br.DB.KV.Set(saveCtx, missingAvatarsKVKey, string(data))
		cancel()
	}
}

func (lc *LineConnector) clearMissingAvatar(ctx context.Context, key string) {
	if lc == nil || key == "" {
		return
	}
	lc.missingAvatarsLock.Lock()
	if lc.missingAvatarsLoaded {
		if _, exists := lc.missingAvatars[key]; !exists {
			lc.missingAvatarsLock.Unlock()
			return
		}
	}
	lc.missingAvatarsLock.Unlock()

	lc.missingAvatarsSaveLock.Lock()
	defer lc.missingAvatarsSaveLock.Unlock()
	lc.loadMissingAvatarsSaveLocked(ctx)

	lc.missingAvatarsLock.Lock()
	if !lc.missingAvatarsLoaded {
		delete(lc.missingAvatars, key)
		if lc.missingAvatarsPendingClears == nil {
			lc.missingAvatarsPendingClears = make(map[string]struct{})
		}
		lc.missingAvatarsPendingClears[key] = struct{}{}
		lc.missingAvatarsDirty = true
		lc.missingAvatarsLock.Unlock()
		return
	}
	if _, exists := lc.missingAvatars[key]; !exists {
		lc.missingAvatarsLock.Unlock()
		return
	}
	delete(lc.missingAvatars, key)
	var data []byte
	if lc.hasKV() {
		data, _ = json.Marshal(lc.missingAvatars)
	}
	lc.missingAvatarsLock.Unlock()

	if data != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		lc.br.DB.KV.Set(saveCtx, missingAvatarsKVKey, string(data))
		cancel()
	}
}

func (lc *LineConnector) clearMissingAvatarPrefix(ctx context.Context, prefix string) {
	if lc == nil || prefix == "" {
		return
	}
	lc.missingAvatarsSaveLock.Lock()
	defer lc.missingAvatarsSaveLock.Unlock()
	lc.loadMissingAvatarsSaveLocked(ctx)

	lc.missingAvatarsLock.Lock()
	removed := false
	for k := range lc.missingAvatars {
		if strings.HasPrefix(k, prefix) {
			delete(lc.missingAvatars, k)
			removed = true
		}
	}
	if !lc.missingAvatarsLoaded {
		if lc.missingAvatarsPendingClearPrefixes == nil {
			lc.missingAvatarsPendingClearPrefixes = make(map[string]struct{})
		}
		lc.missingAvatarsPendingClearPrefixes[prefix] = struct{}{}
		lc.missingAvatarsDirty = true
		lc.missingAvatarsLock.Unlock()
		return
	}
	var data []byte
	if removed && lc.hasKV() {
		data, _ = json.Marshal(lc.missingAvatars)
	}
	lc.missingAvatarsLock.Unlock()

	if data != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		lc.br.DB.KV.Set(saveCtx, missingAvatarsKVKey, string(data))
		cancel()
	}
}

var _ bridgev2.NetworkConnector = (*LineConnector)(nil)

func (lc *LineConnector) Init(bridge *bridgev2.Bridge) {
	// Keep connection state in Beeper's bridge status API only. Framework status
	// notices call GetManagementRoom, which creates the LINE bot room when the
	// user doesn't already have one.
	bridge.Config.BridgeStatusNotices = "none"
	lc.br = bridge
}

func (lc *LineConnector) Start(ctx context.Context) error {
	_, ok := lc.br.Matrix.(bridgev2.MatrixConnectorWithServer)
	if !ok {
		return fmt.Errorf("matrix connector does not implement MatrixConnectorWithServer")
	}
	lc.missingAvatarsSaveLock.Lock()
	lc.loadMissingAvatarsSaveLocked(ctx)
	lc.missingAvatarsSaveLock.Unlock()
	return nil
}

func (lc *LineConnector) GetBridgeInfoVersion() (info, capabilities int) {
	return 1, 13
}

func (lc *LineConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		Provisioning: bridgev2.ProvisioningCapabilities{
			ImagePackImport: true,
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
				Search:      true,
				ContactList: true,
				CreateDM:    true,
			},
			GroupCreation: map[string]bridgev2.GroupTypeCapabilities{
				"group": {
					TypeDescription: "LINE Group",
					Name: bridgev2.GroupFieldCapability{
						Allowed:   true,
						MinLength: 1,
						MaxLength: 50,
					},
					Participants: bridgev2.GroupFieldCapability{
						Allowed:   true,
						MinLength: 1,
						MaxLength: 100,
					},
				},
			},
		},
	}
}

func (lc *LineConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:      "LINE",
		NetworkURL:       "https://line.me",
		NetworkIcon:      "",
		NetworkID:        "line",
		BeeperBridgeType: "github.com/highesttt/matrix-line-messenger",
		DefaultPort:      29322,
	}
}

func (lc *LineConnector) GetConfig() (example string, data any, upgrader configupgrade.Upgrader) {
	const base = "qr_login: false\n"
	return base, &lc.Config, &configupgrade.StructUpgrader{
		Base: base,
		SimpleUpgrader: func(helper configupgrade.Helper) {
			helper.Copy(configupgrade.Bool, "qr_login")
		},
	}
}

type Config struct {
	QRLogin bool `yaml:"qr_login"`
}

func (lc *LineConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal: func() any {
			return &PortalMetadata{}
		},
		Ghost: nil,
		Message: func() any {
			return &MessageMetadata{}
		},
		Reaction: func() any {
			return &ReactionMetadata{}
		},
		UserLogin: func() any {
			return &UserLoginMetadata{}
		},
	}
}

type UserLoginMetadata struct {
	AccessToken        string            `json:"access_token"`
	RefreshToken       string            `json:"refresh_token,omitempty"`
	SessionInvalidated bool              `json:"session_invalidated,omitempty"`
	SessionExpired     bool              `json:"session_expired,omitempty"`
	LogoutCode         int               `json:"logout_code,omitempty"`
	LogoutReason       string            `json:"logout_reason,omitempty"`
	Email              string            `json:"email,omitempty"`
	Password           string            `json:"password,omitempty"`
	Certificate        string            `json:"certificate,omitempty"`
	Mid                string            `json:"mid,omitempty"`
	EncryptedKeyChain  string            `json:"encrypted_key_chain,omitempty"`
	E2EEPublicKey      string            `json:"e2ee_public_key,omitempty"`
	E2EEVersion        string            `json:"e2ee_version,omitempty"`
	E2EEKeyID          string            `json:"e2ee_key_id,omitempty"`
	ExportedKeyMap     map[string]string `json:"exported_key_map,omitempty"`
	ForceFullE2EELogin bool              `json:"force_full_e2ee_login,omitempty"`
	NoE2EE             bool              `json:"no_e2ee,omitempty"`
	BlockedMIDs        []string          `json:"blocked_mids,omitempty"`

	BlockedRecommendationMIDs []string `json:"blocked_recommendation_mids"`
	OpRevision                int64    `json:"op_revision,omitempty"`
	LastOpRevisionAt          int64    `json:"op_revision_at,omitempty"`
}

func (lc *LineConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*UserLoginMetadata)
	accessToken := meta.AccessToken
	if meta.SessionInvalidated {
		accessToken = ""
	}
	client := &LineClient{
		UserLogin:          login,
		AccessToken:        accessToken,
		RefreshToken:       meta.RefreshToken,
		Mid:                meta.Mid,
		HTTPClient:         newCDNHTTPClient(),
		legyHTTP:           line.NewHTTPClient(),
		sessionInvalidated: meta.SessionInvalidated,
	}
	client.noE2EE.Store(meta.NoE2EE)
	if err := client.loadChatDeletions(ctx); err != nil {
		return fmt.Errorf("failed to load chat deletions: %w", err)
	}
	login.Client = client
	return nil
}

const LoginFlowIDEmail = "dev.highest.matrix.line.email_login"
const LoginFlowIDQR = "dev.highest.matrix.line.qr_login"

func (lc *LineConnector) GetLoginFlows() []bridgev2.LoginFlow {
	flows := []bridgev2.LoginFlow{{
		Name:        msgFlowEmailName.Message(),
		Description: msgFlowEmailDescription.Message(),
		ID:          LoginFlowIDEmail,
	}}
	if lc.Config.QRLogin {
		flows = append([]bridgev2.LoginFlow{{Name: msgFlowQRName.Message(), Description: msgFlowQRDescription.Message(), ID: LoginFlowIDQR}}, flows...)
	}
	return flows
}

func (lc *LineConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID == LoginFlowIDQR && lc.Config.QRLogin {
		return &LineQRLogin{login: &LineEmailLogin{User: user, finalizeMu: &lc.loginFinalizeMu}}, nil
	}
	if flowID != LoginFlowIDEmail {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &LineEmailLogin{User: user, finalizeMu: &lc.loginFinalizeMu}, nil
}

type LineEmailLogin struct {
	User        *bridgev2.User
	Email       string
	Password    string
	Certificate string
	Verifier    string
	AwaitingPIN bool
	NoE2EE      bool // True when login fell back to non-E2EE (LSOFF account)

	ExistingMetadata *UserLoginMetadata
	ExistingLogin    *bridgev2.UserLogin

	pollResult    chan *line.LoginResult
	pollErr       chan error
	polling       bool
	attempt       *line.LoginAttempt
	attemptCtx    context.Context
	attemptCancel context.CancelFunc
	canceled      bool
	mu            sync.Mutex
	finalizeMu    *sync.Mutex

	httpOnce sync.Once
	http     *http.Client
}

func (ll *LineEmailLogin) legyHTTP() *http.Client {
	ll.httpOnce.Do(func() {
		ll.http = line.NewHTTPClient()
	})
	return ll.http
}

var _ bridgev2.LoginProcessUserInput = (*LineEmailLogin)(nil)
var _ bridgev2.LoginProcessDisplayAndWait = (*LineEmailLogin)(nil)
var _ bridgev2.LoginProcessWithOverride = (*LineEmailLogin)(nil)

func (ll *LineEmailLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       "dev.highest.matrix.line.enter_creds",
		Instructions: msgStepCredsInstructions.Message(),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:           bridgev2.LoginInputFieldTypeUsername,
					ID:             "email",
					Name:           msgFieldEmailName.Message(),
					AutofillDomain: "line.me",
				},
				{
					Type:           bridgev2.LoginInputFieldTypePassword,
					ID:             "password",
					Name:           msgFieldPasswordName.Message(),
					AutofillDomain: "line.me",
				},
			},
		},
	}, nil
}

func (ll *LineEmailLogin) StartWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	meta, ok := override.Metadata.(*UserLoginMetadata)
	if !ok {
		return nil, fmt.Errorf("existing LINE login metadata has unexpected type %T", override.Metadata)
	}
	ll.Email = meta.Email
	ll.Password = meta.Password
	ll.Certificate = meta.Certificate
	ll.ExistingMetadata = meta
	ll.ExistingLogin = override

	if ll.Email == "" || ll.Password == "" {
		ll.Email, ll.Password, ll.Certificate = "", "", ""
		return ll.Start(ctx)
	}
	hasUsableKeys := e2ee.HasUsableExportedKeys(meta.ExportedKeyMap)
	if meta.ForceFullE2EELogin || (!meta.NoE2EE && !hasUsableKeys) {
		ll.Certificate = ""
		if override.Bridge != nil {
			override.Bridge.Log.Info().
				Bool("missing_e2ee_key", meta.ForceFullE2EELogin).
				Bool("has_exported_keys", hasUsableKeys).
				Msg("Forcing full LINE reconnect to refresh E2EE keys")
		}
	}

	override.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})

	res, err := ll.loginCredentials(ctx, ll.Certificate)
	if err != nil {
		ll.logLoginFailure(err, "reconnect")
		return ll.loginFailureStep(err), nil
	}
	return ll.handleLoginResponse(ctx, res)
}

func (ll *LineEmailLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if ll.Verifier != "" {
		return ll.Wait(ctx)
	}

	if input["email"] != "" {
		ll.Email = input["email"]
		ll.Password = input["password"]
		ll.Certificate = ""
	}

	if ll.Email == "" || ll.Password == "" {
		return ll.loginLocalErrorStep(msgErrorCredentialsRequired.Message()), nil
	}

	res, err := ll.loginCredentials(ctx, "")
	if err != nil {
		ll.logLoginFailure(err, "credentials")
		return ll.loginFailureStep(err), nil
	}

	return ll.handleLoginResponse(ctx, res)
}

func (ll *LineEmailLogin) loginFailureStep(err error) *bridgev2.LoginStep {
	reason := loginErrorReason(err)
	switch {
	case reason == loginTooManyAttemptsReason, line.HTTPStatusCode(err) == http.StatusTooManyRequests:
		return ll.loginErrorStep(loginTooManyAttemptsReason)
	case isLineUnreachable(err):
		return ll.loginLocalErrorStep(msgErrorUnreachable.Message())
	case reason != "":
		return ll.loginErrorStep(reason)
	}
	return ll.loginLocalErrorStep(msgErrorRejected.Message())
}

func (ll *LineEmailLogin) loginErrorStep(message string) *bridgev2.LoginStep {
	return ll.loginErrorStepWithInstructions(loginErrorInstructions(message))
}

func (ll *LineEmailLogin) loginLocalErrorStep(detail l10n.Message) *bridgev2.LoginStep {
	return ll.loginErrorStepWithInstructions(msgStepCredsErrorInstructions.Render(l10n.Params{"error": detail}))
}

func (ll *LineEmailLogin) loginErrorStepWithInstructions(instructions l10n.Message) *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       "dev.highest.matrix.line.enter_creds",
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:           bridgev2.LoginInputFieldTypeUsername,
					ID:             "email",
					Name:           msgFieldEmailName.Message(),
					AutofillDomain: "line.me",
				},
				{
					Type:           bridgev2.LoginInputFieldTypePassword,
					ID:             "password",
					Name:           msgFieldPasswordName.Message(),
					AutofillDomain: "line.me",
				},
			},
		},
	}
}

func loginErrorInstructions(message string) l10n.Message {
	message = strings.TrimSpace(message)
	if message == "" {
		return msgStepCredsFailedInstructions.Message()
	}
	if strings.EqualFold(message, loginTooManyAttemptsReason) || isBlockedUserLoginError(message) {
		return msgStepCredsTooManyAttemptsInstructions.Message()
	}
	if strings.EqualFold(message, loginInvalidCredentialReason) {
		return msgStepCredsInvalidInstructions.Message()
	}
	return msgStepCredsErrorInstructions.Render(l10n.Params{"error": l10n.Unlocalized(message)})
}

type loginErrorDetails struct {
	HTTPStatus        int
	ResponseCode      int
	ResponseMessage   string
	ErrorName         string
	ErrorCode         int
	ErrorMessage      string
	ErrorReason       string
	RawReason         string
	HasHTTPStatus     bool
	HasResponseCode   bool
	HasErrorCode      bool
	HasResponseFields bool
}

func parseLoginErrorDetails(err error) loginErrorDetails {
	var details loginErrorDetails
	if err == nil {
		return details
	}

	msg := err.Error()
	var qrErr *line.QRError
	if errors.As(err, &qrErr) {
		return loginErrorDetails{
			HTTPStatus: qrErr.HTTPStatus, HasHTTPStatus: true,
			ResponseCode: qrErr.Code, HasResponseCode: true, HasResponseFields: true,
			ErrorName: qrErr.Name, ErrorCode: qrErr.ExceptionCode, HasErrorCode: qrErr.Name != "" || qrErr.ExceptionCode != 0,
			ErrorMessage: qrErr.AlertMessage, ErrorReason: qrErr.Reason, RawReason: cmp.Or(qrErr.Reason, qrErr.AlertMessage),
		}
	}
	var talkErr *line.TalkExceptionError
	if errors.As(err, &talkErr) {
		return loginErrorDetails{
			ErrorName: talkErr.Service, ErrorCode: talkErr.Code, HasErrorCode: true,
			ErrorReason: line.SafeLoginReason(talkErr.Reason), RawReason: talkErr.Reason,
		}
	}
	if apiErrorIndex := strings.Index(msg, "API error "); apiErrorIndex >= 0 {
		if parsed, scanErr := fmt.Sscanf(msg[apiErrorIndex:], "API error %d:", &details.HTTPStatus); parsed == 1 && scanErr == nil {
			details.HasHTTPStatus = true
		}
	}

	start := strings.Index(msg, "{")
	end := strings.LastIndex(msg, "}")
	if start == -1 || end == -1 || end <= start {
		return details
	}

	var payload struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal([]byte(msg[start:end+1]), &payload) != nil {
		return details
	}

	details.HasResponseFields = true
	details.ResponseMessage = payload.Message
	if payload.Code != nil {
		details.ResponseCode = *payload.Code
		details.HasResponseCode = true
	}

	var responseError struct {
		Name    string `json:"name"`
		Code    *int   `json:"code"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if len(payload.Data) > 0 && json.Unmarshal(payload.Data, &responseError) == nil {
		details.ErrorName = responseError.Name
		details.ErrorMessage = line.SafeLoginReason(responseError.Message)
		details.ErrorReason = line.SafeLoginReason(responseError.Reason)
		details.RawReason = cmp.Or(responseError.Reason, responseError.Message)
		if responseError.Code != nil {
			details.ErrorCode = *responseError.Code
			details.HasErrorCode = true
		}
	}
	return details
}

func loginErrorSummary(err error, details loginErrorDetails) string {
	if err == nil {
		return ""
	}
	if details.HasHTTPStatus {
		return fmt.Sprintf("API error %d", details.HTTPStatus)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "request canceled"
	}
	return ""
}

func loginLogField(value string) string {
	value = strings.TrimSpace(value)
	const maxRunes = 512
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return value
}

func (ll *LineEmailLogin) logLoginFailure(err error, flow string) {
	if err == nil || ll.User == nil {
		return
	}

	details := parseLoginErrorDetails(err)
	event := ll.User.Log.Warn().
		Str("login_flow", flow).
		Bool("has_certificate", ll.Certificate != "")
	if summary := loginErrorSummary(err, details); summary != "" {
		event.Str("error_summary", summary)
	}
	if details.HasHTTPStatus {
		event.Int("http_status", details.HTTPStatus)
	}
	if details.HasResponseCode {
		event.Int("line_response_code", details.ResponseCode)
	}
	if details.ResponseMessage != "" {
		event.Str("line_response_message", loginLogField(details.ResponseMessage))
	}
	if details.ErrorName != "" {
		event.Str("line_error_name", loginLogField(details.ErrorName))
	}
	if details.HasErrorCode {
		event.Int("line_error_code", details.ErrorCode)
	}
	if details.ErrorMessage != "" {
		event.Str("line_error_message", loginLogField(details.ErrorMessage))
	}
	if details.ErrorReason != "" {
		event.Str("line_error_reason", loginLogField(details.ErrorReason))
	}
	var talkErr *line.TalkExceptionError
	if errors.As(err, &talkErr) && len(talkErr.ParameterMap) > 0 {
		event.Strs("parameter_keys", shape.Keys(talkErr.ParameterMap))
	}
	if !details.HasResponseFields || !details.HasErrorCode {
		msg := err.Error()
		if start, end := strings.IndexByte(msg, '{'), strings.LastIndexByte(msg, '}'); start >= 0 && end > start {
			event.Strs("response_shape", shape.JSON([]byte(msg[start:end+1]), 3))
		}
	}
	event.Msg("LINE login attempt failed")
}

func loginErrorReason(err error) string {
	details := parseLoginErrorDetails(err)
	reason := details.ErrorReason
	if reason == "" {
		reason = details.ErrorMessage
	}
	switch {
	case isBlockedUserLoginError(details.RawReason), line.IsTalkExceptionRateLimited(err):
		return loginTooManyAttemptsReason
	case line.IsTalkExceptionInvalidCredential(err):
		return loginInvalidCredentialReason
	}
	return reason
}

func isBlockedUserLoginError(message string) bool {
	return strings.EqualFold(strings.TrimSpace(message), "blocked user")
}

func (ll *LineEmailLogin) loginCredentials(ctx context.Context, certificate string) (*line.LoginResult, error) {
	ll.mu.Lock()
	if ll.canceled {
		ll.mu.Unlock()
		return nil, context.Canceled
	}
	if ll.attemptCancel != nil {
		ll.attemptCancel()
	}
	if ll.attempt != nil {
		ll.attempt.Close()
	}
	ll.attemptCtx, ll.attemptCancel = context.WithCancel(context.WithoutCancel(ctx))
	attemptCtx := ll.attemptCtx
	attemptCancel := ll.attemptCancel
	ll.mu.Unlock()
	stop := context.AfterFunc(ctx, attemptCancel)
	defer stop()
	res, err := loginWithCredentialsContext(attemptCtx, ll.legyHTTP(), ll.Email, ll.Password, certificate)
	ll.mu.Lock()
	defer ll.mu.Unlock()
	if ll.canceled || ctx.Err() != nil || attemptCtx.Err() != nil || ll.attemptCtx != attemptCtx {
		if res != nil {
			res.Attempt.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, context.Canceled
	}
	if res != nil {
		ll.attempt = res.Attempt
	}
	return res, err
}

func (ll *LineEmailLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	ll.mu.Lock()
	verifier, awaitingPIN := ll.Verifier, ll.AwaitingPIN
	resultCh, errCh := ll.pollResult, ll.pollErr
	var done <-chan struct{}
	if ll.attemptCtx != nil {
		done = ll.attemptCtx.Done()
	}
	canceled := ll.canceled
	ll.mu.Unlock()
	if canceled {
		return nil, context.Canceled
	}
	if verifier != "" {
		select {
		case res := <-resultCh:
			if res.AuthToken != "" {
				return ll.finishLogin(ctx, res)
			}
			res.Attempt.Close()
			return nil, ErrLoginVerificationFailed
		case err := <-errCh:
			ll.logLoginFailure(err, "verification_poll")
			return nil, wrapLineLoginError(err)
		case <-done:
			return nil, context.Canceled
		case <-ctx.Done():
			ll.Cancel()
			return nil, ctx.Err()
		}
	}

	if awaitingPIN {
		res, err := ll.loginCredentials(ctx, ll.Certificate)
		if err != nil {
			ll.logLoginFailure(err, "pin_continuation")
			return nil, wrapLineLoginError(err)
		}
		return ll.handleLoginResponse(ctx, res)
	}

	return nil, fmt.Errorf("no pending login continuation")
}

func (ll *LineEmailLogin) handleLoginResponse(ctx context.Context, res *line.LoginResult) (*bridgev2.LoginStep, error) {
	ll.mu.Lock()
	canceled := ll.canceled || res.Attempt != ll.attempt || !validLoginProducer(res)
	ll.mu.Unlock()
	if canceled || ctx.Err() != nil || (res.Attempt != nil && res.Attempt.Context.Err() != nil) {
		res.Attempt.Close()
		return nil, context.Canceled
	}

	if res.AuthToken != "" {
		return ll.finishLogin(ctx, res)
	}

	if (res.Type == 3 || res.Type == 0) && res.Verifier != "" {
		instructions := msgStepWaitVerificationInstructions.Message()
		displayAndWait := &bridgev2.LoginDisplayAndWaitParams{
			Type: bridgev2.LoginDisplayTypeNothing,
		}
		pin := strings.TrimSpace(res.PinCode)
		if pin == "" {
			pin = strings.TrimSpace(res.Pin)
		}
		if pin != "" {
			instructions = msgStepQRPINInstructions.Message()
			displayAndWait = &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeCode,
				Data: pin,
			}
		}

		// Start polling in background immediately so it's running while the user enters the PIN
		ll.mu.Lock()
		if ll.canceled {
			ll.mu.Unlock()
			res.Attempt.Close()
			return nil, context.Canceled
		}
		ll.Verifier, ll.NoE2EE, ll.AwaitingPIN = res.Verifier, res.NoE2EE, false
		ll.polling = true
		ll.pollResult = make(chan *line.LoginResult, 1)
		ll.pollErr = make(chan error, 1)
		attempt := res.Attempt
		verifier, noE2EE := ll.Verifier, ll.NoE2EE
		resultCh, errCh := ll.pollResult, ll.pollErr
		pollCtx := ll.attemptCtx
		if pollCtx == nil {
			pollCtx = ctx
		}
		go func() {
			client := newLineAPIClientWithHTTP("", ll.legyHTTP())
			if ll.User != nil {
				log := ll.User.Log
				client.Log = &log
			}
			client.LoginAttempt = attempt
			result, err := client.WaitForLogin(verifier, noE2EE)
			if pollCtx.Err() != nil {
				if attempt != nil {
					attempt.Close()
				}
				return
			}
			if err != nil {
				if attempt != nil {
					attempt.Close()
				}
				select {
				case errCh <- err:
				case <-pollCtx.Done():
				}
			} else {
				select {
				case resultCh <- result:
				case <-pollCtx.Done():
					if attempt != nil {
						attempt.Close()
					}
				}
			}
		}()
		ll.mu.Unlock()

		return &bridgev2.LoginStep{
			Type:                 bridgev2.LoginStepTypeDisplayAndWait,
			StepID:               "dev.highest.matrix.line.wait_verification",
			Instructions:         instructions,
			DisplayAndWaitParams: displayAndWait,
		}, nil
	}

	if res.Certificate != "" {
		ll.mu.Lock()
		ll.AwaitingPIN = true
		ll.mu.Unlock()
		res.Attempt.Close()
		return &bridgev2.LoginStep{
			Type:         bridgev2.LoginStepTypeDisplayAndWait,
			StepID:       "dev.highest.matrix.line.enter_pin",
			Instructions: msgStepEnterPINInstructions.Render(l10n.Params{"pin": res.Certificate}),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeNothing,
			},
		}, nil
	}

	if ll.User != nil {
		ll.User.Log.Warn().
			Int("login_result_type", res.Type).
			Bool("has_verifier", res.Verifier != "").
			Bool("has_certificate", res.Certificate != "").
			Bool("has_token_v3", res.TokenV3IssueResult != nil).
			Msg("Unexpected LINE login result type")
	}
	res.Attempt.Close()
	return nil, fmt.Errorf("login incomplete but no PIN found in response (Type: %d, Msg: %s)", res.Type, res.Message)
}

func (ll *LineEmailLogin) finishLogin(ctx context.Context, res *line.LoginResult) (*bridgev2.LoginStep, error) {
	if res != nil {
		defer res.Attempt.Close()
	}

	if res == nil {
		return nil, fmt.Errorf("login result missing")
	}

	ll.mu.Lock()
	processCtx := ll.attemptCtx
	canceled := ll.canceled || res.Attempt != ll.attempt || !validLoginProducer(res)
	if res.Attempt != nil {
		processCtx = res.Attempt.Context
	}
	ll.mu.Unlock()
	if canceled || ctx.Err() != nil || (processCtx != nil && processCtx.Err() != nil) {
		return nil, context.Canceled
	}
	parentCtx := ctx
	finishCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if processCtx != nil {
		stop := context.AfterFunc(processCtx, cancel)
		defer stop()
	}
	ctx = finishCtx

	token := res.AuthToken
	refreshToken := ""
	if res.TokenV3IssueResult != nil {
		if token == "" {
			token = res.TokenV3IssueResult.AccessToken
		}
		refreshToken = res.TokenV3IssueResult.RefreshToken
	}
	if token == "" {
		return nil, fmt.Errorf("missing access token in login result")
	}

	client := newLineAPIClientWithHTTP(token, ll.legyHTTP())
	if ll.User != nil {
		log := ll.User.Log
		client.Log = &log
	}
	client.LoginAttempt = res.Attempt
	profile, err := client.GetProfileContext(ctx)
	if err != nil {
		return nil, wrapLineLoginError(fmt.Errorf("failed to verify token: %w", err))
	}

	displayName := profile.DisplayName
	if displayName == "" {
		displayName = "LINE User"
	}

	mid := profile.Mid
	if mid == "" || (res.Mid != "" && res.Mid != mid) {
		return nil, errors.New("login result does not match verified LINE account")
	}
	sameAccount := ll.ExistingMetadata != nil && ll.ExistingLogin != nil && ll.ExistingLogin.UserLogin != nil && mid == string(ll.ExistingLogin.ID) && mid == ll.ExistingMetadata.Mid
	certificate := res.Certificate
	if certificate == "" && (ll.ExistingMetadata == nil || sameAccount) {
		certificate = ll.Certificate
	}
	meta := &UserLoginMetadata{AccessToken: token, RefreshToken: refreshToken, Email: ll.Email, Password: ll.Password, Certificate: certificate, Mid: mid, NoE2EE: res.NoE2EE}
	if sameAccount && meta.Email == "" && meta.Password == "" {
		meta.Email, meta.Password = ll.ExistingMetadata.Email, ll.ExistingMetadata.Password
	}

	loginManager, err := ll.fetchLoginKeys(res, meta)
	if err != nil {
		if isTerminalCryptoError(err) || errors.Is(err, context.Canceled) || line.IsLoggedOut(err) || !sameAccount || !canPreserveExistingE2EEKeys(ll.ExistingMetadata, res.E2EEKeyID, err) {
			return nil, err
		}
		if err := ll.admitLogin(ctx, res); err != nil {
			return nil, err
		}
		ll.User.Bridge.Log.Warn().Err(err).Msg("Login: failed to export E2EE keys; using existing keys")
	}
	exportedKeys := loginManager != nil
	if loginManager != nil {
		defer loginManager.Close()
	}
	if sameAccount && shouldPreserveExistingE2EEKeys(exportedKeys, ll.ExistingMetadata) {
		if currentKeyID, stale := ll.storedE2EEKeysOutdated(client, mid); stale {
			return ll.restartLoginForNewE2EEKey(parentCtx, currentKeyID)
		}
		copyLoginE2EEKeyMetadata(meta, ll.ExistingMetadata)
		ll.User.Bridge.Log.Info().Int("keys", len(meta.ExportedKeyMap)).Msg("Preserved existing E2EE keys after re-login")
	}
	if exportedKeys && sameAccount {
		meta.ExportedKeyMap = mergeLoginKeyMaps(ll.ExistingMetadata.ExportedKeyMap, meta.ExportedKeyMap)
	}
	if !res.NoE2EE && !e2ee.HasUsableExportedKeys(meta.ExportedKeyMap) {
		if step, err, retried := ll.retryEmailLoginWithoutCertificate(parentCtx, res); retried {
			return step, err
		}
		return nil, ErrLoginNoKeychain
	}

	detectedLineID := networkid.UserLoginID(mid)
	// bridgev2 reuses same-ID UserLogin objects and replaces their metadata
	// before replacing Client. Serialize that handoff so concurrent login
	// completions cannot orphan each other's clients.
	if ll.finalizeMu != nil {
		ll.finalizeMu.Lock()
		defer ll.finalizeMu.Unlock()
	}
	if err := ll.admitLogin(ctx, res); err != nil {
		return nil, err
	}
	targetLogin := findReusedLineLogin(ll.ExistingLogin, ll.User.GetUserLogins(), detectedLineID)
	if err := ll.admitLogin(ctx, res); err != nil {
		return nil, err
	}
	retireLineLogin(targetLogin)

	var newClient *LineClient
	ul, err := ll.User.NewLogin(ctx, &database.UserLogin{
		ID:         detectedLineID,
		RemoteName: displayName,
		Metadata:   meta,
	}, &bridgev2.NewLoginParams{
		LoadUserLogin: func(_ context.Context, login *bridgev2.UserLogin) error {
			if err := ll.admitLogin(ctx, res); err != nil {
				return err
			}
			newClient = &LineClient{
				UserLogin:    login,
				AccessToken:  token,
				RefreshToken: refreshToken,
				Mid:          mid,
				HTTPClient:   newCDNHTTPClient(),
				legyHTTP:     ll.legyHTTP(),
			}
			newClient.noE2EE.Store(meta.NoE2EE)
			login.Client = newClient
			return nil
		},
	})
	if err != nil {
		if newClient != nil {
			newClient.Disconnect()
		}
		return nil, fmt.Errorf("failed to create user login: %w", err)
	}
	if newClient == nil {
		return nil, fmt.Errorf("failed to create LINE client")
	}
	if err := ll.admitLogin(ctx, res); err != nil {
		newClient.Disconnect()
		return nil, err
	}
	if ll.ExistingLogin != nil && ll.ExistingLogin.UserLogin != nil && ll.ExistingLogin.ID != ul.ID {
		// A different-ID override remains valid until the new login is safely
		// installed. Retire it only after NewLogin succeeds.
		retireLineLogin(ll.ExistingLogin)
	}

	go newClient.Connect(ul.Log.WithContext(context.Background()))

	return &bridgev2.LoginStep{
		Type:           bridgev2.LoginStepTypeComplete,
		StepID:         "dev.highest.matrix.line.complete",
		Instructions:   msgStepCompleteInstructions.Message(),
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: ul.ID, UserLogin: ul},
	}, nil
}

func retireLineLogin(login *bridgev2.UserLogin) {
	if login == nil {
		return
	}
	if client, ok := login.Client.(*LineClient); ok {
		client.retire()
	}
}

func findReusedLineLogin(
	override *bridgev2.UserLogin,
	current []*bridgev2.UserLogin,
	detectedID networkid.UserLoginID,
) *bridgev2.UserLogin {
	if override != nil && override.UserLogin != nil && override.ID == detectedID {
		return override
	}
	for _, login := range current {
		if login != nil && login.UserLogin != nil && login.ID == detectedID {
			return login
		}
	}
	return nil
}

const maxLoggedSkippedKeyChainEntries = 16

type incompleteKeyChainError struct {
	requiredKeyID int
	err           error
}

func (e *incompleteKeyChainError) Error() string { return e.err.Error() }
func (e *incompleteKeyChainError) Unwrap() error { return e.err }

func bridgeLogger(bridge *bridgev2.Bridge) zerolog.Logger {
	if bridge == nil {
		return zerolog.Nop()
	}
	return bridge.Log
}

func parseLoginKeyID(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(trimmed, 10, 32)
	if err != nil || id <= 0 {
		return 0, false
	}
	return int(id), true
}

func canPreserveExistingE2EEKeys(existing *UserLoginMetadata, rawLoginKeyID string, exportErr error) bool {
	if !shouldPreserveExistingE2EEKeys(false, existing) {
		return false
	}
	requiredKeyID, _ := parseLoginKeyID(rawLoginKeyID)
	var incomplete *incompleteKeyChainError
	if errors.As(exportErr, &incomplete) && incomplete.requiredKeyID > requiredKeyID {
		requiredKeyID = incomplete.requiredKeyID
	}
	if requiredKeyID > 0 {
		return e2ee.IsValidExportedKey(existing.ExportedKeyMap[strconv.Itoa(requiredKeyID)])
	}
	return true
}

func highestDroppedKeyID(skipped []e2ee.SkippedKeyChainEntry) (highest int, count int) {
	for _, entry := range skipped {
		if entry.Reason == e2ee.KeyChainSkipDuplicate {
			continue
		}
		count++
		if entry.RawKeyID > highest {
			highest = entry.RawKeyID
		}
	}
	return highest, count
}

func validateExportedLoginKeys(exported map[string]string, skipped []e2ee.SkippedKeyChainEntry, rawLoginKeyID string, log zerolog.Logger) error {
	keyIDs := exportedKeyIDs(exported)
	maxID := 0
	if len(keyIDs) > 0 {
		maxID = keyIDs[len(keyIDs)-1]
	}
	loginKeyID, validLoginKeyID := parseLoginKeyID(rawLoginKeyID)
	if strings.TrimSpace(rawLoginKeyID) != "" && !validLoginKeyID {
		log.Warn().
			Str("login_key_id", rawLoginKeyID).
			Msg("Login: failed to parse advertised LINE E2EE login key ID")
	}
	highestDropped, droppedCount := highestDroppedKeyID(skipped)
	if loginKeyID > 0 {
		if exported[strconv.Itoa(loginKeyID)] != "" {
			return nil
		}
		for _, entry := range skipped {
			if entry.Reason == e2ee.KeyChainSkipDuplicate {
				continue
			}
			if entry.RawKeyID == loginKeyID || entry.RawKeyID <= 0 || entry.RawKeyID > maxID {
				reqID := loginKeyID
				if highestDropped > reqID {
					reqID = highestDropped
				}
				return &incompleteKeyChainError{
					requiredKeyID: reqID,
					err:           fmt.Errorf("%w: login keychain missing active keyId %d after skipping %d invalid entries", ErrLoginInvalidKeychain, reqID, droppedCount),
				}
			}
		}
		log.Warn().
			Str("login_key_id", rawLoginKeyID).
			Ints("key_ids", keyIDs).
			Msg("Login: LINE E2EE keychain does not contain advertised login key ID")
		return nil
	}
	if highestDropped > maxID {
		return &incompleteKeyChainError{
			requiredKeyID: highestDropped,
			err:           fmt.Errorf("%w: login keychain missing keyId %d after skipping %d invalid entries", ErrLoginInvalidKeychain, highestDropped, droppedCount),
		}
	}
	return nil
}

func exportLoginE2EEKeys(res *line.LoginResult, log zerolog.Logger) (*e2ee.Manager, map[string]string, error) {
	if res.EncryptedKeyChain == "" || res.E2EEPublicKey == "" {
		return nil, nil, nil
	}
	var mgr *e2ee.Manager
	if res.Attempt == nil || res.Attempt.Runner == nil {
		unused, err := newE2EEManager()
		if err != nil {
			return nil, nil, fmt.Errorf("create E2EE manager: %w", err)
		}
		unused.Close()
		return nil, nil, errors.New("missing E2EE login attempt")
	}
	mgr = e2ee.NewManagerWithRunner(res.Attempt.Runner)
	success := false
	defer func() {
		if !success {
			mgr.Close()
		}
	}()
	exported, skipped, err := mgr.InitFromLoginKeyChain(res.E2EEPublicKey, res.EncryptedKeyChain)
	if len(skipped) > 0 {
		loggedSkipped := skipped
		if len(loggedSkipped) > maxLoggedSkippedKeyChainEntries {
			loggedSkipped = loggedSkipped[:maxLoggedSkippedKeyChainEntries]
		}
		log.Warn().
			Int("skipped_count", len(skipped)).
			Int("exported_count", len(exported)).
			Str("login_key_id", res.E2EEKeyID).
			Interface("skipped_entries", loggedSkipped).
			Msg("Login: skipped invalid or duplicate entries in LINE E2EE keychain")
	}
	if err != nil {
		if isTerminalCryptoError(err) || errors.Is(err, e2ee.ErrLoginKeyNotInitialized) {
			return nil, nil, fmt.Errorf("init from login keychain: %w", err)
		}
		reqID, _ := parseLoginKeyID(res.E2EEKeyID)
		if highestDropped, _ := highestDroppedKeyID(skipped); highestDropped > reqID {
			reqID = highestDropped
		}
		return nil, nil, &incompleteKeyChainError{
			requiredKeyID: reqID,
			err:           fmt.Errorf("%w: init from login keychain: %w", ErrLoginInvalidKeychain, err),
		}
	}
	if err := validateExportedLoginKeys(exported, skipped, res.E2EEKeyID, log); err != nil {
		return nil, nil, err
	}
	success = true
	return mgr, exported, nil
}

func saveLoginE2EEKeyMetadata(meta *UserLoginMetadata, res *line.LoginResult) {
	meta.EncryptedKeyChain = res.EncryptedKeyChain
	meta.E2EEPublicKey = res.E2EEPublicKey
	meta.E2EEVersion = res.E2EEVersion
	meta.E2EEKeyID = res.E2EEKeyID
}

func applyExportedLoginE2EEKeys(meta *UserLoginMetadata, res *line.LoginResult, exported map[string]string) {
	saveLoginE2EEKeyMetadata(meta, res)
	meta.ExportedKeyMap = exported
	meta.ForceFullE2EELogin = false
}

func mergeLoginKeyMaps(previous, current map[string]string) map[string]string {
	merged := make(map[string]string, len(previous)+len(current))
	for id, key := range previous {
		merged[id] = key
	}
	for id, key := range current {
		merged[id] = key
	}
	return merged
}

func exportedKeyIDs(exported map[string]string) []int {
	ids := make([]int, 0, len(exported))
	for id := range exported {
		if keyID, err := strconv.Atoi(id); err == nil {
			ids = append(ids, keyID)
		}
	}
	slices.Sort(ids)
	return ids
}

func copyLoginE2EEKeyMetadata(dst, src *UserLoginMetadata) {
	dst.EncryptedKeyChain = src.EncryptedKeyChain
	dst.E2EEPublicKey = src.E2EEPublicKey
	dst.E2EEVersion = src.E2EEVersion
	dst.E2EEKeyID = src.E2EEKeyID
	if len(src.ExportedKeyMap) > 0 {
		dst.ExportedKeyMap = make(map[string]string, len(src.ExportedKeyMap))
		for keyID, exported := range src.ExportedKeyMap {
			dst.ExportedKeyMap[keyID] = exported
		}
	}
}

func (ll *LineEmailLogin) storedE2EEKeysOutdated(client *line.Client, mid string) (int, bool) {
	pub, err := negotiateE2EEPublicKeyWithClient(client, mid)
	if err != nil {
		ll.User.Bridge.Log.Warn().Err(err).Msg("Login: failed to check current E2EE key, keeping existing keys")
		return 0, false
	}
	currentKeyID, err := pub.KeyID.Int64()
	if err != nil || currentKeyID <= 0 {
		return 0, false
	}
	for id, exported := range ll.ExistingMetadata.ExportedKeyMap {
		if !e2ee.IsValidExportedKey(exported) {
			continue
		}
		if storedKeyID, err := strconv.ParseInt(id, 10, 64); err == nil && storedKeyID >= currentKeyID {
			return 0, false
		}
	}
	return int(currentKeyID), true
}

func (ll *LineEmailLogin) retryEmailLoginWithoutCertificate(ctx context.Context, res *line.LoginResult) (*bridgev2.LoginStep, error, bool) {
	if err := ll.admitLogin(ctx, res); err != nil {
		return nil, err, true
	}
	ll.mu.Lock()
	usedCertificate := ll.Certificate != ""
	email, password := ll.Email, ll.Password
	if !usedCertificate || email == "" || password == "" {
		ll.mu.Unlock()
		return nil, nil, false
	}
	ll.Certificate = ""
	ll.mu.Unlock()

	if ll.User != nil && ll.User.Bridge != nil {
		ll.User.Bridge.Log.Warn().Msg("Login: LINE signed in with stored certificate without sending E2EE keychain; retrying without certificate")
	}
	retryRes, err := ll.loginCredentials(ctx, "")
	if err != nil {
		ll.logLoginFailure(err, "no_keychain_retry")
		return nil, wrapLineLoginError(err), true
	}
	step, err := ll.handleLoginResponse(ctx, retryRes)
	return step, err, true
}

func (ll *LineEmailLogin) restartLoginForNewE2EEKey(ctx context.Context, currentKeyID int) (*bridgev2.LoginStep, error) {
	ll.User.Bridge.Log.Warn().
		Int("current_key_id", currentKeyID).
		Int("stored_keys", len(ll.ExistingMetadata.ExportedKeyMap)).
		Msg("Login: stored E2EE keys are older than the account's current key, requiring PIN verification")
	usedCertificate := ll.Certificate != ""
	ll.ExistingMetadata.ForceFullE2EELogin = true
	ll.ExistingMetadata.Certificate = ""
	ll.Certificate = ""
	if err := ll.ExistingLogin.Save(ctx); err != nil {
		ll.User.Bridge.Log.Warn().Err(err).Msg("Login: failed to save LINE E2EE reconnect requirement")
	}
	if !usedCertificate || ll.Email == "" || ll.Password == "" {
		return nil, ErrLoginE2EEKeysChanged
	}
	res, err := ll.loginCredentials(ctx, "")
	if err != nil {
		ll.logLoginFailure(err, "e2ee_key_refresh")
		return nil, wrapLineLoginError(err)
	}
	return ll.handleLoginResponse(ctx, res)
}

func shouldPreserveExistingE2EEKeys(exportedKeys bool, existing *UserLoginMetadata) bool {
	return !exportedKeys && existing != nil && !existing.ForceFullE2EELogin && e2ee.HasUsableExportedKeys(existing.ExportedKeyMap)
}

func (ll *LineEmailLogin) fetchLoginKeys(res *line.LoginResult, meta *UserLoginMetadata) (*e2ee.Manager, error) {
	if res.EncryptedKeyChain == "" || res.E2EEPublicKey == "" {
		return nil, nil
	}
	var bridge *bridgev2.Bridge
	if ll.User != nil {
		bridge = ll.User.Bridge
	}
	log := bridgeLogger(bridge)
	mgr, exported, err := exportLoginE2EEKeys(res, log)
	if err != nil {
		return nil, fmt.Errorf("export login E2EE keys: %w", err)
	}
	applyExportedLoginE2EEKeys(meta, res, exported)

	log.Info().
		Int("keys", len(exported)).
		Ints("key_ids", exportedKeyIDs(exported)).
		Str("login_key_id", res.E2EEKeyID).
		Msg("Login: E2EE keys exported successfully")
	return mgr, nil
}

func (ll *LineEmailLogin) admitLogin(ctx context.Context, res *line.LoginResult) error {
	ll.mu.Lock()
	defer ll.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if ll.canceled || res.Attempt != ll.attempt || !validLoginProducer(res) {
		return context.Canceled
	}
	if res.Attempt != nil {
		return res.Attempt.Context.Err()
	}
	if ll.attemptCtx != nil {
		return ll.attemptCtx.Err()
	}
	return nil
}

func (ll *LineEmailLogin) Cancel() {
	ll.mu.Lock()
	ll.canceled = true
	if ll.attemptCancel != nil {
		ll.attemptCancel()
	}
	attempt := ll.attempt
	ll.mu.Unlock()
	if attempt != nil {
		attempt.Close()
	}
	ll.legyHTTP().CloseIdleConnections()
}
