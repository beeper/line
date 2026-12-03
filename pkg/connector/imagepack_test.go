package connector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"

	"github.com/beeper/line/pkg/line"
	"github.com/beeper/line/pkg/thrift"
)

func TestParseLinePackURLEmoji(t *testing.T) {
	const productID = "5ac1bfd5040ab15980c9b435"
	for _, rawURL := range []string{
		"https://store.line.me/emojishop/product/" + productID,
		"https://store.line.me/emojishop/product/" + productID + "/en",
		"line://sticonshop/" + productID,
	} {
		got, sticon, err := parseLinePackURL(rawURL)
		if err != nil || got != productID || !sticon {
			t.Fatalf("parseLinePackURL(%q) = %q, %v, %v", rawURL, got, sticon, err)
		}
	}
	if got, sticon, err := parseLinePackURL("https://store.line.me/stickershop/product/123"); err != nil || got != "123" || sticon {
		t.Fatalf("sticker URL = %q, %v, %v", got, sticon, err)
	}
	for _, rawURL := range []string{
		"https://store.line.me/stickershop/product/" + productID,
		"https://store.line.me/emojishop/product/../x",
		"line://sticonshop/a%2Fb",
	} {
		if _, _, err := parseLinePackURL(rawURL); err == nil {
			t.Fatalf("parseLinePackURL(%q) succeeded", rawURL)
		}
	}
}

func testSticonProduct(resourceType int) line.ShopProduct {
	product := line.ShopProduct{ID: "5ac1bfd5040ab15980c9b435", Name: "Moon", LatestVersion: "3", ValidUntil: "-1"}
	product.ProductTypeSummary.Sticon = &line.SticonSummary{ResourceType: resourceType}
	return product
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPackStickersCachesSticonMeta(t *testing.T) {
	var fetches []string
	lc := &LineClient{HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		fetches = append(fetches, req.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"orders":["001"]}`))}, nil
	})}}
	product := testSticonProduct(1)
	for range 2 {
		sticons, err := lc.packStickers(context.Background(), product)
		if err != nil || len(sticons) != 1 || sticons[0].ID != "001" {
			t.Fatalf("packStickers = %+v, %v", sticons, err)
		}
	}
	if len(fetches) != 1 || fetches[0] != "https://stickershop.line-scdn.net/sticonshop/v1/product/5ac1bfd5040ab15980c9b435/android/meta.json" {
		t.Fatalf("meta.json fetches = %v", fetches)
	}
	product.LatestVersion = "4"
	if _, err := lc.packStickers(context.Background(), product); err != nil || len(fetches) != 2 {
		t.Fatalf("new version fetches = %v, %v", fetches, err)
	}
}

func TestOwnedStickerPackRetriesFailedEmojiShop(t *testing.T) {
	oldNewClient := newLineAPIClient
	t.Cleanup(func() { newLineAPIClient = oldNewClient })
	emojiCalls := 0
	newLineAPIClient = func(token string) *line.Client {
		client := line.NewClient(token)
		client.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			method, args, err := thrift.ReadCompactReply(body)
			if err != nil {
				t.Fatal(err)
			}
			var resp []byte
			switch method {
			case "getProfile":
				resp, _ = thrift.WriteCompactReply("getProfile", 0, []thrift.Field{{
					ID:    0,
					Type:  thrift.TypeStruct,
					Value: []thrift.Field{{ID: 12, Type: thrift.TypeString, Value: "JP"}},
				}})
			case "getOwnedProductSummaries":
				if args.Str(2) == line.StickerShop {
					resp, _ = thrift.WriteCompactReply("getOwnedProductSummaries", 0, []thrift.Field{{
						ID:   0,
						Type: thrift.TypeStruct,
						Value: []thrift.Field{
							{ID: 1, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeStruct}},
							{ID: 3, Type: thrift.TypeI32, Value: int32(0)},
						},
					}})
				} else {
					emojiCalls++
					if emojiCalls == 1 {
						resp, _ = thrift.WriteCompactReply("getOwnedProductSummaries", 0, []thrift.Field{{
							ID:   1,
							Type: thrift.TypeStruct,
							Value: []thrift.Field{
								{ID: 1, Type: thrift.TypeI32, Value: int32(1)},
								{ID: 2, Type: thrift.TypeString, Value: "unavailable"},
							},
						}})
					} else {
						resp, _ = thrift.WriteCompactReply("getOwnedProductSummaries", 0, []thrift.Field{{
							ID:   0,
							Type: thrift.TypeStruct,
							Value: []thrift.Field{
								{
									ID:   1,
									Type: thrift.TypeList,
									Value: thrift.List{
										ElemType: thrift.TypeStruct,
										Items: []any{[]thrift.Field{
											{ID: 1, Type: thrift.TypeString, Value: "5ac1bfd5040ab15980c9b435"},
											{ID: 21, Type: thrift.TypeI64, Value: int64(3)},
											{ID: 94, Type: thrift.TypeI64, Value: int64(-1)},
											{
												ID:   93,
												Type: thrift.TypeStruct,
												Value: []thrift.Field{{
													ID:    3,
													Type:  thrift.TypeStruct,
													Value: []thrift.Field{{ID: 3, Type: thrift.TypeI32, Value: int32(1)}},
												}},
											},
										}},
									},
								},
								{ID: 3, Type: thrift.TypeI32, Value: int32(1)},
							},
						}})
					}
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(resp)))}, nil
		})}
		return client
	}
	lc := &LineClient{
		UserLogin: &bridgev2.UserLogin{Log: zerolog.Nop()},
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"orders":["001"]}`))}, nil
		})},
	}
	_, sticons, err := lc.ownedStickerPack(context.Background(), linePackURL("5ac1bfd5040ab15980c9b435", true), false)
	if err != nil || len(sticons) != 1 || emojiCalls != 2 {
		t.Fatalf("ownedStickerPack = %+v, %v, emoji shop calls = %d", sticons, err, emojiCalls)
	}
	if _, _, err = lc.ownedStickerPack(context.Background(), linePackURL("123", false), false); err == nil || emojiCalls != 2 {
		t.Fatalf("complete cache miss = %v, emoji shop calls = %d", err, emojiCalls)
	}
}

func TestProductSticons(t *testing.T) {
	meta := []byte(`{"orders":["001","002"],"altTexts":{"001":"moon heart eyes"}}`)
	sticons, err := productSticons(testSticonProduct(2), meta)
	if err != nil {
		t.Fatal(err)
	}
	if len(sticons) != 2 || sticons[0].ID != "001" || sticons[0].Body != "(moon heart eyes)" ||
		sticons[1].Body != "(emoji)" || sticons[0].Version != "3" || sticons[0].Option != "A" || !sticons[0].Sticon {
		t.Fatalf("unexpected sticons: %+v", sticons)
	}
	assetURL, name := sticons[0].asset()
	if assetURL != "https://stickershop.line-scdn.net/sticonshop/v1/sticon/5ac1bfd5040ab15980c9b435/android/001_animation.png" || name != "001_animation.png" {
		t.Fatalf("asset() = %q, %q", assetURL, name)
	}
	if packMetadata(testSticonProduct(1)).BridgedPack.URL != "https://store.line.me/emojishop/product/5ac1bfd5040ab15980c9b435" {
		t.Fatal("unexpected emoji pack URL")
	}

	for name, tc := range map[string]struct {
		product line.ShopProduct
		meta    string
	}{
		"bad id":       {testSticonProduct(1), `{"orders":["../x"]}`},
		"empty":        {testSticonProduct(1), `{"orders":[]}`},
		"bad type":     {testSticonProduct(3), `{"orders":["001"]}`},
		"invalid json": {testSticonProduct(1), `{`},
		"expired":      {func() line.ShopProduct { p := testSticonProduct(1); p.ValidUntil = json.Number("1"); return p }(), `{"orders":["001"]}`},
		"no summary":   {line.ShopProduct{ID: "a", LatestVersion: "1", ValidUntil: "-1"}, `{"orders":["001"]}`},
	} {
		if _, err := productSticons(tc.product, []byte(tc.meta)); err == nil {
			t.Fatalf("%s: productSticons succeeded", name)
		}
	}
}
