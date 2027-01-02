package connector

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/rs/zerolog"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

var (
	errLineSessionInvalidated = errors.New("LINE session invalidated by another client")
	errLineClientSuperseded   = errors.New("LINE client was superseded")
	errLineE2EENotInitialized = errors.New("LINE encryption is not initialized")
	errLineQRLoginRequired    = errors.New("LINE requires a new QR scan. Reconnect in Beeper to continue")
	errLinePINNotVerified     = errors.New("PIN verification failed")
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		"line-login-failed":     "LINE could not sign you in. Sign in again.",
		"line-token-expired":    "Your LINE session expired and could not be restored. Sign in again.",
		"line-sse-disconnected": "Disconnected from LINE, reconnecting",
		"line-e2ee-init-failed": "LINE encryption failed to start",
	})
}

const lineMissingE2EEKeyMessage = "LINE encryption keys are unavailable. Reconnect LINE in Beeper to restore message decryption."

var newLineAPIClient = line.NewClient
var newE2EEManager = e2ee.NewManager

func newLineAPIClientWithHTTP(token string, httpClient *http.Client) *line.Client {
	client := newLineAPIClient(token)
	if httpClient != nil {
		client.HTTPClient = httpClient
	}
	return client
}

func defaultLoginWithCredentials(email, password, certificate string) (*line.LoginResult, error) {
	return newLineAPIClient("").Login(email, password, certificate)
}

var loginWithCredentials = defaultLoginWithCredentials

func validLoginProducer(res *line.LoginResult) bool {
	return res != nil && (res.Attempt != nil || reflect.ValueOf(loginWithCredentials).Pointer() != reflect.ValueOf(defaultLoginWithCredentials).Pointer())
}

func loginWithCredentialsContext(ctx context.Context, httpClient *http.Client, email, password, certificate string) (*line.LoginResult, error) {
	if reflect.ValueOf(loginWithCredentials).Pointer() != reflect.ValueOf(defaultLoginWithCredentials).Pointer() {
		return loginWithCredentials(email, password, certificate)
	}
	return newLineAPIClientWithHTTP("", httpClient).LoginContext(ctx, email, password, certificate)
}

var getProfile = func(ctx context.Context, client *line.Client) (*line.Profile, error) {
	return client.GetProfileContext(ctx)
}

type LineClient struct {
	stickerPacksMu       sync.Mutex
	stickerPacksFetching chan struct{}
	stickerPacks         map[string]line.ShopProduct
	stickerPacksPartial  bool
	sticonPacksMu        sync.Mutex
	sticonPacks          map[string][]lineSticker

	UserLogin    *bridgev2.UserLogin
	AccessToken  string
	RefreshToken string
	Mid          string
	HTTPClient   *http.Client
	legyHTTP     *http.Client
	e2eeMu       sync.RWMutex
	E2EE         *e2ee.Manager
	e2eeClosed   bool
	noE2EE       atomic.Bool
	peerKeys     map[string]peerKeyInfo

	reqSeqMu    sync.Mutex
	sentReqSeqs map[int]time.Time
	lastReqSeq  int

	deletedChatsMu sync.Mutex
	deletedChats   map[string]string

	activeMessageBoxesMu    sync.Mutex
	activeMessageBoxes      map[string]*big.Int // chat MID -> newest message ID seen while its message box was active
	activeMessageBoxesEpoch uint64              // bumped whenever a chat stops being tracked

	obsTokenCache line.OBSTokenCache

	tokenMu              sync.RWMutex
	recoverMu            sync.Mutex
	recoverTime          time.Time
	recoverErr           error
	recoverRetryAt       time.Time
	recoverBackoff       reconnectBackoff
	recoveryStopped      bool
	missingE2EEKeyMu     sync.Mutex
	missingE2EEKeyMarked bool
	// sessionInvalidated is set when LINE forcefully logs out this Chrome-style
	// session. It prevents background calls from re-logging in before the user
	// clicks Reconnect.
	sessionInvalidated     bool
	invalidatedAccessToken string
	runMu                  sync.Mutex
	activeRun              *lineClientRun
	stopped                bool
	stopCtx                context.Context
	stopCancel             context.CancelFunc
	superseded             atomic.Bool
	forcedLogoutMu         sync.Mutex
	forcedLogoutSent       bool

	contactRefreshMu   sync.Mutex
	remoteProfileMu    sync.Mutex
	prefetchMessagesMu sync.Mutex
	bgSyncMu           sync.Mutex
	bgSyncRunning      bool
	bgSyncPending      *backgroundSyncWork

	// cacheMu protects peerKeys, blockedUsers, contactCache, mediaFlowCache,
	// noE2EEGroups, groupMemberCache, generatedGroupNameCache, knownMemberChatMIDs, and ownReadTargets.
	// Hold it only around map accesses; never across network calls.
	cacheMu                 sync.Mutex
	ownReadTargets          map[string]string
	blockedUsers            map[string]bool      // mid -> true if the user has blocked this contact in LINE
	noE2EEGroups            map[string]time.Time // chatMid -> when group E2EE failure was cached
	contactCache            map[string]cachedContact
	mediaFlowCache          map[string]cachedMediaFlow
	groupMemberCache        map[string][]string // chatMid -> list of member MIDs from CreateGroup or getChatMemberMIDs
	generatedGroupNameCache map[string]bool     // chatMid -> true when Matrix name should be generated from member names
	knownMemberChatMIDs     map[string]struct{} // chatMid -> current member chats returned by getAllChatMids
	recentSelfLeaves        map[string]time.Time
	recentSelfJoins         map[string]time.Time
	chatOpGen               map[string]uint64
	chatOpResyncGen         uint64
	reactionIconMXC         map[int]string    // predefinedReactionType -> cached MXC URI
	paidReactionIconMXC     map[string]string // LINE sticon URL -> cached MXC URI
	unblockBackfills        sync.Map          // chat MID -> *unblockBackfillState while unblock history restoration is active

	avatarSlotsOnce sync.Once
	avatarSlots     chan struct{}

	keyFetchRetryCooldownUntil atomic.Int64

	wg sync.WaitGroup
}

type lineClientRun struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type cachedMediaFlow struct {
	flowMap  map[string]int
	cachedAt time.Time
	ttl      time.Duration
}

type peerKeyInfo struct {
	raw       int
	pub       string
	noE2EE    bool      // true if peer has Letter Sealing off
	checkedAt time.Time // when noE2EE was last verified
}

const contactCacheTTL = 1 * time.Hour

type cachedContact struct {
	line.Contact
	cachedAt time.Time
}

const defaultMediaFlowTTL = 6 * time.Hour
const recentTokenRecoveryWindow = 10 * time.Second

func (lc *LineClient) getAccessToken() string {
	lc.tokenMu.RLock()
	defer lc.tokenMu.RUnlock()
	return lc.AccessToken
}

func (lc *LineClient) getTokens() (string, string) {
	lc.tokenMu.RLock()
	defer lc.tokenMu.RUnlock()
	return lc.AccessToken, lc.RefreshToken
}

func (lc *LineClient) setTokens(accessToken, refreshToken string) (string, string) {
	lc.tokenMu.Lock()
	defer lc.tokenMu.Unlock()
	lc.AccessToken = accessToken
	if accessToken != "" {
		lc.sessionInvalidated = false
		lc.invalidatedAccessToken = ""
	}
	if refreshToken != "" {
		lc.RefreshToken = refreshToken
	}
	return lc.AccessToken, lc.RefreshToken
}

func (lc *LineClient) invalidateAccessToken() {
	lc.tokenMu.Lock()
	if lc.AccessToken != "" {
		lc.invalidatedAccessToken = lc.AccessToken
	}
	lc.AccessToken = ""
	lc.sessionInvalidated = true
	lc.tokenMu.Unlock()
}

func (lc *LineClient) hasAccessToken() bool {
	return lc.getAccessToken() != ""
}

func (lc *LineClient) isSessionInvalidated() bool {
	lc.tokenMu.RLock()
	defer lc.tokenMu.RUnlock()
	return lc.sessionInvalidated
}

func (lc *LineClient) beginRun(parent context.Context) (context.Context, *lineClientRun, bool) {
	ctx, cancel := context.WithCancel(parent)
	run := &lineClientRun{ctx: ctx, cancel: cancel}
	lc.runMu.Lock()
	if lc.stopped || lc.activeRun != nil {
		lc.runMu.Unlock()
		cancel()
		return ctx, run, false
	}
	// Reserve one count for the full Connect invocation before publishing the
	// run. Disconnect cannot observe zero and return while startup is in flight.
	lc.wg.Add(1)
	previous := lc.activeRun
	lc.activeRun = run
	lc.runMu.Unlock()
	if previous != nil {
		previous.cancel()
	}
	return ctx, run, true
}

func (lc *LineClient) cancelActiveRun() {
	lc.runMu.Lock()
	run := lc.activeRun
	lc.runMu.Unlock()
	if run != nil {
		run.cancel()
	}
}

func (lc *LineClient) stopContext() context.Context {
	lc.runMu.Lock()
	defer lc.runMu.Unlock()
	if lc.stopCtx == nil {
		lc.stopCtx, lc.stopCancel = context.WithCancel(context.Background())
		if lc.stopped || lc.superseded.Load() {
			lc.stopCancel()
		}
	}
	return lc.stopCtx
}

func (lc *LineClient) withClientContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	clientCtx, cancel := context.WithCancelCause(ctx)
	if ctx.Err() != nil {
		return clientCtx, func() { cancel(nil) }
	}
	stopCtx := lc.stopContext()
	if stopCtx.Err() != nil {
		cancel(errLineClientSuperseded)
		return clientCtx, func() {}
	}
	stop := context.AfterFunc(stopCtx, func() {
		cancel(errLineClientSuperseded)
	})
	return clientCtx, func() {
		stop()
		cancel(nil)
	}
}

func (lc *LineClient) e2eeManager() *e2ee.Manager {
	lc.e2eeMu.RLock()
	mgr := lc.E2EE
	lc.e2eeMu.RUnlock()
	return mgr
}

func (lc *LineClient) initE2EE(meta *UserLoginMetadata) (*e2ee.Manager, error) {
	lc.e2eeMu.Lock()
	defer lc.e2eeMu.Unlock()
	if lc.e2eeClosed || lc.superseded.Load() {
		return nil, errLineClientSuperseded
	}
	if lc.E2EE != nil {
		return lc.E2EE, nil
	}
	mgr, err := newE2EEManager()
	if err != nil {
		return nil, err
	}
	if meta != nil && len(meta.ExportedKeyMap) > 0 {
		if err := mgr.LoadMyKeyFromExportedMap(meta.ExportedKeyMap); err != nil {
			if lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to load E2EE key from DB metadata")
			}
		} else if lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
			lc.UserLogin.Bridge.Log.Info().Int("exported_keys", len(meta.ExportedKeyMap)).Msg("Loaded E2EE key from DB metadata")
		}
	}
	lc.E2EE = mgr
	return mgr, nil
}

func (lc *LineClient) closeE2EE() {
	lc.e2eeMu.Lock()
	lc.e2eeClosed = true
	mgr := lc.E2EE
	lc.e2eeMu.Unlock()
	if mgr != nil {
		mgr.Close()
	}
}

func (lc *LineClient) retire() {
	lc.Disconnect()
}

func (lc *LineClient) claimForcedLogoutState() bool {
	lc.forcedLogoutMu.Lock()
	defer lc.forcedLogoutMu.Unlock()
	if lc.forcedLogoutSent {
		return false
	}
	lc.forcedLogoutSent = true
	return true
}

func (lc *LineClient) newClient() *line.Client {
	return lc.newClientWithToken(lc.getAccessToken())
}

func (lc *LineClient) newClientWithToken(token string) *line.Client {
	client := lc.newAPIClient(token)
	client.OBSTokenCache = &lc.obsTokenCache
	return client
}

func (lc *LineClient) newAPIClient(token string) *line.Client {
	client := newLineAPIClientWithHTTP(token, lc.legyHTTP)
	if lc != nil && lc.UserLogin != nil {
		if lc.UserLogin.Log.GetLevel() != zerolog.Disabled {
			log := lc.UserLogin.Log
			client.Log = &log
		} else if lc.UserLogin.Bridge != nil {
			log := lc.UserLogin.Bridge.Log
			client.Log = &log
		}
	}
	return client
}

func (lc *LineClient) verifyNoE2EE(ctx context.Context, client *line.Client) error {
	lc.recoverMu.Lock()
	if lc.superseded.Load() || lc.isSessionInvalidated() {
		lc.recoverMu.Unlock()
		return errLineClientSuperseded
	}
	mid := lc.midOrFallback()
	lc.recoverMu.Unlock()
	_, err := client.NegotiateE2EEPublicKeyContext(ctx, mid)
	if errors.Is(err, line.ErrE2EEPublicKeyDisabled) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify own Letter Sealing status: %w", err)
	}
	return fmt.Errorf("%w: LINE Letter Sealing is enabled", e2ee.ErrMissingOwnPrivateKey)
}

// shouldUseE2EEMediaFlow checks whether the server wants E2EE upload (flow 2)
// for the given chat and content type. Returns true for E2EE, false for plain.
// Falls back to true (E2EE) if the server call fails, to preserve existing behavior.
func (lc *LineClient) shouldUseE2EEMediaFlow(chatMid string, contentType int) bool {
	lc.cacheMu.Lock()
	if lc.mediaFlowCache == nil {
		lc.mediaFlowCache = make(map[string]cachedMediaFlow)
	}
	if cached, ok := lc.mediaFlowCache[chatMid]; ok && time.Since(cached.cachedAt) < cached.ttl {
		lc.cacheMu.Unlock()
		flow, exists := cached.flowMap[strconv.Itoa(contentType)]
		if exists {
			return flow == 2
		}
		return true
	}
	lc.cacheMu.Unlock()

	_, resp, err := callLineResult(lc, context.Background(), func(client *line.Client) (*line.MediaMessageFlowResponse, error) {
		return client.DetermineMediaMessageFlow(chatMid)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMid).
			Msg("Failed to determine media flow, defaulting to E2EE upload")
		return true
	}

	ttl := defaultMediaFlowTTL
	if resp.CacheTTLMillis != "" {
		if parsed, err := strconv.ParseInt(resp.CacheTTLMillis, 10, 64); err == nil && parsed > 0 {
			ttl = time.Duration(parsed) * time.Millisecond
		}
	}

	lc.cacheMu.Lock()
	lc.mediaFlowCache[chatMid] = cachedMediaFlow{
		flowMap:  resp.FlowMap,
		cachedAt: time.Now(),
		ttl:      ttl,
	}
	lc.cacheMu.Unlock()

	flow, exists := resp.FlowMap[strconv.Itoa(contentType)]
	if exists {
		return flow == 2
	}
	return true
}

func (lc *LineClient) isUserBlocked(mid string) bool {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	return lc.blockedUsers[mid]
}

var _ bridgev2.NetworkAPI = (*LineClient)(nil)
var _ bridgev2.NetworkAPIWithUserID = (*LineClient)(nil)
var _ bridgev2.ReadReceiptHandlingNetworkAPI = (*LineClient)(nil)
var _ bridgev2.BackfillingNetworkAPI = (*LineClient)(nil)
var _ bridgev2.ReactionHandlingNetworkAPI = (*LineClient)(nil)

func (lc *LineClient) refreshAndSave(ctx context.Context) error {
	accessToken, refreshToken := lc.getTokens()
	if refreshToken == "" {
		return fmt.Errorf("no refresh token available")
	}

	client := lc.newAPIClient(accessToken)
	res, err := client.RefreshAccessToken(refreshToken)
	if err != nil {
		return fmt.Errorf("failed to refresh token: %w", err)
	}

	accessToken, refreshToken = lc.setTokens(res.AccessToken, res.RefreshToken)

	// Rotating the main access token invalidates any OBS token derived from it,
	// so drop the cached one — the next OBS call will mint a fresh one.
	lc.obsTokenCache.Invalidate()

	meta := lc.UserLogin.Metadata.(*UserLoginMetadata)
	meta.AccessToken = accessToken
	meta.RefreshToken = refreshToken
	meta.SessionInvalidated = false
	meta.LogoutCode, meta.LogoutReason = 0, ""
	err = lc.UserLogin.Save(ctx)
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to save refreshed tokens to DB")
	} else {
		lc.UserLogin.Bridge.Log.Info().Msg("Tokens refreshed and saved")
	}

	return nil
}

func (lc *LineClient) isLoggedOut(err error) bool {
	return line.IsLoggedOut(err)
}

func (lc *LineClient) markLoggedOutByOtherClient(ctx context.Context, err error) {
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	lc.markLoggedOutByOtherClientLocked(ctx, err)
}

func (lc *LineClient) markLoggedOutByOtherClientLocked(ctx context.Context, err error) {
	lc.invalidateSessionLocked(ctx, err, false)
}

// markRecoveryRejected invalidates the session unless another recovery already
// replaced the token the rejected recovery started from.
func (lc *LineClient) markRecoveryRejected(ctx context.Context, recoveryToken string, err error) {
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	if lc.isSessionInvalidated() || lc.getAccessToken() != recoveryToken {
		return
	}
	lc.invalidateSessionLocked(ctx, err, true)
}

// invalidateSessionLocked applies the persistent forced-logout transition. The
// caller must hold recoverMu so token rotation and invalidation cannot interleave.
func (lc *LineClient) invalidateSessionLocked(ctx context.Context, err error, expired bool) {
	if lc.UserLogin == nil {
		lc.invalidateAccessToken()
		lc.obsTokenCache.Invalidate()
		lc.cancelActiveRun()
		return
	}
	// superseded covers connector-ordered retirement. The identity check is a
	// final guard for bridgev2 client swaps that happen outside that lifecycle.
	if lc.superseded.Load() || (lc.UserLogin.Client != nil && lc.UserLogin.Client != lc) {
		if lc.UserLogin.Bridge != nil {
			lc.UserLogin.Bridge.Log.Debug().Err(err).Msg("Ignoring forced logout from stale LINE client")
		}
		lc.cancelActiveRun()
		return
	}
	sendState := lc.claimForcedLogoutState()
	lc.invalidateAccessToken()
	lc.obsTokenCache.Invalidate()
	logoutCode, logoutReason, _ := line.LogoutReason(err)
	invalidSenderKey := line.IsInvalidSenderKey(err)
	needsFullE2EELogin := invalidSenderKey
	lc.missingE2EEKeyMu.Lock()
	if lc.UserLogin.UserLogin != nil {
		if meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata); ok {
			if invalidSenderKey {
				meta.ForceFullE2EELogin = true
				meta.Certificate = ""
			}
			needsFullE2EELogin = meta.ForceFullE2EELogin
			if logoutCode != 0 {
				meta.LogoutCode, meta.LogoutReason = logoutCode, logoutReason
			}
			logoutCode, logoutReason = meta.LogoutCode, meta.LogoutReason
		}
	}
	lc.missingE2EEKeyMu.Unlock()
	stateError := status.BridgeStateErrorCode("line-logged-out")
	stateMessage := lineLogoutMessage(logoutCode, logoutReason)
	if expired {
		stateError, stateMessage = "line-token-expired", ""
	}
	if needsFullE2EELogin {
		stateError = "line-e2ee-key-missing"
		stateMessage = lineMissingE2EEKeyMessage
	}
	lc.saveSessionInvalidated(ctx, expired)
	if sendState && lc.UserLogin.Bridge != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).
			Int("logout_code", logoutCode).
			Str("logout_reason", logoutReason).
			Msg("LINE session invalidated; marking login bad credentials")
	}
	if sendState && lc.UserLogin.BridgeState != nil {
		info := map[string]any{"go_error": err.Error()}
		if logoutCode != 0 {
			info["line_error_code"] = logoutCode
			info["line_error_reason"] = logoutReason
		}
		lc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      stateError,
			Message:    stateMessage,
			UserAction: status.UserActionRelogin,
			Info:       info,
		})
	}
	lc.cancelActiveRun()
}

func lineLogoutMessage(code int, reason string) string {
	const reconnect = " Click Reconnect in Beeper to reconnect LINE."
	switch {
	case code == line.TalkExceptionNotAuthorizedDevice && reason == "AUTHENTICATION_DIVESTED_BY_OTHER_DEVICE":
		return "LINE logged this session out because you logged in to LINE on another PC." + reconnect
	case code == line.TalkExceptionNotAuthorizedDevice && reason == "IDENTIFY_MODIFIED":
		return "LINE logged this session out because the account's email or password changed." + reconnect
	case code == line.TalkExceptionNotAuthorizedDevice && reason == "REVOKE":
		return "LINE logged this session out because it was blocked from your phone." + reconnect
	case code == line.TalkExceptionNotAuthorizedDevice && reason == "EXPIRED":
		return "LINE logged this session out after a long period of inactivity." + reconnect
	case code == line.TalkExceptionNotAuthorizedDevice && reason == "DEVICE_LOSE":
		return "LINE needs you to verify your account. Log in to LINE on your phone with your registered email, then click Reconnect in Beeper."
	case code == line.TalkExceptionNotAvailableUser && reason == "DELETED_ACCOUNT":
		return "LINE logged this session out because the LINE account was deleted."
	}
	return "LINE logged this session out." + reconnect
}

func (lc *LineClient) sendConnectedStateIfCurrent(ctx context.Context) bool {
	// Serialize the final startup state with forced logout and token recovery.
	// Whichever transition gets this lock last determines the visible state.
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	lc.missingE2EEKeyMu.Lock()
	defer lc.missingE2EEKeyMu.Unlock()
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() || !lc.hasAccessToken() {
		return false
	}
	if meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata); ok && meta.ForceFullE2EELogin {
		lc.missingE2EEKeyMarked = true
		lc.UserLogin.Bridge.Log.Warn().Msg("LINE login still needs a full reconnect to refresh E2EE keys")
		lc.sendMissingE2EEKeyState()
		return true
	}
	return lc.sendConnectedStateLocked(ctx)
}

func (lc *LineClient) sendConnectedStateLocked(ctx context.Context) bool {
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() || !lc.hasAccessToken() {
		return false
	}
	lc.UserLogin.Bridge.Log.Info().Int("token_len", len(lc.getAccessToken())).Msg("LINE client connected; notifying bridge")
	lc.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateConnected,
	})
	return true
}

// SSE reconnects must not replace the relogin prompt sent by markMissingE2EEKey.
func (lc *LineClient) sendSSEConnectedIfCurrent(ctx context.Context) bool {
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	lc.missingE2EEKeyMu.Lock()
	defer lc.missingE2EEKeyMu.Unlock()
	if lc.missingE2EEKeyMarked {
		return false
	}
	return lc.sendConnectedStateLocked(ctx)
}

func (lc *LineClient) sendSSEDisconnectedIfCurrent(ctx context.Context, err error) bool {
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	lc.missingE2EEKeyMu.Lock()
	defer lc.missingE2EEKeyMu.Unlock()
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() || lc.missingE2EEKeyMarked || lc.UserLogin.BridgeState == nil {
		return false
	}
	lc.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateTransientDisconnect,
		Error:      "line-sse-disconnected",
		Info:       map[string]any{"go_error": err.Error()},
	})
	return true
}

func (lc *LineClient) saveSessionInvalidated(ctx context.Context, expired bool) {
	if lc.UserLogin == nil || lc.UserLogin.UserLogin == nil {
		return
	}
	meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata)
	if !ok {
		return
	}
	meta.AccessToken = ""
	meta.SessionInvalidated = true
	meta.SessionExpired = expired
	if err := lc.UserLogin.Save(ctx); err != nil && lc.UserLogin.Bridge != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to save LINE session invalidation")
	}
}

func (lc *LineClient) markMissingE2EEKey(ctx context.Context, err error) {
	if isTerminalCryptoError(err) || !errors.Is(err, e2ee.ErrMissingOwnPrivateKey) || lc.UserLogin == nil {
		return
	}
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	lc.markMissingE2EEKeyLocked(ctx, err)
}

func (lc *LineClient) markMissingE2EEKeyLocked(ctx context.Context, err error) {
	if isTerminalCryptoError(err) || !errors.Is(err, e2ee.ErrMissingOwnPrivateKey) || lc.UserLogin == nil {
		return
	}
	if lc.recoveryStopped || lc.superseded.Load() || lc.isSessionInvalidated() {
		return
	}
	mgr := lc.e2eeManager()
	var missingKey *e2ee.MissingOwnKeyError
	if errors.As(err, &missingKey) && mgr != nil && lc.isRetiredOwnKey(missingKey.KeyID) {
		return
	}
	lc.missingE2EEKeyMu.Lock()
	if lc.missingE2EEKeyMarked {
		lc.missingE2EEKeyMu.Unlock()
		return
	}
	lc.missingE2EEKeyMarked = true
	needsSave := false
	var ownKeyIDs []int
	var loginKeyID string
	if meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata); ok {
		ownKeyIDs = exportedKeyIDs(meta.ExportedKeyMap)
		loginKeyID = meta.E2EEKeyID
		needsSave = !meta.ForceFullE2EELogin || meta.Certificate != ""
		meta.ForceFullE2EELogin = true
		meta.Certificate = ""
	}
	lc.missingE2EEKeyMu.Unlock()
	if needsSave {
		if errSave := lc.UserLogin.Save(context.WithoutCancel(ctx)); errSave != nil && lc.UserLogin.Bridge != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(errSave).Msg("Failed to save LINE E2EE reconnect requirement")
		}
	}
	if lc.UserLogin.Bridge != nil {
		evt := lc.UserLogin.Bridge.Log.Warn().Err(err).
			Ints("own_key_ids", ownKeyIDs).
			Str("login_key_id", loginKeyID)
		if mgr != nil {
			if ownKeyID, _, errKey := mgr.MyKeyIDs(); errKey == nil {
				evt = evt.Int("own_key_id", ownKeyID)
			}
		}
		evt.Msg("LINE E2EE private key missing; marking login for full reconnect")
	}
	lc.sendMissingE2EEKeyState()
}

func (lc *LineClient) sendMissingE2EEKeyState() {
	lc.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateBadCredentials,
		Error:      "line-e2ee-key-missing",
		Message:    lineMissingE2EEKeyMessage,
		UserAction: status.UserActionRelogin,
	})
}

func (lc *LineClient) applyRefreshedLoginE2EEKeys(meta *UserLoginMetadata, res *line.LoginResult, exported map[string]string) {
	lc.missingE2EEKeyMu.Lock()
	defer lc.missingE2EEKeyMu.Unlock()
	applyExportedLoginE2EEKeys(meta, res, exported)
	lc.missingE2EEKeyMarked = false
}

// recoverToken attempts to restore a valid session by refreshing the access token.
func (lc *LineClient) recoverToken(ctx context.Context) error {
	return lc.recoverTokenWith(ctx, lc.refreshAndSave)
}

func (lc *LineClient) recoverTokenWith(ctx context.Context, refresh func(context.Context) error) error {
	return lc.runTokenRecovery(ctx, func(ctx context.Context) error {
		if err := refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		lc.UserLogin.Bridge.Log.Info().Msg("Token recovered via refresh")
		return nil
	})
}

func (lc *LineClient) runTokenRecovery(ctx context.Context, recover func(context.Context) error) error {
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if lc.recoveryStopped || lc.superseded.Load() {
		return errLineClientSuperseded
	}
	if lc.isSessionInvalidated() {
		return errLineSessionInvalidated
	}

	if !lc.recoverTime.IsZero() && time.Since(lc.recoverTime) < recentTokenRecoveryWindow {
		return nil
	}
	if time.Now().Before(lc.recoverRetryAt) {
		return fmt.Errorf("waiting to retry LINE token recovery: %w", lc.recoverErr)
	}

	if err := recover(ctx); err != nil {
		if ctx.Err() == nil {
			lc.recoverErr = err
			lc.recoverRetryAt = time.Now().Add(lc.recoverBackoff.next())
		}
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if lc.superseded.Load() {
		return errLineClientSuperseded
	}
	if lc.isSessionInvalidated() {
		return errLineSessionInvalidated
	}
	lc.recoverBackoff.reset()
	lc.recoverErr = nil
	lc.recoverRetryAt = time.Time{}
	lc.recoverTime = time.Now()
	return nil
}

func (lc *LineClient) Connect(ctx context.Context) {
	ctx, run, started := lc.beginRun(ctx)
	if !started {
		return
	}
	handedOff := false
	workersStarted := false
	defer func() {
		if !handedOff {
			lc.finishStartup(run, workersStarted)
		}
	}()

	lc.cacheMu.Lock()
	if lc.peerKeys == nil {
		lc.peerKeys = make(map[string]peerKeyInfo)
	}
	if lc.blockedUsers == nil {
		lc.blockedUsers = make(map[string]bool)
	}
	if lc.contactCache == nil {
		lc.contactCache = make(map[string]cachedContact)
	}
	if lc.groupMemberCache == nil {
		lc.groupMemberCache = make(map[string][]string)
	}
	if lc.knownMemberChatMIDs == nil {
		lc.knownMemberChatMIDs = make(map[string]struct{})
	}
	lc.cacheMu.Unlock()
	lc.reqSeqMu.Lock()
	if lc.sentReqSeqs == nil {
		lc.sentReqSeqs = make(map[int]time.Time)
	}
	lc.reqSeqMu.Unlock()

	if lc.Mid == "" {
		if meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata); ok {
			lc.Mid = meta.Mid
		}
	}
	if !lc.hasAccessToken() {
		if lc.isSessionInvalidated() {
			meta, _ := lc.UserLogin.Metadata.(*UserLoginMetadata)
			lc.recoverMu.Lock()
			lc.invalidateSessionLocked(ctx, errLineSessionInvalidated, meta != nil && meta.SessionExpired)
			lc.recoverMu.Unlock()
			return
		}
		if err := lc.runTokenRecovery(ctx, lc.tryLogin); err != nil {
			if ctx.Err() != nil || lc.superseded.Load() || errors.Is(err, errLineSessionInvalidated) {
				return
			}
			if lc.isLoggedOut(err) {
				lc.markLoggedOutByOtherClient(ctx, err)
				return
			}
			lc.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      "line-login-failed",
				Info:       map[string]any{"go_error": err.Error()},
				UserAction: status.UserActionRelogin,
			})
			return
		}
	}

	// Verify the token is still valid before proceeding
	if tokenErr := lc.ensureValidToken(ctx); tokenErr != nil {
		if ctx.Err() == nil && lc.isLoggedOut(tokenErr) {
			lc.markLoggedOutByOtherClient(ctx, tokenErr)
		}
		if ctx.Err() != nil || lc.isSessionInvalidated() {
			return
		}
		if lc.shouldWaitForToken(tokenErr) {
			if !lc.sendSSEDisconnectedIfCurrent(ctx, tokenErr) {
				return
			}
			lc.UserLogin.Bridge.Log.Warn().Err(tokenErr).Msg("Failed to verify LINE token, retrying before starting the session")
			// Startup work below runs once per connection, so it waits for a working
			// token instead of running against a failing one. Connect itself returns so
			// other logins aren't held up.
			handedOff = true
			go func() {
				lc.finishStartup(run, lc.waitForValidToken(ctx) && lc.startSession(ctx))
			}()
			return
		}
		lc.UserLogin.Bridge.Log.Warn().Err(tokenErr).Msg("Failed to verify LINE token, starting anyway")
	}
	workersStarted = lc.startSession(ctx)
}

func (lc *LineClient) shouldWaitForToken(err error) bool {
	return lc.isTokenError(err) || isTransientLineError(err)
}

func (lc *LineClient) finishStartup(run *lineClientRun, workersStarted bool) {
	if !workersStarted {
		lc.closeE2EE()
		run.cancel()
	}
	lc.wg.Done()
}

func (lc *LineClient) waitForValidToken(ctx context.Context) bool {
	var backoff reconnectBackoff
	for waitForSSEReconnect(ctx, backoff.next()) {
		err := lc.ensureValidToken(ctx)
		switch {
		case err == nil:
			return true
		case ctx.Err() != nil:
			return false
		case lc.isLoggedOut(err):
			lc.markLoggedOutByOtherClient(ctx, err)
			return false
		case lc.isSessionInvalidated():
			return false
		case !lc.shouldWaitForToken(err):
			lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to verify LINE token, starting anyway")
			return true
		}
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Still failing to verify LINE token, retrying")
	}
	return false
}

func (lc *LineClient) startSession(ctx context.Context) bool {
	// LINE Chrome disables mobile notifications while its session is active by
	// default. Explicitly clear that setting once per bridge connection so the
	// user's phone continues receiving notifications.
	lc.configurePhoneNotifications(ctx)
	if ctx.Err() != nil {
		return false
	}
	lc.syncRemoteProfile(ctx)
	if ctx.Err() != nil {
		return false
	}

	meta, _ := lc.UserLogin.Metadata.(*UserLoginMetadata)
	mgr, err := lc.initE2EE(meta)
	if err != nil {
		if errors.Is(err, errLineClientSuperseded) || ctx.Err() != nil || lc.superseded.Load() {
			return false
		}
		lc.UserLogin.Bridge.Log.Err(err).Msg("Failed to init E2EE manager")
		lc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      "line-e2ee-init-failed",
			Info:       map[string]any{"go_error": err.Error()},
		})
		return false
	} else {
		if meta != nil && len(meta.ExportedKeyMap) > 0 {
			if _, _, errKey := mgr.MyKeyIDs(); errKey != nil && !isTerminalCryptoError(errKey) {
				if err := mgr.LoadMyKeyFromExportedMap(meta.ExportedKeyMap); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to load E2EE key from DB metadata")
				} else {
					lc.UserLogin.Bridge.Log.Info().Int("exported_keys", len(meta.ExportedKeyMap)).Msg("Loaded E2EE key from DB metadata")
				}
			}
		}
		if ctx.Err() != nil {
			return false
		}
		var noE2EEErr error
		if lc.noE2EE.Load() {
			_, noE2EEErr = lc.callLine(ctx, func(client *line.Client) error {
				return lc.verifyNoE2EE(ctx, client)
			})
		}
		lc.recoverMu.Lock()
		_, _, keyErr := mgr.MyKeyIDs()
		if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() || !lc.hasAccessToken() {
			lc.recoverMu.Unlock()
			return false
		}
		if isTerminalCryptoError(keyErr) {
			lc.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateUnknownError,
				Error:      "line-e2ee-init-failed",
				Info:       map[string]any{"go_error": keyErr.Error()},
			})
			lc.recoverMu.Unlock()
			return false
		}
		if lc.noE2EE.Load() && noE2EEErr != nil {
			if errors.Is(noE2EEErr, e2ee.ErrMissingOwnPrivateKey) {
				lc.markMissingE2EEKeyLocked(ctx, noE2EEErr)
			} else {
				lc.UserLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateUnknownError,
					Error:      "line-e2ee-init-failed",
					Info:       map[string]any{"go_error": noE2EEErr.Error()},
				})
				lc.recoverMu.Unlock()
				return false
			}
		}
		if keyErr != nil && !lc.noE2EE.Load() {
			lc.markMissingE2EEKeyLocked(ctx, fmt.Errorf("%w: %w", e2ee.ErrMissingOwnPrivateKey, keyErr))
		}
		lc.recoverMu.Unlock()
	}
	if ctx.Err() != nil || !lc.sendConnectedStateIfCurrent(ctx) {
		return false
	}

	// Seed the last-known block list before fetching a fresh copy, so a
	// transient LINE API failure doesn't reopen intentionally blocked DMs.
	lc.cacheMu.Lock()
	for mid := range lc.metadataBlockedContacts() {
		lc.blockedUsers[mid] = true
	}
	lc.cacheMu.Unlock()

	// Fetch initial blocked contacts list before starting sync loops.
	if newlyUnblocked, err := lc.refreshBlockedContacts(ctx); err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to fetch blocked contacts, continuing with last known block list")
	} else {
		for _, mid := range newlyUnblocked {
			lc.queueUnblockedDMRestore(ctx, mid, "startup")
		}
	}

	localRev, ok := lc.seedLocalRevision(ctx)
	if !ok {
		return false
	}
	bgWork := lc.prepareStartupSync(ctx, true)
	if ctx.Err() != nil {
		return false
	}

	lc.scheduleBackgroundSync(ctx, bgWork)
	lc.wg.Add(2)
	go lc.pollLoopFrom(ctx, localRev)
	go lc.pollMessageBoxRemovals(ctx)
	return true
}

func (lc *LineClient) verifyReloginProfile(ctx context.Context, accessToken string) (*line.Profile, error) {
	for attempt := 1; ; attempt++ {
		profile, err := lc.newAPIClient(accessToken).GetProfileContext(ctx)
		if err == nil || attempt >= 3 || !isTransientLineError(err) {
			return profile, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
	}
}

func (lc *LineClient) tryLogin(ctx context.Context) error {
	var email, password, certificate string
	if meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata); ok {
		email = meta.Email
		password = meta.Password
		certificate = meta.Certificate
	}

	if email == "" || password == "" {
		if lc.UserLogin.Bridge != nil {
			if network, ok := lc.UserLogin.Bridge.Network.(*LineConnector); ok && network.Config.QRLogin {
				return errLineQRLoginRequired
			}
		}
		return fmt.Errorf("no stored credentials available for re-login")
	}

	lc.UserLogin.Bridge.Log.Info().
		Str("email", email).
		Bool("has_certificate", certificate != "").
		Msg("Attempting to login with email/password...")
	res, err := loginWithCredentialsContext(ctx, lc.legyHTTP, email, password, certificate)
	if res != nil {
		defer res.Attempt.Close()
	}
	if err != nil {
		return fmt.Errorf("login failed: %w", err)
	}
	if !validLoginProducer(res) {
		return errors.New("missing LINE login producer")
	}
	if res.AuthToken == "" {
		// No usable verifier means LINE didn't engage the PIN-based flow.
		// Bail out before emitting a misleading "PIN required" bridge state —
		// the locally-generated PIN here was never sent to LINE and is useless.
		if res.Verifier == "" {
			return fmt.Errorf("login requires interaction but no verifier returned")
		}

		pin := res.Pin
		if res.PinCode != "" {
			pin = res.PinCode
		}
		if pin != "" {
			lc.UserLogin.Bridge.Log.Warn().Msg("PIN verification required — check your LINE mobile app to complete re-login")
			// Send the PIN via bridge state so the user sees it in their Matrix client
			lc.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateConnecting,
				Error:      "line-pin-required",
				Message:    fmt.Sprintf("Enter this PIN on your LINE mobile app: %s", pin),
				UserAction: status.UserActionRelogin,
			})
		}

		lc.UserLogin.Bridge.Log.Info().Msg("Waiting for PIN verification on mobile device...")
		waitClient := lc.newAPIClient("")
		waitClient.LoginAttempt = res.Attempt
		waitRes, err := waitClient.WaitForLogin(res.Verifier, res.NoE2EE)
		if err != nil {
			return fmt.Errorf("%w: %w", errLinePINNotVerified, err)
		}
		if waitRes.AuthToken == "" {
			return fmt.Errorf("PIN verification completed but no auth token received")
		}
		// Replace res with the verified result
		res = waitRes
	}
	accessToken := res.AuthToken
	refreshToken := ""
	if res.TokenV3IssueResult != nil {
		if res.TokenV3IssueResult.AccessToken != "" {
			accessToken = res.TokenV3IssueResult.AccessToken
		}
		if res.TokenV3IssueResult.RefreshToken != "" {
			refreshToken = res.TokenV3IssueResult.RefreshToken
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if lc.superseded.Load() {
		return errLineClientSuperseded
	}
	if res.Attempt != nil {
		profile, err := lc.verifyReloginProfile(ctx, accessToken)
		if err != nil {
			return fmt.Errorf("verify re-login account: %w", err)
		}
		if profile.Mid == "" || profile.Mid != string(lc.UserLogin.ID) ||
			(lc.Mid != "" && profile.Mid != lc.Mid) || (res.Mid != "" && profile.Mid != res.Mid) {
			return errors.New("re-login account does not match active LINE account")
		}
		res.Mid = profile.Mid
	}
	meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata)
	if !ok {
		return errors.New("missing LINE login metadata")
	}
	if res.Attempt != nil && meta.Mid != "" && res.Mid != meta.Mid {
		return errors.New("re-login account does not match stored LINE account")
	}
	staged := *meta
	staged.AccessToken = accessToken
	if refreshToken != "" {
		staged.RefreshToken = refreshToken
	}
	staged.SessionInvalidated = false
	staged.NoE2EE = res.NoE2EE
	staged.LogoutCode, staged.LogoutReason = 0, ""
	if res.Mid != "" {
		staged.Mid = res.Mid
	}
	if res.Certificate != "" {
		staged.Certificate = res.Certificate
	}
	mgr, exported, keyErr := exportLoginE2EEKeys(res, lc.newAPIClient(accessToken))
	if mgr != nil {
		defer mgr.Close()
		if res.Mid != "" && res.Mid == string(lc.UserLogin.ID) {
			exported = mergeLoginKeyMaps(meta.ExportedKeyMap, exported)
		}
		if err := mgr.LoadMyKeyFromExportedMap(exported); err != nil {
			keyErr = fmt.Errorf("validate recovered E2EE keys: %w", err)
		} else {
			applyExportedLoginE2EEKeys(&staged, res, exported)
		}
	}
	if keyErr != nil {
		if isTerminalCryptoError(keyErr) || errors.Is(keyErr, context.Canceled) || res.Mid != string(lc.UserLogin.ID) || res.Mid != meta.Mid || !shouldPreserveExistingE2EEKeys(false, meta) {
			return fmt.Errorf("refresh re-login E2EE keys: %w", keyErr)
		}
		mgr = nil
		lc.UserLogin.Bridge.Log.Warn().Err(keyErr).Msg("Re-login: failed to refresh E2EE keys; using existing keys")
	}
	lc.runMu.Lock()
	defer lc.runMu.Unlock()
	if err := lc.admitRecoveredLogin(ctx, res); err != nil {
		return err
	}
	activeE2EE := lc.e2eeManager()
	if keyErr != nil && activeE2EE != nil {
		if _, _, err := activeE2EE.MyKeyIDs(); err != nil {
			return fmt.Errorf("preserve active E2EE keys: %w", err)
		}
	}
	if mgr != nil && activeE2EE != nil {
		if err := activeE2EE.LoadMyKeyFromExportedMap(exported); err != nil {
			return fmt.Errorf("load recovered E2EE keys: %w", err)
		}
		if err := lc.admitRecoveredLogin(ctx, res); err != nil {
			return err
		}
	}
	lc.missingE2EEKeyMu.Lock()
	defer lc.missingE2EEKeyMu.Unlock()
	// The operation stream may have saved a newer revision while recovery ran.
	staged.OpRevision, staged.LastOpRevisionAt = meta.OpRevision, meta.LastOpRevisionAt
	previous := *meta
	*meta = staged
	if err := lc.UserLogin.Save(ctx); err != nil {
		*meta = previous
		return fmt.Errorf("save recovered LINE login: %w", err)
	}
	lc.noE2EE.Store(staged.NoE2EE)
	lc.setTokens(accessToken, refreshToken)
	lc.Mid = staged.Mid
	lc.obsTokenCache.Invalidate()
	if mgr != nil {
		lc.missingE2EEKeyMarked = false
	}

	lc.UserLogin.Bridge.Log.Info().Msg("Login successful!")
	return nil
}

func (lc *LineClient) admitRecoveredLogin(ctx context.Context, res *line.LoginResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if res.Attempt != nil {
		if err := res.Attempt.Context.Err(); err != nil {
			return err
		}
	}
	if lc.superseded.Load() || lc.stopped || lc.recoveryStopped {
		return errLineClientSuperseded
	}
	if lc.isSessionInvalidated() {
		return errLineSessionInvalidated
	}
	return nil
}

func (lc *LineClient) refreshLoginE2EEKeys(res *line.LoginResult, meta *UserLoginMetadata, client *line.Client) error {
	if res.EncryptedKeyChain == "" || res.E2EEPublicKey == "" {
		return nil
	}
	mgr, exported, err := exportLoginE2EEKeys(res, client)
	if err != nil {
		return err
	}
	defer mgr.Close()
	if res.Attempt != nil && res.Attempt.Context.Err() != nil {
		return res.Attempt.Context.Err()
	}
	if lc.superseded.Load() {
		return errLineClientSuperseded
	}
	if res.Mid != "" && res.Mid == meta.Mid && lc.UserLogin != nil && res.Mid == string(lc.UserLogin.ID) {
		exported = mergeLoginKeyMaps(meta.ExportedKeyMap, exported)
	}

	if activeE2EE := lc.e2eeManager(); activeE2EE != nil {
		if err := activeE2EE.LoadMyKeyFromExportedMap(exported); err != nil {
			return fmt.Errorf("load exported keys into active E2EE manager: %w", err)
		}
	}
	if res.Attempt != nil && res.Attempt.Context.Err() != nil {
		return res.Attempt.Context.Err()
	}
	if lc.superseded.Load() {
		return errLineClientSuperseded
	}
	lc.applyRefreshedLoginE2EEKeys(meta, res, exported)
	lc.UserLogin.Bridge.Log.Info().Int("keys", len(exported)).Msg("Refreshed E2EE keys after re-login")
	return nil
}

func (lc *LineClient) ensureValidToken(ctx context.Context) error {
	_, _, err := callLineWithRecovery(ctx, nil, lineCallDeps[*line.Profile]{
		newClient:   func() *line.Client { return lc.newClient() },
		recover:     lc.recoverSessionAfterAuthError,
		isAuthError: lc.isTokenError,
		beforeCall:  func() error { return lc.checkLineCall(ctx) },
		call: func(client *line.Client) (*line.Profile, error) {
			return getProfile(ctx, client)
		},
	})
	return err
}

func (lc *LineClient) Disconnect() {
	// Disconnect is terminal for this NetworkAPI instance. Framework reconnects
	// create a replacement client, so late handlers on this one must not mutate
	// the shared UserLogin or start token recovery.
	lc.superseded.Store(true)
	lc.runMu.Lock()
	lc.stopped = true
	if lc.stopCancel != nil {
		lc.stopCancel()
	}
	run := lc.activeRun
	if run != nil {
		run.cancel()
	}
	lc.runMu.Unlock()
	lc.wg.Wait()
	// markLoggedOutByOtherClient and token recovery both hold recoverMu while
	// applying/persisting session state. Drain any call that began before the
	// superseded flag was visible before a replacement installs new metadata.
	lc.recoverMu.Lock()
	lc.recoveryStopped = true
	lc.closeE2EE()
	lc.recoverMu.Unlock()
	if lc.HTTPClient != nil {
		lc.HTTPClient.CloseIdleConnections()
	}
	if lc.legyHTTP != nil {
		lc.legyHTTP.CloseIdleConnections()
	}
}

func (lc *LineClient) IsLoggedIn() bool { return lc.hasAccessToken() }

func (lc *LineClient) GetUserID() networkid.UserID {
	return makeUserID(lc.Mid)
}

func (lc *LineClient) LogoutRemote(ctx context.Context) {
	lc.Disconnect()
	token := lc.getAccessToken()
	if token == "" {
		return
	}
	if err := lc.newClientWithToken(token).Logout(ctx); err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to log out of LINE")
	}
}

func (lc *LineClient) midOrFallback() string {
	if lc.Mid != "" {
		return lc.Mid
	}
	return string(lc.UserLogin.ID)
}

func (lc *LineClient) isOwnMid(mid string) bool {
	return mid == lc.Mid || mid == string(lc.UserLogin.ID)
}

func makeUserID(userID string) networkid.UserID { return networkid.UserID(userID) }

func makePortalID(userID string) networkid.PortalID { return networkid.PortalID(userID) }

func guessToType(mid string) ToType {
	if strings.HasPrefix(strings.ToLower(mid), "c") {
		return ToGroup
	}
	if strings.HasPrefix(strings.ToLower(mid), "r") {
		return ToRoom
	}
	return ToUser
}
