package connector

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/util/ffmpeg"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	gen "github.com/beeper/line/pkg"
	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
	"github.com/beeper/line/pkg/ltsm"
)

type mentionEntry struct {
	S string `json:"S"`
	E string `json:"E"`
	M string `json:"M,omitempty"`
	A string `json:"A,omitempty"`
}

var lineMediaSizeLimits = map[event.MessageType]int{
	event.MsgImage: 20 * 1024 * 1024,
	event.MsgAudio: 30 * 1024 * 1024,
	event.MsgVideo: 200 * 1024 * 1024,
}

const lineGroupE2EEReconnectNotice = "LINE encryption keys for this group are unavailable. Reconnect LINE in Beeper, then try sending again."

func isTerminalCryptoError(err error) bool {
	return errors.Is(err, ltsm.ErrAbort) || errors.Is(err, gen.ErrRunnerClosed)
}

func lineGroupE2EEReconnectRequiredError(err error) error {
	if !errors.Is(err, e2ee.ErrMissingOwnPrivateKey) {
		return nil
	}
	return bridgev2.WrapErrorInStatus(fmt.Errorf("%s: %w", lineGroupE2EEReconnectNotice, err)).
		WithStatus(event.MessageStatusFail).
		WithIsCertain(true).
		WithMessage(lineGroupE2EEReconnectNotice).
		WithSendNotice(true).
		WithErrorReason(event.MessageStatusGenericError)
}

func lineGroupE2EEFetchFailureError(err error) error {
	if err == nil || line.IsNoUsableE2EEGroupKey(err) {
		return nil
	}
	if errStatus := lineGroupE2EEReconnectRequiredError(err); errStatus != nil {
		return errStatus
	}
	return wrapSendError(err)
}

func (lc *LineClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if err := lc.checkLineCall(ctx); err != nil {
		return nil, err
	}
	noE2EE := lc.noE2EE.Load()
	var sticker *lineSticker
	client := lc.newClient()
	callLineErr := func(call func(*line.Client) error) error {
		var err error
		client, err = lc.callLineUsing(ctx, client, call)
		return err
	}
	callLineString := func(call func(*line.Client) (string, error)) (string, error) {
		var err error
		var res string
		client, res, err = callLineResultUsing(lc, ctx, client, call)
		return res, err
	}
	checkSend := func() error {
		if err := lc.checkLineCall(ctx); err != nil {
			return err
		}
		if lc.noE2EE.Load() != noE2EE {
			message := "LINE encryption settings changed while sending. Try again"
			return bridgev2.WrapErrorInStatus(errors.New(message)).
				WithIsCertain(true).
				WithSendNotice(true).
				WithMessage(message)
		}
		return nil
	}
	sendLineMessage := func(reqSeq int, lineMsg *line.Message) (*line.Message, error) {
		var err error
		var sentMsg *line.Message
		client, sentMsg, err = callLineResultUsing(lc, ctx, client, func(client *line.Client) (*line.Message, error) {
			if err := checkSend(); err != nil {
				return nil, err
			}
			if noE2EE && sticker == nil {
				if verifyErr := lc.verifyNoE2EE(client); verifyErr != nil {
					if line.IsAuthError(verifyErr) {
						return nil, verifyErr
					}
					message := "Could not verify LINE Letter Sealing settings. Try again"
					if errors.Is(verifyErr, e2ee.ErrMissingOwnPrivateKey) {
						lc.recoverMu.Lock()
						if ctx.Err() == nil && !lc.superseded.Load() && !lc.isSessionInvalidated() && lc.noE2EE.Load() {
							lc.markMissingE2EEKey(ctx, verifyErr)
						}
						lc.recoverMu.Unlock()
						message = "LINE Letter Sealing settings changed. Reconnect LINE in Beeper before sending"
					}
					return nil, bridgev2.WrapErrorInStatus(verifyErr).
						WithIsCertain(true).
						WithSendNotice(true).
						WithMessage(message)
				}
			}
			if err := checkSend(); err != nil {
				return nil, err
			}
			return client.SendMessage(int64(reqSeq), lineMsg)
		})
		return sentMsg, err
	}
	portalMid := string(msg.Portal.ID)
	fromMid := lc.midOrFallback()

	lowerPortalID := strings.ToLower(portalMid)
	isGroup := strings.HasPrefix(lowerPortalID, "c") || strings.HasPrefix(lowerPortalID, "r")

	// Block sends to blocked contacts in DMs.
	if !isGroup && lc.isUserBlocked(portalMid) {
		return nil, errBlockedContact
	}
	if msg.Content.MsgType == event.CapMsgSticker {
		var bridged *event.BridgedSticker
		if msg.Content.Info != nil {
			bridged = msg.Content.Info.BridgedSticker
		}
		var err error
		sticker, err = lc.resolveSticker(ctx, msg.Content.URL, bridged, false)
		if err != nil {
			lc.UserLogin.Bridge.Log.Debug().Err(err).Msg("Failed to resolve LINE sticker, sending as image")
		}
	}

	// Determine whether we need to send as plain text (peer/group has Letter Sealing off).
	plainText := false
	var peerKey peerKeyInfo
	if sticker != nil {
		// LINE sends native stickers as metadata without an encrypted payload.
		plainText = true
	} else if lc.E2EE == nil {
		return nil, wrapConvertError(errors.New("LINE encryption is not initialized"))
	} else if noE2EE {
		if _, _, err := lc.E2EE.MyKeyIDs(); isTerminalCryptoError(err) {
			return nil, wrapConvertError(err)
		}
		plainText = true
	} else if isGroup {
		if lc.isGroupNoE2EE(portalMid) {
			plainText = true
		}
	} else {
		// 1:1 — probe peer key to determine E2EE support
		var errPeer error
		peerKey, errPeer = lc.ensurePeerKeyInfo(ctx, portalMid)
		if errPeer != nil && line.IsNoUsableE2EEPublicKey(errPeer) {
			plainText = true
		} else if errPeer != nil {
			return nil, wrapSendError(fmt.Errorf("failed to get peer key: %w", errPeer))
		}
	}

	var chunks []string
	var sentPeerKey int
	var sentSpecVersion int
	var err error
	contentType := int(ContentText)
	contentMetadata := map[string]string{}
	if !plainText {
		contentMetadata["e2eeVersion"] = "2"
	}

	// Detect media files sent as MsgFile and handle them with the correct LINE content type.
	// Matrix clients often send media as MsgFile (e.g. drag-and-drop), which would otherwise
	// be sent as ContentFile (14) instead of the appropriate media type on LINE.
	effectiveMsgType := msg.Content.MsgType
	if effectiveMsgType == event.MsgEmote && msg.OrigSender == nil {
		msg.Content.Body = "/me " + msg.Content.Body
		if msg.Content.FormattedBody != "" {
			msg.Content.FormattedBody = "/me " + msg.Content.FormattedBody
		}
	}
	if effectiveMsgType == event.MsgNotice || effectiveMsgType == event.MsgEmote {
		effectiveMsgType = event.MsgText
	} else if effectiveMsgType == event.CapMsgSticker && sticker == nil {
		effectiveMsgType = event.MsgImage
	} else if effectiveMsgType == event.MsgFile && msg.Content.Info != nil {
		mime := msg.Content.Info.MimeType
		if strings.HasPrefix(mime, "audio/") {
			effectiveMsgType = event.MsgAudio
		} else if strings.HasPrefix(mime, "video/") {
			effectiveMsgType = event.MsgVideo
		} else if strings.HasPrefix(mime, "image/") {
			effectiveMsgType = event.MsgImage
		}
	}

	var mediaData []byte
	var imageMimeType, imageFileName string
	var videoDurationMS int
	switch effectiveMsgType {
	case event.MsgImage, event.MsgFile, event.MsgVideo, event.MsgAudio:
		mediaData, err = lc.UserLogin.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, msg.Content.File)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		originalData := mediaData
		if effectiveMsgType == event.MsgImage && len(mediaData) <= lineMediaSizeLimits[event.MsgImage] {
			var imageData []byte
			imageData, imageMimeType, imageFileName, err = prepareLineImage(ctx, mediaData, msg.Content.GetFileName())
			if errors.Is(err, errSendImageAsFile) {
				lc.UserLogin.Bridge.Log.Info().Err(err).Msg("LINE can't show this image, sending it as a file")
				effectiveMsgType = event.MsgFile
			} else if err != nil {
				return nil, err
			} else {
				mediaData = imageData
			}
		}
		if effectiveMsgType == event.MsgVideo && len(mediaData) <= lineMediaSizeLimits[event.MsgVideo] {
			var videoData []byte
			videoData, videoDurationMS, err = prepareLineVideo(ctx, mediaData, msg.Content.Info)
			if errors.Is(err, errSendVideoAsFile) {
				lc.UserLogin.Bridge.Log.Info().Err(err).Msg("LINE can't play this video, sending it as a file")
				effectiveMsgType = event.MsgFile
			} else if err != nil {
				return nil, err
			} else {
				mediaData = videoData
			}
		}
		if sizeLimit, ok := lineMediaSizeLimits[effectiveMsgType]; ok && len(mediaData) > sizeLimit {
			lc.UserLogin.Bridge.Log.Info().
				Str("msg_type", string(effectiveMsgType)).
				Int("size", len(mediaData)).
				Int("limit", sizeLimit).
				Msg("Media exceeds LINE's limit for its type, sending as a file")
			effectiveMsgType = event.MsgFile
			mediaData = originalData
		}
	}

	targetContentType := contentTypeForMsgType(effectiveMsgType)
	if !plainText && !isGroup && !peerKey.allowsContentType(targetContentType) {
		lc.UserLogin.Bridge.Log.Info().
			Str("portal", portalMid).
			Int("content_type", targetContentType).
			Int("spec_version", peerKey.specVersion).
			Ints("allowed_types", peerKey.allowedTypes).
			Msg("Peer E2EE negotiation excludes content type, sending plain")
		plainText = true
		delete(contentMetadata, "e2eeVersion")
	}

	// For non-text messages, check with the server whether to use E2EE or plain media upload.
	// This must happen before media processing since it affects the upload path.
	useE2EEMedia := !plainText
	if useE2EEMedia && effectiveMsgType != event.MsgText && effectiveMsgType != event.MsgLocation {
		if !isGroup && effectiveSpecVersion(peerKey.specVersion) < 2 {
			lc.UserLogin.Bridge.Log.Info().
				Str("portal", portalMid).
				Int("content_type", targetContentType).
				Int("spec_version", peerKey.specVersion).
				Msg("Peer E2EE spec version requires plain media flow")
			useE2EEMedia = false
			plainText = true
			delete(contentMetadata, "e2eeVersion")
		} else if !lc.shouldUseE2EEMediaFlow(portalMid, targetContentType) {
			lc.UserLogin.Bridge.Log.Info().
				Str("portal", portalMid).
				Int("content_type", targetContentType).
				Msg("Server indicates plain media flow for this chat")
			useE2EEMedia = false
			plainText = true
			delete(contentMetadata, "e2eeVersion")
		}
	}

	// For plain text, we set lineMsg.Text directly; payload is used only for E2EE.
	var payload []byte
	var plainTextBody string // used when plainText == true for text messages
	textBody := msg.Content.Body
	var textMentions []textMention

	// For plain media: we send the message first, then upload media to r/talk/m/{msgId}.
	var plainMediaData []byte // raw media data to upload after sending
	var plainThumbData []byte // raw thumbnail data to upload after sending

	// Save original data in case E2EE fails and we fall back to plain.
	var originalMediaData []byte
	var originalThumbData []byte
	var plainImageContentInfo string

	// For file uploads, save the raw data so we can retry with ZIP wrapping if LINE rejects
	// the raw file (some file types require ZIP, others like PDF work directly).
	var rawFileData []byte
	var rawFileName string

	var location *line.MessageLocation
	var sticonMetadata map[string]string

	switch effectiveMsgType {
	case event.CapMsgSticker:
		contentType = int(ContentSticker)
		contentMetadata = map[string]string{
			"STKPKGID": sticker.ProductID,
			"STKID":    sticker.ID,
			"STKVER":   sticker.Version,
			"STKTXT":   sticker.Body,
		}
		if sticker.Option != "" {
			contentMetadata["STKOPT"] = sticker.Option
		}
		if sticker.Hash != "" {
			contentMetadata["STKHASH"] = sticker.Hash
		}
	case event.MsgText:
		contentType = int(ContentText)
		textBody, sticonMetadata, textMentions = outgoingText(ctx, msg.Content, func(mxc id.ContentURIString) *lineSticker {
			resolveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			sticon, err := lc.resolveSticker(resolveCtx, mxc, nil, true)
			if err != nil {
				lc.UserLogin.Bridge.Log.Debug().Err(err).Msg("Failed to resolve LINE emoji, sending alt text")
			}
			return sticon
		}, func(userID id.UserID) (string, bool) {
			mid, ok := lc.UserLogin.Bridge.Matrix.ParseGhostMXID(userID)
			return string(mid), ok
		})
		maps.Copy(contentMetadata, sticonMetadata)
		if plainText {
			plainTextBody = textBody
		} else {
			textPayload := map[string]any{"text": textBody}
			if replace := sticonMetadata["REPLACE"]; replace != "" {
				textPayload["REPLACE"] = json.RawMessage(replace)
			}
			payload, err = json.Marshal(textPayload)
			if err != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to marshal text payload: %w", err))
			}
		}

	case event.MsgImage:
		data := mediaData

		mimeType := imageMimeType
		fileName := imageFileName
		isGif := mimeType == "image/gif"
		isAnimated := isGif && isAnimatedGif(data)

		extension := "jpg"
		switch mimeType {
		case "image/gif", "image/png":
			extension = strings.TrimPrefix(mimeType, "image/")
		}

		contentType = int(ContentImage)

		if plainText {
			// Plain media: save data for post-send upload to r/talk/m/{msgId}
			plainMediaData = data

			thumbnailData, thumbWidth, thumbHeight, err := generateThumbnail(data)
			if err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to generate thumbnail, continuing without it")
			} else {
				plainThumbData = thumbnailData
				mediaThumbInfo := map[string]interface{}{
					"width":  thumbWidth,
					"height": thumbHeight,
				}
				if thumbInfoJSON, err := json.Marshal(mediaThumbInfo); err == nil {
					contentMetadata["MEDIA_THUMB_INFO"] = string(thumbInfoJSON)
				}
			}

			contentMetadata["FILE_SIZE"] = fmt.Sprintf("%d", len(data))
			contentMetadata["contentType"] = fmt.Sprintf("%d", ContentImage)

			if fileName == "" {
				fileName = "image." + extension
			}
			contentMetadata["FILE_NAME"] = fileName

			mediaContentInfo := map[string]interface{}{
				"category":  "original",
				"fileSize":  len(data),
				"extension": extension,
			}
			if isAnimated {
				mediaContentInfo["animated"] = true
			}
			if mediaInfoJSON, err := json.Marshal(mediaContentInfo); err == nil {
				contentMetadata["MEDIA_CONTENT_INFO"] = string(mediaInfoJSON)
			}
		} else {
			// E2EE: encrypt, upload to OBS first, send with OID
			originalMediaData = data
			if isGroup {
				if thumbData, _, _, tErr := generateThumbnail(data); tErr == nil {
					originalThumbData = thumbData
				}
			}

			uploadData, keyMaterialB64, err := lc.encryptFileData(data)
			if err != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to encrypt image data: %w", err))
			}

			oid, err := callLineString(func(client *line.Client) (string, error) {
				return client.UploadOBS(uploadData)
			})
			if err != nil {
				return nil, wrapMediaUploadError(fmt.Errorf("failed to upload image to OBS: %w", err))
			}

			thumbnailData, thumbWidth, thumbHeight, err := generateThumbnail(data)
			if err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to generate thumbnail, continuing without it")
			} else if thumbToUpload, err := encryptThumbnail(thumbnailData, keyMaterialB64); err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to encrypt thumbnail, continuing without it")
			} else {
				previewOID := fmt.Sprintf("%s__ud-preview", oid)
				if err := callLineErr(func(client *line.Client) error {
					return client.UploadOBSWithOID(thumbToUpload, previewOID)
				}); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to upload preview, continuing without it")
				} else {
					mediaThumbInfo := map[string]interface{}{
						"width":  thumbWidth,
						"height": thumbHeight,
					}
					if thumbInfoJSON, err := json.Marshal(mediaThumbInfo); err == nil {
						contentMetadata["MEDIA_THUMB_INFO"] = string(thumbInfoJSON)
					}

					lc.UserLogin.Bridge.Log.Info().
						Str("preview_oid", previewOID).
						Int("thumb_size", len(thumbnailData)).
						Int("thumb_width", thumbWidth).
						Int("thumb_height", thumbHeight).
						Msg("Uploaded preview thumbnail")
				}
			}

			contentMetadata["OID"] = oid
			contentMetadata["SID"] = "emi"
			contentMetadata["FILE_SIZE"] = fmt.Sprintf("%d", len(uploadData))
			contentMetadata["contentType"] = fmt.Sprintf("%d", ContentImage)
			contentMetadata["ENC_KM"] = keyMaterialB64

			if fileName == "" {
				fileName = "image." + extension
			}
			contentMetadata["FILE_NAME"] = fileName

			mediaContentInfo := map[string]interface{}{
				"category":  "original",
				"fileSize":  len(uploadData),
				"extension": extension,
			}
			if isAnimated {
				mediaContentInfo["animated"] = true
			}
			if mediaInfoJSON, err := json.Marshal(mediaContentInfo); err == nil {
				contentMetadata["MEDIA_CONTENT_INFO"] = string(mediaInfoJSON)
			}
			mediaContentInfo["fileSize"] = len(data)
			if plainInfoJSON, err := json.Marshal(mediaContentInfo); err == nil {
				plainImageContentInfo = string(plainInfoJSON)
			}

			imgPayload := map[string]string{"keyMaterial": keyMaterialB64}
			payload, _ = json.Marshal(imgPayload)
		}

	case event.MsgFile:
		data := mediaData

		contentType = int(ContentFile)

		fileName := msg.Content.GetFileName()
		if fileName == "" {
			fileName = "file.bin"
		}
		rawFileData = data
		rawFileName = fileName

		contentMetadata["FILE_NAME"] = fileName
		contentMetadata["FILE_SIZE"] = fmt.Sprintf("%d", len(data))
		contentMetadata["contentType"] = fmt.Sprintf("%d", ContentFile)

		if plainText {
			// Plain media: save data for post-send upload
			plainMediaData = data

			lc.UserLogin.Bridge.Log.Info().
				Str("file_name", fileName).
				Bool("plain_text", plainText).
				Int("original_size", len(data)).
				Msg("Prepared plain file message")
		} else {
			originalMediaData = data

			uploadData, keyMaterialB64, err := lc.encryptFileData(data)
			if err != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to encrypt file data: %w", err))
			}

			oid, err := callLineString(func(client *line.Client) (string, error) {
				return client.UploadOBSWithSID(uploadData, "emf")
			})
			if err != nil {
				return nil, wrapMediaUploadError(fmt.Errorf("failed to upload file to OBS: %w", err))
			}

			contentMetadata["OID"] = oid
			contentMetadata["SID"] = "emf"
			contentMetadata["ENC_KM"] = keyMaterialB64

			filePayload := map[string]string{
				"keyMaterial": keyMaterialB64,
				"fileName":    fileName,
			}
			payloadBytes, _ := json.Marshal(filePayload)
			payload = payloadBytes

			lc.UserLogin.Bridge.Log.Info().
				Str("oid", oid).
				Str("file_name", fileName).
				Bool("plain_text", plainText).
				Int("upload_size", len(uploadData)).
				Int("original_size", len(data)).
				Msg("Prepared file message")
		}

	case event.MsgVideo:
		data := mediaData

		contentType = int(ContentVideo)
		contentMetadata["FILE_SIZE"] = fmt.Sprintf("%d", len(data))
		contentMetadata["contentType"] = fmt.Sprintf("%d", ContentVideo)

		if videoDurationMS > 0 {
			contentMetadata["DURATION"] = fmt.Sprintf("%d", videoDurationMS)
		} else if msg.Content.Info != nil && msg.Content.Info.Duration > 0 {
			contentMetadata["DURATION"] = fmt.Sprintf("%d", msg.Content.Info.Duration)
		}

		if plainText {
			// Plain media: save data for post-send upload
			plainMediaData = data

			thumbnailData, thumbWidth, thumbHeight, err := extractVideoThumbnail(ctx, data)
			if err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to extract video thumbnail, using placeholder")
				thumbWidth = 384
				thumbHeight = 384
				placeholderImg := image.NewRGBA(image.Rect(0, 0, thumbWidth, thumbHeight))
				var thumbBuf bytes.Buffer
				jpeg.Encode(&thumbBuf, placeholderImg, &jpeg.Options{Quality: 30})
				thumbnailData = thumbBuf.Bytes()
			}
			if len(thumbnailData) > 0 {
				plainThumbData = thumbnailData
				mediaThumbInfo := map[string]interface{}{
					"width":  thumbWidth,
					"height": thumbHeight,
				}
				if thumbInfoJSON, err := json.Marshal(mediaThumbInfo); err == nil {
					contentMetadata["MEDIA_THUMB_INFO"] = string(thumbInfoJSON)
				}
			}

			lc.UserLogin.Bridge.Log.Info().
				Bool("plain_text", plainText).
				Int("original_size", len(data)).
				Msg("Prepared plain video message")
		} else {
			originalMediaData = data

			uploadData, keyMaterialB64, err := lc.encryptVideoData(data)
			if err != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to encrypt video data: %w", err))
			}

			oid, err := callLineString(func(client *line.Client) (string, error) {
				return client.UploadOBSWithSID(uploadData, "emv")
			})
			if err != nil {
				return nil, wrapMediaUploadError(fmt.Errorf("failed to upload video to OBS: %w", err))
			}

			chunkHashes := generateChunkHashes(uploadData[:len(uploadData)-32])
			if len(chunkHashes) > 0 {
				hashOID := fmt.Sprintf("%s__ud-hash", oid)
				if err := callLineErr(func(client *line.Client) error {
					return client.UploadOBSWithOIDAndSID(chunkHashes, hashOID, "emv")
				}); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to upload video hash, continuing without it")
				} else {
					lc.UserLogin.Bridge.Log.Info().
						Str("hash_oid", hashOID).
						Int("hash_size", len(chunkHashes)).
						Msg("Uploaded video chunk hashes")
				}
			}

			thumbnailData, thumbWidth, thumbHeight, err := extractVideoThumbnail(ctx, data)
			if err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to extract video thumbnail, using placeholder")
				thumbWidth = 384
				thumbHeight = 384
				placeholderImg := image.NewRGBA(image.Rect(0, 0, thumbWidth, thumbHeight))
				var thumbBuf bytes.Buffer
				jpeg.Encode(&thumbBuf, placeholderImg, &jpeg.Options{Quality: 30})
				thumbnailData = thumbBuf.Bytes()
			}
			originalThumbData = thumbnailData

			if len(thumbnailData) > 0 {
				if thumbToUpload, err := encryptThumbnail(thumbnailData, keyMaterialB64); err != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to encrypt video thumbnail, continuing without it")
				} else {
					previewOID := fmt.Sprintf("%s__ud-preview", oid)
					if err := callLineErr(func(client *line.Client) error {
						return client.UploadOBSWithOIDAndSID(thumbToUpload, previewOID, "emv")
					}); err != nil {
						lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to upload video preview, continuing without it")
					} else {
						mediaThumbInfo := map[string]interface{}{
							"width":  thumbWidth,
							"height": thumbHeight,
						}
						if thumbInfoJSON, err := json.Marshal(mediaThumbInfo); err == nil {
							contentMetadata["MEDIA_THUMB_INFO"] = string(thumbInfoJSON)
						}

						lc.UserLogin.Bridge.Log.Info().
							Str("preview_oid", previewOID).
							Int("preview_size", len(thumbToUpload)).
							Int("thumb_width", thumbWidth).
							Int("thumb_height", thumbHeight).
							Msg("Uploaded video preview")
					}
				}
			}

			contentMetadata["OID"] = oid
			contentMetadata["SID"] = "emv"
			contentMetadata["ENC_KM"] = keyMaterialB64

			vidPayload := map[string]string{"keyMaterial": keyMaterialB64}
			payload, _ = json.Marshal(vidPayload)

			lc.UserLogin.Bridge.Log.Info().
				Str("oid", oid).
				Bool("plain_text", plainText).
				Int("upload_size", len(uploadData)).
				Msg("Prepared video message")
		}

	case event.MsgAudio:
		data := mediaData

		var mimeType string
		if msg.Content.Info != nil {
			mimeType = msg.Content.Info.MimeType
		}
		if !isLineAudioFormat(mimeType) && ffmpeg.Supported() {
			data, err = ffmpeg.ConvertBytes(ctx, data, ".m4a", []string{}, []string{"-vn", "-c:a", "aac"}, mimeType)
			if err != nil {
				return nil, fmt.Errorf("%w audio to m4a: %w", bridgev2.ErrMediaConvertFailed, err)
			}
		}

		contentType = int(ContentAudio)
		contentMetadata["FILE_SIZE"] = fmt.Sprintf("%d", len(data))
		contentMetadata["contentType"] = fmt.Sprintf("%d", ContentAudio)

		if msg.Content.Info != nil && msg.Content.Info.Duration > 0 {
			contentMetadata["DURATION"] = fmt.Sprintf("%d", msg.Content.Info.Duration)
			contentMetadata["AUDLEN"] = fmt.Sprintf("%d", msg.Content.Info.Duration)
		}

		if plainText {
			plainMediaData = data
		} else {
			originalMediaData = data

			uploadData, keyMaterialB64, err := lc.encryptFileData(data)
			if err != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to encrypt audio data: %w", err))
			}

			oid, err := callLineString(func(client *line.Client) (string, error) {
				return client.UploadOBSWithSID(uploadData, "ema")
			})
			if err != nil {
				return nil, wrapMediaUploadError(fmt.Errorf("failed to upload audio to OBS: %w", err))
			}

			contentMetadata["OID"] = oid
			contentMetadata["SID"] = "ema"
			contentMetadata["ENC_KM"] = keyMaterialB64

			audioPayload := map[string]string{"keyMaterial": keyMaterialB64}
			payload, _ = json.Marshal(audioPayload)

			lc.UserLogin.Bridge.Log.Info().
				Str("oid", oid).
				Int("upload_size", len(uploadData)).
				Msg("Prepared audio message")
		}

	case event.MsgLocation:
		lat, long, err := parseGeoURI(msg.Content.GeoURI)
		if err != nil {
			return nil, wrapConvertError(fmt.Errorf("invalid location: %w", err))
		}
		contentType = int(ContentLocation)
		title, _, _ := strings.Cut(strings.TrimSpace(msg.Content.Body), "\n")
		title = strings.TrimSpace(title)
		if title == "" || strings.Contains(title, "geo:") || strings.HasPrefix(title, "http") {
			title = "Location"
		}
		location = &line.MessageLocation{Title: title, Latitude: lat, Longitude: long}
		if !plainText {
			payload, err = json.Marshal(map[string]any{"location": location})
			if err != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to marshal location payload: %w", err))
			}
		}

	default:
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, effectiveMsgType)
	}

	// Process mentions — set MENTION content metadata for LINE notification
	mentionMeta := lc.buildMentionMetadata(ctx, textBody, msg.Content.Mentions, textMentions)
	for k, v := range mentionMeta {
		contentMetadata[k] = v
	}

	fallBackToPlainText := func() {
		plainText = true
		delete(contentMetadata, "e2eeVersion")
		if contentType == int(ContentText) {
			plainTextBody = textBody
			maps.Copy(contentMetadata, sticonMetadata)
		} else {
			delete(contentMetadata, "OID")
			delete(contentMetadata, "SID")
			delete(contentMetadata, "ENC_KM")
			plainMediaData = originalMediaData
			plainThumbData = originalThumbData
			if len(originalMediaData) > 0 {
				contentMetadata["FILE_SIZE"] = strconv.Itoa(len(originalMediaData))
			}
			if plainImageContentInfo != "" {
				contentMetadata["MEDIA_CONTENT_INFO"] = plainImageContentInfo
			}
		}
	}

	if !plainText && isGroup {
		if errFetch := lc.fetchAndUnwrapGroupKey(ctx, portalMid, 0); line.IsMemberSettingsOff(errFetch) {
			lc.markGroupNoE2EE(portalMid)
			lc.UserLogin.Bridge.Log.Warn().Err(errFetch).Str("chat_mid", portalMid).
				Msg("Group E2EE is off because a member has Letter Sealing off, sending as plain text")
			fallBackToPlainText()
		} else if errFetch != nil {
			lc.UserLogin.Bridge.Log.Debug().Err(errFetch).Str("chat_mid", portalMid).Msg("fetchAndUnwrapGroupKey before encrypt failed")
			if isTerminalCryptoError(errFetch) {
				return nil, errFetch
			}
			if errFetch = lineGroupE2EEFetchFailureError(errFetch); errFetch != nil {
				return nil, errFetch
			}
		}
	}

	// Encryption phase — skip entirely for plain text
	if !plainText {
		if isGroup {
			chunks, err = lc.E2EE.EncryptGroupMessageRaw(portalMid, fromMid, contentType, payload)
			if err != nil {
				if isTerminalCryptoError(err) {
					return nil, err
				}
				if errFetch := lc.fetchAndUnwrapGroupKey(ctx, portalMid, 0); errFetch == nil {
					chunks, err = lc.E2EE.EncryptGroupMessageRaw(portalMid, fromMid, contentType, payload)
				} else if isTerminalCryptoError(errFetch) {
					return nil, errFetch
				} else if errFetch = lineGroupE2EEFetchFailureError(errFetch); errFetch != nil {
					return nil, errFetch
				}
				if isTerminalCryptoError(err) {
					return nil, err
				}
				if err != nil {
					// E2EE setup failed — fall back to plain text
					lc.markGroupNoE2EE(portalMid)
					lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", portalMid).
						Msg("Failed to set up E2EE for group, falling back to plain text")
					fallBackToPlainText()
					chunks = nil
					err = nil
				}
			}
		} else {
			myRaw, myKeyID, errKey := lc.E2EE.MyKeyIDs()
			if errKey != nil {
				return nil, wrapConvertError(fmt.Errorf("missing own E2EE key: %w", errKey))
			}
			sentPeerKey = peerKey.raw
			sentSpecVersion = peerKey.specVersion

			chunks, err = lc.E2EE.EncryptMessageRaw(portalMid, fromMid, myKeyID, peerKey.pub, myRaw, peerKey.raw, contentType, peerKey.specVersion, payload)
			if err == nil && effectiveSpecVersion(peerKey.specVersion) == 1 {
				lc.UserLogin.Bridge.Log.Debug().
					Str("portal", portalMid).
					Int("peer_key_id", peerKey.raw).
					Int("spec_version", peerKey.specVersion).
					Msg("Encrypted 1:1 message with Letter Sealing V1")
			}
		}

		if err != nil {
			return nil, wrapConvertError(fmt.Errorf("encrypt failed: %w", err))
		}
	}

	if plainText {
		lc.UserLogin.Bridge.Log.Info().Str("portal", portalMid).Int("content_type", contentType).Msg("Sending plain text message (no E2EE)")
	}

	if !plainText {
		delete(contentMetadata, "REPLACE")
	}
	now := time.Now().UnixMilli()
	lineMsg := &line.Message{
		ID:              fmt.Sprintf("local-%d", now),
		From:            lc.midOrFallback(),
		To:              portalMid,
		ToType:          int(guessToType(portalMid)),
		SessionID:       0,
		CreatedTime:     json.Number(strconv.FormatInt(now, 10)),
		ContentType:     contentType,
		HasContent:      contentType != int(ContentText) && contentType != int(ContentLocation),
		ContentMetadata: contentMetadata,
	}

	if plainText {
		lineMsg.Text = plainTextBody
		lineMsg.Location = location
	} else {
		lineMsg.Chunks = chunks
		contentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(chunks))
	}

	var relatedMsg *database.Message

	if msg.ReplyTo != nil {
		relatedMsg = msg.ReplyTo
	} else if msg.Content.RelatesTo != nil && msg.Content.RelatesTo.InReplyTo != nil {
		replyToMXID := msg.Content.RelatesTo.InReplyTo.EventID
		if replyToMXID != "" {
			dbMsg, err := lc.UserLogin.Bridge.DB.Message.GetPartByMXID(ctx, replyToMXID)
			if err == nil && dbMsg != nil {
				relatedMsg = dbMsg
			}
		}
	}

	if relatedMsg != nil && relatedMsg.ID != "" && !strings.HasPrefix(string(relatedMsg.ID), "local-") {
		lineMsg.RelatedMessageID = string(relatedMsg.ID)
		lineMsg.MessageRelationType = 3
		lineMsg.RelatedMessageServiceCode = 1
	}

	reqSeq := int(now % 1_000_000_000)
	lc.trackReqSeq(reqSeq)

	sentMsg, err := sendLineMessage(reqSeq, lineMsg)

	retryPlainText := func() {
		fallBackToPlainText()
		lineMsg.Chunks = nil
		lineMsg.Text = plainTextBody
		lineMsg.Location = location
		sentMsg, err = sendLineMessage(lc.nextReqSeq(), lineMsg)
	}

	if err != nil && !isGroup && !plainText && line.IsE2EEReceiverKeyRejected(err) {
		lc.cacheMu.Lock()
		if cached, ok := lc.peerKeys[portalMid]; ok && cached.raw == sentPeerKey && effectiveSpecVersion(cached.specVersion) == effectiveSpecVersion(sentSpecVersion) {
			delete(lc.peerKeys, portalMid)
		}
		lc.cacheMu.Unlock()
		renegKey, errPeer := lc.ensurePeerKeyInfo(ctx, portalMid)
		isMediaContent := contentType != int(ContentText) && contentType != int(ContentLocation)
		if line.IsNoUsableE2EEPublicKey(errPeer) || (errPeer == nil && (!renegKey.allowsContentType(contentType) || (isMediaContent && effectiveSpecVersion(renegKey.specVersion) < 2))) {
			lc.UserLogin.Bridge.Log.Warn().Err(err).
				Str("chat_mid", portalMid).
				Int("content_type", contentType).
				Int("sent_peer_key_id", sentPeerKey).
				Int("negotiated_peer_key_id", renegKey.raw).
				Int("spec_version", renegKey.specVersion).
				Ints("allowed_types", renegKey.allowedTypes).
				Msg("Renegotiated DM does not allow E2EE for this message, resending plain")
			retryPlainText()
		} else if errPeer == nil && (renegKey.raw != sentPeerKey || effectiveSpecVersion(renegKey.specVersion) != effectiveSpecVersion(sentSpecVersion)) {
			myRaw, myKeyID, errKey := lc.E2EE.MyKeyIDs()
			if isTerminalCryptoError(errKey) {
				return nil, wrapConvertError(errKey)
			}
			if errKey != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(errKey).
					Str("chat_mid", portalMid).
					Msg("Missing own E2EE key while retrying after receiver key rejection")
			} else {
				lc.UserLogin.Bridge.Log.Info().Err(err).
					Str("chat_mid", portalMid).
					Int("peer_key_id", renegKey.raw).
					Int("spec_version", renegKey.specVersion).
					Msg("LINE rejected the receiver key, retrying with the renegotiated key")
				retryChunks, errEnc := lc.E2EE.EncryptMessageRaw(portalMid, fromMid, myKeyID, renegKey.pub, myRaw, renegKey.raw, contentType, renegKey.specVersion, payload)
				if isTerminalCryptoError(errEnc) {
					return nil, wrapConvertError(errEnc)
				}
				if errEnc != nil {
					lc.UserLogin.Bridge.Log.Warn().Err(errEnc).
						Str("chat_mid", portalMid).
						Int("peer_key_id", renegKey.raw).
						Int("spec_version", renegKey.specVersion).
						Msg("Failed to re-encrypt DM with renegotiated key")
				} else {
					lineMsg.Chunks = retryChunks
					contentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(retryChunks))
					sentPeerKey = renegKey.raw
					sentSpecVersion = renegKey.specVersion
					sentMsg, err = sendLineMessage(lc.nextReqSeq(), lineMsg)
				}
			}
		} else if errPeer != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(errPeer).
				Str("chat_mid", portalMid).
				Msg("Failed to renegotiate the receiver key after LINE rejected it")
		} else if !line.IsE2EEUnavailable(err) {
			lc.UserLogin.Bridge.Log.Warn().Err(err).
				Str("chat_mid", portalMid).
				Int("content_type", contentType).
				Int("sent_peer_key_id", sentPeerKey).
				Int("negotiated_peer_key_id", renegKey.raw).
				Int("sent_spec_version", sentSpecVersion).
				Int("negotiated_spec_version", renegKey.specVersion).
				Ints("allowed_types", renegKey.allowedTypes).
				Msg("LINE rejected DM E2EE send and renegotiation returned unchanged key parameters")
		}
		if err != nil && !plainText && errPeer == nil && line.IsE2EEUnavailable(err) {
			lc.markPeerNoE2EE(portalMid)
			lc.UserLogin.Bridge.Log.Warn().Err(err).
				Str("chat_mid", portalMid).
				Int("content_type", contentType).
				Int("sent_peer_key_id", sentPeerKey).
				Int("negotiated_peer_key_id", renegKey.raw).
				Int("sent_spec_version", sentSpecVersion).
				Int("negotiated_spec_version", renegKey.specVersion).
				Ints("allowed_types", renegKey.allowedTypes).
				Msg("LINE rejected E2EE for this chat, falling back to plain text")
			retryPlainText()
		}
	}

	if err != nil && !isGroup && !plainText && line.IsE2EERetryPlain(err) {
		lc.UserLogin.Bridge.Log.Warn().Err(err).
			Str("chat_mid", portalMid).
			Int("content_type", contentType).
			Int("sent_peer_key_id", sentPeerKey).
			Int("sent_spec_version", sentSpecVersion).
			Msg("LINE requested plain retry for DM, resending without E2EE")
		retryPlainText()
	}

	// LINE rejects some file types from the Chrome Extension client.
	// Retry by wrapping the file in a ZIP archive (matching Chrome Extension behavior).
	if err != nil && strings.Contains(err.Error(), "Extension does not support file upload") && rawFileData != nil {
		lc.UserLogin.Bridge.Log.Info().Str("file_name", rawFileName).Msg("File upload rejected by LINE, retrying with ZIP wrapping")

		zipData, zipErr := wrapInZip(rawFileName, rawFileData)
		if zipErr != nil {
			return nil, wrapConvertError(fmt.Errorf("failed to wrap file in zip: %w", zipErr))
		}
		zipFileName := rawFileName + ".zip"

		contentMetadata["FILE_NAME"] = zipFileName
		contentMetadata["FILE_SIZE"] = fmt.Sprintf("%d", len(zipData))
		lineMsg.ContentMetadata = contentMetadata

		if plainText {
			plainMediaData = zipData
		} else {
			// Re-encrypt and re-upload the zipped data
			uploadData, keyMaterialB64, encErr := lc.encryptFileData(zipData)
			if encErr != nil {
				return nil, wrapConvertError(fmt.Errorf("failed to encrypt zipped file: %w", encErr))
			}
			oid, uploadErr := callLineString(func(client *line.Client) (string, error) {
				return client.UploadOBSWithSID(uploadData, "emf")
			})
			if uploadErr != nil {
				return nil, wrapMediaUploadError(fmt.Errorf("failed to upload zipped file to OBS: %w", uploadErr))
			}
			contentMetadata["OID"] = oid
			contentMetadata["ENC_KM"] = keyMaterialB64
			lineMsg.ContentMetadata = contentMetadata

			zipPayload, _ := json.Marshal(map[string]string{
				"keyMaterial": keyMaterialB64,
				"fileName":    zipFileName,
			})

			if isGroup {
				chunks, err = lc.E2EE.EncryptGroupMessageRaw(portalMid, fromMid, contentType, zipPayload)
				if err != nil && !errors.Is(err, ltsm.ErrAbort) {
					if errFetch := lc.fetchAndUnwrapGroupKey(ctx, portalMid, 0); errFetch == nil {
						chunks, err = lc.E2EE.EncryptGroupMessageRaw(portalMid, fromMid, contentType, zipPayload)
					} else if errors.Is(errFetch, ltsm.ErrAbort) {
						return nil, errFetch
					} else if errFetch = lineGroupE2EEFetchFailureError(errFetch); errFetch != nil {
						return nil, errFetch
					}
				}
			} else {
				myRaw, myKeyID, errKey := lc.E2EE.MyKeyIDs()
				if errKey != nil {
					return nil, wrapConvertError(fmt.Errorf("missing own E2EE key for zip retry: %w", errKey))
				}
				zipPeerKey, errPeer := lc.ensurePeerKeyInfo(ctx, portalMid)
				if line.IsNoUsableE2EEPublicKey(errPeer) || (errPeer == nil && (!zipPeerKey.allowsContentType(contentType) || effectiveSpecVersion(zipPeerKey.specVersion) < 2)) {
					plainText = true
					plainMediaData = zipData
					delete(contentMetadata, "e2eeVersion")
					delete(contentMetadata, "OID")
					delete(contentMetadata, "SID")
					delete(contentMetadata, "ENC_KM")
					lineMsg.Chunks = nil
				} else if errPeer != nil {
					return nil, wrapSendError(fmt.Errorf("failed to get peer key for zip retry: %w", errPeer))
				} else {
					chunks, err = lc.E2EE.EncryptMessageRaw(portalMid, fromMid, myKeyID, zipPeerKey.pub, myRaw, zipPeerKey.raw, contentType, zipPeerKey.specVersion, zipPayload)
				}
			}
			if !plainText {
				if err != nil {
					return nil, wrapConvertError(fmt.Errorf("failed to encrypt zipped file message: %w", err))
				}
				lineMsg.Chunks = chunks
				contentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(chunks))
			}
		}

		retryReqSeq := int(time.Now().UnixMilli() % 1_000_000_000)
		lc.trackReqSeq(retryReqSeq)

		sentMsg, err = sendLineMessage(retryReqSeq, lineMsg)
	}

	// If LINE rejects with "group key is not registered" (code 99),
	// auto-register a group key and retry the send once.
	if err != nil && isGroup && line.IsGroupKeyNotRegisteredError(err) {
		lc.UserLogin.Bridge.Log.Info().Str("chat_mid", portalMid).
			Msg("SendMessage failed: group key not registered, registering and retrying")
		if regErr := lc.autoRegisterGroupKey(ctx, portalMid); regErr == nil {
			lc.UserLogin.Bridge.Log.Info().Str("chat_mid", portalMid).
				Msg("autoRegisterGroupKey succeeded, retrying send")
			if !plainText && lc.E2EE != nil {
				if fetchErr := lc.fetchAndUnwrapGroupKey(ctx, portalMid, 0); fetchErr == nil {
					chunks, err = lc.E2EE.EncryptGroupMessageRaw(portalMid, fromMid, contentType, payload)
					if err == nil {
						lineMsg.Chunks = chunks
						contentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(chunks))
						lineMsg.Text = ""
					}
				}
			}
			if err == nil {
				retryReqSeq := int(time.Now().UnixMilli() % 1_000_000_000)
				lc.trackReqSeq(retryReqSeq)
				sentMsg, err = sendLineMessage(retryReqSeq, lineMsg)
			}
		} else {
			lc.UserLogin.Bridge.Log.Warn().Str("chat_mid", portalMid).
				Err(regErr).Msg("autoRegisterGroupKey failed, giving up on retry")
		}
	}

	if shouldRetrySendWithoutReplyRelation(lineMsg, err) {
		relatedMessageID := lineMsg.RelatedMessageID
		clearReplyRelation(lineMsg)
		lc.UserLogin.Bridge.Log.Warn().
			Err(err).
			Str("chat_mid", portalMid).
			Str("related_message_id", relatedMessageID).
			Msg("SendMessage failed because LINE could not find reply target, retrying without reply relation")

		retryReqSeq := int(time.Now().UnixMilli() % 1_000_000_000)
		lc.trackReqSeq(retryReqSeq)
		sentMsg, err = sendLineMessage(retryReqSeq, lineMsg)
	}

	if err != nil {
		return nil, wrapSendError(err)
	}
	lc.noteActiveMessageBox(portalMid, sentMsg.ID)

	// For plain media: upload media to r/talk/m/{serverMessageId} after sending
	if plainText && plainMediaData != nil && sentMsg.ID != "" {
		obsType := "image"
		switch contentType {
		case int(ContentVideo):
			obsType = "video"
		case int(ContentAudio):
			obsType = "audio"
		case int(ContentFile):
			obsType = "file"
		}

		if err := callLineErr(func(client *line.Client) error {
			return client.UploadOBSPlain(plainMediaData, sentMsg.ID, obsType)
		}); err != nil {
			return nil, bridgev2.WrapErrorInStatus(fmt.Errorf("failed to upload plain media to OBS: %w", err)).
				WithIsCertain(false).
				WithSendNotice(true).
				WithStatus(event.MessageStatusFail).
				WithMessage("the message was sent to LINE, but the attachment failed to upload")
		}
		lc.UserLogin.Bridge.Log.Info().
			Str("message_id", sentMsg.ID).
			Str("obs_type", obsType).
			Int("media_size", len(plainMediaData)).
			Msg("Uploaded plain media after sending")

		if plainThumbData != nil && contentType != int(ContentImage) {
			previewID := fmt.Sprintf("%s__ud-preview", sentMsg.ID)
			if err := callLineErr(func(client *line.Client) error {
				return client.UploadOBSPlain(plainThumbData, previewID, obsType)
			}); err != nil {
				lc.UserLogin.Bridge.Log.Warn().Err(err).Msg("Failed to upload plain media thumbnail, continuing without it")
			}
		}
	}

	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        networkid.MessageID(sentMsg.ID),
			SenderID:  makeUserID(string(lc.UserLogin.ID)),
			Timestamp: time.UnixMilli(now),
		},
	}, nil
}

// wrapInZip creates a ZIP archive containing a single file with the given name and data.
// LINE's Chrome Extension wraps file uploads in ZIP before sending.
func wrapInZip(fileName string, data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, err := zw.Create(fileName)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func parseGeoURI(uri string) (lat, long float64, err error) {
	coordinates, ok := strings.CutPrefix(uri, "geo:")
	if !ok {
		return 0, 0, fmt.Errorf("uri doesn't have geo: prefix")
	}
	coordinates, _, _ = strings.Cut(coordinates, ";")
	latStr, longStr, ok := strings.Cut(coordinates, ",")
	if !ok {
		return 0, 0, fmt.Errorf("didn't find two numbers separated by a comma")
	}
	longStr, _, _ = strings.Cut(longStr, ",")
	if lat, err = strconv.ParseFloat(latStr, 64); err != nil {
		return 0, 0, fmt.Errorf("latitude is not a number: %w", err)
	}
	if long, err = strconv.ParseFloat(longStr, 64); err != nil {
		return 0, 0, fmt.Errorf("longitude is not a number: %w", err)
	}
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return 0, 0, fmt.Errorf("latitude is outside [-90,90]")
	}
	if math.IsNaN(long) || math.IsInf(long, 0) || long < -180 || long > 180 {
		return 0, 0, fmt.Errorf("longitude is outside [-180,180]")
	}
	return lat, long, nil
}

func isLineAudioFormat(mimeType string) bool {
	mimeType, _, _ = strings.Cut(mimeType, ";")
	switch strings.TrimSpace(mimeType) {
	case "audio/mp4", "audio/x-m4a", "audio/m4a", "audio/mpeg", "audio/mp3":
		return true
	}
	return false
}

func contentTypeForMsgType(msgType event.MessageType) int {
	switch msgType {
	case event.MsgImage:
		return int(ContentImage)
	case event.MsgVideo:
		return int(ContentVideo)
	case event.MsgAudio:
		return int(ContentAudio)
	case event.MsgFile:
		return int(ContentFile)
	case event.MsgLocation:
		return int(ContentLocation)
	default:
		return int(ContentText)
	}
}

func shouldRetrySendWithoutReplyRelation(msg *line.Message, err error) bool {
	return msg != nil && msg.RelatedMessageID != "" && line.IsTalkExceptionNotFound(err)
}

func clearReplyRelation(msg *line.Message) {
	msg.RelatedMessageID = ""
	msg.MessageRelationType = 0
	msg.RelatedMessageServiceCode = 0
	if msg.ContentMetadata != nil {
		delete(msg.ContentMetadata, "message_relation_server_message_id")
		delete(msg.ContentMetadata, "message_relation_type")
		delete(msg.ContentMetadata, "message_relation_service_code")
	}
}

func (lc *LineClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	reqSeq := int(time.Now().UnixMilli() % 1_000_000_000)
	lc.trackReqSeq(reqSeq)

	_, err := lc.callLine(ctx, func(client *line.Client) error {
		return client.UnsendMessage(int64(reqSeq), string(msg.TargetMessage.ID))
	})
	if err != nil && strings.Contains(err.Error(), "message too old") {
		return bridgev2.WrapErrorInStatus(fmt.Errorf("message too old to unsend on LINE (24h limit): %w", err)).
			WithStatus(event.MessageStatusFail).
			WithErrorReason(event.MessageStatusTooOld).
			WithIsCertain(true).
			WithSendNotice(true).
			WithMessage("messages can only be unsent on LINE within 24 hours")
	}
	if line.IsTalkExceptionNotFound(err) {
		return bridgev2.WrapErrorInStatus(err).
			WithStatus(event.MessageStatusFail).
			WithErrorReason(event.MessageStatusUnsupported).
			WithIsCertain(true).
			WithSendNotice(true).
			WithMessage("the message was not found on LINE")
	}
	return wrapSendError(err)
}

// Compile-time assertion that LineClient handles Beeper message-request acceptance.
var _ bridgev2.MessageRequestAcceptingNetworkAPI = (*LineClient)(nil)

// HandleMatrixAcceptMessageRequest is called when the user accepts a Request in Beeper (a
// pending LINE group invitation). It accepts the invitation on the LINE side, joining the chat.
func (lc *LineClient) HandleMatrixAcceptMessageRequest(ctx context.Context, msg *bridgev2.MatrixAcceptMessageRequest) error {
	reqSeq := int64(time.Now().UnixMilli() % 1_000_000_000)
	_, err := lc.callLine(ctx, func(client *line.Client) error {
		return client.AcceptChatInvitation(reqSeq, string(msg.Portal.ID))
	})
	return wrapSendError(err)
}

func (lc *LineClient) buildMentionMetadata(ctx context.Context, body string, mentions *event.Mentions, placed []textMention) map[string]string {
	type spanEntry struct {
		start, end int
		entry      mentionEntry
	}
	var spans []spanEntry
	addMentionee := func(start, end int, entry mentionEntry) bool {
		if start < 0 || start >= end || end > len(body) {
			return false
		}
		for _, span := range spans {
			if start < span.end && end > span.start {
				return false
			}
		}
		startUTF16, startOK := byteIndexToUTF16Offset(body, start)
		endUTF16, endOK := byteIndexToUTF16Offset(body, end)
		if !startOK || !endOK {
			return false
		}
		entry.S, entry.E = strconv.Itoa(startUTF16), strconv.Itoa(endUTF16)
		spans = append(spans, spanEntry{start, end, entry})
		return true
	}

	handled := make(map[id.UserID]bool, len(placed))
	nameCount := make(map[string]int, len(placed))
	for _, mention := range placed {
		if addMentionee(mention.start, mention.end, mentionEntry{M: mention.mid}) {
			handled[mention.userID] = true
			nameCount[strings.TrimPrefix(body[mention.start:mention.end], "@")]++
		}
	}
	if mentions != nil {
		type nameMention struct {
			mid  networkid.UserID
			name string
		}
		var byName []nameMention
		for _, userID := range mentions.UserIDs {
			if handled[userID] {
				continue
			}
			handled[userID] = true
			mid, ok := lc.UserLogin.Bridge.Matrix.ParseGhostMXID(userID)
			if !ok {
				continue
			}
			ghost, err := lc.UserLogin.Bridge.GetExistingGhostByID(ctx, mid)
			if err != nil || ghost == nil || ghost.Name == "" {
				continue
			}
			byName = append(byName, nameMention{mid, ghost.Name})
			nameCount[ghost.Name]++
		}
		for _, mention := range byName {
			if nameCount[mention.name] > 1 {
				continue
			}
			for cursor := 0; cursor < len(body); {
				start, end, ok := findWholeWord(body, cursor, "@"+mention.name)
				if !ok || addMentionee(start, end, mentionEntry{M: string(mention.mid)}) {
					break
				}
				cursor = end
			}
		}
	}
	for cursor := 0; cursor < len(body); {
		start, end, ok := findRoomMention(body, cursor)
		if !ok || addMentionee(start, end, mentionEntry{A: "1"}) {
			break
		}
		cursor = end
	}

	if len(spans) == 0 {
		return nil
	}
	slices.SortFunc(spans, func(a, b spanEntry) int { return a.start - b.start })
	mentionees := make([]mentionEntry, len(spans))
	for i, span := range spans {
		mentionees[i] = span.entry
	}
	mentionJSON, err := json.Marshal(map[string]any{"MENTIONEES": mentionees})
	if err != nil {
		return nil
	}
	return map[string]string{"MENTION": string(mentionJSON)}
}

func findWholeWord(body string, from int, text string) (int, int, bool) {
	for offset := from; offset < len(body); {
		pos := strings.Index(body[offset:], text)
		if pos < 0 {
			break
		}
		start := offset + pos
		end := start + len(text)
		before, _ := utf8.DecodeLastRuneInString(body[:start])
		after, _ := utf8.DecodeRuneInString(body[end:])
		if !isLatinWordRune(before) && !isLatinWordRune(after) {
			return start, end, true
		}
		offset = start + 1
	}
	return 0, 0, false
}

var roomMentionTexts = []string{"@room", "@all", "@everyone"}

func findRoomMention(body string, from int) (int, int, bool) {
	for i := from; i < len(body); i++ {
		if body[i] != '@' {
			continue
		}
		before, _ := utf8.DecodeLastRuneInString(body[:i])
		if isMentionWordRune(before) || strings.ContainsRune("._-+@", before) {
			continue
		}
		for _, text := range roomMentionTexts {
			end := i + len(text)
			if end > len(body) || !strings.EqualFold(body[i:end], text) {
				continue
			}
			if after, _ := utf8.DecodeRuneInString(body[end:]); !isMentionWordRune(after) && after != '-' {
				return i, end, true
			}
		}
	}
	return 0, 0, false
}

func roomMentionToLine(content *event.MessageEventContent, text string) string {
	if content.Mentions == nil || !content.Mentions.Room {
		return text
	}
	var out strings.Builder
	last := 0
	for cursor := 0; cursor < len(text); {
		start, end, ok := findRoomMention(text, cursor)
		if !ok {
			break
		}
		if strings.EqualFold(text[start:end], "@room") {
			out.WriteString(text[last:start])
			out.WriteString("@All")
			last = end
		}
		cursor = end
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

func isMentionWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// CJK names are often written without spaces around them, so only Latin letters break a name match.
func isLatinWordRune(r rune) bool {
	return unicode.In(r, unicode.Latin) || unicode.IsDigit(r) || r == '_'
}
