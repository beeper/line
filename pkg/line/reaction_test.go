package line

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/beeper/line/pkg/thrift"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func newReactionTestClient(t *testing.T, wantMethod string, capturedArgs *thrift.Struct) *Client {
	reply, err := thrift.WriteCompactReply(wantMethod, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	return newReactionTestClientWithResponse(t, TalkPath, wantMethod, reply, capturedArgs)
}

func newReactionTestClientWithResponse(t *testing.T, wantPath, wantMethod string, responseBody []byte, capturedArgs *thrift.Struct) *Client {
	t.Helper()
	client := NewClient("test-token")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != wantPath {
				t.Fatalf("path = %q, want %q", req.URL.Path, wantPath)
			}
			data, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			method, args, err := thrift.ReadCompactReply(data)
			if err != nil {
				t.Fatalf("decode request: %v", err)
			}
			if wantMethod != "" && method != wantMethod {
				t.Fatalf("method = %q, want %q", method, wantMethod)
			}
			if capturedArgs != nil {
				*capturedArgs = args
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(responseBody)),
			}, nil
		}),
	}
	return client
}

func TestReactRequestBody(t *testing.T) {
	var args thrift.Struct
	client := newReactionTestClient(t, "react", &args)
	err := client.React(123, "616934195205767730", ReactionType{
		PaidReactionType: &PaidReactionType{
			ProductID:    "670e0cce840a8236ddd4ee4c",
			EmojiID:      "211",
			ResourceType: 1,
			Version:      1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := args.Struct(1)
	if req.I32(1) != 123 || req.I64(2) != 616934195205767730 {
		t.Fatalf("request seq/message = %d/%d, want 123/616934195205767730", req.I32(1), req.I64(2))
	}
	paid := req.Struct(3).Struct(2)
	if paid == nil {
		t.Fatal("paidReactionType missing")
	}
	if paid.Str(1) != "670e0cce840a8236ddd4ee4c" ||
		paid.Str(2) != "211" ||
		paid.I32(3) != 1 ||
		paid.I64(4) != 1 {
		t.Fatalf("paidReactionType = %#v", paid)
	}
}

func TestCancelReactionRequestBody(t *testing.T) {
	var args thrift.Struct
	client := newReactionTestClient(t, "cancelReaction", &args)
	err := client.CancelReaction(123, "616934195205767730")
	if err != nil {
		t.Fatal(err)
	}

	req := args.Struct(1)
	if req.I32(1) != 123 || req.I64(2) != 616934195205767730 {
		t.Fatalf("request seq/message = %d/%d, want 123/616934195205767730", req.I32(1), req.I64(2))
	}
}

func TestGetRecentMessagesV2AcceptsPaidReactionStringVersion(t *testing.T) {
	reply, err := thrift.WriteCompactReply("getRecentMessagesV2", 0, []thrift.Field{{
		ID:   0,
		Type: thrift.TypeList,
		Value: thrift.List{
			ElemType: thrift.TypeStruct,
			Items: []any{
				[]thrift.Field{{ID: 4, Type: thrift.TypeString, Value: "newer"}},
				[]thrift.Field{
					{ID: 4, Type: thrift.TypeString, Value: "affected"},
					{
						ID:   27,
						Type: thrift.TypeList,
						Value: thrift.List{
							ElemType: thrift.TypeStruct,
							Items: []any{
								[]thrift.Field{
									{ID: 1, Type: thrift.TypeString, Value: "U-paid"},
									{ID: 2, Type: thrift.TypeI64, Value: int64(1784930400456)},
									{
										ID:   3,
										Type: thrift.TypeStruct,
										Value: []thrift.Field{{
											ID:   2,
											Type: thrift.TypeStruct,
											Value: []thrift.Field{
												{ID: 1, Type: thrift.TypeString, Value: "product"},
												{ID: 2, Type: thrift.TypeString, Value: "143"},
												{ID: 3, Type: thrift.TypeI32, Value: int32(1)},
												{ID: 4, Type: thrift.TypeI64, Value: int64(1)},
											},
										}},
									},
								},
							},
						},
					},
				},
			},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	client := newReactionTestClientWithResponse(t, TalkPath, "getRecentMessagesV2", reply, nil)

	messages, err := client.GetRecentMessagesV2("U-chat", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatalf("message count = %d, want 2", len(messages))
	}
	paid := messages[1].Reactions[0].ReactionType.PaidReactionType
	if paid == nil || paid.Version != 1 {
		t.Fatalf("paid reaction = %#v, want version 1", paid)
	}
}

func TestReactNonZeroWrapperKeepsInvalidPaidReactionDetails(t *testing.T) {
	reply, err := thrift.WriteCompactReply("react", 0, []thrift.Field{{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeI32, Value: int32(0)},
			{ID: 2, Type: thrift.TypeString, Value: "Invalid paidReactionType in reactionType"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	client := newReactionTestClientWithResponse(t, TalkPath, "react", reply, nil)
	err = client.React(123, "616934195205767730", ReactionType{
		PaidReactionType: &PaidReactionType{
			ProductID:    "670e0cce840a8236ddd4ee4c",
			EmojiID:      "211",
			ResourceType: 1,
			Version:      1,
		},
	})
	if err == nil {
		t.Fatal("expected non-zero wrapper error")
	}
	if !IsInvalidPaidReactionType(err) {
		t.Fatalf("expected invalid paid reaction error to be detected from %q", err.Error())
	}
}

func TestIsInvalidPaidReactionType(t *testing.T) {
	err := errors.New(`API error 400: {"code":10051,"message":"RESPONSE_ERROR","data":{"name":"TalkException","message":"TalkException","code":0,"reason":"Invalid paidReactionType in reactionType","parameterMap":null}}`)
	if !IsInvalidPaidReactionType(err) {
		t.Fatal("expected invalid paid reaction error to be detected")
	}
	if IsInvalidPaidReactionType(errors.New("other error")) {
		t.Fatal("unexpected invalid paid reaction match")
	}
}

func TestIsNotAMemberError(t *testing.T) {
	err := errors.New(`API error 400: {"code":10051,"message":"RESPONSE_ERROR","data":{"name":"TalkException","message":"TalkException","code":10,"reason":"You are not a member of this chat","parameterMap":null}}`)
	if !IsNotAMemberError(err) {
		t.Fatal("expected not-a-member error to be detected")
	}
	if IsNotAMemberError(errors.New("other error")) {
		t.Fatal("unexpected not-a-member match")
	}
}
