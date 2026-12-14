package connector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"

	"github.com/beeper/line/pkg/line"
)

func newPeerKeyTestClient() *LineClient {
	return &LineClient{
		AccessToken: "access",
		UserLogin: &bridgev2.UserLogin{
			Bridge: &bridgev2.Bridge{Log: zerolog.New(io.Discard)},
		},
	}
}

func TestEnsurePeerKeyRecoversAndRetriesRefreshRequired(t *testing.T) {
	oldNewClient := newLineAPIClient
	oldNegotiate := negotiateE2EEPublicKeyWithClient
	oldRecover := recoverLineToken
	t.Cleanup(func() {
		newLineAPIClient = oldNewClient
		negotiateE2EEPublicKeyWithClient = oldNegotiate
		recoverLineToken = oldRecover
	})

	var newClientCalls int
	newLineAPIClient = func(token string) *line.Client {
		newClientCalls++
		return line.NewClient(token)
	}

	var negotiateCalls int
	negotiateE2EEPublicKeyWithClient = func(*line.Client, string) (*line.E2EEPublicKey, error) {
		negotiateCalls++
		if negotiateCalls == 1 {
			return nil, errAuthRequired
		}
		return &line.E2EEPublicKey{
			KeyID:     json.Number("42"),
			PublicKey: "peer-public-key",
		}, nil
	}

	var recoverCalls int
	recoverLineToken = func(*LineClient, context.Context) error {
		recoverCalls++
		return nil
	}

	lc := newPeerKeyTestClient()
	keyID, publicKey, err := lc.ensurePeerKey(context.Background(), "peer-mid")
	if err != nil {
		t.Fatalf("ensurePeerKey returned error: %v", err)
	}
	if keyID != 42 || publicKey != "peer-public-key" {
		t.Fatalf("ensurePeerKey returned keyID=%d publicKey=%q", keyID, publicKey)
	}
	if negotiateCalls != 2 {
		t.Fatalf("negotiate calls = %d, want 2", negotiateCalls)
	}
	if recoverCalls != 1 {
		t.Fatalf("recovery calls = %d, want 1", recoverCalls)
	}
	if newClientCalls != 2 {
		t.Fatalf("new clients = %d, want 2", newClientCalls)
	}
}

func TestEnsurePeerKeyByIDRecoversAndRetriesRefreshRequired(t *testing.T) {
	oldNewClient := newLineAPIClient
	oldGetKey := getE2EEPublicKeyWithClient
	oldRecover := recoverLineToken
	t.Cleanup(func() {
		newLineAPIClient = oldNewClient
		getE2EEPublicKeyWithClient = oldGetKey
		recoverLineToken = oldRecover
	})

	var newClientCalls int
	newLineAPIClient = func(token string) *line.Client {
		newClientCalls++
		return line.NewClient(token)
	}

	var getKeyCalls int
	getE2EEPublicKeyWithClient = func(*line.Client, string, int, int) (*line.E2EEPublicKey, error) {
		getKeyCalls++
		if getKeyCalls == 1 {
			return nil, errAuthRequired
		}
		return &line.E2EEPublicKey{
			KeyID:     json.Number("5910969"),
			PublicKey: "specific-peer-public-key",
		}, nil
	}

	var recoverCalls int
	recoverLineToken = func(*LineClient, context.Context) error {
		recoverCalls++
		return nil
	}

	lc := newPeerKeyTestClient()
	keyID, publicKey, err := lc.ensurePeerKeyByID(context.Background(), "peer-mid", 5910969)
	if err != nil {
		t.Fatalf("ensurePeerKeyByID returned error: %v", err)
	}
	if keyID != 5910969 || publicKey != "specific-peer-public-key" {
		t.Fatalf("ensurePeerKeyByID returned keyID=%d publicKey=%q", keyID, publicKey)
	}
	if getKeyCalls != 2 {
		t.Fatalf("get key calls = %d, want 2", getKeyCalls)
	}
	if recoverCalls != 1 {
		t.Fatalf("recovery calls = %d, want 1", recoverCalls)
	}
	if newClientCalls != 2 {
		t.Fatalf("new clients = %d, want 2", newClientCalls)
	}
}

func TestEnsurePeerKeyCachesNoUsablePublicKeyWithoutRecovery(t *testing.T) {
	oldNegotiate := negotiateE2EEPublicKeyWithClient
	oldRecover := recoverLineToken
	t.Cleanup(func() {
		negotiateE2EEPublicKeyWithClient = oldNegotiate
		recoverLineToken = oldRecover
	})

	var negotiateCalls int
	negotiateE2EEPublicKeyWithClient = func(*line.Client, string) (*line.E2EEPublicKey, error) {
		negotiateCalls++
		return nil, line.ErrNoUsableE2EEPublicKey
	}
	recoverLineToken = func(*LineClient, context.Context) error {
		t.Fatal("recovery should not be called for no-usable-public-key errors")
		return nil
	}

	lc := newPeerKeyTestClient()
	_, _, err := lc.ensurePeerKey(context.Background(), "peer-mid")
	if !errors.Is(err, line.ErrNoUsableE2EEPublicKey) {
		t.Fatalf("ensurePeerKey error = %v, want ErrNoUsableE2EEPublicKey", err)
	}

	_, _, err = lc.ensurePeerKey(context.Background(), "peer-mid")
	if !errors.Is(err, line.ErrNoUsableE2EEPublicKey) {
		t.Fatalf("cached ensurePeerKey error = %v, want ErrNoUsableE2EEPublicKey", err)
	}
	if negotiateCalls != 1 {
		t.Fatalf("negotiate calls = %d, want cached negative lookup", negotiateCalls)
	}
}

func TestIsUserMIDAcceptsWirePrefixCasing(t *testing.T) {
	tests := map[string]bool{
		"U-peer": true,
		"u-peer": true,
		"C-chat": false,
		"R-room": false,
		"":       false,
		"U":      false,
	}
	for mid, want := range tests {
		if got := isUserMID(mid); got != want {
			t.Errorf("isUserMID(%q) = %t, want %t", mid, got, want)
		}
	}
}

func TestCacheGroupMemberMIDsPreservesRicherList(t *testing.T) {
	lc := newPeerKeyTestClient()
	lc.groupMemberCache = map[string][]string{
		"C-group": {"U-self", "U-peer"},
	}

	lc.cacheGroupMemberMIDs("C-group", []string{"U-self"})

	got := lc.groupMemberCache["C-group"]
	if len(got) != 2 || got[0] != "U-self" || got[1] != "U-peer" {
		t.Fatalf("cached members = %v, want richer prior list", got)
	}
}

func TestGroupKeyFetchErrorAllowsLatestKeyPlaintextFallback(t *testing.T) {
	err := groupKeyFetchError(0, errNotMember)

	if !errors.Is(err, line.ErrNoUsableE2EEGroupKey) {
		t.Fatalf("error = %v, want ErrNoUsableE2EEGroupKey", err)
	}
	if !errors.Is(err, errNotMember) {
		t.Fatalf("error = %v, want not-member error to remain wrapped", err)
	}
}

func TestGroupKeyFetchErrorPreservesSpecificKeyMembershipError(t *testing.T) {
	err := groupKeyFetchError(123, errNotMember)

	if !errors.Is(err, errNotMember) {
		t.Fatalf("error = %v, want original not-member error", err)
	}
	if errors.Is(err, line.ErrNoUsableE2EEGroupKey) {
		t.Fatalf("error = %v, specific group key lookup must not allow plaintext fallback", err)
	}
}

func TestRegisterGroupKeyAllowsPlaintextFallbackWithoutE2EE(t *testing.T) {
	lc := newPeerKeyTestClient()
	lc.Mid = "U-self"

	err := lc.registerGroupKey(context.Background(), "C-group")
	if !errors.Is(err, line.ErrNoUsableE2EEGroupKey) {
		t.Fatalf("error = %v, want ErrNoUsableE2EEGroupKey", err)
	}
}

func TestEnsurePeerKeyByIDDoesNotOverwriteActivePeerKey(t *testing.T) {
	oldNegotiate := negotiateE2EEPublicKeyWithClient
	oldGetKey := getE2EEPublicKeyWithClient
	t.Cleanup(func() {
		negotiateE2EEPublicKeyWithClient = oldNegotiate
		getE2EEPublicKeyWithClient = oldGetKey
	})

	var negotiateCalls int
	negotiateE2EEPublicKeyWithClient = func(*line.Client, string) (*line.E2EEPublicKey, error) {
		negotiateCalls++
		return &line.E2EEPublicKey{
			KeyID:     json.Number("200"),
			PublicKey: "current-peer-key",
		}, nil
	}

	var getKeyCalls int
	getE2EEPublicKeyWithClient = func(*line.Client, string, int, int) (*line.E2EEPublicKey, error) {
		getKeyCalls++
		return &line.E2EEPublicKey{
			KeyID:     json.Number("100"),
			PublicKey: "historical-peer-key",
		}, nil
	}

	lc := newPeerKeyTestClient()

	keyID, pub, err := lc.ensurePeerKey(context.Background(), "peer-mid")
	if err != nil {
		t.Fatalf("ensurePeerKey returned error: %v", err)
	}
	if keyID != 200 || pub != "current-peer-key" {
		t.Fatalf("ensurePeerKey returned (%d, %q), want (200, %q)", keyID, pub, "current-peer-key")
	}

	histID, histPub, err := lc.ensurePeerKeyByID(context.Background(), "peer-mid", 100)
	if err != nil {
		t.Fatalf("ensurePeerKeyByID returned error: %v", err)
	}
	if histID != 100 || histPub != "historical-peer-key" {
		t.Fatalf("ensurePeerKeyByID returned (%d, %q), want (100, %q)", histID, histPub, "historical-peer-key")
	}

	// Second lookup of the same historical key ID must reuse peerKeysByID cache.
	histID2, histPub2, err := lc.ensurePeerKeyByID(context.Background(), "peer-mid", 100)
	if err != nil {
		t.Fatalf("second ensurePeerKeyByID returned error: %v", err)
	}
	if histID2 != 100 || histPub2 != "historical-peer-key" {
		t.Fatalf("second ensurePeerKeyByID returned (%d, %q), want (100, %q)", histID2, histPub2, "historical-peer-key")
	}
	if getKeyCalls != 1 {
		t.Fatalf("getE2EEPublicKey calls = %d, want 1", getKeyCalls)
	}

	// Active sending key must remain the negotiated key, not the historical one.
	keyID, pub, err = lc.ensurePeerKey(context.Background(), "peer-mid")
	if err != nil {
		t.Fatalf("second ensurePeerKey returned error: %v", err)
	}
	if keyID != 200 || pub != "current-peer-key" {
		t.Fatalf("ensurePeerKey after ensurePeerKeyByID returned (%d, %q), want (200, %q)", keyID, pub, "current-peer-key")
	}
	if negotiateCalls != 1 {
		t.Fatalf("negotiate calls = %d, want 1", negotiateCalls)
	}
}

func TestEnsurePeerKeyByIDBeforeEnsurePeerKeyDoesNotShadowNegotiation(t *testing.T) {
	oldNegotiate := negotiateE2EEPublicKeyWithClient
	oldGetKey := getE2EEPublicKeyWithClient
	t.Cleanup(func() {
		negotiateE2EEPublicKeyWithClient = oldNegotiate
		getE2EEPublicKeyWithClient = oldGetKey
	})

	var negotiateCalls int
	negotiateE2EEPublicKeyWithClient = func(*line.Client, string) (*line.E2EEPublicKey, error) {
		negotiateCalls++
		return &line.E2EEPublicKey{
			KeyID:     json.Number("200"),
			PublicKey: "current-peer-key",
		}, nil
	}

	getE2EEPublicKeyWithClient = func(*line.Client, string, int, int) (*line.E2EEPublicKey, error) {
		return &line.E2EEPublicKey{
			KeyID:     json.Number("100"),
			PublicKey: "historical-peer-key",
		}, nil
	}

	lc := newPeerKeyTestClient()

	// Simulate startup backfill decrypting an old message before any outgoing send.
	if _, _, err := lc.ensurePeerKeyByID(context.Background(), "peer-mid", 100); err != nil {
		t.Fatalf("ensurePeerKeyByID returned error: %v", err)
	}

	// Sending a new 1:1 message must still negotiate the peer's active key.
	keyID, pub, err := lc.ensurePeerKey(context.Background(), "peer-mid")
	if err != nil {
		t.Fatalf("ensurePeerKey returned error: %v", err)
	}
	if keyID != 200 || pub != "current-peer-key" {
		t.Fatalf("ensurePeerKey returned (%d, %q), want (200, %q)", keyID, pub, "current-peer-key")
	}
	if negotiateCalls != 1 {
		t.Fatalf("negotiate calls = %d, want 1", negotiateCalls)
	}
}
