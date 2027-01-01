package connector

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

const (
	ringCallIDPrefix    = "call:ring:"
	incomingCallMaxAge  = 2 * time.Minute
	activeCallMaxAge    = 24 * time.Hour
	activeCallClockSkew = time.Minute
	maxEndedCallIDs     = 64
)

type lineReceivedCallPayload struct {
	K  string `json:"k"`
	VS string `json:"vs"`
	L  int64  `json:"l"`
}

func (m *PortalMetadata) activeCall() (id string, isGroup bool, ts int64) {
	if m == nil {
		return "", false, 0
	}
	m.callMu.RLock()
	defer m.callMu.RUnlock()
	return m.ActiveCallMessageID, m.ActiveCallIsGroup, m.ActiveCallTimestamp
}

func (m *PortalMetadata) setActiveCall(id string, isGroup bool, ts int64) bool {
	if m == nil {
		return false
	}
	m.callMu.Lock()
	defer m.callMu.Unlock()
	if m.ActiveCallMessageID == id && m.ActiveCallIsGroup == isGroup && m.ActiveCallTimestamp == ts {
		return false
	}
	m.ActiveCallMessageID = id
	m.ActiveCallIsGroup = isGroup
	m.ActiveCallTimestamp = ts
	return true
}

func (m *PortalMetadata) clearActiveCallIf(targetID string) bool {
	if m == nil {
		return false
	}
	m.callMu.Lock()
	defer m.callMu.Unlock()
	if m.ActiveCallMessageID != targetID {
		return false
	}
	m.ActiveCallMessageID = ""
	m.ActiveCallIsGroup = false
	m.ActiveCallTimestamp = 0
	return true
}

func (m *PortalMetadata) hasEndedCallID(id string) bool {
	if m == nil || id == "" {
		return false
	}
	m.callMu.RLock()
	defer m.callMu.RUnlock()
	return slices.Contains(m.EndedCallIDs, id)
}

func (m *PortalMetadata) recordEndedCallID(id string) bool {
	if m == nil || id == "" {
		return false
	}
	m.callMu.Lock()
	defer m.callMu.Unlock()
	if slices.Contains(m.EndedCallIDs, id) {
		return false
	}
	m.EndedCallIDs = append(m.EndedCallIDs, id)
	if len(m.EndedCallIDs) > maxEndedCallIDs {
		m.EndedCallIDs = m.EndedCallIDs[len(m.EndedCallIDs)-maxEndedCallIDs:]
	}
	return true
}

func (m *PortalMetadata) hasDirectCallAtOrAfter(ts int64) bool {
	if m == nil || ts <= 0 {
		return false
	}
	m.callMu.RLock()
	defer m.callMu.RUnlock()
	return m.LastDirectCallTimestamp >= ts
}

func (m *PortalMetadata) recordDirectCallTime(ts int64) bool {
	if m == nil || ts <= 0 {
		return false
	}
	m.callMu.Lock()
	defer m.callMu.Unlock()
	if ts <= m.LastDirectCallTimestamp {
		return false
	}
	m.LastDirectCallTimestamp = ts
	return true
}

func activeCallMatchesTime(activeTs int64, msgTs time.Time) bool {
	if activeTs <= 0 || msgTs.IsZero() {
		return true
	}
	delta := msgTs.UnixMilli() - activeTs
	return delta >= -activeCallClockSkew.Milliseconds() && delta <= activeCallMaxAge.Milliseconds()
}

func (lc *LineClient) handleIncomingCall(op line.Operation) {
	callerMID := strings.TrimSpace(op.Param1)
	if callerMID == "" || isChatMID(callerMID) || lc.isOwnMID(callerMID) || lc.isUserBlocked(callerMID) {
		return
	}

	var payload lineReceivedCallPayload
	var parseErr error
	if op.Param3 != "" {
		if parseErr = json.Unmarshal([]byte(op.Param3), &payload); parseErr != nil {
			if lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
				lc.UserLogin.Bridge.Log.Debug().
					Err(parseErr).
					Int("op_type", op.Type).
					Strs("param3_shape", shape.JSON([]byte(op.Param3), 2)).
					Msg("Failed to parse incoming call payload")
			}
		}
	}

	var callType event.BeeperActionMessageCallType
	switch strings.ToUpper(strings.TrimSpace(payload.K)) {
	case "CA":
		callType = event.BeeperActionMessageCallTypeVoice
	case "CV":
		callType = event.BeeperActionMessageCallTypeVideo
	default:
		if parseErr == nil && lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
			line.AddSafeUpperEnumField(
				lc.UserLogin.Bridge.Log.Debug().
					Int("op_type", op.Type).
					Strs("param3_shape", shape.JSON([]byte(op.Param3), 2)),
				"call_kind", payload.K, false, 12,
			).Msg("Ignoring unknown LINE incoming call kind")
		}
		return
	}

	var ts time.Time
	if createdMs, err := op.CreatedTime.Int64(); err == nil && createdMs > 0 {
		ts = time.UnixMilli(createdMs)
	} else if payload.L > 0 {
		ts = time.UnixMilli(payload.L)
	}
	// Skip replayed ringing ops after a reconnect; post-call messages cover finished calls.
	if !ts.IsZero() && time.Since(ts) > incomingCallMaxAge {
		return
	}
	if ts.IsZero() {
		ts = time.Now()
	}

	callID := strings.TrimSpace(payload.VS)
	if callID == "" {
		callID = strings.TrimSpace(op.Param2)
	}
	if callID == "" {
		callID = op.CreatedTime.String()
	}
	if callID == "" {
		return
	}
	ringMsgID := networkid.MessageID(ringCallIDPrefix + callID)
	portalKey := networkid.PortalKey{ID: makePortalID(callerMID), Receiver: lc.UserLogin.ID}

	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.Message[event.BeeperActionMessageCallType]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessage,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("call_id", callID).Str("call_type", string(callType))
			},
			PortalKey:    portalKey,
			CreatePortal: true,
			Sender:       bridgev2.EventSender{Sender: makeUserID(callerMID)},
			Timestamp:    ts,
			PostHandleFunc: func(ctx context.Context, portal *bridgev2.Portal) {
				if existing, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, ringMsgID); err != nil || existing == nil {
					return
				}
				meta := portal.Metadata.(*PortalMetadata)
				if !meta.setActiveCall(string(ringMsgID), false, ts.UnixMilli()) {
					return
				}
				if err := portal.Save(ctx); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", callerMID).Msg("Failed to save active incoming call metadata")
				}
			},
		},
		ID:   ringMsgID,
		Data: callType,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data event.BeeperActionMessageCallType) (*bridgev2.ConvertedMessage, error) {
			meta := portal.Metadata.(*PortalMetadata)
			if meta.hasEndedCallID(string(ringMsgID)) || meta.hasDirectCallAtOrAfter(ts.UnixMilli()) {
				return nil, bridgev2.ErrIgnoringRemoteEvent
			}
			return lc.newMessageHandler().ConvertIncomingCall(data), nil
		},
	})
}

// configureCallEvent makes group call start/end pairs and 1:1 ringing/ended call pairs
// update a single Matrix call card in place instead of emitting duplicate call cards.
func (lc *LineClient) configureCallEvent(messageEvent *simplevent.Message[line.Message], msg *line.Message, portalIDStr string, ts time.Time, forcedTargetID networkid.MessageID) {
	gcEvt := msg.ContentMetadata["GC_EVT_TYPE"]
	if gcEvt == "S" {
		origPost := messageEvent.PostHandleFunc
		messageEvent.PostHandleFunc = func(ctx context.Context, portal *bridgev2.Portal) {
			if origPost != nil {
				origPost(ctx, portal)
			}
			if existing, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, networkid.MessageID(msg.ID)); err != nil || existing == nil {
				return
			}
			meta := portal.Metadata.(*PortalMetadata)
			if meta.setActiveCall(msg.ID, true, ts.UnixMilli()) {
				if err := portal.Save(ctx); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", portalIDStr).Msg("Failed to save active group call metadata")
				}
			}
		}
		return
	}

	isGroupEnd := gcEvt == "E"
	isDirectIncoming := gcEvt == "" && !lc.isOwnMID(msg.From)
	if !isGroupEnd && !isDirectIncoming {
		return
	}

	realMsgID := networkid.MessageID(msg.ID)
	origPre := messageEvent.PreHandleFunc
	origPost := messageEvent.PostHandleFunc
	origConvert := messageEvent.ConvertMessageFunc

	messageEvent.Type = bridgev2.RemoteEventMessageUpsert
	if isDirectIncoming {
		messageEvent.PostHandleFunc = func(ctx context.Context, portal *bridgev2.Portal) {
			if origPost != nil {
				origPost(ctx, portal)
			}
			if existing, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, realMsgID); err != nil || existing == nil {
				return
			}
			meta := portal.Metadata.(*PortalMetadata)
			if meta.recordDirectCallTime(ts.UnixMilli()) {
				if err := portal.Save(ctx); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", portalIDStr).Msg("Failed to save direct call timestamp")
				}
			}
		}
	}
	messageEvent.PreHandleFunc = func(ctx context.Context, portal *bridgev2.Portal) {
		if origPre != nil {
			origPre(ctx, portal)
		}
		meta := portal.Metadata.(*PortalMetadata)
		if isGroupEnd && meta.hasEndedCallID(msg.ID) {
			return
		}
		if existing, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, realMsgID); err == nil && existing != nil {
			return
		}
		targetID := forcedTargetID
		if targetID == "" {
			activeID, activeIsGroup, activeTs := meta.activeCall()
			if activeID == "" || activeIsGroup != isGroupEnd {
				return
			}
			if !isGroupEnd && !strings.HasPrefix(activeID, ringCallIDPrefix) {
				return
			}
			if !activeCallMatchesTime(activeTs, ts) {
				return
			}
			targetID = networkid.MessageID(activeID)
		}
		if existing, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, targetID); err == nil && existing != nil {
			messageEvent.ID = targetID
		}
	}
	messageEvent.ConvertMessageFunc = func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data line.Message) (*bridgev2.ConvertedMessage, error) {
		if isGroupEnd && portal.Metadata.(*PortalMetadata).hasEndedCallID(data.ID) {
			return nil, bridgev2.ErrIgnoringRemoteEvent
		}
		return origConvert(ctx, portal, intent, data)
	}
	messageEvent.HandleExistingFunc = func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, data line.Message) (bridgev2.UpsertResult, error) {
		if len(existing) == 0 || existing[0].ID == realMsgID {
			return bridgev2.UpsertResult{}, nil
		}
		targetID := existing[0].ID
		prevEditCount := existing[0].EditCount
		edit := &simplevent.Message[line.Message]{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventEdit,
				PortalKey: messageEvent.PortalKey,
				Sender: bridgev2.EventSender{
					Sender:              existing[0].SenderID,
					ForceEditOrigSender: true,
				},
				Timestamp: ts,
				PostHandleFunc: func(ctx context.Context, portal *bridgev2.Portal) {
					lookupID := targetID
					if !isGroupEnd {
						lookupID = realMsgID
					}
					updated, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, lookupID)
					if err != nil || updated == nil || updated.EditCount <= prevEditCount {
						return
					}
					meta := portal.Metadata.(*PortalMetadata)
					changed := meta.clearActiveCallIf(string(targetID))
					if isGroupEnd {
						if meta.recordEndedCallID(data.ID) {
							changed = true
						}
					} else {
						if meta.recordEndedCallID(string(targetID)) {
							changed = true
						}
						if meta.recordDirectCallTime(ts.UnixMilli()) {
							changed = true
						}
					}
					if changed {
						if err := portal.Save(ctx); err != nil {
							lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", portalIDStr).Msg("Failed to update call metadata")
						}
					}
				},
			},
			TargetMessage: targetID,
			Data:          data,
			ConvertEditFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, parts []*database.Message, data line.Message) (*bridgev2.ConvertedEdit, error) {
				converted, err := origConvert(ctx, portal, intent, data)
				if err != nil || converted == nil || len(converted.Parts) == 0 {
					return nil, err
				}
				editPart := converted.Parts[0].ToEditPart(parts[0])
				editPart.TopLevelExtra = map[string]any{"com.beeper.dont_render_edited": true}
				editPart.Part.EditCount++
				// Re-key synthetic 1:1 ringing IDs to LINE's real message ID so backfill deduplicates them.
				if !isGroupEnd {
					editPart.Part.ID = realMsgID
				}
				return &bridgev2.ConvertedEdit{
					ModifiedParts: []*bridgev2.ConvertedEditPart{editPart},
				}, nil
			},
		}
		return bridgev2.UpsertResult{SubEvents: []bridgev2.RemoteEvent{edit}}, nil
	}
}
