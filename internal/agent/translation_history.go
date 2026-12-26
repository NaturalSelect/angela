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

const translationPageSize = 32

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

type translationPair struct {
	direction      translationDirection
	source, target string
}

func (tr translator) languages() message.TranslationLanguages {
	if tr.policy.CommunicationLanguage == "" || tr.policy.WorkingLanguage == "" {
		return message.TranslationLanguages{}
	}
	return message.TranslationLanguages{Working: tr.policy.WorkingLanguage, Communication: tr.policy.CommunicationLanguage}
}

func storedTranslationPair(msg message.Message) (translationPair, bool) {
	// NOTE: Storage always puts the working language in the text part.
	working, communication := msg.Content().Text, msg.Translation
	if strings.TrimSpace(working) == "" || strings.TrimSpace(communication) == "" {
		return translationPair{}, false
	}
	if msg.Role == message.Assistant {
		return translationPair{toCommunicationLanguage, working, communication}, true
	}
	if !IsTranslatablePrompt(msg) {
		return translationPair{}, false
	}
	return translationPair{toWorkingLanguage, communication, working}, true
}

func (tr translator) replayTurn(pair translationPair) [2]fantasy.Message {
	return translationTurn(tr.render(pair.direction, pair.source), pair.target)
}

func translationTurn(request, translation string) [2]fantasy.Message {
	return [2]fantasy.Message{
		fantasy.NewUserMessage(request),
		{
			Role:    fantasy.MessageRoleAssistant,
			Content: []fantasy.MessagePart{fantasy.TextPart{Text: translationTagOpen + translation + translationTagClose}},
		},
	}
}

func translationContextMessages(text string) []fantasy.Message {
	if text == "" {
		return nil
	}
	return []fantasy.Message{fantasy.NewUserMessage("<context>\n" + html.EscapeString(text) + "\n</context>")}
}

func (tr translator) translationSummary(ctx context.Context, sessionID string, window int64) (message.TranslationSummary, error) {
	sess, err := tr.sessions.Get(ctx, sessionID)
	if err != nil {
		return message.TranslationSummary{}, err
	}
	return tr.messages.GetTranslationSummary(ctx, message.TranslationBoundary{
		SessionID: sess.ID, OwnerSummaryID: sess.SummaryMessageID, ContextWindow: window,
		WorkingLanguage: tr.policy.WorkingLanguage, CommunicationLanguage: tr.policy.CommunicationLanguage,
	})
}

type translationEstimate struct {
	previous  message.TranslationSummary
	tokens    int64
	overflow  bool
	threshold int64
}

func (tr translator) loadHistory(ctx context.Context, req translationRequest, window, reserved int64) ([]fantasy.Message, translationEstimate, error) {
	var estimate translationEstimate
	if req.sessionID == "" {
		return nil, estimate, nil
	}
	ctx = message.WithTranslationLanguages(ctx, tr.languages())
	previous, err := tr.translationSummary(ctx, req.sessionID, window)
	if err != nil {
		return nil, estimate, err
	}
	estimate.previous = previous
	budget := window - reserved
	if budget <= 0 {
		if req.before != "" {
			// NOTE: A zero limit still checks for undo.
			_, err = tr.messages.ListTranslationPage(ctx, req.sessionID, previous.OwnerSummaryID, req.before, 0)
		}
		estimate.overflow = true
		return nil, estimate, err
	}

	var turns [][2]fantasy.Message
	var prefix []fantasy.Message
	before := req.before
pages:
	for {
		page, err := tr.messages.ListTranslationPage(ctx, req.sessionID, previous.OwnerSummaryID, before, translationPageSize)
		if err != nil {
			return nil, estimate, err
		}
		for _, msg := range page {
			// NOTE: A delayed request or undo can exclude the glossary's last pair.
			if msg.ID == previous.ThroughID || msg.IsSummaryMessage {
				text := previous.Text
				if msg.IsSummaryMessage {
					text = msg.Content().Text
				}
				background := translationContextMessages(text)
				n := estimateMessageTokens(background)
				if estimate.tokens+n <= budget {
					prefix = background
					estimate.tokens += n
				} else {
					estimate.overflow = true
				}
				break pages
			}
			pair, ok := storedTranslationPair(msg)
			if !ok {
				continue
			}
			turn := tr.replayTurn(pair)
			n := estimateMessageTokens(turn[:])
			if estimate.tokens+n > budget {
				estimate.overflow = true
				break pages
			}
			turns = append(turns, turn)
			estimate.tokens += n
		}
		if len(page) < translationPageSize {
			break
		}
		before = page[len(page)-1].ID
	}
	slices.Reverse(turns)
	history := make([]fantasy.Message, 0, len(prefix)+2*len(turns))
	history = append(history, prefix...)
	for _, turn := range turns {
		history = append(history, turn[:]...)
	}
	return history, estimate, nil
}
