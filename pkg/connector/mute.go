package connector

import (
	"context"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

type PortalMetadata struct {
	NativeMuted bool `json:"native_muted,omitempty"`
}

// setNativeMute only sends LINE's mute state when it differs from the last one
// LINE reported, so resyncs don't clear a mute set in Beeper.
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
	if portal == nil || portal.MXID == "" || portal.Metadata.(*PortalMetadata).NativeMuted != muted {
		mutedUntil := bridgev2.Unmuted
		if muted {
			mutedUntil = event.MutedForever
		}
		info.UserLocal = &bridgev2.UserLocalPortalInfo{MutedUntil: &mutedUntil}
	}
	info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*PortalMetadata)
		changed := meta.NativeMuted != muted
		meta.NativeMuted = muted
		return changed
	})
}
