package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

// Handler provides dependencies needed by content type conversion functions.
type Handler struct {
	Log        zerolog.Logger
	HTTPClient *http.Client

	// GenerateDirectMediaURI is set when bridgev2 direct media is enabled. It
	// returns both the Matrix content URI and the DB metadata that must be stored
	// with the converted message part.
	GenerateDirectMediaURI GenerateDirectMediaURI

	// RecoverClient classifies auth errors using the client that made the failed
	// request, and returns a client that may be used for one retry.
	RecoverClient func(ctx context.Context, failedClient *line.Client, err error) (*line.Client, error)

	// NewClient creates a new LINE API client with the current access token.
	NewClient func() *line.Client

	// DownloadOBSResource overrides non-talk OBS downloads in tests.
	DownloadOBSResource func(ctx context.Context, client *line.Client, service, sid, oid string) ([]byte, error)

	// DownloadAlbumPreview overrides album thumbnail downloads in tests.
	DownloadAlbumPreview func(ctx context.Context, client *line.Client, sid, oid, chatID, albumID string) ([]byte, error)

	// DecryptMedia decrypts E2EE encrypted media data using the given key material.
	DecryptMedia func(data []byte, keyMaterial string) ([]byte, error)

	// RememberSticon records which LINE emoji an uploaded MXC came from, so the
	// same image can be sent back to LINE as that emoji.
	RememberSticon func(ctx context.Context, mxc string, productID, sticonID string)
}

func addMediaPayloadShape(evt *zerolog.Event, decryptedBody string, metadata map[string]string) *zerolog.Event {
	if len(metadata) > 0 {
		evt = evt.Strs("metadata_keys", shape.Keys(metadata))
	}
	if trimmed := strings.TrimSpace(decryptedBody); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		evt = evt.Strs("body_shape", shape.JSON([]byte(trimmed), 2))
	}
	return evt
}

func (h *Handler) decryptDownloadedMedia(data []byte, decryptedBody string, metadata map[string]string, kind string) ([]byte, error) {
	keys, encrypted, err := mediaDecryptionKeys(decryptedBody, metadata, kind)
	if err != nil {
		return nil, err
	}
	return h.decryptMediaWithKeys(data, keys, encrypted, kind)
}

func mediaDecryptionKeys(decryptedBody string, metadata map[string]string, kind string) ([]string, bool, error) {
	var bodyKey string
	var bodyKeyDeclared bool
	if strings.Contains(decryptedBody, "keyMaterial") {
		var decryptInfo map[string]json.RawMessage
		if err := json.Unmarshal([]byte(decryptedBody), &decryptInfo); err != nil {
			return nil, false, fmt.Errorf("%w: failed to parse encrypted %s payload: %w", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind), err)
		}
		if rawKey, ok := decryptInfo["keyMaterial"]; ok {
			bodyKeyDeclared = true
			if err := json.Unmarshal(rawKey, &bodyKey); err != nil {
				return nil, false, fmt.Errorf("%w: failed to parse encrypted %s key material: %w", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind), err)
			}
		}
	}

	keys := make([]string, 0, 2)
	if bodyKey != "" {
		keys = append(keys, bodyKey)
	}
	encKM, metadataKeyDeclared := metadata["ENC_KM"]
	if encKM != "" && encKM != bodyKey {
		keys = append(keys, encKM)
	}
	if len(keys) == 0 {
		if bodyKeyDeclared || metadataKeyDeclared {
			return nil, true, fmt.Errorf("%w: encrypted %s has no usable media key", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind))
		}
		return nil, false, nil
	}
	return keys, true, nil
}

func (h *Handler) decryptMediaWithKeys(data []byte, keys []string, encrypted bool, kind string) ([]byte, error) {
	if !encrypted {
		return data, nil
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: encrypted %s has no usable media key", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind))
	}
	if h.DecryptMedia == nil {
		return nil, fmt.Errorf("%w: encrypted %s has no media decryptor", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind))
	}

	decryptErrors := make([]error, 0, len(keys))
	for _, key := range keys {
		decrypted, err := h.DecryptMedia(data, key)
		if err == nil {
			return decrypted, nil
		}
		decryptErrors = append(decryptErrors, err)
	}
	return nil, fmt.Errorf("%w: failed to decrypt %s data: %w", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind), errors.Join(decryptErrors...))
}

func (h *Handler) downloadAlbumPreview(ctx context.Context, client *line.Client, sid, oid, chatID, albumID string) ([]byte, error) {
	if h.DownloadAlbumPreview != nil {
		return h.DownloadAlbumPreview(ctx, client, sid, oid, chatID, albumID)
	}
	return client.DownloadAlbumPreview(ctx, sid, oid, chatID, albumID)
}

func obsTalkMetaMessageID(messageID string, isPlainMedia bool) string {
	if isPlainMedia {
		return ""
	}
	return messageID
}

func mediaDownloadFailure(kind string, err error, relatesTo *event.RelatesTo) (*bridgev2.ConvertedMessage, error) {
	if errors.Is(err, line.ErrOBSObjectTooLarge) {
		return oversizedFileNotice(relatesTo), nil
	}
	if !errors.Is(err, line.ErrOBSObjectNotFound) {
		// Keep ambiguous OBS failures retryable. Returning ErrIgnoringRemoteEvent
		// prevents bridgev2 from posting a generic error notice, while omitting a
		// converted message means the remote event isn't stored as successfully
		// bridged and can be retried by a later backfill.
		return nil, fmt.Errorf("%w: failed to download %s from LINE OBS: %w", bridgev2.ErrIgnoringRemoteEvent, strings.ToLower(kind), err)
	}
	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType:   event.MsgNotice,
					Body:      fmt.Sprintf("[%s unavailable — LINE media expired before it could be bridged]", kind),
					RelatesTo: relatesTo,
				},
			},
		},
	}, nil
}

// tryRecoverClient attempts token recovery on auth errors and returns a fresh client.
// Returns (newClient, true) on success, (nil, false) if recovery was not needed or failed.
func (h *Handler) tryRecoverClient(ctx context.Context, failedClient *line.Client, err error) (*line.Client, bool) {
	if err == nil || h.RecoverClient == nil {
		return nil, false
	}
	recoveredClient, errRecover := h.RecoverClient(ctx, failedClient, err)
	if errRecover != nil {
		h.Log.Warn().Err(errRecover).Msg("Failed to recover token for media download")
		return nil, false
	}
	return recoveredClient, recoveredClient != nil
}

// handleFinalAuthError applies forced-logout handling to the one allowed retry
// without requesting another retry. Source-aware recovery will ignore the error
// if another token rotation already made the retry client stale.
func (h *Handler) handleFinalAuthError(ctx context.Context, failedClient *line.Client, err error) {
	if !line.IsLoggedOut(err) || h.RecoverClient == nil {
		return
	}
	if _, errRecover := h.RecoverClient(ctx, failedClient, err); errRecover != nil {
		h.Log.Warn().Err(errRecover).Msg("Failed to handle LINE logout after media retry")
	}
}
