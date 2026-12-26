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

type translationBoundary struct {
	summaryID string
	window    int64
	droppedID string
}

func (tr translator) loadHistory(ctx context.Context, req translationRequest, window, reserved int64) ([]fantasy.Message, error) {
	if req.sessionID == "" {
		return nil, nil
	}
	sess, err := tr.sessions.Get(ctx, req.sessionID)
	if err != nil {
		return nil, err
	}
	if window <= 0 {
		window = 32000
	}
	budget := min(window/2, window-reserved)
	if budget <= 0 {
		if req.before != "" {
			// NOTE: A zero limit still checks for undo.
			_, err = tr.messages.ListTranslationPage(ctx, sess.ID, sess.SummaryMessageID, req.before, 0)
		}
		return nil, err
	}
	var stop string
	if cached, ok := tr.boundaries.Load(sess.ID); ok {
		boundary := cached.(translationBoundary)
		if boundary.window == window && boundary.summaryID == sess.SummaryMessageID {
			stop = boundary.droppedID
		}
	}

	const pageSize = 32
	var history []fantasy.Message
	var ids []string
	var total int64
	before := req.before
pages:
	for {
		page, err := tr.messages.ListTranslationPage(ctx, sess.ID, sess.SummaryMessageID, before, pageSize)
		if err != nil {
			return nil, err
		}
		for _, msg := range page {
			if msg.ID == stop {
				break pages
			}
			block := tr.renderMessage(msg)
			if block == "" {
				continue
			}
			ids = append(ids, msg.ID)
			history = append(history, fantasy.NewUserMessage(block))
			total += estimateMessageTokens(history[len(history)-1:])
			if total > budget {
				break pages
			}
		}
		if len(page) < pageSize {
			break
		}
		before = page[len(page)-1].ID
	}
	if total > budget && budget < window/2 {
		// NOTE: A large request must not evict the next request's prefix.
		history = history[:len(history)-1]
	} else if total > budget {
		// NOTE: Drop a chunk so appends keep the same cached prefix.
		var dropped int64
		for len(history) > 0 && dropped < max(1, window/4) {
			last := len(history) - 1
			dropped += estimateMessageTokens(history[last:])
			history[last] = fantasy.Message{}
			history = history[:last]
		}
		tr.boundaries.Store(sess.ID, translationBoundary{sess.SummaryMessageID, window, ids[len(history)]})
	}
	slices.Reverse(history)
	return history, nil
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
