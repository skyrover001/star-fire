package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"star-fire/internal/models"
	"star-fire/pkg/public"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

var errNodeDisconnected = errors.New("node control connection closed")

// A zero total deadline keeps the single fixed response window for non-streaming requests.
func nodeStreamDeadline(start time.Time, streaming bool) time.Time {
	if !streaming {
		return time.Time{}
	}
	return start.Add(chatMaxDuration())
}

type nodeResponseReader struct {
	conn          *websocket.Conn
	fingerprint   string
	window        time.Duration
	totalDeadline time.Time
	deadline      time.Time
	timeoutReason string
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
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
}

func isNodeHeartbeat(kind string) bool {
	switch kind {
	case public.PING, public.PONG, public.KEEPALIVE:
		return true
	}
	return false
}

func (r *nodeResponseReader) readFrame() (nodeResponseFrame, error) {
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
				r.setWindow(now, "stream idle timeout")
			default:
				continue
			}
		}
		return frame, nil
	}
}

type nodeAttempt struct {
	server      *models.Server
	client      *models.Client
	model       *public.Model
	fingerprint string
	sent        bool
	attached    bool
	finished    bool
	stopRequest func() bool
	stopControl func() bool
}

func reserveNodeAttempt(server *models.Server, client *models.Client, model string) *nodeAttempt {
	m := server.ReserveClient(client, model)
	if m == nil {
		return nil
	}
	return &nodeAttempt{server: server, client: client, model: m}
}

func (a *nodeAttempt) open(ctx context.Context, message public.WSMessage, streamDeadline time.Time) (*nodeResponseReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	control := a.client.ControlContext()
	if control.Err() != nil {
		return nil, errNodeDisconnected
	}
	message.FingerPrint = uuid.NewString()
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
	reader := &nodeResponseReader{fingerprint: a.fingerprint, window: public.CHAT_MAX_TIME * time.Second, totalDeadline: streamDeadline}
	reader.setWindow(time.Now(), "first frame timeout")
	if time.Until(reader.deadline) <= 0 {
		return nil, reader.timeoutError(context.DeadlineExceeded)
	}
	timer := time.NewTimer(time.Until(reader.deadline))
	defer timer.Stop()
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
		a.stopRequest = context.AfterFunc(ctx, func() { _ = conn.Close() })
		a.stopControl = context.AfterFunc(control, func() { _ = conn.Close() })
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
		a.server.DiscardResponse(a.fingerprint)
	}
	if a.sent && !a.finished && a.client.ControlContext().Err() == nil {
		if err := a.client.SendControl(public.WSMessage{
			Type: public.CLOSE, Content: public.ABORT, FingerPrint: a.fingerprint,
		}); err != nil {
			log.Printf("send abort to client %s: %v", a.client.ID, err)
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
