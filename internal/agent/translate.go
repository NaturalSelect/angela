package agent

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
)

func IsTranslatablePrompt(msg message.Message) bool {
	if msg.Role != message.User || msg.IsSummaryMessage || msg.HasShellCommand() || msg.IsReminder() || msg.IsInterruptedResume() {
		return false
	}
	content := msg.Content()
	return !content.Generated && strings.TrimSpace(content.Text) != "" && !skills.IsInvocation(content.Text)
}

func (a *sessionAgent) translateStoredInput(ctx context.Context, call *SessionAgentCall, user *message.Message) {
	if !call.typed || a.translateInput == nil {
		return
	}
	call.typed = false
	if !IsTranslatablePrompt(*user) || ctx.Err() != nil {
		return
	}
	translated := user.Clone()
	text, estimate, err := a.translateInput(ctx, &translated)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		notifyTranslationFailed(ctx, a.notify, call.SessionID, "Input", err)
		return
	}
	if text == "" {
		return
	}
	translated.SetContent(text)
	translated.Translation = call.Prompt
	if err := a.messages.Update(ctx, translated); err != nil {
		// NOTE: Replace the pending write too so replay matches this turn.
		if restoreErr := a.messages.Update(ctx, *user); restoreErr != nil {
			slog.Warn("Failed to restore original prompt", "message_id", user.ID, "error", restoreErr)
		}
		notifyTranslationFailed(ctx, a.notify, call.SessionID, "Input", err)
		return
	}
	*user = translated
	call.Prompt = text
	if a.compactTranslations != nil && estimate.needsCompaction(ctx, a.messages, user.ID) {
		a.compactTranslations(call.SessionID)
	}
}

func (c *coordinator) translateInput(ctx context.Context, user *message.Message) (string, translationEstimate, error) {
	tr, enabled := c.newTranslator()
	if !enabled {
		return "", translationEstimate{}, nil
	}
	req := translationRequest{sessionID: user.SessionID, before: user.ID, direction: toWorkingLanguage}
	user.SetTranslationLanguages(tr.languages())
	return tr.translateMessage(ctx, req, user.Content().Text)
}

func (c *coordinator) translateReply(reply message.Message) {
	tr, enabled := c.newTranslator()
	if !enabled || c.lifetime == nil {
		return
	}
	// NOTE: Tool callbacks may mutate Parts after we enqueue.
	text := reply.Content().Text
	if strings.TrimSpace(text) == "" {
		return
	}
	req := translationRequest{sessionID: reply.SessionID, before: reply.ID, direction: toCommunicationLanguage}
	ctx := message.WithTranslationLanguages(c.lifetime, tr.languages())
	c.translations.enqueue(ctx, req.sessionID, req.before, func(ctx context.Context) string {
		translation, estimate, err := tr.translateMessage(ctx, req, text)
		if err == nil {
			// NOTE: Shutdown waits for a completed reply to reach storage.
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), translationWriteTimeout)
			defer cancel()
			err = c.messages.SetTranslation(writeCtx, req.before, translation)
		}
		if err == nil {
			if estimate.needsCompaction(ctx, tr.messages, req.before) {
				tr.scheduleCompaction(req.sessionID)
			}
			return translation
		}
		if ctx.Err() != nil || errors.Is(err, session.ErrSessionNotFound) || errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		// NOTE: Undo can remove the reply while the model is translating it.
		if _, lookupErr := c.messages.Get(ctx, req.before); !errors.Is(lookupErr, sql.ErrNoRows) {
			tr.reportFailure(ctx, req.sessionID, "Reply", err)
		}
		return ""
	})
}

func (c *coordinator) inheritTranslations(sessionID string, copies map[string]string, pending []*replyTranslation) {
	for _, source := range pending {
		id, copied := copies[source.messageID]
		if !copied {
			continue
		}
		ctx := message.WithTranslationLanguages(c.lifetime, source.languages)
		c.translations.enqueue(ctx, sessionID, id, func(ctx context.Context) string {
			select {
			case <-source.done:
			case <-ctx.Done():
				return ""
			}
			if source.text == "" || ctx.Err() != nil {
				return ""
			}
			if err := c.messages.SetTranslation(ctx, id, source.text); err != nil && !errors.Is(err, sql.ErrNoRows) {
				slog.Warn("Failed to copy reply translation", "message_id", id, "error", err)
			}
			return source.text
		})
	}
	c.compactTranslations(sessionID)
}

func (c *coordinator) WaitForTranslations(ctx context.Context, sessionID string) error {
	return c.translations.wait(ctx, sessionID)
}
