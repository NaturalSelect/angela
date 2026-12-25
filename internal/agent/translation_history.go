package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/message"
)

func (tr translator) render(direction translationDirection, text string) string {
	source, target := tr.policy.WorkingLanguage, tr.policy.CommunicationLanguage
	speaker, purpose := "assistant", "communication"
	if direction == toWorkingLanguage {
		source, target = target, source
		speaker, purpose = "user", "working"
	}
	return fmt.Sprintf("Speaker: %s\nSource language: %s\nTarget language: %s (%s language)\n\n<input>\n%s\n</input>", speaker, source, target, purpose, text)
}

func (tr translator) loadHistory(ctx context.Context, req translationRequest, window int64) ([]fantasy.Message, error) {
	if req.sessionID == "" {
		return nil, nil
	}
	sess, err := tr.sessions.Get(ctx, req.sessionID)
	if err != nil {
		return nil, err
	}
	msgs, err := getSessionMessages(ctx, tr.messages, sess)
	if err != nil {
		return nil, err
	}
	if req.before != "" {
		end := slices.IndexFunc(msgs, func(m message.Message) bool { return m.ID == req.before })
		if end < 0 {
			// NOTE: A newer summary must not leak into an older queued reply.
			_, err := tr.messages.Get(ctx, req.before)
			return nil, err
		}
		msgs = msgs[:end]
	}
	if sess.BaseMessageID != "" {
		// NOTE: The first prompt after the inherited transcript is the fork instruction.
		base := slices.IndexFunc(msgs, func(m message.Message) bool { return m.ID == sess.BaseMessageID })
		if base >= 0 {
			for i := base + 1; i < len(msgs); i++ {
				if msgs[i].Role == message.User && !msgs[i].IsReminder() {
					msgs = slices.Delete(msgs, i, i+1)
					break
				}
			}
		}
	}
	return tr.history(msgs, window), nil
}

func (tr translator) renderMessage(msg message.Message) string {
	text := msg.TypedText()
	if strings.TrimSpace(text) == "" {
		return ""
	}
	switch {
	case msg.IsSummaryMessage:
		return "<context>\n" + text + "\n</context>"
	case msg.Role == message.Assistant:
		return tr.render(toCommunicationLanguage, text)
	case IsTranslatablePrompt(msg):
		return tr.render(toWorkingLanguage, text)
	default:
		return ""
	}
}

func (tr translator) history(msgs []message.Message, window int64) []fantasy.Message {
	if window <= 0 {
		window = 32000
	}
	var history []fantasy.Message
	for _, msg := range msgs {
		if block := tr.renderMessage(msg); block != "" {
			history = append(history, fantasy.NewUserMessage(block))
		}
	}
	// NOTE: Drop complete chunks from the front to preserve a stable cached prefix.
	for total := estimateMessageTokens(history); total > window/2; {
		var dropped int64
		for len(history) > 0 && dropped < max(1, window/4) {
			dropped += estimateMessageTokens(history[:1])
			history = history[1:]
		}
		total -= dropped
	}
	return history
}
