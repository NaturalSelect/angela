package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

func TestTranslateTextRejectsEmptyInput(t *testing.T) {
	t.Parallel()

	coord := &coordinator{}
	got, err := coord.translateText(t.Context(), translationRequest{sessionID: "session"}, " \n\t")
	require.Empty(t, got)
	require.ErrorContains(t, err, "no text to translate")
}

func TestTranslateTextFailsWhenAgentIsNotConfigured(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	coord := &coordinator{
		sessions: env.sessions,
		cfg: config.NewTestStore(&config.Config{
			Providers: csync.NewMap[string, config.ProviderConfig](),
			Options:   &config.Options{},
		}),
	}

	got, err := coord.translateText(t.Context(), translationRequest{sessionID: "session"}, "Rewrite this")
	require.Empty(t, got)
	require.ErrorContains(t, err, "failed to resolve the translate agent")
}

func TestTranslateTextUsesPromptAndReturnsTrimmedText(t *testing.T) {
	t.Parallel()

	var body []byte
	server := commitCompletionServer(t, "\n  Use simpler words.  \n", &body)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.translateText(t.Context(), translationRequest{policy: config.TranslationPolicy{WorkingLanguage: "Chinese", CommunicationLanguage: "English"}, direction: toCommunicationLanguage}, "Explain this response.")
	require.NoError(t, err)
	require.Equal(t, "Use simpler words.", got)
	require.Contains(t, string(body), "Explain this response.")
	require.Contains(t, string(body), "Target language: English (communication language)")
	require.Contains(t, string(body), "Preserve Markdown structure")
	require.Contains(t, string(body), "Copy fenced code blocks byte for byte")
	require.Contains(t, string(body), "Output only the translated text.")
}

func TestTranslateTextKeepsMarkdownResponseIntact(t *testing.T) {
	t.Parallel()

	const translated = "## Summary\n\nKeep `code` and fenced blocks unchanged.\n\n```go\nfmt.Println(\"hello\")\n```"
	server := commitCompletionServer(t, translated, nil)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.translateText(t.Context(), translationRequest{policy: config.TranslationPolicy{WorkingLanguage: "Chinese", CommunicationLanguage: "English"}, direction: toCommunicationLanguage}, "Rewrite the Markdown.")
	require.NoError(t, err)
	require.Equal(t, translated, got)
}

func TestTranslateTextRejectsEmptyModelResponse(t *testing.T) {
	t.Parallel()

	server := commitCompletionServer(t, " \n\t", nil)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.translateText(t.Context(), translationRequest{policy: config.TranslationPolicy{WorkingLanguage: "Chinese", CommunicationLanguage: "English"}, direction: toCommunicationLanguage}, "Rewrite this.")
	require.Empty(t, got)
	require.ErrorContains(t, err, "translation returned an empty message")
}

func translationCoordinator(t *testing.T) (*coordinator, string) {
	t.Helper()
	c := newModelPrefTestCoordinator(t, nil)
	c.interactive = true
	c.lifetime = t.Context()
	c.cfg.Config().Options.Translation = &config.TranslationOptions{
		Enabled: true, WorkingLanguage: "English", CommunicationLanguage: "Chinese",
	}
	coder := c.cfg.Config().Agents[config.AgentCoder]
	coder.Slot = config.SlotMain
	c.cfg.Config().Agents[config.AgentCoder] = coder
	sess, err := c.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	return c, sess.ID
}

func TestTranslationRunAndSubmit(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	provider, ok := c.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	provider.SystemPromptPrefix = "translation-test-prefix"
	c.cfg.Config().Providers.Set("mock", provider)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		body := string(data)
		for name, want := range sessionHeaders(id) {
			assert.Equal(t, want, r.Header.Get(name))
		}
		assert.Contains(t, body, "translation-test-prefix")
		last := gjson.GetBytes(data, "messages|@reverse|0.content").String()
		switch {
		case strings.Contains(last, "Target language: English (working language)"):
			assert.Contains(t, body, "small-model")
			assert.Contains(t, last, "Source language: Chinese")
			assert.Contains(t, last, "解释一下")
			messages, err := c.messages.List(r.Context(), id)
			assert.NoError(t, err)
			if assert.NotEmpty(t, messages) {
				last := messages[len(messages)-1]
				assert.Equal(t, "解释一下", last.Content().Text)
				assert.Empty(t, last.Translation)
			}
			writeTitleCompletion(w, "Explain it", 1, 1)
		case strings.Contains(last, "Target language: Chinese (communication language)"):
			assert.Contains(t, body, "small-model")
			assert.Contains(t, last, "Source language: English")
			assert.Contains(t, last, "The answer")
			writeTitleCompletion(w, "答案", 1, 1)
		default:
			assert.Contains(t, body, "large-model")
			assert.Contains(t, body, "Explain it")
			assert.NotContains(t, body, "解释一下")
			assert.NotContains(t, body, "答案")
			writeTitleCompletion(w, "The answer", 1, 1)
		}
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: "解释一下"})
	require.NoError(t, err)
	require.Equal(t, "The answer", res.Response.Content.Text())
	require.NoError(t, c.WaitForTranslations(ctx, id))
	result := <-c.Submit(ctx, c.BeginAccepted(ctx, id), id, "解释一下")
	require.NoError(t, result.Err)
	require.Equal(t, "The answer", result.Text)
	require.NoError(t, c.WaitForTranslations(ctx, id))

	messages, err := c.messages.List(ctx, id)
	require.NoError(t, err)
	var prompts, replies int
	for _, msg := range messages {
		if msg.IsReminder() {
			continue
		}
		switch msg.Role {
		case message.User:
			prompts++
			require.Equal(t, "Explain it", msg.Content().Text)
			require.Equal(t, "解释一下", msg.TypedText())
		case message.Assistant:
			replies++
			require.Equal(t, "The answer", msg.Content().Text)
			require.Equal(t, "答案", msg.DisplayText(true))
		}
	}
	require.Equal(t, 2, prompts)
	require.Equal(t, 2, replies)
}

func TestTranslationFoldedInputsOnlyTranslateTypedText(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	var translated []string
	sa.translateInput = func(ctx context.Context, user message.Message) (string, error) {
		text := user.Content().Text
		translated = append(translated, text)
		return "translated " + text, nil
	}
	att := message.Attachment{FilePath: "notes.txt", MimeType: "text/plain", Content: []byte("raw notes")}
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "follow-up", typed: true, Attachments: []message.Attachment{att}})
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "internal"})
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, typed: true, Attachments: []message.Attachment{att}})
	model := newMockLanguageModel(t)
	var sent []string
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		sent = userTexts(call.Prompt)
		return streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil
	})
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: largeWindowAgent(model), Prompt: "first", typed: true})
	require.NoError(t, err)
	require.Equal(t, []string{"first", "follow-up"}, translated)
	require.Contains(t, sent, "translated first")
	require.Contains(t, sent, message.PromptWithTextAttachments("translated follow-up", []message.Attachment{att}))
	require.Contains(t, sent, "internal")
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var replay []string
	for _, msg := range msgs {
		replay = append(replay, userTexts(msg.ToAIMessage())...)
	}
	require.Equal(t, sent, replay)
}

func TestTranslationFailureKeepsOriginalText(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	server := commitCompletionServer(t, " ", nil)
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	events := broker.Subscribe(t.Context())
	c.notify = broker
	c.rootExecutor = c.buildAgent(config.AgentCoder, false)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		require.Contains(t, userTexts(call.Prompt), "original")
		return streamOf([]string{"reply"}, fantasy.FinishReasonStop), nil
	})
	_, err := c.rootExecutor.Run(t.Context(), SessionAgentCall{SessionID: id, Agent: largeWindowAgent(model), Prompt: "original", typed: true})
	require.NoError(t, err)
	require.NoError(t, c.WaitForTranslations(t.Context(), id))
	for range 2 {
		n := recvNotification(t, events)
		if n.Type == notify.TypeAgentFinished {
			n = recvNotification(t, events)
		}
		require.Equal(t, notify.TypeTranslationFailed, n.Type)
		require.Equal(t, id, n.SessionID)
		require.NotEmpty(t, n.Message)
	}
	msgs, err := c.messages.List(t.Context(), id)
	require.NoError(t, err)
	require.Empty(t, msgs[len(msgs)-2].Translation)
	require.Empty(t, msgs[len(msgs)-1].Translation)
	require.Equal(t, "original", msgs[len(msgs)-2].Content().Text)
	require.Equal(t, "reply", msgs[len(msgs)-1].Content().Text)
}

func TestTranslationAvailableInsideTool(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	server := commitCompletionServer(t, "翻译", nil)
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOfTextThenToolCall("working", "step"), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)
	agent := largeWindowAgent(model)
	agent.FormalTools = []fantasy.AgentTool{tools.NewTool("step", "check", func(ctx context.Context, _ struct{}, _ fantasy.ToolCall) tools.Result {
		assert.NoError(t, c.WaitForTranslations(ctx, id))
		msg, err := c.messages.Get(ctx, tools.GetMessageFromContext(ctx))
		assert.NoError(t, err)
		assert.Equal(t, "翻译", msg.Translation)
		assert.False(t, msg.IsFinished())
		return tools.Ok("ok")
	})}
	agent.ActualTools = agent.FormalTools
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := c.rootExecutor.Run(ctx, SessionAgentCall{SessionID: id, Agent: agent, Prompt: "go"})
	require.NoError(t, err)
	require.NoError(t, c.WaitForTranslations(ctx, id))
}

func TestTranslationSideQuestionNotStored(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		c, id := translationCoordinator(t)
		_, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "background"}}})
		require.NoError(t, err)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
			var reply string
			switch {
			case strings.Contains(last, "Target language: English"):
				assert.Contains(t, last, "问题")
				reply = "Question"
			case strings.Contains(last, "Target language: Chinese"):
				assert.Contains(t, last, "Answer")
				reply = "回答"
			default:
				if fail {
					assert.Contains(t, last, "问题")
				} else {
					assert.Contains(t, last, "Question")
				}
				writeTitleCompletion(w, "Answer", 1, 1)
				return
			}
			if fail {
				reply = " "
			}
			writeTitleCompletion(w, reply, 1, 1)
		}))
		setMockProviderBaseURL(t, c, server.URL)
		exchange, err := c.AskSideQuestion(t.Context(), id, "问题")
		server.Close()
		require.NoError(t, err)
		require.Equal(t, "问题", exchange.Question.Shown(true))
		require.Equal(t, "Answer", exchange.Answer.Working)
		if fail {
			require.Equal(t, "问题", exchange.Question.Working)
			require.Equal(t, "Answer", exchange.Answer.Shown(true))
		} else {
			require.Equal(t, "Question", exchange.Question.Working)
			require.Equal(t, "回答", exchange.Answer.Shown(true))
		}
		msgs, err := c.messages.List(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
	}
}

func TestTranslationCancelledInputDoesNotWarn(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	events := broker.Subscribe(t.Context())
	sa.notify = broker
	sa.translateInput = func(context.Context, message.Message) (string, error) {
		cancel()
		return "", context.Canceled
	}
	sess, err := env.sessions.Create(ctx, "session")
	require.NoError(t, err)
	call := SessionAgentCall{SessionID: sess.ID, Prompt: "original", typed: true}
	user, err := sa.createUserMessage(ctx, call)
	require.NoError(t, err)
	sa.translateStoredInput(ctx, &call, &user)
	require.Equal(t, "original", call.Prompt)
	require.Empty(t, user.Translation)
	require.Empty(t, events)
}

func TestTranslationRejectsTruncatedText(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	got, err := c.translateText(t.Context(), translationRequest{sessionID: id, policy: c.cfg.TranslationPolicy()}, "prompt")
	require.Empty(t, got)
	require.ErrorContains(t, err, "truncated")
}

func TestTranslationBillsRejectedResponse(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	priceMockModels(t, c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeTitleCompletion(w, " ", 10, 5) }))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	_, err := c.translateText(t.Context(), translationRequest{sessionID: id, policy: c.cfg.TranslationPolicy()}, "input")
	require.ErrorContains(t, err, "empty message")
	c.chargeTranslation(t.Context(), id, Model{FlatRate: true}, fantasy.Usage{}, new(1.0))
	c.chargeTranslation(t.Context(), id, Model{}, fantasy.Usage{}, new(0.1))
	sess, err := c.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	require.InDelta(t, 0.115, sess.Cost, 1e-8)
	require.Zero(t, sess.PromptTokens)
	require.Zero(t, sess.CompletionTokens)
}

func TestTranslationFailureAfterUndoIsSilent(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	broker := pubsub.NewBroker[notify.Notification]()
	defer broker.Shutdown()
	events := broker.Subscribe(ctx)
	c.notify = broker
	reply, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "answer"}}})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, c.messages.Delete(r.Context(), reply.ID))
		writeTitleCompletion(w, " ", 1, 1)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	c.translateReply(reply)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	require.Empty(t, events)
}

func TestTranslationReplyQueueOutlivesTurn(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var translated []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		reply := "second"
		if strings.Contains(gjson.GetBytes(data, "messages|@reverse|0.content").String(), "first step") {
			reply = "first"
		}
		translated = append(translated, reply)
		writeTitleCompletion(w, reply, 1, 1)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	gate := make(chan struct{})
	c.translations.enqueue(id, func() { <-gate })
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOfTextThenToolCall("first step", "step"), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"second", " step"}, fantasy.FinishReasonStop), nil),
	)
	agent := largeWindowAgent(model)
	agent.FormalTools = []fantasy.AgentTool{tools.NewTool("step", "do work", func(context.Context, struct{}, fantasy.ToolCall) tools.Result {
		return tools.Ok("ok")
	})}
	agent.ActualTools = agent.FormalTools
	ctx, cancel := context.WithCancel(t.Context())
	_, err := c.rootExecutor.Run(ctx, SessionAgentCall{SessionID: id, Agent: agent, Prompt: "go"})
	cancel()
	close(gate)
	require.NoError(t, err)
	require.NoError(t, c.WaitForTranslations(t.Context(), id))
	server.Close()
	require.Equal(t, []string{"first", "second"}, translated)
	msgs, err := c.messages.List(t.Context(), id)
	require.NoError(t, err)
	var replies []message.Message
	for _, m := range msgs {
		if m.Role == message.Assistant {
			replies = append(replies, m)
		}
	}
	require.Len(t, replies, 2)
	require.Equal(t, "first", replies[0].Translation)
	require.Equal(t, "first step", replies[0].Content().Text)
	require.Len(t, replies[0].ToolCalls(), 1)
	require.Equal(t, message.FinishReasonToolUse, replies[0].FinishReason())
	require.Equal(t, "second", replies[1].Translation)
	require.Equal(t, "second step", replies[1].Content().Text)
	require.Equal(t, message.FinishReasonEndTurn, replies[1].FinishReason())
}
