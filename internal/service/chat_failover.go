package service

import (
	"context"
	"hash/fnv"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

const maxChatScans = 2 * public.MAX_CHAT_RETRY

func chatRollout(user string) string {
	mode := configs.Config.ChatFailoverMode
	if (mode != "shadow" && mode != "enforce") || configs.Config.ChatFailoverBindings == nil {
		return "off"
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(user))
	if int(h.Sum32()%100) >= configs.Config.ChatFailoverPercent {
		return "off"
	}
	return mode
}

func chatUnavailable(c *gin.Context, anthropic bool) {
	if c.Request.Context().Err() != nil || c.Writer.Written() {
		return
	}
	if anthropic {
		writeAPIError(c, 503, true, "overloaded_error", "No eligible backend is currently available.")
		return
	}
	c.JSON(503, gin.H{"error": gin.H{"type": "server_error", "code": "no_available_backend", "message": "No eligible backend is currently available.", "param": nil}})
}

// The preview and the live route share one entrance ceiling and request-local metrics.
func routeChat(c *gin.Context, s *models.Server, model, user string, p chatPlan) (models.ChatSelection, bool) {
	selection, err := s.NewChatSelection(c.Request.Context(), model, user)
	if err != nil {
		log.Print("chat: price cap unavailable")
		chatUnavailable(c, p.userFormat == public.FormatAnthropic)
		return selection, true
	}
	p.selection = selection
	mode := chatRollout(user)
	return selection, mode != "off" && serveFailoverChat(c, s, mode, user, p)
}

func serveFailoverChat(c *gin.Context, s *models.Server, mode, user string, p chatPlan) bool {
	anthropic := p.userFormat == public.FormatAnthropic
	latency, stability := resolveTolerance(c)
	var routing string
	if p.native != nil {
		p.userConv, _ = format.GetConverter(public.FormatOpenAI)
		var err error
		p.canonical, err = p.userConv.ParseRequest(p.raw)
		if err != nil {
			if mode == "shadow" {
				return false
			}
			writeAPIError(c, 400, false, "invalid_request_error", "Invalid chat request.")
			return true
		}
		p.affinityKey = affinityKeyFromChat(p.native.ChatCompletionRequest)
		routing = p.native.Routing
		if p.native.MaxLatencyMs > 0 {
			latency = p.native.MaxLatencyMs
		}
		if p.native.MinStability > 0 {
			stability = p.native.MinStability
		}
	} else {
		p.affinityKey = extractConversationKey(p.canonical)
		if p.affinityKey == "" {
			p.affinityKey = affinityKeyFromCanonical(p.canonical)
		}
	}
	model := p.canonical.Model
	if model != p.selection.Model {
		writeAPIError(c, 400, anthropic, "invalid_request_error", "Inconsistent request model.")
		return true
	}
	if p.affinityKey == "" {
		p.affinityKey = user + ":" + model
	}
	if p.selection.Ambiguous {
		mode = "shadow"
	}
	if err := p.prepare(); err != nil {
		if mode == "shadow" {
			return false
		}
		writeAPIError(c, 400, anthropic, "invalid_request_error", "Invalid chat request.")
		return true
	}
	p.selection.Routing = resolveRouting(c, routing)
	p.selection.MaxLatency, p.selection.MinStability = latency, stability
	p.selection.Direct, p.selection.Bindings = configs.Config.DirectBackendsEnabled, configs.Config.ChatFailoverBindings
	if !s.HasModel(model) {
		if mode == "shadow" {
			return false
		}
		writeAPIError(c, 404, anthropic, "not_found_error", "Model not found.")
		return true
	}
	if s.Affinity != nil {
		lookup := s.Affinity.Get
		if mode == "shadow" {
			lookup = s.Affinity.Peek
		}
		if a, ok := lookup(p.affinityKey); ok {
			p.selection.AffinityID = a.ClientID
			p.selection.AffinityRoute, p.selection.AffinityGeneration = a.RouteID, a.Generation
		}
	}
	state := chatRetry{plan: &p, server: s, logical: uuid.NewString(), start: time.Now(), wait: configs.Config.ChatFailoverWait, migrate: configs.Config.ChatFailoverMigrate}
	if mode == "shadow" {
		list, err := state.eligible(c.Request.Context(), "")
		key := "none"
		if b := s.PickChat(p.selection, list, true); b != nil {
			key = b.Key
		}
		c.Set("chat_shadow_pick", key)
		log.Printf("chat failover shadow logical=%s eligible=%d pick=%q ambiguous_cap=%t lookup_failed=%t", state.logical, len(list), key, p.selection.Ambiguous, err != nil)
		return false
	}
	state.serve(c)
	return true
}

type chatRetry struct {
	plan          *chatPlan
	server        *models.Server
	logical       string
	start         time.Time
	allowed       map[string]models.ChatCandidate
	excluded      []chatExclusion
	wait, migrate bool
}

func (r *chatRetry) eligible(ctx context.Context, again string) ([]models.ChatCandidate, error) {
	p := r.plan.selection
	candidates := r.server.ChatCandidates(p)
	first := r.allowed == nil
	if first {
		r.allowed = make(map[string]models.ChatCandidate, len(candidates))
	}
	eligible := candidates[:0]
next:
	for _, b := range candidates {
		if first {
			if r.plan.supports(b) {
				r.allowed[b.Key] = b
				eligible = append(eligible, b)
			}
			continue
		}
		initial, ok := r.allowed[b.Key]
		if !ok || initial.Node != b.Node || initial.Format != b.Format {
			continue
		}
		// A Direct price refresh can be re-ranked. A changed endpoint or credential
		// is a new supplier; a Personal pin belongs to one advertised generation.
		if b.Direct != nil && (b.Direct.BaseURL != initial.Direct.BaseURL || b.Direct.APIKey != initial.Direct.APIKey) || b.Node != nil && initial.Generation != b.Generation {
			continue
		}
		for i, e := range r.excluded {
			if i == len(r.excluded)-1 && again == b.Key && e.candidate.Key == again {
				continue
			}
			if e.excludes(b, p.Model) {
				continue next
			}
		}
		eligible = append(eligible, b)
	}
	return r.server.FilterChatHealth(ctx, eligible, p.Model, time.Now())
}

func (r *chatRetry) serve(c *gin.Context) {
	ctx := c.Request.Context()
	p := r.plan
	s := r.server
	model := p.canonical.Model
	anthropic := p.userFormat == public.FormatAnthropic
	end := r.start.Add(chatMaxDuration())
	launchEnd := r.start.Add(public.CHAT_RETRY_TOTAL_TIMEOUT * time.Second)
	if end.Before(launchEnd) {
		launchEnd = end
	}
	if d, ok := ctx.Deadline(); ok && d.Before(launchEnd) {
		launchEnd = d
	}
	var again string
	waited := false
	// Contention and stale quotes do not consume an inference attempt. Bound
	// their work separately so a busy pool cannot spin until the launch deadline.
	attempts := 0
	for scans := 0; scans < maxChatScans && attempts < public.MAX_CHAT_RETRY && ctx.Err() == nil && time.Now().Before(launchEnd); scans++ {
		list, err := r.eligible(ctx, again)
		if err != nil {
			log.Printf("chat failover logical=%s isolation lookup failed", r.logical)
			break
		}
		if attempts == 0 && p.selection.AffinityID != "" && s.Affinity != nil {
			available := false
			for _, v := range list {
				if v.BackendID == p.selection.AffinityID {
					available = true
					break
				}
			}
			if !available {
				s.Affinity.MarkLeaseAt(p.affinityKey, p.selection.AffinityID, time.Now())
			}
		}
		// Keep the retry pin until a reservation succeeds. Another request may
		// claim the probe or the last slot after the read-only eligibility check.
		b := s.PickChatRetry(p.selection, list, again, r.migrate)
		if b == nil {
			break
		}
		admitted, probe, err := s.AdmitChat(ctx, *b, model, time.Now(), true, time.Until(end))
		if err != nil {
			break
		}
		if !admitted {
			continue
		}
		finishProbe := func(outcome models.ChatProbeOutcome) {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if s.FinishChatProbe(clean, probe, outcome, time.Now()) != nil {
				log.Printf("chat failover logical=%s probe finalization failed", r.logical)
			}
		}
		if ctx.Err() != nil || !time.Now().Before(launchEnd) {
			finishProbe(models.ChatProbeReleased)
			break
		}
		if !s.ReserveChat(p.selection, *b) {
			finishProbe(models.ChatProbeReleased)
			continue
		}
		ok, err := p.selection.CheckReservedPrice(ctx, s, b.Quote, false)
		if !ok || ctx.Err() != nil || !time.Now().Before(launchEnd) {
			if b.Direct != nil {
				b.Direct.DecrActive()
			} else {
				b.Node.ReleaseConnection()
			}
			finishProbe(models.ChatProbeReleased)
			if err != nil {
				log.Printf("chat failover logical=%s reserved price check failed", r.logical)
				break
			}
			continue
		}
		again = ""
		fp := uuid.NewString()
		x := chatExchange{plan: p, target: *b, fp: fp}
		res := x.run(c, s, end, launchEnd)
		if res.dispatched {
			attempts++
		}
		log.Printf("chat failover logical=%s attempt=%s backend=%q dispatches=%d failure=%q committed=%t complete=%t", r.logical, fp, b.Key, attempts, res.failure.reason, c.Writer.Written(), res.completed)
		if res.completed {
			finishProbe(models.ChatProbeSucceeded)
			r.winner(c, *b, fp, res)
			return
		}
		if ctx.Err() != nil || res.downstream {
			finishProbe(models.ChatProbeReleased)
			return
		}
		f := res.failure
		outcome := models.ChatProbeReleased
		if f.scope != "" && !f.requestOnly {
			if res.dispatched {
				outcome = models.ChatProbeFailed
			}
			now := time.Now()
			if s.Affinity != nil && p.selection.AffinityID == b.BackendID {
				s.Affinity.MarkLeaseAt(p.affinityKey, b.BackendID, now)
			}
			// Scoped isolation owns the retry deadline. Only infrastructure failures
			// contribute to endpoint quality, without tripping a second cooldown.
			if b.Direct != nil && res.dispatched && (f.reason == "transport" || f.reason == "upstream_unavailable" || f.reason == "protocol") {
				b.Direct.UpdateReliability(0)
			}
			scope, trusted := b.Scope(f.scope, model)
			persist := f.durable && trusted
			if f.independent && !persist {
				scope, _ = b.Scope("route", model)
				f.until = time.Time{}
			}
			if err = s.CoolChat(ctx, scope, f.reason, now, f.until, persist); err != nil {
				log.Printf("chat failover logical=%s isolation persistence failed", r.logical)
			}
		}
		finishProbe(outcome)
		if c.Writer.Written() {
			if p.userFormat == public.FormatOpenAI {
				finishChatStream(c)
			} else if err := finishUserStream(c, p.userConv, nil, true); err != nil {
				log.Printf("chat failover logical=%s terminal write failed", r.logical)
			}
			return
		}
		if f.status != 0 {
			writeAPIError(c, f.status, anthropic, f.reason, http.StatusText(f.status))
			return
		}
		if !p.replay && res.dispatched {
			writeAPIError(c, 502, anthropic, "upstream_result_unknown", "The upstream result could not be confirmed.")
			return
		}
		r.excluded = append(r.excluded, chatExclusion{*b, f})
		if attempts >= public.MAX_CHAT_RETRY || ctx.Err() != nil {
			break
		}
		if r.wait && !waited && f.reason == "rate_limited" && !f.until.IsZero() && time.Until(f.until) <= time.Second && f.until.Add(100*time.Millisecond).Before(launchEnd) {
			other, err := r.eligible(ctx, "")
			if err != nil {
				break
			}
			if b.BackendID == p.selection.AffinityID || len(other) == 0 || !r.migrate {
				timer := time.NewTimer(max(0, time.Until(f.until)))
				log.Printf("chat failover logical=%s attempt=%s retry=wait_same until_ms=%d", r.logical, fp, f.until.UnixMilli())
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				waited, again = true, b.Key
				continue
			}
		}
		if !r.migrate {
			break
		}
	}
	chatUnavailable(c, anthropic)
}

func (r *chatRetry) winner(c *gin.Context, b models.ChatCandidate, fp string, res chatResult) {
	s, p := r.server, r.plan
	if b.Direct != nil {
		b.Direct.UpdateReliability(1)
	} else if s.Affinity != nil {
		hit := s.Affinity.ConfirmChatRoute(p.affinityKey, b.BackendID, b.RouteID, b.Generation)
		c.Set("affinity_key", p.affinityKey)
		c.Set("affinity_hit", hit)
	}
	if res.response != nil {
		saveResponseReasoning(c, s, res.response)
	} else {
		saveStreamReasoning(c, s, res.writer)
	}
	u := res.usage
	if u == nil || u.TotalTokens <= 0 {
		log.Printf("chat failover logical=%s winner=%s settlement=missing_usage", r.logical, fp)
		return
	}
	q := b.Quote
	cost := (float64(u.InputTokens-u.CachedTokens)*q.IPPM + float64(u.CachedTokens)*q.CIPPM + float64(u.OutputTokens)*q.OPPM) / 1e6
	usage := &models.TokenUsage{RequestID: r.logical, Fingerprint: fp, Model: p.canonical.Model, UserID: p.selection.UserID, APIKey: c.GetString("api_key_id"), ClientIP: c.ClientIP(), ClientID: b.BackendID, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.TotalTokens, CachedTokens: u.CachedTokens, IPPM: q.IPPM, OPPM: q.OPPM, CIPPM: q.CIPPM, Cost: cost, RequestType: "chat", QuoteRevision: b.Generation}
	if b.Node != nil {
		usage.Revenue = cost
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
	defer cancel()
	inserted, err := s.TokenUsageDB.SettleChatOnce(ctx, usage)
	if err != nil {
		log.Printf("chat failover logical=%s winner=%s settlement=reconcile error=%v", r.logical, fp, err)
		return
	}
	if inserted && b.Node != nil {
		feedbackChatWinner(c, s, b.Node, usage)
	} else if inserted && u.InputTokens > 0 && b.Direct != nil {
		b.Direct.UpdateCacheHit(float64(u.CachedTokens) / float64(u.InputTokens))
	}
}
