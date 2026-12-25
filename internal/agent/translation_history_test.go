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
	tr := translator{policy: config.TranslationPolicy{WorkingLanguage: "English", CommunicationLanguage: "Chinese"}}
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
	first := tr.render(toWorkingLanguage, "解释一下")
	require.Equal(t, "Speaker: user\nSource language: Chinese\nTarget language: English (working language)\n\n<input>\n解释一下\n</input>", first)
	second := tr.render(toCommunicationLanguage, "Here it is")
	require.Equal(t, "Speaker: assistant\nSource language: English\nTarget language: Chinese (communication language)\n\n<input>\nHere it is\n</input>", second)
	want := []fantasy.Message{fantasy.NewUserMessage(first), fantasy.NewUserMessage(second)}
	require.Equal(t, want, tr.history(msgs, 0))

	prompt.Translation = "解释一下"
	prompt.SetContent("Explain it")
	reply.Translation = "如下"
	require.Equal(t, want, tr.history([]message.Message{prompt, reply}, 0))
	require.Equal(t, "解释一下", openingPrompt([]message.Message{prompt}))
}

func TestTranslationHistoryBoundsSourceBlocks(t *testing.T) {
	t.Parallel()
	tr := translator{}
	var msgs []message.Message
	for range 12 {
		msgs = append(msgs, message.Message{Role: message.User, Translation: "question", Parts: []message.ContentPart{message.TextContent{Text: "prompt"}}})
	}
	history := tr.history(msgs, 512)
	require.NotEmpty(t, history)
	require.LessOrEqual(t, estimateMessageTokens(history), int64(256))
	for _, text := range []string{strings.Repeat("old", 1024), "recent"} {
		msgs = append(msgs, message.Message{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: text}}})
	}
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage(tr.render(toCommunicationLanguage, "recent"))}, tr.history(msgs, 512))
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
	tr, _ := c.newTranslator()
	req := translationRequest{sessionID: id, before: current}
	history, err := tr.loadHistory(ctx, req, 0)
	require.NoError(t, err)
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage("<context>\nadopted\n</context>")}, history)
	req.before = old
	history, err = tr.loadHistory(ctx, req, 0)
	require.NoError(t, err)
	require.Empty(t, history)
	_, err = c.messages.DeleteFrom(ctx, id, current)
	require.NoError(t, err)
	req.before = current
	_, err = tr.loadHistory(ctx, req, 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
