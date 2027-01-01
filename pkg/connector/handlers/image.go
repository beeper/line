package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"mime"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/util/exmime"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

// ConvertImage converts a LINE image message to a Matrix image message.
func (h *Handler) ConvertImage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data line.Message, decryptedBody string, relatesTo *event.RelatesTo) (*bridgev2.ConvertedMessage, error) {
	if oversized := h.oversizedMediaNoticeFromMetadata(data.ContentMetadata, relatesTo); oversized != nil {
		return oversized, nil
	}

	downloadSource := lineImageDownloadSource(data)
	if downloadSource.publicPath == "" && downloadSource.oid == "" {
		return nil, nil
	}

	mediaCategory := lineMediaCategory(data.ContentMetadata)
	downloadOptions := lineOBSDownloadOptions(data.ContentMetadata, downloadSource.isPlainMedia)
	talkMetaMessageID := obsTalkMetaMessageID(data.ID, downloadSource.isPlainMedia)
	sid := "emi"
	if downloadSource.isPlainMedia {
		sid = "m"
	} else if downloadSource.publicPath != "" {
		sid = ""
	}
	width, height := h.lineMediaInfoDimensions(data.ID, "MEDIA_CONTENT_INFO", data.ContentMetadata["MEDIA_CONTENT_INFO"])
	if h.GenerateDirectMediaURI != nil {
		directMedia, err := newDirectMedia(
			"image", downloadSource.oid, downloadSource.publicPath, sid, downloadOptions,
			decryptedBody, data.ContentMetadata,
		)
		if err != nil {
			return nil, err
		}
		if converted, err := h.generateDirectMedia(ctx, portal, data.ID, directMedia, &event.MessageEventContent{
			MsgType: event.MsgImage, RelatesTo: relatesTo, Info: &event.FileInfo{Width: width, Height: height},
		}); converted != nil || err != nil {
			return converted, err
		}
	}

	client := h.NewClient()
	var imgData []byte
	var err error
	dlStart := time.Now()
	h.Log.Debug().
		Str("oid", downloadSource.oid).
		Str("msg_id", data.ID).
		Str("tid", downloadOptions.TID).
		Str("media_category", mediaCategory).
		Bool("has_obs_pop", downloadOptions.OBSPop != "").
		Bool("plain_media", downloadSource.isPlainMedia).
		Bool("public_resource", downloadSource.publicPath != "").
		Msg("Downloading image from LINE OBS")
	if downloadSource.publicPath != "" {
		imgData, err = client.DownloadOBSPublicResource(ctx, downloadSource.publicPath)
	} else if downloadSource.isPlainMedia {
		imgData, err = client.DownloadOBSWithSIDOptions(ctx, downloadSource.oid, talkMetaMessageID, "m", downloadOptions)
	} else {
		imgData, err = client.DownloadOBSWithOptions(ctx, downloadSource.oid, talkMetaMessageID, downloadOptions)
	}

	// Refresh token if we get a 401
	if downloadSource.publicPath == "" {
		if newClient, ok := h.tryRecoverClient(ctx, client, err); ok {
			client = newClient
			if downloadSource.isPlainMedia {
				imgData, err = client.DownloadOBSWithSIDOptions(ctx, downloadSource.oid, talkMetaMessageID, "m", downloadOptions)
			} else {
				imgData, err = client.DownloadOBSWithOptions(ctx, downloadSource.oid, talkMetaMessageID, downloadOptions)
			}
		}
		h.handleFinalAuthError(ctx, client, err)
	}
	downloadDuration := time.Since(dlStart)

	if err != nil {
		logErr := err
		if downloadSource.publicPath != "" {
			logErr = line.UnwrapURLError(err)
		}
		logEvt := h.Log.Warn().
			Err(logErr).
			Str("oid", downloadSource.oid).
			Str("msg_id", data.ID).
			Bool("plain_media", downloadSource.isPlainMedia).
			Bool("public_resource", downloadSource.publicPath != "").
			Dur("download_duration", downloadDuration)
		if downloadSource.publicPath != "" {
			logEvt = logEvt.Str("public_url_shape", shape.URL(downloadSource.publicPath))
		}
		logEvt.Msg("Failed to download image from OBS")
		return mediaDownloadFailure("Image", logErr, relatesTo)
	}

	// Decrypt encrypted media before it can reach Matrix.
	decryptStart := time.Now()
	imgData, err = h.decryptDownloadedMedia(imgData, decryptedBody, data.ContentMetadata, "image")
	decryptDuration := time.Since(decryptStart)
	if err != nil {
		addMediaPayloadShape(
			h.Log.Error().
				Err(err).
				Str("msg_id", data.ID).
				Dur("download_duration", downloadDuration).
				Dur("decrypt_duration", decryptDuration),
			decryptedBody,
			data.ContentMetadata,
		).Msg("Failed to decrypt image data")
		return nil, err
	}

	if oversized := h.oversizedMediaNotice(int64(len(imgData)), "downloaded", relatesTo); oversized != nil {
		return oversized, nil
	}

	fileName, mimeType := lineImageType(data.ContentMetadata)
	if sniffed := http.DetectContentType(imgData); strings.HasPrefix(sniffed, "image/") {
		fileName, mimeType = imageTypeForMime(sniffed)
	}
	if config, _, err := image.DecodeConfig(bytes.NewReader(imgData)); err == nil {
		width, height = config.Width, config.Height
	}

	// Upload to Matrix
	uploadStart := time.Now()
	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, imgData, fileName, mimeType)
	uploadDuration := time.Since(uploadStart)
	if err != nil {
		h.Log.Error().
			Err(err).
			Int("size_bytes", len(imgData)).
			Dur("download_duration", downloadDuration).
			Dur("decrypt_duration", decryptDuration).
			Dur("upload_duration", uploadDuration).
			Msg("Failed to upload image to Matrix")
		return nil, fmt.Errorf("failed to upload image to matrix: %w", err)
	}

	matrixMediaURL := string(mxc)
	if file != nil && file.URL != "" {
		matrixMediaURL = string(file.URL)
	}

	h.Log.Info().
		Str("matrix_media_url", matrixMediaURL).
		Int("size", len(imgData)).
		Dur("download_duration", downloadDuration).
		Dur("decrypt_duration", decryptDuration).
		Dur("upload_duration", uploadDuration).
		Msg("Successfully uploaded image to Matrix")

	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType: event.MsgImage,
					Body:    fileName,
					URL:     mxc,
					File:    file,
					Info: &event.FileInfo{
						MimeType: mimeType,
						Size:     len(imgData),
						Width:    width,
						Height:   height,
					},
					RelatesTo: relatesTo,
				},
			},
		},
	}, nil
}

type imageDownloadSource struct {
	publicPath   string
	oid          string
	isPlainMedia bool
}

func lineImageDownloadSource(data line.Message) imageDownloadSource {
	if publicPath := data.ContentMetadata["DOWNLOAD_URL"]; publicPath != "" {
		return imageDownloadSource{publicPath: publicPath}
	}

	oid := data.ContentMetadata["OID"]
	if oid != "" {
		return imageDownloadSource{oid: oid}
	}

	// For plain media, the image is stored at r/talk/m/{messageID}.
	return imageDownloadSource{oid: data.ID, isPlainMedia: true}
}

func lineMediaCategory(metadata map[string]string) string {
	if metadata == nil || metadata["MEDIA_CONTENT_INFO"] == "" {
		return ""
	}

	var info struct {
		Category string `json:"category"`
	}
	if err := json.Unmarshal([]byte(metadata["MEDIA_CONTENT_INFO"]), &info); err != nil {
		return ""
	}

	return info.Category
}

func (h *Handler) lineMediaInfoDimensions(msgID, field, raw string) (width, height int) {
	if raw == "" {
		return 0, 0
	}
	var info struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		h.Log.Debug().
			Err(err).
			Str("msg_id", msgID).
			Str("metadata_field", field).
			Strs("value_shape", shape.JSON([]byte(raw), 2)).
			Msg("Failed to parse LINE media info metadata")
		return 0, 0
	}
	if info.Width > 0 && info.Height > 0 {
		return info.Width, info.Height
	}
	return 0, 0
}

func lineImageType(metadata map[string]string) (fileName, mimeType string) {
	var info struct {
		Extension string `json:"extension"`
	}
	_ = json.Unmarshal([]byte(metadata["MEDIA_CONTENT_INFO"]), &info)
	return imageTypeForMime(mime.TypeByExtension("." + strings.ToLower(info.Extension)))
}

func imageTypeForMime(mimeType string) (string, string) {
	if !strings.HasPrefix(mimeType, "image/") {
		mimeType = "image/jpeg"
	}
	return "image" + exmime.ExtensionFromMimetype(mimeType), mimeType
}

func lineOBSDownloadOptions(metadata map[string]string, isPlainMedia bool) line.OBSDownloadOptions {
	opts := line.OBSDownloadOptions{
		OBSPop: metadata["OBS_POP"],
	}
	if isPlainMedia && lineMediaCategory(metadata) == "original" {
		opts.TID = "original"
	}
	return opts
}
