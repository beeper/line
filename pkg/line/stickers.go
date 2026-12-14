package line

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/beeper/line/pkg/thrift"
)

const (
	StickerShop = "stickershop"
	SticonShop  = "sticonshop"
)

type ShopProduct struct {
	ID                 string      `json:"id"`
	Name               string      `json:"name"`
	LatestVersion      json.Number `json:"latestVersion"`
	ValidUntil         json.Number `json:"validUntil"`
	ProductTypeSummary struct {
		Sticker *StickerSummary `json:"stickerSummary"`
		Sticon  *SticonSummary  `json:"sticonSummary"`
	} `json:"productTypeSummary"`
}

type SticonSummary struct {
	ResourceType int `json:"sticonResourceType"`
}

type StickerSummary struct {
	ResourceType int    `json:"stickerResourceType"`
	Hash         string `json:"stickerHash"`
	Ranges       []struct {
		Start json.Number `json:"start"`
		Size  int         `json:"size"`
	} `json:"stickerIdRanges"`
}

func (c *Client) GetOwnedProducts(ctx context.Context, shop, country string) ([]ShopProduct, error) {
	const pageSize, maxProducts = 1000, 100000
	var products []ShopProduct
	for len(products) < maxProducts {
		localeFields := []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: "en"},
			{ID: 2, Type: thrift.TypeString, Value: country},
		}
		reply, err := c.callThrift(ctx, ShopPath, ProtocolCompact, "getOwnedProductSummaries", []thrift.Field{
			{ID: 2, Type: thrift.TypeString, Value: shop},
			{ID: 3, Type: thrift.TypeI32, Value: int32(len(products))},
			{ID: 4, Type: thrift.TypeI32, Value: int32(pageSize)},
			{ID: 5, Type: thrift.TypeStruct, Value: localeFields},
		}, nil, 0)
		if err != nil {
			return nil, err
		}
		data := reply.Struct(0)
		if data == nil {
			return nil, fmt.Errorf("getOwnedProductSummaries returned no data")
		}
		rawList := data.List(1)
		total := int(data.I32(3))
		page := make([]ShopProduct, 0, len(rawList))
		for _, item := range rawList {
			st := thrift.AsStruct(item)
			if st == nil {
				continue
			}
			page = append(page, decodeShopProduct(st))
		}
		products = append(products, page...)
		if total > 0 {
			if len(products) >= total {
				return products, nil
			} else if len(page) == 0 {
				return nil, fmt.Errorf("getOwnedProductSummaries returned empty page at %d of %d products", len(products), total)
			}
		} else if len(page) < pageSize {
			return products, nil
		}
	}
	return nil, fmt.Errorf("LINE shop catalog exceeded pagination limit")
}

func decodeShopProduct(st thrift.Struct) ShopProduct {
	p := ShopProduct{
		ID:            st.Str(1),
		Name:          st.Str(11),
		LatestVersion: json.Number(strconv.FormatInt(st.I64(21), 10)),
		ValidUntil:    json.Number(strconv.FormatInt(st.I64(94), 10)),
	}
	if pts := st.Struct(93); pts != nil {
		if ss := pts.Struct(1); ss != nil {
			summary := &StickerSummary{
				ResourceType: int(ss.I32(5)),
				Hash:         ss.Str(3),
			}
			for _, r := range ss.List(1) {
				rs := thrift.AsStruct(r)
				if rs == nil {
					continue
				}
				summary.Ranges = append(summary.Ranges, struct {
					Start json.Number `json:"start"`
					Size  int         `json:"size"`
				}{
					Start: json.Number(strconv.FormatInt(rs.I64(1), 10)),
					Size:  int(rs.I32(2)),
				})
			}
			p.ProductTypeSummary.Sticker = summary
		}
		if sticon := pts.Struct(3); sticon != nil {
			p.ProductTypeSummary.Sticon = &SticonSummary{
				ResourceType: int(sticon.I32(3)),
			}
		}
	}
	return p
}
