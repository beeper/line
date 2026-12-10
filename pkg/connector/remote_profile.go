package connector

import (
	"context"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/beeper/line/pkg/line"
)

func (lc *LineClient) syncRemoteProfile(ctx context.Context) bool {
	lc.remoteProfileMu.Lock()
	defer lc.remoteProfileMu.Unlock()
	client, profile, err := callLineResult(lc, ctx, func(client *line.Client) (*line.Profile, error) {
		return client.GetProfileContext(ctx)
	})
	if err != nil || profile == nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to fetch own LINE profile")
		return false
	}
	mid := lc.midOrFallback()
	lc.setCachedContact(mid, line.Contact{Mid: mid, DisplayName: profile.DisplayName, PicturePath: profile.PicturePath})

	oldProfile := lc.UserLogin.RemoteProfile
	remoteProfile := status.RemoteProfile{
		Name:     oldProfile.Name,
		Username: profile.UserID,
		Email:    oldProfile.Email,
		Avatar:   oldProfile.Avatar,
	}
	if profile.DisplayName != "" {
		remoteProfile.Name = profile.DisplayName
	}
	_, settings, err := callLineResultUsing(lc, ctx, client, func(client *line.Client) (*line.Settings, error) {
		return client.GetSettingsContext(ctx)
	})
	if err != nil || settings == nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to fetch own LINE settings")
	} else if settings.IdentityProvider == line.IdentityProviderLINE {
		remoteProfile.Email = settings.IdentityIdentifier
	} else {
		remoteProfile.Email = ""
	}
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() {
		return false
	}
	ghost, err := lc.UserLogin.Bridge.GetGhostByID(ctx, makeUserID(mid))
	if err != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to get own LINE ghost")
	} else if ghost != nil {
		info := &bridgev2.UserInfo{
			Identifiers: []string{mid},
			Avatar:      lc.avatarFromPicturePath(profile.PicturePath),
		}
		if profile.DisplayName != "" {
			info.Name = &profile.DisplayName
		}
		ghost.UpdateInfo(ctx, info)
		remoteProfile.Avatar = ghost.AvatarMXC
	}
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() {
		return false
	}

	changed := false
	if remoteProfile.Name != "" && lc.UserLogin.RemoteName != remoteProfile.Name {
		lc.UserLogin.RemoteName = remoteProfile.Name
		changed = true
	}
	if oldProfile != remoteProfile {
		lc.UserLogin.RemoteProfile = remoteProfile
		changed = true
	}
	if changed {
		if err := lc.UserLogin.Save(ctx); err != nil {
			lc.UserLogin.Bridge.Log.Err(err).Msg("Failed to save LINE remote profile")
		}
	}
	return changed
}

func (lc *LineClient) resendConnectedStateIfConnected(ctx context.Context) {
	lc.recoverMu.Lock()
	defer lc.recoverMu.Unlock()
	lc.missingE2EEKeyMu.Lock()
	defer lc.missingE2EEKeyMu.Unlock()
	if ctx.Err() != nil || lc.superseded.Load() || lc.isSessionInvalidated() || lc.missingE2EEKeyMarked || !lc.hasAccessToken() || lc.UserLogin.BridgeState == nil {
		return
	}
	if lc.UserLogin.BridgeState.GetPrevUnsent().StateEvent != status.StateConnected {
		return
	}
	lc.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateConnected,
	})
}
