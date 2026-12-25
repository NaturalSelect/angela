package agent

import (
	"context"
	"log/slog"
	"sync"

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
}

type translator struct {
	policy     config.TranslationPolicy
	sessions   session.Service
	messages   message.Service
	boundaries *sync.Map
	notify     pubsub.Publisher[notify.Notification]
	models     func() modelFactory
	hostFor    func(ctx context.Context, sessionID string) config.ActiveAgent
}

// NOTE: Freeze the language pair, but resolve masking per model request.
func (c *coordinator) newTranslator() (translator, bool) {
	policy := c.cfg.TranslationPolicy()
	return translator{
		policy:     policy,
		sessions:   c.sessions,
		messages:   c.messages,
		boundaries: &c.translationBoundaries,
		notify:     c.notify,
		models:     c.models,
		hostFor:    c.instanceFor,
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
