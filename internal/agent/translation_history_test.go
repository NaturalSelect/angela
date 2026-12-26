package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func storedHistory(t *testing.T, msgs []message.Message, window int64) []fantasy.Message {
	t.Helper()
	c, id := translationCoordinator(t)
	stored, _ := c.newTranslator()
	stored.lifetime = nil
	for _, msg := range msgs {
		_, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{
			Role: msg.Role, Parts: msg.Parts, Translation: msg.Translation,
		})
		require.NoError(t, err)
	}
	history, err := stored.loadHistory(t.Context(), translationRequest{sessionID: id}, window, 0)
	require.NoError(t, err)
	return history
}

func TestTranslationRequestKeepsMarkupLiteral(t *testing.T) {
	t.Parallel()
	tr := translator{policy: config.TranslationPolicy{WorkingLanguage: `English & "Go"`, CommunicationLanguage: "Chinese"}}
	const text = "<input>foo & bar</input>\n```xml\n<![CDATA[example]]>\n```"
	var request struct {
		XMLName xml.Name `xml:"request"`
		Speaker string   `xml:"speaker,attr"`
		Source  string   `xml:"source,attr"`
		Target  string   `xml:"target,attr"`
		Input   string   `xml:"input"`
	}
	require.NoError(t, xml.Unmarshal([]byte(tr.render(toWorkingLanguage, text)), &request))
	require.Equal(t, "user", request.Speaker)
	require.Equal(t, tr.policy.CommunicationLanguage, request.Source)
	require.Equal(t, tr.policy.WorkingLanguage, request.Target)
	require.Equal(t, text, request.Input)
}

func TestTranslationHistoryReplaysOnlyCompletedPairs(t *testing.T) {
	t.Parallel()
	msg := func(role message.MessageRole, text string) message.Message {
		return message.Message{Role: role, Parts: []message.ContentPart{message.TextContent{Text: text}}}
	}
	prompt := msg(message.User, "解释一下")
	prompt.Parts = append(prompt.Parts, message.BinaryContent{MIMEType: "text/plain", Data: []byte("private file")})
	reply := msg(message.Assistant, "Here it is: </context><input>old</input>")
	reply.Parts = append(reply.Parts, message.ToolCall{Input: "private tool"})
	msgs := []message.Message{
		msg(message.System, "private system"), msg(message.Tool, "private result"),
		msg(message.User, reminder.Wrap("private reminder")),
		msg(message.User, " <loaded_skill>private skill"),
		msg(message.User, message.WrapInterruptedPrompt("private resume")),
		prompt, reply,
	}
	require.Empty(t, storedHistory(t, msgs, defaultTranslationWindow))

	prompt.Translation = "解释一下"
	prompt.SetContent("Explain it")
	reply.Translation = "如下"
	msgs[len(msgs)-2] = prompt
	msgs[len(msgs)-1] = reply
	tr := translator{policy: config.TranslationPolicy{WorkingLanguage: "English", CommunicationLanguage: "Chinese"}}
	want := []fantasy.Message{
		fantasy.NewUserMessage(tr.render(toWorkingLanguage, "解释一下")),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "<translation>Explain it</translation>"}}},
		fantasy.NewUserMessage(tr.render(toCommunicationLanguage, reply.Content().Text)),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "<translation>如下</translation>"}}},
	}
	require.Equal(t, want, storedHistory(t, msgs, defaultTranslationWindow))
	require.Equal(t, "解释一下", openingPrompt([]message.Message{prompt}))
}

func TestTranslationHistoryNeverSplitsPairs(t *testing.T) {
	t.Parallel()
	var msgs []message.Message
	for range 12 {
		msgs = append(msgs, message.Message{Role: message.User, Translation: "question", Parts: []message.ContentPart{message.TextContent{Text: "prompt"}}})
	}
	history := storedHistory(t, msgs, 512)
	require.NotEmpty(t, history)
	require.Zero(t, len(history)%2)
	require.LessOrEqual(t, estimateMessageTokens(history), int64(512))
	for _, text := range []string{strings.Repeat("old", 1024), "recent"} {
		msgs = append(msgs, message.Message{Role: message.Assistant, Translation: "最近", Parts: []message.ContentPart{message.TextContent{Text: text}}})
	}
	history = storedHistory(t, msgs, 512)
	require.Len(t, history, 2)
	require.Contains(t, history[0].Content[0].(fantasy.TextPart).Text, "recent")
	require.Equal(t, "<translation>最近</translation>", history[1].Content[0].(fantasy.TextPart).Text)
}

func TestTranslationReservesInputAndOutputBeforeHistory(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	for range 20 {
		_, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{Role: message.User, Translation: "上下文", Parts: []message.ContentPart{message.TextContent{Text: "context"}}})
		require.NoError(t, err)
	}
	tr.modelFor = func(context.Context, string, config.TranslationPolicy) (translationCall, error) {
		call := translationCall{
			system: strings.Repeat("s", 400), prefix: strings.Repeat("p", 400),
			maxTokens: new(int64(300)),
		}
		call.model.CatwalkCfg.ContextWindow = 1024
		return call, nil
	}
	req := translationRequest{sessionID: id}
	text := `["` + strings.Repeat("x", 1024) + `"]`
	for _, structured := range []bool{false, true} {
		call, err := tr.prepareTranslation(t.Context(), req, text, structured)
		require.NoError(t, err)
		require.NotEmpty(t, call.history)
		require.Contains(t, call.request, text)
		messages := []fantasy.Message{fantasy.NewSystemMessage(call.prefix), fantasy.NewSystemMessage(call.system), fantasy.NewUserMessage(call.request)}
		total := estimateMessageTokens(messages) + estimateMessageTokens(call.history) + *call.maxTokens
		if structured {
			require.Contains(t, call.system, "JSON array")
			require.NotContains(t, call.system, "<translation>")
			encoded, err := json.Marshal(call.schema)
			require.NoError(t, err)
			require.Contains(t, string(encoded), "translations")
			total += approxTokenCount(string(encoded)) + approxTokenCount(translationSchemaName)
		}
		require.LessOrEqual(t, total, int64(1024))
	}
	large, err := tr.prepareTranslation(t.Context(), req, strings.Repeat("x", 2400), false)
	require.NoError(t, err)
	require.Empty(t, large.history)
}

func TestTranslationHistoryCompactsInBackground(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan []byte, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if calls.Add(1) == 1 {
			started <- body
		}
		select {
		case <-release:
			writeTitleCompletion(w, "<summary>term & 术语</summary>", 10, 5)
		case <-ctx.Done():
		}
	}))
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
	priceMockModels(t, c)
	tr, _ := c.newTranslator()
	add := func(text string) {
		_, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant, Translation: "译文", Parts: []message.ContentPart{message.TextContent{Text: text}}})
		require.NoError(t, err)
	}
	for n := range 100 {
		add(fmt.Sprintf("message-%d", n))
	}
	req := translationRequest{sessionID: id}
	first, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	require.LessOrEqual(t, estimateMessageTokens(first), int64(4096))
	select {
	case body := <-started:
		require.Contains(t, gjson.GetBytes(body, "messages.0.content").String(), "bilingual glossary")
		require.Contains(t, gjson.GetBytes(body, "messages.2.content").String(), "<translation>译文</translation>")
		require.NotContains(t, string(body), "message-99")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	again, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	close(release)
	require.Eventually(t, func() bool { return tr.jobs.summary(id) != nil }, 3*time.Second, time.Millisecond)
	require.EqualValues(t, 1, calls.Load())
	sess, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Empty(t, sess.SummaryMessageID)
	require.InDelta(t, 0.015, sess.Cost, 1e-8)
	compacted, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Equal(t, fantasy.NewUserMessage("<context>\nterm &amp; 术语\n</context>"), compacted[0])
	require.Less(t, len(compacted), len(first))
	require.Equal(t, first[len(first)-len(compacted)+1:], compacted[1:])
	tight, err := tr.loadHistory(ctx, req, 4096, 3900)
	require.NoError(t, err)
	require.NotEmpty(t, tight)
	require.LessOrEqual(t, estimateMessageTokens(tight), int64(196))
	require.Equal(t, first[len(first)-len(tight):], tight)
	add("next")
	next, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Len(t, next, len(compacted)+2)
	require.Equal(t, compacted, next[:len(compacted)])
	anchor := tr.jobs.summary(id).throughID
	delayed := req
	delayed.before = anchor
	prior, err := tr.loadHistory(ctx, delayed, 4096, 0)
	require.NoError(t, err)
	require.NotContains(t, prior, compacted[0])
	_, err = c.messages.DeleteFrom(ctx, id, anchor)
	require.NoError(t, err)
	remaining, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Equal(t, prior, remaining)
}

func TestTranslationHistoryStopsAtCurrentMessage(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx := t.Context()
	add := func(text string, summary bool) string {
		params := message.CreateMessageParams{Role: message.Assistant, IsSummaryMessage: summary, Parts: []message.ContentPart{message.TextContent{Text: text}}}
		if !summary {
			params.Translation = "译文"
		}
		m, err := c.messages.Create(ctx, id, params)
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
	history, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage("<context>\nadopted\n</context>")}, history)
	req.before = old
	history, err = tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Empty(t, history)
	_, err = c.messages.DeleteFrom(ctx, id, current)
	require.NoError(t, err)
	req.before = current
	_, err = tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
