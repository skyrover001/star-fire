package service

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/pkg/public"
)

func chatMaxDuration() time.Duration {
	timeout := time.Duration(configs.Config.ChatMaxTime) * time.Second
	if timeout <= 0 {
		return 600 * time.Second
	}
	return timeout
}

// The control group still picks and excludes whole nodes, not individual proxy routes.
func (p *chatPlan) serveLegacy(c *gin.Context, s *models.Server) {
	ctx := c.Request.Context()
	start := time.Now()
	launchEnd := start.Add(public.CHAT_RETRY_TOTAL_TIMEOUT * time.Second)
	end := start.Add(chatMaxDuration())
	if p.canonical.Stream && end.Before(launchEnd) {
		launchEnd = end
	}
	var affinity *models.Client
	if s.Affinity != nil {
		if a, ok := s.Affinity.Get(p.affinityKey); ok {
			affinity = s.ResolveChatAffinity(a, p.selection)
			if affinity == nil {
				s.Affinity.MarkLease(p.affinityKey)
			}
		}
	}
	excluded := make(map[string]bool)
	attempts := 0
	for scans := 0; scans < maxChatScans && attempts < public.MAX_CHAT_RETRY && ctx.Err() == nil && time.Now().Before(launchEnd); scans++ {
		var target *models.ChatCandidate
		var err error
		if p.encryptedHistory() {
			candidate, incompatible := s.PickLegacyTierChat(&p.selection, excluded, affinity, p.encryptedHistoryFormats())
			if incompatible {
				p.writeTierError(c)
				return
			}
			if candidate == nil {
				break
			}
			excluded[candidate.BackendID] = true
			target, err = p.reserveLegacyCandidate(ctx, s, *candidate)
		} else {
			n, b := s.PickLegacyChat(p.selection, excluded, affinity)
			if n == nil && b == nil {
				break
			}
			if b != nil {
				excluded["direct:"+b.ID] = true
			} else {
				excluded[n.ID] = true
			}
			target, err = p.reserveLegacy(ctx, s, n, b)
		}
		hit := target != nil && affinity != nil && target.Node == affinity
		affinity = nil
		if err == errChatConversion {
			if attempts > 0 {
				continue
			}
			p.writeConversionError(c)
			return
		}
		if err != nil {
			chatUnavailable(c, p.userFormat == public.FormatAnthropic)
			return
		}
		if target == nil {
			continue
		}
		deadline := end
		if target.Direct != nil {
			deadline = time.Now().Add(chatMaxDuration())
		}
		x := chatExchange{plan: p, target: *target, fp: uuid.NewString(), legacy: true}
		res := x.run(c, s, deadline, launchEnd)
		if x.finishLegacy(c, s, hit, res) {
			return
		}
		if !res.dispatched {
			continue
		}
		attempts++
		if !p.prepareRetry(target.Format) || attempts >= public.MAX_CHAT_RETRY || time.Until(launchEnd) <= backoff(attempts-1) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff(attempts - 1)):
		}
	}
	if ctx.Err() != nil {
		return
	}
	model := p.selection.Model
	label := "[chat-503]"
	if p.userFormat != public.FormatOpenAI {
		label += "[multi-format]"
	}
	log.Printf("%s model=%s routing=%s attempts=%d elapsed=%dms excluded=%v directEnabled=%v directSupply=%v stream=%t last_direct_attempt=%s",
		label, model, p.selection.Routing, attempts, time.Since(start).Milliseconds(), excluded, configs.Config.DirectBackendsEnabled, s.HasDirectSupply(model), p.canonical.Stream, c.GetString("last_direct_attempt"))
	if p.userFormat == public.FormatOpenAI {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "All clients failed, please retry"})
		return
	}
	writeAPIError(c, http.StatusServiceUnavailable, p.userFormat == public.FormatAnthropic, "overloaded_error", "All clients failed, please retry")
}

// Only a successful reservation transfers slot ownership to chatExchange.run.
func (p *chatPlan) reserveLegacyCandidate(ctx context.Context, s *models.Server, candidate models.ChatCandidate) (*models.ChatCandidate, error) {
	target, ok := p.selectFormat(candidate)
	if !ok {
		return nil, errChatConversion
	}
	if !s.ReserveChat(p.selection, target) {
		return nil, nil
	}
	if allowed, err := p.selection.CheckReservedPrice(ctx, s, target.Quote, true); !allowed {
		if target.Direct != nil {
			target.Direct.DecrActive()
		} else {
			target.Node.ReleaseConnection()
		}
		return nil, err
	}
	return &target, nil
}

func (p *chatPlan) reserveLegacy(ctx context.Context, s *models.Server, n *models.Client, b *models.DirectBackend) (*models.ChatCandidate, error) {
	if b != nil {
		candidate, ok := b.ChatCandidate(p.selection.Model)
		if !ok {
			return nil, nil
		}
		target, ok := p.selectFormat(candidate)
		if !ok {
			return nil, errChatConversion
		}
		if !s.ReserveDirectWithTolerance(b, p.selection.Model, p.selection.MaxLatency, p.selection.Stream) {
			return nil, nil
		}
		if allowed, err := p.selection.CheckReservedPrice(ctx, s, target.Quote, true); !allowed {
			b.DecrActive()
			return nil, err
		}
		return &target, nil
	}
	m := s.ReserveLegacyChat(p.selection, n)
	if m == nil {
		return nil, nil
	}
	quote := models.ChatPrice{IPPM: m.IPPM, OPPM: m.OPPM, CIPPM: m.CIPPM}
	if allowed, err := p.selection.CheckReservedPrice(ctx, s, quote, true); !allowed {
		n.ReleaseConnection()
		return nil, err
	}
	engine := p.selection.PickLegacyChatRoute(n, m)
	if engine == nil {
		n.ReleaseConnection()
		return nil, nil
	}
	target, ok := p.selectFormat(*engine)
	if !ok {
		n.ReleaseConnection()
		return nil, errChatConversion
	}
	return &target, nil
}

func (x *chatExchange) finishLegacy(c *gin.Context, s *models.Server, hit bool, res chatResult) bool {
	b, n := x.target.Direct, x.target.Node
	if res.completed {
		if b != nil {
			b.ResetFailures()
			b.UpdateReliability(1)
		} else {
			n.ResetFailures()
			rememberNodeAffinity(c, s, x.plan.affinityKey, n.ID, hit)
		}
		x.plan.recordChatSuccess(c, s, x.target, x.fp, x.fp, res, true)
		return true
	}
	if res.forwardedError || res.downstream || c.Request.Context().Err() != nil {
		return true
	}
	local := res.failure.reason == "adapter_error"
	if local && !res.dispatched {
		writeAPIError(c, http.StatusInternalServerError, x.plan.userFormat == public.FormatAnthropic, "adapter_error", "Failed to build upstream request.")
		return true
	}
	if !local && res.dispatched && !res.failure.requestOnly {
		if b != nil {
			b.IncrFailures()
			b.UpdateReliability(0)
		} else {
			n.IncrFailures()
		}
	}
	if c.Writer.Written() || (local && res.dispatched && x.plan.canonical.Stream) {
		x.plan.finishFailedStream(c)
		return true
	}
	return false
}
