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
	"testing/synctest"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/db"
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
	history, _, err := stored.loadHistory(t.Context(), translationRequest{sessionID: id}, window, 0)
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
	require.Equal(t, "Explain it", openingPrompt([]message.Message{prompt}, Model{}).text)
}

func TestTranslationHistoryKeepsStoredLanguagesAcrossReload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, env := newModelPrefTestCoordinatorEnv(t, nil)
	c.lifetime = ctx
	c.cfg.Config().Options.Translation = &config.TranslationOptions{
		Enabled: true, WorkingLanguage: "English", CommunicationLanguage: "Chinese",
	}
	sess, err := c.sessions.Create(ctx, "languages")
	require.NoError(t, err)
	id := sess.ID
	server := commitCompletionServer(t, "<translation>translated</translation>", nil)
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
	original, _ := c.newTranslator()
	// NOTE: Legacy translations are displayable but not safe to replay.
	legacy := storeTranslationReply(t, c, id, "legacy", "unlabelled")
	require.Equal(t, "unlabelled", legacy.DisplayText(true))
	sa := c.rootExecutor.(*sessionAgent)
	call := SessionAgentCall{SessionID: id, Prompt: "问题", typed: true}
	user, err := sa.createUserMessage(ctx, call)
	require.NoError(t, err)
	sa.translateStoredInput(ctx, &call, &user)
	reply := storeTranslationReply(t, c, id, "old answer", "")
	c.translateReply(reply)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	waitTranslationCompaction(t, original, id)
	// NOTE: A tool may still have a pre-translation snapshot.
	require.NoError(t, env.messages.Update(ctx, reply))
	require.NoError(t, env.messages.Flush(ctx, reply.ID))

	c.messages = message.NewService(db.New(env.conn))
	req := translationRequest{sessionID: id}
	history := func(tr translator) []fantasy.Message {
		t.Helper()
		tr.jobs = &translationJobs{}
		got, _, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
		require.NoError(t, err)
		return got
	}
	fresh, _ := c.newTranslator()
	stored := history(fresh)
	require.Len(t, stored, 4)
	require.Contains(t, fmt.Sprint(stored[0]), "问题")
	require.Contains(t, fmt.Sprint(stored[2]), "old answer")
	c.cfg.Config().Options.Translation.WorkingLanguage = "German"
	next, _ := c.newTranslator()
	require.Empty(t, history(next))
	c.cfg.Config().Options.Translation.WorkingLanguage = "English"
	c.cfg.Config().Options.Translation.CommunicationLanguage = "French"
	next, _ = c.newTranslator()
	require.Empty(t, history(next))
	current := storeTranslationReply(t, c, id, "new answer", "")
	c.translateReply(current)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	waitTranslationCompaction(t, next, id)
	currentHistory := history(next)
	require.Len(t, currentHistory, 2)
	require.Contains(t, fmt.Sprint(currentHistory[0]), "new answer")
	require.Equal(t, stored, history(fresh))
}

func TestTranslationQueuedBeforeLanguageChangeSurvivesFork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, id := translationCoordinator(t)
	server := commitCompletionServer(t, "<translation>回答</translation>", nil)
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
	original, _ := c.newTranslator()
	stored := storeTranslationReply(t, c, id, "previous", "之前")
	reply := storeTranslationReply(t, c, id, "answer", "")
	fork := storeTranslationReply(t, c, id, "fork", "")
	release := make(chan struct{})
	c.translations.enqueue(ctx, id, "blocker", func(ctx context.Context) string {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ""
	})
	c.translateReply(reply)
	c.cfg.Config().Options.Translation.CommunicationLanguage = "French"
	child, err := c.sessions.CreateTaskSession(ctx, "branch", id, "fork")
	require.NoError(t, err)
	pending := c.translations.snapshot(id)
	copies, err := c.messages.ForkSession(ctx, id, child.ID, "", fork.ID)
	require.NoError(t, err)
	c.inheritTranslations(child.ID, copies, pending)
	close(release)
	for _, sessionID := range []string{id, child.ID} {
		require.NoError(t, c.WaitForTranslations(ctx, sessionID))
		waitTranslationCompaction(t, original, sessionID)
	}
	for _, messageID := range []string{reply.ID, copies[reply.ID], copies[stored.ID]} {
		msg, err := c.messages.Get(ctx, messageID)
		require.NoError(t, err)
		require.NotEmpty(t, msg.Translation)
		require.Equal(t, original.languages(), msg.Content().Languages)
	}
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
	tr.lifetime = nil
	call, err := tr.modelFor(t.Context(), id, tr.policy)
	require.NoError(t, err)
	call.system, call.prefix = strings.Repeat("s", 400), strings.Repeat("p", 400)
	call.maxTokens = new(int64(300))
	call.model.CatwalkCfg.ContextWindow = 1024
	tr.modelFor = func(context.Context, string, config.TranslationPolicy) (translationCall, error) {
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
			encoded, err := json.Marshal(call.nativeSchema)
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

func setTranslationWindow(t *testing.T, c *coordinator, window int64) {
	t.Helper()
	cfg := c.cfg.Config()
	provider, ok := cfg.Providers.Get("mock")
	require.True(t, ok)
	for i := range provider.Models {
		provider.Models[i].ContextWindow = window + 128
	}
	cfg.Providers.Set("mock", provider)
	agent := cfg.Agents[config.AgentTranslate]
	agent.MaxTokens = new(int64(128))
	cfg.Agents[config.AgentTranslate] = agent
}

func waitTranslationCompaction(t *testing.T, tr translator, id string) {
	t.Helper()
	tr.jobs.mu.Lock()
	task := tr.jobs.compactions[id]
	tr.jobs.mu.Unlock()
	if task != nil {
		awaitScheduling(t, task.done)
	}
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
	setTranslationWindow(t, c, 4096)
	add := func(text string) {
		_, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant, Translation: "译文", Parts: []message.ContentPart{message.TextContent{Text: text}}})
		require.NoError(t, err)
	}
	for n := range 100 {
		add(fmt.Sprintf("message-%d", n))
	}
	req := translationRequest{sessionID: id}
	first, _, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	require.LessOrEqual(t, estimateMessageTokens(first), int64(4096))
	require.Zero(t, calls.Load())
	tr.scheduleCompaction(id)
	select {
	case body := <-started:
		require.Contains(t, gjson.GetBytes(body, "messages.0.content").String(), "bilingual glossary")
		require.Contains(t, gjson.GetBytes(body, "messages.2.content").String(), "<translation>译文</translation>")
		require.NotContains(t, string(body), "message-99")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	again, _, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	close(release)
	waitTranslationCompaction(t, tr, id)
	previous, err := tr.translationSummary(ctx, id, 4096)
	require.NoError(t, err)
	require.NotEmpty(t, previous.ThroughID)
	require.EqualValues(t, 1, calls.Load())
	sess, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Empty(t, sess.SummaryMessageID)
	require.InDelta(t, 0.015, sess.Cost, 1e-8)
	tr.jobs = &translationJobs{}
	compacted, _, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Equal(t, fantasy.NewUserMessage("<context>\nterm &amp; 术语\n</context>"), compacted[0])
	require.Less(t, len(compacted), len(first))
	require.Equal(t, first[len(first)-len(compacted)+1:], compacted[1:])
	tight, _, err := tr.loadHistory(ctx, req, 4096, 3900)
	require.NoError(t, err)
	require.NotEmpty(t, tight)
	require.LessOrEqual(t, estimateMessageTokens(tight), int64(196))
	require.Equal(t, first[len(first)-len(tight):], tight)
	add("next")
	next, _, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Len(t, next, len(compacted)+2)
	require.Equal(t, compacted, next[:len(compacted)])
	anchor := previous.ThroughID
	delayed := req
	delayed.before = anchor
	prior, _, err := tr.loadHistory(ctx, delayed, 4096, 0)
	require.NoError(t, err)
	require.NotContains(t, prior, compacted[0])
	_, err = c.messages.DeleteFrom(ctx, id, anchor)
	require.NoError(t, err)
	remaining, _, err := tr.loadHistory(ctx, req, 4096, 0)
	require.NoError(t, err)
	require.Equal(t, prior, remaining)
}

func storeTranslationReply(t *testing.T, c *coordinator, id, source, target string) message.Message {
	t.Helper()
	msg, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{
		Role: message.Assistant, Translation: target, Parts: []message.ContentPart{message.TextContent{Text: source}},
	})
	require.NoError(t, err)
	return msg
}

func serveTranslationCompaction(t *testing.T, c *coordinator, window int64, respond func(string) string) {
	t.Helper()
	setTranslationWindow(t, c, window)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		var tokens int64
		var texts []string
		for _, msg := range gjson.GetBytes(body, "messages").Array() {
			text := msg.Get("content").String()
			texts = append(texts, text)
			tokens += approxTokenCount(msg.Get("role").String()) + approxTokenCount(text)
		}
		assert.LessOrEqual(t, tokens, window)
		writeTitleCompletion(w, respond(strings.Join(texts, "\n")), 1, 1)
	}))
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
}

func TestTranslationCompactionCatchesUpFromOverflow(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	const window = 2048
	var calls csync.Slice[string]
	serveTranslationCompaction(t, c, window, func(prompt string) string {
		calls.Append(prompt)
		return "<summary>remember terms</summary>"
	})
	for i := range 120 {
		storeTranslationReply(t, c, id, fmt.Sprintf("source-%03d", i), "译文")
	}
	tr, _ := c.newTranslator()
	req := translationRequest{sessionID: id}
	call, err := tr.prepareTranslation(t.Context(), req, "now", false)
	require.NoError(t, err)
	require.LessOrEqual(t, call.promptTokens(), int64(window))
	require.NotContains(t, fmt.Sprint(call.history), "source-000")
	waitTranslationCompaction(t, tr, id)
	prompts := calls.Copy()
	require.Greater(t, len(prompts), 1)
	require.Contains(t, prompts[0], "source-000")
	for _, prompt := range prompts[1:] {
		require.Contains(t, prompt, "<context>\nremember terms\n</context>")
	}
	history, estimate, err := tr.loadHistory(t.Context(), req, window, 0)
	require.NoError(t, err)
	require.False(t, estimate.overflow)
	require.Equal(t, estimateMessageTokens(history), estimate.tokens)
	require.Contains(t, fmt.Sprint(history), "source-119")
	all := strings.Join(prompts, "") + fmt.Sprint(history)
	for i := range 120 {
		require.Equal(t, 1, strings.Count(all, fmt.Sprintf("source-%03d", i)))
	}
}

func TestTranslationCompactionFiltersOtherLanguages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	const window = 1024
	var prompts csync.Slice[string]
	serveTranslationCompaction(t, c, window, func(prompt string) string {
		prompts.Append(prompt)
		return "<summary>current glossary</summary>"
	})
	old := storeTranslationReply(t, c, id, "previous answer", "旧答案")
	original, _ := c.newTranslator()
	previous, err := original.translationSummary(ctx, id, window)
	require.NoError(t, err)
	saved, err := c.messages.AdvanceTranslationSummary(ctx, previous, old.ID, "previous glossary", 1)
	require.NoError(t, err)
	require.True(t, saved)
	c.cfg.Config().Options.Translation.CommunicationLanguage = "French"
	tr, _ := c.newTranslator()
	for i := range 40 {
		msg := storeTranslationReply(t, c, id, fmt.Sprintf("current-%02d", i), "")
		require.NoError(t, c.messages.SetTranslation(message.WithTranslationLanguages(ctx, tr.languages()), msg.ID, "nouveau"))
	}
	tr.scheduleCompaction(id)
	waitTranslationCompaction(t, tr, id)
	summary, err := tr.translationSummary(ctx, id, window)
	require.NoError(t, err)
	require.Equal(t, "current glossary", summary.Text)
	all := strings.Join(prompts.Copy(), "\n")
	require.Contains(t, all, "current-00")
	require.Contains(t, all, `target="French"`)
	require.NotContains(t, all, "previous")
	require.NotContains(t, all, "旧答案")
}

func TestTranslationCompactionWaitsForPendingWrite(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	const window = 1024
	setTranslationWindow(t, c, window)
	tr, _ := c.newTranslator()
	call, err := tr.modelFor(t.Context(), id, tr.policy)
	require.NoError(t, err)
	first := storeTranslationReply(t, c, id, strings.Repeat("x", 3000), "translated")
	pending := storeTranslationReply(t, c, id, "pending", "")

	synctest.Test(t, func(t *testing.T) {
		tr.lifetime = t.Context()
		ctx := message.WithTranslationLanguages(t.Context(), tr.languages())
		release := make(chan struct{})
		tr.jobs.enqueue(ctx, id, pending.ID, func(ctx context.Context) string {
			<-release
			assert.NoError(t, c.messages.SetTranslation(ctx, pending.ID, "completed"))
			tr.scheduleCompaction(id)
			return "completed"
		})
		done := tr.jobs.firstPending(id).done

		// NOTE: An early response arrives after the revision has changed.
		var scans, requests int
		model := newMockLanguageModel(t)
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
			requests++
			<-done
			return streamOf([]string{"<summary>glossary</summary>"}, fantasy.FinishReasonStop), nil
		}).AnyTimes()
		call.model.Model = model
		call.modelProvider = func() fantasy.LanguageModel { return model }
		tr.modelFor = func(context.Context, string, config.TranslationPolicy) (translationCall, error) {
			scans++
			return call, nil
		}
		tr.scheduleCompaction(id)
		synctest.Wait()
		assert.Zero(t, scans)
		close(release)
		synctest.Wait()
		require.Equal(t, 1, requests)
		require.Equal(t, 2, scans, "one batch and one check for more work")
	})
	summary, err := tr.translationSummary(t.Context(), id, window)
	require.NoError(t, err)
	require.Equal(t, first.ID, summary.ThroughID)
	require.Equal(t, "glossary", summary.Text)
}

func TestTranslationCompactionDoesNotSkipPendingReply(t *testing.T) {
	t.Parallel()
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("success=%t", success), func(t *testing.T) {
			t.Parallel()
			c, id := translationCoordinator(t)
			const window = 1024
			var calls csync.Slice[string]
			serveTranslationCompaction(t, c, window, func(prompt string) string {
				calls.Append(prompt)
				return "<summary>glossary</summary>"
			})
			pending := storeTranslationReply(t, c, id, "pending-source", "")
			release := make(chan struct{})
			tr, _ := c.newTranslator()
			ctx := message.WithTranslationLanguages(t.Context(), tr.languages())
			c.translations.enqueue(ctx, id, pending.ID, func(ctx context.Context) string {
				select {
				case <-release:
				case <-ctx.Done():
					return ""
				}
				if !success {
					return ""
				}
				assert.NoError(t, c.messages.SetTranslation(ctx, pending.ID, "late-translation"))
				return "late-translation"
			})
			for i := range 36 {
				storeTranslationReply(t, c, id, fmt.Sprintf("later-%02d", i), "译文")
			}
			tr.scheduleCompaction(id)
			history, _, err := tr.loadHistory(t.Context(), translationRequest{sessionID: id}, window, 0)
			require.NoError(t, err)
			require.Contains(t, fmt.Sprint(history), "later-35")
			require.NotContains(t, fmt.Sprint(history), "pending-source")
			close(release)
			waitTranslationCompaction(t, tr, id)
			prompts := calls.Copy()
			require.NotEmpty(t, prompts)
			require.Contains(t, prompts[0], "later-00")
			require.Equal(t, success, strings.Contains(prompts[0], "pending-source"))
			require.Equal(t, success, strings.Contains(prompts[0], "late-translation"))
		})
	}
}

func TestTranslationCompactionLargeNewestPair(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	const window = 1024
	var calls csync.Slice[string]
	serveTranslationCompaction(t, c, window, func(prompt string) string {
		calls.Append(prompt)
		return "<summary>large pair glossary</summary>"
	})
	storeTranslationReply(t, c, id, "brief", "简短")
	large := storeTranslationReply(t, c, id, "first-"+strings.Repeat("文", 2000)+"-last", "译文")
	tr, _ := c.newTranslator()
	tr.scheduleCompaction(id)
	waitTranslationCompaction(t, tr, id)
	previous, err := tr.translationSummary(t.Context(), id, window)
	require.NoError(t, err)
	require.Equal(t, large.ID, previous.ThroughID)
	prompts := calls.Copy()
	require.GreaterOrEqual(t, len(prompts), 3)
	require.Contains(t, prompts[0], "brief")
	require.Contains(t, prompts[1], "first-")
	require.Contains(t, prompts[len(prompts)-1], "-last")
}

func TestTranslationCompactionFailureRetriesSamePrefix(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	const window = 1024
	var calls atomic.Int32
	serveTranslationCompaction(t, c, window, func(prompt string) string {
		assert.Contains(t, prompt, "first-")
		switch calls.Add(1) {
		case 1:
			return "no summary"
		case 2:
			return "<summary>" + strings.Repeat("x", 1024) + "</summary>"
		default:
			return "<summary>accepted</summary>"
		}
	})
	first := storeTranslationReply(t, c, id, "first-"+strings.Repeat("x", 3000), "译文")
	tr, _ := c.newTranslator()
	for _, want := range []string{"", "", first.ID} {
		tr.scheduleCompaction(id)
		waitTranslationCompaction(t, tr, id)
		previous, err := tr.translationSummary(t.Context(), id, window)
		require.NoError(t, err)
		require.Equal(t, want, previous.ThroughID)
	}
	require.EqualValues(t, 3, calls.Load())
}

func TestTranslationCompactionSkipsSmallStoredWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	server := commitCompletionServer(t, "<translation>translated</translation>", nil)
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
	tr, _ := c.newTranslator()
	sa := c.rootExecutor.(*sessionAgent)
	for range 3 {
		call := SessionAgentCall{SessionID: id, Prompt: "question", typed: true}
		user, err := sa.createUserMessage(ctx, call)
		require.NoError(t, err)
		sa.translateStoredInput(ctx, &call, &user)
		require.Equal(t, "translated", user.Content().Text)
		reply := storeTranslationReply(t, c, id, "answer", "")
		c.translateReply(reply)
		require.NoError(t, c.WaitForTranslations(ctx, id))
		stored, err := c.messages.Get(ctx, reply.ID)
		require.NoError(t, err)
		require.Equal(t, "translated", stored.Translation)
	}
	waitTranslationCompaction(t, tr, id)
	// NOTE: Even a worker that never calls the model allocates this map.
	require.Nil(t, tr.jobs.compactions)
}

func TestTranslationCompactionThreshold(t *testing.T) {
	t.Parallel()
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%t", resumed), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c, id := translationCoordinator(t)
			const window = 2048
			serveTranslationCompaction(t, c, window, func(prompt string) string {
				if strings.Contains(prompt, "bilingual glossary") {
					return "<summary>glossary</summary>"
				}
				return "<translation>" + strings.Repeat("y", 400) + "</translation>"
			})
			tr, _ := c.newTranslator()
			model, err := tr.modelFor(ctx, id, tr.policy)
			require.NoError(t, err)
			threshold := model.compactionThreshold()
			size := threshold - 100
			if resumed {
				size = threshold
			}
			first := storeTranslationReply(t, c, id, strings.Repeat("x", int(size)*4), "译文")
			req := translationRequest{sessionID: id}
			call, err := tr.prepareTranslation(ctx, req, "small", false)
			require.NoError(t, err)
			require.Len(t, call.history, 2)
			require.Equal(t, resumed, estimateMessageTokens(call.history) >= threshold)
			if !resumed {
				c.translateReply(storeTranslationReply(t, c, id, "small", ""))
				require.NoError(t, c.WaitForTranslations(ctx, id))
			}
			waitTranslationCompaction(t, tr, id)
			summary, err := tr.translationSummary(ctx, id, window)
			require.NoError(t, err)
			require.Equal(t, first.ID, summary.ThroughID)
		})
	}
}

func TestTranslationCompactionRechecksIncompleteEstimates(t *testing.T) {
	t.Parallel()
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed=%t", delayed), func(t *testing.T) {
			t.Parallel()
			c, id := translationCoordinator(t)
			tr, _ := c.newTranslator()
			ctx := message.WithTranslationLanguages(t.Context(), tr.languages())
			const window = 1024
			var reply message.Message
			if delayed {
				reply = storeTranslationReply(t, c, id, "pending", "")
			}
			first := storeTranslationReply(t, c, id, strings.Repeat("x", 3000), "original")
			if !delayed {
				previous, err := tr.translationSummary(ctx, id, window)
				require.NoError(t, err)
				saved, err := c.messages.AdvanceTranslationSummary(ctx, previous, first.ID, "prior glossary", 1)
				require.NoError(t, err)
				require.True(t, saved)
				reply = storeTranslationReply(t, c, id, "pending", "")
			}
			var prompts csync.Slice[string]
			serveTranslationCompaction(t, c, window, func(prompt string) string {
				if strings.Contains(prompt, "bilingual glossary") {
					prompts.Append(prompt)
					return "<summary>new glossary</summary>"
				}
				if !delayed {
					assert.Contains(t, prompt, "prior glossary")
					assert.NoError(t, c.messages.SetTranslation(ctx, first.ID, "correction"))
				}
				return "<translation>completed</translation>"
			})
			c.translateReply(reply)
			require.NoError(t, c.WaitForTranslations(ctx, id))
			waitTranslationCompaction(t, tr, id)
			summary, err := tr.translationSummary(ctx, id, window)
			require.NoError(t, err)
			require.Equal(t, first.ID, summary.ThroughID)
			all := strings.Join(prompts.Copy(), "\n")
			if delayed {
				require.Contains(t, all, "completed")
			} else {
				require.Contains(t, all, "correction")
			}
		})
	}
}

func TestTranslationCompactionAfterStoredWrites(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"prompt", "reply", "inherited reply"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c, id := translationCoordinator(t)
			const window = 2048
			serveTranslationCompaction(t, c, window, func(prompt string) string {
				if strings.Contains(prompt, "bilingual glossary") {
					assert.Contains(t, prompt, "stored-translation")
					return "<summary>after write</summary>"
				}
				return "<translation>stored-translation</translation>"
			})
			text := strings.Repeat("x", 6000)
			var msg message.Message
			switch kind {
			case "prompt":
				sa := c.rootExecutor.(*sessionAgent)
				call := SessionAgentCall{SessionID: id, Prompt: text, typed: true}
				user, err := sa.createUserMessage(ctx, call)
				require.NoError(t, err)
				sa.translateStoredInput(ctx, &call, &user)
				msg = user
			case "reply":
				msg = storeTranslationReply(t, c, id, text, "")
				c.translateReply(msg)
			case "inherited reply":
				child, err := c.sessions.CreateTaskSession(ctx, "branch", id, "fork")
				require.NoError(t, err)
				id = child.ID
				msg = storeTranslationReply(t, c, id, text, "")
				tr, _ := c.newTranslator()
				source := &replyTranslation{messageID: "parent", languages: tr.languages(), done: make(chan struct{}), text: "stored-translation"}
				c.inheritTranslations(id, map[string]string{"parent": msg.ID}, []*replyTranslation{source})
				close(source.done)
			}
			require.NoError(t, c.WaitForTranslations(ctx, id))
			tr, _ := c.newTranslator()
			waitTranslationCompaction(t, tr, id)
			previous, err := tr.translationSummary(ctx, id, window)
			require.NoError(t, err)
			require.Equal(t, msg.ID, previous.ThroughID)
			require.Equal(t, "after write", previous.Text)
		})
	}
}

func TestTranslationCompactionInvalidatesAfterLateReply(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	late := storeTranslationReply(t, c, id, "delayed reply", "")
	followUp := storeTranslationReply(t, c, id, "follow-up", "后来")
	previous, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	// NOTE: A separate compactor cannot see our queue.
	saved, err := c.messages.AdvanceTranslationSummary(ctx, previous, followUp.ID, "missing the reply", 1)
	require.NoError(t, err)
	require.True(t, saved)
	require.NoError(t, c.messages.SetTranslation(message.WithTranslationLanguages(ctx, tr.languages()), late.ID, "回答"))
	tr.jobs = &translationJobs{}
	history, _, err := tr.loadHistory(ctx, translationRequest{sessionID: id}, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Len(t, history, 4)
	require.Contains(t, fmt.Sprint(history[0]), "delayed reply")
	require.Contains(t, fmt.Sprint(history[1]), "回答")
	require.Contains(t, fmt.Sprint(history[2]), "follow-up")

	// NOTE: Correcting the languages alone can change the prefix.
	previous, err = tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	saved, err = c.messages.AdvanceTranslationSummary(ctx, previous, followUp.ID, "both replies", 2)
	require.NoError(t, err)
	require.True(t, saved)
	other := message.TranslationLanguages{Working: "German", Communication: "Chinese"}
	require.NoError(t, c.messages.SetTranslation(message.WithTranslationLanguages(ctx, other), late.ID, "回答"))
	summary, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	require.Empty(t, summary.ThroughID)
}

func TestTranslationHistoryDeletesCoveredReply(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	first := storeTranslationReply(t, c, id, "deleted reply", "删除")
	last := storeTranslationReply(t, c, id, "surviving reply", "保留")
	previous, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	saved, err := c.messages.AdvanceTranslationSummary(ctx, previous, last.ID, "glossary with deleted reply", 2)
	require.NoError(t, err)
	require.True(t, saved)

	require.NoError(t, c.messages.Delete(ctx, first.ID))
	history, estimate, err := tr.loadHistory(ctx, translationRequest{sessionID: id}, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Empty(t, estimate.previous.ThroughID)
	require.Empty(t, estimate.previous.Text)
	want := tr.replayTurn(translationPair{toCommunicationLanguage, "surviving reply", "保留"})
	require.Equal(t, want[:], history)
}

func TestTranslationCompactionDeletesUncoveredReply(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	first := storeTranslationReply(t, c, id, "first", "首条")
	middle := storeTranslationReply(t, c, id, "middle", "中间")
	last := storeTranslationReply(t, c, id, "last", "末条")
	initial, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	saved, err := c.messages.AdvanceTranslationSummary(ctx, initial, first.ID, "first glossary", 1)
	require.NoError(t, err)
	require.True(t, saved)
	previous, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)

	require.NoError(t, c.messages.Delete(ctx, middle.ID))
	current, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	require.Equal(t, first.ID, current.ThroughID)
	require.Equal(t, "first glossary", current.Text)
	// NOTE: Use the surviving count so only the revision can reject it.
	saved, err = c.messages.AdvanceTranslationSummary(ctx, previous, last.ID, "stale", 1)
	require.NoError(t, err)
	require.False(t, saved)
	saved, err = c.messages.AdvanceTranslationSummary(ctx, current, last.ID, "updated", 1)
	require.NoError(t, err)
	require.True(t, saved)
}

func TestTranslationCompactionRejectsChangedPrefix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	ctx = message.WithTranslationLanguages(ctx, tr.languages())
	late := storeTranslationReply(t, c, id, "late", "")
	last := storeTranslationReply(t, c, id, "last", "译文")
	previous, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	require.NoError(t, c.messages.SetTranslation(ctx, late.ID, "完成"))
	saved, err := c.messages.AdvanceTranslationSummary(ctx, previous, last.ID, "stale", 1)
	require.NoError(t, err)
	require.False(t, saved)
	previous, err = tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	saved, err = c.messages.AdvanceTranslationSummary(ctx, previous, last.ID, "current", 2)
	require.NoError(t, err)
	require.True(t, saved)
	saved, err = c.messages.AdvanceTranslationSummary(ctx, previous, late.ID, "older", 1)
	require.NoError(t, err)
	require.False(t, saved)
	require.NoError(t, c.messages.SetTranslation(ctx, late.ID, "更正"))
	req := translationRequest{sessionID: id}
	history, estimate, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Len(t, history, 4)
	require.Contains(t, fmt.Sprint(history), "更正")

	// NOTE: Keep the corrected translation so only the source changes.
	late, err = c.messages.Get(ctx, late.ID)
	require.NoError(t, err)
	saved, err = c.messages.AdvanceTranslationSummary(ctx, estimate.previous, last.ID, "before source edit", 2)
	require.NoError(t, err)
	require.True(t, saved)
	late.SetContent("corrected source")
	require.NoError(t, c.messages.Update(ctx, late))
	require.NoError(t, c.messages.Flush(ctx, late.ID))
	corrected, updated, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Empty(t, updated.previous.ThroughID)
	require.Empty(t, updated.previous.Text)
	require.Len(t, corrected, len(history))
	require.Equal(t, fantasy.NewUserMessage(tr.render(toCommunicationLanguage, "corrected source")), corrected[0])
	require.Equal(t, history[1:], corrected[1:])
	saved, err = c.messages.AdvanceTranslationSummary(ctx, estimate.previous, last.ID, "old source", 2)
	require.NoError(t, err)
	require.False(t, saved)

	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("correction during model call/existing=%t", existing), func(t *testing.T) {
			t.Parallel()
			c, id := translationCoordinator(t)
			tr, _ := c.newTranslator()
			ctx := message.WithTranslationLanguages(t.Context(), tr.languages())
			const window = 1024
			if existing {
				anchor := storeTranslationReply(t, c, id, "anchor", "anchor translation")
				initial, err := tr.translationSummary(ctx, id, window)
				require.NoError(t, err)
				saved, err := c.messages.AdvanceTranslationSummary(ctx, initial, anchor.ID, "prior glossary", 1)
				require.NoError(t, err)
				require.True(t, saved)
			}
			first := storeTranslationReply(t, c, id, "first", "old target")
			for range 36 {
				storeTranslationReply(t, c, id, "later", "译文")
			}
			var calls atomic.Int32
			serveTranslationCompaction(t, c, window, func(prompt string) string {
				if calls.Add(1) == 1 {
					assert.Contains(t, prompt, "old target")
					assert.NoError(t, c.messages.SetTranslation(ctx, first.ID, "new target"))
					return "<summary>stale glossary</summary>"
				}
				assert.Contains(t, prompt, "new target")
				return "<summary>corrected glossary</summary>"
			})
			before, err := tr.translationSummary(ctx, id, window)
			require.NoError(t, err)
			advanced, err := tr.compactPrefix(ctx, id)
			require.NoError(t, err)
			require.False(t, advanced)
			after, err := tr.translationSummary(ctx, id, window)
			require.NoError(t, err)
			require.Equal(t, before.ThroughID, after.ThroughID)
			require.Equal(t, before.Text, after.Text)
			advanced, err = tr.compactPrefix(ctx, id)
			require.NoError(t, err)
			require.True(t, advanced)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestTranslationCompactionFollowsOwnerSummary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	old := storeTranslationReply(t, c, id, "old", "旧")
	previous, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	saved, err := c.messages.AdvanceTranslationSummary(ctx, previous, old.ID, "old glossary", 1)
	require.NoError(t, err)
	require.True(t, saved)
	owner, err := c.messages.Create(ctx, id, message.CreateMessageParams{
		Role: message.Assistant, IsSummaryMessage: true, Parts: []message.ContentPart{message.TextContent{Text: "owner context"}},
	})
	require.NoError(t, err)
	newer := storeTranslationReply(t, c, id, "new", "新")
	inFlight, err := tr.translationSummary(ctx, id, defaultTranslationWindow)
	require.NoError(t, err)
	require.Equal(t, old.ID, inFlight.ThroughID)
	sess, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	sess.SummaryMessageID = owner.ID
	_, err = c.sessions.Save(ctx, sess)
	require.NoError(t, err)
	saved, err = c.messages.AdvanceTranslationSummary(ctx, inFlight, newer.ID, "stale glossary", 1)
	require.NoError(t, err)
	require.False(t, saved)
	req := translationRequest{sessionID: id}
	history, estimate, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Len(t, history, 3)
	require.Equal(t, fantasy.NewUserMessage("<context>\nowner context\n</context>"), history[0])
	require.Contains(t, fmt.Sprint(history[1]), "new")

	saved, err = c.messages.AdvanceTranslationSummary(ctx, estimate.previous, newer.ID, "before owner edit", 1)
	require.NoError(t, err)
	require.True(t, saved)
	owner.SetContent("corrected owner context")
	require.NoError(t, c.messages.Update(ctx, owner))
	require.NoError(t, c.messages.Flush(ctx, owner.ID))
	corrected, updated, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Equal(t, owner.ID, updated.previous.OwnerSummaryID)
	require.Empty(t, updated.previous.ThroughID)
	require.Empty(t, updated.previous.Text)
	require.Len(t, corrected, len(history))
	require.Equal(t, fantasy.NewUserMessage("<context>\ncorrected owner context\n</context>"), corrected[0])
	require.Equal(t, history[1:], corrected[1:])
	saved, err = c.messages.AdvanceTranslationSummary(ctx, estimate.previous, newer.ID, "old owner context", 1)
	require.NoError(t, err)
	require.False(t, saved)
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
	history, _, err := tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage("<context>\nadopted\n</context>")}, history)
	req.before = old
	history, _, err = tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Empty(t, history)
	_, err = c.messages.DeleteFrom(ctx, id, current)
	require.NoError(t, err)
	req.before = current
	_, _, err = tr.loadHistory(ctx, req, defaultTranslationWindow, 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
