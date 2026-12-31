package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"slices"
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
func routeChat(c *gin.Context, s *models.Server, model, user string, p chatPlan) {
	selection, err := s.NewChatSelection(c.Request.Context(), model, user)
	if err != nil {
		log.Print("chat: price cap unavailable")
		chatUnavailable(c, p.userFormat == public.FormatAnthropic)
		return
	}
	mode := chatRollout(user)
	anthropic := p.userFormat == public.FormatAnthropic
	if p.native != nil {
		p.userConv, _ = format.GetConverter(public.FormatOpenAI)
		p.canonical, err = p.userConv.ParseRequest(p.raw)
		if err != nil {
			writeAPIError(c, 400, false, "invalid_request_error", "Invalid chat request.")
			return
		}
	}
	p.affinityKey = extractConversationKey(p.canonical)
	if p.affinityKey == "" {
		p.affinityKey = affinityKeyFromCanonical(p.canonical)
	}
	if model != p.canonical.Model {
		writeAPIError(c, 400, anthropic, "invalid_request_error", "Inconsistent request model.")
		return
	}
	if p.affinityKey == "" {
		p.affinityKey = user + ":" + model
	}
	if mode == "enforce" && selection.Ambiguous {
		mode = "shadow"
	}
	if !s.HasModel(model) {
		writeAPIError(c, 404, anthropic, "not_found_error", "Model not found.")
		return
	}
	legacyKey := p.affinityKey
	p.selection = selection
	p.selection.Stream = p.canonical.Stream
	p.selection.UnifiedAffinity = mode != "off" && s.Affinity != nil && configs.Config.DirectAffinityEnabled
	if err := p.prepare(); err != nil {
		if err == errChatConversion {
			p.writeConversionError(c)
		} else {
			writeAPIError(c, 400, anthropic, "invalid_request_error", "Invalid chat request.")
		}
		return
	}
	p.selection.Routing = resolveRouting(c, p.selection.Routing)
	latency, stability := resolveTolerance(c)
	if p.selection.MaxLatency == 0 {
		p.selection.MaxLatency = latency
	}
	if p.selection.MinStability == 0 {
		p.selection.MinStability = stability
	}
	if mode != "off" {
		serveFailoverChat(c, s, mode, p)
		if mode == "enforce" {
			return
		}
	}
	// A shadow preview must not alter the live affinity, retry or settlement policy.
	p.affinityKey = legacyKey
	p.selection.UnifiedAffinity, p.selection.SessionKey = false, ""
	p.serveLegacy(c, s)
}

func serveFailoverChat(c *gin.Context, s *models.Server, mode string, p chatPlan) {
	p.selection.Direct, p.selection.Bindings = configs.Config.DirectBackendsEnabled, configs.Config.ChatFailoverBindings
	if s.Affinity != nil && p.affinityKey != "" {
		lookup := s.Affinity.Get
		if mode == "shadow" {
			lookup = s.Affinity.Peek
		}
		if a, ok := lookup(p.affinityKey); ok {
			p.observed = a
			p.selection.AffinityDirect = a.IsDirect
			p.selection.AffinityID = a.ClientID
			p.selection.AffinityRoute, p.selection.AffinityGeneration = a.RouteID, a.Generation
			if p.selection.UnifiedAffinity && a.LeaseUntil > time.Now().UnixNano() {
				p.selection.AffinityFallback = a.Fallback
			}
		}
	}
	state := chatRetry{plan: &p, server: s, logical: uuid.NewString(), start: time.Now(), wait: configs.Config.ChatFailoverWait, migrate: configs.Config.ChatFailoverMigrate}
	if mode == "shadow" {
		list, err := state.eligible(c.Request.Context(), "")
		key := "none"
		if b, _ := state.pick(list, "", true); b != nil {
			key = b.Key
		}
		c.Set("chat_shadow_pick", key)
		log.Printf("chat failover shadow logical=%s eligible=%d pick=%q ambiguous_cap=%t lookup_failed=%t", state.logical, len(list), key, p.selection.Ambiguous, err != nil)
		return
	}
	state.serve(c)
}

// Hash the first turn only. Later assistant and user messages must not move
// the session. Without an identifiable first turn, skip the binding.
func supplySessionKey(user string, cr *public.CanonicalRequest, explicit string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q/%q/", user, cr.Model)
	if explicit != "" {
		fmt.Fprintf(h, "explicit:%q", explicit)
	} else {
		end := 0
		for i, msg := range cr.Messages {
			if msg.Role == "user" {
				for _, block := range msg.Content {
					if block.Text != "" || block.ImageURL != "" || block.VideoURL != "" {
						end = i + 1
						break
					}
				}
				break
			}
		}
		enc := json.NewEncoder(h)
		if end == 0 || enc.Encode(cr.System) != nil || enc.Encode(cr.Messages[:end]) != nil {
			return ""
		}
	}
	return fmt.Sprintf("supply:%x", h.Sum(nil))
}

type chatRetry struct {
	replaceAffinity bool
	rateRecorded    bool // at most one primary 429 per logical request, including wait_same
	plan            *chatPlan
	server          *models.Server
	logical         string
	start           time.Time
	allowed         map[string]models.ChatCandidate
	excluded        []chatExclusion
	wait, migrate   bool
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
			r.allowed[b.Key] = b
			eligible = append(eligible, b)
			continue
		}
		initial, ok := r.allowed[b.Key]
		if !ok || initial.Node != b.Node || len(r.excluded) > 0 && !r.plan.supports(b) {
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

func (r *chatRetry) pick(list []models.ChatCandidate, again string, preview bool) (*models.ChatCandidate, bool) {
	p := r.plan
	if p.encryptedHistory() {
		// These requests cannot be replayed, so there is no post-dispatch retry pin.
		return r.server.PickTierChat(&p.selection, list, p.encryptedHistoryFormats(), preview)
	}
	if preview {
		return r.server.PickChat(p.selection, list, true), false
	}
	return r.server.PickChatRetry(p.selection, list, again, r.migrate), false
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
		// Keep the retry pin until a reservation succeeds. Another request may
		// claim the probe or the last slot after the read-only eligibility check.
		b, incompatible := r.pick(list, again, false)
		if incompatible {
			p.writeTierError(c)
			return
		}
		if attempts == 0 && p.selection.AffinityID != "" && s.Affinity != nil {
			if p.selection.UnifiedAffinity {
				// A soft-limit diversion also needs a lease, even if A is still in the list.
				if p.observed.LeaseUntil == 0 && (b == nil || !p.selection.MatchesAffinity(*b)) {
					s.Affinity.MarkSupplyLease(p.affinityKey, &p.observed, models.AffinityDiversion{At: time.Now()})
				}
			} else if !slices.ContainsFunc(list, p.selection.MatchesAffinity) {
				s.Affinity.MarkLeaseAt(p.affinityKey, p.selection.AffinityID, time.Now())
			}
		}
		if b == nil {
			break
		}
		selected, compatible := p.selectFormat(*b)
		if !compatible {
			p.writeConversionError(c)
			return
		}
		b = &selected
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
		now := time.Now()
		if f.scope != "" && s.Affinity != nil {
			r.affinityFailure(*b, f, now)
		}
		if f.scope != "" && !f.requestOnly {
			if res.dispatched {
				outcome = models.ChatProbeFailed
			}
			// Scoped isolation owns the retry deadline. Only infrastructure failures
			// contribute to endpoint quality, without tripping a second cooldown.
			if b.Direct != nil && res.dispatched && (f.reason == "transport" || f.reason == "upstream_unavailable" || f.reason == "deployment_unavailable" || f.reason == "protocol") {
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
			p.finishFailedStream(c)
			return
		}
		if f.status != 0 {
			writeAPIError(c, f.status, anthropic, f.reason, http.StatusText(f.status))
			return
		}
		if res.dispatched && !p.prepareRetry(b.Format) {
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
			if p.selection.MatchesAffinity(*b) || len(other) == 0 || !r.migrate {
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

func (r *chatRetry) affinityFailure(b models.ChatCandidate, f chatFailure, now time.Time) {
	p, store := r.plan, r.server.Affinity
	if p.selection.MatchesFallback(b) {
		p.observed = store.RecordSupplyFallbackFailure(p.affinityKey, p.observed, b.AffinityTarget())
		p.selection.AffinityFallback = models.AffinityTarget{}
		return
	}
	if !p.selection.MatchesAffinity(b) {
		return
	}
	if !p.selection.UnifiedAffinity {
		if !f.requestOnly {
			store.MarkLeaseAt(p.affinityKey, b.BackendID, now)
		}
		return
	}
	_, trusted := b.Scope(f.scope, p.selection.Model)
	diversion := models.AffinityDiversion{
		At: now, RetryAt: f.until,
		CountRateLimit: !r.rateRecorded && !f.requestOnly && trusted && f.reason == "rate_limited" && f.scope == "rate",
	}
	until := store.MarkSupplyLease(p.affinityKey, &p.observed, diversion)
	if until.IsZero() || f.requestOnly {
		return
	}
	r.replaceAffinity = f.durable && trusted || f.reason == "rate_limited" && f.until.After(until)
	if diversion.CountRateLimit && !r.replaceAffinity {
		r.rateRecorded = true
	}
}

func (u chatUsage) cacheRate() (float64, bool) {
	if u.invalid || u.CacheReadMissing || u.InputTokens <= 0 {
		return 0, false
	}
	return float64(u.CachedTokens) / float64(u.InputTokens), true
}

func (r *chatRetry) winner(c *gin.Context, b models.ChatCandidate, fp string, res chatResult) {
	s, p := r.server, r.plan
	if b.Direct != nil {
		b.Direct.UpdateReliability(1)
	}
	if p.selection.UnifiedAffinity {
		limit, low := 0, false
		if rate, ok := res.usage.cacheRate(); ok {
			limit = configs.Config.AffinityMissK
			low = rate < configs.Config.AffinityMinHitRate
			if b.Direct != nil {
				b.Direct.UpdateCacheHit(rate)
			} else {
				b.Node.UpdateCacheHit(rate)
			}
		}
		if p.affinityKey != "" {
			hit := s.Affinity.ConfirmSupply(p.affinityKey, p.observed, b.AffinityTarget(), r.replaceAffinity, low, limit)
			c.Set("affinity_hit", hit)
		}
	} else if s.Affinity != nil && b.Node != nil {
		hit := s.Affinity.ConfirmChatRoute(p.affinityKey, b.BackendID, b.RouteID, b.Generation)
		c.Set("affinity_key", p.affinityKey)
		c.Set("affinity_hit", hit)
	}
	p.recordChatSuccess(c, s, b, r.logical, fp, res, false)
}

func (p *chatPlan) recordChatSuccess(c *gin.Context, s *models.Server, b models.ChatCandidate, logical, fp string, res chatResult, legacy bool) {
	if res.response != nil {
		saveResponseReasoning(c, s, res.response)
	} else {
		saveStreamReasoning(c, s, res.writer)
	}
	u := res.usage
	if u.invalid {
		log.Printf("chat logical=%s winner=%s settlement=reconcile error=invalid chat token counts", logical, fp)
		return
	}
	if u.TotalTokens == 0 {
		log.Printf("chat logical=%s winner=%s settlement=missing_usage", logical, fp)
		return
	}
	q := b.Quote
	cost := (float64(u.InputTokens-u.billableCache)*q.IPPM + float64(u.billableCache)*q.CIPPM + float64(u.OutputTokens)*q.OPPM) / 1e6
	usage := &models.TokenUsage{
		RequestID: logical, Fingerprint: fp, Model: p.canonical.Model, UserID: p.selection.UserID,
		APIKey: c.GetString("api_key_id"), ClientIP: c.ClientIP(), ClientID: b.BackendID,
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.TotalTokens, CachedTokens: u.billableCache,
		IPPM: q.IPPM, OPPM: q.OPPM, CIPPM: q.CIPPM, Cost: cost, RequestType: "chat", QuoteRevision: b.Generation,
	}
	if b.Node != nil {
		usage.Revenue = cost
	}
	if legacy {
		usage.Timestamp = time.Now()
		if s.TokenUsageDB == nil || s.UserDB == nil {
			log.Printf("chat logical=%s settlement=unavailable", logical)
			return
		}
		if err := s.UserDB.DeductBalance(usage.UserID, cost); err != nil {
			log.Printf("chat logical=%s deduction failed: %v", logical, err)
			return
		}
		if err := s.TokenUsageDB.SaveTokenUsage(usage); err != nil {
			log.Printf("chat logical=%s settlement=reconcile error=%v", logical, err)
			return
		}
	} else {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
		defer cancel()
		inserted, err := s.TokenUsageDB.SettleChatOnce(ctx, usage)
		if err != nil {
			log.Printf("chat failover logical=%s winner=%s settlement=reconcile error=%v", logical, fp, err)
			return
		}
		if !inserted {
			return
		}
	}
	if b.Node != nil {
		notifyChatIncome(s, b.Node, usage)
	}
	if !p.selection.UnifiedAffinity {
		if rate, ok := u.cacheRate(); ok {
			if b.Node != nil {
				feedbackPersonalCache(c, s, b.BackendID, rate)
			} else if b.Direct != nil {
				b.Direct.UpdateCacheHit(rate)
			}
		}
	}
}
