package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

const albumPreviewWorkerLimit = 4

type postPreviewMedia struct {
	Service   string `json:"svc"`
	SID       string `json:"sid"`
	OID       string `json:"mediaOid"`
	MediaType string `json:"mediaType"`
}

type albumPreviewContext struct {
	ChatID  string
	AlbumID string

	CreatedTime       string
	PreviewCount      int
	FromPreviewMedias bool
	RawPreviewCount   int
	RawPreviewKinds   string
}

// ConvertPostNotification converts a LINE note, album, or unknown post
// notification into a readable Matrix notice, including album preview images.
func (h *Handler) ConvertPostNotification(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	data line.Message,
	relatesTo *event.RelatesTo,
) (*bridgev2.ConvertedMessage, error) {
	serviceType := strings.ToUpper(strings.TrimSpace(data.ContentMetadata["serviceType"]))
	preview := strings.TrimSpace(data.ContentMetadata["text"])
	albumName := strings.TrimSpace(data.ContentMetadata["albumName"])

	var body strings.Builder
	switch serviceType {
	case "GB":
		body.WriteString("You received a LINE note.")
	case "AB":
		if albumName == "" {
			body.WriteString("You received a LINE album update.")
		} else {
			body.WriteString("LINE album update: ")
			body.WriteString(albumName)
		}
	default:
		line.AddSafeUpperEnumField(
			h.Log.Debug().
				Str("msg_id", data.ID).
				Int("content_type", data.ContentType).
				Strs("metadata_keys", shape.Keys(data.ContentMetadata)),
			"service_type", data.ContentMetadata["serviceType"], false, 12,
		).Msg("Unknown LINE post notification serviceType")
		body.WriteString("You received a LINE post notification.")
		if preview == "" {
			preview = albumName
		}
	}

	if preview != "" {
		body.WriteString("\n\nPreview:\n")
		body.WriteString(preview)
	}

	content := &event.MessageEventContent{
		MsgType:   event.MsgNotice,
		Body:      body.String(),
		RelatesTo: relatesTo,
	}

	converted := &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type:    event.EventMessage,
				Content: content,
			},
		},
	}
	if serviceType != "AB" {
		return converted, nil
	}

	previewMedias, fromPreviewMedias, parseErr := parseAlbumPreviewMedias(data.ContentMetadata)
	if parseErr != nil {
		h.Log.Warn().
			Err(parseErr).
			Str("msg_id", data.ID).
			Strs("preview_medias_shape", shape.JSON([]byte(data.ContentMetadata["previewMedias"]), 3)).
			Strs("metadata_keys", shape.Keys(data.ContentMetadata)).
			Msg("Failed to parse LINE album preview media metadata")
	}
	if len(previewMedias) == 0 {
		if rawPreview := strings.TrimSpace(data.ContentMetadata["previewMedias"]); parseErr == nil && rawPreview != "" {
			rawCount, _ := describeAlbumPreviewMedias(data.ContentMetadata)
			if rawCount > 0 {
				h.Log.Debug().
					Str("msg_id", data.ID).
					Int("raw_preview_count", rawCount).
					Strs("preview_medias_shape", shape.JSON([]byte(rawPreview), 3)).
					Strs("metadata_keys", shape.Keys(data.ContentMetadata)).
					Msg("LINE album previewMedias contained no supported preview entries")
			}
		}
		return converted, nil
	}
	previewContext := parseAlbumPreviewContext(data.ContentMetadata)
	previewContext.CreatedTime = data.CreatedTime.String()
	previewContext.PreviewCount = len(previewMedias)
	previewContext.FromPreviewMedias = fromPreviewMedias
	if !fromPreviewMedias {
		previewContext.RawPreviewCount, previewContext.RawPreviewKinds = describeAlbumPreviewMedias(data.ContentMetadata)
	}
	postEndURL := strings.TrimSpace(data.ContentMetadata["postEndUrl"])
	if previewContext.ChatID == "" {
		evt := h.Log.Warn().
			Str("msg_id", data.ID).
			Strs("metadata_keys", shape.Keys(data.ContentMetadata))
		if postEndURL != "" {
			evt = evt.Str("post_end_url_shape", shape.URL(postEndURL))
		}
		evt.Msg("LINE album preview metadata is missing chatId")
		return converted, nil
	}
	if previewContext.AlbumID == "" && postEndURL != "" {
		h.Log.Debug().
			Str("msg_id", data.ID).
			Str("post_end_url_shape", shape.URL(postEndURL)).
			Msg("LINE album preview postEndUrl had no recognized albumId")
	}
	if h.NewClient == nil || intent == nil || portal == nil {
		return nil, errors.New("album preview conversion requires LINE and Matrix media clients")
	}

	client := h.NewClient()
	parts, err := h.convertAlbumPreviews(
		ctx,
		portal,
		intent,
		client,
		data.ID,
		previewContext,
		previewMedias,
		relatesTo,
	)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		if part != nil {
			converted.Parts = append(converted.Parts, part)
		}
	}
	return converted, nil
}

func (h *Handler) convertAlbumPreviews(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	client *line.Client,
	messageID string,
	previewContext albumPreviewContext,
	previewMedias []postPreviewMedia,
	relatesTo *event.RelatesTo,
) ([]*bridgev2.ConvertedMessagePart, error) {
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, len(previewMedias))
	for index := range previewMedias {
		jobs <- index
	}
	close(jobs)

	parts := make([]*bridgev2.ConvertedMessagePart, len(previewMedias))
	var workers sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	workerCount := min(albumPreviewWorkerLimit, len(previewMedias))
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				if workCtx.Err() != nil {
					continue
				}
				part, err := h.convertAlbumPreview(
					workCtx,
					portal,
					intent,
					client,
					messageID,
					previewContext,
					previewMedias[index],
					index,
					relatesTo,
				)
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					continue
				}
				parts[index] = part
			}
		}()
	}
	workers.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parts, nil
}

func (h *Handler) convertAlbumPreview(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	client *line.Client,
	messageID string,
	previewContext albumPreviewContext,
	media postPreviewMedia,
	index int,
	relatesTo *event.RelatesTo,
) (*bridgev2.ConvertedMessagePart, error) {
	imageData, err := h.downloadAlbumPreview(
		ctx,
		client,
		media.SID,
		media.OID,
		previewContext.ChatID,
		previewContext.AlbumID,
	)
	// Avoid client auth recovery if OBS rejects the album/o SID with 403.
	if media.SID != "o" || line.HTTPStatusCode(err) != http.StatusForbidden {
		if newClient, ok := h.tryRecoverClient(ctx, client, err); ok {
			client = newClient
			imageData, err = h.downloadAlbumPreview(
				ctx,
				client,
				media.SID,
				media.OID,
				previewContext.ChatID,
				previewContext.AlbumID,
			)
		}
	}
	h.handleFinalAuthError(ctx, client, err)
	if err != nil {
		if errors.Is(err, line.ErrOBSObjectNotFound) || (media.SID == "o" && ctx.Err() == nil) {
			logEvt := h.Log.Warn().
				Err(err).
				Str("msg_id", messageID).
				Str("media_oid", media.OID).
				Str("media_sid", media.SID).
				Int("status", line.HTTPStatusCode(err)).
				Str("created_time", previewContext.CreatedTime).
				Int("preview_index", index).
				Int("preview_count", previewContext.PreviewCount).
				Bool("from_preview_medias", previewContext.FromPreviewMedias).
				Bool("has_album_id", previewContext.AlbumID != "").
				Int("raw_preview_count", previewContext.RawPreviewCount).
				Str("raw_preview_kinds", previewContext.RawPreviewKinds)
			if errors.Is(err, line.ErrOBSObjectNotFound) {
				logEvt.Msg("LINE album preview image expired before it could be bridged")
			} else {
				logEvt.Msg("Failed to download LINE album/o preview, skipping it")
			}
			return nil, nil
		}
		return nil, fmt.Errorf(
			"%w: failed to download LINE album preview %q: %w",
			bridgev2.ErrIgnoringRemoteEvent,
			media.OID,
			err,
		)
	}

	mimeType, extension := albumPreviewImageType(imageData)
	if mimeType == "" {
		h.Log.Warn().
			Str("msg_id", messageID).
			Str("media_oid", media.OID).
			Msg("Ignoring LINE album preview with unsupported image data")
		return nil, nil
	}
	fileName := fmt.Sprintf("album-image-%d.%s", index+1, extension)
	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, imageData, fileName, mimeType)
	if err != nil {
		return nil, fmt.Errorf("failed to upload LINE album preview to Matrix: %w", err)
	}

	return &bridgev2.ConvertedMessagePart{
		ID:   networkid.PartID(fmt.Sprintf("album-image-%d", index+1)),
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgImage,
			Body:    fileName,
			URL:     mxc,
			File:    file,
			Info: &event.FileInfo{
				MimeType: mimeType,
				Size:     len(imageData),
			},
			RelatesTo: relatesTo,
		},
	}, nil
}

func parseAlbumPreviewContext(metadata map[string]string) albumPreviewContext {
	previewContext := albumPreviewContext{
		ChatID: strings.TrimSpace(metadata["chatId"]),
	}
	postEndURL := strings.TrimSpace(metadata["postEndUrl"])
	if postEndURL == "" {
		return previewContext
	}
	parsedURL, err := url.Parse(postEndURL)
	if err != nil {
		return previewContext
	}
	previewContext.AlbumID = strings.TrimSpace(parsedURL.Query().Get("albumIdV2"))
	if previewContext.AlbumID == "" {
		previewContext.AlbumID = strings.TrimSpace(parsedURL.Query().Get("albumId"))
	}
	return previewContext
}

func parseAlbumPreviewMedias(metadata map[string]string) ([]postPreviewMedia, bool, error) {
	if metadata == nil {
		return nil, false, nil
	}

	var parsed []postPreviewMedia
	var parseErr error
	if raw := strings.TrimSpace(metadata["previewMedias"]); raw != "" {
		parseErr = json.Unmarshal([]byte(raw), &parsed)
		if parseErr != nil {
			parsed = nil
		}
	}

	seen := make(map[string]struct{}, len(parsed))
	medias := make([]postPreviewMedia, 0, len(parsed))
	for _, media := range parsed {
		media.Service = strings.ToLower(strings.TrimSpace(media.Service))
		media.SID = strings.ToLower(strings.TrimSpace(media.SID))
		media.OID = strings.TrimSpace(media.OID)
		media.MediaType = strings.ToUpper(strings.TrimSpace(media.MediaType))
		if media.Service != "album" || (media.SID != "a" && media.SID != "o") || media.OID == "" || media.MediaType != "I" {
			continue
		}
		if _, duplicate := seen[media.OID]; duplicate {
			continue
		}
		seen[media.OID] = struct{}{}
		medias = append(medias, media)
	}

	fromPreviewMedias := len(medias) > 0
	// LINE duplicates the first preview in the top-level metadata. Only use it
	// when previewMedias was absent, malformed, or had no supported images.
	if len(medias) == 0 {
		oid := strings.TrimSpace(metadata["mediaOid"])
		mediaType := strings.ToUpper(strings.TrimSpace(metadata["mediaType"]))
		if oid != "" && mediaType == "I" {
			medias = append(medias, postPreviewMedia{
				Service:   "album",
				SID:       "a",
				OID:       oid,
				MediaType: mediaType,
			})
		}
	}
	return medias, fromPreviewMedias, parseErr
}

func describeAlbumPreviewMedias(metadata map[string]string) (int, string) {
	var parsed []postPreviewMedia
	if err := json.Unmarshal([]byte(strings.TrimSpace(metadata["previewMedias"])), &parsed); err != nil {
		return 0, ""
	}
	kinds := make([]string, 0, len(parsed))
	for _, media := range parsed {
		kind := strings.ToLower(strings.TrimSpace(media.Service)) + "/" +
			strings.ToLower(strings.TrimSpace(media.SID)) + "/" +
			strings.ToUpper(strings.TrimSpace(media.MediaType))
		if !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	return len(parsed), strings.Join(kinds, ",")
}

func albumPreviewImageType(data []byte) (mimeType, extension string) {
	switch http.DetectContentType(data) {
	case "image/jpeg":
		return "image/jpeg", "jpg"
	case "image/png":
		return "image/png", "png"
	case "image/gif":
		return "image/gif", "gif"
	case "image/webp":
		return "image/webp", "webp"
	default:
		return "", ""
	}
}
