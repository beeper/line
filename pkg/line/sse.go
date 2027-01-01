package line

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/util/shape"

	"github.com/beeper/line/pkg/thrift"
)

var newSSEHTTPClient = func() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
		},
	}
}

var ErrSSEIdleTimeout = errors.New("SSE idle timeout")

const SSEEventOpen = "open"

const maxSSEErrorBodyBytes = 4096

const defaultSSEIdleTimeout = 150 * time.Second

var sseIdleTimeout = defaultSSEIdleTimeout

const (
	pushServiceTalk = 8
	pushSubsMask    = 1 << (pushServiceTalk - 1) // 128

	pushFrameStatus         = 0
	pushFramePing           = 1
	pushFrameSignOnRequest  = 2
	pushFrameSignOnResponse = 3
	pushFramePush           = 4

	pushPingAck         = 1
	pushPingAckRequired = 2
	pushAck             = 1
	pushAckRequired     = 2

	pushPingIntervalSec = 30
	pushSyncBatchSize   = 100
)

func IsSSEIdleTimeout(err error) bool {
	return errors.Is(err, ErrSSEIdleTimeout)
}

func NewSSETalkException(data string) error {
	var parsed struct {
		Name   string `json:"name"`
		Code   *int   `json:"code"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil || parsed.Code == nil {
		if dataShape := shape.JSON([]byte(data), 2); len(dataShape) > 0 {
			return fmt.Errorf("SSE talkException (len=%d, shape=%s)", len(data), strings.Join(dataShape, ","))
		}
		return fmt.Errorf("SSE talkException (len=%d)", len(data))
	}
	name := parsed.Name
	if name == "" {
		name = "TalkException"
	}
	return &TalkExceptionError{
		Service: name,
		Method:  "sync",
		Code:    *parsed.Code,
		Reason:  parsed.Reason,
	}
}

type SyncResponse struct {
	Operations           []Operation
	HasMoreOps           bool
	GlobalRevision       int64
	IndividualRevision   int64
	FullSyncNextRevision int64
}

func buildSyncCallBytes(lastRev, globalRev, individualRev int64, count int) ([]byte, error) {
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI64, Value: lastRev},
		{ID: 2, Type: thrift.TypeI32, Value: int32(count)},
		{ID: 3, Type: thrift.TypeI64, Value: globalRev},
		{ID: 4, Type: thrift.TypeI64, Value: individualRev},
	}
	return thrift.WriteCompactCall("sync", 0, []thrift.Field{
		{ID: 1, Type: thrift.TypeStruct, Value: reqFields},
	})
}

func decodeSyncResponseStruct(st thrift.Struct) (*SyncResponse, int) {
	res := &SyncResponse{}
	if st == nil {
		return res, 0
	}
	if fs := st.Struct(2); fs != nil {
		res.FullSyncNextRevision = fs.I64(2)
	}
	nonStructOps := 0
	if opResp := st.Struct(1); opResp != nil {
		res.HasMoreOps = opResp.Bool(2)
		if ge := opResp.Struct(3); ge != nil {
			res.GlobalRevision = ge.I64(2)
		}
		if ie := opResp.Struct(4); ie != nil {
			res.IndividualRevision = ie.I64(2)
		}
		for _, item := range opResp.List(1) {
			if os := thrift.AsStruct(item); os != nil {
				res.Operations = append(res.Operations, decodeOperation(os))
			} else {
				nonStructOps++
			}
		}
	}
	return res, nonStructOps
}

func (c *Client) decodeSyncResponse(ctx context.Context, st thrift.Struct) *SyncResponse {
	res, nonStructOps := decodeSyncResponseStruct(st)
	if st != nil {
		if !st.Has(1) && !st.Has(2) && len(st) > 0 {
			c.logger(ctx).Warn().
				Ints("sync_field_ids", st.FieldIDs()).
				Msg("LINE sync response contained unexpected field IDs")
		}
		if nonStructOps > 0 {
			opResp := st.Struct(1)
			c.logger(ctx).Warn().
				Int("non_struct_ops", nonStructOps).
				Ints("op_resp_field_ids", opResp.FieldIDs()).
				Msg("LINE sync response contained non-struct operation entries")
		}
	}
	return res
}

// Sync performs a single /SYNC4 poll request against LEGY.
func (c *Client) Sync(ctx context.Context, lastRev, globalRev, individualRev int64, count int) (*SyncResponse, error) {
	if count <= 0 {
		count = pushSyncBatchSize
	}
	reqFields := []thrift.Field{
		{ID: 1, Type: thrift.TypeI64, Value: lastRev},
		{ID: 2, Type: thrift.TypeI32, Value: int32(count)},
		{ID: 3, Type: thrift.TypeI64, Value: globalRev},
		{ID: 4, Type: thrift.TypeI64, Value: individualRev},
	}
	reply, err := c.callThrift(
		ctx,
		SyncPath,
		ProtocolCompact,
		"sync",
		[]thrift.Field{{ID: 1, Type: thrift.TypeStruct, Value: reqFields}},
		nil,
		180*time.Second,
	)
	if err != nil {
		return nil, err
	}
	return c.decodeSyncResponse(ctx, reply.Struct(0)), nil
}

func buildPushFrame(frameType byte, payload []byte) []byte {
	out := make([]byte, 3+len(payload))
	binary.BigEndian.PutUint16(out[0:2], uint16(len(payload)))
	out[2] = frameType
	copy(out[3:], payload)
	return out
}

func buildSignOnRequestFrame(reqID uint16, service byte, thriftBody []byte) []byte {
	payload := make([]byte, 6+len(thriftBody))
	binary.BigEndian.PutUint16(payload[0:2], reqID)
	payload[2] = service
	payload[3] = 0
	binary.BigEndian.PutUint16(payload[4:6], uint16(len(thriftBody)))
	copy(payload[6:], thriftBody)
	return buildPushFrame(pushFrameSignOnRequest, payload)
}

// ListenSSE connects to LINE's HTTP/2 /PUSH/1/subs operation stream and blocks,
// emitting events via callback with the same contract expected by connector/sync.go.
func (c *Client) ListenSSE(ctx context.Context, localRev int64, callback func(event, data string)) error {
	fullURL := fmt.Sprintf("%s%s?m=%d", c.baseURL(), PushPath, pushSubsMask)

	pr, pw := io.Pipe()
	writeCh := make(chan []byte, 32)
	writeDone := make(chan struct{})
	var closeOnce sync.Once
	closeWriter := func() {
		closeOnce.Do(func() {
			close(writeDone)
			_ = pw.Close()
		})
	}
	go func() {
		for {
			select {
			case <-writeDone:
				return
			case frame := <-writeCh:
				if _, err := pw.Write(frame); err != nil {
					closeWriter()
					return
				}
			}
		}
	}()
	sendFrame := func(frame []byte) error {
		select {
		case <-writeDone:
			return io.ErrClosedPipe
		case writeCh <- frame:
			return nil
		default:
			select {
			case <-writeDone:
				return io.ErrClosedPipe
			case <-ctx.Done():
				return ctx.Err()
			case writeCh <- frame:
				return nil
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, pr)
	if err != nil {
		closeWriter()
		return err
	}
	c.setLEGYHeaders(req, http.MethodPost, true)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/octet-stream")

	var reqIDCounter uint32
	nextReqID := func() uint16 {
		n := atomic.AddUint32(&reqIDCounter, 1)
		id := uint16(n & 0x7fff)
		if id == 0 {
			id = 1
		}
		return id
	}

	var globalRev, individualRev int64
	sendSync := func(rev, gRev, iRev int64) error {
		body, encErr := buildSyncCallBytes(rev, gRev, iRev, pushSyncBatchSize)
		if encErr != nil {
			return encErr
		}
		return sendFrame(buildSignOnRequestFrame(nextReqID(), pushServiceTalk, body))
	}

	// Queue initial status + sign-on sync frames so HTTP/2 headers and initial
	// frames flow immediately without deadlocking on client.Do.
	if err := sendFrame(buildPushFrame(pushFrameStatus, []byte{0, 0, pushPingIntervalSec})); err != nil {
		closeWriter()
		return err
	}
	if err := sendSync(localRev, globalRev, individualRev); err != nil {
		closeWriter()
		return err
	}

	stopWriterOnCancel := context.AfterFunc(ctx, closeWriter)
	defer stopWriterOnCancel()
	defer closeWriter()

	sseClient := newSSEHTTPClient()
	defer sseClient.CloseIdleConnections()
	resp, err := sseClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxSSEErrorBodyBytes))
		if bodyText := strings.TrimSpace(string(body)); bodyText != "" {
			return newHTTPError(resp.StatusCode, "SSE error: %d: %s", resp.StatusCode, bodyText)
		}
		return newHTTPError(resp.StatusCode, "SSE error: %d", resp.StatusCode)
	}

	callback(SSEEventOpen, "")

	idleTimeout := sseIdleTimeout
	var idleTimedOut atomic.Bool
	var idleTimer *time.Timer
	if idleTimeout > 0 {
		idleTimer = time.AfterFunc(idleTimeout, func() {
			idleTimedOut.Store(true)
			closeWriter()
			_ = resp.Body.Close()
		})
		defer idleTimer.Stop()
	}
	stopContextClose := context.AfterFunc(ctx, func() {
		closeWriter()
		_ = resp.Body.Close()
	})
	defer stopContextClose()

	fragments := make(map[uint16][]byte)
	var hdr [3]byte

	for {
		if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
			if idleTimedOut.Load() {
				return fmt.Errorf("%w after %s", ErrSSEIdleTimeout, idleTimeout)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		if idleTimer != nil {
			idleTimer.Reset(idleTimeout)
		}

		payloadLen := int(binary.BigEndian.Uint16(hdr[0:2]))
		frameType := hdr[2]
		payload := make([]byte, payloadLen)
		if payloadLen > 0 {
			if _, err := io.ReadFull(resp.Body, payload); err != nil {
				if idleTimedOut.Load() {
					return fmt.Errorf("%w after %s", ErrSSEIdleTimeout, idleTimeout)
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return err
			}
		}

		switch frameType {
		case pushFramePing:
			if len(payload) < 3 {
				continue
			}
			pingType := payload[0]
			pingID := binary.BigEndian.Uint16(payload[1:3])
			if pingType == pushPingAckRequired {
				ack := make([]byte, 3)
				ack[0] = pushPingAck
				binary.BigEndian.PutUint16(ack[1:3], pingID)
				if err := sendFrame(buildPushFrame(pushFramePing, ack)); err != nil {
					return err
				}
			}
			callback("ping", "")

		case pushFrameSignOnResponse:
			if len(payload) < 2 {
				continue
			}
			reqWord := binary.BigEndian.Uint16(payload[0:2])
			reqID := reqWord & 0x7fff
			isFin := (reqWord & 0x8000) != 0
			chunk := payload[2:]

			if !isFin {
				fragments[reqID] = append(fragments[reqID], chunk...)
				continue
			}
			if prev, ok := fragments[reqID]; ok {
				chunk = append(prev, chunk...)
				delete(fragments, reqID)
			}

			parsed, decErr := decodePushSyncPayload(chunk)
			if decErr != nil {
				evt := c.logger(ctx).Warn().Err(decErr).Int("payload_len", len(chunk))
				if len(chunk) > 0 {
					evt = evt.Uint8("first_byte", chunk[0])
				}
				evt.Msg("Failed to decode LINE push sync payload")
				return fmt.Errorf("decode push sync payload: %w", decErr)
			}

			if !parsed.Has(0) && parsed.Has(1) {
				exc := parsed.Struct(1)
				if exc == nil {
					c.logger(ctx).Warn().
						Ints("reply_field_ids", parsed.FieldIDs()).
						Msg("LINE push sync reply had non-struct exception field")
				}
				excJSON, _ := json.Marshal(map[string]any{
					"name":   "TalkException",
					"code":   int(exc.I32(1)),
					"reason": exc.Str(2),
				})
				callback("talkException", string(excJSON))
				continue
			}
			if !parsed.Has(0) && len(parsed) > 0 {
				c.logger(ctx).Warn().
					Ints("reply_field_ids", parsed.FieldIDs()).
					Msg("LINE push sync reply contained unexpected non-zero field IDs")
			}

			syncResp := c.decodeSyncResponse(ctx, parsed.Struct(0))
			if syncResp.FullSyncNextRevision > 0 {
				localRev = syncResp.FullSyncNextRevision
				fsJSON, _ := json.Marshal(map[string]string{
					"nextRevision": strconv.FormatInt(syncResp.FullSyncNextRevision, 10),
				})
				callback("fullSync", string(fsJSON))
			}
			if syncResp.GlobalRevision > 0 {
				globalRev = syncResp.GlobalRevision
			}
			if syncResp.IndividualRevision > 0 {
				individualRev = syncResp.IndividualRevision
			}
			for _, op := range syncResp.Operations {
				if rev, err := op.Revision.Int64(); err == nil && rev > localRev {
					localRev = rev
				}
				opJSON, err := json.Marshal(op)
				if err != nil {
					continue
				}
				callback("operation", string(opJSON))
			}

			if err := sendSync(localRev, globalRev, individualRev); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return err
			}

		case pushFramePush:
			if len(payload) < 6 {
				continue
			}
			pushType := payload[0]
			serviceType := payload[1]
			pushID := binary.BigEndian.Uint32(payload[2:6])
			if pushType == pushAckRequired {
				ack := make([]byte, 6)
				ack[0] = pushAck
				ack[1] = serviceType
				binary.BigEndian.PutUint32(ack[2:6], pushID)
				if err := sendFrame(buildPushFrame(pushFramePush, ack)); err != nil {
					return err
				}
			}

		default:
			c.logger(ctx).Debug().
				Uint8("frame_type", frameType).
				Int("payload_len", len(payload)).
				Msg("Ignoring unknown LINE push frame type")
		}
	}
}

func decodePushSyncPayload(data []byte) (thrift.Struct, error) {
	if len(data) >= 2 && data[0] == 0x82 && data[1]&0x1f == 1 {
		if _, st, err := thrift.ReadCompactReply(data); err == nil {
			return st, nil
		}
	}
	st, tmcErr := thrift.ReadMoreCompact(data)
	if tmcErr == nil {
		return st, nil
	}
	_, st, compactErr := thrift.ReadCompactReply(data)
	if compactErr == nil {
		return st, nil
	}
	return nil, errors.Join(tmcErr, compactErr)
}
