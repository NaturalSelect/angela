package agent

import (
	"database/sql"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestTranslationHistoryRebuildsRequestsWithoutPrivateParts(t *testing.T) {
	t.Parallel()
	r := translationRequest{policy: config.TranslationPolicy{WorkingLanguage: "English", CommunicationLanguage: "Chinese"}}
	msg := func(role message.MessageRole, text, translation string) message.Message {
		return message.Message{Role: role, Translation: translation, Parts: []message.ContentPart{message.TextContent{Text: text}}}
	}
	prompt := msg(message.User, "Explain it", "解释一下")
	prompt.Parts = append(prompt.Parts, message.BinaryContent{MIMEType: "text/plain", Data: []byte("private file")})
	reply := msg(message.Assistant, "Here it is", "如下")
	reply.Parts = append(reply.Parts, message.ToolCall{Input: "private tool"})
	msgs := []message.Message{
		msg(message.System, "private system", ""), msg(message.Tool, "private result", ""),
		msg(message.User, reminder.Wrap("private reminder"), ""),
		msg(message.User, " <loaded_skill>private skill", ""),
		msg(message.User, message.WrapInterruptedPrompt("private resume"), ""),
		msg(message.User, "background", ""), prompt, reply, msg(message.Assistant, "next context", ""),
	}
	_, first := r.history(msgs[:6], "解释一下", 0)
	history, next := r.history(msgs, "继续", 0)
	require.Len(t, history, 4)
	require.NotContains(t, first, "private")
	require.Contains(t, first, "<context>\nbackground\n</context>")
	require.Equal(t, fantasy.NewUserMessage(first), history[0])
	require.Equal(t, "Explain it", history[1].Content[0].(fantasy.TextPart).Text)
	r.direction = toCommunicationLanguage
	require.Equal(t, fantasy.NewUserMessage(r.render("Here it is")), history[2])
	require.Equal(t, "如下", history[3].Content[0].(fantasy.TextPart).Text)
	require.Contains(t, next, "<context>\nnext context\n</context>")
	require.Contains(t, next, "继续")
	require.Equal(t, "解释一下", openingPrompt([]message.Message{prompt}))
}

func TestTranslationHistoryBoundsBackgroundAndPairs(t *testing.T) {
	t.Parallel()
	r := translationRequest{}
	var msgs []message.Message
	for range 12 {
		msgs = append(msgs, message.Message{Role: message.User, Translation: "question", Parts: []message.ContentPart{message.TextContent{Text: "prompt"}}})
	}
	history, _ := r.history(msgs, "current", 512)
	require.NotEmpty(t, history)
	require.LessOrEqual(t, estimateMessageTokens(history), int64(256))
	require.Zero(t, len(history)%2)
	for _, text := range []string{strings.Repeat("old", 1024), "recent"} {
		msgs = append(msgs, message.Message{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: text}}})
	}
	history, current := r.history(msgs, "current", 512)
	require.Empty(t, history)
	require.Contains(t, current, "recent")
	require.NotContains(t, current, "old")
}

func TestTranslationPromptStopsAtCurrentMessage(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx := t.Context()
	add := func(text string, summary bool) string {
		m, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant, IsSummaryMessage: summary, Parts: []message.ContentPart{message.TextContent{Text: text}}})
		require.NoError(t, err)
		return m.ID
	}
	old := add("old", false)
	summary := add("adopted", true)
	add("rejected", true)
	current := add("current", false)
	add("future", false)
	sess, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	sess.SummaryMessageID = summary
	_, err = c.sessions.Save(ctx, sess)
	require.NoError(t, err)
	req := translationRequest{sessionID: id, before: current}
	history, prompt, err := c.translationPrompt(ctx, req, "current", 0)
	require.NoError(t, err)
	require.Empty(t, history)
	require.Equal(t, "<context>\nadopted\n</context>\n"+req.render("current"), prompt)
	req.before = old
	_, prompt, err = c.translationPrompt(ctx, req, "old", 0)
	require.NoError(t, err)
	require.Equal(t, req.render("old"), prompt)
	_, err = c.messages.DeleteFrom(ctx, id, current)
	require.NoError(t, err)
	req.before = current
	_, _, err = c.translationPrompt(ctx, req, "current", 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
