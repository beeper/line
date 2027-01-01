package handlers

import (
	"fmt"
	"strconv"
	"strings"

	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/line/pkg/line"
)

func formatCallDuration(durationSec int) string {
	mins := durationSec / 60
	secs := durationSec % 60
	if mins > 0 {
		return fmt.Sprintf("%dm%02ds", mins, secs)
	}
	return fmt.Sprintf("%ds", secs)
}

// ConvertIncomingCall builds a live incoming-call card for LINE op 50 ringing events.
func (h *Handler) ConvertIncomingCall(callType event.BeeperActionMessageCallType) *bridgev2.ConvertedMessage {
	label := "voice"
	if callType == event.BeeperActionMessageCallTypeVideo {
		label = "video"
	}
	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType: event.MsgText,
					Body:    fmt.Sprintf("Incoming %s call. Use the LINE app to answer.", label),
					BeeperActionMessage: &event.BeeperActionMessage{
						Type:     event.BeeperActionMessageCall,
						CallType: callType,
					},
				},
			},
		},
	}
}

// ConvertCall converts a LINE call event to a Matrix call action message.
func (h *Handler) ConvertCall(data line.Message, relatesTo *event.RelatesTo, fromMe bool) (*bridgev2.ConvertedMessage, error) {
	callType := "Voice"
	beeperCallType := event.BeeperActionMessageCallTypeVoice
	if data.ContentMetadata["TYPE"] == "V" || data.ContentMetadata["GC_MEDIA_TYPE"] == "VIDEO" {
		callType = "Video"
		beeperCallType = event.BeeperActionMessageCallTypeVideo
	}

	durationMs, _ := strconv.Atoi(data.ContentMetadata["DURATION"])
	duration := durationMs / 1000

	var body string
	switch {
	case data.ContentMetadata["GC_EVT_TYPE"] != "":
		switch data.ContentMetadata["GC_EVT_TYPE"] {
		case "S":
			body = fmt.Sprintf("Group %s call started", strings.ToLower(callType))
		case "E":
			if duration > 0 {
				body = fmt.Sprintf("Group %s call (%s)", strings.ToLower(callType), formatCallDuration(duration))
			} else {
				body = "Group call ended"
			}
		default:
			line.AddSafeUpperEnumField(
				h.Log.Debug().
					Str("msg_id", data.ID).
					Strs("metadata_keys", shape.Keys(data.ContentMetadata)),
				"gc_evt_type", data.ContentMetadata["GC_EVT_TYPE"], false, 12,
			).Msg("Ignoring unsupported LINE group call event type")
			return nil, nil
		}
	case duration > 0:
		body = fmt.Sprintf("%s call (%s)", callType, formatCallDuration(duration))
	case fromMe:
		body = fmt.Sprintf("Unanswered %s call", strings.ToLower(callType))
	default:
		body = fmt.Sprintf("Missed %s call", strings.ToLower(callType))
	}

	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{
			{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType:   event.MsgText,
					Body:      body,
					RelatesTo: relatesTo,
					BeeperActionMessage: &event.BeeperActionMessage{
						Type:     event.BeeperActionMessageCall,
						CallType: beeperCallType,
					},
				},
			},
		},
	}, nil
}
