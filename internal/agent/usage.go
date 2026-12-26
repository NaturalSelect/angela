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

// NOTE: A tool or later step can fail after the provider reports usage.
type streamUsage struct {
	model    *Model
	started  time.Time
	duration time.Duration
	tokens   fantasy.Usage
	cost     float64
}

func (u *streamUsage) start(int) error {
	u.started = time.Now()
	return nil
}

func (u *streamUsage) retry(_ *fantasy.ProviderError, delay time.Duration) {
	// NOTE: Fantasy invokes this before sleeping for the backoff.
	u.started = time.Now().Add(delay)
}

func (u *streamUsage) finish(usage fantasy.Usage, _ fantasy.FinishReason, metadata fantasy.ProviderMetadata) error {
	u.record(usage, metadata)
	return nil
}

func (u *streamUsage) record(usage fantasy.Usage, metadata fantasy.ProviderMetadata) {
	u.duration += time.Since(u.started)
	u.tokens = addUsage(u.tokens, usage)
	u.cost += u.model.billedCost(u.model.usageCost(usage), openrouterCost(metadata))
}

func (u *streamUsage) empty() bool {
	return usageIsZero(u.tokens) && u.cost == 0
}

func (u *streamUsage) report(a *sessionAgent, sessionID string) {
	if !u.empty() {
		a.eventTokensUsed(sessionID, *u.model, u.tokens, u.model.usageCost(u.tokens))
	}
}

func (u *streamUsage) delta(sessionID string) session.Session {
	charge := session.Session{ID: sessionID, Cost: u.cost}
	addLifetimeUsage(&charge, u.tokens, u.duration)
	return charge
}

func (u *streamUsage) chargeOutOfContext(ctx context.Context, sessions session.Service, sessionID string) {
	if u.empty() {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := sessions.AddUsage(writeCtx, u.delta(sessionID)); err != nil {
		slog.Error("Failed to record out-of-context usage", "session_id", sessionID, "error", err)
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

func (m Model) billedCost(catalog float64, override *float64) float64 {
	if m.FlatRate {
		return 0
	}
	if override != nil {
		return *override
	}
	return catalog
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) {
	if !usageIsZero(usage) {
		session.EstimatedUsage = estimated
	}

	var cost float64
	if !estimated {
		cost = model.usageCost(usage)
		a.eventTokensUsed(session.ID, model, usage, cost)
	}
	session.Cost += model.billedCost(cost, overrideCost)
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
