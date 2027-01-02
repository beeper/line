package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"math/rand/v2"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/shape"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/line/pkg/line"
)

const (
	prefetchMessagesConcurrency               = 4
	startupChatSyncConcurrency                = 4
	recentSelfLeaveTTL                        = 5 * time.Minute
	messageBoxPageLimit                       = 100
	startupBackfillMessageLimit               = 50
	backfillPageSize                          = 50
	unblockBackfillPortalWaitTimeout          = time.Minute
	unblockBackfillPortalPollInterval         = 500 * time.Millisecond
	unblockBackfillFrameworkGrace             = 10 * time.Second
	unblockBackfillFrameworkCompletionTimeout = 2 * time.Minute
	beeperExcludeFromTimelineKey              = "com.beeper.exclude_from_timeline"
	maxReconnectDelay                         = 5 * time.Minute
	opRevisionSaveInterval                    = 30 * time.Second
	maxResumeRevisionAge                      = 5 * time.Minute
	maxResumeRevisionClockSkew                = time.Minute
)

var (
	errSSEReconnect                      = errors.New("SSE reconnect requested")
	errSSEResync                         = errors.New("SSE resync with new revision")
	errSSEStop                           = errors.New("SSE session ended")
	errUnblockBackfillHandledByFramework = errors.New("unblock backfill handled by framework")
)

type unblockBackfillOwner uint8

const (
	unblockBackfillOwnerNone unblockBackfillOwner = iota
	unblockBackfillOwnerFramework
	unblockBackfillOwnerManual
)

// unblockBackfillState gives either bridgev2's normal forward backfill or the
// manual silent fallback exclusive ownership of one unblocked chat.
type unblockBackfillState struct {
	mu               sync.Mutex
	owner            unblockBackfillOwner
	frameworkStarted chan struct{}
	done             chan struct{}
	doneOnce         sync.Once
}

func newUnblockBackfillState() *unblockBackfillState {
	return &unblockBackfillState{
		frameworkStarted: make(chan struct{}),
		done:             make(chan struct{}),
	}
}

func (state *unblockBackfillState) claimFramework() bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.owner != unblockBackfillOwnerNone {
		return false
	}
	state.owner = unblockBackfillOwnerFramework
	close(state.frameworkStarted)
	return true
}

func (state *unblockBackfillState) claimManual() bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.owner != unblockBackfillOwnerNone {
		return false
	}
	state.owner = unblockBackfillOwnerManual
	return true
}

func (state *unblockBackfillState) complete() {
	state.doneOnce.Do(func() {
		close(state.done)
	})
}

type manualUnblockBackfillContextKey struct{}

var (
	getLastOpRevisionWithClient = func(ctx context.Context, client *line.Client) (int64, error) {
		return client.GetLastOpRevisionContext(ctx)
	}
	listenSSEWithClient = func(client *line.Client, ctx context.Context, localRev int64, handler func(eventType, data string)) error {
		return client.ListenSSE(ctx, localRev, handler)
	}
	sseReconnectDelay        = 3 * time.Second
	groupPortalCreateWait    = 30 * time.Second
	activeBoxesRetryDelay    = 500 * time.Millisecond
	runSilentUnblockBackfill = func(ctx context.Context, lc *LineClient, mid string) {
		lc.silentBackfillRecentMessages(ctx, mid, startupBackfillMessageLimit)
	}
)

func (lc *LineClient) getMessageBoxesWithRecovery(ctx context.Context, opts line.MessageBoxesOptions) (*line.MessageBoxesResponse, error) {
	_, res, err := callLineResult(lc, ctx, func(client *line.Client) (*line.MessageBoxesResponse, error) {
		return client.GetMessageBoxesContext(ctx, opts)
	})
	return res, err
}

func (lc *LineClient) fetchAllMessageBoxes(ctx context.Context, opts line.MessageBoxesOptions) ([]line.MessageBox, error) {
	var boxes []line.MessageBox
	seenCursors := make(map[string]struct{})
	epoch := lc.activeMessageBoxEpoch()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := lc.getMessageBoxesWithRecovery(ctx, opts)
		if err != nil {
			return nil, err
		}
		lc.saveMessageBoxRemovals(ctx, res.MessageBoxes)
		boxes = append(boxes, res.MessageBoxes...)
		if !res.HasNext {
			if opts.ActiveOnly && !opts.UnreadOnly {
				lc.reconcileMessageBoxes(ctx, boxes, epoch)
			}
			return boxes, nil
		}
		if len(res.MessageBoxes) == 0 {
			return boxes, nil
		}

		nextCursor := res.MessageBoxes[len(res.MessageBoxes)-1].ID
		if nextCursor == "" {
			return boxes, nil
		}
		if _, ok := seenCursors[nextCursor]; ok {
			return boxes, nil
		}
		seenCursors[nextCursor] = struct{}{}
		opts.MinChatID = nextCursor
	}
}

func (lc *LineClient) refreshBlockedContacts(ctx context.Context) ([]string, error) {
	_, blockedMIDs, err := callLineResult(lc, ctx, func(client *line.Client) ([]string, error) {
		return client.GetBlockedContactIds()
	})
	if err != nil {
		return nil, err
	}
	_, blockedRecommendationMIDs, err := callLineResult(lc, ctx, func(client *line.Client) ([]string, error) {
		return client.GetBlockedRecommendationIds()
	})
	meta, _ := lc.UserLogin.Metadata.(*UserLoginMetadata)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to refresh blocked recommendations, keeping last known recommendations")
		if meta != nil {
			blockedRecommendationMIDs = meta.BlockedRecommendationMIDs
		}
	} else if meta != nil {
		meta.BlockedRecommendationMIDs = append([]string{}, blockedRecommendationMIDs...)
	}
	blockedMIDs = append(blockedMIDs, blockedRecommendationMIDs...)

	blockedUsers := make(map[string]bool, len(blockedMIDs))
	for _, mid := range blockedMIDs {
		blockedUsers[mid] = true
	}

	metadataBlockedUsers := lc.metadataBlockedContacts()
	lc.cacheMu.Lock()
	previousBlockedUsers := make(map[string]bool, len(lc.blockedUsers)+len(metadataBlockedUsers))
	for mid := range lc.blockedUsers {
		previousBlockedUsers[mid] = true
	}
	for mid := range metadataBlockedUsers {
		previousBlockedUsers[mid] = true
	}
	if err != nil && (meta == nil || meta.BlockedRecommendationMIDs == nil) {
		// Legacy snapshots do not distinguish friends from recommendations.
		for mid := range previousBlockedUsers {
			blockedUsers[mid] = true
		}
	}
	var newlyUnblocked []string
	for mid := range previousBlockedUsers {
		if !blockedUsers[mid] {
			newlyUnblocked = append(newlyUnblocked, mid)
		}
	}
	lc.blockedUsers = blockedUsers
	lc.cacheMu.Unlock()

	lc.saveBlockedContacts(ctx, blockedUsers)
	lc.UserLogin.Bridge.Log.Info().Int("count", len(blockedUsers)).Msg("Refreshed blocked contacts")
	for mid := range blockedUsers {
		lc.queueUserBlocked(ctx, mid, true)
	}
	return newlyUnblocked, nil
}

func (lc *LineClient) metadataBlockedContacts() map[string]bool {
	blockedUsers := make(map[string]bool)
	meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata)
	if !ok {
		return blockedUsers
	}
	for _, mid := range meta.BlockedMIDs {
		blockedUsers[mid] = true
	}
	return blockedUsers
}

func (lc *LineClient) saveBlockedContacts(ctx context.Context, blockedUsers map[string]bool) {
	meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata)
	if !ok {
		return
	}

	mids := make([]string, 0, len(blockedUsers))
	for mid := range blockedUsers {
		mids = append(mids, mid)
	}
	sort.Strings(mids)
	meta.BlockedMIDs = mids
	if err := lc.UserLogin.Save(ctx); err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to save blocked contacts snapshot")
	}
}

func (lc *LineClient) saveBlockedContactsSnapshot(ctx context.Context) {
	lc.cacheMu.Lock()
	blockedUsers := make(map[string]bool, len(lc.blockedUsers))
	for mid := range lc.blockedUsers {
		blockedUsers[mid] = true
	}
	lc.cacheMu.Unlock()

	lc.saveBlockedContacts(ctx, blockedUsers)
}

func (lc *LineClient) updateBlockedRecommendation(mid string, blocked bool) {
	meta, ok := lc.UserLogin.Metadata.(*UserLoginMetadata)
	if !ok || meta.BlockedRecommendationMIDs == nil {
		return
	}
	meta.BlockedRecommendationMIDs = slices.DeleteFunc(slices.Clone(meta.BlockedRecommendationMIDs), func(other string) bool { return other == mid })
	if blocked {
		meta.BlockedRecommendationMIDs = append(meta.BlockedRecommendationMIDs, mid)
	}
}

func (lc *LineClient) backfillEnabled() bool {
	return lc != nil && lc.UserLogin != nil && lc.UserLogin.Bridge != nil && lc.UserLogin.Bridge.Config != nil && lc.UserLogin.Bridge.Config.Backfill.Enabled
}

type messageBoxSyncResult struct {
	boxes       []line.MessageBox
	active      map[string]line.MessageBox
	activeKnown bool
	ok          bool
}

type dmResyncJob struct {
	mid                string
	deliveredID        string
	createPortal       bool
	isActive           bool
	checkNeedsBackfill func(context.Context, *database.Message) (bool, error)
	lastSeen           string
}

type backgroundSyncWork struct {
	activeBoxes         []line.MessageBox
	activeMap           map[string]line.MessageBox
	activeKnown         bool
	memberChatMids      map[string]struct{}
	missingActiveGroups []string
	missingActiveDMs    []dmResyncJob
	dormantGroups       []string
	includeDormantDMs   bool
	prefetchActive      bool
	prefetchDormant     bool
}

func (w backgroundSyncWork) isEmpty() bool {
	return len(w.missingActiveGroups) == 0 &&
		len(w.missingActiveDMs) == 0 &&
		len(w.dormantGroups) == 0 &&
		!w.includeDormantDMs &&
		!(w.prefetchActive && len(w.activeBoxes) > 0) &&
		!w.prefetchDormant
}

func (lc *LineClient) fetchActiveMessageBoxes(ctx context.Context, allowFallbackToAll bool) messageBoxSyncResult {
	backfillEnabled := lc.backfillEnabled()
	activeOpts := line.MessageBoxesOptions{
		ActiveOnly:                     true,
		MessageBoxCountLimit:           messageBoxPageLimit,
		WithUnreadCount:                backfillEnabled,
		LastMessagesPerMessageBoxCount: 0,
	}
	activeBoxes, activeErr := lc.fetchAllMessageBoxes(ctx, activeOpts)
	if activeErr != nil && ctx.Err() == nil && isTransientLineError(activeErr) {
		timer := time.NewTimer(activeBoxesRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return messageBoxSyncResult{}
		case <-timer.C:
		}
		activeBoxes, activeErr = lc.fetchAllMessageBoxes(ctx, activeOpts)
	}
	if activeErr == nil {
		return messageBoxSyncResult{
			boxes:       activeBoxes,
			active:      messageBoxMap(activeBoxes),
			activeKnown: true,
			ok:          true,
		}
	}
	if ctx.Err() != nil || !allowFallbackToAll {
		lc.UserLogin.Bridge.Log.Warn().Err(activeErr).Msg("Failed to fetch message boxes for DM sync")
		return messageBoxSyncResult{}
	}
	lc.UserLogin.Bridge.Log.Warn().Err(activeErr).Msg("Failed to fetch active message boxes for sync")
	allOpts := line.MessageBoxesOptions{
		ActiveOnly:                     false,
		MessageBoxCountLimit:           messageBoxPageLimit,
		WithUnreadCount:                backfillEnabled,
		LastMessagesPerMessageBoxCount: 0,
	}
	allBoxes, allErr := lc.fetchAllMessageBoxes(ctx, allOpts)
	if allErr != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(allErr).Msg("Failed to fetch message boxes for DM sync")
		return messageBoxSyncResult{}
	}
	return messageBoxSyncResult{
		boxes:       allBoxes,
		active:      map[string]line.MessageBox{},
		activeKnown: false,
		ok:          true,
	}
}

func (lc *LineClient) prepareStartupSync(ctx context.Context, includeDormantDMs bool) backgroundSyncWork {
	boxes := lc.fetchActiveMessageBoxes(ctx, includeDormantDMs)
	var knownBoxes map[string]line.MessageBox
	if boxes.ok {
		knownBoxes = messageBoxMap(boxes.boxes)
	}
	activeKnown := boxes.ok && boxes.activeKnown
	client, memberChatMids, existingGroups, missingGroups, dormantGroups := lc.partitionGroupChats(ctx, boxes.active, activeKnown)
	var missingDMs []dmResyncJob
	if activeKnown {
		syncedGroups := lc.syncGroupChatMIDs(ctx, client, existingGroups, memberChatMids, knownBoxes, boxes.active, true, false)
		if ctx.Err() == nil {
			missingDMs = lc.queueExistingMessageBoxes(ctx, boxes.boxes, boxes.active, true, syncedGroups)
		}
	} else {
		missingGroups = append(existingGroups, missingGroups...)
		if boxes.ok && ctx.Err() == nil {
			_, missingDMs = lc.collectMessageBoxJobs(boxes.boxes, boxes.active, nil)
		}
	}
	return backgroundSyncWork{
		activeBoxes:         boxes.boxes,
		activeMap:           boxes.active,
		activeKnown:         activeKnown,
		memberChatMids:      memberChatMids,
		missingActiveGroups: missingGroups,
		missingActiveDMs:    missingDMs,
		dormantGroups:       dormantGroups,
		includeDormantDMs:   includeDormantDMs && activeKnown,
		prefetchActive:      boxes.ok && !lc.backfillEnabled(),
		prefetchDormant:     !lc.backfillEnabled(),
	}
}

func appendUniqueMIDs(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, mid := range base {
		if mid == "" {
			continue
		}
		if _, dup := seen[mid]; !dup {
			seen[mid] = struct{}{}
			out = append(out, mid)
		}
	}
	for _, mid := range extra {
		if mid == "" {
			continue
		}
		if _, dup := seen[mid]; !dup {
			seen[mid] = struct{}{}
			out = append(out, mid)
		}
	}
	return out
}

func mergeDMResyncJobs(prev, next []dmResyncJob) []dmResyncJob {
	if len(next) == 0 {
		return prev
	}
	if len(prev) == 0 {
		return next
	}
	byMID := make(map[string]int, len(prev)+len(next))
	out := make([]dmResyncJob, 0, len(prev)+len(next))
	for _, dm := range prev {
		byMID[dm.mid] = len(out)
		out = append(out, dm)
	}
	for _, dm := range next {
		if idx, exists := byMID[dm.mid]; exists {
			out[idx] = dm
		} else {
			byMID[dm.mid] = len(out)
			out = append(out, dm)
		}
	}
	return out
}

func mergeMessageBoxSlices(prev, next []line.MessageBox) []line.MessageBox {
	if len(next) == 0 {
		return prev
	}
	if len(prev) == 0 {
		return next
	}
	byID := make(map[string]int, len(prev)+len(next))
	out := make([]line.MessageBox, 0, len(prev)+len(next))
	for _, box := range prev {
		if box.ID == "" {
			continue
		}
		byID[box.ID] = len(out)
		out = append(out, box)
	}
	for _, box := range next {
		if box.ID == "" {
			continue
		}
		if idx, exists := byID[box.ID]; exists {
			out[idx] = box
		} else {
			byID[box.ID] = len(out)
			out = append(out, box)
		}
	}
	return out
}

func mergeBackgroundSyncWork(prev, next backgroundSyncWork) backgroundSyncWork {
	merged := backgroundSyncWork{
		missingActiveGroups: appendUniqueMIDs(prev.missingActiveGroups, next.missingActiveGroups),
		missingActiveDMs:    mergeDMResyncJobs(prev.missingActiveDMs, next.missingActiveDMs),
		prefetchActive:      prev.prefetchActive || next.prefetchActive,
		prefetchDormant:     prev.prefetchDormant || next.prefetchDormant,
	}
	if len(prev.memberChatMids) > 0 || len(next.memberChatMids) > 0 {
		merged.memberChatMids = make(map[string]struct{}, len(prev.memberChatMids)+len(next.memberChatMids))
		for mid := range prev.memberChatMids {
			merged.memberChatMids[mid] = struct{}{}
		}
		for mid := range next.memberChatMids {
			merged.memberChatMids[mid] = struct{}{}
		}
	}
	prevHasUnverified := !prev.activeKnown && (len(prev.missingActiveGroups) > 0 || len(prev.missingActiveDMs) > 0 || (prev.prefetchActive && len(prev.activeBoxes) > 0))
	nextHasUnverified := !next.activeKnown && (len(next.missingActiveGroups) > 0 || len(next.missingActiveDMs) > 0 || (next.prefetchActive && len(next.activeBoxes) > 0))
	hasFallbackAllBoxes := (!prev.activeKnown && len(prev.activeBoxes) > 0) || (!next.activeKnown && len(next.activeBoxes) > 0)
	switch {
	case prevHasUnverified || nextHasUnverified:
		merged.activeBoxes = mergeMessageBoxSlices(prev.activeBoxes, next.activeBoxes)
		merged.activeMap = map[string]line.MessageBox{}
		merged.activeKnown = false
	case next.activeKnown:
		merged.activeBoxes = next.activeBoxes
		merged.activeMap = next.activeMap
		merged.activeKnown = true
	case prev.activeKnown:
		merged.activeBoxes = prev.activeBoxes
		merged.activeMap = prev.activeMap
		merged.activeKnown = true
	default:
		merged.activeBoxes = mergeMessageBoxSlices(prev.activeBoxes, next.activeBoxes)
		merged.activeMap = next.activeMap
	}
	merged.includeDormantDMs = (prev.includeDormantDMs || next.includeDormantDMs) && !hasFallbackAllBoxes

	activeSet := make(map[string]struct{}, len(merged.missingActiveGroups)+len(merged.activeMap))
	for _, mid := range merged.missingActiveGroups {
		activeSet[mid] = struct{}{}
	}
	for mid := range merged.activeMap {
		activeSet[mid] = struct{}{}
	}
	for _, mid := range appendUniqueMIDs(prev.dormantGroups, next.dormantGroups) {
		if _, promoted := activeSet[mid]; !promoted {
			merged.dormantGroups = append(merged.dormantGroups, mid)
		}
	}
	return merged
}

func (lc *LineClient) scheduleBackgroundSync(ctx context.Context, work backgroundSyncWork) {
	if ctx.Err() != nil || work.isEmpty() {
		return
	}
	lc.bgSyncMu.Lock()
	if lc.bgSyncRunning {
		activePart := backgroundSyncWork{
			activeBoxes:         work.activeBoxes,
			activeMap:           work.activeMap,
			activeKnown:         work.activeKnown,
			memberChatMids:      work.memberChatMids,
			missingActiveGroups: work.missingActiveGroups,
			missingActiveDMs:    work.missingActiveDMs,
			prefetchActive:      work.prefetchActive,
		}
		dormantPart := backgroundSyncWork{
			activeBoxes:       work.activeBoxes,
			activeMap:         work.activeMap,
			activeKnown:       work.activeKnown,
			memberChatMids:    work.memberChatMids,
			dormantGroups:     work.dormantGroups,
			includeDormantDMs: work.includeDormantDMs,
			prefetchDormant:   work.prefetchDormant,
		}
		if !dormantPart.isEmpty() {
			if lc.bgSyncPending == nil {
				lc.bgSyncPending = &dormantPart
			} else {
				merged := mergeBackgroundSyncWork(*lc.bgSyncPending, dormantPart)
				lc.bgSyncPending = &merged
			}
		} else if lc.bgSyncPending != nil && work.activeKnown {
			lc.bgSyncPending.activeBoxes = work.activeBoxes
			lc.bgSyncPending.activeMap = work.activeMap
			lc.bgSyncPending.activeKnown = true
		}
		if lc.bgSyncPending != nil && len(lc.bgSyncPending.dormantGroups) > 0 {
			promoted := make(map[string]struct{}, len(work.missingActiveGroups)+len(work.activeMap))
			for _, mid := range work.missingActiveGroups {
				promoted[mid] = struct{}{}
			}
			for mid := range work.activeMap {
				promoted[mid] = struct{}{}
			}
			if len(promoted) > 0 {
				kept := lc.bgSyncPending.dormantGroups[:0]
				for _, mid := range lc.bgSyncPending.dormantGroups {
					if _, isPromoted := promoted[mid]; !isPromoted {
						kept = append(kept, mid)
					}
				}
				lc.bgSyncPending.dormantGroups = kept
			}
		}
		if lc.bgSyncPending != nil && lc.bgSyncPending.isEmpty() {
			lc.bgSyncPending = nil
		}
		runActiveNow := !activePart.isEmpty()
		if runActiveNow {
			lc.wg.Add(1)
		}
		lc.bgSyncMu.Unlock()
		if runActiveNow {
			go func() {
				defer lc.wg.Done()
				if ctx.Err() == nil {
					lc.runBackgroundSync(ctx, activePart)
				}
			}()
		}
		return
	}
	lc.bgSyncRunning = true
	lc.wg.Add(1)
	lc.bgSyncMu.Unlock()

	go func() {
		defer lc.wg.Done()
		for {
			if ctx.Err() == nil {
				lc.runBackgroundSync(ctx, work)
			}
			lc.bgSyncMu.Lock()
			if lc.bgSyncPending == nil || ctx.Err() != nil {
				lc.bgSyncPending = nil
				lc.bgSyncRunning = false
				lc.bgSyncMu.Unlock()
				return
			}
			work = *lc.bgSyncPending
			lc.bgSyncPending = nil
			lc.bgSyncMu.Unlock()
		}
	}()
}

func (lc *LineClient) runBackgroundSync(ctx context.Context, work backgroundSyncWork) {
	activeKnownBoxes := messageBoxMap(work.activeBoxes)
	if len(work.missingActiveGroups) > 0 && ctx.Err() == nil {
		lc.syncGroupChatMIDs(ctx, nil, work.missingActiveGroups, work.memberChatMids, activeKnownBoxes, work.activeMap, work.activeKnown, true)
	}
	if len(work.missingActiveDMs) > 0 && ctx.Err() == nil {
		lc.syncDMJobs(ctx, work.missingActiveDMs, work.activeKnown, false, true)
	}
	if work.prefetchActive && len(work.activeBoxes) > 0 && ctx.Err() == nil {
		lc.prefetchMessageBoxes(ctx, work.activeBoxes, false, nil)
	}
	if ctx.Err() != nil {
		return
	}

	knownBoxes := make(map[string]line.MessageBox, len(work.activeMap))
	for id, box := range work.activeMap {
		knownBoxes[id] = box
	}
	var dormantDMBoxes []line.MessageBox
	if work.includeDormantDMs {
		allOpts := line.MessageBoxesOptions{
			ActiveOnly:                     false,
			MessageBoxCountLimit:           messageBoxPageLimit,
			WithUnreadCount:                lc.backfillEnabled(),
			LastMessagesPerMessageBoxCount: 0,
		}
		allBoxes, allErr := lc.fetchAllMessageBoxes(ctx, allOpts)
		if ctx.Err() != nil {
			return
		}
		if allErr != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(allErr).Msg("Failed to fetch dormant message boxes for sync")
		} else {
			for _, box := range allBoxes {
				if box.ID == "" {
					continue
				}
				knownBoxes[box.ID] = box
				if _, isActive := work.activeMap[box.ID]; !isActive && !isChatMID(box.ID) {
					dormantDMBoxes = append(dormantDMBoxes, box)
				}
			}
		}
	}
	if len(work.dormantGroups) > 0 && ctx.Err() == nil {
		lc.syncGroupChatMIDs(ctx, nil, work.dormantGroups, work.memberChatMids, knownBoxes, work.activeMap, true, true)
	}
	if len(dormantDMBoxes) > 0 && ctx.Err() == nil {
		_, dormantDMs := lc.collectMessageBoxJobs(dormantDMBoxes, work.activeMap, nil)
		lc.syncDMJobs(ctx, dormantDMs, true, true, true)
	}
	if work.prefetchDormant && ctx.Err() == nil {
		lc.prefetchMessageBoxes(ctx, nil, true, activeKnownBoxes)
	}
}

func (lc *LineClient) connectorSyncSem() chan struct{} {
	if lc != nil && lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
		if conn, ok := lc.UserLogin.Bridge.Network.(*LineConnector); ok && conn != nil {
			return conn.chatSyncSem()
		}
	}
	return nil
}

func runWorkers[T any](ctx context.Context, concurrency int, sem chan struct{}, items []T, fn func(T)) {
	if len(items) == 0 {
		return
	}
	exec := func(item T) {
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
		}
		fn(item)
	}
	if concurrency <= 1 || len(items) == 1 {
		for _, item := range items {
			if ctx.Err() != nil {
				return
			}
			exec(item)
		}
		return
	}
	if concurrency > len(items) {
		concurrency = len(items)
	}
	jobs := make(chan T)
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for range concurrency {
		go func() {
			defer wg.Done()
			for item := range jobs {
				if ctx.Err() != nil {
					continue
				}
				exec(item)
			}
		}()
	}
	for _, item := range items {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		case jobs <- item:
		}
	}
	close(jobs)
	wg.Wait()
}

func portalHasMatrixRoom(portal *bridgev2.Portal) bool {
	if portal == nil {
		return false
	}
	if portal.RoomCreated != nil {
		return portal.RoomCreated.IsSet()
	}
	return portal.MXID != ""
}

type guardedChatResync struct {
	*simplevent.ChatResync
	shouldCreate func() bool
	onSkipCreate func()
}

func (evt *guardedChatResync) ShouldCreatePortal() bool {
	if !evt.ChatResync.ShouldCreatePortal() || (evt.shouldCreate != nil && !evt.shouldCreate()) {
		if evt.onSkipCreate != nil {
			evt.onSkipCreate()
		}
		return false
	}
	return true
}

func (lc *LineClient) queuePacedChatResync(ctx context.Context, evt *simplevent.ChatResync, shouldCreate func() bool) bool {
	if ctx.Err() != nil {
		return false
	}
	bridge := lc.UserLogin.Bridge
	if evt.CreatePortal && bridge.Config != nil && !bridge.Config.PortalCreateFilter.ShouldAllow(lc.UserLogin.ID, evt.PortalKey) {
		evt.CreatePortal = false
	}
	willHandle := evt.CreatePortal
	if !willHandle {
		existingPortal, _ := bridge.GetExistingPortalByKey(ctx, evt.PortalKey)
		willHandle = portalHasMatrixRoom(existingPortal)
	}
	if !willHandle {
		return ctx.Err() == nil
	}

	done := make(chan struct{})
	var doneOnce sync.Once
	finish := func() { doneOnce.Do(func() { close(done) }) }
	prevPost := evt.PostHandleFunc
	evt.PostHandleFunc = func(postCtx context.Context, portal *bridgev2.Portal) {
		if prevPost != nil {
			prevPost(postCtx, portal)
		}
		finish()
	}
	remoteEvt := &guardedChatResync{
		ChatResync:   evt,
		shouldCreate: shouldCreate,
		onSkipCreate: finish,
	}
	res := bridge.QueueRemoteEvent(lc.UserLogin, remoteEvt)
	if !res.Queued {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(groupPortalCreateWait)
	defer timer.Stop()
	select {
	case <-done:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	case <-timer.C:
		bridge.Log.Warn().
			Object("portal_key", evt.PortalKey).
			Msg("Timed out waiting for startup chat resync")
		return ctx.Err() == nil
	}
}

type groupFallbackJob struct {
	mid                string
	checkNeedsBackfill func(context.Context, *database.Message) (bool, error)
	lastSeen           string
}

func (lc *LineClient) collectMessageBoxJobs(messageBoxes []line.MessageBox, activeBoxes map[string]line.MessageBox, syncedGroups map[string]struct{}) ([]groupFallbackJob, []dmResyncJob) {
	backfillEnabled := lc.backfillEnabled()
	var groupFallbacks []groupFallbackJob
	dms := make([]dmResyncJob, 0, len(messageBoxes))
	seenMIDs := make(map[string]struct{}, len(messageBoxes))
	for _, box := range messageBoxes {
		mid := box.ID
		if mid == "" {
			continue
		}
		if _, dup := seenMIDs[mid]; dup {
			continue
		}
		seenMIDs[mid] = struct{}{}
		if lc.isUserBlocked(mid) {
			continue
		}
		deliveredID := lastDeliveredMessageID(box)
		if (box.LastRemovedMessageID != "" && messageBoxRemoved(box)) || lc.shouldSkipDeletedChat(mid, deliveredID) {
			continue
		}
		delivered := messageIDValue(deliveredID)
		hasDelivered := delivered != nil && delivered.Sign() > 0
		_, isActive := activeBoxes[mid]
		var checkNeedsBackfill func(context.Context, *database.Message) (bool, error)
		if hasDelivered && backfillEnabled && isActive {
			checkNeedsBackfill = lc.messageBoxNeedsBackfill(*box.LastDeliveredMessageID)
		}
		if isChatMID(mid) {
			if _, alreadySynced := syncedGroups[mid]; alreadySynced {
				continue
			}
			if checkNeedsBackfill != nil {
				groupFallbacks = append(groupFallbacks, groupFallbackJob{
					mid:                mid,
					checkNeedsBackfill: checkNeedsBackfill,
					lastSeen:           box.LastSeenMessageID,
				})
			}
			continue
		}
		dms = append(dms, dmResyncJob{
			mid:                mid,
			deliveredID:        deliveredID,
			createPortal:       hasDelivered,
			isActive:           isActive,
			checkNeedsBackfill: checkNeedsBackfill,
			lastSeen:           box.LastSeenMessageID,
		})
	}
	return groupFallbacks, dms
}

func (lc *LineClient) queueExistingMessageBoxes(ctx context.Context, messageBoxes []line.MessageBox, activeBoxes map[string]line.MessageBox, activeKnown bool, syncedGroups map[string]struct{}) []dmResyncJob {
	if ctx.Err() != nil {
		return nil
	}
	bridge := lc.UserLogin.Bridge
	groupFallbacks, dms := lc.collectMessageBoxJobs(messageBoxes, activeBoxes, syncedGroups)
	for _, g := range groupFallbacks {
		if ctx.Err() != nil {
			return nil
		}
		portalKey := networkid.PortalKey{ID: makePortalID(g.mid), Receiver: lc.UserLogin.ID}
		existingPortal, _ := bridge.GetExistingPortalByKey(ctx, portalKey)
		if !portalHasMatrixRoom(existingPortal) {
			continue
		}
		bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: portalKey,
			},
			CheckNeedsBackfillFunc: g.checkNeedsBackfill,
		})
		lc.queueCatchUpReadReceipt(g.mid, g.lastSeen)
	}
	var existingDMs, missingDMs []dmResyncJob
	for _, dm := range dms {
		portalKey := networkid.PortalKey{ID: makePortalID(dm.mid), Receiver: lc.UserLogin.ID}
		existingPortal, _ := bridge.GetExistingPortalByKey(ctx, portalKey)
		if portalHasMatrixRoom(existingPortal) {
			existingDMs = append(existingDMs, dm)
		} else if dm.createPortal {
			missingDMs = append(missingDMs, dm)
		}
	}
	if len(existingDMs) > 0 {
		lc.syncDMJobs(ctx, existingDMs, activeKnown, false, false)
	}
	return missingDMs
}

func (lc *LineClient) syncDMJobs(ctx context.Context, dms []dmResyncJob, activeKnown, dormant, paced bool) {
	if ctx.Err() != nil || len(dms) == 0 {
		return
	}
	backfillEnabled := lc.backfillEnabled()
	bridge := lc.UserLogin.Bridge
	for chunk := range slices.Chunk(dms, contactFetchBatchSize) {
		if ctx.Err() != nil {
			return
		}
		filtered := make([]dmResyncJob, 0, len(chunk))
		chunkMIDs := make([]string, 0, len(chunk))
		for _, dm := range chunk {
			if lc.isUserBlocked(dm.mid) {
				continue
			}
			existingPortal, _ := bridge.GetExistingPortalByKey(ctx, networkid.PortalKey{ID: makePortalID(dm.mid), Receiver: lc.UserLogin.ID})
			if !portalHasMatrixRoom(existingPortal) && lc.shouldSkipDeletedChat(dm.mid, dm.deliveredID) {
				continue
			}
			filtered = append(filtered, dm)
			chunkMIDs = append(chunkMIDs, dm.mid)
		}
		if len(filtered) == 0 {
			continue
		}
		if err := lc.fetchContacts(ctx, chunkMIDs); err != nil {
			bridge.Log.Warn().Err(err).Msg("Failed to fetch contacts for DM sync")
		}
		handleDM := func(dm dmResyncJob) {
			if lc.isUserBlocked(dm.mid) {
				return
			}
			portalKey := networkid.PortalKey{ID: makePortalID(dm.mid), Receiver: lc.UserLogin.ID}
			existingPortal, _ := bridge.GetExistingPortalByKey(ctx, portalKey)
			if !portalHasMatrixRoom(existingPortal) && lc.shouldSkipDeletedChat(dm.mid, dm.deliveredID) {
				return
			}
			canBackfill := !dormant && backfillEnabled && (!activeKnown || dm.isActive)
			checkNeedsBackfill := dm.checkNeedsBackfill
			if dormant {
				checkNeedsBackfill = nil
			}
			evt := lc.buildDMChatResync(ctx, dm.mid, dm.createPortal, canBackfill, checkNeedsBackfill)
			shouldCreate := func() bool {
				return !lc.isUserBlocked(dm.mid) && !lc.shouldSkipDeletedChat(dm.mid, dm.deliveredID)
			}
			if paced {
				if !lc.queuePacedChatResync(ctx, evt, shouldCreate) {
					return
				}
			} else {
				bridge.QueueRemoteEvent(lc.UserLogin, &guardedChatResync{
					ChatResync:   evt,
					shouldCreate: shouldCreate,
				})
			}
			if checkNeedsBackfill != nil {
				lc.queueCatchUpReadReceipt(dm.mid, dm.lastSeen)
			}
		}
		if paced {
			runWorkers(ctx, startupChatSyncConcurrency, lc.connectorSyncSem(), filtered, handleDM)
		} else {
			for _, dm := range filtered {
				if ctx.Err() != nil {
					return
				}
				handleDM(dm)
			}
		}
	}
}

func (lc *LineClient) queueCatchUpReadReceipt(mid, lastSeen string) {
	if lastSeen == "" {
		return
	}
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, lc.startupReadReceipt(mid, lastSeen, []networkid.MessageID{networkid.MessageID(lastSeen)}))
}

func (lc *LineClient) messageBoxNeedsBackfill(last line.MessageIDWrapper) func(context.Context, *database.Message) (bool, error) {
	return func(ctx context.Context, latestMessage *database.Message) (bool, error) {
		if latestMessage == nil {
			return true, nil
		} else if string(latestMessage.ID) == last.MessageID {
			return false, nil
		}
		existing, err := lc.UserLogin.Bridge.DB.Message.GetLastPartByID(ctx, lc.UserLogin.ID, networkid.MessageID(last.MessageID))
		if err != nil {
			return false, err
		} else if existing != nil {
			return false, nil
		}
		deliveredTime, err := last.DeliveredTime.Int64()
		return err != nil || !time.UnixMilli(deliveredTime).Before(latestMessage.Timestamp), nil
	}
}

func alwaysNeedsBackfill(context.Context, *database.Message) (bool, error) {
	return true, nil
}

func (lc *LineClient) buildDMChatInfo(ctx context.Context, mid string, existingPortal *bridgev2.Portal, contact line.Contact, contactOK, canBackfill, excludeFromTimeline bool) *bridgev2.ChatInfo {
	dmType := database.RoomTypeDM
	selfMember := bridgev2.ChatMember{
		EventSender: bridgev2.EventSender{
			IsFromMe: true,
			Sender:   networkid.UserID(lc.UserLogin.ID),
		},
		Membership: event.MembershipJoin,
		PowerLevel: ptr.Ptr(100),
	}
	members := []bridgev2.ChatMember{selfMember}
	var otherUserID networkid.UserID
	if !lc.isOwnMID(mid) {
		peerID := makeUserID(mid)
		otherUserID = peerID
		var peerUserInfo *bridgev2.UserInfo
		if contactOK {
			peerUserInfo = lc.userInfoFromContact(mid, contact)
		} else {
			peerUserInfo = lc.cachedUserInfo(mid)
		}
		members = append(members, bridgev2.ChatMember{
			EventSender: bridgev2.EventSender{
				Sender: peerID,
			},
			UserInfo:   peerUserInfo,
			Membership: event.MembershipJoin,
			PowerLevel: ptr.Ptr(0),
		})
	}
	info := &bridgev2.ChatInfo{
		Type:        &dmType,
		CanBackfill: canBackfill,
		Members: &bridgev2.ChatMemberList{
			IsFull:                     true,
			OtherUserID:                otherUserID,
			ExcludeChangesFromTimeline: excludeFromTimeline,
			MemberMap:                  chatMemberMapFromList(members),
		},
		ExcludeChangesFromTimeline: excludeFromTimeline,
	}
	if lc.isOwnMID(mid) {
		if contactOK {
			chatName := contact.EffectiveDisplayName()
			info.Name = &chatName
			info.Avatar = lc.avatarFromPicturePath(contact.PicturePath)
		} else if !portalHasMatrixRoom(existingPortal) {
			chatName := contact.EffectiveDisplayName()
			info.Name = &chatName
		}
	} else if existingPortal != nil && existingPortal.NameIsCustom && contactOK {
		if chatName := contact.EffectiveDisplayName(); chatName != mid {
			info.Name = &chatName
			info.Avatar = lc.avatarFromPicturePath(contact.PicturePath)
		}
	}
	if contactOK && contact.HasSettings {
		lc.setNativeMute(ctx, info, mid, contact.NotificationDisabled())
	}
	return info
}

func (lc *LineClient) buildDMChatResync(ctx context.Context, mid string, createPortal, canBackfill bool, checkNeedsBackfill func(context.Context, *database.Message) (bool, error)) *simplevent.ChatResync {
	contact, contactErr := lc.lookupContact(ctx, mid)
	if contactErr != nil {
		contact = line.Contact{Mid: mid, DisplayName: mid}
	}
	contactOK := contactErr == nil
	portalKey := networkid.PortalKey{ID: makePortalID(mid), Receiver: lc.UserLogin.ID}
	return &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    portalKey,
			Timestamp:    time.Now(),
			CreatePortal: createPortal,
		},
		GetChatInfoFunc: func(infoCtx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			c, cOK := contact, contactOK
			if fresh, ok := lc.getCachedContact(mid); ok {
				c, cOK = fresh, true
			}
			return lc.buildDMChatInfo(infoCtx, mid, portal, c, cOK, canBackfill, true), nil
		},
		CheckNeedsBackfillFunc: checkNeedsBackfill,
	}
}

func (lc *LineClient) queueDMChatResync(ctx context.Context, mid string, createPortal, canBackfill bool, checkNeedsBackfill func(context.Context, *database.Message) (bool, error)) {
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, lc.buildDMChatResync(ctx, mid, createPortal, canBackfill, checkNeedsBackfill))
}

func (lc *LineClient) beginUnblockBackfill(mid string) (*unblockBackfillState, bool) {
	state := newUnblockBackfillState()
	actual, loaded := lc.unblockBackfills.LoadOrStore(mid, state)
	if loaded {
		return actual.(*unblockBackfillState), false
	}
	return state, true
}

func (lc *LineClient) getUnblockBackfill(mid string) *unblockBackfillState {
	state, ok := lc.unblockBackfills.Load(mid)
	if !ok {
		return nil
	}
	return state.(*unblockBackfillState)
}

func (lc *LineClient) finishUnblockBackfill(mid string, state *unblockBackfillState) {
	lc.unblockBackfills.CompareAndDelete(mid, state)
}

func waitForUnblockBackfillPortal(
	ctx context.Context,
	timeout time.Duration,
	pollInterval time.Duration,
	frameworkStarted <-chan struct{},
	lookup func(context.Context) (*bridgev2.Portal, error),
) (*bridgev2.Portal, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastLookupErr error
	for {
		select {
		case <-frameworkStarted:
			return nil, errUnblockBackfillHandledByFramework
		default:
		}

		portal, err := lookup(waitCtx)
		if err != nil {
			lastLookupErr = err
		} else if portal != nil && portal.MXID != "" {
			return portal, nil
		}

		select {
		case <-frameworkStarted:
			return nil, errUnblockBackfillHandledByFramework
		case <-waitCtx.Done():
			if lastLookupErr != nil {
				return nil, fmt.Errorf("portal did not become ready after lookup error: %w", lastLookupErr)
			}
			return nil, waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func (lc *LineClient) waitForFrameworkUnblockBackfill(ctx context.Context, log zerolog.Logger, state *unblockBackfillState) {
	timer := time.NewTimer(unblockBackfillFrameworkCompletionTimeout)
	defer timer.Stop()
	select {
	case <-state.done:
		log.Debug().Msg("Framework unblock backfill finished")
	case <-ctx.Done():
	case <-timer.C:
		log.Warn().Msg("Timed out waiting for framework unblock backfill to finish")
	}
}

func (lc *LineClient) silentBackfillRecentMessages(ctx context.Context, chatMID string, limit int) {
	log := lc.UserLogin.Bridge.Log.With().
		Str("chat_mid", chatMID).
		Str("action", "silent unblock backfill").
		Logger()
	ctx = log.WithContext(ctx)

	state := lc.getUnblockBackfill(chatMID)
	var frameworkStarted <-chan struct{}
	if state != nil {
		frameworkStarted = state.frameworkStarted
	}
	portalKey := networkid.PortalKey{ID: makePortalID(chatMID), Receiver: lc.UserLogin.ID}
	portal, err := waitForUnblockBackfillPortal(
		ctx,
		unblockBackfillPortalWaitTimeout,
		unblockBackfillPortalPollInterval,
		frameworkStarted,
		func(ctx context.Context) (*bridgev2.Portal, error) {
			return lc.UserLogin.Bridge.GetExistingPortalByKey(ctx, portalKey)
		},
	)
	if errors.Is(err, errUnblockBackfillHandledByFramework) {
		log.Debug().Msg("Skipping manual unblock backfill because framework backfill started")
		lc.waitForFrameworkUnblockBackfill(ctx, log, state)
		return
	} else if err != nil {
		if ctx.Err() != nil {
			log.Debug().Err(ctx.Err()).Msg("Stopped waiting for restored portal")
		} else {
			log.Warn().Err(err).Dur("wait_timeout", unblockBackfillPortalWaitTimeout).Msg("Restored portal did not become ready for silent unblock backfill")
		}
		return
	}

	if state != nil {
		timer := time.NewTimer(unblockBackfillFrameworkGrace)
		select {
		case <-state.frameworkStarted:
			timer.Stop()
			log.Debug().Msg("Skipping manual unblock backfill because framework backfill started")
			lc.waitForFrameworkUnblockBackfill(ctx, log, state)
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if !state.claimManual() {
			log.Debug().Msg("Skipping manual unblock backfill because another backfill claimed the chat")
			lc.waitForFrameworkUnblockBackfill(ctx, log, state)
			return
		}
	}

	if lc.isUserBlocked(chatMID) {
		log.Debug().Msg("Skipping silent unblock backfill because contact is blocked again")
		return
	}

	capabilities := lc.UserLogin.Bridge.Matrix.GetCapabilities()
	if capabilities == nil || !capabilities.BatchSending {
		log.Debug().Msg("Skipping unblock fallback because silent batch sending is unavailable")
		return
	}
	log.Info().Msg("Running silent unblock fallback backfill")
	ctx = context.WithValue(ctx, manualUnblockBackfillContextKey{}, true)

	resp, err := lc.FetchMessages(ctx, bridgev2.FetchMessagesParams{
		Portal:  portal,
		Forward: true,
		Count:   limit,
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to fetch messages for silent unblock backfill")
		return
	} else if resp == nil {
		log.Warn().Msg("No response returned for silent unblock backfill")
		return
	} else if len(resp.Messages) == 0 {
		if resp.CompleteCallback != nil {
			resp.CompleteCallback()
		}
		log.Debug().Msg("No messages found for silent unblock backfill")
		return
	}

	latestMessage, err := lc.UserLogin.Bridge.DB.Message.GetLastPartAtOrBeforeTime(
		ctx,
		portal.PortalKey,
		time.Now().Add(10*time.Second),
	)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to get latest message before silent unblock backfill")
		return
	}
	// bridgev2 does not expose a public API for forcing a silent forward backfill
	// when the normal resync path is disabled by the runtime backfill config.
	//lint:ignore SA1019 The fallback must use bridgev2's batch backfill internals to remain notification-free.
	portalInternals := portal.Internal()
	resp.Messages = portalInternals.CutoffMessages(ctx, resp.Messages, true, true, latestMessage)
	if len(resp.Messages) == 0 {
		if resp.CompleteCallback != nil {
			resp.CompleteCallback()
		}
		log.Debug().Msg("No new messages left for silent unblock backfill")
		return
	}

	messageCount := len(resp.Messages)
	complete := resp.CompleteCallback
	log.Info().Int("message_count", messageCount).Msg("Sending silent unblock backfill")
	portalInternals.SendBackfill(ctx, lc.UserLogin, resp.Messages, true, true, false, func() {
		if complete != nil {
			complete()
		}
		log.Info().Int("message_count", messageCount).Msg("Finished silent unblock backfill")
	})
}

func (lc *LineClient) runUnblockBackfillFallback(ctx context.Context, mid string) {
	if lc.isUserBlocked(mid) {
		lc.UserLogin.Bridge.Log.Debug().
			Str("mid", mid).
			Msg("Skipping unblock fallback backfill because contact is blocked again")
		return
	}

	runSilentUnblockBackfill(ctx, lc, mid)
}

func (lc *LineClient) queueUnblockBackfillFallback(ctx context.Context, mid string) {
	state := lc.getUnblockBackfill(mid)
	lc.wg.Add(1)
	go func() {
		defer lc.wg.Done()
		if state != nil {
			defer lc.finishUnblockBackfill(mid, state)
		}
		lc.runUnblockBackfillFallback(ctx, mid)
	}()
}

func (lc *LineClient) queueUnblockedDMRestore(ctx context.Context, mid, reason string) {
	if isChatMID(mid) || lc.queueUserBlocked(ctx, mid, false) {
		return
	}
	capabilities := lc.UserLogin.Bridge.Matrix.GetCapabilities()
	if capabilities == nil || !capabilities.BatchSending {
		lc.UserLogin.Bridge.Log.Debug().
			Str("mid", mid).
			Msg("Restoring unblocked DM without history because silent batch sending is unavailable")
		lc.queueDMChatResync(ctx, mid, true, false, nil)
		return
	}
	_, queued := lc.beginUnblockBackfill(mid)
	if !queued {
		lc.UserLogin.Bridge.Log.Debug().
			Str("mid", mid).
			Msg("Unblock backfill is already queued")
		return
	}
	lc.UserLogin.Bridge.Log.Info().
		Str("mid", mid).
		Str("reason", reason).
		Msg("Restoring unblocked DM with backfill")
	lc.queueDMChatResync(ctx, mid, true, true, alwaysNeedsBackfill)
	lc.queueUnblockBackfillFallback(ctx, mid)
}

// FetchMessages implements bridgev2.BackfillingNetworkAPI. Forward fetches
// page back from the newest message until they reach the anchor (the newest
// bridged message); backward fetches page through older history from the
// cursor, like the LINE client's getPreviousMessagesV2WithRequest scrolling.
func (lc *LineClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	portalCtx := ctx
	fetchCtx, cancelFetch := lc.withClientContext(ctx)
	defer cancelFetch()
	chatMID := string(params.Portal.PortalKey.ID)
	var unblockState *unblockBackfillState
	manualUnblockBackfill, _ := fetchCtx.Value(manualUnblockBackfillContextKey{}).(bool)
	if params.Forward {
		unblockState = lc.getUnblockBackfill(chatMID)
	}
	if abortErr := lc.decryptAbortError(fetchCtx, nil); abortErr != nil {
		if manualUnblockBackfill && unblockState != nil {
			unblockState.complete()
		}
		return nil, abortErr
	}
	if unblockState != nil && !manualUnblockBackfill {
		capabilities := lc.UserLogin.Bridge.Matrix.GetCapabilities()
		if capabilities == nil || !capabilities.BatchSending {
			return &bridgev2.FetchMessagesResponse{HasMore: false, MarkRead: true}, nil
		}
		if !unblockState.claimFramework() {
			lc.UserLogin.Bridge.Log.Debug().
				Str("chat_mid", chatMID).
				Msg("Skipping duplicate unblock backfill fetch")
			return &bridgev2.FetchMessagesResponse{HasMore: false, MarkRead: true}, nil
		}
	}
	releaseUnblock := unblockState != nil
	defer func() {
		if releaseUnblock {
			unblockState.complete()
		}
	}()
	limit := params.Count
	if limit <= 0 {
		limit = startupBackfillMessageLimit
	}

	var msgs []*line.Message
	var hasMore bool
	var err error
	if params.Forward {
		msgs, err = lc.fetchMessagesSince(fetchCtx, chatMID, params.AnchorMessage, limit)
	} else if end, ok := backfillCursorEnd(params); ok {
		msgs, hasMore, err = lc.fetchMessagesBefore(fetchCtx, chatMID, end, limit)
	} else {
		return &bridgev2.FetchMessagesResponse{HasMore: false}, nil
	}
	if err != nil {
		if abortErr := lc.decryptAbortError(fetchCtx, err); abortErr != nil {
			return nil, abortErr
		}
		return nil, fmt.Errorf("failed to fetch messages for backfill: %w", err)
	}

	var cursor networkid.PaginationCursor
	if len(msgs) > 0 {
		oldest := lineMessageIDWrapper(msgs[len(msgs)-1])
		cursor = networkid.PaginationCursor(fmt.Sprintf("%s:%s", oldest.DeliveredTime, oldest.MessageID))
	}

	portalMeta, _ := params.Portal.Metadata.(*PortalMetadata)
	activeCallID, activeCallIsGroup, activeCallTs := portalMeta.activeCall()
	openGroupCallIdx := -1
	openGroupCallMediaType := ""
	var openGroupCallTimestamp int64
	var latestDirectCallTs int64
	var foldedEndIDs []string
	var pendingLiveCallEnd *line.Message
	var pendingLiveCallTarget networkid.MessageID

	// LINE returns newest-first; backfill wants oldest-first.
	backfillMsgs := make([]*bridgev2.BackfillMessage, 0, len(msgs))
	for i := len(msgs) - 1; i >= 0; i-- {
		if abortErr := lc.decryptAbortError(fetchCtx, nil); abortErr != nil {
			return nil, abortErr
		}
		msg := msgs[i]
		if lc.shouldSkipDeletedChat(chatMID, msg.ID) {
			hasMore = false
			continue
		}
		if params.Forward && params.AnchorMessage != nil && (msg.ID == string(params.AnchorMessage.ID) || lc.parseMessageTimestamp(msg).Before(params.AnchorMessage.Timestamp)) {
			continue
		}
		lc.cacheGroupMembersFromMessage(chatMID, msg)
		if !isBridgeableContentType(msg) {
			continue
		}
		if isCallMessage(msg) {
			if params.Forward {
				if existing, err := lc.UserLogin.Bridge.DB.Message.GetFirstPartByID(fetchCtx, lc.UserLogin.ID, networkid.MessageID(msg.ID)); err == nil && existing != nil {
					continue
				}
			}
			gcEvt := msg.ContentMetadata["GC_EVT_TYPE"]
			if gcEvt == "E" {
				if portalMeta.hasEndedCallID(msg.ID) {
					continue
				}
				if openGroupCallIdx < 0 && pendingLiveCallEnd == nil && params.Forward && activeCallIsGroup && activeCallID != "" && activeCallMatchesTime(activeCallTs, lc.parseMessageTimestamp(msg)) {
					msgCopy := *msg
					pendingLiveCallEnd = &msgCopy
					pendingLiveCallTarget = networkid.MessageID(activeCallID)
					continue
				}
			} else if gcEvt == "" && !lc.isOwnMID(msg.From) {
				if pendingLiveCallEnd == nil && params.Forward && !activeCallIsGroup && strings.HasPrefix(activeCallID, ringCallIDPrefix) && activeCallMatchesTime(activeCallTs, lc.parseMessageTimestamp(msg)) {
					msgCopy := *msg
					pendingLiveCallEnd = &msgCopy
					pendingLiveCallTarget = networkid.MessageID(activeCallID)
					continue
				}
			}
		}

		convertMsg := msg
		if isCallMessage(msg) && msg.ContentMetadata["GC_EVT_TYPE"] == "E" && openGroupCallIdx >= 0 && msg.ContentMetadata["GC_MEDIA_TYPE"] == "" && openGroupCallMediaType != "" {
			msgCopy := *msg
			metaCopy := make(map[string]string, len(msg.ContentMetadata)+1)
			for k, v := range msg.ContentMetadata {
				metaCopy[k] = v
			}
			metaCopy["GC_MEDIA_TYPE"] = openGroupCallMediaType
			msgCopy.ContentMetadata = metaCopy
			convertMsg = &msgCopy
		}

		converted, err := lc.convertBackfillMessage(fetchCtx, params.Portal, convertMsg)
		if err != nil {
			if abortErr := lc.decryptAbortError(fetchCtx, err); abortErr != nil {
				return nil, abortErr
			}
			lc.UserLogin.Bridge.Log.Warn().Err(err).Str("msg_id", msg.ID).Str("chat_mid", chatMID).Msg("Failed to convert message for backfill")
			converted = lc.unavailableBackfillMessage(msg)
		}
		if converted != nil {
			if isCallMessage(msg) {
				switch msg.ContentMetadata["GC_EVT_TYPE"] {
				case "S":
					backfillMsgs = append(backfillMsgs, converted)
					openGroupCallIdx = len(backfillMsgs) - 1
					openGroupCallMediaType = msg.ContentMetadata["GC_MEDIA_TYPE"]
					openGroupCallTimestamp = lc.parseMessageTimestamp(msg).UnixMilli()
					continue
				case "E":
					if openGroupCallIdx >= 0 {
						backfillMsgs[openGroupCallIdx].ConvertedMessage = converted.ConvertedMessage
						foldedEndIDs = append(foldedEndIDs, msg.ID)
						openGroupCallIdx = -1
						openGroupCallMediaType = ""
						openGroupCallTimestamp = 0
						continue
					}
				case "":
					if params.Forward && !lc.isOwnMID(msg.From) {
						if tsMs := lc.parseMessageTimestamp(msg).UnixMilli(); tsMs > latestDirectCallTs {
							latestDirectCallTs = tsMs
						}
					}
				}
			}
			backfillMsgs = append(backfillMsgs, converted)
		}
	}

	var openBackfillCallID string
	if params.Forward && openGroupCallIdx >= 0 {
		openBackfillCallID = string(backfillMsgs[openGroupCallIdx].ID)
	}

	var completeCallback func()
	if unblockState != nil {
		completeCallback = unblockState.complete
	} else if params.Forward && !manualUnblockBackfill && len(backfillMsgs) > 0 {
		ids := make([]networkid.MessageID, 0, len(backfillMsgs))
		for _, msg := range backfillMsgs {
			ids = append(ids, msg.ID)
		}
		completeCallback = func() { lc.queueCompletedBackfillReceipts(portalCtx, chatMID, ids) }
	}
	if params.Forward && (len(foldedEndIDs) > 0 || openBackfillCallID != "" || latestDirectCallTs > 0 || pendingLiveCallEnd != nil) {
		prevComplete := completeCallback
		portal := params.Portal
		completeCallback = func() {
			if prevComplete != nil {
				prevComplete()
			}
			if meta, ok := portal.Metadata.(*PortalMetadata); ok && (len(foldedEndIDs) > 0 || openBackfillCallID != "" || latestDirectCallTs > 0) {
				changed := false
				for _, endID := range foldedEndIDs {
					if meta.recordEndedCallID(endID) {
						changed = true
					}
				}
				if openBackfillCallID != "" && meta.setActiveCall(openBackfillCallID, true, openGroupCallTimestamp) {
					changed = true
				}
				if latestDirectCallTs > 0 && meta.recordDirectCallTime(latestDirectCallTs) {
					changed = true
				}
				if changed {
					_ = portal.Save(portalCtx)
				}
			}
			if pendingLiveCallEnd != nil {
				opType := OpReceiveMessage
				if pendingLiveCallEnd.From == lc.Mid {
					opType = OpSendMessage
				}
				go func() {
					_, _ = lc.queueIncomingMessageWithCallTarget(portalCtx, pendingLiveCallEnd, int(opType), pendingLiveCallTarget)
				}()
			}
		}
	}
	if abortErr := lc.decryptAbortError(fetchCtx, nil); abortErr != nil {
		return nil, abortErr
	}
	releaseUnblock = false
	return &bridgev2.FetchMessagesResponse{
		Messages:         backfillMsgs,
		Cursor:           cursor,
		HasMore:          hasMore,
		CompleteCallback: completeCallback,
		// Mark a restored unblocked chat as read so the silent backfill doesn't
		// leave a stale unread badge.
		MarkRead: unblockState != nil || manualUnblockBackfill,
	}, nil
}

func lineMessageIDWrapper(msg *line.Message) line.MessageIDWrapper {
	deliveredTime := msg.DeliveredTime
	if deliveredTime == "" {
		deliveredTime = msg.CreatedTime
	}
	return line.MessageIDWrapper{DeliveredTime: deliveredTime, MessageID: msg.ID}
}

func backfillCursorEnd(params bridgev2.FetchMessagesParams) (line.MessageIDWrapper, bool) {
	if params.Cursor != "" {
		deliveredTime, messageID, ok := strings.Cut(string(params.Cursor), ":")
		if _, err := strconv.ParseInt(deliveredTime, 10, 64); ok && err == nil && messageID != "" {
			return line.MessageIDWrapper{DeliveredTime: json.Number(deliveredTime), MessageID: messageID}, true
		}
	}
	if params.AnchorMessage == nil || params.AnchorMessage.ID == "" {
		return line.MessageIDWrapper{}, false
	}
	return line.MessageIDWrapper{
		DeliveredTime: json.Number(strconv.FormatInt(params.AnchorMessage.Timestamp.UnixMilli(), 10)),
		MessageID:     string(params.AnchorMessage.ID),
	}, true
}

func (lc *LineClient) unavailableBackfillMessage(msg *line.Message) *bridgev2.BackfillMessage {
	return &bridgev2.BackfillMessage{
		ID:        networkid.MessageID(msg.ID),
		Sender:    lc.eventSenderForMID(msg.From),
		Timestamp: lc.parseMessageTimestamp(msg),
		ConvertedMessage: &bridgev2.ConvertedMessage{
			Parts: []*bridgev2.ConvertedMessagePart{{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType: event.MsgNotice,
					Body:    "[LINE message unavailable. Open LINE to view it.]",
				},
			}},
		},
	}
}

func (lc *LineClient) convertBackfillMessage(ctx context.Context, portal *bridgev2.Portal, msg *line.Message) (*bridgev2.BackfillMessage, error) {
	sender := lc.eventSenderForMID(msg.From)
	intent, ok := portal.GetIntentFor(ctx, sender, lc.UserLogin, bridgev2.RemoteEventMessage)
	if !ok {
		return nil, fmt.Errorf("failed to get backfill sender intent")
	}
	opType := OpReceiveMessage
	if msg.From == lc.Mid {
		opType = OpSendMessage
	}
	bodyText, unwrappedText, decryptionFailed, err := lc.decryptMessageBody(ctx, msg, string(portal.ID), int(opType))
	if err != nil {
		return nil, err
	}
	converted, err := lc.convertLineMessage(ctx, portal, intent, *msg, bodyText, unwrappedText, decryptionFailed)
	if err != nil || converted == nil {
		return nil, err
	}
	reactions, _ := lc.convertMessageReactions(ctx, msg)
	return &bridgev2.BackfillMessage{
		ConvertedMessage: converted,
		Sender:           sender,
		ID:               networkid.MessageID(msg.ID),
		Timestamp:        lc.parseMessageTimestamp(msg),
		Reactions:        reactions,
	}, nil
}

func (lc *LineClient) fetchMessagesSince(ctx context.Context, chatMID string, anchor *database.Message, limit int) ([]*line.Message, error) {
	firstCount := min(limit, backfillPageSize)
	client, page, err := callLineResult(lc, ctx, func(client *line.Client) ([]*line.Message, error) {
		return client.GetRecentMessagesV2Context(ctx, chatMID, firstCount)
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, limit)
	msgs := make([]*line.Message, 0, len(page))
	appendUnique := func(items []*line.Message) int {
		added := 0
		for _, msg := range items {
			if msg == nil || len(msgs) >= limit {
				continue
			}
			if _, dup := seen[msg.ID]; dup {
				continue
			}
			seen[msg.ID] = struct{}{}
			msgs = append(msgs, msg)
			added++
		}
		return added
	}
	reachedAnchor := func(items []*line.Message) bool {
		if anchor == nil {
			return false
		}
		for _, msg := range items {
			if msg != nil && (msg.ID == string(anchor.ID) || lc.parseMessageTimestamp(msg).Before(anchor.Timestamp)) {
				return true
			}
		}
		return false
	}
	appendUnique(page)
	// Fewer messages than requested means the start of chat history was already reached.
	if len(page) < firstCount {
		return msgs, nil
	}
	for len(page) > 0 && len(msgs) > 0 && len(msgs) < limit && !reachedAnchor(page) {
		end := lineMessageIDWrapper(msgs[len(msgs)-1])
		reqCount := min(limit-len(msgs)+1, backfillPageSize)
		client, page, err = callLineResultUsing(lc, ctx, client, func(client *line.Client) ([]*line.Message, error) {
			return client.GetPreviousMessagesV2WithRequest(ctx, chatMID, end, reqCount)
		})
		if err != nil {
			return nil, err
		}
		if appendUnique(page) == 0 || len(page) < reqCount {
			break
		}
	}
	return msgs, nil
}

func (lc *LineClient) fetchMessagesBefore(ctx context.Context, chatMID string, end line.MessageIDWrapper, limit int) (msgs []*line.Message, hasMore bool, err error) {
	var client *line.Client
	seen := map[string]struct{}{end.MessageID: {}}
	for len(msgs) < limit {
		count := min(limit-len(msgs)+1, backfillPageSize)
		var page []*line.Message
		client, page, err = callLineResultUsing(lc, ctx, client, func(client *line.Client) ([]*line.Message, error) {
			return client.GetPreviousMessagesV2WithRequest(ctx, chatMID, end, count)
		})
		if err != nil {
			return nil, false, err
		}
		hasMore = len(page) >= count
		added := 0
		for _, msg := range page {
			if msg == nil || len(msgs) >= limit {
				continue
			}
			if _, dup := seen[msg.ID]; dup {
				continue
			}
			seen[msg.ID] = struct{}{}
			msgs = append(msgs, msg)
			added++
		}
		if added == 0 {
			return msgs, false, nil
		}
		// Full 50-item inclusive pages yield 49 older messages; return them instead of making an extra RPC for 1-2 items.
		if !hasMore || (count == backfillPageSize && limit-len(msgs) <= 2) {
			break
		}
		end = lineMessageIDWrapper(msgs[len(msgs)-1])
	}
	return msgs, hasMore, nil
}

func (lc *LineClient) prefetchMessageBoxes(ctx context.Context, messageBoxes []line.MessageBox, includeDormantMembers bool, skipBoxes map[string]line.MessageBox) {
	lc.prefetchMessagesMu.Lock()
	defer lc.prefetchMessagesMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	latestMessageIDs := make(map[string]string, len(messageBoxes))
	for _, box := range messageBoxes {
		if box.LastDeliveredMessageID != nil {
			latestMessageIDs[box.ID] = box.LastDeliveredMessageID.MessageID
		}
	}
	var memberChatMIDs []string
	if includeDormantMembers {
		memberChatMIDs = lc.getKnownMemberChatMIDs()
	}
	chatMIDs := collectStartupBackfillChatMIDs(messageBoxes, memberChatMIDs, func(mid string) bool {
		if skipBoxes != nil {
			if _, ok := skipBoxes[mid]; ok {
				return true
			}
		}
		return lc.isUserBlocked(mid) || lc.shouldSkipDeletedChat(mid, latestMessageIDs[mid])
	})

	workerCount := prefetchMessagesConcurrency
	if len(chatMIDs) < workerCount {
		workerCount = len(chatMIDs)
	}
	if workerCount == 0 {
		return
	}

	lc.UserLogin.Bridge.Log.Info().
		Int("message_box_count", len(messageBoxes)).
		Int("chat_count", len(chatMIDs)).
		Int("concurrency", workerCount).
		Msg("Prefetching recent messages")

	caughtUp := make(map[string][]networkid.MessageID)
	var systemEventGroups []string
	var caughtUpMu sync.Mutex

	jobs := make(chan string)
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for i := 0; i < workerCount; i++ {
		go func() {
			defer workers.Done()
			for chatMID := range jobs {
				if ctx.Err() != nil {
					return
				}
				systemEvents, queuedMessages := lc.backfillRecentMessages(ctx, chatMID, startupBackfillMessageLimit)
				if systemEvents && isChatMID(chatMID) {
					caughtUpMu.Lock()
					systemEventGroups = append(systemEventGroups, chatMID)
					caughtUpMu.Unlock()
				}
				if len(queuedMessages) > 0 {
					caughtUpMu.Lock()
					caughtUp[chatMID] = queuedMessages
					caughtUpMu.Unlock()
				}
			}
		}()
	}

	for _, chatMID := range chatMIDs {
		select {
		case <-ctx.Done():
			close(jobs)
			workers.Wait()
			return
		case jobs <- chatMID:
		}
	}
	close(jobs)
	workers.Wait()
	if ctx.Err() == nil && len(caughtUp) > 0 {
		lc.queueStartupReadReceipts(ctx, caughtUp)
	}

	if len(systemEventGroups) > 0 && ctx.Err() == nil {
		knownMap := messageBoxMap(messageBoxes)
		memberGroups := make([]string, 0, len(systemEventGroups))
		memberSet := make(map[string]struct{}, len(systemEventGroups))
		for _, mid := range systemEventGroups {
			if lc.isKnownMemberChatMID(mid) {
				memberGroups = append(memberGroups, mid)
				memberSet[mid] = struct{}{}
			}
		}
		if len(memberGroups) > 0 {
			lc.syncGroupChatMIDs(ctx, nil, memberGroups, memberSet, knownMap, nil, false, true)
		}
	}
}

func collectStartupBackfillChatMIDs(messageBoxes []line.MessageBox, memberChatMIDs []string, isBlocked func(string) bool) []string {
	seen := make(map[string]struct{}, len(messageBoxes)+len(memberChatMIDs))
	chatMIDs := make([]string, 0, len(messageBoxes)+len(memberChatMIDs))
	add := func(mid string) {
		if mid == "" {
			return
		}
		if isBlocked != nil && isBlocked(mid) {
			return
		}
		if _, ok := seen[mid]; ok {
			return
		}
		seen[mid] = struct{}{}
		chatMIDs = append(chatMIDs, mid)
	}
	for _, box := range messageBoxes {
		add(box.ID)
	}
	for _, mid := range memberChatMIDs {
		add(mid)
	}
	return chatMIDs
}

// backfillRecentMessages reconciles recent reactions and system events. When
// backfill is disabled, it also queues unbridged messages through the live path.
func (lc *LineClient) backfillRecentMessages(ctx context.Context, chatMID string, limit int) (bool, []networkid.MessageID) {
	start := time.Now()
	_, msgs, err := callLineResult(lc, ctx, func(client *line.Client) ([]*line.Message, error) {
		return client.GetRecentMessagesV2Context(ctx, chatMID, limit)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMID).Msg("Failed to fetch recent messages")
		return false, nil
	}
	var portalMeta *PortalMetadata
	if !lc.backfillEnabled() {
		if portal, err := lc.UserLogin.Bridge.GetExistingPortalByKey(ctx, networkid.PortalKey{ID: makePortalID(chatMID), Receiver: lc.UserLogin.ID}); err == nil && portal != nil {
			portalMeta, _ = portal.Metadata.(*PortalMetadata)
		}
	}
	var queuedMessages []networkid.MessageID
	queued := 0
	skippedExisting := 0
	reactionSyncs := 0
	systemEvents := 0
	// Reverse messages to process oldest first
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if lc.shouldSkipDeletedChat(chatMID, msg.ID) {
			continue
		}
		lc.cacheGroupMembersFromMessage(chatMID, msg)

		if isCallMessage(msg) && msg.ContentMetadata["GC_EVT_TYPE"] == "E" && portalMeta.hasEndedCallID(msg.ID) {
			skippedExisting++
			continue
		}

		existing, err := lc.UserLogin.Bridge.DB.Message.GetPartByID(ctx, lc.UserLogin.ID, networkid.MessageID(msg.ID), "")
		if err == nil && existing != nil {
			skippedExisting++
			if lc.queueMessageReactionSync(ctx, chatMID, msg) {
				reactionSyncs++
			}
			continue
		} else if err != nil {
			lc.UserLogin.Bridge.Log.Warn().
				Err(err).
				Str("chat_mid", chatMID).
				Str("msg_id", msg.ID).
				Msg("Failed to check whether recent message already exists")
		}

		opType := OpReceiveMessage
		if msg.From == lc.Mid {
			opType = OpSendMessage
		}
		var didQueue bool
		if ContentType(msg.ContentType) == ContentSystem {
			didQueue = lc.queueHistoricalSystemMessage(msg, int(opType))
		} else if !lc.backfillEnabled() {
			var err error
			didQueue, err = lc.queueIncomingMessage(ctx, msg, int(opType))
			if err != nil {
				lc.UserLogin.Bridge.Log.Debug().Err(err).Str("chat_mid", chatMID).Str("msg_id", msg.ID).Msg("Aborted recent-message backfill")
				return systemEvents > 0, queuedMessages
			}
		}
		if didQueue {
			queued++
			if ContentType(msg.ContentType) == ContentSystem {
				systemEvents++
			} else {
				queuedMessages = append(queuedMessages, networkid.MessageID(msg.ID))
			}
			if lc.queueMessageReactionSync(ctx, chatMID, msg) {
				reactionSyncs++
			}
		}
	}
	lc.UserLogin.Bridge.Log.Debug().
		Str("chat_mid", chatMID).
		Int("fetched", len(msgs)).
		Int("queued", queued).
		Int("system_events", systemEvents).
		Int("reaction_syncs", reactionSyncs).
		Int("skipped_existing", skippedExisting).
		Dur("duration", time.Since(start)).
		Msg("Finished recent-message backfill")
	return systemEvents > 0, queuedMessages
}

func messageBoxMap(boxes []line.MessageBox) map[string]line.MessageBox {
	byID := make(map[string]line.MessageBox, len(boxes))
	for _, box := range boxes {
		if box.ID != "" {
			byID[box.ID] = box
		}
	}
	return byID
}

func (lc *LineClient) syncChatsNow(ctx context.Context, activeBoxes map[string]line.MessageBox) {
	client, memberChatMids, existingGroups, missingGroups, _ := lc.partitionGroupChats(ctx, nil, false)
	allGroups := append(existingGroups, missingGroups...)
	lc.syncGroupChatMIDs(ctx, client, allGroups, memberChatMids, activeBoxes, nil, false, true)
}

func (lc *LineClient) partitionGroupChats(ctx context.Context, activeMap map[string]line.MessageBox, activeKnown bool) (*line.Client, map[string]struct{}, []string, []string, []string) {
	fetchedAt := time.Now()
	client, midsResp, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetAllChatMidsResponse, error) {
		return client.GetAllChatMids(true, true)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to fetch all chat mids")
		return nil, nil, nil, nil, nil
	}

	if len(midsResp.MemberChatMids) == 0 && len(midsResp.InvitedChatMids) == 0 {
		lc.setKnownMemberChatMIDs(nil, fetchedAt)
		return client, nil, nil, nil, nil
	}
	memberChatMids := lc.setKnownMemberChatMIDs(midsResp.MemberChatMids, fetchedAt)

	bridge := lc.UserLogin.Bridge
	seen := make(map[string]struct{}, len(midsResp.MemberChatMids)+len(midsResp.InvitedChatMids))
	var existingActive, missingActive, dormant []string
	classifyActive := func(mid string) {
		existingPortal, _ := bridge.GetExistingPortalByKey(ctx, networkid.PortalKey{ID: makePortalID(mid), Receiver: lc.UserLogin.ID})
		if portalHasMatrixRoom(existingPortal) {
			existingActive = append(existingActive, mid)
		} else {
			missingActive = append(missingActive, mid)
		}
	}
	for _, mid := range midsResp.MemberChatMids {
		if mid == "" {
			continue
		}
		if _, isMember := memberChatMids[mid]; !isMember {
			continue
		}
		if _, dup := seen[mid]; dup {
			continue
		}
		seen[mid] = struct{}{}
		if activeKnown && activeMap != nil {
			if _, isActive := activeMap[mid]; isActive {
				classifyActive(mid)
			} else {
				dormant = append(dormant, mid)
			}
		} else {
			classifyActive(mid)
		}
	}
	for _, mid := range midsResp.InvitedChatMids {
		if mid == "" || lc.wasSelfLeftSince(mid, fetchedAt) {
			continue
		}
		if _, dup := seen[mid]; dup {
			continue
		}
		seen[mid] = struct{}{}
		classifyActive(mid)
	}
	return client, memberChatMids, existingActive, missingActive, dormant
}

type chatOpGenKey struct {
	chat   uint64
	resync uint64
}

type groupResyncJob struct {
	chatMid            string
	portalKey          networkid.PortalKey
	deliveredID        string
	isMemberChat       bool
	createPortal       bool
	gen                chatOpGenKey
	fetchedAt          time.Time
	info               *bridgev2.ChatInfo
	checkNeedsBackfill func(context.Context, *database.Message) (bool, error)
	lastSeen           string
}

func (lc *LineClient) bumpChatOpGen(chatMid string) {
	if !isChatMID(chatMid) {
		return
	}
	lc.cacheMu.Lock()
	if lc.chatOpGen == nil {
		lc.chatOpGen = make(map[string]uint64)
	}
	lc.chatOpGen[chatMid]++
	lc.cacheMu.Unlock()
}

func (lc *LineClient) bumpChatResyncGen() {
	lc.cacheMu.Lock()
	lc.chatOpResyncGen++
	lc.cacheMu.Unlock()
}

func (lc *LineClient) chatOpGenSnapshot(chatMid string) chatOpGenKey {
	lc.cacheMu.Lock()
	snap := chatOpGenKey{
		chat:   lc.chatOpGen[chatMid],
		resync: lc.chatOpResyncGen,
	}
	lc.cacheMu.Unlock()
	return snap
}

func (lc *LineClient) refreshStaleGroupJob(ctx context.Context, job groupResyncJob, activeMap map[string]line.MessageBox, activeKnown bool) (groupResyncJob, bool) {
	freshFetchedAt := time.Now()
	freshGen := lc.chatOpGenSnapshot(job.chatMid)
	_, chatsResp, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetChatsResponse, error) {
		return client.GetChats([]string{job.chatMid}, true, true)
	})
	stillMember := lc.isKnownMemberChatMID(job.chatMid)
	if ctx.Err() != nil {
		return job, false
	}
	if err != nil {
		if stillMember && !line.IsNotAMemberError(err) {
			job.isMemberChat = true
			return job, true
		}
		return job, false
	}
	if chatsResp == nil || len(chatsResp.Chats) == 0 {
		return job, false
	}
	chat := chatsResp.Chats[0]
	var isMember, isInvitee bool
	if chat.Extra.GroupExtra != nil {
		selfID := string(lc.UserLogin.ID)
		isMember = chat.Extra.GroupExtra.MemberMids[lc.Mid] || chat.Extra.GroupExtra.MemberMids[selfID]
		isInvitee = chat.Extra.GroupExtra.InviteeMids[lc.Mid] || chat.Extra.GroupExtra.InviteeMids[selfID]
		memberMIDs := slices.AppendSeq(slices.Collect(maps.Keys(chat.Extra.GroupExtra.MemberMids)), maps.Keys(chat.Extra.GroupExtra.InviteeMids))
		if err := lc.fetchContacts(ctx, memberMIDs); err != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", job.chatMid).Msg("Failed to fetch contacts for refreshed chat")
		}
	}
	if !isMember && !isInvitee {
		if !stillMember {
			return job, false
		}
		isMember = true
	}
	if isMember && !stillMember {
		lc.cacheMu.Lock()
		if leftAt, left := lc.recentSelfLeaves[job.chatMid]; left && !leftAt.Before(freshFetchedAt) {
			lc.cacheMu.Unlock()
			return job, false
		}
		if lc.knownMemberChatMIDs == nil {
			lc.knownMemberChatMIDs = make(map[string]struct{})
		}
		lc.knownMemberChatMIDs[job.chatMid] = struct{}{}
		if lc.recentSelfJoins == nil {
			lc.recentSelfJoins = make(map[string]time.Time)
		}
		lc.recentSelfJoins[job.chatMid] = freshFetchedAt
		lc.cacheMu.Unlock()
	}
	info := lc.chatToChatInfo(ctx, &chat, true)
	if activeKnown && activeMap != nil {
		if _, isActive := activeMap[job.chatMid]; !isActive {
			info.CanBackfill = false
		}
	}
	job.info = info
	job.isMemberChat = isMember
	job.createPortal = isMember || (info.MessageRequest != nil && *info.MessageRequest)
	job.gen = freshGen
	job.fetchedAt = freshFetchedAt
	return job, true
}

func (lc *LineClient) syncGroupChatMIDs(ctx context.Context, client *line.Client, mids []string, memberChatMids map[string]struct{}, knownBoxes, activeMap map[string]line.MessageBox, activeKnown, paced bool) map[string]struct{} {
	if len(mids) == 0 {
		return nil
	}
	syncedGroups := make(map[string]struct{}, len(mids))
	backfillEnabled := lc.backfillEnabled()
	bridge := lc.UserLogin.Bridge

	chunkSize := 20
	for i := 0; i < len(mids); i += chunkSize {
		if ctx.Err() != nil {
			return syncedGroups
		}
		end := i + chunkSize
		if end > len(mids) {
			end = len(mids)
		}
		batch := mids[i:end]
		batchFetchedAt := time.Now()
		batchGens := make(map[string]chatOpGenKey, len(batch))
		for _, mid := range batch {
			batchGens[mid] = lc.chatOpGenSnapshot(mid)
		}
		var chatsResp *line.GetChatsResponse
		var err error
		client, chatsResp, err = callLineResultUsing(lc, ctx, client, func(client *line.Client) (*line.GetChatsResponse, error) {
			return client.GetChats(batch, true, true)
		})
		if err != nil {
			bridge.Log.Warn().Err(err).Msg("Failed to fetch batch of chats")
			continue
		}
		var memberMIDs []string
		for _, chat := range chatsResp.Chats {
			if chat.Extra.GroupExtra != nil {
				memberMIDs = slices.AppendSeq(memberMIDs, maps.Keys(chat.Extra.GroupExtra.MemberMids))
				memberMIDs = slices.AppendSeq(memberMIDs, maps.Keys(chat.Extra.GroupExtra.InviteeMids))
			}
		}
		if err := lc.fetchContacts(ctx, memberMIDs); err != nil {
			bridge.Log.Warn().Err(err).Msg("Failed to fetch contacts for batch of chats")
		}

		existingPortals := make(map[string]*bridgev2.Portal, len(chatsResp.Chats))
		checkBoxMIDs := make([]string, 0, len(chatsResp.Chats))
		checkBoxSet := make(map[string]struct{}, len(chatsResp.Chats))
		for _, chat := range chatsResp.Chats {
			portalKey := networkid.PortalKey{ID: makePortalID(chat.ChatMid), Receiver: lc.UserLogin.ID}
			existingPortal, err := bridge.GetExistingPortalByKey(ctx, portalKey)
			if err != nil {
				bridge.Log.Warn().Err(err).Str("chat_mid", chat.ChatMid).Msg("Failed to find existing group portal before sync")
			}
			existingPortals[chat.ChatMid] = existingPortal
			if portalHasMatrixRoom(existingPortal) {
				continue
			}
			_, isMemberChat := memberChatMids[chat.ChatMid]
			knownDeleted := lc.shouldSkipDeletedChat(chat.ChatMid, "")
			if !isMemberChat && !knownDeleted {
				continue
			}
			_, inKnownBoxes := knownBoxes[chat.ChatMid]
			if knownBoxes == nil || !inKnownBoxes || knownDeleted {
				checkBoxMIDs = append(checkBoxMIDs, chat.ChatMid)
				checkBoxSet[chat.ChatMid] = struct{}{}
			}
		}

		var checkedBoxes map[string]line.MessageBox
		var checkedBoxesErr error
		if len(checkBoxMIDs) > 0 {
			client, checkedBoxes, checkedBoxesErr = callLineResultUsing(lc, ctx, client, func(client *line.Client) (map[string]line.MessageBox, error) {
				return client.GetMessageBoxesByIDsContext(ctx, checkBoxMIDs)
			})
			if checkedBoxesErr != nil {
				bridge.Log.Warn().Err(checkedBoxesErr).Int("count", len(checkBoxMIDs)).Msg("Failed to fetch group message boxes before sync")
			} else if len(checkedBoxes) > 0 {
				lc.saveMessageBoxRemovals(ctx, slices.Collect(maps.Values(checkedBoxes)))
			}
		}

		batchJobs := make([]groupResyncJob, 0, len(chatsResp.Chats))
		for _, chat := range chatsResp.Chats {
			portalKey := networkid.PortalKey{ID: makePortalID(chat.ChatMid), Receiver: lc.UserLogin.ID}
			existingPortal := existingPortals[chat.ChatMid]
			deliveredID := ""
			if box, ok := checkedBoxes[chat.ChatMid]; ok {
				deliveredID = lastDeliveredMessageID(box)
			} else if box, ok := knownBoxes[chat.ChatMid]; ok {
				deliveredID = lastDeliveredMessageID(box)
			} else if box, ok := activeMap[chat.ChatMid]; ok {
				deliveredID = lastDeliveredMessageID(box)
			}
			if !portalHasMatrixRoom(existingPortal) {
				if _, wasChecked := checkBoxSet[chat.ChatMid]; wasChecked {
					if checkedBoxesErr != nil {
						if lc.shouldSkipDeletedChat(chat.ChatMid, "") {
							continue
						}
					} else {
						box, hasBox := checkedBoxes[chat.ChatMid]
						if hasBox && box.LastRemovedMessageID != "" && messageBoxRemoved(box) {
							continue
						}
						if lc.shouldSkipDeletedChat(chat.ChatMid, "") && (!hasBox || box.LastDeliveredMessageID == nil || lc.shouldSkipDeletedChat(chat.ChatMid, box.LastDeliveredMessageID.MessageID)) {
							continue
						}
					}
				}
			}

			info := lc.chatToChatInfo(ctx, &chat, true)
			createPortal := info.MessageRequest != nil && *info.MessageRequest
			_, isMemberChat := memberChatMids[chat.ChatMid]
			if isMemberChat {
				createPortal = true
			}
			var checkNeedsBackfill func(context.Context, *database.Message) (bool, error)
			var lastSeen string
			box, isActive := activeMap[chat.ChatMid]
			if activeKnown && activeMap != nil && !isActive {
				info.CanBackfill = false
			}
			if backfillEnabled && isActive && !lc.isUserBlocked(chat.ChatMid) {
				activeDeliveredID := lastDeliveredMessageID(box)
				if !((box.LastRemovedMessageID != "" && messageBoxRemoved(box)) || lc.shouldSkipDeletedChat(chat.ChatMid, activeDeliveredID)) {
					delivered := messageIDValue(activeDeliveredID)
					if delivered != nil && delivered.Sign() > 0 {
						checkNeedsBackfill = lc.messageBoxNeedsBackfill(*box.LastDeliveredMessageID)
						lastSeen = box.LastSeenMessageID
					}
				}
			}
			batchJobs = append(batchJobs, groupResyncJob{
				chatMid:            chat.ChatMid,
				portalKey:          portalKey,
				deliveredID:        deliveredID,
				isMemberChat:       isMemberChat,
				createPortal:       createPortal,
				gen:                batchGens[chat.ChatMid],
				fetchedAt:          batchFetchedAt,
				info:               info,
				checkNeedsBackfill: checkNeedsBackfill,
				lastSeen:           lastSeen,
			})
		}

		var syncedMu sync.Mutex
		handleJob := func(job groupResyncJob) {
			if job.isMemberChat && !lc.isKnownMemberChatMID(job.chatMid) {
				return
			}
			if lc.chatOpGenSnapshot(job.chatMid) != job.gen {
				var ok bool
				job, ok = lc.refreshStaleGroupJob(ctx, job, activeMap, activeKnown)
				if !ok {
					return
				}
			}
			if job.isMemberChat && !lc.isKnownMemberChatMID(job.chatMid) {
				return
			}
			existingPortal, _ := bridge.GetExistingPortalByKey(ctx, job.portalKey)
			if !portalHasMatrixRoom(existingPortal) && lc.shouldSkipDeletedChat(job.chatMid, job.deliveredID) {
				return
			}
			shouldCreate := func() bool {
				if lc.shouldSkipDeletedChat(job.chatMid, job.deliveredID) {
					return false
				}
				if lc.chatOpGenSnapshot(job.chatMid).resync != job.gen.resync {
					return false
				}
				if job.isMemberChat {
					return lc.isKnownMemberChatMID(job.chatMid)
				}
				return lc.isKnownMemberChatMID(job.chatMid) || !lc.wasSelfLeftSince(job.chatMid, job.fetchedAt)
			}
			evt := &simplevent.ChatResync{
				EventMeta: simplevent.EventMeta{
					Type:         bridgev2.RemoteEventChatResync,
					PortalKey:    job.portalKey,
					CreatePortal: job.createPortal,
					Timestamp:    time.Now(),
				},
				GetChatInfoFunc: func(_ context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
					hasRoom := portal != nil && portal.MXID != ""
					if lc.chatOpGenSnapshot(job.chatMid) != job.gen && hasRoom {
						return nil, nil
					}
					info := *job.info
					if hasRoom {
						info.UserLocal = nil
					} else if job.createPortal && (job.isMemberChat || lc.isKnownMemberChatMID(job.chatMid)) {
						info.MessageRequest = ptr.Ptr(false)
						lc.stripRemoteMembersFromInitialChatInfo(&info)
					}
					return &info, nil
				},
				CheckNeedsBackfillFunc: job.checkNeedsBackfill,
			}
			if paced {
				if !lc.queuePacedChatResync(ctx, evt, shouldCreate) {
					return
				}
			} else {
				bridge.QueueRemoteEvent(lc.UserLogin, &guardedChatResync{
					ChatResync:   evt,
					shouldCreate: shouldCreate,
				})
			}
			syncedMu.Lock()
			syncedGroups[job.chatMid] = struct{}{}
			syncedMu.Unlock()
			if job.checkNeedsBackfill != nil {
				lc.queueCatchUpReadReceipt(job.chatMid, job.lastSeen)
			}
		}
		if paced {
			runWorkers(ctx, startupChatSyncConcurrency, lc.connectorSyncSem(), batchJobs, handleJob)
		} else {
			for _, job := range batchJobs {
				if ctx.Err() != nil {
					return syncedGroups
				}
				handleJob(job)
			}
		}
	}
	return syncedGroups
}

func (lc *LineClient) setKnownMemberChatMIDs(mids []string, fetchedAt time.Time) map[string]struct{} {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	now := time.Now()
	for mid, leftAt := range lc.recentSelfLeaves {
		if now.Sub(leftAt) > recentSelfLeaveTTL {
			delete(lc.recentSelfLeaves, mid)
		}
	}
	for mid, joinedAt := range lc.recentSelfJoins {
		if now.Sub(joinedAt) > recentSelfLeaveTTL {
			delete(lc.recentSelfJoins, mid)
		}
	}
	next := make(map[string]struct{}, len(mids)+len(lc.recentSelfJoins))
	for _, mid := range mids {
		if !isChatMID(mid) {
			continue
		}
		if leftAt, left := lc.recentSelfLeaves[mid]; left && !leftAt.Before(fetchedAt) {
			continue
		}
		next[mid] = struct{}{}
	}
	for mid, joinedAt := range lc.recentSelfJoins {
		if isChatMID(mid) && !joinedAt.Before(fetchedAt) {
			next[mid] = struct{}{}
		}
	}
	lc.knownMemberChatMIDs = next
	return maps.Clone(next)
}

func (lc *LineClient) wasSelfLeftSince(chatMid string, since time.Time) bool {
	lc.cacheMu.Lock()
	leftAt, left := lc.recentSelfLeaves[chatMid]
	lc.cacheMu.Unlock()
	return left && !leftAt.Before(since)
}

func (lc *LineClient) recordSelfLeave(chatMid string) {
	lc.cacheMu.Lock()
	delete(lc.groupMemberCache, chatMid)
	delete(lc.knownMemberChatMIDs, chatMid)
	delete(lc.recentSelfJoins, chatMid)
	if isChatMID(chatMid) {
		if lc.recentSelfLeaves == nil {
			lc.recentSelfLeaves = make(map[string]time.Time)
		}
		lc.recentSelfLeaves[chatMid] = time.Now()
		if lc.chatOpGen == nil {
			lc.chatOpGen = make(map[string]uint64)
		}
		lc.chatOpGen[chatMid]++
	}
	lc.cacheMu.Unlock()
}

func (lc *LineClient) clearSelfLeave(chatMid string) {
	if !isChatMID(chatMid) {
		return
	}
	lc.cacheMu.Lock()
	delete(lc.recentSelfLeaves, chatMid)
	if lc.recentSelfJoins == nil {
		lc.recentSelfJoins = make(map[string]time.Time)
	}
	lc.recentSelfJoins[chatMid] = time.Now()
	if lc.knownMemberChatMIDs == nil {
		lc.knownMemberChatMIDs = make(map[string]struct{})
	}
	lc.knownMemberChatMIDs[chatMid] = struct{}{}
	if lc.chatOpGen == nil {
		lc.chatOpGen = make(map[string]uint64)
	}
	lc.chatOpGen[chatMid]++
	lc.cacheMu.Unlock()
}

func (lc *LineClient) isKnownMemberChatMID(mid string) bool {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	_, ok := lc.knownMemberChatMIDs[mid]
	return ok
}

func (lc *LineClient) getKnownMemberChatMIDs() []string {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	mids := make([]string, 0, len(lc.knownMemberChatMIDs))
	for mid := range lc.knownMemberChatMIDs {
		mids = append(mids, mid)
	}
	sort.Strings(mids)
	return mids
}

func (lc *LineClient) chatToChatInfo(ctx context.Context, chat *line.Chat, excludeFromTimeline bool) *bridgev2.ChatInfo {
	members := []bridgev2.ChatMember{
		{
			EventSender: bridgev2.EventSender{
				IsFromMe: true,
				Sender:   networkid.UserID(lc.UserLogin.ID),
			},
			Membership: event.MembershipJoin,
			PowerLevel: ptr.Ptr(0),
		},
	}

	var groupMemberMids []string
	selfInvitePending := false
	selfIsGroupMember := false
	if chat.Extra.GroupExtra != nil {
		if chat.Extra.GroupExtra.CreatorMid == lc.Mid {
			members[0].PowerLevel = ptr.Ptr(100)
		} else if isEditableGroupMID(chat.ChatMid) {
			// Matrix only allows kicking users with a lower power level than the kicker.
			members[0].PowerLevel = ptr.Ptr(1)
		}
		// If the bridge user is invited but not yet a full member of a GROUP (type 0), surface the
		// chat as a Beeper message request (Requests section) via info.MessageRequest below. The
		// gate is GROUP-only on purpose: LINE ROOMs (type 1) have no accept step — invitees are
		// auto-joined (see the invitee loop below, which also joins type-1 invitees) — so a room is
		// created as a normal joined room rather than a request. Don't mark self as
		// MembershipInvite: on Beeper an invite-membership self user is excluded from the room
		// entirely (getInitialMemberList skips non-join members), so the room would never appear.
		_, isMember := chat.Extra.GroupExtra.MemberMids[lc.Mid]
		if !isMember && chat.Type == 0 {
			if _, isInvitee := chat.Extra.GroupExtra.InviteeMids[lc.Mid]; isInvitee {
				selfInvitePending = true
			}
		}
		selfIsGroupMember = isMember && chat.Type == 0

		// Populate group member cache for fallback use when GetChats
		// returns empty MemberMids (known LINE API issue).
		allMemberMids := make([]string, 0, len(chat.Extra.GroupExtra.MemberMids))
		for m := range chat.Extra.GroupExtra.MemberMids {
			if !isUserMID(m) || lc.isOwnMID(m) {
				continue
			}
			allMemberMids = append(allMemberMids, m)
			members = append(members, bridgev2.ChatMember{
				EventSender: bridgev2.EventSender{
					Sender: makeUserID(m),
				},
				UserInfo:         lc.cachedUserInfo(m),
				Membership:       event.MembershipJoin,
				MemberEventExtra: hiddenMemberEventExtra(excludeFromTimeline),
			})
		}
		for m := range chat.Extra.GroupExtra.InviteeMids {
			if !isUserMID(m) || lc.isOwnMID(m) {
				continue
			}
			allMemberMids = append(allMemberMids, m)
			membership := event.MembershipInvite
			if chat.Type == 1 {
				membership = event.MembershipJoin
			}
			members = append(members, bridgev2.ChatMember{
				EventSender: bridgev2.EventSender{
					Sender: makeUserID(m),
				},
				UserInfo:         lc.cachedUserInfo(m),
				Membership:       membership,
				MemberEventExtra: hiddenMemberEventExtra(excludeFromTimeline),
			})
		}
		if len(allMemberMids) == 0 {
			lc.cacheGroupMembersFromRecentMessages(ctx, chat.ChatMid)
			for _, m := range lc.getCachedGroupMembers(chat.ChatMid) {
				if !isUserMID(m) || lc.isOwnMID(m) {
					continue
				}
				allMemberMids = append(allMemberMids, m)
				members = append(members, bridgev2.ChatMember{
					EventSender: bridgev2.EventSender{
						Sender: makeUserID(m),
					},
					UserInfo:         lc.cachedUserInfo(m),
					Membership:       event.MembershipJoin,
					MemberEventExtra: hiddenMemberEventExtra(excludeFromTimeline),
				})
			}
		}

		groupMemberMids = make([]string, 0, len(allMemberMids)+1)
		groupMemberMids = append(groupMemberMids, lc.Mid)
		groupMemberMids = append(groupMemberMids, allMemberMids...)
		lc.cacheGroupMemberMIDs(chat.ChatMid, groupMemberMids)
		lc.cacheMu.Lock()
		if lc.generatedGroupNameCache == nil {
			lc.generatedGroupNameCache = make(map[string]bool)
		}
		lc.cacheMu.Unlock()
	}

	name := chat.ChatName
	if chat.Extra.GroupExtra != nil && chat.Type == 1 {
		lc.cacheMu.Lock()
		generateName := lc.generatedGroupNameCache[chat.ChatMid]
		lc.cacheMu.Unlock()
		if generateName && len(groupMemberMids) > 1 {
			name = lc.generateNameFromMemberList(ctx, groupMemberMids)
		}
	}
	if name == "" && chat.Extra.GroupExtra != nil {
		name = lc.generateNameFromMemberList(ctx, groupMemberMids)
	}

	ct := database.RoomTypeGroupDM
	if chat.Extra.GroupExtra == nil {
		ct = database.RoomTypeDM
	}

	info := &bridgev2.ChatInfo{
		Type:        &ct,
		Name:        &name,
		Avatar:      lc.avatarForChat(chat),
		CanBackfill: true,
		Members: &bridgev2.ChatMemberList{
			IsFull:                     true,
			MemberMap:                  chatMemberMapFromList(members),
			ExcludeChangesFromTimeline: excludeFromTimeline,
		},
		ExcludeChangesFromTimeline: excludeFromTimeline,
	}
	if chat.Extra.GroupExtra != nil && isEditableGroupMID(chat.ChatMid) {
		info.Members.PowerLevels = lineGroupPowerLevels()
	}
	if chat.Extra.GroupExtra != nil {
		lc.setNativeMute(ctx, info, chat.ChatMid, chat.NotificationDisabled)
	}
	// GetChats can omit self from both lists, so only confirmed membership clears a request.
	if selfInvitePending {
		info.MessageRequest = ptr.Ptr(true)
	} else if selfIsGroupMember {
		info.MessageRequest = ptr.Ptr(false)
	}
	return info
}

func (lc *LineClient) generateNameFromMemberList(ctx context.Context, members []string) string {
	var names []string
	count := 0
	seen := make(map[string]struct{}, len(members))
	for _, mid := range members {
		if mid == string(lc.UserLogin.ID) || mid == lc.Mid || strings.HasPrefix(mid, "c") || strings.HasPrefix(mid, "r") {
			continue
		}
		if _, ok := seen[mid]; ok {
			continue
		}
		seen[mid] = struct{}{}
		contact := lc.getContact(ctx, mid)
		name := contact.EffectiveDisplayName()
		if name != "" && name != mid {
			names = append(names, name)
		}
		count++
		if count >= 20 {
			break
		}
	}

	finalNames := names
	if len(names) > 3 {
		finalNames = names[:3]
	}

	if len(finalNames) == 0 {
		return ""
	}

	result := strings.Join(finalNames, ", ")
	actualMemberCount := 0
	seen = make(map[string]struct{}, len(members))
	for _, m := range members {
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		if m != string(lc.UserLogin.ID) && !strings.HasPrefix(m, "c") && !strings.HasPrefix(m, "r") {
			actualMemberCount++
		}
	}
	remaining := actualMemberCount - len(finalNames)
	if remaining > 0 {
		result += fmt.Sprintf(" and %d others", remaining)
	}
	return result
}

func (lc *LineClient) getCachedGroupMembers(chatMid string) []string {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	members := lc.groupMemberCache[chatMid]
	if len(members) == 0 {
		return nil
	}
	return append([]string(nil), members...)
}

func (lc *LineClient) cacheGroupMembersFromSystemMessage(msg *line.Message) {
	if msg == nil || msg.ContentMetadata == nil {
		return
	}
	chatMid := msg.To
	if !isChatMID(chatMid) {
		return
	}
	locKey := msg.ContentMetadata["LOC_KEY"]
	switch locKey {
	case "C_GI", "C_MI", "A_MI":
		lc.addGroupMembersToCache(chatMid, midsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"])...)
	case "A_MC":
		lc.addGroupMembersToCache(chatMid, append(midsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"]), msg.From)...)
	case "C_MJ", "A_MJ":
		lc.addGroupMembersToCache(chatMid, msg.From)
	case "C_ML", "A_ML":
		lc.removeGroupMemberFromCache(chatMid, msg.From)
	case "C_MR", "A_MR":
		_, removedMID, ok := memberRemovalMIDs(msg)
		if ok {
			lc.removeGroupMemberFromCache(chatMid, removedMID)
		}
	case "C_IC":
		for _, mid := range inviteeMIDsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"]) {
			lc.removeGroupMemberFromCache(chatMid, mid)
		}
	}
}

func (lc *LineClient) cacheGroupMembersFromMessage(chatMid string, msg *line.Message) {
	if msg == nil || !isChatMID(chatMid) {
		return
	}
	if ContentType(msg.ContentType) == ContentSystem {
		lc.cacheGroupMembersFromSystemMessage(msg)
		return
	}
	if !isBridgeableContentType(msg) {
		return
	}
	lc.addGroupMembersToCache(chatMid, msg.From)
}

func (lc *LineClient) cacheGroupMembersFromRecentMessages(ctx context.Context, chatMid string) {
	if len(lc.getCachedGroupMembers(chatMid)) > 1 {
		return
	}
	_, msgs, err := callLineResult(lc, ctx, func(client *line.Client) ([]*line.Message, error) {
		return client.GetRecentMessagesV2Context(ctx, chatMid, 50)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Debug().Err(err).Str("chat_mid", chatMid).Msg("Failed to fetch recent messages for group member cache")
		return
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		lc.cacheGroupMembersFromMessage(chatMid, msgs[i])
	}
}

func midsFromSystemLocArgs(locArgs string) []string {
	fields := strings.FieldsFunc(locArgs, func(r rune) bool {
		return r == '\x1e' || r == '\x1f'
	})
	mids := make([]string, 0, len(fields))
	for _, field := range fields {
		if isUserMID(field) {
			mids = append(mids, field)
		}
	}
	return mids
}

func inviteeMIDsFromSystemLocArgs(locArgs string) []string {
	_, invitees, ok := strings.Cut(locArgs, "\x1e")
	if !ok {
		return nil
	}
	return midsFromSystemLocArgs(invitees)
}

// memberRemovalMIDs returns the actor and target encoded by LINE's C_MR/A_MR
// system records. msg.From is the member who performed the removal, while
// LOC_ARGS contains the removed member MID (and may also repeat the actor MID).
func memberRemovalMIDs(msg *line.Message) (removerMID, removedMID string, ok bool) {
	if msg == nil || !isUserMID(msg.From) || msg.ContentMetadata == nil {
		return "", "", false
	}
	removerMID = msg.From
	mids := midsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"])
	for i := len(mids) - 1; i >= 0; i-- {
		if mids[i] != removerMID {
			return removerMID, mids[i], true
		}
	}
	return "", "", false
}

func isUserMID(mid string) bool {
	return len(mid) > 1 && (mid[0] == 'U' || mid[0] == 'u')
}

func isChatMID(mid string) bool {
	if mid == "" {
		return false
	}
	lower := strings.ToLower(mid)
	return strings.HasPrefix(lower, "c") || strings.HasPrefix(lower, "r")
}

func (lc *LineClient) isOwnMID(mid string) bool {
	if mid == "" {
		return false
	}
	if mid == lc.Mid {
		return true
	}
	if lc.UserLogin != nil && lc.UserLogin.UserLogin != nil && mid == string(lc.UserLogin.ID) {
		return true
	}
	return false
}

func (lc *LineClient) eventSenderForMID(mid string) bridgev2.EventSender {
	return bridgev2.EventSender{
		Sender:   makeUserID(mid),
		IsFromMe: lc.isOwnMID(mid),
	}
}

// resolveReactionSenderMID mirrors the Chrome extension's operation handling:
// SEND_REACTION (type 139) updates the current user's reaction without a sender,
// while NOTIFIED_SEND_REACTION (type 140) always passes param3 as senderMid.
// This handler is shared by DMs and groups regardless of Letter Sealing mode.
// A missing param3 can only be inferred safely in a DM, where chatMid is the
// other user's MID. Never turn a group chat MID into a Matrix ghost.
func (lc *LineClient) resolveReactionSenderMID(opType OperationType, op line.Operation, chatMid string) string {
	if opType == OpPredefinedReaction {
		return string(lc.UserLogin.ID)
	}
	if isUserMID(op.Param3) {
		return op.Param3
	}
	if op.Param3 == "" && isUserMID(chatMid) {
		return chatMid
	}
	return ""
}

func hiddenMemberEventExtra(exclude bool) map[string]any {
	if !exclude {
		return nil
	}
	return map[string]any{beeperExcludeFromTimelineKey: true}
}

func chatMemberMapFromList(members []bridgev2.ChatMember) bridgev2.ChatMemberMap {
	memberMap := make(bridgev2.ChatMemberMap, len(members))
	for _, member := range members {
		memberMap.Set(member)
	}
	return memberMap
}

func (lc *LineClient) selfChatMember() bridgev2.ChatMember {
	return bridgev2.ChatMember{
		EventSender: bridgev2.EventSender{
			IsFromMe: true,
			Sender:   networkid.UserID(lc.UserLogin.ID),
		},
		Membership: event.MembershipJoin,
		PowerLevel: ptr.Ptr(0),
	}
}

func (lc *LineClient) isOwnChatMember(member bridgev2.ChatMember) bool {
	if member.IsFromMe {
		return true
	}
	if lc.UserLogin != nil && member.SenderLogin == lc.UserLogin.ID {
		return true
	}
	return lc.isOwnMID(string(member.Sender))
}

func (lc *LineClient) stripRemoteMembersFromInitialChatInfo(info *bridgev2.ChatInfo) {
	if info == nil || info.Members == nil {
		return
	}

	members := info.Members
	filteredMemberMap := make(bridgev2.ChatMemberMap)
	for userID, member := range members.MemberMap {
		if lc.isOwnChatMember(member) {
			filteredMemberMap[userID] = member
		}
	}
	if len(filteredMemberMap) == 0 {
		filteredMemberMap.Set(lc.selfChatMember())
	}

	filtered := &bridgev2.ChatMemberList{
		IsFull:                     false,
		CheckAllLogins:             members.CheckAllLogins,
		ExcludeChangesFromTimeline: members.ExcludeChangesFromTimeline,
		TotalMemberCount:           members.TotalMemberCount,
		OtherUserID:                members.OtherUserID,
		MemberMap:                  filteredMemberMap,
		PowerLevels:                members.PowerLevels,
	}
	info.Members = filtered
}

func (lc *LineClient) addGroupMembersToCache(chatMid string, mids ...string) bool {
	if !isChatMID(chatMid) {
		return false
	}

	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()

	if lc.groupMemberCache == nil {
		lc.groupMemberCache = make(map[string][]string)
	}

	seen := make(map[string]struct{}, len(lc.groupMemberCache[chatMid])+len(mids)+1)
	members := make([]string, 0, len(lc.groupMemberCache[chatMid])+len(mids)+1)
	appendMID := func(mid string) bool {
		if !isUserMID(mid) {
			return false
		}
		if _, ok := seen[mid]; ok {
			return false
		}
		seen[mid] = struct{}{}
		members = append(members, mid)
		return true
	}

	appendMID(lc.Mid)
	if lc.UserLogin != nil {
		appendMID(string(lc.UserLogin.ID))
	}
	for _, mid := range lc.groupMemberCache[chatMid] {
		appendMID(mid)
	}

	added := false
	for _, mid := range mids {
		if appendMID(mid) {
			added = true
		}
	}
	if len(members) > 0 {
		lc.groupMemberCache[chatMid] = members
	}
	return added
}

func (lc *LineClient) removeGroupMemberFromCache(chatMid, mid string) bool {
	if !isChatMID(chatMid) || !isUserMID(mid) {
		return false
	}

	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()

	members := lc.groupMemberCache[chatMid]
	if len(members) == 0 {
		return false
	}

	changed := false
	next := members[:0]
	for _, member := range members {
		if member == mid {
			changed = true
			continue
		}
		next = append(next, member)
	}
	if changed {
		lc.groupMemberCache[chatMid] = append([]string(nil), next...)
	}
	return changed
}

func (lc *LineClient) ensureGroupMessageSenderKnown(chatMid, senderMid string, ts time.Time) {
	if !isChatMID(chatMid) || !isUserMID(senderMid) || lc.isOwnMID(senderMid) {
		return
	}
	if !lc.addGroupMembersToCache(chatMid, senderMid) {
		return
	}
	lc.emitMemberChange(chatMid, senderMid, event.MembershipJoin, ts, true)
}

func (lc *LineClient) hiddenJoinGroupMessageSender(ctx context.Context, portal *bridgev2.Portal, chatMid, senderMid string, ts time.Time) {
	if !isChatMID(chatMid) || !isUserMID(senderMid) || lc.isOwnMID(senderMid) {
		return
	}
	lc.addGroupMembersToCache(chatMid, senderMid)
	if portal == nil || portal.MXID == "" {
		return
	}
	portal.ProcessChatInfoChange(ctx, bridgev2.EventSender{}, lc.UserLogin, &bridgev2.ChatInfoChange{
		MemberChanges: &bridgev2.ChatMemberList{
			ExcludeChangesFromTimeline: true,
			MemberMap: chatMemberMapFromList([]bridgev2.ChatMember{
				{
					EventSender:      bridgev2.EventSender{Sender: makeUserID(senderMid)},
					Membership:       event.MembershipJoin,
					MemberEventExtra: hiddenMemberEventExtra(true),
				},
			}),
		},
	}, ts)
}

func (lc *LineClient) refreshGroupsForContact(ctx context.Context, mid string) {
	type groupUpdate struct {
		chatMid       string
		members       []string
		generatedName bool
	}
	var updates []groupUpdate

	lc.cacheMu.Lock()
	for chatMid, members := range lc.groupMemberCache {
		for _, member := range members {
			if member == mid {
				updates = append(updates, groupUpdate{
					chatMid:       chatMid,
					members:       append([]string(nil), members...),
					generatedName: lc.generatedGroupNameCache[chatMid],
				})
				break
			}
		}
	}
	lc.cacheMu.Unlock()

	for _, update := range updates {
		var name *string
		if update.generatedName {
			generatedName := lc.generateNameFromMemberList(ctx, update.members)
			if generatedName != "" {
				name = &generatedName
			}
		}
		if name == nil {
			continue
		}
		portalKey := networkid.PortalKey{ID: makePortalID(update.chatMid), Receiver: lc.UserLogin.ID}
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portalKey,
				Timestamp: time.Now(),
				PreHandleWithResultFunc: func(ctx context.Context, portal *bridgev2.Portal) *bridgev2.EventHandlingResult {
					lc.cacheMu.Lock()
					generatedName := lc.generatedGroupNameCache[update.chatMid]
					lc.cacheMu.Unlock()
					if !generatedName {
						result := bridgev2.EventHandlingResultIgnored
						return &result
					}
					return nil
				},
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{
					Name: name,
				},
			},
		})
	}
}

type reconnectBackoff struct {
	delay time.Duration
}

func (b *reconnectBackoff) next() time.Duration {
	b.delay = min(max(b.delay*2, sseReconnectDelay), maxReconnectDelay)
	half := b.delay / 2
	return half + rand.N(half+1)
}

func (b *reconnectBackoff) reset() {
	b.delay = 0
}

func waitForSSEReconnect(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (lc *LineClient) pollLoop(ctx context.Context) {
	localRev, ok := lc.seedLocalRevision(ctx)
	if !ok {
		lc.wg.Done()
		return
	}
	lc.pollLoopFrom(ctx, localRev)
}

func (lc *LineClient) seedLocalRevision(ctx context.Context) (int64, bool) {
	var meta *UserLoginMetadata
	if lc.UserLogin.UserLogin != nil {
		meta, _ = lc.UserLogin.Metadata.(*UserLoginMetadata)
	}
	var savedRevAge time.Duration
	if meta != nil {
		savedRevAge = time.Since(time.UnixMilli(meta.LastOpRevisionAt))
	}
	// Only a fresh save (a deploy or restart) is resumed; replaying longer downtime would flood ops and undo the startup chat sync.
	if meta != nil && meta.OpRevision > 0 && meta.LastOpRevisionAt > 0 &&
		savedRevAge <= maxResumeRevisionAge && savedRevAge >= -maxResumeRevisionClockSkew {
		lc.UserLogin.Bridge.Log.Info().Int64("local_rev", meta.OpRevision).Dur("age", savedRevAge).Msg("Resuming operation stream from saved revision")
		return meta.OpRevision, true
	}
	_, rev, err := callLineResult(lc, ctx, func(client *line.Client) (int64, error) {
		return getLastOpRevisionWithClient(ctx, client)
	})
	if err != nil {
		if lc.isSessionInvalidated() {
			return 0, false
		}
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to get last op revision")
		return 0, true
	}
	lc.UserLogin.Bridge.Log.Info().Int64("local_rev", rev).Msg("Seeded local revision from getLastOpRevision")
	return rev, true
}

func (lc *LineClient) pollLoopFrom(ctx context.Context, localRev int64) {
	defer lc.wg.Done()

	var client *line.Client
	var meta *UserLoginMetadata
	if lc.UserLogin.UserLogin != nil {
		meta, _ = lc.UserLogin.Metadata.(*UserLoginMetadata)
	}
	lc.UserLogin.Bridge.Log.Info().Msg("Starting LINE SSE loop...")

	var savedRev int64
	if meta != nil {
		savedRev = meta.OpRevision
	}
	var savedAt time.Time
	ownsLogin := func() bool {
		return meta != nil && !lc.isSessionInvalidated() && (lc.UserLogin.Client == nil || lc.UserLogin.Client == lc)
	}
	saveRevision := func(force bool) {
		if localRev == savedRev || (!force && time.Since(savedAt) < opRevisionSaveInterval) || lc.superseded.Load() || !ownsLogin() {
			return
		}
		meta.OpRevision = localRev
		meta.LastOpRevisionAt = time.Now().UnixMilli()
		if err := lc.UserLogin.Save(ctx); err != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to save operation revision")
			return
		}
		savedRev = localRev
		savedAt = time.Now()
	}
	saveRevision(true)
	// Runs on stop (Disconnect waits for this loop) and on op handler panics, so a poison op is skipped after restart.
	var liveAt time.Time
	defer func() {
		if localRev > 0 && liveAt.After(savedAt) && ownsLogin() {
			meta.OpRevision = localRev
			meta.LastOpRevisionAt = liveAt.UnixMilli()
			if err := lc.UserLogin.Save(context.WithoutCancel(ctx)); err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to save operation revision on stop")
			}
		}
	}()

	var listenCtx context.Context
	var cancelListen context.CancelCauseFunc
	rejectedRev := int64(-1)
	var reseededAt time.Time
	sseDisconnected := false
	var backoff, requestedBackoff reconnectBackoff
	handler := func(eventType, data string) {
		if listenCtx.Err() != nil {
			return
		}
		backoff.reset()
		if eventType != "talkException" {
			liveAt = time.Now()
		}
		if eventType != line.SSEEventOpen && eventType != "reconnect" && eventType != "talkException" {
			requestedBackoff.reset()
		}
		if sseDisconnected && lc.sendSSEConnectedIfCurrent(ctx) {
			sseDisconnected = false
		}

		switch eventType {
		case line.SSEEventOpen, "ping", "connInfoRevision":
		case "reconnect":
			lc.UserLogin.Bridge.Log.Debug().Msg("LINE asked to reconnect the operation stream")
			cancelListen(errSSEReconnect)
		case "talkException":
			err := line.NewSSETalkException(data)
			lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Received talkException on the operation stream")
			if !line.IsAuthError(err) {
				// A repeat at the same revision means LINE rejects it, so re-seed instead of retrying it forever.
				if rejectedRev != localRev || time.Since(reseededAt) < maxReconnectDelay {
					rejectedRev = localRev
				} else if rev, seedErr := getLastOpRevisionWithClient(ctx, client); seedErr != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(seedErr).Msg("Failed to get last op revision after talkException")
				} else if rev > 0 && rev != localRev {
					lc.UserLogin.Bridge.Log.Info().Int64("old", localRev).Int64("new", rev).Msg("Re-seeded local revision after talkException")
					localRev = rev
					reseededAt = time.Now()
					saveRevision(true)
					lc.resyncSkippedOperations(ctx, "talk_exception")
				}
				cancelListen(errSSEReconnect)
			} else if lc.handleReceiveAuthError(ctx, client, err) {
				cancelListen(errSSEStop)
			} else {
				cancelListen(errSSEReconnect)
			}
		case "fullSync":
			lc.UserLogin.Bridge.Log.Info().Msg("Received fullSync request")

			revUpdated := false
			var fsPayload struct {
				NextRevision string `json:"nextRevision"`
			}
			var newRev int64
			if err := json.Unmarshal([]byte(data), &fsPayload); err == nil && fsPayload.NextRevision != "" {
				newRev, _ = strconv.ParseInt(fsPayload.NextRevision, 10, 64)
			}
			if newRev <= 0 {
				if rev, err := getLastOpRevisionWithClient(ctx, client); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to get last op revision for fullSync")
				} else {
					newRev = rev
				}
			}
			if newRev > 0 && newRev != localRev {
				lc.UserLogin.Bridge.Log.Info().Int64("old", localRev).Int64("new", newRev).Msg("Updating local revision from fullSync")

				localRev = newRev
				revUpdated = true
				saveRevision(true)
			}
			lc.resyncSkippedOperations(ctx, "full_sync")
			if revUpdated {
				cancelListen(errSSEResync)
			}
		case "operation":
			var op line.Operation
			if err := json.Unmarshal([]byte(data), &op); err != nil {
				lc.UserLogin.Bridge.Log.Error().Err(err).Msg("Failed to unmarshal op")
				return
			}

			prevRev := localRev
			rev, _ := op.Revision.Int64()
			if rev > localRev {
				localRev = rev
			}

			if !lc.handleOperation(ctx, op) {
				localRev = prevRev
				if ctx.Err() == nil && !lc.superseded.Load() && !lc.isSessionInvalidated() && lc.UserLogin.BridgeState != nil {
					lc.UserLogin.BridgeState.Send(status.BridgeState{
						StateEvent: status.StateUnknownError,
						Error:      "line-e2ee-init-failed",
					})
				}
				cancelListen(errSSEStop)
				return
			}
			saveRevision(false)
		default:
			lc.UserLogin.Bridge.Log.Debug().
				Str("event_type", eventType).
				Int("data_len", len(data)).
				Strs("data_shape", shape.JSON([]byte(data), 3)).
				Msg("Unhandled SSE event")
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}

		client = lc.newClient()
		listenCtx, cancelListen = context.WithCancelCause(ctx)
		err := listenSSEWithClient(client, listenCtx, localRev, handler)
		cause := context.Cause(listenCtx)
		cancelListen(nil)
		if ctx.Err() != nil || errors.Is(cause, errSSEStop) {
			return
		} else if errors.Is(cause, errSSEResync) {
			continue
		} else if errors.Is(cause, errSSEReconnect) {
			waitForSSEReconnect(ctx, requestedBackoff.next())
			continue
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			if !errors.Is(err, io.EOF) {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("SSE Disconnected")

				if line.IsSSEIdleTimeout(err) {
					if lc.handleReceiveAuthProbe(ctx) || ctx.Err() != nil {
						return
					}
				} else if line.IsAuthError(err) && lc.handleReceiveAuthError(ctx, client, err) {
					return
				}
				if !sseDisconnected && lc.sendSSEDisconnectedIfCurrent(ctx, err) {
					sseDisconnected = true
				}
			}
			waitForSSEReconnect(ctx, backoff.next())
		}
	}
}

func (lc *LineClient) resyncSkippedOperations(ctx context.Context, reason string) {
	lc.bumpChatResyncGen()
	newlyUnblocked, err := lc.refreshBlockedContacts(ctx)
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("reason", reason).Msg("Failed to refresh blocked contacts during resync")
	}
	for _, mid := range newlyUnblocked {
		lc.queueUnblockedDMRestore(ctx, mid, reason)
	}
	if ctx.Err() != nil {
		return
	}
	bgWork := lc.prepareStartupSync(ctx, !lc.backfillEnabled())
	bgWork.prefetchActive = true
	lc.scheduleBackgroundSync(ctx, bgWork)
}

// handleReceiveAuthProbe checks Talk auth independently of SSE activity. The
// caller reconnects from the existing localRev after every probe so operations
// that arrived during the check are replayed rather than skipped.
func (lc *LineClient) handleReceiveAuthProbe(ctx context.Context) bool {
	if ctx.Err() != nil || lc.isSessionInvalidated() {
		return true
	}
	if lc.superseded.Load() {
		return true
	}

	// This is only a health probe. Keep localRev unchanged so the reconnected
	// stream replays operations that arrived while the old stream was stalled.
	probeClient := lc.newClient()
	_, probeErr := getLastOpRevisionWithClient(ctx, probeClient)
	if probeErr == nil {
		return false
	}
	if ctx.Err() != nil {
		return true
	}

	if line.IsUnauthorizedStatus(probeErr) {
		return lc.handleReceiveAuthError(ctx, probeClient, probeErr)
	}

	recoveredClient, errRecover := lc.recoverSessionAfterAuthError(ctx, probeClient, probeErr)
	if errRecover != nil {
		if errors.Is(errRecover, errLineSessionInvalidated) || errors.Is(errRecover, errLineClientSuperseded) || ctx.Err() != nil {
			return true
		}
		if lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(errRecover).Msg("Failed to recover token after receive auth probe")
		}
		return false
	}
	if recoveredClient != nil {
		return false
	}
	if lc.isSessionInvalidated() {
		return true
	}

	if lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(probeErr).Msg("Receive auth probe failed; reconnecting SSE")
	}
	return false
}

// handleReceiveAuthError handles auth failures from /operation/receive. The
// receive endpoint may return only a bare 401/403, so probe getProfile to reveal
// the detailed forced-logout envelope before deciding whether recovery is safe.
func (lc *LineClient) handleReceiveAuthError(ctx context.Context, failedClient *line.Client, err error) bool {
	if lc.isLoggedOut(err) {
		recoveredClient, errRecover := lc.recoverSessionAfterAuthError(ctx, failedClient, err)
		if errRecover != nil {
			return true
		}
		return recoveredClient == nil
	}

	profileToken := lc.getAccessToken()
	if profileToken == "" && failedClient != nil {
		profileToken = failedClient.AccessToken
	}
	profileClient := lc.newAPIClient(profileToken)
	_, profileErr := getProfile(ctx, profileClient)
	if ctx.Err() != nil {
		return true
	}
	if lc.isLoggedOut(profileErr) {
		recoveredClient, errRecover := lc.recoverSessionAfterAuthError(ctx, profileClient, profileErr)
		if errRecover != nil {
			return true
		}
		return recoveredClient == nil
	}
	if profileErr == nil {
		return false
	}

	recoveredClient, errRecover := lc.recoverSessionAfterAuthError(ctx, failedClient, err)
	if recoveredClient != nil {
		return false
	}
	if errRecover == nil {
		return true
	}

	if ctx.Err() != nil || lc.isSessionInvalidated() {
		return true
	}
	if errors.Is(errRecover, errLineSessionInvalidated) || errors.Is(errRecover, errLineClientSuperseded) {
		return true
	}
	if lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(errRecover).Msg("Failed to recover session, retrying")
	}
	return false
}

func (lc *LineClient) handleOperation(ctx context.Context, op line.Operation) bool {
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() {
		return false
	}
	opType := OperationType(op.Type)

	if opType == OpPredefinedReaction || opType == OpReaction {
		if lc.consumeSentReqSeq(op.ReqSeq) {
			return true
		}
	}

	if opType == OpSendMessage {
		lc.reqSeqMu.Lock()
		_, ok := lc.sentReqSeqs[op.ReqSeq]
		if ok {
			delete(lc.sentReqSeqs, op.ReqSeq)
			lc.reqSeqMu.Unlock()
			return true
		}
		lc.reqSeqMu.Unlock()
	}

	switch opType {
	case OpBlockContact:
		mid := op.Param1
		lc.cacheMu.Lock()
		lc.blockedUsers[mid] = true
		lc.cacheMu.Unlock()
		if op.Param2 == "RECOMMEND" {
			lc.updateBlockedRecommendation(mid, true)
		}
		lc.saveBlockedContactsSnapshot(ctx)
		lc.UserLogin.Bridge.Log.Info().Str("mid", mid).Msg("Contact blocked")
		if !isChatMID(mid) {
			lc.queueUserBlocked(ctx, mid, true)
		}

	case OpUnblockContact:
		mid := op.Param1
		lc.cacheMu.Lock()
		delete(lc.blockedUsers, mid)
		lc.cacheMu.Unlock()
		lc.updateBlockedRecommendation(mid, false)
		lc.saveBlockedContactsSnapshot(ctx)
		lc.UserLogin.Bridge.Log.Info().Str("mid", mid).Msg("Contact unblocked")
		// Reattach the DM portal and, when silent batch sending is available,
		// restore its recent history without notifying for every old message.
		// A blocked contact can't have sent anything new, so notifying on unblock
		// is never useful; without batch sending, restore the empty room instead.
		lc.queueUnblockedDMRestore(ctx, mid, "op_unblock")

	case OpUpdateProfile:
		lc.wg.Add(1)
		go func() {
			defer lc.wg.Done()
			if !lc.syncRemoteProfile(ctx) {
				return
			}
			lc.resendConnectedStateIfConnected(ctx)
		}()

	case OpContactUpdate, OpNotifiedUpdateProfile:
		lc.wg.Add(1)
		go func() {
			defer lc.wg.Done()
			lc.refreshContact(context.Background(), op.Param1)
		}()

	case OpNotifiedReceivedCall:
		lc.handleIncomingCall(op)

	case OpDeleteSelfFromChat:
		lc.handleSelfLeave(op.Param1)

	case OpSendChatRemoved:
		lc.reqSeqMu.Lock()
		_, ok := lc.sentReqSeqs[op.ReqSeq]
		if ok {
			delete(lc.sentReqSeqs, op.ReqSeq)
			lc.reqSeqMu.Unlock()
			return true
		}
		lc.reqSeqMu.Unlock()
		lc.handleChatRemovedElsewhere(ctx, op)

	case OpDeleteOtherFromChat:
		lc.handleMemberLeave(op.Param1, op.Param2)

	case OpNotifiedDeleteOtherFromChat:
		removal, ok := lc.makeNotifiedMemberRemovalEvent(op)
		if !ok {
			logEvt := lc.UserLogin.Bridge.Log.Warn().Int("op_type", op.Type)
			logEvt = addOpParamShape(logEvt, "param1", op.Param1)
			logEvt = addOpParamShape(logEvt, "param2", op.Param2)
			logEvt = addOpParamShape(logEvt, "param3", op.Param3)
			logEvt.Msg("Ignoring malformed notified member removal")
			return true
		}
		if lc.isOwnMID(op.Param3) {
			lc.recordSelfLeave(op.Param1)
		} else {
			lc.bumpChatOpGen(op.Param1)
		}
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, removal)

	case OpNotifiedLeaveChat:
		lower1 := strings.ToLower(op.Param1)
		if strings.HasPrefix(lower1, "c") || strings.HasPrefix(lower1, "r") {
			lc.handleMemberLeft(op.Param1, op.Param2)
		} else {
			lc.handleMemberLeft(op.Param2, op.Param1)
		}

	case OpNotifiedJoinChat:
		lc.handleMemberJoin(op.Param1, op.Param2)

	case OpCancelInvitation:
		lc.handleMemberLeave(op.Param1, op.Param3)

	case OpAcceptChatInvitation:
		lc.clearSelfLeave(op.Param1)
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: networkid.PortalKey{ID: makePortalID(op.Param1), Receiver: lc.UserLogin.ID},
			},
			ChatInfo: &bridgev2.ChatInfo{MessageRequest: ptr.Ptr(false)},
		})

	case OpRejectChatInvitation:
		lc.recordSelfLeave(op.Param1)
		if lc.consumeSentReqSeq(op.ReqSeq) {
			return true
		}
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatDelete{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatDelete,
				PortalKey: networkid.PortalKey{ID: makePortalID(op.Param1), Receiver: lc.UserLogin.ID},
			},
			OnlyForMe: true,
		})

	case OpInviteIntoChat, OpNotifiedInviteIntoChat:
		lc.bumpChatOpGen(op.Param1)
		lc.handleInvite(ctx, op.Param1, OperationType(op.Type))

	case OpChatUpdate, OpChatUpdate2:
		lc.bumpChatOpGen(op.Param1)
		lc.UserLogin.Bridge.Log.Info().Str("chat_mid", op.Param1).Int("op_type", op.Type).Msg("Received chat update operation")
		lc.wg.Add(1)
		go func() {
			defer lc.wg.Done()
			lc.syncSingleChat(context.Background(), op)
		}()

	case OpSendChatChecked:
		lc.noteOwnRead(op.Param1, op.Param2)
		ts, _ := op.CreatedTime.Int64()
		receipt := &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventReadReceipt,
				PortalKey: networkid.PortalKey{
					ID:       makePortalID(op.Param1),
					Receiver: lc.UserLogin.ID,
				},
				Timestamp: time.UnixMilli(ts),
				Sender:    lc.eventSenderForMID(lc.Mid),
			},
			LastTarget: networkid.MessageID(op.Param2),
		}
		receipt.PreHandleFunc = func(ctx context.Context, portal *bridgev2.Portal) {
			lc.prepareReadReceiptFallback(ctx, portal, receipt)
		}
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, receipt)

	case OpReadReceipt:
		chatMID := op.Param1
		readerMID := op.Param2
		portalID := makePortalID(chatMID)
		senderID := makeUserID(readerMID)

		ts, _ := op.CreatedTime.Int64()
		receipt := &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventReadReceipt,
				PortalKey: networkid.PortalKey{
					ID:       portalID,
					Receiver: lc.UserLogin.ID,
				},
				Timestamp: time.UnixMilli(ts),
				Sender:    lc.eventSenderForMID(string(senderID)),
			},
			LastTarget: networkid.MessageID(op.Param3),
		}
		receipt.PreHandleFunc = func(ctx context.Context, portal *bridgev2.Portal) {
			lc.hiddenJoinGroupMessageSender(ctx, portal, chatMID, readerMID, time.UnixMilli(ts))
			lc.prepareReadReceiptFallback(ctx, portal, receipt)
		}
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, receipt)

	case OpUnsendLocal, OpUnsendRemote:
		chatMid := op.Param1
		msgID := op.Param2
		lc.UserLogin.Bridge.Log.Info().Str("msg_id", msgID).Str("chat_mid", chatMid).Int("op_type", op.Type).Msg("Received unsend operation")

		ts, _ := op.CreatedTime.Int64()
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.MessageRemove{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventMessageRemove,
				PortalKey: networkid.PortalKey{ID: makePortalID(chatMid), Receiver: lc.UserLogin.ID},
				Timestamp: time.UnixMilli(ts),
			},
			TargetMessage: networkid.MessageID(msgID),
		})

	case OpPredefinedReaction:
		lc.wg.Add(1)
		go func() {
			defer lc.wg.Done()

			param2, err := line.ParseReactionParam2(op.Param2)
			if err != nil {
				lc.UserLogin.Bridge.Log.Error().
					Err(err).
					Strs("param2_shape", shape.JSON([]byte(op.Param2), 3)).
					Msg("Failed to parse predefined reaction param2")
				return
			}

			// Type 139 is the "self" event - sender is always the bridge user.
			op.Param3 = lc.resolveReactionSenderMID(OpPredefinedReaction, op, param2.ChatMid)

			// Curr == nil signals a reaction removal/clear from LINE.
			if param2.Curr == nil {
				lc.UserLogin.Bridge.Log.Debug().Str("msg_id", op.Param1).Str("chat_mid", param2.ChatMid).Msg("Received reaction removal (self)")
				lc.handleReactionRemove(op, param2.ChatMid, makeUserID(string(lc.UserLogin.ID)))
				return
			}

			if param2.Curr.PredefinedReactionType != nil {
				lc.handlePredefinedReaction(ctx, op, param2.ChatMid, param2.Curr.PredefinedReactionType.Val)
			} else if param2.Curr.PaidReactionType != nil {
				lc.handlePaidReaction(ctx, op, param2)
			} else {
				lc.UserLogin.Bridge.Log.Error().
					Int("op_type", op.Type).
					Strs("param2_shape", shape.JSON([]byte(op.Param2), 3)).
					Msg("No predefined or paid reaction type found in current")
			}
		}()

	case OpReaction:
		lc.wg.Add(1)
		go func() {
			defer lc.wg.Done()

			param2, err := line.ParseReactionParam2(op.Param2)
			if err != nil {
				lc.UserLogin.Bridge.Log.Error().
					Err(err).
					Strs("param2_shape", shape.JSON([]byte(op.Param2), 3)).
					Msg("Failed to parse reaction param2")
				return
			}

			op.Param3 = lc.resolveReactionSenderMID(OpReaction, op, param2.ChatMid)
			if op.Param3 == "" {
				lc.UserLogin.Bridge.Log.Warn().
					Str("msg_id", op.Param1).
					Str("chat_mid", param2.ChatMid).
					Msg("Skipping reaction without a user sender MID")
				return
			}

			// Curr == nil signals a reaction removal/clear from LINE. The
			// payload does not carry the previous reaction type, so we don't
			// know whether the original was predefined or paid. Both variants
			// use the type 140 actor from param3, so the sender is unambiguous.
			if param2.Curr == nil {
				lc.UserLogin.Bridge.Log.Debug().Str("msg_id", op.Param1).Str("chat_mid", param2.ChatMid).Msg("Received reaction removal (other)")
				lc.handleReactionRemove(op, param2.ChatMid, makeUserID(op.Param3))
				return
			}

			// Handle predefined reactions sent via type 140 operations
			if param2.Curr.PaidReactionType == nil && param2.Curr.PredefinedReactionType != nil {
				lc.handlePredefinedReaction(ctx, op, param2.ChatMid, param2.Curr.PredefinedReactionType.Val)
				return
			}

			if param2.Curr.PaidReactionType == nil {
				lc.UserLogin.Bridge.Log.Error().
					Int("op_type", op.Type).
					Strs("param2_shape", shape.JSON([]byte(op.Param2), 3)).
					Msg("No paid reaction type found")
				return
			}

			lc.handlePaidReaction(ctx, op, param2)
		}()

	case OpSendMessage, OpReceiveMessage, OpSendContent:
		if op.Message != nil {
			isOBSMedia := isOBSMediaContentType(ContentType(op.Message.ContentType))
			if (opType == OpSendMessage && isOBSMedia) || (opType == OpSendContent && !isOBSMedia) {
				return true
			}
			chatMID := portalMIDForMessage(op.Message, op.Type)
			if lc.shouldSkipDeletedChat(chatMID, op.Message.ID) {
				return true
			}
			lc.noteActiveMessageBox(chatMID, op.Message.ID)
			if ContentType(op.Message.ContentType) == ContentSystem {
				lc.handleSystemMessage(op)
			} else if _, err := lc.queueIncomingMessage(ctx, op.Message, op.Type); err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Str("msg_id", op.Message.ID).Str("chat_mid", chatMID).Msg("Aborted incoming message handling")
				return false
			}
		}

	default:
		logEvt := lc.UserLogin.Bridge.Log.Debug().Int("op_type", op.Type)
		logEvt = addOpParamShape(logEvt, "param1", op.Param1)
		logEvt = addOpParamShape(logEvt, "param2", op.Param2)
		logEvt = addOpParamShape(logEvt, "param3", op.Param3)
		if op.Message != nil {
			logEvt = logEvt.
				Int("msg_content_type", op.Message.ContentType).
				Int("msg_to_type", op.Message.ToType).
				Int("msg_chunk_count", len(op.Message.Chunks)).
				Strs("msg_metadata_keys", shape.Keys(op.Message.ContentMetadata))
		}
		logEvt.Msg("Unhandled SSE operation")
	}
	return true
}

func addOpParamShape(evt *zerolog.Event, name, value string) *zerolog.Event {
	if value == "" {
		return evt
	}
	evt = evt.Int(name+"_len", len(value))
	trimmed := strings.TrimSpace(value)
	switch {
	case strings.HasPrefix(trimmed, "{"), strings.HasPrefix(trimmed, "["):
		evt = evt.Strs(name+"_shape", shape.JSON([]byte(trimmed), 3))
	case strings.HasPrefix(trimmed, "http://"), strings.HasPrefix(trimmed, "https://"):
		evt = evt.Str(name+"_url_shape", shape.URL(trimmed))
	}
	return evt
}

func (lc *LineClient) refreshContact(ctx context.Context, mid string) {
	lc.contactRefreshMu.Lock()
	defer lc.contactRefreshMu.Unlock()
	lc.cacheMu.Lock()
	delete(lc.contactCache, mid)
	lc.cacheMu.Unlock()
	contact := lc.getContact(ctx, mid)
	name := contact.EffectiveDisplayName()
	if name == mid {
		lc.UserLogin.Bridge.Log.Warn().Str("mid", mid).Msg("Failed to fetch updated contact")
		return
	}
	lc.UserLogin.Bridge.Log.Info().Str("mid", mid).Str("name", name).Msg("Contact updated")
	ghost, err := lc.UserLogin.Bridge.GetGhostByID(ctx, makeUserID(mid))
	if err == nil && ghost != nil {
		ghost.UpdateInfo(ctx, &bridgev2.UserInfo{
			Identifiers: []string{mid},
			Name:        &name,
			Avatar:      lc.avatarFromPicturePath(contact.PicturePath),
		})
	}
	dmType := database.RoomTypeDM
	portalKey := networkid.PortalKey{ID: makePortalID(mid), Receiver: lc.UserLogin.ID}
	existingPortal, _ := lc.UserLogin.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if portalHasMatrixRoom(existingPortal) {
		muteOnlyOnCreate := lc.UserLogin.Bridge.Config != nil && lc.UserLogin.Bridge.Config.MuteOnlyOnCreate
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: portalKey,
				Timestamp: time.Now(),
			},
			GetChatInfoFunc: func(infoCtx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
				dmInfo := &bridgev2.ChatInfo{
					Type: &dmType,
				}
				if lc.isOwnMID(mid) || (portal != nil && portal.NameIsCustom) {
					dmInfo.Name = &name
					dmInfo.Avatar = lc.avatarFromPicturePath(contact.PicturePath)
				}
				if contact.HasSettings && !muteOnlyOnCreate && portal != nil {
					if meta, ok := portal.Metadata.(*PortalMetadata); ok && meta.NativeMuted != contact.NotificationDisabled() {
						lc.setNativeMute(infoCtx, dmInfo, mid, contact.NotificationDisabled())
					}
				}
				if dmInfo.Name == nil && dmInfo.Avatar == nil && dmInfo.UserLocal == nil && dmInfo.ExtraUpdates == nil {
					return nil, nil
				}
				return dmInfo, nil
			},
		})
	}
	lc.refreshGroupsForContact(ctx, mid)
}

func (lc *LineClient) prepareReadReceiptFallback(ctx context.Context, portal *bridgev2.Portal, receipt *simplevent.Receipt) {
	targetID, ok := new(big.Int).SetString(string(receipt.LastTarget), 10)
	if !ok || targetID.Sign() < 0 {
		return
	}
	latest, err := lc.UserLogin.Bridge.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, receipt.Timestamp)
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to find read receipt fallback")
		return
	} else if latest == nil {
		return
	}
	latestID, ok := new(big.Int).SetString(string(latest.ID), 10)
	if ok && latestID.Sign() >= 0 && latestID.Cmp(targetID) <= 0 {
		receipt.Targets = []networkid.MessageID{latest.ID}
	}
}

func (lc *LineClient) handlePaidReaction(ctx context.Context, op line.Operation, param2 *line.ReactionPayload) {
	ts, _ := op.CreatedTime.Int64()
	reaction, err := lc.convertReaction(
		ctx,
		line.ReactionType{PaidReactionType: param2.Curr.PaidReactionType},
		lc.eventSenderForMID(op.Param3),
		time.UnixMilli(ts),
	)
	if err != nil {
		lc.UserLogin.Bridge.Log.Error().Err(err).Msg("Failed to prepare paid reaction icon")
		return
	}
	lc.UserLogin.Bridge.QueueRemoteEvent(
		lc.UserLogin,
		lc.liveReactionSyncEvent(op, param2.ChatMid, reaction.Sender.Sender, reaction),
	)
}

func (lc *LineClient) handlePredefinedReaction(ctx context.Context, op line.Operation, chatMid string, prt int) {
	ts, _ := op.CreatedTime.Int64()
	reaction, err := lc.convertReaction(
		ctx,
		line.ReactionType{PredefinedReactionType: prt},
		lc.eventSenderForMID(op.Param3),
		time.UnixMilli(ts),
	)
	if err != nil {
		lc.UserLogin.Bridge.Log.Error().Err(err).Int("predefined_reaction_type", prt).Msg("Failed to prepare predefined reaction icon")
		return
	}
	lc.UserLogin.Bridge.QueueRemoteEvent(
		lc.UserLogin,
		lc.liveReactionSyncEvent(op, chatMid, reaction.Sender.Sender, reaction),
	)
}

func (lc *LineClient) liveReactionSyncEvent(
	op line.Operation,
	chatMid string,
	sender networkid.UserID,
	reaction *bridgev2.BackfillReaction,
) *simplevent.ReactionSync {
	ts, _ := op.CreatedTime.Int64()
	reactions := []*bridgev2.BackfillReaction(nil)
	if reaction != nil {
		reactions = []*bridgev2.BackfillReaction{reaction}
	}
	return &simplevent.ReactionSync{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventReactionSync,
			PortalKey: networkid.PortalKey{ID: makePortalID(chatMid), Receiver: lc.UserLogin.ID},
			Timestamp: time.UnixMilli(ts),
		},
		TargetMessage: networkid.MessageID(op.Param1),
		Reactions: &bridgev2.ReactionSyncData{
			Users: map[networkid.UserID]*bridgev2.ReactionSyncUser{
				sender: {
					Reactions:       reactions,
					HasAllReactions: true,
				},
			},
			HasAllUsers: false,
		},
	}
}

// handleReactionRemove queues an authoritative empty reaction sync for the
// sender, removing both legacy empty-ID rows and stable paid/predefined reaction
// IDs without needing the previous reaction type.
func (lc *LineClient) handleReactionRemove(op line.Operation, chatMid string, sender networkid.UserID) {
	lc.UserLogin.Bridge.QueueRemoteEvent(
		lc.UserLogin,
		lc.liveReactionSyncEvent(op, chatMid, sender, nil),
	)
}

func (lc *LineClient) syncSingleChat(ctx context.Context, op line.Operation) {
	chatMid := op.Param1
	_, chatsResp, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetChatsResponse, error) {
		return client.GetChats([]string{chatMid}, true, true)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMid).Msg("Failed to fetch chat info")
		// Only emit leave if we confirm the user is definitively not a member
		if line.IsNotAMemberError(err) {
			// Confirm via GetAllChatMids before emitting leave
			isMember, isInvitee := lc.checkChatMembership(ctx, chatMid)
			if !isMember && !isInvitee {
				lc.UserLogin.Bridge.Log.Info().Str("chat_mid", chatMid).Msg("Confirmed user not in chat, emitting leave")
				lc.handleSelfLeave(chatMid)
			} else if isInvitee {
				lc.UserLogin.Bridge.Log.Info().Str("chat_mid", chatMid).Msg("User is an invitee, handling invite")
				lc.handleInviteForSelf(ctx, chatMid)
			}
		}
		return
	}
	if len(chatsResp.Chats) == 0 {
		// Chat not returned — verify before emitting leave
		isMember, isInvitee := lc.checkChatMembership(ctx, chatMid)
		if !isMember && !isInvitee {
			lc.UserLogin.Bridge.Log.Info().Str("chat_mid", chatMid).Msg("Chat no longer available, user removed, emitting leave")
			lc.handleSelfLeave(chatMid)
		} else if isInvitee {
			lc.UserLogin.Bridge.Log.Info().Str("chat_mid", chatMid).Msg("User is an invitee (empty resp), handling invite")
			lc.handleInviteForSelf(ctx, chatMid)
		}
		return
	}
	chat := chatsResp.Chats[0]

	portalKey := networkid.PortalKey{ID: makePortalID(chat.ChatMid), Receiver: lc.UserLogin.ID}
	info := &bridgev2.ChatInfo{
		Avatar: lc.avatarForChat(&chat),
	}
	if chat.Extra.GroupExtra != nil {
		lc.setNativeMute(ctx, info, chat.ChatMid, chat.NotificationDisabled)
	}

	// Use ChatInfoChange to only update avatar (and other non-name metadata).
	// Name updates are handled by handleGroupRename from contentType=18 messages,
	// which has the correct new name from LOC_ARGS.
	// No sender is set on either event to avoid ghost creation/invite issues.
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			Timestamp: time.Now(),
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: info,
		},
	})
}

// checkChatMembership calls GetAllChatMids to verify whether the bridge user
// is a member or invitee of the given chat.
func (lc *LineClient) checkChatMembership(ctx context.Context, chatMid string) (isMember, isInvitee bool) {
	_, midsResp, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetAllChatMidsResponse, error) {
		return client.GetAllChatMids(true, true)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("checkChatMembership: GetAllChatMids failed")
		return false, false
	}
	for _, mid := range midsResp.MemberChatMids {
		if mid == chatMid {
			return true, false
		}
	}
	for _, mid := range midsResp.InvitedChatMids {
		if mid == chatMid {
			return false, true
		}
	}
	return false, false
}

func (lc *LineClient) emitMemberChange(chatMid, userMid string, membership event.Membership, ts time.Time, excludeFromTimeline ...bool) {
	lc.emitMemberChangeWithSender(chatMid, userMid, membership, ts, bridgev2.EventSender{}, excludeFromTimeline...)
}

func (lc *LineClient) emitMemberChangeWithSender(
	chatMid, userMid string,
	membership event.Membership,
	ts time.Time,
	changeSender bridgev2.EventSender,
	excludeFromTimeline ...bool,
) {
	exclude := len(excludeFromTimeline) > 0 && excludeFromTimeline[0]
	portalKey := networkid.PortalKey{ID: makePortalID(chatMid), Receiver: lc.UserLogin.ID}
	member := lc.eventSenderForMID(userMid)
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, makeMemberChangeEvent(
		portalKey,
		member,
		changeSender,
		membership,
		ts,
		exclude,
	))
}

func makeMemberChangeEvent(
	portalKey networkid.PortalKey,
	member, changeSender bridgev2.EventSender,
	membership event.Membership,
	ts time.Time,
	exclude bool,
) *simplevent.ChatInfoChange {
	return &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			Sender:    changeSender,
			Timestamp: ts,
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			MemberChanges: &bridgev2.ChatMemberList{
				ExcludeChangesFromTimeline: exclude,
				MemberMap: bridgev2.ChatMemberMap{
					member.Sender: {
						EventSender:      member,
						Membership:       membership,
						MemberEventExtra: hiddenMemberEventExtra(exclude),
					},
				},
			},
		},
	}
}

func (lc *LineClient) makeSystemMemberChangesEvent(
	portalKey networkid.PortalKey,
	mids []string,
	membership event.Membership,
	ts time.Time,
) *simplevent.ChatInfoChange {
	members := make(bridgev2.ChatMemberMap, len(mids))
	for _, mid := range mids {
		sender := lc.eventSenderForMID(mid)
		members[sender.Sender] = bridgev2.ChatMember{EventSender: sender, Membership: membership}
	}
	return &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			Timestamp: ts,
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			MemberChanges: &bridgev2.ChatMemberList{MemberMap: members},
		},
	}
}

func dropLeavesOfNonMembers(ctx context.Context, portal *bridgev2.Portal, members *bridgev2.ChatMemberList) {
	if members == nil || portal.MXID == "" {
		return
	}
	var current map[id.UserID]*event.MemberEventContent
	for userID, member := range members.MemberMap {
		if member.Membership != event.MembershipLeave || member.IsFromMe {
			continue
		}
		if current == nil {
			var err error
			current, err = portal.Bridge.Matrix.GetMembers(ctx, portal.MXID)
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get room members to filter historical leaves")
				return
			}
		}
		existing, ok := current[portal.Bridge.Matrix.GhostIntent(member.Sender).GetMXID()]
		if !ok || existing.Membership == event.MembershipLeave {
			delete(members.MemberMap, userID)
		}
	}
}

func (lc *LineClient) handleSelfLeave(chatMid string) {
	selfID := string(lc.UserLogin.ID)
	lc.handleSelfLeaveWithSender(chatMid, lc.eventSenderForMID(selfID))
}

func (lc *LineClient) handleSelfLeaveWithSender(chatMid string, changeSender bridgev2.EventSender) {
	lc.forgetActiveMessageBox(chatMid, nil)
	lc.recordSelfLeave(chatMid)
	lc.emitMemberChangeWithSender(
		chatMid,
		string(lc.UserLogin.ID),
		event.MembershipLeave,
		time.Now(),
		changeSender,
	)
}

func (lc *LineClient) handleMemberLeave(chatMid, leaverMid string) {
	lc.handleMemberLeaveWithSender(chatMid, leaverMid, bridgev2.EventSender{})
}

func (lc *LineClient) handleMemberLeft(chatMid, leaverMid string) {
	lc.handleMemberLeaveWithSender(chatMid, leaverMid, lc.eventSenderForMID(leaverMid))
}

func (lc *LineClient) makeNotifiedMemberRemovalEvent(op line.Operation) (*simplevent.ChatInfoChange, bool) {
	if OperationType(op.Type) != OpNotifiedDeleteOtherFromChat ||
		!isChatMID(op.Param1) ||
		!isUserMID(op.Param2) ||
		!isUserMID(op.Param3) ||
		op.Param2 == op.Param3 {
		return nil, false
	}

	ts := time.Now()
	if timestamp, err := op.CreatedTime.Int64(); err == nil && timestamp > 0 {
		ts = time.UnixMilli(timestamp)
	}
	lc.removeGroupMemberFromCache(op.Param1, op.Param3)
	return makeMemberChangeEvent(
		networkid.PortalKey{ID: makePortalID(op.Param1), Receiver: lc.UserLogin.ID},
		lc.eventSenderForMID(op.Param3),
		lc.eventSenderForMID(op.Param2),
		event.MembershipLeave,
		ts,
		false,
	), true
}

func (lc *LineClient) handleMemberLeaveWithSender(chatMid, leaverMid string, changeSender bridgev2.EventSender) {
	lower := strings.ToLower(chatMid)
	if !strings.HasPrefix(lower, "c") && !strings.HasPrefix(lower, "r") {
		return
	}
	if leaverMid == lc.Mid || leaverMid == string(lc.UserLogin.ID) {
		lc.handleSelfLeaveWithSender(chatMid, changeSender)
		return
	}
	lc.bumpChatOpGen(chatMid)
	lc.removeGroupMemberFromCache(chatMid, leaverMid)
	lc.emitMemberChangeWithSender(chatMid, leaverMid, event.MembershipLeave, time.Now(), changeSender)
}

func (lc *LineClient) handleMemberJoin(chatMid, joinerMid string) {
	lower := strings.ToLower(chatMid)
	if !strings.HasPrefix(lower, "c") && !strings.HasPrefix(lower, "r") {
		return
	}
	if lc.isOwnMID(joinerMid) {
		lc.clearSelfLeave(chatMid)
	} else {
		lc.bumpChatOpGen(chatMid)
	}
	lc.addGroupMembersToCache(chatMid, joinerMid)
	lc.emitMemberChange(chatMid, joinerMid, event.MembershipJoin, time.Now())
}

func (lc *LineClient) handleInvite(ctx context.Context, chatMid string, opType OperationType) {
	_, chatsResp, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetChatsResponse, error) {
		return client.GetChats([]string{chatMid}, true, true)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMid).Msg("Failed to fetch chat info for invite")
		return
	}
	if len(chatsResp.Chats) == 0 || chatsResp.Chats[0].Extra.GroupExtra == nil {
		return
	}
	chat := chatsResp.Chats[0]

	// Both OpInviteIntoChat (123) and OpNotifiedInviteIntoChat (124) dispatch here. We deliberately
	// don't branch on the op number: the op→party mapping is ambiguous and GetChats sometimes omits
	// the caller from the member/invitee lists. Instead, treat the bridge user as the invitee unless
	// they're a confirmed member — a member receiving this op is the inviter or an existing member,
	// whose chat must NOT be flipped into a request. The !member check also covers the LINE quirk
	// where GetChats omits the caller entirely when they are the one being invited.
	_, selfIsMember := chat.Extra.GroupExtra.MemberMids[lc.Mid]
	lc.UserLogin.Bridge.Log.Debug().
		Int("op_type", int(opType)).
		Str("chat_mid", chatMid).
		Bool("self_is_member", selfIsMember).
		Msg("Handling chat invite")
	if !selfIsMember {
		// Bridge user was invited: create the portal as a Beeper message request.
		lc.handleInviteForSelfFromChat(ctx, &chat)
	}

	// Reflect any other pending invitees as invited members of the (now existing) portal.
	membership := event.MembershipInvite
	if chat.Type == 1 {
		membership = event.MembershipJoin
	}
	inviteeMids := make([]string, 0, len(chat.Extra.GroupExtra.InviteeMids))
	for inviteeMid := range chat.Extra.GroupExtra.InviteeMids {
		if inviteeMid == lc.Mid || inviteeMid == string(lc.UserLogin.ID) {
			continue
		}
		inviteeMids = append(inviteeMids, inviteeMid)
	}
	if len(inviteeMids) == 0 {
		return
	}
	portalKey := networkid.PortalKey{ID: makePortalID(chat.ChatMid), Receiver: lc.UserLogin.ID}
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, lc.makeSystemMemberChangesEvent(portalKey, inviteeMids, membership, time.Now()))
}

func (lc *LineClient) handleInviteForSelf(ctx context.Context, chatMid string) {
	_, chatsResp, err := callLineResult(lc, ctx, func(client *line.Client) (*line.GetChatsResponse, error) {
		return client.GetChats([]string{chatMid}, true, true)
	})
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMid).Msg("Failed to fetch invited chat info")
		return
	}
	if len(chatsResp.Chats) == 0 {
		return
	}
	lc.handleInviteForSelfFromChat(ctx, &chatsResp.Chats[0])
}

// handleInviteForSelfFromChat creates (or resyncs) the portal for a chat the bridge user has
// been invited to, flagged as a Beeper message request via chatToChatInfo.
func (lc *LineClient) handleInviteForSelfFromChat(ctx context.Context, chat *line.Chat) {
	// The bridge user is always the invitee here. Even if GetChats didn't return the bridge
	// user in InviteeMids (which happens when the LINE API doesn't include the caller in the
	// invitee list), we add them so chatToChatInfo flags the chat as a message request.
	if chat.Extra.GroupExtra != nil {
		if chat.Extra.GroupExtra.InviteeMids == nil {
			chat.Extra.GroupExtra.InviteeMids = make(line.FlexibleMidMap)
		}
		chat.Extra.GroupExtra.InviteeMids[lc.Mid] = true
		// Remove from MemberMids just in case, so the message-request flag takes precedence.
		delete(chat.Extra.GroupExtra.MemberMids, lc.Mid)
	}

	portalKey := networkid.PortalKey{ID: makePortalID(chat.ChatMid), Receiver: lc.UserLogin.ID}
	info := lc.chatToChatInfo(ctx, chat, false)
	lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    portalKey,
			CreatePortal: true,
			Timestamp:    time.Now(),
		},
		ChatInfo: info,
	})
}

func isHandledSystemMessage(msg *line.Message) bool {
	if msg == nil || ContentType(msg.ContentType) != ContentSystem || msg.ContentMetadata == nil || !isChatMID(msg.To) {
		return false
	}
	switch msg.ContentMetadata["LOC_KEY"] {
	case "C_PN":
		parts := strings.SplitN(msg.ContentMetadata["LOC_ARGS"], "\x1e", 2)
		return len(parts) == 2 && parts[1] != ""
	case "C_MJ", "A_MJ", "C_ML", "A_ML", "A_MC":
		return msg.From != ""
	case "C_MR", "A_MR":
		_, _, ok := memberRemovalMIDs(msg)
		return ok
	case "C_GI", "C_MI", "A_MI", "C_IC":
		return len(inviteeMIDsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"])) > 0
	default:
		return false
	}
}

// makeSystemMessageEvent converts a LINE contentType=18 record into the same
// chat info event used by the live SSE path. A nil event with handled=true is
// the special self-invite case, which schedules its existing portal fallback.
func (lc *LineClient) makeSystemMessageEvent(op line.Operation) (*simplevent.ChatInfoChange, bool) {
	msg := op.Message
	if !isHandledSystemMessage(msg) {
		return nil, false
	}

	locKey := msg.ContentMetadata["LOC_KEY"]
	ts := lc.parseMessageTimestamp(msg)
	portalKey := networkid.PortalKey{ID: makePortalID(msg.To), Receiver: lc.UserLogin.ID}
	switch locKey {
	case "C_PN":
		parts := strings.SplitN(msg.ContentMetadata["LOC_ARGS"], "\x1e", 2)
		newName := parts[1]
		lc.UserLogin.Bridge.Log.Debug().
			Str("new_name", newName).
			Str("chat_mid", msg.To).
			Str("from", msg.From).
			Msg("Handling group rename")
		return &simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portalKey,
				Timestamp: ts,
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{Name: &newName},
			},
		}, true
	case "C_MJ", "A_MJ":
		lc.addGroupMembersToCache(msg.To, msg.From)
		return makeMemberChangeEvent(
			portalKey,
			lc.eventSenderForMID(msg.From),
			bridgev2.EventSender{},
			event.MembershipJoin,
			ts,
			false,
		), true
	case "C_ML", "A_ML":
		lc.UserLogin.Bridge.Log.Debug().Str("loc_key", locKey).Str("chat_mid", msg.To).Str("leaver_mid", msg.From).Msg("System message: member leave")
		lc.removeGroupMemberFromCache(msg.To, msg.From)
		leaver := lc.eventSenderForMID(msg.From)
		return makeMemberChangeEvent(portalKey, leaver, leaver, event.MembershipLeave, ts, false), true
	case "C_MR", "A_MR":
		removerMID, removedMID, _ := memberRemovalMIDs(msg)
		lc.UserLogin.Bridge.Log.Debug().
			Str("loc_key", locKey).
			Str("chat_mid", msg.To).
			Str("remover_mid", removerMID).
			Str("removed_mid", removedMID).
			Msg("System message: member removed")
		lc.removeGroupMemberFromCache(msg.To, removedMID)
		return makeMemberChangeEvent(
			portalKey,
			lc.eventSenderForMID(removedMID),
			lc.eventSenderForMID(removerMID),
			event.MembershipLeave,
			ts,
			false,
		), true
	case "C_GI", "C_MI", "A_MI":
		// msg.From is the inviter. LOC_ARGS has inviterMid\x1e followed by
		// one or more invitee MIDs separated by \x1f.
		invitees := inviteeMIDsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"])
		otherInvitees := make([]string, 0, len(invitees))
		for _, inviteeMID := range invitees {
			if !lc.isOwnMID(inviteeMID) {
				otherInvitees = append(otherInvitees, inviteeMID)
				continue
			}
			// Defense-in-depth in case no invite operation arrives. Only do
			// the network fallback if a portal does not already exist.
			chatMID := msg.To
			lc.wg.Add(1)
			go func() {
				defer lc.wg.Done()
				key := networkid.PortalKey{ID: makePortalID(chatMID), Receiver: lc.UserLogin.ID}
				if portal, err := lc.UserLogin.Bridge.GetExistingPortalByKey(context.Background(), key); err == nil && portal != nil && portal.MXID != "" {
					return
				}
				lc.handleInviteForSelf(context.Background(), chatMID)
			}()
		}
		if len(otherInvitees) == 0 {
			return nil, true
		}
		return lc.makeSystemMemberChangesEvent(portalKey, otherInvitees, event.MembershipInvite, ts), true
	case "C_IC":
		invitees := inviteeMIDsFromSystemLocArgs(msg.ContentMetadata["LOC_ARGS"])
		for _, inviteeMID := range invitees {
			lc.removeGroupMemberFromCache(msg.To, inviteeMID)
		}
		return lc.makeSystemMemberChangesEvent(portalKey, invitees, event.MembershipLeave, ts), true
	case "A_MC":
		// Auto-join via call / member added. msg.From is the person added.
		lc.addGroupMembersToCache(msg.To, msg.From)
		return makeMemberChangeEvent(
			portalKey,
			lc.eventSenderForMID(msg.From),
			bridgev2.EventSender{},
			event.MembershipJoin,
			ts,
			false,
		), true
	default:
		return nil, false
	}
}

func (lc *LineClient) handleSystemMessage(op line.Operation) bool {
	systemEvent, handled := lc.makeSystemMessageEvent(op)
	if handled && op.Message != nil {
		locKey := op.Message.ContentMetadata["LOC_KEY"]
		if lc.isOwnMID(op.Message.From) && (locKey == "C_MJ" || locKey == "A_MJ" || locKey == "A_MC") {
			lc.clearSelfLeave(op.Message.To)
		} else {
			lc.bumpChatOpGen(op.Message.To)
		}
	}
	if systemEvent != nil {
		lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, systemEvent)
	} else if !handled && op.Message != nil {
		lc.UserLogin.Bridge.Log.Debug().
			Str("loc_key", op.Message.ContentMetadata["LOC_KEY"]).
			Str("chat_mid", op.Message.To).
			Strs("metadata_keys", shape.Keys(op.Message.ContentMetadata)).
			Msg("Unhandled system message LOC_KEY")
	}
	return handled
}

// queueHistoricalSystemMessage persists an invisible marker under the LINE
// message ID. The marker gives startup backfill normal database deduplication,
// while its converter applies the historical state event synchronously before
// the marker is inserted.
func (lc *LineClient) queueHistoricalSystemMessage(msg *line.Message, opType int) bool {
	if lc.shouldSkipDeletedChat(msg.To, msg.ID) {
		return false
	}
	if !isHandledSystemMessage(msg) {
		lc.UserLogin.Bridge.Log.Debug().
			Str("msg_id", msg.ID).
			Str("loc_key", msg.ContentMetadata["LOC_KEY"]).
			Strs("metadata_keys", shape.Keys(msg.ContentMetadata)).
			Msg("Skipping unsupported historical system message")
		return false
	}

	op := line.Operation{Type: opType, Message: msg, CreatedTime: msg.CreatedTime}
	portalKey := networkid.PortalKey{ID: makePortalID(msg.To), Receiver: lc.UserLogin.ID}
	result := lc.UserLogin.Bridge.QueueRemoteEvent(lc.UserLogin, &simplevent.Message[line.Operation]{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventMessage,
			PortalKey: portalKey,
			Timestamp: lc.parseMessageTimestamp(msg),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("msg_id", msg.ID).Str("loc_key", msg.ContentMetadata["LOC_KEY"])
			},
		},
		Data: op,
		ID:   networkid.MessageID(msg.ID),
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, _ bridgev2.MatrixAPI, data line.Operation) (*bridgev2.ConvertedMessage, error) {
			systemEvent, handled := lc.makeSystemMessageEvent(data)
			if !handled {
				return nil, bridgev2.ErrIgnoringRemoteEvent
			}
			if systemEvent != nil {
				change, err := systemEvent.GetChatInfoChange(ctx, portal)
				if err != nil {
					return nil, fmt.Errorf("get historical system message change: %w", err)
				}
				dropLeavesOfNonMembers(ctx, portal, change.MemberChanges)
				if change.ChatInfo != nil || change.MemberChanges == nil || len(change.MemberChanges.MemberMap) > 0 {
					portal.ProcessChatInfoChange(ctx, systemEvent.GetSender(), lc.UserLogin, change, systemEvent.GetTimestamp())
				}
			}
			return &bridgev2.ConvertedMessage{
				Parts: []*bridgev2.ConvertedMessagePart{{
					Type: event.EventMessage,
					Content: &event.MessageEventContent{
						MsgType:  event.MsgNotice,
						Mentions: &event.Mentions{},
					},
					DontBridge: true,
				}},
			}, nil
		},
	})
	return result.Success && !result.Ignored
}
