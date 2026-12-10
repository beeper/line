package connector

import (
	"context"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/database"

	"github.com/beeper/line/pkg/line"
	"github.com/beeper/line/pkg/thrift"
)

type deleteChatTestMatrix struct {
	bridgev2.MatrixConnector
}

func (*deleteChatTestMatrix) Init(*bridgev2.Bridge)           {}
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
