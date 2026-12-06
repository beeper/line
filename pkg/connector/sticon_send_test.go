package connector

import (
	"context"
	"testing"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestOutgoingSticons(t *testing.T) {
	sticons := map[id.ContentURIString]*lineSticker{
		"mxc://example.com/moon": {ProductID: "p1", ID: "001", Version: "3", Body: "(moon)", Sticon: true},
		"mxc://example.com/cat":  {ProductID: "p2", ID: "007", Version: "1", Option: "A", Body: "(cat)", Sticon: true},
	}
	calls := 0
	resolve := func(mxc id.ContentURIString) *lineSticker {
		calls++
		return sticons[mxc]
	}
	content := &event.MessageEventContent{
		MsgType: event.MsgText,
		Body:    "😀 :moon: and :cat::moon: :other:",
		Format:  event.FormatHTML,
		FormattedBody: `😀 <img data-mx-emoticon src="mxc://example.com/moon" alt=":moon:"> and ` +
			`<img data-mx-emoticon src="mxc://example.com/cat" alt=":cat:"><img data-mx-emoticon src="mxc://example.com/moon" alt=":moon:"> ` +
			`<img data-mx-emoticon src="mxc://example.com/other" alt=":other:">`,
	}
	body, metadata, _ := outgoingText(context.Background(), content, resolve, nil)
	if body != "😀 (moon) and (cat)(moon) :other:" || calls != 3 {
		t.Fatalf("body = %q, resolve calls = %d", body, calls)
	}
	wantReplace := `{"sticon":{"resources":[` +
		`{"S":3,"E":9,"productId":"p1","sticonId":"001","version":3,"resourceType":"STATIC"},` +
		`{"S":14,"E":19,"productId":"p2","sticonId":"007","version":1,"resourceType":"ANIMATION"},` +
		`{"S":19,"E":25,"productId":"p1","sticonId":"001","version":3,"resourceType":"STATIC"}]}}`
	if metadata["REPLACE"] != wantReplace {
		t.Fatalf("REPLACE = %s", metadata["REPLACE"])
	}
	if metadata["STICON_OWNERSHIP"] != `["p1","p2"]` {
		t.Fatalf("STICON_OWNERSHIP = %s", metadata["STICON_OWNERSHIP"])
	}
}

func TestOutgoingSticonsFallsBackToBody(t *testing.T) {
	resolve := func(id.ContentURIString) *lineSticker { return nil }
	for _, content := range []*event.MessageEventContent{
		{Body: "plain"},
		{Body: ":other:", Format: event.FormatHTML, FormattedBody: `<img data-mx-emoticon src="mxc://example.com/other" alt=":other:">`},
	} {
		if body, metadata, _ := outgoingText(context.Background(), content, resolve, nil); body != content.Body || metadata != nil {
			t.Fatalf("outgoingText(%q) = %q, %v", content.Body, body, metadata)
		}
	}
}

func TestOutgoingSticonsFromMarkdownImages(t *testing.T) {
	resolve := func(mxc id.ContentURIString) *lineSticker {
		if mxc == "mxc://example.com/cat" {
			return &lineSticker{ProductID: "p2", ID: "018", Version: "1", Body: "(emoji)", Sticon: true}
		}
		return nil
	}
	// Markdown images (as Beeper Desktop renders them) have no data-mx-emoticon attribute.
	content := &event.MessageEventContent{
		MsgType:       event.MsgText,
		Body:          "hi",
		Format:        event.FormatHTML,
		FormattedBody: `<img src="mxc://example.com/cat" alt="💪"> hi <img src="https://example.com/x.png" alt="x">`,
	}
	body, metadata, _ := outgoingText(context.Background(), content, resolve, func(id.UserID) (string, bool) { return "", false })
	if body != "(emoji) hi x" {
		t.Fatalf("body = %q", body)
	}
	want := `{"sticon":{"resources":[{"S":0,"E":7,"productId":"p2","sticonId":"018","version":1,"resourceType":"STATIC"}]}}`
	if metadata["REPLACE"] != want {
		t.Fatalf("REPLACE = %s", metadata["REPLACE"])
	}

	// HTML tag names are case-insensitive.
	content.FormattedBody = `<IMG data-mx-emoticon src="mxc://example.com/cat" alt="💪"> hi`
	body, metadata, _ = outgoingText(context.Background(), content, resolve, func(id.UserID) (string, bool) { return "", false })
	if body != "(emoji) hi" || metadata["REPLACE"] != want {
		t.Fatalf("uppercase tag: body = %q, REPLACE = %s", body, metadata["REPLACE"])
	}
}
