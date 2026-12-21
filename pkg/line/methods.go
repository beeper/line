package line

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beeper/line/pkg/thrift"
)

const obsTokenBuffer = 30 * time.Second

const defaultChannelTokenLifetime = 5 * time.Minute

type OBSTokenCache struct {
	mu     sync.Mutex
	token  string
	expiry time.Time
}

func (c *OBSTokenCache) get() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expiry) {
		return c.token, true
	}
	return "", false
}

func (c *OBSTokenCache) set(token string, expiry time.Time) {
	c.mu.Lock()
	c.token = token
	c.expiry = expiry
	c.mu.Unlock()
}

func (c *OBSTokenCache) Invalidate() {
	c.set("", time.Time{})
}

func (c *Client) loginV2RPC(ctx context.Context, loginType int, identifier, encryptedPass, certificate, verifier, secretB64 string) (*LoginResult, error) {
	dev := c.device()
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(loginType)},
		{ID: 2, Type: thrift.TypeI32, Value: int32(1)},
		{ID: 3, Type: thrift.TypeString, Value: identifier},
		{ID: 4, Type: thrift.TypeString, Value: encryptedPass},
		{ID: 5, Type: thrift.TypeBool, Value: true},
		{ID: 6, Type: thrift.TypeString, Value: ""},
		{ID: 7, Type: thrift.TypeString, Value: dev.Name},
	}
	if certificate != "" {
		reqFields = append(reqFields, thrift.Field{ID: 8, Type: thrift.TypeString, Value: certificate})
	}
	if verifier != "" {
		reqFields = append(reqFields, thrift.Field{ID: 9, Type: thrift.TypeString, Value: verifier})
	}
	if secretB64 != "" {
		secretBytes, err := base64.StdEncoding.DecodeString(secretB64)
		if err != nil {
			return nil, fmt.Errorf("decode login secret: %w", err)
		}
		reqFields = append(reqFields, thrift.Field{ID: 10, Type: thrift.TypeString, Value: secretBytes})
	}
	reqFields = append(reqFields,
		thrift.Field{ID: 11, Type: thrift.TypeI32, Value: int32(1)},
		thrift.Field{ID: 12, Type: thrift.TypeString, Value: dev.ModelName},
	)

	reply, err := c.callAuth(ctx, "loginV2", thrift.Field{
		ID:    2,
		Type:  thrift.TypeStruct,
		Value: reqFields,
	})
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("loginV2 returned empty result")
	}
	return decodeLoginResult(st), nil
}

func (c *Client) LoginV2WithVerifier(verifier string) (*LoginResult, error) {
	res, err := c.loginV2RPC(c.requestContext(), 1, "", "", "", verifier, "")
	if err != nil {
		return nil, err
	}
	if res.TokenV3IssueResult != nil && res.TokenV3IssueResult.AccessToken != "" {
		res.AuthToken = res.TokenV3IssueResult.AccessToken
	}
	if res.AuthToken != "" {
		c.AccessToken = res.AuthToken
	}
	return res, nil
}

func (c *Client) Logout(ctx context.Context) error {
	_, err := c.callThrift(ctx, AuthServicePath, ProtocolCompact, "logoutV2", nil, nil, 0)
	if err == nil {
		return nil
	}
	if IsAuthError(err) {
		return err
	}
	_, zErr := c.callThrift(ctx, LogoutZPath, ProtocolCompact, "logoutZ", nil, nil, 0)
	if zErr == nil {
		return nil
	}
	return err
}

func (c *Client) Noop(ctx context.Context) error {
	_, err := c.callTalk(ctx, "noop")
	return err
}

func (c *Client) GetProfile() (*Profile, error) {
	return c.GetProfileContext(c.requestContext())
}

func (c *Client) GetProfileContext(ctx context.Context) (*Profile, error) {
	reply, err := c.callTalk(ctx, "getProfile", thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(2)})
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("getProfile returned empty result")
	}
	p := &Profile{
		Mid:                          st.Str(1),
		UserID:                       st.Str(3),
		RegionCode:                   st.Str(12),
		DisplayName:                  st.Str(20),
		StatusMessage:                st.Str(24),
		AllowSearchByUserID:          st.Bool(31),
		AllowSearchByEmail:           st.Bool(32),
		PicturePath:                  st.Str(33),
		StatusMessageContentMetadata: st.StringMap(36),
		NFTProfile:                   st.Bool(38),
		ProfileID:                    st.Str(40),
		ProfileType:                  int(st.I32(41)),
	}
	if ts := st.I64(42); ts != 0 {
		p.CreatedTimeMillis = strconv.FormatInt(ts, 10)
	}
	return p, nil
}

// ProfileAttribute values from LINE's TalkService (ProfileAttribute enum).
const (
	ProfileAttributeDisplayName = 2
	ProfileAttributePicture     = 8
)

// UpdateProfileAttributesContext changes attributes of the logged-in user's
// own profile through TalkService.updateProfileAttributes:
//
//	updateProfileAttributes(1: i32 reqSeq, 2: UpdateProfileAttributesRequest request)
//	UpdateProfileAttributesRequest { 1: map<ProfileAttribute(i32), ProfileContent> }
//	ProfileContent { 1: string value, 2: map<string, string> meta }
func (c *Client) UpdateProfileAttributesContext(ctx context.Context, reqSeq int64, attributes map[int]string) error {
	if len(attributes) == 0 {
		return errors.New("no profile attributes to update")
	}
	keys := make([]int, 0, len(attributes))
	for attr := range attributes {
		keys = append(keys, attr)
	}
	slices.Sort(keys)
	entries := make([]thrift.MapEntry, 0, len(keys))
	for _, attr := range keys {
		entries = append(entries, thrift.MapEntry{
			Key: int32(attr),
			Value: []thrift.Field{
				{ID: 1, Type: thrift.TypeString, Value: attributes[attr]},
				{ID: 2, Type: thrift.TypeMap, Value: thrift.Map{KeyType: thrift.TypeString, ValType: thrift.TypeString}},
			},
		})
	}
	_, err := c.callTalk(
		ctx,
		"updateProfileAttributes",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeStruct, Value: []thrift.Field{{
			ID:    1,
			Type:  thrift.TypeMap,
			Value: thrift.Map{KeyType: thrift.TypeI32, ValType: thrift.TypeStruct, Entries: entries},
		}}},
	)
	return err
}

func (c *Client) GetEncryptedIdentityV3() (*EncryptedIdentityV3, error) {
	reply, err := c.callTalk(c.requestContext(), "getEncryptedIdentityV3")
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("getEncryptedIdentityV3 returned empty result")
	}
	return &EncryptedIdentityV3{
		WrappedNonce:  base64.StdEncoding.EncodeToString(st.Bytes(1)),
		KDFParameter1: base64.StdEncoding.EncodeToString(st.Bytes(2)),
		KDFParameter2: base64.StdEncoding.EncodeToString(st.Bytes(3)),
	}, nil
}

func (c *Client) GetE2EEGroupSharedKey(chatMid string, groupKeyID int) (*E2EEGroupSharedKey, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"getE2EEGroupSharedKey",
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(1)},
		thrift.Field{ID: 3, Type: thrift.TypeString, Value: chatMid},
		thrift.Field{ID: 4, Type: thrift.TypeI32, Value: int32(groupKeyID)},
	)
	if err != nil {
		return nil, classifyGroupKeyError("getE2EEGroupSharedKey", err)
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, fmt.Errorf("%w: empty response", ErrNoUsableE2EEGroupKey)
	}
	return decodeE2EEGroupSharedKey(st), nil
}

func (c *Client) GetLastE2EEGroupSharedKey(chatMid string) (*E2EEGroupSharedKey, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"getLastE2EEGroupSharedKey",
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(1)},
		thrift.Field{ID: 3, Type: thrift.TypeString, Value: chatMid},
	)
	if err != nil {
		return nil, classifyGroupKeyError("getLastE2EEGroupSharedKey", err)
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, fmt.Errorf("%w: empty response", ErrNoUsableE2EEGroupKey)
	}
	return decodeE2EEGroupSharedKey(st), nil
}

func classifyGroupKeyError(method string, err error) error {
	te, ok := asTalkExceptionError(err)
	if !ok {
		return err
	}
	switch {
	case te.Code == 5 && strings.EqualFold(strings.TrimSpace(te.Reason), "not found"):
		return fmt.Errorf("%w: %s", ErrGroupKeyNotFound, te.Reason)
	case te.Code == 98 && strings.Contains(strings.ToLower(te.Reason), "member settings off"):
		return fmt.Errorf("%w: %w", ErrNoUsableE2EEGroupKey, ErrMemberSettingsOff)
	case te.Code == 100 && strings.EqualFold(strings.TrimSpace(te.Reason), "exceed max member"):
		return fmt.Errorf("%w: %s", ErrNoUsableE2EEGroupKey, te.Reason)
	default:
		return err
	}
}

func (c *Client) NegotiateE2EEPublicKey(mid string) (*E2EEPublicKey, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"negotiateE2EEPublicKey",
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: mid},
	)
	if err != nil {
		return nil, err
	}
	res := reply.Struct(0)
	if res == nil {
		return nil, fmt.Errorf("%w: empty negotiateE2EEPublicKey result", ErrNoUsableE2EEPublicKey)
	}
	allowedTypes := res.IntList(1)
	specVersion := int(res.I32(3))
	if res.Has(3) && specVersion == -1 && len(allowedTypes) == 0 {
		return nil, fmt.Errorf("%w: %w", ErrNoUsableE2EEPublicKey, ErrE2EEPublicKeyDisabled)
	}
	pk := res.Struct(2)
	if pk == nil {
		return nil, fmt.Errorf("%w: missing publicKey in negotiateE2EEPublicKey", ErrNoUsableE2EEPublicKey)
	}
	return decodeE2EEPublicKeyStruct(pk, specVersion)
}

func (c *Client) GetE2EEPublicKey(mid string, keyVersion, keyID int) (*E2EEPublicKey, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"getE2EEPublicKey",
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: mid},
		thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(keyVersion)},
		thrift.Field{ID: 4, Type: thrift.TypeI32, Value: int32(keyID)},
	)
	if err != nil {
		return nil, err
	}
	pk := reply.Struct(0)
	if pk == nil {
		return nil, fmt.Errorf("%w: empty getE2EEPublicKey result", ErrNoUsableE2EEPublicKey)
	}
	return decodeE2EEPublicKeyStruct(pk, keyVersion)
}

func (c *Client) SendMessage(reqSeq int64, msg *Message) (*Message, error) {
	msgFields, err := encodeMessage(msg)
	if err != nil {
		return nil, err
	}
	reply, err := c.callTalk(
		c.requestContext(),
		"sendMessage",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeStruct, Value: msgFields},
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("sendMessage returned empty message")
	}
	return decodeMessage(st), nil
}

func (c *Client) GetSettingsContext(ctx context.Context) (*Settings, error) {
	reply, err := c.callTalk(ctx, "getSettings", thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(2)})
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("getSettings returned empty result")
	}
	return &Settings{
		IdentityProvider:   int(st.I32(40)),
		IdentityIdentifier: st.Str(41),
	}, nil
}

func (c *Client) UpdateSettingsAttributes2Context(ctx context.Context, reqSeq int64, attributes []int, settings Settings) error {
	var settingsFields []thrift.Field
	if settings.NotificationDisabledWithSub != nil {
		settingsFields = append(settingsFields, thrift.Field{
			ID:    18,
			Type:  thrift.TypeBool,
			Value: *settings.NotificationDisabledWithSub,
		})
	}
	attrItems := make([]any, len(attributes))
	for i, a := range attributes {
		attrItems[i] = int32(a)
	}
	_, err := c.callTalk(
		ctx,
		"updateSettingsAttributes2",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 3, Type: thrift.TypeStruct, Value: settingsFields},
		thrift.Field{ID: 4, Type: thrift.TypeSet, Value: thrift.Set{ElemType: thrift.TypeI32, Items: attrItems}},
	)
	return err
}

func (c *Client) React(reqSeq int64, messageID string, reactionType ReactionType) error {
	msgID, err := strconv.ParseInt(messageID, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid reaction message ID %q: %w", messageID, err)
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		{ID: 2, Type: thrift.TypeI64, Value: msgID},
		{ID: 3, Type: thrift.TypeStruct, Value: encodeReactionType(reactionType)},
	}
	_, err = c.callTalk(c.requestContext(), "react", thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields})
	return err
}

func (c *Client) CancelReaction(reqSeq int64, messageID string) error {
	msgID, err := strconv.ParseInt(messageID, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid cancelReaction message ID %q: %w", messageID, err)
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		{ID: 2, Type: thrift.TypeI64, Value: msgID},
	}
	_, err = c.callTalk(c.requestContext(), "cancelReaction", thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields})
	return err
}

func (c *Client) SendChatChecked(reqSeq int64, chatMid, messageID string) error {
	_, err := c.callTalk(
		c.requestContext(),
		"sendChatChecked",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: chatMid},
		thrift.Field{ID: 3, Type: thrift.TypeString, Value: messageID},
		thrift.Field{ID: 4, Type: thrift.TypeByte, Value: int8(0)},
	)
	return err
}

func (c *Client) GetContactsV2(mids []string) (*ContactsResponse, error) {
	items := make([]any, len(mids))
	for i, m := range mids {
		items[i] = m
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: items}},
	}
	reply, err := c.callTalk(
		c.requestContext(),
		"getContactsV2",
		thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields},
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
	)
	if err != nil {
		return nil, err
	}
	res := &ContactsResponse{Contacts: make(map[string]ContactWrapper)}
	if st := reply.Struct(0); st != nil {
		for _, entry := range st.Map(1) {
			mid := thrift.AsString(entry.Key)
			ce := thrift.AsStruct(entry.Value)
			if ce == nil {
				continue
			}
			if cs := ce.Struct(3); cs != nil {
				res.Contacts[mid] = ContactWrapper{Contact: decodeContact(cs)}
			}
		}
	}
	return res, nil
}

func (c *Client) GetBuddyProfile(mid string) (*BuddyProfile, error) {
	reply, err := c.callThrift(
		c.requestContext(),
		BuddyPath,
		ProtocolCompact,
		"getBuddyDetail",
		[]thrift.Field{{ID: 4, Type: thrift.TypeString, Value: mid}},
		nil,
		0,
	)
	if err == nil {
		if st := reply.Struct(0); st != nil {
			bp := &BuddyProfile{
				Mid: st.Str(1),
			}
			if bp.Mid == "" {
				bp.Mid = mid
			}
			// BuddyDetail doesn't always carry displayName; enrich from getContactsV2 if possible.
			if contacts, cErr := c.GetContactsV2([]string{mid}); cErr == nil {
				if cw, ok := contacts.Contacts[mid]; ok {
					bp.DisplayName = cw.Contact.EffectiveDisplayName()
					bp.PicturePath = cw.Contact.PicturePath
				}
			}
			return bp, nil
		}
	}
	// Fallback to getBuddyProfile on TalkService if BuddyService fails.
	reply2, err2 := c.callTalk(
		c.requestContext(),
		"getBuddyProfile",
		thrift.Field{ID: 1, Type: thrift.TypeString, Value: mid},
	)
	if err2 != nil {
		return nil, err
	}
	st := reply2.Struct(0)
	if st == nil {
		return nil, errors.New("getBuddyProfile returned empty result")
	}
	return &BuddyProfile{
		Mid:         st.Str(2),
		DisplayName: st.Str(4),
	}, nil
}

func (c *Client) GetSticonOwnershipByMid(mid string) ([]SticonOwnership, error) {
	return nil, fmt.Errorf("getSticonOwnershipByMid is not available on LEGY protocol for mid=%s", mid)
}

type OwnedProductSummary struct {
	ProductID string `json:"productId"`
	Type      int    `json:"type"`
}

func (c *Client) GetOwnedProductSummaries(mid string) ([]OwnedProductSummary, error) {
	products, err := c.GetOwnedProducts(c.requestContext(), SticonShop, "US")
	if err != nil {
		return nil, err
	}
	out := make([]OwnedProductSummary, 0, len(products))
	for _, p := range products {
		out = append(out, OwnedProductSummary{ProductID: p.ID})
	}
	return out, nil
}

func (c *Client) GetAllChatMids(withMemberChats, withInvitedChats bool) (*GetAllChatMidsResponse, error) {
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeBool, Value: withMemberChats},
		{ID: 2, Type: thrift.TypeBool, Value: withInvitedChats},
	}
	reply, err := c.callTalk(
		c.requestContext(),
		"getAllChatMids",
		thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields},
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return &GetAllChatMidsResponse{}, nil
	}
	return &GetAllChatMidsResponse{
		MemberChatMids:  st.StringList(1),
		InvitedChatMids: st.StringList(2),
	}, nil
}

func (c *Client) GetChats(mids []string, withMembers, withInvitees bool) (*GetChatsResponse, error) {
	return c.GetChatsContext(c.requestContext(), mids, withMembers, withInvitees)
}

func (c *Client) GetChatsContext(ctx context.Context, mids []string, withMembers, withInvitees bool) (*GetChatsResponse, error) {
	items := make([]any, len(mids))
	for i, m := range mids {
		items[i] = m
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: items}},
		{ID: 2, Type: thrift.TypeBool, Value: withMembers},
		{ID: 3, Type: thrift.TypeBool, Value: withInvitees},
	}
	reply, err := c.callTalk(
		ctx,
		"getChats",
		thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields},
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
	)
	if err != nil {
		return nil, err
	}
	res := &GetChatsResponse{}
	if st := reply.Struct(0); st != nil {
		for _, item := range st.List(1) {
			if cs := thrift.AsStruct(item); cs != nil {
				res.Chats = append(res.Chats, decodeChat(cs))
			}
		}
	}
	return res, nil
}

const (
	ChatAttributeName          = 1
	ChatAttributePictureStatus = 2
)

func (c *Client) UpdateChat(ctx context.Context, reqSeq int64, chat Chat, attribute int) error {
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		{ID: 2, Type: thrift.TypeStruct, Value: encodeChat(chat)},
		{ID: 3, Type: thrift.TypeI32, Value: int32(attribute)},
	}
	_, err := c.callTalk(ctx, "updateChat", thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields})
	return err
}

func (c *Client) GetRoomsV2(mids []string) ([]Room, error) {
	items := make([]any, len(mids))
	for i, m := range mids {
		items[i] = m
	}
	reply, err := c.callTalk(
		c.requestContext(),
		"getRoomsV2",
		thrift.Field{ID: 2, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: items}},
	)
	if err != nil {
		return nil, err
	}
	var rooms []Room
	for _, item := range reply.List(0) {
		rs := thrift.AsStruct(item)
		if rs == nil {
			continue
		}
		memberMids := make(FlexibleMidMap)
		for _, mid := range rs.StringList(40) {
			memberMids[mid] = true
		}
		for _, cItem := range rs.List(10) {
			if cs := thrift.AsStruct(cItem); cs != nil {
				if mid := cs.Str(1); mid != "" {
					memberMids[mid] = true
				}
			}
		}
		rooms = append(rooms, Room{MemberMids: memberMids})
	}
	return rooms, nil
}

func (c *Client) GetLastOpRevision() (int64, error) {
	return c.GetLastOpRevisionContext(c.requestContext())
}

func (c *Client) GetLastOpRevisionContext(ctx context.Context) (int64, error) {
	reply, err := c.callTalk(ctx, "getLastOpRevision")
	if err != nil {
		return 0, err
	}
	if !reply.Has(0) {
		return 0, errors.New("getLastOpRevision returned empty data")
	}
	return reply.I64(0), nil
}

func (c *Client) AcquireEncryptedAccessToken() (string, error) {
	if cached, ok := c.OBSTokenCache.get(); ok {
		return cached, nil
	}
	reply, err := c.callTalk(
		c.requestContext(),
		"acquireEncryptedAccessToken",
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(2)},
	)
	if err != nil {
		return "", err
	}
	raw := reply.Str(0)
	parts := strings.Split(raw, "\x1e")
	if len(parts) < 2 {
		return "", errors.New("invalid encrypted token format: missing separator")
	}
	token := parts[1]
	if expirySec, err := strconv.Atoi(parts[0]); err == nil && expirySec > 0 {
		c.OBSTokenCache.set(token, time.Now().Add(time.Duration(expirySec)*time.Second-obsTokenBuffer))
	}
	return token, nil
}

func (c *Client) AcquireChannelAccessToken(channelID string) (string, error) {
	if channelID == "" {
		return "", errors.New("channel ID is required")
	}
	c.channelTokenMu.Lock()
	defer c.channelTokenMu.Unlock()

	now := time.Now()
	if cached, ok := c.channelTokenCache[channelID]; ok &&
		cached.token != "" &&
		now.Before(cached.expiresAt) {
		return cached.token, nil
	}

	reply, err := c.callThrift(
		c.requestContext(),
		ChannelPath,
		ProtocolCompact,
		"issueChannelToken",
		[]thrift.Field{{ID: 1, Type: thrift.TypeString, Value: channelID}},
		nil,
		0,
	)
	if err != nil {
		return "", err
	}
	st := reply.Struct(0)
	if st == nil {
		return "", errors.New("issueChannelToken returned empty result")
	}
	token := st.Str(5)
	if token == "" {
		token = st.Str(1)
	}
	if token == "" {
		return "", errors.New("issueChannelToken returned an empty token")
	}
	expiresAt := parseChannelTokenExpirationInt64(st.I64(3), now)
	if c.channelTokenCache == nil {
		c.channelTokenCache = make(map[string]cachedChannelAccessToken)
	}
	c.channelTokenCache[channelID] = cachedChannelAccessToken{
		token:     token,
		expiresAt: expiresAt,
	}
	return token, nil
}

func parseChannelTokenExpirationInt64(numericValue int64, now time.Time) time.Time {
	fallback := now.Add(defaultChannelTokenLifetime)
	var expiresAt time.Time
	switch {
	case numericValue > 100_000_000_000:
		expiresAt = time.UnixMilli(numericValue)
	case numericValue > 1_000_000_000:
		expiresAt = time.Unix(numericValue, 0)
	case numericValue > 0:
		expiresAt = now.Add(time.Duration(numericValue) * time.Second)
	default:
		return fallback
	}
	if expiresAt.Before(now.Add(obsTokenBuffer)) {
		return fallback
	}
	return expiresAt.Add(-obsTokenBuffer)
}

func (c *Client) GetMessageBoxesContext(ctx context.Context, options MessageBoxesOptions) (*MessageBoxesResponse, error) {
	reqFields := []thrift.Field{
		{ID: 3, Type: thrift.TypeBool, Value: options.ActiveOnly},
		{ID: 4, Type: thrift.TypeI32, Value: int32(options.MessageBoxCountLimit)},
		{ID: 5, Type: thrift.TypeBool, Value: options.WithUnreadCount},
		{ID: 6, Type: thrift.TypeI32, Value: int32(options.LastMessagesPerMessageBoxCount)},
		{ID: 7, Type: thrift.TypeBool, Value: options.UnreadOnly},
	}
	if options.MinChatID != "" {
		reqFields = append([]thrift.Field{{ID: 1, Type: thrift.TypeString, Value: options.MinChatID}}, reqFields...)
	}
	reply, err := c.callTalk(
		ctx,
		"getMessageBoxes",
		thrift.Field{ID: 2, Type: thrift.TypeStruct, Value: reqFields},
		thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(2)},
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("getMessageBoxes returned empty result")
	}
	res := &MessageBoxesResponse{HasNext: st.Bool(2)}
	for _, item := range st.List(1) {
		if mb := thrift.AsStruct(item); mb != nil {
			res.MessageBoxes = append(res.MessageBoxes, decodeMessageBox(mb))
		}
	}
	return res, nil
}

func (c *Client) GetMessageBoxesByIDsContext(ctx context.Context, chatMids []string) (map[string]MessageBox, error) {
	items := make([]any, len(chatMids))
	for i, m := range chatMids {
		items[i] = m
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: items}},
		{ID: 2, Type: thrift.TypeBool, Value: true},
		{ID: 3, Type: thrift.TypeI32, Value: int32(1)},
	}
	reply, err := c.callTalk(
		ctx,
		"getMessageBoxesByIds",
		thrift.Field{ID: 2, Type: thrift.TypeStruct, Value: reqFields},
		thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(2)},
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, errors.New("getMessageBoxesByIds returned no message boxes")
	}
	out := make(map[string]MessageBox)
	for _, entry := range st.Map(1) {
		if mb := thrift.AsStruct(entry.Value); mb != nil {
			out[thrift.AsString(entry.Key)] = decodeMessageBox(mb)
		}
	}
	return out, nil
}

func (c *Client) GetRecentMessagesV2(chatMid string, limit int) ([]*Message, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"getRecentMessagesV2",
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: chatMid},
		thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(limit)},
	)
	if err != nil {
		return nil, err
	}
	return decodeMessageList(reply.List(0)), nil
}

func (c *Client) GetPreviousMessagesV2WithRequest(ctx context.Context, chatMid string, end MessageIDWrapper, count int) ([]*Message, error) {
	deliveredTime, _ := end.DeliveredTime.Int64()
	endMsgID := parseInt64String(end.MessageID)
	endFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI64, Value: deliveredTime},
		{ID: 2, Type: thrift.TypeI64, Value: endMsgID},
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeString, Value: chatMid},
		{ID: 2, Type: thrift.TypeStruct, Value: endFields},
		{ID: 3, Type: thrift.TypeI32, Value: int32(count)},
	}
	reply, err := c.callTalk(
		ctx,
		"getPreviousMessagesV2WithRequest",
		thrift.Field{ID: 2, Type: thrift.TypeStruct, Value: reqFields},
		thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(0)},
	)
	if err != nil {
		return nil, err
	}
	return decodeMessageList(reply.List(0)), nil
}

func (c *Client) UnsendMessage(reqSeq int64, messageID string) error {
	_, err := c.callTalk(
		c.requestContext(),
		"unsendMessage",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: messageID},
	)
	return err
}

func (c *Client) SendChatRemoved(reqSeq int64, chatMid, lastReadMessageId string, lastReadMessageTime int64) error {
	return c.SendChatRemovedContext(context.Background(), reqSeq, chatMid, lastReadMessageId, lastReadMessageTime)
}

func (c *Client) SendChatRemovedContext(ctx context.Context, reqSeq int64, chatMid, lastReadMessageID string, lastReadMessageTime int64) error {
	_, err := c.callTalk(
		ctx,
		"sendChatRemoved",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: chatMid},
		thrift.Field{ID: 3, Type: thrift.TypeString, Value: lastReadMessageID},
		thrift.Field{ID: 4, Type: thrift.TypeByte, Value: int8(0)},
	)
	return err
}

func (c *Client) CreateChat(mids []string, name string, chatType int) (*Chat, error) {
	items := make([]any, len(mids))
	for i, m := range mids {
		items[i] = m
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(0)},
		{ID: 2, Type: thrift.TypeI32, Value: int32(chatType)},
		{ID: 4, Type: thrift.TypeSet, Value: thrift.Set{ElemType: thrift.TypeString, Items: items}},
	}
	if name != "" {
		reqFields = append(reqFields, thrift.Field{ID: 3, Type: thrift.TypeString, Value: name})
	}
	reply, err := c.callTalk(c.requestContext(), "createChat", thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields})
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil || st.Struct(1) == nil {
		return nil, errors.New("createChat returned empty chat")
	}
	chat := decodeChat(st.Struct(1))
	return &chat, nil
}

func (c *Client) GetLastE2EEPublicKeys(chatMid string) (map[string]E2EEPeerPublicKey, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"getLastE2EEPublicKeys",
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: chatMid},
	)
	if err != nil {
		return nil, err
	}
	out := make(map[string]E2EEPeerPublicKey)
	for _, entry := range reply.Map(0) {
		mid := thrift.AsString(entry.Key)
		pk := thrift.AsStruct(entry.Value)
		if pk == nil {
			continue
		}
		out[mid] = E2EEPeerPublicKey{
			KeyID:   int(pk.I32(2)),
			KeyData: base64.StdEncoding.EncodeToString(pk.Bytes(4)),
		}
	}
	return out, nil
}

func (c *Client) RegisterE2EEGroupKey(keyVersion int, chatMid string, members []string, keyIds []int, encryptedSharedKeys []string) error {
	memberItems := make([]any, len(members))
	for i, m := range members {
		memberItems[i] = m
	}
	keyIDItems := make([]any, len(keyIds))
	for i, id := range keyIds {
		keyIDItems[i] = int32(id)
	}
	encKeyItems := make([]any, len(encryptedSharedKeys))
	for i, b64 := range encryptedSharedKeys {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return fmt.Errorf("decode encryptedSharedKey[%d]: %w", i, err)
		}
		encKeyItems[i] = raw
	}
	_, err := c.callTalk(
		c.requestContext(),
		"registerE2EEGroupKey",
		thrift.Field{ID: 2, Type: thrift.TypeI32, Value: int32(keyVersion)},
		thrift.Field{ID: 3, Type: thrift.TypeString, Value: chatMid},
		thrift.Field{ID: 4, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: memberItems}},
		thrift.Field{ID: 5, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeI32, Items: keyIDItems}},
		thrift.Field{ID: 6, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: encKeyItems}},
	)
	return err
}

func (c *Client) InviteIntoChat(ctx context.Context, reqSeq int64, chatMid string, mids []string) error {
	return c.callChatMembersRPC(ctx, "inviteIntoChat", reqSeq, chatMid, mids)
}

func (c *Client) DeleteOtherFromChat(ctx context.Context, reqSeq int64, chatMid string, mids []string) error {
	return c.callChatMembersRPC(ctx, "deleteOtherFromChat", reqSeq, chatMid, mids)
}

func (c *Client) CancelChatInvitation(ctx context.Context, reqSeq int64, chatMid string, mids []string) error {
	return c.callChatMembersRPC(ctx, "cancelChatInvitation", reqSeq, chatMid, mids)
}

func (c *Client) DeleteSelfFromChat(ctx context.Context, reqSeq int64, chatMid string) error {
	return c.callChatActionRPC(ctx, "deleteSelfFromChat", reqSeq, chatMid)
}

func (c *Client) InviteIntoRoom(ctx context.Context, reqSeq int64, roomMid string, mids []string) error {
	items := make([]any, len(mids))
	for i, m := range mids {
		items[i] = m
	}
	_, err := c.callTalk(
		ctx,
		"inviteIntoRoom",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: roomMid},
		thrift.Field{ID: 3, Type: thrift.TypeList, Value: thrift.List{ElemType: thrift.TypeString, Items: items}},
	)
	return err
}

func (c *Client) LeaveRoom(ctx context.Context, reqSeq int64, roomMid string) error {
	_, err := c.callTalk(
		ctx,
		"leaveRoom",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: roomMid},
	)
	return err
}

func (c *Client) callChatMembersRPC(ctx context.Context, method string, reqSeq int64, chatMid string, mids []string) error {
	items := make([]any, len(mids))
	for i, m := range mids {
		items[i] = m
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		{ID: 2, Type: thrift.TypeString, Value: chatMid},
		{ID: 3, Type: thrift.TypeSet, Value: thrift.Set{ElemType: thrift.TypeString, Items: items}},
	}
	_, err := c.callTalk(ctx, method, thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields})
	return err
}

func (c *Client) callChatActionRPC(ctx context.Context, method string, reqSeq int64, chatMid string) error {
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		{ID: 2, Type: thrift.TypeString, Value: chatMid},
	}
	_, err := c.callTalk(ctx, method, thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields})
	return err
}

func (c *Client) AcceptChatInvitation(reqSeq int64, chatMid string) error {
	return c.callChatActionRPC(c.requestContext(), "acceptChatInvitation", reqSeq, chatMid)
}

func (c *Client) RejectChatInvitation(reqSeq int64, chatMid string) error {
	return c.RejectChatInvitationContext(context.Background(), reqSeq, chatMid)
}

func (c *Client) RejectChatInvitationContext(ctx context.Context, reqSeq int64, chatMid string) error {
	return c.callChatActionRPC(ctx, "rejectChatInvitation", reqSeq, chatMid)
}

func (c *Client) FindContactByUserid(userid string) (*Contact, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"findContactByUserid",
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: userid},
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return nil, nil
	}
	contact := decodeContact(st)
	return &contact, nil
}

func (c *Client) FindContactByPhone(phone string) (*Contact, error) {
	reply, err := c.callTalk(
		c.requestContext(),
		"findContactsByPhone",
		thrift.Field{ID: 2, Type: thrift.TypeSet, Value: thrift.Set{ElemType: thrift.TypeString, Items: []any{phone}}},
	)
	if err != nil {
		return nil, err
	}
	for _, entry := range reply.Map(0) {
		if cs := thrift.AsStruct(entry.Value); cs != nil {
			contact := decodeContact(cs)
			if contact.Mid != "" {
				return &contact, nil
			}
		}
	}
	return nil, nil
}

func (c *Client) GetAllContactIds() ([]string, error) {
	reply, err := c.callTalk(c.requestContext(), "getAllContactIds", thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(2)})
	if err != nil {
		return nil, err
	}
	return reply.StringList(0), nil
}

func (c *Client) GetBlockedContactIds() ([]string, error) {
	reply, err := c.callTalk(c.requestContext(), "getBlockedContactIds", thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(2)})
	if err != nil {
		return nil, err
	}
	return reply.StringList(0), nil
}

func (c *Client) GetBlockedRecommendationIds() ([]string, error) {
	reply, err := c.callTalk(c.requestContext(), "getBlockedRecommendationIds", thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(2)})
	if err != nil {
		return nil, err
	}
	return reply.StringList(0), nil
}

func (c *Client) SetContactBlocked(ctx context.Context, reqSeq int64, mid string, blocked bool) error {
	if blocked {
		_, err := c.callTalk(
			ctx,
			"blockContact",
			thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
			thrift.Field{ID: 2, Type: thrift.TypeString, Value: mid},
		)
		return err
	}
	_, err := c.callTalk(
		ctx,
		"unblockContact",
		thrift.Field{ID: 1, Type: thrift.TypeI32, Value: int32(reqSeq)},
		thrift.Field{ID: 2, Type: thrift.TypeString, Value: mid},
		thrift.Field{ID: 3, Type: thrift.TypeString, Value: ""},
	)
	return err
}

func (c *Client) DetermineMediaMessageFlow(chatMid string) (*MediaMessageFlowResponse, error) {
	reqFields := []thrift.Field{{ID: 1, Type: thrift.TypeString, Value: chatMid}}
	reply, err := c.callTalk(
		c.requestContext(),
		"determineMediaMessageFlow",
		thrift.Field{ID: 1, Type: thrift.TypeStruct, Value: reqFields},
	)
	if err != nil {
		return nil, err
	}
	st := reply.Struct(0)
	if st == nil {
		return &MediaMessageFlowResponse{FlowMap: map[string]int{}}, nil
	}
	res := &MediaMessageFlowResponse{
		FlowMap:        make(map[string]int),
		CacheTTLMillis: strconv.FormatInt(st.I64(2), 10),
	}
	for _, entry := range st.Map(1) {
		k := strconv.FormatInt(thrift.AsI64(entry.Key), 10)
		res.FlowMap[k] = int(thrift.AsI64(entry.Value))
	}
	return res, nil
}

// --- Thrift decoders / encoders ---

func decodeTokenV3IssueResult(st thrift.Struct) *TokenV3IssueResult {
	res := &TokenV3IssueResult{
		AccessToken:             st.Str(1),
		RefreshToken:            st.Str(2),
		DurationUntilRefreshSec: strconv.FormatInt(st.I64(3), 10),
		LoginSessionID:          st.Str(5),
		TokenIssueTimeEpochSec:  strconv.FormatInt(st.I64(6), 10),
	}
	if rp := st.Struct(4); rp != nil {
		res.RefreshApiRetryPolicy = &RefreshApiRetryPolicy{
			InitialDelayInMillis: strconv.FormatInt(rp.I64(1), 10),
			MaxDelayInMillis:     strconv.FormatInt(rp.I64(2), 10),
			Multiplier:           rp.F64(3),
			JitterRate:           rp.F64(4),
		}
	}
	return res
}

func decodeLoginResult(st thrift.Struct) *LoginResult {
	res := &LoginResult{
		AuthToken:   st.Str(1),
		Certificate: st.Str(2),
		Verifier:    st.Str(3),
		PinCode:     st.Str(4),
		Type:        int(st.I32(5)),
		Message:     st.Str(7),
		Mid:         st.Str(10),
	}
	if ts := st.I64(6); ts != 0 {
		res.LastPrimaryBindTime = strconv.FormatInt(ts, 10)
	}
	if v3 := st.Struct(9); v3 != nil {
		res.TokenV3IssueResult = decodeTokenV3IssueResult(v3)
	}
	return res
}

func decodeE2EEPublicKeyStruct(pk thrift.Struct, defaultVersion int) (*E2EEPublicKey, error) {
	keyID := pk.I32(2)
	keyData := pk.Bytes(4)
	if len(keyData) == 0 || keyID == 0 {
		return nil, fmt.Errorf("%w: missing fields (pub=%t keyID=%d)", ErrNoUsableE2EEPublicKey, len(keyData) > 0, keyID)
	}
	ver := int(pk.I32(1))
	if ver == 0 {
		ver = defaultVersion
	}
	return &E2EEPublicKey{
		KeyID:       json.Number(strconv.FormatInt(int64(keyID), 10)),
		PublicKey:   base64.StdEncoding.EncodeToString(keyData),
		E2EEVersion: ver,
		CreatedTime: json.Number(strconv.FormatInt(pk.I64(5), 10)),
	}, nil
}

func decodeE2EEGroupSharedKey(st thrift.Struct) *E2EEGroupSharedKey {
	return &E2EEGroupSharedKey{
		KeyVersion:         int(st.I32(1)),
		GroupKeyID:         int(st.I32(2)),
		Creator:            st.Str(3),
		CreatorKeyID:       int(st.I32(4)),
		Receiver:           st.Str(5),
		ReceiverKeyID:      int(st.I32(6)),
		EncryptedSharedKey: base64.StdEncoding.EncodeToString(st.Bytes(7)),
		AllowedTypes:       st.IntList(8),
		SpecVersion:        int(st.I32(9)),
	}
}

func decodeContact(st thrift.Struct) Contact {
	return Contact{
		Mid:                   st.Str(1),
		DisplayName:           st.Str(22),
		StatusMessage:         st.Str(26),
		DisplayNameOverridden: st.Str(27),
		PicturePath:           st.Str(37),
		Settings:              st.I64(36),
		HasSettings:           st.Has(36),
	}
}

func decodeChat(st thrift.Struct) Chat {
	chat := Chat{
		Type:                 int(st.I32(1)),
		ChatMid:              st.Str(2),
		CreatedTime:          json.Number(strconv.FormatInt(st.I64(3), 10)),
		NotificationDisabled: st.Bool(4),
		FavoriteTimestamp:    json.Number(strconv.FormatInt(st.I64(5), 10)),
		ChatName:             st.Str(6),
		PicturePath:          st.Str(7),
	}
	if extra := st.Struct(8); extra != nil {
		if ge := extra.Struct(1); ge != nil {
			members := make(FlexibleMidMap)
			for _, e := range ge.Map(4) {
				members[thrift.AsString(e.Key)] = true
			}
			invitees := make(FlexibleMidMap)
			for _, e := range ge.Map(5) {
				invitees[thrift.AsString(e.Key)] = true
			}
			chat.Extra.GroupExtra = &GroupExtra{
				CreatorMid:        ge.Str(1),
				PreventedByTicket: ge.Bool(2),
				InvitationTicket:  ge.Str(3),
				MemberMids:        members,
				InviteeMids:       invitees,
				AddFriendDisabled: ge.Bool(6),
				TicketDisabled:    ge.Bool(7),
				AutoName:          ge.Bool(8),
			}
		}
		if extra.Has(2) {
			chat.Extra.PeerExtra = &PeerExtra{}
		}
	}
	return chat
}

func encodeChat(chat Chat) []thrift.Field {
	createdTime, _ := chat.CreatedTime.Int64()
	favTs, _ := chat.FavoriteTimestamp.Int64()
	fields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI32, Value: int32(chat.Type)},
		{ID: 2, Type: thrift.TypeString, Value: chat.ChatMid},
		{ID: 3, Type: thrift.TypeI64, Value: createdTime},
		{ID: 4, Type: thrift.TypeBool, Value: chat.NotificationDisabled},
		{ID: 5, Type: thrift.TypeI64, Value: favTs},
		{ID: 6, Type: thrift.TypeString, Value: chat.ChatName},
		{ID: 7, Type: thrift.TypeString, Value: chat.PicturePath},
	}
	if chat.Extra.GroupExtra != nil {
		ge := chat.Extra.GroupExtra
		memberEntries := make([]thrift.MapEntry, 0, len(ge.MemberMids))
		for mid := range ge.MemberMids {
			memberEntries = append(memberEntries, thrift.MapEntry{Key: mid, Value: int64(0)})
		}
		inviteeEntries := make([]thrift.MapEntry, 0, len(ge.InviteeMids))
		for mid := range ge.InviteeMids {
			inviteeEntries = append(inviteeEntries, thrift.MapEntry{Key: mid, Value: int64(0)})
		}
		geFields := []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: ge.CreatorMid},
			{ID: 2, Type: thrift.TypeBool, Value: ge.PreventedByTicket},
			{ID: 3, Type: thrift.TypeString, Value: ge.InvitationTicket},
			{ID: 4, Type: thrift.TypeMap, Value: thrift.Map{KeyType: thrift.TypeString, ValType: thrift.TypeI64, Entries: memberEntries}},
			{ID: 5, Type: thrift.TypeMap, Value: thrift.Map{KeyType: thrift.TypeString, ValType: thrift.TypeI64, Entries: inviteeEntries}},
			{ID: 6, Type: thrift.TypeBool, Value: ge.AddFriendDisabled},
			{ID: 7, Type: thrift.TypeBool, Value: ge.TicketDisabled},
			{ID: 8, Type: thrift.TypeBool, Value: ge.AutoName},
		}
		fields = append(fields, thrift.Field{
			ID:    8,
			Type:  thrift.TypeStruct,
			Value: []thrift.Field{{ID: 1, Type: thrift.TypeStruct, Value: geFields}},
		})
	}
	return fields
}

func decodeMessageBox(st thrift.Struct) MessageBox {
	mb := MessageBox{
		ID:          st.Str(1),
		MidType:     int(st.I32(2)),
		UnreadCount: json.Number(strconv.FormatInt(st.I64(6), 10)),
	}
	if lastSeen := st.I64(5); lastSeen != 0 {
		mb.LastSeenMessageID = strconv.FormatInt(lastSeen, 10)
	}
	if lastRemoved := st.I64(8); lastRemoved > 0 {
		mb.LastRemovedMessageID = strconv.FormatInt(lastRemoved, 10)
	}
	if ld := st.Struct(4); ld != nil {
		mb.LastDeliveredMessageID = &MessageIDWrapper{
			DeliveredTime: json.Number(strconv.FormatInt(ld.I64(1), 10)),
			MessageID:     strconv.FormatInt(ld.I64(2), 10),
		}
	}
	for _, m := range decodeMessageList(st.List(7)) {
		mb.LastMessages = append(mb.LastMessages, *m)
	}
	return mb
}

func decodeMessageList(items []any) []*Message {
	if len(items) == 0 {
		return nil
	}
	out := make([]*Message, 0, len(items))
	for _, it := range items {
		if ms := thrift.AsStruct(it); ms != nil {
			out = append(out, decodeMessage(ms))
		}
	}
	return out
}

func decodeMessage(st thrift.Struct) *Message {
	msg := &Message{
		From:                      st.Str(1),
		To:                        st.Str(2),
		ToType:                    int(st.I32(3)),
		ID:                        st.Str(4),
		CreatedTime:               json.Number(strconv.FormatInt(st.I64(5), 10)),
		DeliveredTime:             json.Number(strconv.FormatInt(st.I64(6), 10)),
		Text:                      st.Str(10),
		HasContent:                st.Bool(14),
		ContentType:               int(st.I32(15)),
		ContentMetadata:           st.StringMap(18),
		SessionID:                 int(st.Byte(19)),
		RelatedMessageID:          st.Str(21),
		MessageRelationType:       int(st.I32(22)),
		RelatedMessageServiceCode: int(st.I32(24)),
	}
	if loc := st.Struct(11); loc != nil {
		msg.Location = &MessageLocation{
			Title:     loc.Str(1),
			Address:   loc.Str(2),
			Latitude:  loc.F64(3),
			Longitude: loc.F64(4),
		}
	}
	if rawChunks := st.List(20); len(rawChunks) > 0 {
		msg.Chunks = make([]string, len(rawChunks))
		for i, ch := range rawChunks {
			msg.Chunks[i] = base64.StdEncoding.EncodeToString(thrift.AsBytes(ch))
		}
	}
	if rawReactions := st.List(27); len(rawReactions) > 0 {
		msg.Reactions = make([]MessageReaction, 0, len(rawReactions))
		for _, r := range rawReactions {
			rs := thrift.AsStruct(r)
			if rs == nil {
				continue
			}
			mr := MessageReaction{
				FromUserMID: rs.Str(1),
				AtMillis:    json.Number(strconv.FormatInt(rs.I64(2), 10)),
			}
			if rt := rs.Struct(3); rt != nil {
				mr.ReactionType = decodeReactionType(rt)
			}
			msg.Reactions = append(msg.Reactions, mr)
		}
	}
	return msg
}

func encodeMessage(msg *Message) ([]thrift.Field, error) {
	createdTime, _ := msg.CreatedTime.Int64()
	deliveredTime, _ := msg.DeliveredTime.Int64()
	var fields []thrift.Field
	if msg.From != "" {
		fields = append(fields, thrift.Field{ID: 1, Type: thrift.TypeString, Value: msg.From})
	}
	if msg.To != "" {
		fields = append(fields, thrift.Field{ID: 2, Type: thrift.TypeString, Value: msg.To})
	}
	fields = append(fields,
		thrift.Field{ID: 3, Type: thrift.TypeI32, Value: int32(msg.ToType)},
	)
	if msg.ID != "" {
		fields = append(fields, thrift.Field{ID: 4, Type: thrift.TypeString, Value: msg.ID})
	}
	fields = append(fields,
		thrift.Field{ID: 5, Type: thrift.TypeI64, Value: createdTime},
		thrift.Field{ID: 6, Type: thrift.TypeI64, Value: deliveredTime},
	)
	if msg.Text != "" {
		fields = append(fields, thrift.Field{ID: 10, Type: thrift.TypeString, Value: msg.Text})
	}
	if msg.Location != nil {
		locFields := []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: msg.Location.Title},
			{ID: 2, Type: thrift.TypeString, Value: msg.Location.Address},
			{ID: 3, Type: thrift.TypeDouble, Value: msg.Location.Latitude},
			{ID: 4, Type: thrift.TypeDouble, Value: msg.Location.Longitude},
		}
		fields = append(fields, thrift.Field{ID: 11, Type: thrift.TypeStruct, Value: locFields})
	}
	fields = append(fields,
		thrift.Field{ID: 14, Type: thrift.TypeBool, Value: msg.HasContent},
		thrift.Field{ID: 15, Type: thrift.TypeI32, Value: int32(msg.ContentType)},
	)
	if len(msg.ContentMetadata) > 0 {
		entries := make([]thrift.MapEntry, 0, len(msg.ContentMetadata))
		for k, v := range msg.ContentMetadata {
			entries = append(entries, thrift.MapEntry{Key: k, Value: v})
		}
		fields = append(fields, thrift.Field{
			ID:    18,
			Type:  thrift.TypeMap,
			Value: thrift.Map{KeyType: thrift.TypeString, ValType: thrift.TypeString, Entries: entries},
		})
	}
	fields = append(fields, thrift.Field{ID: 19, Type: thrift.TypeByte, Value: int8(msg.SessionID)})
	if len(msg.Chunks) > 0 {
		chunkItems := make([]any, len(msg.Chunks))
		for i, ch := range msg.Chunks {
			raw, err := base64.StdEncoding.DecodeString(ch)
			if err != nil {
				return nil, fmt.Errorf("decode message chunk[%d]: %w", i, err)
			}
			chunkItems[i] = raw
		}
		fields = append(fields, thrift.Field{
			ID:    20,
			Type:  thrift.TypeList,
			Value: thrift.List{ElemType: thrift.TypeString, Items: chunkItems},
		})
	}
	if msg.RelatedMessageID != "" {
		fields = append(fields, thrift.Field{ID: 21, Type: thrift.TypeString, Value: msg.RelatedMessageID})
	}
	if msg.MessageRelationType != 0 {
		fields = append(fields, thrift.Field{ID: 22, Type: thrift.TypeI32, Value: int32(msg.MessageRelationType)})
	}
	if msg.RelatedMessageServiceCode != 0 {
		fields = append(fields, thrift.Field{ID: 24, Type: thrift.TypeI32, Value: int32(msg.RelatedMessageServiceCode)})
	}
	return fields, nil
}

func decodeReactionType(st thrift.Struct) ReactionType {
	rt := ReactionType{
		PredefinedReactionType: int(st.I32(1)),
	}
	if paid := st.Struct(2); paid != nil {
		rt.PaidReactionType = &PaidReactionType{
			ProductID:    paid.Str(1),
			EmojiID:      paid.Str(2),
			ResourceType: int(paid.I32(3)),
			Version:      int(paid.I64(4)),
		}
	}
	return rt
}

func encodeReactionType(rt ReactionType) []thrift.Field {
	if rt.PaidReactionType != nil {
		paidFields := []thrift.Field{
			{ID: 1, Type: thrift.TypeString, Value: rt.PaidReactionType.ProductID},
			{ID: 2, Type: thrift.TypeString, Value: rt.PaidReactionType.EmojiID},
			{ID: 3, Type: thrift.TypeI32, Value: int32(rt.PaidReactionType.ResourceType)},
			{ID: 4, Type: thrift.TypeI64, Value: int64(rt.PaidReactionType.Version)},
		}
		return []thrift.Field{{ID: 2, Type: thrift.TypeStruct, Value: paidFields}}
	}
	return []thrift.Field{{ID: 1, Type: thrift.TypeI32, Value: int32(rt.PredefinedReactionType)}}
}

func decodeOperation(st thrift.Struct) Operation {
	op := Operation{
		Revision:    json.Number(strconv.FormatInt(st.I64(1), 10)),
		CreatedTime: json.Number(strconv.FormatInt(st.I64(2), 10)),
		Type:        int(st.I32(3)),
		ReqSeq:      int(st.I32(4)),
		Param1:      st.Str(10),
		Param2:      st.Str(11),
		Param3:      st.Str(12),
	}
	if ms := st.Struct(20); ms != nil {
		op.Message = decodeMessage(ms)
	}
	return op
}
