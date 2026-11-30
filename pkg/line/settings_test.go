package line

import (
	"context"
	"testing"

	"github.com/beeper/line/pkg/thrift"
)

func TestUpdateSettingsAttributes2RequestBodyKeepsExplicitFalse(t *testing.T) {
	notificationDisabledWithSub := false
	var args thrift.Struct
	client := newReactionTestClient(t, "updateSettingsAttributes2", &args)

	err := client.UpdateSettingsAttributes2Context(
		context.Background(),
		1994881164,
		[]int{SettingsAttributeNotificationDisabledWithSub},
		Settings{NotificationDisabledWithSub: &notificationDisabledWithSub},
	)
	if err != nil {
		t.Fatal(err)
	}

	if args.I32(1) != 1994881164 {
		t.Fatalf("reqSeq = %d, want 1994881164", args.I32(1))
	}
	settings := args.Struct(3)
	if !settings.Has(18) || settings.Bool(18) != false {
		t.Fatalf("settings field 18 = (has=%v, val=%v), want (true, false)", settings.Has(18), settings.Bool(18))
	}
	attrs := args.IntList(4)
	if len(attrs) != 1 || attrs[0] != SettingsAttributeNotificationDisabledWithSub {
		t.Fatalf("attrs = %v, want [%d]", attrs, SettingsAttributeNotificationDisabledWithSub)
	}
}

func TestUpdateSettingsAttributes2PreservesAuthErrorDetails(t *testing.T) {
	notificationDisabledWithSub := false
	reply, err := thrift.WriteCompactReply("updateSettingsAttributes2", 0, []thrift.Field{{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeI32, Value: int32(119)},
			{ID: 2, Type: thrift.TypeString, Value: "Access token refresh required"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	client := newReactionTestClientWithResponse(t, TalkPath, "updateSettingsAttributes2", reply, nil)

	err = client.UpdateSettingsAttributes2Context(
		context.Background(),
		123,
		[]int{SettingsAttributeNotificationDisabledWithSub},
		Settings{NotificationDisabledWithSub: &notificationDisabledWithSub},
	)
	if err == nil {
		t.Fatal("expected non-zero wrapper error")
	}
	if !IsAuthError(err) {
		t.Fatalf("expected auth error details to be preserved in %q", err)
	}
}

func TestUpdateSettingsAttributes2ContextCancellation(t *testing.T) {
	notificationDisabledWithSub := false
	testRPCContextCancellation(t, "updateSettingsAttributes2", func(client *Client, ctx context.Context) error {
		return client.UpdateSettingsAttributes2Context(
			ctx,
			123,
			[]int{SettingsAttributeNotificationDisabledWithSub},
			Settings{NotificationDisabledWithSub: &notificationDisabledWithSub},
		)
	})
}
