package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

// All modes use inclusive input totals. Only the bill counts Anthropic
// cache writes at the cache price; translated responses and feedback use reads.
type chatUsage struct {
	public.CanonicalUsage
	billableCache int
	invalid       bool
}

func normalizeChatUsage(raw *public.CanonicalUsage, upstream string) chatUsage {
	if raw == nil {
		return chatUsage{}
	}
	u := *raw
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.TotalTokens < 0 || u.InputTokens != u.TotalTokens-u.OutputTokens ||
		u.CacheCreationTokens < 0 || u.CacheCreationTokens > u.CachedTokens {
		return chatUsage{invalid: true}
	}
	if upstream == public.FormatAnthropic {
		if u.CachedTokens > math.MaxInt-u.TotalTokens {
			return chatUsage{invalid: true}
		}
		u.InputTokens += u.CachedTokens
		u.TotalTokens += u.CachedTokens
		u.CachedTokens -= u.CacheCreationTokens
		u.AnthropicRaw = false
	} else if u.CacheCreationTokens != 0 || u.CachedTokens > u.InputTokens {
		return chatUsage{invalid: true}
	}
	return chatUsage{CanonicalUsage: u, billableCache: raw.CachedTokens}
}

type chatResult struct {
	failure                           chatFailure
	usage                             chatUsage
	response                          *public.CanonicalResponse
	writer                            format.UserStreamWriter
	completed, downstream, dispatched bool
	forwardedError                    bool
}

type chatExchange struct {
	plan         *chatPlan
	target       models.ChatCandidate
	fp           string
	upstream     format.Converter
	writer       format.UserStreamWriter
	acc          format.StreamAccumulator
	legacy       bool
	pendingUsage []byte
	started      time.Time
	observed     bool
}

func (x *chatExchange) run(c *gin.Context, server *models.Server, deadline, launchEnd time.Time) (result chatResult) {
	ctx := c.Request.Context()
	var node *nodeAttempt
	if b := x.target.Direct; b != nil {
		defer b.DecrActive()
	} else {
		node = &nodeAttempt{server: server, client: x.target.Node, model: x.target.Model, fingerprint: x.fp, launchEnd: launchEnd}
		defer node.close()
	}
	x.started = time.Now()
	up, err := format.GetConverter(x.target.Format)
	if err != nil {
		return localChatFailure()
	}
	x.upstream = format.WithRequestTools(up, x.plan.upstreamRequest(x.target.Format).Tools)
	body, err := x.plan.requestBody(x.target, up)
	if err != nil {
		return localChatFailure()
	}
	if x.plan.canonical.Stream {
		x.initStream(c)
	}
	if ctx.Err() != nil {
		return chatResult{downstream: true}
	}
	if node == nil {
		return x.direct(c, body, deadline, launchEnd)
	}
	reader, err := node.open(ctx, public.WSMessage{Type: public.MESSAGE, Content: body, Format: x.target.Format, TargetRouteID: x.target.RouteID, TargetGeneration: x.target.Generation}, nodeStreamDeadline(deadline.Add(-chatMaxDuration()), x.plan.canonical.Stream))
	if errors.Is(err, errChatLaunchExpired) {
		return chatResult{failure: chatFailure{reason: "launch_window_expired"}}
	}
	if err != nil {
		return chatResult{dispatched: node.sent || node.dispatchStarted, failure: chatFailure{reason: "node_unavailable", scope: "node"}}
	}
	return x.readNode(c, node, reader)
}

func (x *chatExchange) initStream(c *gin.Context) {
	if x.target.Format != x.plan.userFormat {
		x.writer = x.plan.newUserStreamWriter(c)
	}
	if conv, ok := x.upstream.(format.AccumulatingConverter); ok {
		x.acc = conv.NewStreamAccumulator()
	}
}

func (x *chatExchange) readNode(c *gin.Context, node *nodeAttempt, reader *nodeResponseReader) (result chatResult) {
	ctx := c.Request.Context()
	for {
		frame, err := reader.readFrame()
		if err != nil {
			return chatResult{dispatched: true, failure: chatFailure{reason: "node_stream_interrupted", scope: "node"}}
		}
		if ctx.Err() != nil {
			return chatResult{downstream: true, dispatched: true}
		}
		if frame.Type == public.MODEL_ERROR {
			node.finished = true
			failure := nodeFailure(frame, x.fp, x.target, time.Now())
			if x.legacy && failure.status != 0 && !c.Writer.Written() {
				kind := "invalid_request_error"
				if failure.status == http.StatusNotFound {
					kind = "not_found_error"
				}
				writeAPIError(c, failure.status, format.IsAnthropic(x.plan.userConv), kind, frame.errorMessage())
				return chatResult{dispatched: true, forwardedError: true}
			}
			return chatResult{failure: failure, dispatched: true}
		}
		if frame.Fingerprint != "" && frame.Fingerprint != x.fp {
			return chatResult{failure: transient("unverified_frame"), dispatched: true}
		}
		switch {
		case isNodeHeartbeat(frame.Type):
			continue
		case !x.plan.canonical.Stream && frame.Type == public.MESSAGE:
			result = x.completeBody(c, frame.Content)
			node.finished = true
		case x.plan.canonical.Stream && frame.Type == public.MESSAGE_STREAM:
			result = x.chunk(c, frame.Content, false, false)
		case x.plan.canonical.Stream && frame.Type == public.CLOSE:
			if !frame.isChatDoneClose() && len(frame.Content) > 0 && string(frame.Content) != "null" {
				result = protocolFailure()
			} else {
				result = x.chunk(c, nil, true, frame.isChatDoneClose())
			}
			node.finished = true
		default:
			result = protocolFailure()
		}
		if result.completed || result.failure.reason != "" || result.downstream {
			result.dispatched = true
			node.finished = node.finished || result.completed
			return result
		}
	}
}

func protocolFailure() chatResult { return chatResult{failure: transient("protocol")} }
func localChatFailure() chatResult {
	return chatResult{failure: chatFailure{reason: "adapter_error", status: http.StatusInternalServerError}}
}

func (x *chatExchange) direct(c *gin.Context, body []byte, deadline, launchEnd time.Time) (result chatResult) {
	ctx, cancel := context.WithDeadline(c.Request.Context(), deadline)
	defer cancel()
	b := x.target.Direct
	endpoint := map[string]string{
		public.FormatOpenAI:    "/chat/completions",
		public.FormatAnthropic: "/messages",
		public.FormatResponses: "/responses",
	}[x.target.Format]
	if endpoint == "" {
		return localChatFailure()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(b.BaseURL, "/")+endpoint, bytes.NewReader(body))
	if err != nil {
		return localChatFailure()
	}
	req.Header.Set("Content-Type", "application/json")
	b.SetAuth(req.Header, x.target.Format)
	if x.plan.canonical.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if ctx.Err() != nil || !time.Now().Before(launchEnd) {
		return chatResult{failure: chatFailure{reason: "launch_window_expired"}}
	}
	defer func() { result.dispatched = true }()
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c.Set("last_direct_attempt", x.fp)
	resp, err, report := doDirectHTTP(c, &client, req)
	defer report.log(x.fp, b.ID, x.plan.canonical.Model, x.plan.canonical.Stream)
	if err != nil {
		return chatResult{failure: transient("transport")}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		failure := classifyChatError(public.HTTPErrorInfo(resp.StatusCode, resp.Header, data), x.target.Binding.Provider, time.Now())
		if x.legacy && resp.StatusCode >= 400 && resp.StatusCode < 500 && failure.reason != "deployment_unavailable" {
			// Preserve the control group's original 4xx response, including large bodies.
			rest, _ := io.ReadAll(resp.Body)
			c.Data(resp.StatusCode, "application/json", append(data, rest...))
			return chatResult{forwardedError: true}
		}
		return chatResult{failure: failure}
	}
	if !x.plan.canonical.Stream || strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return chatResult{failure: transient("transport")}
		}
		if info := public.HTTPErrorInfo(resp.StatusCode, resp.Header, data); info != nil {
			return chatResult{failure: classifyChatError(info, x.target.Binding.Provider, time.Now())}
		}
		if x.plan.canonical.Stream {
			return protocolFailure()
		}
		return x.completeBody(c, data)
	}
	r := bufio.NewReader(resp.Body)
	for {
		data, err := public.ReadChatStreamData(r)
		if err != nil && !errors.Is(err, io.EOF) {
			return chatResult{failure: transient("transport")}
		}
		done := bytes.Equal(data, []byte(public.ChatStreamDone))
		result = x.chunk(c, data, done || err == io.EOF, done)
		if result.completed || result.downstream || result.failure.reason != "" {
			return result
		}
	}
}

func (x *chatExchange) observe(stream bool) {
	if !x.observed && x.target.Direct != nil {
		x.target.Direct.ObserveRequestLatency(time.Since(x.started).Seconds()*1000, stream)
		x.observed = true
	}
}

func validResponse(data []byte, protocol string) bool {
	var shape struct {
		Choices []struct {
			Message json.RawMessage
			Finish  string `json:"finish_reason"`
		} `json:"choices"`
		Type, Status, StopReason string
		Content, Output          json.RawMessage
		Stop                     string `json:"stop_reason"`
	}
	if json.Unmarshal(data, &shape) != nil {
		return false
	}
	switch protocol {
	case public.FormatOpenAI:
		if len(shape.Choices) == 0 {
			return false
		}
		for _, ch := range shape.Choices {
			if len(ch.Message) == 0 || ch.Message[0] != '{' || ch.Finish == "" {
				return false
			}
		}
		return true
	case public.FormatAnthropic:
		return shape.Type == "message" && len(shape.Content) > 0 && shape.Content[0] == '[' && shape.Stop != ""
	case public.FormatResponses:
		return (shape.Status == "completed" || shape.Status == "incomplete") && len(shape.Output) > 0 && shape.Output[0] == '['
	}
	return false
}

func (x *chatExchange) completeBody(c *gin.Context, data []byte) chatResult {
	if info := public.EventErrorInfo(data); info != nil {
		return chatResult{failure: classifyChatError(info, x.eventProvider(), time.Now())}
	}
	if !validResponse(data, x.target.Format) {
		return protocolFailure()
	}
	resp, err := x.upstream.ParseUpstreamResponse(data)
	if err != nil {
		return protocolFailure()
	}
	if resp.FinishReason != "length" && resp.FinishReason != "content_filter" {
		for _, b := range resp.Content {
			if b.Type == "tool_use" && (strings.TrimSpace(b.ID) == "" || strings.TrimSpace(b.Name) == "" || (b.ToolType == "" || b.ToolType == "function") && !bytes.HasPrefix(bytes.TrimSpace(b.Input), []byte("{"))) {
				return protocolFailure()
			}
		}
	}
	usage := normalizeChatUsage(&resp.Usage, x.target.Format)
	if x.plan.userFormat != x.target.Format {
		resp.Usage = usage.CanonicalUsage
		if usage.invalid || usage.TotalTokens == 0 {
			resp.Usage = public.CanonicalUsage{CacheReadMissing: true}
		}
		resp.Model = x.plan.canonical.Model
		resp.StopSequences = stopSequencesFromContext(c)
		data, err = x.plan.userConv.BuildResponse(resp)
		if err != nil {
			return localChatFailure()
		}
	}
	if c.Request.Context().Err() != nil {
		return chatResult{downstream: true}
	}
	x.observe(false)
	c.Writer.Header().Set("Content-Type", "application/json")
	n, err := c.Writer.Write(data)
	if err != nil || n != len(data) {
		return chatResult{downstream: true}
	}
	return chatResult{completed: true, usage: usage, response: resp}
}

// A legacy node's MESSAGE error envelope is not a pinned provider report.
func (x *chatExchange) eventProvider() string {
	if x.target.Node != nil {
		return ""
	}
	return x.target.Binding.Provider
}

func (x *chatExchange) chunk(c *gin.Context, data []byte, closing, explicit bool) chatResult {
	if c.Request.Context().Err() != nil {
		return chatResult{downstream: true}
	}
	if !closing {
		if info := public.EventErrorInfo(data); info != nil {
			return chatResult{failure: classifyChatError(info, x.eventProvider(), time.Now())}
		}
	}
	native := x.plan.userFormat == x.target.Format
	var events []*public.CanonicalStreamEvent
	var err error
	forward := native && !closing
	switch {
	case closing:
		if x.target.Format != public.FormatOpenAI || x.acc == nil {
			return protocolFailure()
		}
		if explicit {
			events, err = x.acc.Feed([]byte(public.ChatStreamDone))
		} else {
			var ev *public.CanonicalStreamEvent
			ev, err = x.acc.Flush()
			events = []*public.CanonicalStreamEvent{ev}
		}
	case x.target.Format == public.FormatOpenAI:
		chunk, e := public.DecodeChatStreamChunk(data)
		if e != nil {
			return protocolFailure()
		}
		acc := x.acc.(*format.ChatStreamAccumulator)
		events, err = acc.FeedChunk(chunk)
		if native && chunk.EffectiveUsage() != nil {
			x.pendingUsage = nil // A newer choice-level usage supersedes an early trailer.
			if len(chunk.Choices) == 0 {
				x.pendingUsage = bytes.Clone(data)
			}
		}
		if len(chunk.Choices) == 0 {
			forward = false
		} else if x.target.Model != nil && x.target.Model.Engine == "ollama" && chunk.Usage != nil && chunk.Choices[0].FinishReason != "" && err == nil {
			var ev *public.CanonicalStreamEvent
			ev, err = acc.Flush()
			events = append(events, ev)
		}
	case x.acc != nil:
		events, err = x.acc.Feed(data)
	default:
		return localChatFailure()
	}
	if err != nil {
		return protocolFailure()
	}
	var done *public.CanonicalStreamEvent
	var usage chatUsage
	for _, ev := range events {
		if ev == nil {
			continue
		}
		switch ev.Type {
		case public.StreamEventError:
			return protocolFailure()
		case public.StreamEventDone:
			done = ev
			usage = normalizeChatUsage(ev.Usage, x.target.Format)
			if !native && ev.Usage != nil {
				if usage.invalid || usage.TotalTokens == 0 {
					ev.Usage = nil
				} else if x.target.Format == public.FormatAnthropic {
					translated := usage.CanonicalUsage
					ev.Usage = &translated
				}
			}
		}
	}
	if forward {
		compact, err := json.Marshal(json.RawMessage(data))
		if err != nil {
			return protocolFailure()
		}
		if err := writeUserStreamFrames(c, x.plan.userConv, [][]byte{compact}, false); err != nil {
			return chatResult{downstream: true}
		}
		x.observe(true)
	}
	if !native {
		for _, ev := range events {
			if ev != nil {
				var frames [][]byte
				if x.writer != nil {
					frames, err = x.writer.Write(ev)
				} else {
					var f []byte
					f, err = x.plan.userConv.BuildUserStreamEvent(ev)
					frames = [][]byte{f}
				}
				if err != nil {
					return localChatFailure()
				}
				if err := writeUserStreamFrames(c, x.plan.userConv, frames, ev.Type == public.StreamEventDone); err != nil {
					return chatResult{downstream: true}
				}
				if len(frames) > 0 {
					x.observe(true)
				}
			}
		}
	}
	if done == nil {
		if closing {
			return protocolFailure()
		}
		return chatResult{}
	}
	if native && usesDoneTerminator(x.plan.userConv) {
		var frames [][]byte
		if x.pendingUsage != nil {
			frames = append(frames, x.pendingUsage)
		}
		if err := writeUserStreamFrames(c, x.plan.userConv, frames, true); err != nil {
			return chatResult{downstream: true}
		}
	}
	return chatResult{completed: true, usage: usage, writer: x.writer}
}
