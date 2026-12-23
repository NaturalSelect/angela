package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

type translationRequest struct {
	sessionID string
	before    string
	direction translationDirection
	policy    config.TranslationPolicy
}

func (r translationRequest) render(text string) string {
	source, target, purpose := r.policy.WorkingLanguage, r.policy.CommunicationLanguage, "communication"
	if r.direction == toWorkingLanguage {
		source, target, purpose = target, source, "working"
	}
	return fmt.Sprintf("Source language: %s\nTarget language: %s (%s language)\n\n<input>\n%s\n</input>", source, target, purpose, text)
}

func (c *coordinator) translationPrompt(ctx context.Context, req translationRequest, text string, window int64) ([]fantasy.Message, string, error) {
	if req.sessionID == "" {
		return nil, req.render(text), nil
	}
	sess, err := c.sessions.Get(ctx, req.sessionID)
	if err != nil {
		return nil, "", err
	}
	msgs, err := getSessionMessages(ctx, c.messages, sess)
	if err != nil {
		return nil, "", err
	}
	if req.before != "" {
		end := slices.IndexFunc(msgs, func(m message.Message) bool { return m.ID == req.before })
		if end < 0 {
			// NOTE: A newer summary must not leak into an older queued reply.
			if _, err := c.messages.Get(ctx, req.before); err != nil {
				return nil, "", err
			}
			end = 0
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
	history, request := req.history(msgs, text, window)
	return history, request, nil
}

type translationTurn struct {
	input, output string
}

func (r translationRequest) turn(msg message.Message) translationTurn {
	source := msg.Content().Text
	if strings.TrimSpace(source) == "" || (!msg.IsSummaryMessage && msg.Role != message.Assistant && !IsTranslatablePrompt(msg)) {
		return translationTurn{}
	}
	if msg.IsSummaryMessage || msg.Translation == "" {
		return translationTurn{input: "<context>\n" + source + "\n</context>\n"}
	}
	r.direction = toCommunicationLanguage
	target := msg.Translation
	if msg.Role == message.User {
		r.direction = toWorkingLanguage
		source, target = target, source
	}
	return translationTurn{input: r.render(source), output: target}
}

func (t translationTurn) tokens() int64 {
	if t.output == "" {
		return approxTokenCount(t.input)
	}
	return approxTokenCount(t.input) + approxTokenCount(t.output) + approxTokenCount("user") + approxTokenCount("assistant")
}

func (r translationRequest) history(msgs []message.Message, text string, window int64) ([]fantasy.Message, string) {
	if window <= 0 {
		window = 32000
	}
	var turns []translationTurn
	var total int64
	for _, msg := range msgs {
		if turn := r.turn(msg); turn.input != "" {
			turns = append(turns, turn)
			total += turn.tokens()
		}
	}
	// NOTE: Drop complete chunks from the front to preserve a stable cached prefix.
	for total > window/2 {
		var dropped int64
		for len(turns) > 0 && dropped < max(1, window/4) {
			dropped += turns[0].tokens()
			turns = turns[1:]
		}
		total -= dropped
	}
	var history []fantasy.Message
	var background strings.Builder
	for _, turn := range turns {
		if turn.output == "" {
			background.WriteString(turn.input)
			continue
		}
		history = append(history, fantasy.NewUserMessage(background.String()+turn.input), fantasy.Message{
			Role:    fantasy.MessageRoleAssistant,
			Content: []fantasy.MessagePart{fantasy.TextPart{Text: turn.output}},
		})
		background.Reset()
	}
	return history, background.String() + r.render(text)
}
