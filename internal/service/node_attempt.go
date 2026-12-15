package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"star-fire/internal/models"
	"star-fire/pkg/public"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

var errNodeDisconnected = errors.New("node control connection closed")
var errChatLaunchExpired = errors.New("chat dispatch window expired")

// A zero total deadline keeps the single fixed response window for non-streaming requests.
func nodeStreamDeadline(start time.Time, streaming bool) time.Time {
	if !streaming {
		return time.Time{}
	}
	return start.Add(chatMaxDuration())
}

type nodeResponseReader struct {
	conn           *websocket.Conn
	fingerprint    string
	clientID       string
	requestCtx     context.Context
	controlCtx     context.Context
	progressFrames int
	pendingUsage   json.RawMessage
	lastProgress   time.Time
	window         time.Duration
	totalDeadline  time.Time
	deadline       time.Time
	timeoutReason  string
}

func (r *nodeResponseReader) setWindow(start time.Time, reason string) {
	r.deadline, r.timeoutReason = start.Add(r.window), reason
	if !r.totalDeadline.IsZero() && !r.totalDeadline.After(r.deadline) {
		r.deadline, r.timeoutReason = r.totalDeadline, "chat total timeout"
	}
}

func (r *nodeResponseReader) timeoutError(err error) error {
	return fmt.Errorf("%s (fingerprint %s): %w", r.timeoutReason, r.fingerprint, err)
}

// Keep the original JSON for chat conversion and SSE forwarding.
type nodeResponseFrame struct {
	Type        string                    `json:"type"`
	Content     json.RawMessage           `json:"content"`
	Fingerprint string                    `json:"fingerprint"`
	ErrorInfo   *public.UpstreamErrorInfo `json:"error_info,omitempty"`
}

func isNodeHeartbeat(kind string) bool {
	switch kind {
	case public.PING, public.PONG, public.KEEPALIVE:
		return true
	}
	return false
}

func (r *nodeResponseReader) readFrame() (nodeResponseFrame, error) {
	frame, err := r.nextFrame()
	if err != nil && r.requestCtx != nil {
		now := time.Now()
		idleMS := int64(-1)
		if !r.lastProgress.IsZero() {
			idleMS = now.Sub(r.lastProgress).Milliseconds()
		}
		log.Printf("ts_ms=%d side=gateway fp=%s event=response_ws_read_error node=%s progress_frames=%d idle_ms=%d request_ctx=%v control_ctx=%v read_err=%q",
			now.UnixMilli(), r.fingerprint, r.clientID, r.progressFrames, idleMS, r.requestCtx.Err(), r.controlCtx.Err(), err)
	}
	return frame, err
}

func (r *nodeResponseReader) nextFrame() (nodeResponseFrame, error) {
	for {
		var frame nodeResponseFrame
		// Gorilla may already have a complete frame buffered when the deadline expires.
		if !time.Now().Before(r.deadline) {
			return frame, r.timeoutError(context.DeadlineExceeded)
		}
		if err := r.conn.SetReadDeadline(r.deadline); err != nil {
			return frame, err
		}
		if err := r.conn.ReadJSON(&frame); err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				err = r.timeoutError(err)
			}
			return frame, err
		}
		now := time.Now()
		if !now.Before(r.deadline) {
			return frame, r.timeoutError(context.DeadlineExceeded)
		}
		if r.totalDeadline.IsZero() {
			return frame, nil
		}
		if isNodeHeartbeat(frame.Type) {
			continue
		}
		if frame.Type == public.MESSAGE_STREAM {
			// A stream envelope can carry upstream keepalives or metadata before any model output.
			var chunk struct {
				Type    string          `json:"type"`
				Choices []struct{}      `json:"choices"`
				Usage   *struct{}       `json:"usage"`
				Error   json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(frame.Content, &chunk); err != nil {
				return frame, fmt.Errorf("invalid stream frame (fingerprint %s): %w", r.fingerprint, err)
			}
			switch {
			case isNodeHeartbeat(chunk.Type):
				continue
			case chunk.Type == "error" || (len(chunk.Error) > 0 && string(chunk.Error) != "null"):
				return frame, nil // Let the format handler report the upstream error.
			case len(chunk.Choices) > 0 || chunk.Usage != nil,
				chunk.Type == "message_start", chunk.Type == "message_delta", chunk.Type == "message_stop",
				chunk.Type == "content_block_start", chunk.Type == "content_block_delta", chunk.Type == "content_block_stop",
				strings.HasPrefix(chunk.Type, "response."):
				r.progressFrames++
				r.lastProgress = now
				r.setWindow(now, "stream idle timeout")
			default:
				continue
			}
		}
		return frame, nil
	}
}

type nodeAttempt struct {
	server          *models.Server
	client          *models.Client
	model           *public.Model
	fingerprint     string
	sent            bool
	dispatchStarted bool
	launchEnd       time.Time
	attached        bool
	finished        bool
	noteClose       func(string)
	stopRequest     func() bool
	stopControl     func() bool
}

func reserveNodeAttempt(server *models.Server, client *models.Client, p models.ChatSelection) *nodeAttempt {
	m := server.ReserveLegacyChat(p, client)
	if m == nil {
		return nil
	}
	return &nodeAttempt{server: server, client: client, model: m}
}

func reserveLegacyChatNode(ctx context.Context, s *models.Server, c *models.Client, p *models.ChatSelection) (*nodeAttempt, error) {
	n := reserveNodeAttempt(s, c, *p)
	if n == nil {
		return nil, nil
	}
	m := n.model
	ok, err := p.CheckReservedPrice(ctx, s, models.ChatPrice{IPPM: m.IPPM, OPPM: m.OPPM, CIPPM: m.CIPPM}, true)
	if !ok {
		n.close()
		return nil, err
	}
	return n, nil
}

func (a *nodeAttempt) open(ctx context.Context, message public.WSMessage, streamDeadline time.Time) (*nodeResponseReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	control := a.client.ControlContext()
	if control.Err() != nil {
		return nil, errNodeDisconnected
	}
	if a.fingerprint == "" {
		a.fingerprint = uuid.NewString()
	}
	message.FingerPrint = a.fingerprint
	ready := a.server.ExpectResponse(message.FingerPrint)
	if ready == nil {
		return nil, errors.New("duplicate response fingerprint")
	}
	a.fingerprint = message.FingerPrint
	if db := a.server.ClientFingerprintDB; db != nil {
		if err := db.SaveFingerprint(a.fingerprint, a.client.ID, "preparing"); err != nil {
			log.Printf("save fingerprint %s: %v", a.fingerprint, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reader := &nodeResponseReader{fingerprint: a.fingerprint, clientID: a.client.ID, requestCtx: ctx, controlCtx: control,
		window: public.CHAT_MAX_TIME * time.Second, totalDeadline: streamDeadline}
	reader.setWindow(time.Now(), "first frame timeout")
	if time.Until(reader.deadline) <= 0 {
		return nil, reader.timeoutError(context.DeadlineExceeded)
	}
	timer := time.NewTimer(time.Until(reader.deadline))
	defer timer.Stop()
	if !a.launchEnd.IsZero() && !time.Now().Before(a.launchEnd) {
		return nil, errChatLaunchExpired
	}
	a.dispatchStarted = true
	if err := a.client.SendControl(message); err != nil {
		return nil, err
	}
	a.sent = true
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-control.Done():
		return nil, errNodeDisconnected
	case <-timer.C:
		return nil, reader.timeoutError(context.DeadlineExceeded)
	case conn := <-ready:
		reader.conn = conn
		var firstClose sync.Once
		a.noteClose = func(reason string) {
			firstClose.Do(func() {
				log.Printf("ts_ms=%d side=gateway fp=%s event=response_ws_close reason=%s request_ctx=%v control_ctx=%v",
					time.Now().UnixMilli(), a.fingerprint, reason, ctx.Err(), control.Err())
			})
		}
		closeResponse := func(reason string) {
			a.noteClose(reason)
			_ = conn.Close()
		}
		a.stopRequest = context.AfterFunc(ctx, func() { closeResponse("request_ctx_done") })
		a.stopControl = context.AfterFunc(control, func() { closeResponse("control_ctx_done") })
		a.attached = true
		if db := a.server.ClientFingerprintDB; db != nil {
			if err := db.UpdateFingerprint(a.fingerprint, a.client.ID, "transmitting"); err != nil {
				log.Printf("mark fingerprint %s transmitting: %v", a.fingerprint, err)
			}
		}
		return reader, nil
	}
}

// close is deferred by the attempt's owner, including when no request was sent.
func (a *nodeAttempt) close() {
	if a.stopRequest != nil {
		a.stopRequest()
		a.stopControl()
	}
	if a.fingerprint != "" {
		if a.noteClose != nil {
			if a.finished {
				a.noteClose("attempt_finished")
			} else {
				a.noteClose("attempt_cleanup")
			}
		} else {
			log.Printf("ts_ms=%d side=gateway fp=%s event=response_waiter_discard", time.Now().UnixMilli(), a.fingerprint)
		}
		a.server.DiscardResponse(a.fingerprint)
	}
	if a.sent && !a.finished {
		if err := a.client.ControlContext().Err(); err != nil {
			log.Printf("ts_ms=%d side=gateway fp=%s event=abort_skipped control_ctx=%v", time.Now().UnixMilli(), a.fingerprint, err)
		} else {
			err := a.client.SendControl(public.WSMessage{Type: public.CLOSE, Content: public.ABORT, FingerPrint: a.fingerprint})
			log.Printf("ts_ms=%d side=gateway fp=%s event=abort_dispatch node=%s dispatch_err=%v", time.Now().UnixMilli(), a.fingerprint, a.client.ID, err)
		}
	}
	a.client.ReleaseConnection()
	if db := a.server.ClientFingerprintDB; db != nil && a.fingerprint != "" {
		var err error
		if a.attached {
			err = db.UpdateFingerprint(a.fingerprint, a.client.ID, "completed")
		} else {
			err = db.DeleteFingerprint(a.fingerprint)
		}
		if err != nil {
			log.Printf("clean up fingerprint %s: %v", a.fingerprint, err)
		}
	}
}
