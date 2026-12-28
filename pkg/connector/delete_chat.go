package connector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"github.com/beeper/line/pkg/line"
)

var _ bridgev2.DeleteChatHandlingNetworkAPI = (*LineClient)(nil)

func (lc *LineClient) HandleMatrixDeleteChat(ctx context.Context, msg *bridgev2.MatrixDeleteChat) error {
	if msg.Content.DeleteForEveryone {
		return errors.New("delete for everyone is not supported on LINE")
	}
	chatMid := string(msg.Portal.ID)
	if msg.Portal.MessageRequest {
		reqSeq := lc.nextReqSeq()
		_, err := lc.callLine(ctx, func(client *line.Client) error {
			return client.RejectChatInvitationContext(ctx, int64(reqSeq), chatMid)
		})
		if err == nil {
			lc.recordSelfLeave(chatMid)
		}
		return wrapSendError(err)
	}
	lc.forgetActiveMessageBox(chatMid, nil)
	_, boxes, err := callLineResult(lc, ctx, func(client *line.Client) (map[string]line.MessageBox, error) {
		return client.GetMessageBoxesByIDsContext(ctx, []string{chatMid})
	})
	if err != nil {
		return wrapSendError(err)
	}
	lastDelivered := boxes[chatMid].LastDeliveredMessageID
	if lastDelivered == nil || lastDelivered.MessageID == "" || lastDelivered.MessageID == "-1" {
		return lc.saveChatDeletion(ctx, chatMid, "0")
	}
	if cutoff, ok := new(big.Int).SetString(lastDelivered.MessageID, 10); !ok || cutoff.Sign() < 0 {
		return errors.New("invalid last delivered message ID")
	}
	reqSeq := lc.nextReqSeq()
	_, err = lc.callLine(ctx, func(client *line.Client) error {
		return client.SendChatRemovedContext(ctx, int64(reqSeq), chatMid, lastDelivered.MessageID, 0)
	})
	if err != nil {
		return wrapSendError(err)
	}
	return lc.saveChatDeletion(context.WithoutCancel(ctx), chatMid, lastDelivered.MessageID)
}

func (lc *LineClient) handleChatRemovedElsewhere(ctx context.Context, op line.Operation) {
	chatMid := op.Param1
	if chatMid == "" {
		return
	}
	ts := time.Now()
	if createdAt, err := op.CreatedTime.Int64(); err == nil && createdAt > 0 {
		ts = time.UnixMilli(createdAt)
	}
	portalKey := networkid.PortalKey{ID: makePortalID(chatMid), Receiver: lc.UserLogin.ID}
	log := lc.UserLogin.Log.With().Str("chat_mid", chatMid).Str("last_message_id", op.Param2).Logger()
	cutoffParam := op.Param2
	if cutoffParam == "" || cutoffParam == "-1" {
		cutoffParam = "0"
	}
	cutoffID, ok := new(big.Int).SetString(cutoffParam, 10)
	if !ok || cutoffID.Sign() < 0 {
		log.Warn().Msg("Skipping chat removal with an invalid deletion cutoff")
		return
	}
	cutoff := cutoffID.String()
	lc.forgetActiveMessageBox(chatMid, nil)
	if err := lc.saveChatDeletion(ctx, chatMid, cutoff); err != nil {
		log.Err(err).Msg("Failed to save deletion of chat removed on another device")
		return
	}
	log.Info().Str("cutoff", cutoff).Msg("Chat removed on another device")
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: portalKey,
			Sender:    lc.eventSenderForMID(string(lc.UserLogin.ID)),
			Timestamp: ts,
		},
		OnlyForMe: true,
	})
}

func (lc *LineClient) chatDeletionPrefix() string {
	return fmt.Sprintf("line_deleted_chat:%+q:", lc.UserLogin.ID)
}

func (lc *LineClient) loadChatDeletions(ctx context.Context) error {
	prefix := lc.chatDeletionPrefix()
	rows, err := lc.UserLogin.Bridge.DB.KV.Query(ctx,
		`SELECT key, value FROM kv_store WHERE bridge_id = $1 AND substr(key, 1, $2) = $3`,
		lc.UserLogin.Bridge.ID, len(prefix), prefix)
	if err != nil {
		return err
	}
	defer rows.Close()
	lc.deletedChats = make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		if cutoff, ok := new(big.Int).SetString(value, 10); !ok || cutoff.Sign() < 0 {
			return errors.New("invalid stored chat deletion cutoff")
		}
		lc.deletedChats[key[len(prefix):]] = value
	}
	return rows.Err()
}

func (lc *LineClient) saveChatDeletion(ctx context.Context, mid, cutoff string) error {
	lc.deletedChatsMu.Lock()
	defer lc.deletedChatsMu.Unlock()
	if previous, ok := lc.deletedChats[mid]; ok {
		oldID, _ := new(big.Int).SetString(previous, 10)
		newID, _ := new(big.Int).SetString(cutoff, 10)
		if oldID.Cmp(newID) > 0 {
			cutoff = previous
		}
	}
	_, err := lc.UserLogin.Bridge.DB.KV.Exec(ctx,
		`INSERT INTO kv_store (bridge_id, key, value) VALUES ($1, $2, $3)
		 ON CONFLICT (bridge_id, key) DO UPDATE SET value = $3`,
		lc.UserLogin.Bridge.ID, lc.chatDeletionPrefix()+mid, cutoff)
	if err != nil {
		return err
	}
	if lc.deletedChats == nil {
		lc.deletedChats = make(map[string]string)
	}
	lc.deletedChats[mid] = cutoff
	return nil
}

func (lc *LineClient) shouldSkipDeletedChat(mid, messageID string) bool {
	lc.deletedChatsMu.Lock()
	cutoff, deleted := lc.deletedChats[mid]
	lc.deletedChatsMu.Unlock()
	if !deleted {
		return false
	}
	oldID, _ := new(big.Int).SetString(cutoff, 10)
	newID, ok := new(big.Int).SetString(messageID, 10)
	// Retain the cutoff after reopening so backfill cannot restore deleted history.
	return !ok || newID.Cmp(oldID) <= 0
}

// saveMessageBoxRemovals applies deletions made on other devices before this
// session, which LINE reports only as the box's lastRemovedMessageId. LINE's
// Android client treats a box as removed until a message newer than it arrives.
func (lc *LineClient) saveMessageBoxRemovals(ctx context.Context, boxes []line.MessageBox) {
	for _, box := range boxes {
		if ctx.Err() != nil {
			return
		}
		if box.LastRemovedMessageID == "" || lc.shouldSkipDeletedChat(box.ID, box.LastRemovedMessageID) {
			continue
		}
		log := lc.UserLogin.Log.With().Str("chat_mid", box.ID).Str("cutoff", box.LastRemovedMessageID).Logger()
		if err := lc.saveChatDeletion(ctx, box.ID, box.LastRemovedMessageID); err != nil {
			log.Err(err).Msg("Failed to save deletion of chat removed before sync")
			continue
		}
		if messageBoxRemoved(box) {
			log.Info().Msg("Chat was removed on another device before sync")
			lc.queueExistingPortalDelete(ctx, box.ID)
		} else {
			log.Debug().Str("last_delivered", lastDeliveredMessageID(box)).Msg("Saved historical chat removal cutoff")
		}
	}
}

func (lc *LineClient) queueExistingPortalDelete(ctx context.Context, mid string) {
	portalKey := networkid.PortalKey{ID: makePortalID(mid), Receiver: lc.UserLogin.ID}
	if portal, err := lc.UserLogin.Bridge.GetExistingPortalByKey(ctx, portalKey); err != nil || portal == nil || portal.MXID == "" {
		return
	}
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: portalKey,
			Sender:    lc.eventSenderForMID(string(lc.UserLogin.ID)),
			Timestamp: time.Now(),
		},
		OnlyForMe: true,
	})
}

// LINE sends sub-devices no operation when a chat is deleted in the native app, so removals are polled.
var messageBoxDeletePollInterval = 60 * time.Second

func messageIDValue(id string) *big.Int {
	value, ok := new(big.Int).SetString(id, 10)
	if !ok || value.Sign() < 0 {
		return nil
	}
	return value
}

func lastDeliveredMessageID(box line.MessageBox) string {
	if box.LastDeliveredMessageID == nil {
		return ""
	}
	return box.LastDeliveredMessageID.MessageID
}

// messageBoxRemoved mirrors LINE's Android client: a box is removed until a message newer than lastRemovedMessageId arrives.
func messageBoxRemoved(box line.MessageBox) bool {
	delivered := messageIDValue(lastDeliveredMessageID(box))
	removed := messageIDValue(box.LastRemovedMessageID)
	return delivered == nil || delivered.Sign() == 0 || (removed != nil && delivered.Cmp(removed) <= 0)
}

func (lc *LineClient) activeMessageBoxEpoch() uint64 {
	lc.activeMessageBoxesMu.Lock()
	defer lc.activeMessageBoxesMu.Unlock()
	return lc.activeMessageBoxesEpoch
}

// noteActiveMessageBox records or advances a tracked chat so a newly active chat is polled and a reconcile racing with a newer message cannot remove it.
func (lc *LineClient) noteActiveMessageBox(mid, messageID string) {
	id := messageIDValue(messageID)
	if id == nil || lc.isUserBlocked(mid) {
		return
	}
	lc.activeMessageBoxesMu.Lock()
	defer lc.activeMessageBoxesMu.Unlock()
	if lc.activeMessageBoxes == nil {
		lc.activeMessageBoxes = make(map[string]*big.Int)
	}
	if previous, tracked := lc.activeMessageBoxes[mid]; !tracked || id.Cmp(previous) > 0 {
		lc.activeMessageBoxes[mid] = id
	}
}

// forgetActiveMessageBox stops tracking mid unless a message newer than upTo (if set) was seen meanwhile.
func (lc *LineClient) forgetActiveMessageBox(mid string, upTo *big.Int) bool {
	lc.activeMessageBoxesMu.Lock()
	defer lc.activeMessageBoxesMu.Unlock()
	current, tracked := lc.activeMessageBoxes[mid]
	if !tracked || (upTo != nil && current.Cmp(upTo) > 0) {
		return false
	}
	delete(lc.activeMessageBoxes, mid)
	lc.activeMessageBoxesEpoch++
	return true
}

func (lc *LineClient) restoreActiveMessageBox(mid string, lastID *big.Int) {
	lc.activeMessageBoxesMu.Lock()
	defer lc.activeMessageBoxesMu.Unlock()
	if lc.activeMessageBoxes == nil {
		lc.activeMessageBoxes = make(map[string]*big.Int)
	}
	if _, tracked := lc.activeMessageBoxes[mid]; !tracked {
		lc.activeMessageBoxes[mid] = lastID
	}
}

func (lc *LineClient) pollMessageBoxRemovals(ctx context.Context) {
	defer lc.wg.Done()
	ticker := time.NewTicker(messageBoxDeletePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		opts := line.MessageBoxesOptions{ActiveOnly: true, MessageBoxCountLimit: messageBoxPageLimit}
		if _, err := lc.fetchAllMessageBoxes(ctx, opts); err != nil && ctx.Err() == nil {
			lc.UserLogin.Log.Debug().Err(err).Msg("Failed to poll message boxes for chat removals")
		}
	}
}

// reconcileMessageBoxes tracks chats from a complete active list and deletes disappeared ones after getMessageBoxesByIds confirms removal.
func (lc *LineClient) reconcileMessageBoxes(ctx context.Context, boxes []line.MessageBox, epoch uint64) {
	listed := make(map[string]line.MessageBox, len(boxes))
	live := make(map[string]*big.Int, len(boxes))
	for _, box := range boxes {
		listed[box.ID] = box
		delivered := lastDeliveredMessageID(box)
		if !messageBoxRemoved(box) && !lc.isUserBlocked(box.ID) && !lc.shouldSkipDeletedChat(box.ID, delivered) {
			live[box.ID] = messageIDValue(delivered)
		}
	}
	candidates := make(map[string]*big.Int)
	lc.activeMessageBoxesMu.Lock()
	for mid, previous := range lc.activeMessageBoxes {
		if box, ok := listed[mid]; !ok || (box.LastRemovedMessageID != "" && messageBoxRemoved(box)) {
			candidates[mid] = previous
		}
	}
	if lc.activeMessageBoxes == nil {
		lc.activeMessageBoxes = make(map[string]*big.Int)
	}
	for mid, delivered := range live {
		previous, tracked := lc.activeMessageBoxes[mid]
		if (tracked && delivered.Cmp(previous) > 0) || (!tracked && epoch == lc.activeMessageBoxesEpoch) {
			lc.activeMessageBoxes[mid] = delivered
		}
	}
	lc.activeMessageBoxesMu.Unlock()
	confirmed := make(map[string]line.MessageBox, len(candidates))
	for chunk := range slices.Chunk(slices.Collect(maps.Keys(candidates)), messageBoxPageLimit) {
		_, res, err := callLineResult(lc, ctx, func(client *line.Client) (map[string]line.MessageBox, error) {
			return client.GetMessageBoxesByIDsContext(ctx, chunk)
		})
		if err != nil {
			if ctx.Err() == nil {
				lc.UserLogin.Log.Warn().Err(err).Msg("Failed to confirm chat removals from message box sync")
			}
			return
		}
		maps.Copy(confirmed, res)
	}
	for mid, previous := range candidates {
		box, ok := confirmed[mid]
		if !ok || messageIDValue(box.LastRemovedMessageID) == nil || !messageBoxRemoved(box) || lc.isUserBlocked(mid) {
			upTo := previous
			if delivered := messageIDValue(lastDeliveredMessageID(box)); delivered != nil && (upTo == nil || delivered.Cmp(upTo) > 0) {
				upTo = delivered
			}
			lc.forgetActiveMessageBox(mid, upTo)
			continue
		}
		cutoff := previous
		for _, id := range []string{box.LastRemovedMessageID, lastDeliveredMessageID(box)} {
			if value := messageIDValue(id); value != nil && value.Cmp(cutoff) > 0 {
				cutoff = value
			}
		}
		if !lc.forgetActiveMessageBox(mid, cutoff) {
			continue
		}
		log := lc.UserLogin.Log.With().Str("chat_mid", mid).Stringer("cutoff", cutoff).Logger()
		if err := lc.saveChatDeletion(context.WithoutCancel(ctx), mid, cutoff.String()); err != nil {
			lc.restoreActiveMessageBox(mid, cutoff)
			log.Err(err).Msg("Failed to save deletion of chat removed on another device")
			continue
		}
		log.Info().Msg("Chat removed on another device (detected via message box sync)")
		lc.queueExistingPortalDelete(ctx, mid)
	}
}
