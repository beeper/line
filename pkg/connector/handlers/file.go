package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

// ConvertFile converts a LINE file message to a Matrix file message.
func (h *Handler) ConvertFile(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data line.Message, decryptedBody string, relatesTo *event.RelatesTo) (*bridgev2.ConvertedMessage, error) {
	if oversized := h.oversizedMediaNoticeFromMetadata(data.ContentMetadata, relatesTo); oversized != nil {
		return oversized, nil
	}

	oid := data.ContentMetadata["OID"]
	isPlainMedia := oid == ""

	if oid == "" && decryptedBody != "" && strings.Contains(decryptedBody, "fileName") {
		h.Log.Debug().Msg("File message with encrypted payload, OID in metadata")
	}

	// For plain media, the file is stored at r/talk/m/{messageID}
	if isPlainMedia {
		oid = data.ID
	}

	if oid == "" {
		return nil, nil
	}

	sid := "emf"
	if isPlainMedia {
		sid = "m"
	}
	downloadOptions := lineOBSDownloadOptions(data.ContentMetadata, isPlainMedia)
	talkMetaMessageID := obsTalkMetaMessageID(data.ID, isPlainMedia)
	if h.GenerateDirectMediaURI != nil {
		directMedia, err := newDirectMedia(
			"file", oid, "", sid, downloadOptions, decryptedBody, data.ContentMetadata,
		)
		if err != nil {
			return nil, err
		}
		if converted, err := h.generateDirectMedia(ctx, portal, data.ID, directMedia, &event.MessageEventContent{
			MsgType: event.MsgFile, RelatesTo: relatesTo,
		}); converted != nil || err != nil {
			return converted, err
		}
	}

	client := h.NewClient()
	fileData, err := client.DownloadOBSWithSIDOptions(ctx, oid, talkMetaMessageID, sid, downloadOptions)

	if newClient, ok := h.tryRecoverClient(ctx, client, err); ok {
		client = newClient
		fileData, err = client.DownloadOBSWithSIDOptions(ctx, oid, talkMetaMessageID, sid, downloadOptions)
	}
	h.handleFinalAuthError(ctx, client, err)

	if err != nil {
		h.Log.Warn().
			Err(err).
			Str("oid", oid).
			Bool("plain_media", isPlainMedia).
			Msg("Failed to download file from OBS")
		return mediaDownloadFailure("File", err, relatesTo)
	}

	var fileName string
	if strings.Contains(decryptedBody, "fileName") {
		var fileInfo struct {
			FileName string `json:"fileName"`
		}
		if err := json.Unmarshal([]byte(decryptedBody), &fileInfo); err != nil {
			h.Log.Error().
				Err(err).
				Str("msg_id", data.ID).
				Strs("payload_shape", shape.JSON([]byte(decryptedBody), 2)).
				Msg("Failed to parse file payload JSON")
			return nil, fmt.Errorf("failed to parse file payload: %w", err)
		}
		fileName = fileInfo.FileName
	}

	fileData, err = h.decryptDownloadedMedia(fileData, decryptedBody, data.ContentMetadata, "file")
	if err != nil {
		addMediaPayloadShape(h.Log.Error().Err(err).Str("msg_id", data.ID), decryptedBody, data.ContentMetadata).
			Msg("Failed to decrypt file data")
		return nil, err
	}

	if oversized := h.oversizedMediaNotice(int64(len(fileData)), "downloaded", relatesTo); oversized != nil {
		return oversized, nil
	}

	if fileName == "" {
		fileName = data.ContentMetadata["FILE_NAME"]
	}

	if fileName == "" {
		fileName = "file.bin"
	}

	// Detect MIME type from file extension
	mimeType := "application/octet-stream"
	if strings.HasSuffix(strings.ToLower(fileName), ".pdf") {
		mimeType = "application/pdf"
	}

	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, fileData, fileName, mimeType)
	if err != nil {
		h.Log.Error().Err(err).Int("size_bytes", len(fileData)).Msg("Failed to upload file to Matrix")
		return nil, fmt.Errorf("failed to upload file to matrix: %w", err)
	}

	h.Log.Info().
		Str("mxc", mxc.ParseOrIgnore().String()).
		Str("file_name", fileName).
		Int("size", len(fileData)).
		Msg("Successfully uploaded file to Matrix")

	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType: event.MsgFile,
					Body:    fileName,
					URL:     mxc,
					File:    file,
					Info: &event.FileInfo{
						MimeType: mimeType,
						Size:     len(fileData),
					},
					RelatesTo: relatesTo,
				},
			},
		},
	}, nil
}
