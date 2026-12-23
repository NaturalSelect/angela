package agent

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
)

type translationDirection uint8

const (
	toWorkingLanguage translationDirection = iota
	toCommunicationLanguage
)

func IsTranslatablePrompt(msg message.Message) bool {
	if msg.Role != message.User || msg.IsSummaryMessage || msg.HasShellCommand() || msg.IsReminder() || msg.IsInterruptedResume() {
		return false
	}
	text := msg.Content().Text
	return strings.TrimSpace(text) != "" && !skills.IsInvocation(text)
}

func (a *sessionAgent) translateStoredInput(ctx context.Context, call *SessionAgentCall, user *message.Message) {
	if !call.typed || a.translateInput == nil {
		return
	}
	call.typed = false
	if !IsTranslatablePrompt(*user) || ctx.Err() != nil {
		return
	}
	text, err := a.translateInput(ctx, *user)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		notifyTranslationFailed(a.notify, call.SessionID, "Input", err)
		return
	}
	if text == "" {
		return
	}
	translated := user.Clone()
	translated.SetContent(text)
	translated.Translation = call.Prompt
	if err := a.messages.Update(ctx, translated); err != nil {
		// NOTE: Replace the pending write too so replay matches this turn.
		if restoreErr := a.messages.Update(ctx, *user); restoreErr != nil {
			slog.Warn("Failed to restore original prompt", "message_id", user.ID, "error", restoreErr)
		}
		if ctx.Err() == nil {
			notifyTranslationFailed(a.notify, call.SessionID, "Input", err)
		}
		return
	}
	*user = translated
	call.Prompt = text
}

func (c *coordinator) translateInput(ctx context.Context, user message.Message) (string, error) {
	policy := c.cfg.TranslationPolicy()
	if !policy.Enabled {
		return "", nil
	}
	req := translationRequest{sessionID: user.SessionID, before: user.ID, policy: policy, direction: toWorkingLanguage}
	return c.translateText(ctx, req, user.Content().Text)
}

func (c *coordinator) translateReply(reply message.Message) {
	policy := c.cfg.TranslationPolicy()
	if !policy.Enabled || c.lifetime == nil {
		return
	}
	// NOTE: Capture only immutable text before the tool callbacks update Parts.
	text := reply.Content().Text
	if strings.TrimSpace(text) == "" {
		return
	}
	req := translationRequest{sessionID: reply.SessionID, before: reply.ID, policy: policy, direction: toCommunicationLanguage}
	c.translations.enqueue(req.sessionID, func() {
		if c.lifetime.Err() != nil {
			return
		}
		translation, err := c.translateText(c.lifetime, req, text)
		if err == nil {
			err = c.messages.SetTranslation(c.lifetime, req.before, translation)
		}
		if err == nil || c.lifetime.Err() != nil || errors.Is(err, session.ErrSessionNotFound) || errors.Is(err, sql.ErrNoRows) {
			return
		}
		// NOTE: Undo can remove the reply while the model is translating it.
		if _, lookupErr := c.messages.Get(c.lifetime, req.before); !errors.Is(lookupErr, sql.ErrNoRows) && c.lifetime.Err() == nil {
			notifyTranslationFailed(c.notify, req.sessionID, "Reply", err)
		}
	})
}

func (c *coordinator) WaitForTranslations(ctx context.Context, sessionID string) error {
	return c.translations.wait(ctx, sessionID)
}

func notifyTranslationFailed(publisher pubsub.Publisher[notify.Notification], sessionID, kind string, err error) {
	slog.Warn("Translation failed", "kind", kind, "session_id", sessionID, "error", err)
	if publisher != nil {
		publisher.Publish(pubsub.CreatedEvent, notify.Notification{
			Type:      notify.TypeTranslationFailed,
			SessionID: sessionID,
			Message:   kind + " translation failed. Using the original text.",
		})
	}
}
