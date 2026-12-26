package agent

import (
	"context"
	"log/slog"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
)

type translationDirection uint8

const (
	toWorkingLanguage translationDirection = iota
	toCommunicationLanguage
)

type translationRequest struct {
	sessionID string
	before    string
	direction translationDirection
	estimate  *translationEstimate
}

type translator struct {
	policy   config.TranslationPolicy
	sessions session.Service
	messages message.Service
	jobs     *translationJobs
	lifetime context.Context
	notify   pubsub.Publisher[notify.Notification]
	modelFor func(context.Context, string, config.TranslationPolicy) (translationCall, error)
}

func (c *coordinator) translationPolicy() config.TranslationPolicy {
	if c.runTranslation != nil {
		return *c.runTranslation
	}
	return c.cfg.TranslationPolicy()
}

// NOTE: Freeze the language pair, but resolve masking per model request.
func (c *coordinator) newTranslator() (translator, bool) {
	policy := c.translationPolicy()
	return translator{
		policy:   policy,
		sessions: c.sessions,
		messages: c.messages,
		jobs:     &c.translations,
		lifetime: c.lifetime,
		notify:   c.notify,
		modelFor: c.translationModel,
	}, policy.Enabled
}

func (tr translator) reportFailure(ctx context.Context, sessionID, kind string, err error) {
	notifyTranslationFailed(ctx, tr.notify, sessionID, kind, err)
}

// NOTE: Use the caller's context so a translation timeout still warns.
func notifyTranslationFailed(ctx context.Context, publisher pubsub.Publisher[notify.Notification], sessionID, kind string, err error) {
	if ctx.Err() != nil {
		return
	}
	slog.Warn("Translation failed", "kind", kind, "session_id", sessionID, "error", err)
	if publisher != nil {
		publisher.Publish(pubsub.CreatedEvent, notify.Notification{
			Type:      notify.TypeTranslationFailed,
			SessionID: sessionID,
			Message:   kind + " translation failed. Using the original text.",
		})
	}
}
