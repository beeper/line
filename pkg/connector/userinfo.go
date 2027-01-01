package connector

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nyaruka/phonenumbers"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/connector/handlers"
	"github.com/beeper/line/pkg/line"
)

var _ bridgev2.IdentifierResolvingNetworkAPI = (*LineClient)(nil)

func (lc *LineClient) HandleMatrixReadReceipt(ctx context.Context, read *bridgev2.MatrixReadReceipt) error {
	if read.ReadUpTo.IsZero() && read.EventID == "" {
		return nil
	}

	targetID := string(read.EventID)
	if read.EventID != "" {
		msg, err := lc.UserLogin.Bridge.DB.Message.GetPartByMXID(ctx, read.EventID)
		if err == nil && msg != nil && msg.ID != "" {
			if msg.Room != read.Portal.PortalKey {
				return nil
			}
			targetID = string(msg.ID)
		}
	}

	if targetID == "" || strings.HasPrefix(targetID, "$") || strings.HasPrefix(targetID, ringCallIDPrefix) {
		return nil
	}

	lc.noteOwnRead(string(read.Portal.ID), targetID)
	reqSeq := lc.nextUntrackedReqSeq()
	_, err := lc.callLine(ctx, func(client *line.Client) error {
		return client.SendChatChecked(int64(reqSeq), string(read.Portal.ID), targetID)
	})
	return err
}

func (lc *LineClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	caps := &event.RoomFeatures{
		ID:               "dev.highest.matrix.line.capabilities.2026_12_11_v2",
		MaxTextLength:    10000,
		Reply:            event.CapLevelFullySupported,
		Reaction:         event.CapLevelPartialSupport,
		ReactionCount:    1,
		AllowedReactions: getLineAllowedReactions(),
		ReadReceipts:     true,
		Delete:           event.CapLevelFullySupported,
		DeleteMaxAge:     &jsontime.Seconds{Duration: 24 * time.Hour},
		DeleteChat:       true,
		LocationMessage:  event.CapLevelFullySupported,
		// Pending LINE group invitations surface as Beeper message requests. AcceptWithMessage
		// is intentionally left unset so that sending a message implicitly accepts the invite
		// (bridgev2 autoAcceptMessageRequest) — LINE rejects messages to un-joined groups.
		MessageRequest: &event.MessageRequestFeatures{
			AcceptWithButton: event.CapLevelFullySupported,
		},
		File: event.FileFeatureMap{
			event.MsgImage: {
				Caption: event.CapLevelRejected,
				MaxSize: handlers.BeeperMaxFileSize,
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/jpeg":    event.CapLevelFullySupported,
					"image/png":     event.CapLevelFullySupported,
					"image/gif":     event.CapLevelFullySupported,
					"image/webp":    event.CapLevelFullySupported,
					"image/avif":    event.CapLevelFullySupported,
					"image/bmp":     event.CapLevelFullySupported,
					"image/tiff":    event.CapLevelFullySupported,
					"image/svg+xml": event.CapLevelFullySupported,
					"image/heic":    event.CapLevelFullySupported,
					"image/heif":    event.CapLevelFullySupported,
					"image/jxl":     event.CapLevelFullySupported,
				},
			},
			event.CapMsgGIF: {
				Caption: event.CapLevelRejected,
				MaxSize: int64(lineMediaSizeLimits[event.MsgImage]),
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/gif": event.CapLevelFullySupported,
				},
			},
			event.CapMsgSticker: {
				Caption: event.CapLevelRejected,
				MaxSize: handlers.BeeperMaxFileSize,
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/png":  event.CapLevelFullySupported,
					"image/gif":  event.CapLevelFullySupported,
					"image/webp": event.CapLevelFullySupported,
					"image/jpeg": event.CapLevelFullySupported,
				},
			},
			event.MsgFile: {
				Caption: event.CapLevelRejected,
				MaxSize: handlers.BeeperMaxFileSize,
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/gif": event.CapLevelFullySupported,
					"*/*":       event.CapLevelFullySupported,
				},
			},
			event.MsgVideo: {
				Caption: event.CapLevelRejected,
				MaxSize: handlers.BeeperMaxFileSize,
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"video/mp4":        event.CapLevelFullySupported,
					"video/webm":       event.CapLevelFullySupported,
					"video/quicktime":  event.CapLevelFullySupported,
					"video/3gpp":       event.CapLevelFullySupported,
					"video/x-matroska": event.CapLevelFullySupported,
					"video/mpeg":       event.CapLevelFullySupported,
					"video/ogg":        event.CapLevelFullySupported,
					"video/x-msvideo":  event.CapLevelFullySupported,
				},
			},
			event.MsgAudio: {
				Caption: event.CapLevelRejected,
				MaxSize: handlers.BeeperMaxFileSize,
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"audio/mpeg":  event.CapLevelFullySupported,
					"audio/ogg":   event.CapLevelFullySupported,
					"audio/mp4":   event.CapLevelFullySupported,
					"audio/x-m4a": event.CapLevelFullySupported,
					"audio/aac":   event.CapLevelFullySupported,
					"audio/wav":   event.CapLevelFullySupported,
					"audio/x-wav": event.CapLevelFullySupported,
					"audio/flac":  event.CapLevelFullySupported,
					"audio/opus":  event.CapLevelFullySupported,
					"audio/webm":  event.CapLevelFullySupported,
					"audio/amr":   event.CapLevelFullySupported,
					"audio/3gpp":  event.CapLevelFullySupported,
				},
			},
			event.CapMsgVoice: {
				Caption: event.CapLevelRejected,
				MaxSize: handlers.BeeperMaxFileSize,
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"audio/ogg":   event.CapLevelFullySupported,
					"audio/mp4":   event.CapLevelFullySupported,
					"audio/mpeg":  event.CapLevelFullySupported,
					"audio/x-m4a": event.CapLevelFullySupported,
					"audio/aac":   event.CapLevelFullySupported,
					"audio/wav":   event.CapLevelFullySupported,
					"audio/x-wav": event.CapLevelFullySupported,
					"audio/flac":  event.CapLevelFullySupported,
					"audio/opus":  event.CapLevelFullySupported,
					"audio/webm":  event.CapLevelFullySupported,
					"audio/amr":   event.CapLevelFullySupported,
					"audio/3gpp":  event.CapLevelFullySupported,
				},
			},
		},
	}
	if portal != nil && portal.RoomType == database.RoomTypeDM && !lc.isOwnMID(string(portal.ID)) {
		caps.ID += "+dm"
		caps.BlockUser = true
	} else if portal != nil && isLegacyRoomMID(string(portal.ID)) {
		caps.ID += "+room"
		caps.Formatting = event.FormattingFeatureMap{
			event.FmtUserLink: event.CapLevelFullySupported,
		}
		caps.MemberActions = event.MemberFeatureMap{
			event.MemberActionInvite: event.CapLevelFullySupported,
			event.MemberActionLeave:  event.CapLevelFullySupported,
		}
	} else if portal != nil && isEditableGroupMID(string(portal.ID)) {
		caps.ID += "+group"
		caps.Formatting = event.FormattingFeatureMap{
			event.FmtUserLink:      event.CapLevelFullySupported,
			event.FmtAtRoomMention: event.CapLevelFullySupported,
		}
		caps.State = event.StateFeatureMap{
			event.StateRoomName.Type:   {Level: event.CapLevelFullySupported},
			event.StateRoomAvatar.Type: {Level: event.CapLevelFullySupported},
		}
		caps.MemberActions = event.MemberFeatureMap{
			event.MemberActionInvite:       event.CapLevelFullySupported,
			event.MemberActionKick:         event.CapLevelFullySupported,
			event.MemberActionLeave:        event.CapLevelFullySupported,
			event.MemberActionRevokeInvite: event.CapLevelFullySupported,
		}
	} else if portal == nil {
		caps.MemberActions = event.MemberFeatureMap{
			event.MemberActionInvite:       event.CapLevelFullySupported,
			event.MemberActionKick:         event.CapLevelFullySupported,
			event.MemberActionLeave:        event.CapLevelFullySupported,
			event.MemberActionRevokeInvite: event.CapLevelFullySupported,
		}
	}
	if lc.UserLogin == nil || lc.UserLogin.Bridge == nil || lc.UserLogin.Bridge.Config == nil || !lc.UserLogin.Bridge.Config.BridgeMatrixLeave {
		delete(caps.MemberActions, event.MemberActionLeave)
		caps.ID += "+no-leave"
	}
	return caps
}

func (lc *LineClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return userID == networkid.UserID(lc.UserLogin.ID)
}

func (lc *LineClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	mid := string(portal.ID)
	lowerMid := strings.ToLower(mid)
	if strings.HasPrefix(lowerMid, "c") || strings.HasPrefix(lowerMid, "r") {
		var chat *line.Chat
		if strings.HasPrefix(lowerMid, "r") {
			// Legacy multi-person rooms aren't returned by getChats.
			_, rooms, err := callLineResult(lc, ctx, func(client *line.Client) ([]line.Room, error) {
				return client.GetRoomsV2([]string{mid})
			})
			if err != nil {
				return nil, err
			}
			if len(rooms) == 0 {
				return nil, fmt.Errorf("room not found")
			}
			chat = &line.Chat{
				ChatMid: mid,
				Type:    1,
				Extra:   line.ChatExtra{GroupExtra: &line.GroupExtra{MemberMids: rooms[0].MemberMids}},
			}
		} else {
			_, res, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetChatsResponse, error) {
				return client.GetChats([]string{mid}, true, true)
			})
			if err != nil {
				return nil, err
			}
			if len(res.Chats) == 0 {
				return nil, fmt.Errorf("chat not found")
			}
			chat = &res.Chats[0]
		}
		info := lc.chatToChatInfo(ctx, chat, true)
		if strings.HasPrefix(lowerMid, "r") {
			info.UserLocal = nil
		}
		if portal.MXID == "" && lc.shouldSkipDeletedChat(mid, "") {
			lc.stripRemoteMembersFromInitialChatInfo(info)
		}
		return info, nil
	}

	contact, contactErr := lc.lookupContact(ctx, string(portal.ID))
	if contactErr != nil {
		contact = line.Contact{Mid: mid, DisplayName: mid}
	}
	dmType := database.RoomTypeDM
	chatName := contact.EffectiveDisplayName()
	info := &bridgev2.ChatInfo{
		Type:        &dmType,
		Name:        &chatName,
		Avatar:      lc.avatarFromPicturePath(contact.PicturePath),
		UserBlocked: ptr.Ptr(lc.isUserBlocked(mid)),
		CanBackfill: true,
		Members: &bridgev2.ChatMemberList{
			IsFull: true,
			MemberMap: chatMemberMapFromList([]bridgev2.ChatMember{
				{
					EventSender: bridgev2.EventSender{
						IsFromMe: true,
						Sender:   networkid.UserID(lc.UserLogin.ID),
					},
					Membership: event.MembershipJoin,
					PowerLevel: ptr.Ptr(100),
				},
				{
					EventSender: bridgev2.EventSender{
						Sender: networkid.UserID(portal.ID),
					},
					Membership: event.MembershipJoin,
					PowerLevel: ptr.Ptr(0),
				},
			}),
		},
	}
	if contactErr == nil && contact.HasSettings {
		lc.setNativeMute(ctx, info, mid, contact.NotificationDisabled())
	}
	return info, nil
}

func (lc *LineClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	contact, err := lc.lookupContact(ctx, string(ghost.ID))
	if err != nil {
		return nil, err
	}
	name := contact.EffectiveDisplayName()
	if name == string(ghost.ID) {
		return &bridgev2.UserInfo{Identifiers: []string{string(ghost.ID)}}, nil
	}
	return &bridgev2.UserInfo{
		Identifiers: []string{string(ghost.ID)},
		Name:        &name,
		Avatar:      lc.avatarFromPicturePath(contact.PicturePath),
	}, nil
}

func (lc *LineClient) getContact(ctx context.Context, mid string) line.Contact {
	contact, err := lc.lookupContact(ctx, mid)
	if err != nil {
		return line.Contact{Mid: mid, DisplayName: mid}
	}
	return contact
}

func (lc *LineClient) cachedUserInfo(mid string) *bridgev2.UserInfo {
	contact, ok := lc.getCachedContact(mid)
	if !ok {
		return nil
	}
	name := contact.EffectiveDisplayName()
	if name == mid {
		return nil
	}
	return &bridgev2.UserInfo{
		Identifiers: []string{mid},
		Name:        &name,
		Avatar:      lc.avatarFromPicturePath(contact.PicturePath),
	}
}

func (lc *LineClient) getCachedContact(mid string) (line.Contact, bool) {
	lc.cacheMu.Lock()
	cached, ok := lc.contactCache[mid]
	lc.cacheMu.Unlock()
	if ok && time.Since(cached.cachedAt) < contactCacheTTL {
		return cached.Contact, true
	}
	return line.Contact{}, false
}

func (lc *LineClient) lookupContact(ctx context.Context, mid string) (line.Contact, error) {
	if contact, ok := lc.getCachedContact(mid); ok {
		return contact, nil
	}

	// Use GetProfile for our own user data
	if mid == lc.Mid || mid == string(lc.UserLogin.ID) {
		_, profile, err := callLineResult(lc, ctx, func(client *line.Client) (*line.Profile, error) {
			return client.GetProfile()
		})
		if err != nil {
			return line.Contact{}, err
		} else if profile == nil {
			return line.Contact{}, fmt.Errorf("getProfile returned no profile")
		}
		contact := line.Contact{Mid: mid, DisplayName: profile.DisplayName, PicturePath: profile.PicturePath}
		lc.setCachedContact(mid, contact)
		return contact, nil
	}

	if err := lc.fetchContacts(ctx, []string{mid}); err != nil {
		return line.Contact{}, err
	}
	if contact, ok := lc.getCachedContact(mid); ok {
		return contact, nil
	}
	return line.Contact{Mid: mid, DisplayName: mid}, nil
}

func (lc *LineClient) fetchContacts(ctx context.Context, mids []string) error {
	pending := make([]string, 0, len(mids))
	seen := make(map[string]struct{}, len(mids))
	for _, mid := range mids {
		if _, ok := seen[mid]; ok || !isUserMID(mid) || lc.isOwnMID(mid) {
			continue
		}
		seen[mid] = struct{}{}
		if _, ok := lc.getCachedContact(mid); !ok {
			pending = append(pending, mid)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	slots := make(chan struct{}, contactFetchConcurrency)
	for batch := range slices.Chunk(pending, contactFetchBatchSize) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if err := lc.fetchContactBatch(ctx, batch); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		})
	}
	wg.Wait()
	return firstErr
}

func (lc *LineClient) fetchContactBatch(ctx context.Context, mids []string) error {
	client, res, err := callLineResult(lc, ctx, func(client *line.Client) (*line.ContactsResponse, error) {
		return client.GetContactsV2(mids)
	})
	if err != nil {
		return err
	}
	for _, mid := range mids {
		if wrapper, ok := res.Contacts[mid]; ok && wrapper.Contact.Mid != "" {
			lc.setCachedContact(mid, wrapper.Contact)
			continue
		}
		// Fall back to BuddyService for official/business accounts
		lc.UserLogin.Bridge.Log.Debug().Str("mid", mid).Msg("Contact not found via GetContactsV2, trying BuddyService")
		var buddy *line.BuddyProfile
		client, buddy, err = callLineResultUsing(lc, ctx, client, func(client *line.Client) (*line.BuddyProfile, error) {
			return client.GetBuddyProfile(mid)
		})
		if err == nil && buddy != nil {
			lc.UserLogin.Bridge.Log.Debug().Str("mid", mid).Str("display_name", buddy.DisplayName).Str("picture_path", buddy.PicturePath).Msg("Got buddy profile")
			lc.setCachedContact(mid, line.Contact{Mid: mid, DisplayName: buddy.DisplayName, PicturePath: buddy.PicturePath})
			continue
		}
		if err != nil {
			lc.UserLogin.Bridge.Log.Debug().Err(err).Str("mid", mid).Msg("BuddyService lookup also failed")
			if isTransientLineError(err) || ctx.Err() != nil {
				return err
			}
		}
		lc.setCachedContact(mid, line.Contact{Mid: mid, DisplayName: mid})
	}
	return nil
}

// setCachedContact stores a contact in the cache under lc.cacheMu.
func (lc *LineClient) setCachedContact(mid string, contact line.Contact) {
	lc.cacheMu.Lock()
	if lc.contactCache == nil {
		lc.contactCache = make(map[string]cachedContact)
	}
	lc.contactCache[mid] = cachedContact{Contact: contact, cachedAt: time.Now()}
	lc.cacheMu.Unlock()
}

var lineUserMIDRegex = regexp.MustCompile(`^[Uu][A-Za-z0-9_-]{32,}$`)

func linePhoneQuery(identifier string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(identifier), "tel:")
	if !strings.HasPrefix(trimmed, "+") {
		return "", false
	}
	cleaned, err := bridgev2.CleanPhoneNumber(trimmed)
	if err != nil {
		return "", false
	}
	num, err := phonenumbers.Parse(cleaned, "")
	if err != nil || !phonenumbers.IsPossibleNumber(num) {
		return "", false
	}
	return fmt.Sprintf("+%d %s", num.GetCountryCode(), phonenumbers.GetNationalSignificantNumber(num)), true
}

func isInvalidUseridError(err error) bool {
	return err != nil && strings.Contains(err.Error(), `"reason":"userid is invalid"`)
}

func (lc *LineClient) resolveIdentifierMID(ctx context.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if lineUserMIDRegex.MatchString(identifier) {
		return identifier, nil
	}
	var contact *line.Contact
	var err error
	if phone, ok := linePhoneQuery(identifier); ok {
		_, contact, err = callLineResult(lc, ctx, func(client *line.Client) (*line.Contact, error) {
			return client.FindContactByPhone(phone)
		})
	} else {
		userID := strings.ToLower(strings.TrimPrefix(identifier, "@"))
		_, contact, err = callLineResult(lc, ctx, func(client *line.Client) (*line.Contact, error) {
			return client.FindContactByUserid(userID)
		})
	}
	if line.IsTalkExceptionNotFound(err) || isInvalidUseridError(err) || (err == nil && (contact == nil || contact.Mid == "")) {
		return "", bridgev2.WrapRespErr(fmt.Errorf("no LINE user found for %q", identifier), mautrix.MNotFound)
	} else if err != nil {
		return "", fmt.Errorf("failed to look up LINE user: %w", err)
	}
	lc.setCachedContact(contact.Mid, *contact)
	return contact.Mid, nil
}

func (lc *LineClient) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	mid, err := lc.resolveIdentifierMID(ctx, identifier)
	if err != nil {
		return nil, err
	}
	userID := makeUserID(mid)
	portalID := networkid.PortalKey{ID: makePortalID(string(userID)), Receiver: lc.UserLogin.ID}
	ghost, err := lc.UserLogin.Bridge.GetGhostByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get ghost: %w", err)
	}
	portal, err := lc.UserLogin.Bridge.GetPortalByKey(ctx, portalID)
	if err != nil {
		return nil, fmt.Errorf("failed to get portal: %w", err)
	}
	ghostInfo, _ := lc.GetUserInfo(ctx, ghost)
	portalInfo, _ := lc.GetChatInfo(ctx, portal)
	return &bridgev2.ResolveIdentifierResponse{
		Ghost:    ghost,
		UserID:   userID,
		UserInfo: ghostInfo,
		Chat:     &bridgev2.CreateChatResponse{Portal: portal, PortalKey: portalID, PortalInfo: portalInfo},
	}, nil
}

func (lc *LineClient) midToResolveIdentifier(ctx context.Context, mid string) *bridgev2.ResolveIdentifierResponse {
	if mid == lc.Mid || mid == string(lc.UserLogin.ID) {
		return nil
	}
	userID := makeUserID(mid)
	ghost, err := lc.UserLogin.Bridge.GetGhostByID(ctx, userID)
	if err != nil {
		return nil
	}
	userInfo, _ := lc.GetUserInfo(ctx, ghost)
	return &bridgev2.ResolveIdentifierResponse{
		Ghost:    ghost,
		UserID:   userID,
		UserInfo: userInfo,
	}
}

const (
	maxSearchResults        = 20
	contactFetchBatchSize   = 100
	contactFetchConcurrency = 3
)

func (lc *LineClient) SearchUsers(ctx context.Context, query string) ([]*bridgev2.ResolveIdentifierResponse, error) {
	var results []*bridgev2.ResolveIdentifierResponse

	// Try by LINE user ID first
	lowerQuery := strings.ToLower(strings.TrimSpace(query))
	if lowerQuery != "" {
		_, contact, err := callLineResult(lc, ctx, func(client *line.Client) (*line.Contact, error) {
			return client.FindContactByUserid(lowerQuery)
		})
		if err == nil && contact != nil && contact.Mid != "" {
			if r := lc.midToResolveIdentifier(ctx, contact.Mid); r != nil {
				results = append(results, r)
			}
		}
	}

	// Search contacts by display name
	client, allMids, err := callLineResult(lc, ctx, func(client *line.Client) ([]string, error) {
		return client.GetAllContactIds()
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to get all contact IDs for search")
		return results, nil
	}

	// Fetch contacts in batches to check display names
	for i := 0; i < len(allMids) && len(results) < maxSearchResults; i += 50 {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		end := i + 50
		if end > len(allMids) {
			end = len(allMids)
		}
		batch := allMids[i:end]
		contactsResp, err := client.GetContactsV2(batch)
		if err != nil {
			continue
		}
		for _, wrapper := range contactsResp.Contacts {
			c := wrapper.Contact
			if c.Mid == "" {
				continue
			}
			lc.setCachedContact(c.Mid, c)
			name := strings.ToLower(c.EffectiveDisplayName())
			if lowerQuery == "" || strings.Contains(name, lowerQuery) {
				if r := lc.midToResolveIdentifier(ctx, c.Mid); r != nil {
					results = append(results, r)
					if len(results) >= maxSearchResults {
						break
					}
				}
			}
		}
	}

	return results, nil
}

var _ bridgev2.UserSearchingNetworkAPI = (*LineClient)(nil)

func (lc *LineClient) GetContactList(ctx context.Context) ([]*bridgev2.ResolveIdentifierResponse, error) {
	client, allMids, err := callLineResult(lc, ctx, func(client *line.Client) ([]string, error) {
		return client.GetAllContactIds()
	})
	if err != nil {
		return nil, err
	}

	var results []*bridgev2.ResolveIdentifierResponse
	for i := 0; i < len(allMids); i += 50 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := i + 50
		if end > len(allMids) {
			end = len(allMids)
		}
		batch := allMids[i:end]
		contactsResp, err := client.GetContactsV2(batch)
		if err != nil {
			continue
		}
		for mid, wrapper := range contactsResp.Contacts {
			if wrapper.Contact.Mid == "" {
				continue
			}
			lc.setCachedContact(mid, wrapper.Contact)
			if r := lc.midToResolveIdentifier(ctx, mid); r != nil {
				results = append(results, r)
			}
		}
	}

	return results, nil
}

var _ bridgev2.ContactListingNetworkAPI = (*LineClient)(nil)

const avatarDownloadConcurrency = 16

func (lc *LineClient) acquireAvatarSlot(ctx context.Context) (func(), error) {
	lc.avatarSlotsOnce.Do(func() {
		lc.avatarSlots = make(chan struct{}, avatarDownloadConcurrency)
	})
	select {
	case lc.avatarSlots <- struct{}{}:
		return func() { <-lc.avatarSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func avatarPathShape(raw string) string {
	pathOnly, _, hasQuery := strings.Cut(raw, "?")
	trimmed := strings.TrimPrefix(pathOnly, "/")
	var segs []string
	if trimmed != "" {
		segs = strings.Split(trimmed, "/")
	}
	first := "empty"
	if len(segs) > 0 {
		seg0 := strings.ToLower(segs[0])
		switch {
		case strings.HasPrefix(seg0, "0h"):
			first = "0h"
		case strings.HasPrefix(seg0, "0m"):
			first = "0m"
		case seg0 == "r", seg0 == "os", seg0 == "default":
			first = seg0
		default:
			first = "other"
		}
	}
	last := ""
	if len(segs) > 1 {
		switch segLast := strings.ToLower(segs[len(segs)-1]); segLast {
		case "preview", "small", "large", "p", "g":
			last = " last=" + segLast
		default:
			last = " last=other"
		}
	}
	return fmt.Sprintf(
		"leading_slash=%t has_scheme=%t has_query=%t segments=%d first=%s%s len=%d",
		strings.HasPrefix(raw, "/"),
		strings.Contains(raw, "://"),
		hasQuery,
		len(segs),
		first,
		last,
		len(raw),
	)
}

func (lc *LineClient) GetAvatar(ctx context.Context, id networkid.AvatarID) ([]byte, error) {
	release, err := lc.acquireAvatarSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://profile.line-scdn.net%s", id), nil)
	if err != nil {
		return nil, err
	}
	resp, err := lc.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected avatar response status %d (%s, content_type=%q)", resp.StatusCode, avatarPathShape(string(id)), resp.Header.Get("Content-Type"))
	}
	return io.ReadAll(resp.Body)
}
