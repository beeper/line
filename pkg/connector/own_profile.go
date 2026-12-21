package connector

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf16"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/line/pkg/line"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*LineClient)(nil)

// maxLineDisplayNameLength is the limit LINE's clients enforce on the own
// display name, in UTF-16 code units.
const maxLineDisplayNameLength = 20

var (
	errProfileNameEmpty   = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("LINE display names can't be empty"))
	errProfileNameTooLong = bridgev2.RespError(mautrix.MInvalidParam.WithMessage(fmt.Sprintf("LINE display names can be at most %d characters", maxLineDisplayNameLength)))
	// LINE's clients remove the profile picture with a call that hasn't been
	// confirmed for this client yet, so removal is refused rather than guessed.
	errProfilePictureRemoval = bridgev2.RespError(mautrix.MUnrecognized.WithMessage("Removing the LINE profile picture isn't supported yet"))
)

// lineProfileWriter is what UpdateProfile needs from Matrix and LINE, so the
// order of the steps can be tested without a live session.
type lineProfileWriter struct {
	download   func(ctx context.Context, uri id.ContentURIString) ([]byte, error)
	setName    func(ctx context.Context, name string) error
	setPicture func(ctx context.Context, jpeg []byte) error
}

// UpdateProfile changes the logged-in user's own LINE display name and/or
// profile picture (POST /v3/profile and the set-profile command).
func (lc *LineClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	err := applyLineProfileUpdate(ctx, params, lineProfileWriter{
		download: func(ctx context.Context, uri id.ContentURIString) ([]byte, error) {
			return lc.UserLogin.Bridge.Bot.DownloadMedia(ctx, uri, nil)
		},
		setName: func(ctx context.Context, name string) error {
			_, err := lc.callLine(ctx, func(client *line.Client) error {
				return client.UpdateProfileAttributesContext(ctx, int64(lc.nextUntrackedReqSeq()), map[int]string{
					line.ProfileAttributeDisplayName: name,
				})
			})
			return err
		},
		setPicture: func(ctx context.Context, jpeg []byte) error {
			_, err := lc.callLine(ctx, func(client *line.Client) error {
				return client.UploadProfilePicture(ctx, lc.midOrFallback(), jpeg, "image/jpeg")
			})
			return err
		},
	})
	if err != nil {
		return err
	}
	// LINE also sends op UPDATE_PROFILE, but refresh now so the remote profile
	// and the own ghost show the change when the request returns.
	if lc.syncRemoteProfile(ctx) {
		lc.resendConnectedStateIfConnected(ctx)
	}
	return nil
}

func applyLineProfileUpdate(ctx context.Context, params *bridgev2.ProfileUpdateParams, w lineProfileWriter) error {
	if params == nil || (params.Name == nil && params.Avatar == nil) {
		return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("A name or avatar is required"))
	}
	var name string
	if params.Name != nil {
		name = strings.TrimSpace(*params.Name)
		if name == "" {
			return errProfileNameEmpty
		} else if len(utf16.Encode([]rune(name))) > maxLineDisplayNameLength {
			return errProfileNameTooLong
		}
	}
	// Fetch and convert the picture before changing anything on LINE, so a
	// bad image doesn't leave a half-applied update behind.
	var picture []byte
	if params.Avatar != nil {
		if *params.Avatar == "" {
			return errProfilePictureRemoval
		}
		if _, err := params.Avatar.Parse(); err != nil {
			return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Avatar must be an MXC URI"))
		}
		data, err := w.download(ctx, *params.Avatar)
		if err != nil {
			return fmt.Errorf("failed to download avatar: %w", err)
		}
		picture, err = convertLinePicture(ctx, data, "")
		if err != nil {
			return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Couldn't read the picture: " + err.Error()))
		}
	}
	if params.Name != nil {
		if err := w.setName(ctx, name); err != nil {
			return wrapLineRespError(fmt.Errorf("failed to update LINE display name: %w", err))
		}
	}
	if picture != nil {
		if err := w.setPicture(ctx, picture); err != nil {
			return wrapLineRespError(fmt.Errorf("failed to upload LINE profile picture: %w", err))
		}
	}
	return nil
}
