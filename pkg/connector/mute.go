package connector

import (
	"context"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

type PortalMetadata struct {
	callMu                  sync.RWMutex
	NativeMuted             bool     `json:"native_muted,omitempty"`
	ActiveCallMessageID     string   `json:"active_call_message_id,omitempty"`
	ActiveCallIsGroup       bool     `json:"active_call_is_group,omitempty"`
	ActiveCallTimestamp     int64    `json:"active_call_timestamp,omitempty"`
	LastDirectCallTimestamp int64    `json:"last_direct_call_timestamp,omitempty"`
	EndedCallIDs            []string `json:"ended_call_ids,omitempty"`
}

func nativeMutedUntil(muted bool) time.Time {
	if muted {
		return event.MutedForever
	}
	return bridgev2.Unmuted
}

// setNativeMute only applies LINE's mute state when it differs from the last one
// LINE reported, so resyncs don't clear a mute set in Beeper. Existing rooms are
// compared and muted inside the portal event loop so queued updates can't race.
func (lc *LineClient) setNativeMute(ctx context.Context, info *bridgev2.ChatInfo, chatMid string, muted bool) {
	if strings.HasPrefix(strings.ToLower(chatMid), "r") {
		return
	}
	portalKey := networkid.PortalKey{ID: makePortalID(chatMid), Receiver: lc.UserLogin.ID}
	portal, err := lc.UserLogin.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMid).Msg("Failed to get portal for mute sync")
		return
	}
	if portal == nil || portal.MXID == "" {
		mutedUntil := nativeMutedUntil(muted)
		info.UserLocal = &bridgev2.UserLocalPortalInfo{MutedUntil: &mutedUntil}
	}
	login := lc.UserLogin
	info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*PortalMetadata)
		if meta.NativeMuted == muted {
			return false
		}
		if portal.MXID != "" && !portal.Bridge.Config.MuteOnlyOnCreate {
			dp := login.User.DoublePuppet(ctx)
			if dp == nil {
				return false
			} else if err := dp.MuteRoom(ctx, portal.MXID, nativeMutedUntil(muted)); err != nil {
				login.Log.Err(err).Str("chat_mid", chatMid).Msg("Failed to apply LINE mute")
				return false
			}
		}
		meta.NativeMuted = muted
		return true
	})
}
