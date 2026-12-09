package agent

import (
	"context"
	"log/slog"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openrouter"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
)

func openrouterCost(metadata fantasy.ProviderMetadata) *float64 {
	openrouterMetadata, ok := metadata[openrouter.Name]
	if !ok {
		return nil
	}

	opts, ok := openrouterMetadata.(*openrouter.ProviderMetadata)
	if !ok {
		return nil
	}
	return &opts.Usage.Cost
}

// addOpenrouterCosts adds the cost OpenRouter reported for each step to
// total. The result stays nil until some step reports one, so a provider
// without reported costs keeps being priced from the model's rates.
func addOpenrouterCosts(total *float64, steps []fantasy.StepResult) *float64 {
	for _, step := range steps {
		stepCost := openrouterCost(step.ProviderMetadata)
		if stepCost == nil {
			continue
		}
		sum := *stepCost
		if total != nil {
			sum += *total
		}
		total = &sum
	}
	return total
}

// chargeDiscardedSummary bills summarize responses that never became the
// session's summary.
//
// NOTE: Only the cost and the lifetime counters are written. The context
// size counters have no part in these responses, and a Save would write
// back a whole row that may be stale.
func (a *sessionAgent) chargeDiscardedSummary(ctx context.Context, model Model, sessionID string, usage fantasy.Usage, cost *float64, genDuration time.Duration) {
	// A scratch session lets updateSessionUsage and addLifetimeUsage keep
	// owning the pricing and counting rules instead of repeating them here.
	charge := session.Session{ID: sessionID}
	a.updateSessionUsage(model, &charge, usage, cost, false)
	addLifetimeUsage(&charge, usage, genDuration)
	if err := a.sessions.AddUsage(ctx, charge); err != nil {
		slog.Error("Failed to record the usage of discarded summaries", "session_id", sessionID, "error", err)
	}
}

// addLifetimeUsage adds one model response to the session's lifetime
// counters, which never shrink.
func addLifetimeUsage(sess *session.Session, usage fantasy.Usage, genDuration time.Duration) {
	// NOTE: Output tokens count toward the generation rate only with a
	// duration to divide them by.
	if genDuration > 0 && usage.OutputTokens > 0 {
		sess.GenOutputTokens += usage.OutputTokens
		sess.GenDurationMs += genDuration.Milliseconds()
	}
	sess.CacheReadTokens += usage.CacheReadTokens
	sess.CacheCreationTokens += usage.CacheCreationTokens
	sess.UncachedInputTokens += usage.InputTokens
}

// usageCost prices usage at the model's catalog rates. One hour cache writes
// cost twice the base input price, while cost_per_1m_in_cached prices the
// five minute default.
func (m Model) usageCost(usage fantasy.Usage) float64 {
	rates := m.CatwalkCfg
	cacheWriteRate := rates.CostPer1MInCached
	if m.PromptCacheTTL == anthropic.CacheTTL1h {
		cacheWriteRate = 2 * rates.CostPer1MIn
	}
	return cacheWriteRate/1e6*float64(usage.CacheCreationTokens) +
		rates.CostPer1MOutCached/1e6*float64(usage.CacheReadTokens) +
		rates.CostPer1MIn/1e6*float64(usage.InputTokens) +
		rates.CostPer1MOut/1e6*float64(usage.OutputTokens)
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) {
	if !usageIsZero(usage) {
		session.EstimatedUsage = estimated
	}

	cost := model.usageCost(usage)

	if !estimated {
		a.eventTokensUsed(session.ID, model, usage, cost)
	}

	if estimated {
		cost = 0
	} else {
		// Use override cost if available (e.g., from OpenRouter).
		if overrideCost != nil {
			cost = *overrideCost
		}

		// Skip cost accumulation
		if model.FlatRate {
			cost = 0
		}
	}

	session.Cost += cost
	updateSessionTokenCounters(session, usage)
}

func updateSessionTokenCounters(session *session.Session, usage fantasy.Usage) {
	if usage.OutputTokens != 0 {
		session.CompletionTokens = usage.OutputTokens
	}
	if promptTokens := usage.InputTokens + usage.CacheReadTokens + usage.CacheCreationTokens; promptTokens != 0 {
		session.PromptTokens = promptTokens
	}
}

func summaryCompletionTokens(usage fantasy.Usage, summaryMessage message.Message) int64 {
	if usage.OutputTokens != 0 {
		return usage.OutputTokens
	}
	return approxTokenCount(summaryMessage.Content().Text) + approxTokenCount(summaryMessage.ReasoningContent().String())
}
