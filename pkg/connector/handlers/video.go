package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

// ConvertVideo converts a LINE video message to a Matrix video message.
func (h *Handler) ConvertVideo(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data line.Message, decryptedBody string, relatesTo *event.RelatesTo) (*bridgev2.ConvertedMessage, error) {
	if oversized := h.oversizedMediaNoticeFromMetadata(data.ContentMetadata, relatesTo); oversized != nil {
		return oversized, nil
	}

	oid := data.ContentMetadata["OID"]
	isPlainMedia := oid == ""

	if oid == "" && decryptedBody != "" && strings.Contains(decryptedBody, "OID") {
		var decryptInfo struct {
			OID         string `json:"OID"`
			KeyMaterial string `json:"keyMaterial"`
			FileName    string `json:"fileName"`
		}
		if err := json.Unmarshal([]byte(decryptedBody), &decryptInfo); err == nil && decryptInfo.OID != "" {
			oid = decryptInfo.OID
			isPlainMedia = false
		}
	}

	// For plain media, the video is stored at r/talk/m/{messageID}
	if isPlainMedia {
		oid = data.ID
	}

	if oid == "" {
		return nil, nil
	}

	sid := "emv"
	if isPlainMedia {
		sid = "m"
	}
	downloadOptions := lineOBSDownloadOptions(data.ContentMetadata, isPlainMedia)
	talkMetaMessageID := obsTalkMetaMessageID(data.ID, isPlainMedia)
	width, height := h.lineMediaInfoDimensions(data.ID, "MEDIA_CONTENT_INFO", data.ContentMetadata["MEDIA_CONTENT_INFO"])
	thumbWidth, thumbHeight := h.lineMediaInfoDimensions(data.ID, "MEDIA_THUMB_INFO", data.ContentMetadata["MEDIA_THUMB_INFO"])
	if h.GenerateDirectMediaURI != nil {
		directMedia, err := newDirectMedia(
			"video", oid, "", sid, downloadOptions, decryptedBody, data.ContentMetadata,
		)
		if err != nil {
			return nil, err
		}
		info := &event.FileInfo{Width: width, Height: height}
		if thumbWidth > 0 && portal != nil {
			if thumbnailURI, thumbnailFile, _, err := h.GenerateDirectMediaURI(ctx, portal.MXID, data.ID, directMedia.Preview()); err != nil {
				h.Log.Warn().Err(err).Str("msg_id", data.ID).Msg("Failed to generate LINE video preview URI")
			} else {
				info.ThumbnailURL = thumbnailURI
				info.ThumbnailFile = thumbnailFile
				info.ThumbnailInfo = &event.FileInfo{MimeType: "image/jpeg", Width: thumbWidth, Height: thumbHeight}
			}
		}
		if converted, err := h.generateDirectMedia(ctx, portal, data.ID, directMedia, &event.MessageEventContent{
			MsgType: event.MsgVideo, RelatesTo: relatesTo, Info: info,
		}); converted != nil || err != nil {
			return converted, err
		}
	}

	client := h.NewClient()
	dlStart := time.Now()
	videoData, err := client.DownloadOBSWithSIDOptions(ctx, oid, talkMetaMessageID, sid, downloadOptions)

	if newClient, ok := h.tryRecoverClient(ctx, client, err); ok {
		client = newClient
		videoData, err = client.DownloadOBSWithSIDOptions(ctx, oid, talkMetaMessageID, sid, downloadOptions)
	}
	h.handleFinalAuthError(ctx, client, err)

	if err != nil {
		h.Log.Warn().
			Err(err).
			Str("oid", oid).
			Str("msg_id", data.ID).
			Bool("plain_media", isPlainMedia).
			Dur("download_duration", time.Since(dlStart)).
			Msg("Failed to download video from OBS")
		return mediaDownloadFailure("Video", err, relatesTo)
	}

	videoData, err = h.decryptDownloadedMedia(videoData, decryptedBody, data.ContentMetadata, "video")
	if err != nil {
		addMediaPayloadShape(h.Log.Error().Err(err).Str("msg_id", data.ID), decryptedBody, data.ContentMetadata).
			Msg("Failed to decrypt video data")
		return nil, err
	}

	if oversized := h.oversizedMediaNotice(int64(len(videoData)), "downloaded", relatesTo); oversized != nil {
		return oversized, nil
	}

	fileName := data.ContentMetadata["FILE_NAME"]

	if fileName == "" && decryptedBody != "" && strings.Contains(decryptedBody, "fileName") {
		var decryptInfo struct {
			FileName string `json:"fileName"`
		}
		if err := json.Unmarshal([]byte(decryptedBody), &decryptInfo); err == nil && decryptInfo.FileName != "" {
			fileName = decryptInfo.FileName
		}
	}

	if fileName == "" {
		fileName = "video.mp4"
	}

	mimeType := "video/mp4"
	if strings.HasSuffix(strings.ToLower(fileName), ".webm") {
		mimeType = "video/webm"
	}

	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, videoData, fileName, mimeType)
	if err != nil {
		h.Log.Error().Err(err).Int("size_bytes", len(videoData)).Msg("Failed to upload video to Matrix")
		return nil, fmt.Errorf("failed to upload video to matrix: %w", err)
	}

	h.Log.Info().
		Str("mxc", mxc.ParseOrIgnore().String()).
		Str("file_name", fileName).
		Int("size", len(videoData)).
		Dur("download_duration", time.Since(dlStart)).
		Msg("Successfully uploaded video to Matrix")

	var duration int
	if durationStr := data.ContentMetadata["DURATION"]; durationStr != "" {
		if d, err := strconv.Atoi(durationStr); err == nil {
			duration = d
		}
	}

	videoInfo := &event.FileInfo{
		MimeType: mimeType,
		Size:     len(videoData),
		Width:    width,
		Height:   height,
	}
	previewOID, previewOptions := oid+"__ud-preview", downloadOptions
	if isPlainMedia {
		previewOID, previewOptions.TID = oid, "preview"
	}
	if thumbnail, err := client.DownloadOBSWithSIDOptions(ctx, previewOID, talkMetaMessageID, sid, previewOptions); err != nil {
		h.Log.Warn().Err(err).Str("msg_id", data.ID).Msg("Failed to download LINE video preview")
	} else if thumbnail, err = h.decryptDownloadedMedia(thumbnail, decryptedBody, data.ContentMetadata, "video preview"); err != nil {
		h.Log.Warn().Err(err).Str("msg_id", data.ID).Msg("Failed to decrypt LINE video preview")
	} else if thumbnailURL, thumbnailFile, err := intent.UploadMedia(ctx, portal.MXID, thumbnail, "thumbnail.jpg", "image/jpeg"); err != nil {
		h.Log.Warn().Err(err).Str("msg_id", data.ID).Msg("Failed to upload LINE video preview")
	} else {
		videoInfo.ThumbnailURL = thumbnailURL
		videoInfo.ThumbnailFile = thumbnailFile
		videoInfo.ThumbnailInfo = &event.FileInfo{MimeType: "image/jpeg", Size: len(thumbnail), Width: thumbWidth, Height: thumbHeight}
	}
	if duration > 0 {
		videoInfo.Duration = duration
	}

	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType:   event.MsgVideo,
					Body:      fileName,
					URL:       mxc,
					File:      file,
					Info:      videoInfo,
					RelatesTo: relatesTo,
				},
			},
		},
	}, nil
}
