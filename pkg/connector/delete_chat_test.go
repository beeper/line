package connector

import (
	"context"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/beeper/line/pkg/line"
	"github.com/beeper/line/pkg/thrift"
)

type deleteChatTestMatrix struct {
	bridgev2.MatrixConnector
}

func (*deleteChatTestMatrix) Init(*bridgev2.Bridge)         {}
func (*deleteChatTestMatrix) BotIntent() bridgev2.MatrixAPI { return nil }

func encodeTestMessageBoxesByIDsReply(t *testing.T, boxes map[string][]thrift.Field) []byte {
	t.Helper()
	entries := make([]thrift.MapEntry, 0, len(boxes))
	for mid, fields := range boxes {
		entries = append(entries, thrift.MapEntry{Key: mid, Value: fields})
	}
	resStruct := []thrift.Field{
		{
			ID:   1,
			Type: thrift.TypeMap,
			Value: thrift.Map{
				KeyType: thrift.TypeString,
				ValType: thrift.TypeStruct,
				Entries: entries,
			},
		},
	}
	payload, err := thrift.WriteCompactReply("getMessageBoxesByIds", 0, []thrift.Field{{
		ID:    0,
		Type:  thrift.TypeStruct,
		Value: resStruct,
	}})
	if err != nil {
		t.Fatalf("WriteCompactReply: %v", err)
	}
	return payload
}

func TestReconcileMessageBoxesRequiresConfirmedRemoval(t *testing.T) {
	ctx := context.Background()
	rawDB, err := dbutil.NewWithDialect("file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.db")), "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	connector := &LineConnector{}
	log := zerolog.New(io.Discard)
	bridge := bridgev2.NewBridge("test", rawDB, log, &bridgeconfig.BridgeConfig{}, &deleteChatTestMatrix{}, connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	if err := bridge.DB.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	bridge.BackgroundCtx = ctx
	login := &bridgev2.UserLogin{
		UserLogin: &database.UserLogin{ID: "u-self", UserMXID: "@test:example.com"},
		Bridge:    bridge,
		Log:       log,
	}

	var lc *LineClient
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != line.TalkPath {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Simulate a newer message arriving mid-RPC for "c-raced" while it is absent from getMessageBoxesByIds.
		lc.noteActiveMessageBox("c-raced", "200")
		resp := encodeTestMessageBoxesByIDsReply(t, map[string][]thrift.Field{
			"c-empty-no-removed": {
				{ID: 1, Type: thrift.TypeString, Value: "c-empty-no-removed"},
				{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
			},
			"c-confirmed-removed": {
				{ID: 1, Type: thrift.TypeString, Value: "c-confirmed-removed"},
				{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
				{ID: 4, Type: thrift.TypeStruct, Value: []thrift.Field{
					{ID: 1, Type: thrift.TypeI64, Value: int64(1700000000000)},
					{ID: 2, Type: thrift.TypeI64, Value: int64(100)},
				}},
				{ID: 8, Type: thrift.TypeI64, Value: int64(100)},
			},
		})
		w.Header().Set("Content-Type", "application/x-thrift")
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)

	oldNewClient := newLineAPIClient
	newLineAPIClient = func(token string) *line.Client {
		c := oldNewClient(token)
		c.BaseURL = srv.URL
		c.HTTPClient = srv.Client()
		return c
	}
	t.Cleanup(func() { newLineAPIClient = oldNewClient })

	lc = &LineClient{
		AccessToken: "token",
		UserLogin:   login,
		activeMessageBoxes: map[string]*big.Int{
			"c-missing":           big.NewInt(100),
			"c-raced":             big.NewInt(100),
			"c-empty-no-removed":  big.NewInt(100),
			"c-confirmed-removed": big.NewInt(100),
		},
	}

	lc.reconcileMessageBoxes(ctx, nil, 0)

	if lc.shouldSkipDeletedChat("c-missing", "100") {
		t.Fatal("chat absent from getMessageBoxesByIds was unexpectedly marked deleted")
	}
	if lc.shouldSkipDeletedChat("c-raced", "100") {
		t.Fatal("chat with mid-RPC message and absent box was unexpectedly marked deleted")
	}
	if lc.shouldSkipDeletedChat("c-empty-no-removed", "100") {
		t.Fatal("chat without lastRemovedMessageId was unexpectedly marked deleted")
	}
	if !lc.shouldSkipDeletedChat("c-confirmed-removed", "100") {
		t.Fatal("chat with confirmed lastRemovedMessageId was not marked deleted")
	}

	lc.activeMessageBoxesMu.Lock()
	defer lc.activeMessageBoxesMu.Unlock()
	if _, tracked := lc.activeMessageBoxes["c-missing"]; tracked {
		t.Fatal("absent chat should be untracked to avoid repeated re-checks")
	}
	if _, tracked := lc.activeMessageBoxes["c-empty-no-removed"]; tracked {
		t.Fatal("box without lastRemovedMessageId should be untracked")
	}
	if _, tracked := lc.activeMessageBoxes["c-confirmed-removed"]; tracked {
		t.Fatal("confirmed removed chat should be untracked")
	}
	if got := lc.activeMessageBoxes["c-raced"]; got == nil || got.Cmp(big.NewInt(200)) != 0 {
		t.Fatalf("raced chat tracking = %v, want 200", got)
	}
}

func TestNoteActiveMessageBoxTracksNewChatImmediately(t *testing.T) {
	lc := &LineClient{
		blockedUsers: map[string]bool{"u-blocked": true},
	}

	lc.noteActiveMessageBox("u-new", "150")
	lc.noteActiveMessageBox("u-new", "120")
	lc.noteActiveMessageBox("u-new", "220")
	lc.noteActiveMessageBox("u-blocked", "300")
	lc.noteActiveMessageBox("u-invalid", "not-a-number")

	lc.activeMessageBoxesMu.Lock()
	defer lc.activeMessageBoxesMu.Unlock()
	if got := lc.activeMessageBoxes["u-new"]; got == nil || got.Cmp(big.NewInt(220)) != 0 {
		t.Fatalf("u-new tracking = %v, want 220", got)
	}
	if _, tracked := lc.activeMessageBoxes["u-blocked"]; tracked {
		t.Fatal("blocked chat should not be tracked")
	}
	if _, tracked := lc.activeMessageBoxes["u-invalid"]; tracked {
		t.Fatal("invalid message ID should not be tracked")
	}
}

func TestSyncChatsNowSkipsPreLoginDeletedGroupAbsentFromActiveBoxes(t *testing.T) {
	ctx := context.Background()
	rawDB, err := dbutil.NewWithDialect("file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.db")), "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	connector := &LineConnector{}
	log := zerolog.New(io.Discard)
	bridge := bridgev2.NewBridge("test", rawDB, log, &bridgeconfig.BridgeConfig{}, &deleteChatTestMatrix{}, connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	if err := bridge.DB.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	bridge.BackgroundCtx = ctx
	login := &bridgev2.UserLogin{
		UserLogin: &database.UserLogin{ID: "u-self", UserMXID: "@test:example.com"},
		Bridge:    bridge,
		Log:       log,
	}

	var queriedBoxMIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		method, args, err := thrift.ReadCompactReply(body)
		if err != nil {
			t.Errorf("ReadCompactReply: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-thrift")
		switch method {
		case "getAllChatMids":
			resStruct := []thrift.Field{{
				ID:   1,
				Type: thrift.TypeList,
				Value: thrift.List{
					ElemType: thrift.TypeString,
					Items: []any{
						"c-active",
						"c-deleted-before-login",
						"c-deleted-then-reopened",
						"c-new-empty",
					},
				},
			}}
			resp, err := thrift.WriteCompactReply(method, 0, []thrift.Field{{ID: 0, Type: thrift.TypeStruct, Value: resStruct}})
			if err != nil {
				t.Errorf("encode %s: %v", method, err)
				return
			}
			_, _ = w.Write(resp)
		case "getChats":
			makeChat := func(mid, name string) []thrift.Field {
				return []thrift.Field{
					{ID: 1, Type: thrift.TypeI32, Value: int32(0)},
					{ID: 2, Type: thrift.TypeString, Value: mid},
					{ID: 6, Type: thrift.TypeString, Value: name},
				}
			}
			resStruct := []thrift.Field{{
				ID:   1,
				Type: thrift.TypeList,
				Value: thrift.List{
					ElemType: thrift.TypeStruct,
					Items: []any{
						makeChat("c-active", "Active Group"),
						makeChat("c-deleted-before-login", "Deleted Group"),
						makeChat("c-deleted-then-reopened", "Reopened Group"),
						makeChat("c-new-empty", "New Empty Group"),
					},
				},
			}}
			resp, err := thrift.WriteCompactReply(method, 0, []thrift.Field{{ID: 0, Type: thrift.TypeStruct, Value: resStruct}})
			if err != nil {
				t.Errorf("encode %s: %v", method, err)
				return
			}
			_, _ = w.Write(resp)
		case "getMessageBoxesByIds":
			if req := args.Struct(2); req != nil {
				queriedBoxMIDs = append(queriedBoxMIDs, req.StringList(1)...)
			}
			resp := encodeTestMessageBoxesByIDsReply(t, map[string][]thrift.Field{
				"c-deleted-before-login": {
					{ID: 1, Type: thrift.TypeString, Value: "c-deleted-before-login"},
					{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
					{ID: 4, Type: thrift.TypeStruct, Value: []thrift.Field{
						{ID: 1, Type: thrift.TypeI64, Value: int64(1700000000000)},
						{ID: 2, Type: thrift.TypeI64, Value: int64(500)},
					}},
					{ID: 8, Type: thrift.TypeI64, Value: int64(500)},
				},
				"c-deleted-then-reopened": {
					{ID: 1, Type: thrift.TypeString, Value: "c-deleted-then-reopened"},
					{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
					{ID: 4, Type: thrift.TypeStruct, Value: []thrift.Field{
						{ID: 1, Type: thrift.TypeI64, Value: int64(1700000001000)},
						{ID: 2, Type: thrift.TypeI64, Value: int64(600)},
					}},
					{ID: 8, Type: thrift.TypeI64, Value: int64(500)},
				},
			})
			_, _ = w.Write(resp)
		default:
			t.Errorf("unexpected method %s", method)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	oldNewClient := newLineAPIClient
	newLineAPIClient = func(token string) *line.Client {
		c := oldNewClient(token)
		c.BaseURL = srv.URL
		c.HTTPClient = srv.Client()
		return c
	}
	t.Cleanup(func() { newLineAPIClient = oldNewClient })

	oldWait := groupPortalCreateWait
	groupPortalCreateWait = 10 * time.Millisecond
	t.Cleanup(func() { groupPortalCreateWait = oldWait })

	lc := &LineClient{
		AccessToken: "token",
		UserLogin:   login,
	}

	activeBoxes := messageBoxMap([]line.MessageBox{
		{
			ID:                     "c-active",
			LastDeliveredMessageID: &line.MessageIDWrapper{MessageID: "100"},
		},
	})
	lc.syncChatsNow(ctx, activeBoxes)

	for _, mid := range queriedBoxMIDs {
		if mid == "c-active" {
			t.Fatal("c-active was already in activeBoxes and should not be queried via getMessageBoxesByIds")
		}
	}
	if len(queriedBoxMIDs) != 3 {
		t.Fatalf("queriedBoxMIDs = %v, want 3 missing groups", queriedBoxMIDs)
	}
	if !lc.shouldSkipDeletedChat("c-deleted-before-login", "500") {
		t.Fatal("c-deleted-before-login cutoff was not saved")
	}
	if !lc.shouldSkipDeletedChat("c-deleted-then-reopened", "500") || lc.shouldSkipDeletedChat("c-deleted-then-reopened", "600") {
		t.Fatal("c-deleted-then-reopened cutoff should skip 500 but allow 600")
	}
	if lc.shouldSkipDeletedChat("c-new-empty", "1") {
		t.Fatal("c-new-empty should not be marked deleted")
	}
	for _, wantQueued := range []string{"c-active", "c-deleted-then-reopened", "c-new-empty"} {
		p, err := bridge.GetExistingPortalByKey(ctx, networkid.PortalKey{ID: makePortalID(wantQueued), Receiver: login.ID})
		if err != nil {
			t.Fatalf("GetExistingPortalByKey(%s): %v", wantQueued, err)
		}
		if p == nil {
			t.Fatalf("expected portal %s to be queued for creation", wantQueued)
		}
	}
	if p, err := bridge.GetExistingPortalByKey(ctx, networkid.PortalKey{ID: makePortalID("c-deleted-before-login"), Receiver: login.ID}); err != nil {
		t.Fatalf("GetExistingPortalByKey(c-deleted-before-login): %v", err)
	} else if p != nil {
		t.Fatalf("deleted group c-deleted-before-login unexpectedly queued portal creation: %+v", p)
	}
}
