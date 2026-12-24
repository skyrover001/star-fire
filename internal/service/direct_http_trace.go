package service

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type directHTTPEvents struct {
	reused, write                           string
	gotConnMS, idleMS, writeMS, firstByteMS int64
}

type directHTTPReport struct {
	directHTTPEvents
	route, transportErr, netOp, contextErr, callerErr string
	requestBytes, budgetMS, elapsedMS                 int64
	connGets, status                                  int
}

// Snapshot at Client.Do return. Log after response handling so log I/O is not
// on the path to the first token or included in backend latency samples.
func doDirectHTTP(c *gin.Context, client *http.Client, req *http.Request) (*http.Response, error, directHTTPReport) {
	ctx := req.Context()
	start := time.Now()
	report := directHTTPReport{route: c.FullPath(), requestBytes: req.ContentLength, budgetMS: -1, netOp: "none"}
	if deadline, ok := ctx.Deadline(); ok {
		report.budgetMS = max(0, deadline.Sub(start).Milliseconds())
	}

	// Hooks can overlap and even run after Do returns. Never capture the Gin
	// context in them or hold the lock across network or log I/O.
	var mu sync.Mutex
	var gets int
	empty := directHTTPEvents{reused: "unknown", write: "unknown", gotConnMS: -1, idleMS: -1, writeMS: -1, firstByteMS: -1}
	events := empty
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			mu.Lock()
			gets++
			mu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			events.gotConnMS = time.Since(start).Milliseconds()
			events.reused = strconv.FormatBool(info.Reused)
			if info.WasIdle {
				events.idleMS = info.IdleTime.Milliseconds()
			}
			mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			mu.Lock()
			events.writeMS = time.Since(start).Milliseconds()
			events.write = "ok"
			if info.Err != nil {
				events.write = directHTTPError(info.Err)
			}
			mu.Unlock()
		},
		GotFirstResponseByte: func() {
			mu.Lock()
			events.firstByteMS = time.Since(start).Milliseconds()
			mu.Unlock()
		},
	}
	resp, err := client.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	mu.Lock()
	report.elapsedMS = time.Since(start).Milliseconds()
	report.connGets, report.directHTTPEvents = gets, events
	mu.Unlock()
	// Trace callbacks have no connection ID. A late write after a redirect or
	// transport retry cannot reliably be attributed to the last connection.
	if report.connGets > 1 {
		report.directHTTPEvents = empty
	}
	report.contextErr = directHTTPError(ctx.Err())
	report.callerErr = directHTTPError(c.Request.Context().Err())
	report.transportErr = directHTTPError(err)
	if resp != nil {
		report.status = resp.StatusCode
	}
	var op *net.OpError
	if errors.As(err, &op) {
		report.netOp = op.Op
	}
	return resp, err, report
}

// A raw *url.Error can include the upstream URL and query parameters.
func directHTTPError(err error) string {
	var network net.Error
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, net.ErrClosed):
		return "closed"
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.As(err, &network) && network.Timeout():
		return "timeout"
	default:
		return "other"
	}
}

func (r directHTTPReport) log(attempt, backend, model string, stream bool) {
	log.Printf("[direct-http] attempt=%s backend=%q model=%q route=%q stream=%t request_bytes=%d budget_ms=%d conn_gets=%d got_conn_ms=%d conn_reused=%s conn_idle_ms=%d write_request=%s write_request_ms=%d first_response_byte_ms=%d status=%d transport_error=%s net_op=%s context_error=%s caller_context_error=%s elapsed_ms=%d",
		attempt, backend, model, r.route, stream, r.requestBytes, r.budgetMS, r.connGets, r.gotConnMS, r.reused, r.idleMS, r.write, r.writeMS, r.firstByteMS, r.status, r.transportErr, r.netOp, r.contextErr, r.callerErr, r.elapsedMS)
}
