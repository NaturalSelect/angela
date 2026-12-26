package agent

import (
	"context"
	"fmt"
	"html"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/message"
)

func (tr translator) render(direction translationDirection, text string) string {
	source, target := tr.policy.WorkingLanguage, tr.policy.CommunicationLanguage
	speaker := "assistant"
	if direction == toWorkingLanguage {
		source, target = target, source
		speaker = "user"
	}
	// NOTE: Split CDATA terminators so Markdown and code stay literal.
	text = strings.ReplaceAll(text, "]]>", "]]]]><![CDATA[>")
	return fmt.Sprintf(`<request speaker="%s" source="%s" target="%s">
<input><![CDATA[%s]]></input>
</request>`, speaker, html.EscapeString(source), html.EscapeString(target), text)
}

type translationTurn struct {
	id       string
	messages [2]fantasy.Message
}

func (tr translator) replayTurn(msg message.Message) (translationTurn, bool) {
	// NOTE: Storage always puts the working language in the text part.
	source, target := msg.Content().Text, msg.Translation
	if strings.TrimSpace(source) == "" || strings.TrimSpace(target) == "" {
		return translationTurn{}, false
	}
	direction := toCommunicationLanguage
	if msg.Role != message.Assistant {
		if !IsTranslatablePrompt(msg) {
			return translationTurn{}, false
		}
		source, target = target, source
		direction = toWorkingLanguage
	}
	return translationTurn{id: msg.ID, messages: [2]fantasy.Message{
		fantasy.NewUserMessage(tr.render(direction, source)),
		{
			Role:    fantasy.MessageRoleAssistant,
			Content: []fantasy.MessagePart{fantasy.TextPart{Text: translationTagOpen + target + translationTagClose}},
		},
	}}, true
}

func (tr translator) loadHistory(ctx context.Context, req translationRequest, window, reserved int64) ([]fantasy.Message, error) {
	if req.sessionID == "" {
		return nil, nil
	}
	sess, err := tr.sessions.Get(ctx, req.sessionID)
	if err != nil {
		return nil, err
	}
	budget := window - reserved
	if budget <= 0 {
		if req.before != "" {
			// NOTE: A zero limit still checks for undo.
			_, err = tr.messages.ListTranslationPage(ctx, sess.ID, sess.SummaryMessageID, req.before, 0)
		}
		return nil, err
	}

	previous := tr.jobs.summary(sess.ID)
	boundary := translationBoundary{ownerSummaryID: sess.SummaryMessageID, window: window, policy: tr.policy}
	const pageSize = 32
	var turns []translationTurn
	var prefix []fantasy.Message
	var total int64
	before := req.before
pages:
	for {
		page, err := tr.messages.ListTranslationPage(ctx, sess.ID, sess.SummaryMessageID, before, pageSize)
		if err != nil {
			return nil, err
		}
		for _, msg := range page {
			// NOTE: Undo or an older request can exclude the summary's last turn.
			var summary string
			switch {
			case previous != nil && previous.boundary == boundary && msg.ID == previous.throughID:
				summary = previous.text
			case msg.IsSummaryMessage:
				summary = msg.Content().Text
			}
			if summary != "" {
				background := fantasy.NewUserMessage("<context>\n" + html.EscapeString(summary) + "\n</context>")
				if n := estimateMessageTokens([]fantasy.Message{background}); total+n <= budget {
					prefix = append(prefix, background)
					total += n
				}
				break pages
			}
			turn, ok := tr.replayTurn(msg)
			if !ok {
				continue
			}
			n := estimateMessageTokens(turn.messages[:])
			if total+n > budget {
				break pages
			}
			turns = append(turns, turn)
			total += n
		}
		if len(page) < pageSize {
			break
		}
		before = page[len(page)-1].ID
	}
	slices.Reverse(turns)
	history := make([]fantasy.Message, 0, len(prefix)+2*len(turns))
	history = append(history, prefix...)
	// NOTE: One unusually large request should not evict the shared prefix.
	compact := total >= max(window/2, budget*3/4)
	prefixTokens := estimateMessageTokens(prefix)
	for i, turn := range turns {
		history = append(history, turn.messages[:]...)
		if compact && i < len(turns)-1 {
			prefixTokens += estimateMessageTokens(turn.messages[:])
			if prefixTokens >= total/2 {
				tr.compactHistory(sess.ID, previous, boundary, turn.id, history)
				compact = false
			}
		}
	}
	return history, nil
}
