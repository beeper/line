package line

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/beeper/line/pkg/thrift"
)

// The request shapes below follow the open-source CHRLINE client
// (TalkService.updateProfileAttributes and object.updateProfileImage); they
// have not been checked against LINE's Chrome extension traffic.

func TestUpdateProfileAttributesRequestBody(t *testing.T) {
	var args thrift.Struct
	client := newReactionTestClient(t, "updateProfileAttributes", &args)

	err := client.UpdateProfileAttributesContext(context.Background(), 42, map[int]string{
		ProfileAttributeDisplayName: "Sennit Tester",
	})
	if err != nil {
		t.Fatal(err)
	}
	if args.I32(1) != 42 {
		t.Fatalf("reqSeq = %d, want 42", args.I32(1))
	}
	entries := args.Struct(2).Map(1)
	if len(entries) != 1 {
		t.Fatalf("profileAttributes has %d entries, want 1", len(entries))
	}
	if key, _ := entries[0].Key.(int32); key != ProfileAttributeDisplayName {
		t.Fatalf("attribute = %v, want %d", entries[0].Key, ProfileAttributeDisplayName)
	}
	content, ok := entries[0].Value.(thrift.Struct)
	if !ok {
		t.Fatalf("ProfileContent = %T, want struct", entries[0].Value)
	}
	if content.Str(1) != "Sennit Tester" {
		t.Fatalf("value = %q", content.Str(1))
	}
	if len(content.Map(2)) != 0 {
		t.Fatalf("meta = %v, want empty", content.Map(2))
	}
}

func TestUpdateProfileAttributesRejectsEmptyRequest(t *testing.T) {
	client := NewClient("test-token")
	client.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("no request expected")
		return nil, nil
	})}
	if err := client.UpdateProfileAttributesContext(context.Background(), 1, nil); err == nil {
		t.Fatal("expected an error for an empty attribute map")
	}
}

func TestUpdateProfileAttributesPreservesTalkException(t *testing.T) {
	reply, err := thrift.WriteCompactReply("updateProfileAttributes", 0, []thrift.Field{{
		ID:   1,
		Type: thrift.TypeStruct,
		Value: []thrift.Field{
			{ID: 1, Type: thrift.TypeI32, Value: int32(talkExceptionExcessiveAccess)},
			{ID: 2, Type: thrift.TypeString, Value: "too many changes"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	client := newReactionTestClientWithResponse(t, TalkPath, "updateProfileAttributes", reply, nil)
	err = client.UpdateProfileAttributesContext(context.Background(), 1, map[int]string{ProfileAttributeDisplayName: "x"})
	if !IsTalkExceptionRateLimited(err) {
		t.Fatalf("err = %v, want a rate-limit TalkException", err)
	}
}

func TestUpdateProfileAttributesContextCancellation(t *testing.T) {
	testRPCContextCancellation(t, "updateProfileAttributes", func(client *Client, ctx context.Context) error {
		return client.UpdateProfileAttributesContext(ctx, 1, map[int]string{ProfileAttributeDisplayName: "x"})
	})
}

type capturedOBSUpload struct {
	req  *http.Request
	body []byte
}

func newOBSUploadTestClient(t *testing.T, status int, captured *capturedOBSUpload) *Client {
	t.Helper()
	client := newClientWithCachedOBSToken("line-token")
	client.OBSClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		captured.req = req
		captured.body = body
		return obsResponse(status, ""), nil
	})}
	return client
}

func decodeOBSParams(t *testing.T, header string) map[string]string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		t.Fatalf("X-Obs-Params is not base64: %v", err)
	}
	var params map[string]string
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("X-Obs-Params is not JSON: %v", err)
	}
	return params
}

func TestUploadProfilePictureRequest(t *testing.T) {
	var got capturedOBSUpload
	client := newOBSUploadTestClient(t, http.StatusCreated, &got)

	if err := client.UploadProfilePicture(context.Background(), "u0123", []byte("jpeg-bytes"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if got.req.Method != http.MethodPost {
		t.Fatalf("method = %s, want POST", got.req.Method)
	}
	if got.req.URL.Host != "obs.line-apps.com" || got.req.URL.Path != "/r/talk/p/u0123" {
		t.Fatalf("url = %s, want https://obs.line-apps.com/r/talk/p/u0123", got.req.URL)
	}
	if !bytes.Equal(got.body, []byte("jpeg-bytes")) {
		t.Fatalf("body = %q", got.body)
	}
	if got.req.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("Content-Type = %q", got.req.Header.Get("Content-Type"))
	}
	if got.req.Header.Get("X-Line-Access") != "obs-token" {
		t.Fatalf("X-Line-Access = %q, want the OBS token", got.req.Header.Get("X-Line-Access"))
	}
	params := decodeOBSParams(t, got.req.Header.Get("X-Obs-Params"))
	want := map[string]string{"ver": "2.0", "name": "profile.jpg", "type": "image"}
	if len(params) != len(want) {
		t.Fatalf("X-Obs-Params = %v, want %v", params, want)
	}
	for k, v := range want {
		if params[k] != v {
			t.Fatalf("X-Obs-Params[%s] = %q, want %q", k, params[k], v)
		}
	}
	meta, err := base64.StdEncoding.DecodeString(got.req.Header.Get("X-Talk-Meta"))
	if err != nil {
		t.Fatal(err)
	}
	var talkMeta struct {
		ProfileContext struct {
			StoryShare *bool `json:"storyShare"`
		} `json:"profileContext"`
	}
	if err := json.Unmarshal(meta, &talkMeta); err != nil {
		t.Fatal(err)
	}
	if talkMeta.ProfileContext.StoryShare == nil || *talkMeta.ProfileContext.StoryShare {
		t.Fatalf("X-Talk-Meta = %s, want storyShare false", meta)
	}
}

func TestUploadProfilePictureFailsOnHTTPError(t *testing.T) {
	var got capturedOBSUpload
	client := newOBSUploadTestClient(t, http.StatusForbidden, &got)
	err := client.UploadProfilePicture(context.Background(), "u0123", []byte("x"), "image/jpeg")
	if err == nil || HTTPStatusCode(err) != http.StatusForbidden {
		t.Fatalf("err = %v, want HTTP 403", err)
	}
}

func TestUploadProfilePictureNeedsOwnMid(t *testing.T) {
	var got capturedOBSUpload
	client := newOBSUploadTestClient(t, http.StatusCreated, &got)
	if err := client.UploadProfilePicture(context.Background(), "", []byte("x"), "image/jpeg"); err == nil {
		t.Fatal("expected an error without a MID")
	}
	if got.req != nil {
		t.Fatal("no upload expected without a MID")
	}
}

func TestUploadChatPictureRequestUnchanged(t *testing.T) {
	var got capturedOBSUpload
	client := newOBSUploadTestClient(t, http.StatusOK, &got)
	if err := client.UploadChatPicture(context.Background(), "c0123", []byte("x"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if got.req.URL.Path != "/r/talk/g/c0123" {
		t.Fatalf("path = %q", got.req.URL.Path)
	}
	params := decodeOBSParams(t, got.req.Header.Get("X-Obs-Params"))
	if params["cat"] != "original" || params["type"] != "image" || params["ver"] != "2.0" || params["name"] != "profile.jpg" {
		t.Fatalf("X-Obs-Params = %v", params)
	}
	if got.req.Header.Get("X-Talk-Meta") != "" {
		t.Fatal("group photo upload must not send X-Talk-Meta")
	}
}
