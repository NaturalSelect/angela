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
	msg := func(role message.MessageRole, text string) message.Message {
		return message.Message{Role: role, Parts: []message.ContentPart{message.TextContent{Text: text}}}
	}
	prompt := msg(message.User, "解释一下")
	prompt.Parts = append(prompt.Parts, message.BinaryContent{MIMEType: "text/plain", Data: []byte("private file")})
	reply := msg(message.Assistant, "Here it is")
	reply.Parts = append(reply.Parts, message.ToolCall{Input: "private tool"})
	msgs := []message.Message{
		msg(message.System, "private system"), msg(message.Tool, "private result"),
		msg(message.User, reminder.Wrap("private reminder")),
		msg(message.User, " <loaded_skill>private skill"),
		msg(message.User, message.WrapInterruptedPrompt("private resume")),
		prompt, reply,
	}
	first := r.render("解释一下")
	require.Equal(t, "Speaker: user\nSource language: Chinese\nTarget language: English (working language)\n\n<input>\n解释一下\n</input>", first)
	r.direction = toCommunicationLanguage
	second := r.render("Here it is")
	require.Equal(t, "Speaker: assistant\nSource language: English\nTarget language: Chinese (communication language)\n\n<input>\nHere it is\n</input>", second)
	want := []fantasy.Message{fantasy.NewUserMessage(first), fantasy.NewUserMessage(second)}
	require.Equal(t, want, r.history(msgs, 0))

	prompt.Translation = "解释一下"
	prompt.SetContent("Explain it")
	reply.Translation = "如下"
	r.direction = toWorkingLanguage
	require.Equal(t, want, r.history([]message.Message{prompt, reply}, 0))
	require.Equal(t, "解释一下", openingPrompt([]message.Message{prompt}))
}

func TestTranslationHistoryBoundsSourceBlocks(t *testing.T) {
	t.Parallel()
	r := translationRequest{}
	var msgs []message.Message
	for range 12 {
		msgs = append(msgs, message.Message{Role: message.User, Translation: "question", Parts: []message.ContentPart{message.TextContent{Text: "prompt"}}})
	}
	history := r.history(msgs, 512)
	require.NotEmpty(t, history)
	require.LessOrEqual(t, estimateMessageTokens(history), int64(256))
	for _, text := range []string{strings.Repeat("old", 1024), "recent"} {
		msgs = append(msgs, message.Message{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: text}}})
	}
	r.direction = toCommunicationLanguage
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage(r.render("recent"))}, r.history(msgs, 512))
}

func TestTranslationHistoryStopsAtCurrentMessage(t *testing.T) {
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
	history, err := c.translationHistory(ctx, req, 0)
	require.NoError(t, err)
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage("<context>\nadopted\n</context>")}, history)
	req.before = old
	history, err = c.translationHistory(ctx, req, 0)
	require.NoError(t, err)
	require.Empty(t, history)
	_, err = c.messages.DeleteFrom(ctx, id, current)
	require.NoError(t, err)
	req.before = current
	_, err = c.translationHistory(ctx, req, 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
