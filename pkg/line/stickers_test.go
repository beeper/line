package line

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/beeper/line/pkg/thrift"
)

func TestGetOwnedStickerProductsPaging(t *testing.T) {
	page := func(total int, ids ...string) []byte {
		items := make([]any, len(ids))
		for i, id := range ids {
			items[i] = []thrift.Field{{ID: 1, Type: thrift.TypeString, Value: id}}
		}
		fields := []thrift.Field{
			{ID: 1, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeStruct, Items: items}},
			{ID: 2, Type: thrift.TypeI32, Value: int32(0)},
		}
		if total >= 0 {
			fields = append(fields, thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(total)})
		}
		b, err := thrift.WriteCompactReply("getOwnedProductSummaries", 0, []thrift.Field{
			{ID: 0, Type: thrift.TypeStruct, Value: fields},
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	emptyData, err := thrift.WriteCompactReply("getOwnedProductSummaries", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	fullPage := make([]string, 1000)
	for i := range fullPage {
		fullPage[i] = fmt.Sprint(i)
	}
	tests := []struct {
		name        string
		pages       [][]byte
		wantIDs     []string
		wantOffsets []int
		wantErr     bool
	}{
		{"ignores echoed offset and short pages", [][]byte{page(3, "1", "2"), page(3, "3")}, []string{"1", "2", "3"}, []int{0, 2}, false},
		{"errors on empty page before total", [][]byte{page(5, "1", "2"), page(5)}, nil, []int{0, 2}, true},
		{"errors on null data", [][]byte{emptyData}, nil, []int{0}, true},
		{"missing total", [][]byte{page(-1, "1")}, []string{"1"}, []int{0}, false},
		{"zero total stops on empty page", [][]byte{page(0)}, nil, []int{0}, false},
		{"missing total pages until short page", [][]byte{page(-1, fullPage...), page(-1, "1000")}, append(slices.Clone(fullPage), "1000"), []int{0, 1000}, false},
		{"zero total pages until empty page", [][]byte{page(0, fullPage...), page(0)}, fullPage, []int{0, 1000}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var offsets []int
			client := NewClient("token")
			client.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(req.Body)
				method, args, err := thrift.ReadCompactReply(body)
				if err != nil || method != "getOwnedProductSummaries" || args.Str(2) != StickerShop {
					t.Fatalf("unexpected request (%q, %v, %v)", method, args, err)
				}
				offsets = append(offsets, int(args.I32(3)))
				if len(offsets) > len(tt.pages) {
					t.Fatalf("too many requests")
				}
				return obsResponse(http.StatusOK, string(tt.pages[len(offsets)-1])), nil
			})}
			products, err := client.GetOwnedProducts(context.Background(), StickerShop, "JP")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			var ids []string
			for _, product := range products {
				ids = append(ids, product.ID)
			}
			if !slices.Equal(ids, tt.wantIDs) || !slices.Equal(offsets, tt.wantOffsets) {
				t.Fatalf("ids = %v offsets = %v, want %v %v", ids, offsets, tt.wantIDs, tt.wantOffsets)
			}
		})
	}
}
