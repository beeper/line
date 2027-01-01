package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/disintegration/imaging"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/ptr"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

var (
	_ bridgev2.RoomNameHandlingNetworkAPI   = (*LineClient)(nil)
	_ bridgev2.RoomAvatarHandlingNetworkAPI = (*LineClient)(nil)
)

const (
	maxLineGroupNameLength = 50
	maxLineGroupPictureDim = 1280
)

var (
	errGroupNameEmpty   = errors.New("LINE group names can't be empty")
	errGroupNameTooLong = fmt.Errorf("LINE group names can be at most %d characters", maxLineGroupNameLength)
	errNotEditableChat  = errors.New("LINE doesn't support changing this chat's name or photo")
)

func isEditableGroupMID(mid string) bool {
	return isChatMID(mid) && !isLegacyRoomMID(mid)
}

func isLegacyRoomMID(mid string) bool {
	return strings.HasPrefix(strings.ToLower(mid), "r")
}

func lineGroupPowerLevels() *bridgev2.PowerLevelOverrides {
	return &bridgev2.PowerLevelOverrides{
		Events: map[event.Type]int{
			event.StateRoomName:   0,
			event.StateRoomAvatar: 0,
		},
		Kick:        ptr.Ptr(1),
		RoomMention: ptr.Ptr(0),
	}
}

func (lc *LineClient) updateChatAttribute(ctx context.Context, chatMid string, attribute int, mutate func(*line.Chat)) error {
	_, err := lc.callLine(ctx, func(client *line.Client) error {
		resp, err := client.GetChatsContext(ctx, []string{chatMid}, true, true)
		if err != nil {
			return err
		}
		if len(resp.Chats) == 0 {
			return errors.New("chat not found")
		}
		chat := resp.Chats[0]
		mutate(&chat)
		return client.UpdateChat(ctx, int64(lc.nextUntrackedReqSeq()), chat, attribute)
	})
	return err
}

func (lc *LineClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	chatMid := string(msg.Portal.ID)
	if !isEditableGroupMID(chatMid) {
		return false, errNotEditableChat
	}
	name := strings.TrimSpace(msg.Content.Name)
	if name == "" {
		return false, errGroupNameEmpty
	} else if len(utf16.Encode([]rune(name))) > maxLineGroupNameLength {
		return false, errGroupNameTooLong
	}
	if err := lc.updateChatAttribute(ctx, chatMid, line.ChatAttributeName, func(chat *line.Chat) {
		chat.ChatName = name
	}); err != nil {
		return false, wrapSendError(err)
	}
	lc.cacheMu.Lock()
	delete(lc.generatedGroupNameCache, chatMid)
	lc.cacheMu.Unlock()
	lc.bumpChatOpGen(chatMid)
	msg.Portal.Name = name
	msg.Portal.NameSet = true
	return true, nil
}

func (lc *LineClient) HandleMatrixRoomAvatar(ctx context.Context, msg *bridgev2.MatrixRoomAvatar) (bool, error) {
	chatMid := string(msg.Portal.ID)
	if !isEditableGroupMID(chatMid) {
		return false, errNotEditableChat
	}
	if msg.Content.URL == "" && msg.Content.MSC3414File == nil {
		if err := lc.updateChatAttribute(ctx, chatMid, line.ChatAttributePictureStatus, func(chat *line.Chat) {
			chat.PicturePath = ""
		}); err != nil {
			return false, wrapSendError(err)
		}
		lc.bumpChatOpGen(chatMid)
		msg.Portal.AvatarID = ""
		msg.Portal.AvatarMXC = ""
		msg.Portal.AvatarHash = [32]byte{}
		msg.Portal.AvatarSet = true
		return true, nil
	}

	avatarURL := msg.Content.URL
	if msg.Content.MSC3414File != nil {
		avatarURL = msg.Content.MSC3414File.URL
	}
	data, err := lc.UserLogin.Bridge.Bot.DownloadMedia(ctx, avatarURL, msg.Content.MSC3414File)
	if err != nil {
		return false, fmt.Errorf("failed to download avatar: %w", err)
	}
	var mimeType string
	if msg.Content.Info != nil {
		mimeType = msg.Content.Info.MimeType
	}
	jpegData, err := convertGroupPicture(ctx, data, mimeType)
	if err != nil {
		return false, fmt.Errorf("failed to convert avatar: %w", err)
	}
	var picturePath string
	_, err = lc.callLine(ctx, func(client *line.Client) error {
		if err := client.UploadChatPicture(ctx, chatMid, jpegData, "image/jpeg"); err != nil {
			return err
		}
		chats, err := client.GetChats([]string{chatMid}, false, false)
		if err == nil && len(chats.Chats) > 0 {
			picturePath = chats.Chats[0].PicturePath
		}
		return nil
	})
	if err != nil {
		return false, wrapSendError(err)
	}
	lc.bumpChatOpGen(chatMid)
	lc.clearMissingAvatarForChat(ctx, chatMid, picturePath)
	msg.Portal.AvatarID = networkid.AvatarID(picturePath)
	msg.Portal.AvatarMXC = avatarURL
	msg.Portal.AvatarHash = sha256.Sum256(data)
	msg.Portal.AvatarSet = true
	return true, nil
}

func convertGroupPicture(ctx context.Context, data []byte, mimeType string) ([]byte, error) {
	if len(data) > lineMediaSizeLimits[event.MsgImage] {
		return nil, errors.New("group photo exceeds LINE's image size limit")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if isHEIFData(data) {
		converted, err := convertHEICToJPEG(ctx, data)
		if err != nil {
			return nil, err
		}
		data = converted
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		if !ffmpeg.Supported() {
			return nil, err
		}
		converted, convErr := ffmpeg.ConvertBytes(ctx, data, ".png",
			[]string{"-max_pixels", fmt.Sprint(maxLineImagePixels)},
			[]string{"-frames:v", "1", "-vf", "scale=1280:1280:force_original_aspect_ratio=decrease"}, mimeType)
		if convErr != nil {
			return nil, fmt.Errorf("%w (ffmpeg: %w)", err, convErr)
		}
		data = converted
		if config, _, err = image.DecodeConfig(bytes.NewReader(data)); err != nil {
			return nil, err
		}
	}
	if !lineImageSizeAllowed(config.Width, config.Height) {
		return nil, errors.New("group photo has too many pixels")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, errors.New("image has no pixels")
	}
	if width > maxLineGroupPictureDim || height > maxLineGroupPictureDim {
		if width >= height {
			width, height = maxLineGroupPictureDim, max(1, height*maxLineGroupPictureDim/width)
		} else {
			width, height = max(1, width*maxLineGroupPictureDim/height), maxLineGroupPictureDim
		}
	}
	flat := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(flat, flat.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.CatmullRom.Scale(flat, flat.Bounds(), img, bounds, draw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, flat, &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
