package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
)

func TestTranslateTextRejectsEmptyInput(t *testing.T) {
	t.Parallel()

	tr := translator{}
	got, err := tr.translateText(t.Context(), translationRequest{sessionID: "session"}, " \n\t")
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

	tr, _ := coord.newTranslator()
	got, err := tr.translateText(t.Context(), translationRequest{sessionID: "session"}, "Rewrite this")
	require.Empty(t, got)
	require.ErrorContains(t, err, "failed to resolve the translate agent")
}

func testTranslator(t *testing.T, url string) translator {
	t.Helper()
	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, url)
	coord.cfg.Config().Options.Translation = &config.TranslationOptions{
		Enabled: true, WorkingLanguage: "Chinese", CommunicationLanguage: "English",
	}
	tr, enabled := coord.newTranslator()
	require.True(t, enabled)
	return tr
}

func writeTranslationCompletion(w http.ResponseWriter, text string) {
	writeTitleCompletion(w, "<translation>"+text+"</translation>", 1, 1)
}

func TestTranslateTextStripsMetadataOutsideTranslation(t *testing.T) {
	t.Parallel()

	var body []byte
	server := commitCompletionServer(t, "Speaker: assistant\nSource language: Chinese\nTarget language: English\n\n<translation>\n  Use simpler words.  \n</translation>\nDone.", &body)
	defer server.Close()

	tr := testTranslator(t, server.URL)
	got, err := tr.translateText(t.Context(), translationRequest{direction: toCommunicationLanguage}, "Explain this response.")
	require.NoError(t, err)
	require.Equal(t, "Use simpler words.", got)
	request := gjson.GetBytes(body, "messages|@reverse|0.content").String()
	require.Contains(t, request, `<request speaker="assistant" source="Chinese" target="English">`)
	require.Contains(t, request, "Explain this response.")
	require.NotContains(t, request, "Speaker:")
	system := gjson.GetBytes(body, "messages.0.content").String()
	requireMarkdownInstructions(t, system)
	require.Contains(t, system, "exactly one <translation>...</translation> block")
}

func requireMarkdownInstructions(t *testing.T, system string) {
	t.Helper()
	require.Contains(t, system, "Preserve Markdown structure")
	require.Contains(t, system, "inline code, link destinations, and image URLs unchanged")
	require.Contains(t, system, "Copy fenced code blocks byte for byte")
}

func TestTranslateTextKeepsMarkdownResponseIntact(t *testing.T) {
	t.Parallel()

	const translated = "## Summary\n\nKeep `code` and fenced blocks unchanged.\n\n```go\nfmt.Println(\"</translation> & <input>\")\n```"
	server := commitCompletionServer(t, "<translation>"+translated+"</translation>", nil)
	defer server.Close()

	tr := testTranslator(t, server.URL)
	got, err := tr.translateText(t.Context(), translationRequest{direction: toCommunicationLanguage}, translated)
	require.NoError(t, err)
	require.Equal(t, translated, got)
}

func TestTranslateTextRequiresOuterTagsAroundLiteralTags(t *testing.T) {
	t.Parallel()
	for _, sample := range []string{
		"```xml\n</translation>\n```\nAfter the example.",
		"Use `<translation>` and `</translation>` here.",
		"Ends with </translation>",
	} {
		for _, complete := range []bool{false, true} {
			response := "<translation>" + sample
			if complete {
				response += "</translation>"
			}
			server := commitCompletionServer(t, response, nil)
			tr := testTranslator(t, server.URL)
			got, err := tr.translateText(t.Context(), translationRequest{}, sample)
			server.Close()
			if complete {
				require.NoError(t, err)
				require.Equal(t, sample, got)
			} else {
				require.Error(t, err)
				require.Empty(t, got)
			}
		}
	}
}

func TestTranslateTextRejectsInvalidTranslationBlocks(t *testing.T) {
	t.Parallel()

	for _, response := range []string{
		" \n\t",
		"Speaker: assistant\nWrong turn.",
		"<translation>Incomplete",
		"<translation> \n</translation>",
		"<translation>Old turn.</translation>\n<translation>New turn.</translation>",
		"</translation><translation>New turn.</translation>",
		"<translation>Old turn.</translation><translation>",
	} {
		server := commitCompletionServer(t, response, nil)
		tr := testTranslator(t, server.URL)
		got, err := tr.translateText(t.Context(), translationRequest{direction: toCommunicationLanguage}, "Rewrite this.")
		server.Close()
		require.Empty(t, got)
		require.ErrorContains(t, err, "<translation>")
	}
}

// NOTE: Seed only completed pairs, not new translations under test.
type translationFixtures struct {
	message.Service
	languages message.TranslationLanguages
}

func (s translationFixtures) Create(ctx context.Context, id string, params message.CreateMessageParams) (message.Message, error) {
	if params.Translation != "" {
		msg := message.Message{Parts: params.Parts}
		if msg.Content().Languages == (message.TranslationLanguages{}) {
			msg = msg.Clone()
			msg.SetTranslationLanguages(s.languages)
			params.Parts = msg.Parts
		}
	}
	return s.Service.Create(ctx, id, params)
}

func translationCoordinator(t *testing.T) (*coordinator, string) {
	t.Helper()
	c := newModelPrefTestCoordinator(t, nil)
	c.interactive = true
	c.lifetime = t.Context()
	c.cfg.Config().Options.Translation = &config.TranslationOptions{
		Enabled: true, WorkingLanguage: "English", CommunicationLanguage: "Chinese",
	}
	tr, _ := c.newTranslator()
	c.messages = translationFixtures{c.messages, tr.languages()}
	coder := c.cfg.Config().Agents[config.AgentCoder]
	coder.Model = config.ModelSelection{Slot: config.SlotMain}
	c.cfg.Config().Agents[config.AgentCoder] = coder
	sess, err := c.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	return c, sess.ID
}

func TestTranslationPromptWorkspaceOnlyForCustomTemplate(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	cfg := c.cfg.Config()
	agent := cfg.Agents[config.AgentTranslate]
	p, err := agentPrompt(agent)
	require.NoError(t, err)
	_, err = p.Build(t.Context(), "", "", nil)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "context.txt")
	require.NoError(t, os.WriteFile(path, []byte("project words"), 0o600))
	agent.ContextPaths = []string{path}
	agent.Prompt = config.AgentPrompt{
		Action:  config.PromptReplace,
		Content: `{{.Extra.WorkingLanguage}}: {{range .ContextFiles}}{{.Content}}{{end}}`,
	}
	cfg.Agents[agent.ID] = agent
	call, err := c.translationModel(t.Context(), id, c.cfg.TranslationPolicy())
	require.NoError(t, err)
	require.Equal(t, "English: project words", call.system)
	tr, _ := c.newTranslator()
	call, err = tr.prepareTranslation(t.Context(), translationRequest{}, "你好", false)
	require.NoError(t, err)
	require.Contains(t, call.system, "English: project words")
	require.Contains(t, call.system, "<translation>...</translation>")

	agent.Prompt.Action = config.PromptAppend
	cfg.Agents[agent.ID] = agent
	call, err = c.translationModel(t.Context(), id, c.cfg.TranslationPolicy())
	require.NoError(t, err)
	require.Contains(t, call.system, "Translate only the <input>")
	require.True(t, strings.HasSuffix(call.system, "\n\nEnglish: project words"))
}

func TestDispatchVisibleTranslator(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	cfg := c.cfg.Config()
	agent := cfg.Agents[config.AgentTranslate]
	agent.Hidden = new(false)
	cfg.Agents[agent.ID] = agent
	c.reconcileSubagents()
	entry, ok := c.subagents.Get(agent.ID)
	require.True(t, ok)
	_, resolved, err := c.dispatchSubAgent(t.Context(), entry, 1, c.instanceFor(t.Context(), id))
	require.NoError(t, err)
	require.NotContains(t, resolved.SystemPrompt, "<no value>")
	require.Contains(t, resolved.SystemPrompt, "English")
	require.Contains(t, resolved.SystemPrompt, "Chinese")
	requireMarkdownInstructions(t, resolved.SystemPrompt)
	require.NotContains(t, resolved.SystemPrompt, "<input>")
	require.NotContains(t, resolved.SystemPrompt, "<translation>")
}

func TestTranslatorFreezesLanguagesButNotMasking(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	c.cfg.SetDataMaskingMode(config.MaskingOff)
	tr, enabled := c.newTranslator()
	require.True(t, enabled)
	req := translationRequest{sessionID: id, direction: toCommunicationLanguage}
	first, err := tr.prepareTranslation(t.Context(), req, "Hello", false)
	require.NoError(t, err)
	require.False(t, first.model.dataMasking)

	c.cfg.Config().Options.Translation.CommunicationLanguage = "French"
	c.cfg.SetDataMaskingMode(config.MaskingOn)
	second, err := tr.prepareTranslation(t.Context(), req, "Hello", false)
	require.NoError(t, err)
	require.True(t, second.model.dataMasking)
	require.Contains(t, second.request, `target="Chinese"`)
	require.Equal(t, first.request, second.request)
	next, _ := c.newTranslator()
	require.Contains(t, next.render(req.direction, "Hello"), `target="French"`)
}

func TestMergeReasonUsesApprovalLanguagePair(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var body []byte
	server := commitCompletionServer(t, "<translation>Add tests.</translation>", &body)
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)

	translator := c.proposalTranslator(id, "# Plan")
	require.NoError(t, c.cfg.SetTranslationEnabled(false))
	require.Equal(t, "Add tests.", translator.TranslateReason(t.Context(), "补充测试。"))
	require.Contains(t, gjson.GetBytes(body, "messages|@reverse|0.content").String(), `target="English"`)
	require.Contains(t, string(body), "补充测试。")
}

func TestMergeTranslationFailure(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	server := commitCompletionServer(t, " ", nil)
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	events := broker.Subscribe(t.Context())
	c.notify = broker

	translator := c.proposalTranslator(id, "# Plan")
	_, err := translator.TranslateDocument(t.Context())
	require.Error(t, err)
	require.Equal(t, "补充测试。", translator.TranslateReason(t.Context(), "补充测试。"))
	for _, kind := range []string{"Proposal", "Denial reason"} {
		n := recvNotification(t, events)
		require.Equal(t, notify.TypeTranslationFailed, n.Type)
		require.Equal(t, id, n.SessionID)
		require.Contains(t, n.Message, kind)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = translator.TranslateDocument(ctx)
	require.Error(t, err)
	require.Empty(t, events)
}

func TestTranslationCacheBreakpoints(t *testing.T) {
	t.Setenv("ANGELA_DISABLE_ANTHROPIC_CACHE", "false")
	call := translationCall{model: Model{PromptCacheTTL: anthropic.CacheTTL1h}, prefix: "provider"}
	system := fantasy.NewSystemMessage("translate")
	source := fantasy.NewUserMessage("source")
	answer := fantasy.Message{Role: fantasy.MessageRoleAssistant}
	for _, tc := range []struct {
		messages []fantasy.Message
		marked   []int
	}{
		{[]fantasy.Message{source}, []int{0}},
		{[]fantasy.Message{system, source}, []int{0, 1}},
		{[]fantasy.Message{system, source, answer, source}, []int{0, 1, 3}},
		{[]fantasy.Message{system, source, answer, source, answer, source}, []int{0, 3, 5}},
	} {
		prepared := call.prepareMessages(tc.messages)
		require.Equal(t, fantasy.NewSystemMessage(call.prefix), prepared[0])
		var marked []int
		for i, msg := range prepared[1:] {
			if len(msg.ProviderOptions) > 0 {
				require.Equal(t, getCacheControlOptions(anthropic.CacheTTL1h), msg.ProviderOptions)
				marked = append(marked, i)
			}
		}
		require.Equal(t, tc.marked, marked)
	}
}

func TestTranslationPromptCacheKey(t *testing.T) {
	t.Parallel()
	model := config.ProviderModel{Model: catwalk.Model{ID: "small-model"}}
	for _, typ := range []catwalk.Type{openai.Name, openaicompat.Name, "litellm"} {
		provider := config.ProviderConfig{Type: typ, ProviderOptions: map[string]any{"prompt_cache_key": "custom", "reasoning_effort": "high"}}
		opts := translationOptions(provider, model, "session-translate")
		if typ == openai.Name {
			parsed := opts[openai.Name].(*openai.ProviderOptions)
			require.Equal(t, new("session-translate"), parsed.PromptCacheKey)
			require.Empty(t, parsed.ReasoningEffort)
		} else {
			parsed := opts[openaicompat.Name].(*openaicompat.ProviderOptions)
			require.Equal(t, map[string]any{"prompt_cache_key": "session-translate"}, parsed.ExtraBody)
			require.Empty(t, parsed.ReasoningEffort)
		}
	}
	require.Nil(t, translationOptions(config.ProviderConfig{Type: anthropic.Name}, model, "session-translate"))
}

func TestQuestionTranslationWithAdaptiveThinking(t *testing.T) {
	t.Parallel()
	server := newFakeAnthropicServer(
		t,
		anthropicTextEvents("question", `{"translations":["为什么？","请说明"]}`),
		anthropicTextEvents("answer", `{"translations":["My reason"]}`),
		anthropicTextEvents("malformed", `{"translations":["partial"`),
	)
	c, id := translationCoordinator(t)
	cfg := c.cfg.Config()
	const model = "claude-mythos-preview"
	cfg.Providers.Set("gateway", config.ProviderConfig{
		ID: "gateway", Type: anthropic.Name, BaseURL: server.server.URL, APIKey: "test-key",
		Models: []config.ProviderModel{{Model: catwalk.Model{ID: model, DefaultMaxTokens: 512}}},
	})
	cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "gateway", Model: model}

	tr := c.questionTranslator()
	original := question.Request{
		SessionID: id,
		Questions: []question.Question{{Type: question.TypeFreeText, Text: "Why?", Description: "Explain"}},
	}
	display, ok := tr.TranslateQuestions(t.Context(), original)
	require.True(t, ok)
	require.Equal(t, "为什么？", display.Questions[0].Text)
	require.Equal(t, "请说明", display.Questions[0].Description)
	answers, ok := tr.TranslateAnswers(t.Context(), id, []question.Answer{{FillInText: "我的理由"}})
	require.True(t, ok)
	require.Equal(t, "My reason", answers[0].FillInText)
	display, ok = tr.TranslateQuestions(t.Context(), original)
	require.False(t, ok)
	require.Equal(t, original, display)

	requests := server.recorded()
	require.Len(t, requests, 3)
	for _, req := range requests {
		require.Subset(t, req.body["thinking"], map[string]any{"type": "adaptive"})
		require.NotContains(t, req.body, "tool_choice")
		require.NotContains(t, req.body, "tools")
	}
}

func TestTranslationRequestSettings(t *testing.T) {
	t.Parallel()
	for _, structured := range []bool{false, true} {
		t.Run(fmt.Sprintf("structured=%t", structured), func(t *testing.T) {
			t.Parallel()
			c, _ := translationCoordinator(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.False(t, gjson.GetBytes(body, "max_tokens").Exists())
				assert.False(t, gjson.GetBytes(body, "max_completion_tokens").Exists())
				assert.Equal(t, 0.27, gjson.GetBytes(body, "temperature").Float())
				assert.Equal(t, 0.82, gjson.GetBytes(body, "top_p").Float())
				assert.Equal(t, 0.12, gjson.GetBytes(body, "frequency_penalty").Float())
				assert.Equal(t, 0.34, gjson.GetBytes(body, "presence_penalty").Float())
				if structured {
					assert.False(t, gjson.GetBytes(body, "tool_choice").Exists())
					assert.False(t, gjson.GetBytes(body, "tools").Exists())
					writeTitleCompletion(w, `{"translations":["Hello"]}`, 1, 1)
					return
				}
				writeTranslationCompletion(w, "Hello")
			}))
			defer server.Close()
			cfg := c.cfg.Config()
			provider, ok := cfg.Providers.Get("mock")
			require.True(t, ok)
			provider.Type = openaicompat.Name
			provider.BaseURL = server.URL + "/v1"
			custom := config.ProviderModel{Model: catwalk.Model{ID: "custom"}}
			custom.Options.FrequencyPenalty = new(0.12)
			custom.Variants = map[string]config.SelectedModelOverride{
				"precise": {Temperature: new(0.6), TopP: new(0.82), PresencePenalty: new(0.34)},
			}
			provider.Models = append(provider.Models, custom)
			cfg.Providers.Set("mock", provider)
			cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "mock", Model: custom.ID, Variant: variantPick("precise")}
			agent := cfg.Agents[config.AgentTranslate]
			agent.Temperature = new(0.27)
			cfg.Agents[config.AgentTranslate] = agent
			tr, _ := c.newTranslator()
			if structured {
				got, err := tr.translateTexts(t.Context(), translationRequest{}, []string{"你好"})
				require.NoError(t, err)
				require.Equal(t, []string{"Hello"}, got)
			} else {
				got, err := tr.translateText(t.Context(), translationRequest{}, "你好")
				require.NoError(t, err)
				require.Equal(t, "Hello", got)
			}
		})
	}
}

func TestTranslationRejectsIncompleteResponses(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"content_filter", "insufficient_system_resource"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				if gjson.GetBytes(body, "stream").Bool() {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", reason)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":%q}]}`, `{"translations":["partial"]}`, reason)
			}))
			defer server.Close()
			tr := testTranslator(t, server.URL)
			text, err := tr.translateText(t.Context(), translationRequest{}, "Original prompt")
			assert.Error(t, err)
			assert.Empty(t, text)
			fields, err := tr.translateTexts(t.Context(), translationRequest{}, []string{"Original prompt"})
			assert.Error(t, err)
			assert.Empty(t, fields)
		})
	}
}

func TestTranslationRefreshesChoreProvider(t *testing.T) {
	for _, tc := range []struct {
		name                string
		expired, structured bool
	}{
		{name: "expired", expired: true},
		{name: "stream unauthorized"},
		{name: "structured unauthorized", structured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("Authorization") != "Bearer updated" {
					w.WriteHeader(http.StatusUnauthorized)
					fmt.Fprint(w, `{"error":{"message":"expired","type":"auth"}}`)
					return
				}
				if tc.structured {
					writeTitleCompletion(w, `{"translations":["Hello"]}`, 1, 1)
					return
				}
				writeTranslationCompletion(w, "Hello")
			}))
			defer server.Close()
			trusted := fmt.Sprintf(`{"providers":{"copilot":{"base_url":%q,"discover_models":false}}}`, server.URL+"/v1")
			require.NoError(t, os.WriteFile(config.GlobalPrivateConfig(), []byte(trusted), 0o600))
			c, id := translationCoordinator(t)
			expires := time.Now().Add(time.Hour).Unix()
			if tc.expired {
				expires = 1
			}
			cfg := c.cfg.Config()
			cfg.Providers.Set("copilot", config.ProviderConfig{
				ID: "copilot", Type: openaicompat.Name, BaseURL: server.URL + "/v1", APIKey: "stale",
				OAuthToken: &oauth.Token{AccessToken: "stale", ExpiresAt: expires}, ExtraHeaders: map[string]string{},
				Models: []config.ProviderModel{{Model: catwalk.Model{ID: "chore", DefaultMaxTokens: 512}}},
			})
			cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "copilot", Model: "chore"}
			// NOTE: Simulate a peer that already refreshed the disk token.
			path := filepath.Join(config.GlobalWorkspaceDir(), ".oauth.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"providers":{"copilot":{"access_token":"updated","expires_at":9999999999}}}`), 0o600))
			tr, _ := c.newTranslator()
			req := translationRequest{sessionID: id, direction: toWorkingLanguage}
			if tc.structured {
				texts, err := tr.translateTexts(t.Context(), req, []string{"你好"})
				require.NoError(t, err)
				require.Equal(t, []string{"Hello"}, texts)
			} else {
				text, err := tr.translateText(t.Context(), req, "你好")
				require.NoError(t, err)
				require.Equal(t, "Hello", text)
			}
			if tc.expired {
				require.EqualValues(t, 1, attempts.Load())
			} else {
				require.EqualValues(t, 2, attempts.Load())
			}
		})
	}
}

func TestTranslationResponsesTextAndCacheKey(t *testing.T) {
	t.Parallel()
	for _, typ := range []catwalk.Type{openai.Name, openaicompat.Name, "litellm", "ollama"} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()
			server := newFakeResponsesServer(t, responsesTextEvents("resp_1", "<translation>\nEdit the file. ", "Do not commit.\n</translation>"))
			c, id := translationCoordinator(t)
			cfg := c.cfg.Config()
			cfg.Providers.Set("gateway", config.ProviderConfig{
				ID: "gateway", Type: typ, BaseURL: server.server.URL, APIKey: "test", UseResponses: new(true),
				ProviderOptions: map[string]any{"prompt_cache_key": "custom", "reasoning_effort": "high"},
				Models:          []config.ProviderModel{{Model: catwalk.Model{ID: "alias", DefaultMaxTokens: 512}}},
			})
			cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "gateway", Model: "alias"}
			tr, _ := c.newTranslator()
			req := translationRequest{sessionID: id, direction: toWorkingLanguage}
			got, err := tr.translateText(t.Context(), req, "你好")
			require.NoError(t, err)
			require.Equal(t, "Edit the file. Do not commit.", got)
			bodies := server.recordedBodies()
			require.Len(t, bodies, 1)
			require.Contains(t, bodies[0], "input")
			require.NotContains(t, bodies[0], "reasoning")
			require.Equal(t, buildPromptCacheKey(id, config.AgentTranslate), bodies[0]["prompt_cache_key"])
		})
	}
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
		if gjson.GetBytes(data, "model").String() == "small-model" {
			assert.Equal(t, buildPromptCacheKey(id, config.AgentTranslate), gjson.GetBytes(data, "prompt_cache_key").String())
			assert.False(t, gjson.GetBytes(data, "reasoning_effort").Exists())
		}
		last := gjson.GetBytes(data, "messages|@reverse|0.content").String()
		switch {
		case strings.Contains(last, `target="English"`):
			assert.Contains(t, body, "small-model")
			assert.Contains(t, last, `source="Chinese"`)
			assert.Contains(t, last, "解释一下")
			messages, err := c.messages.List(r.Context(), id)
			assert.NoError(t, err)
			if assert.NotEmpty(t, messages) {
				last := messages[len(messages)-1]
				assert.Equal(t, "解释一下", last.Content().Text)
				assert.Empty(t, last.Translation)
			}
			writeTranslationCompletion(w, "Explain it")
		case strings.Contains(last, `target="Chinese"`):
			assert.Contains(t, body, "small-model")
			assert.Contains(t, last, `source="English"`)
			assert.Contains(t, last, "The answer")
			writeTranslationCompletion(w, "答案")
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

func serveTranslationTurns(t *testing.T, c *coordinator, record func([]string)) {
	t.Helper()
	var turn atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if gjson.GetBytes(body, "model").String() == "large-model" {
			writeTitleCompletion(w, fmt.Sprintf("answer-%d", turn.Add(1)), 1, 1)
			return
		}
		var messages []string
		for i, msg := range gjson.GetBytes(body, "messages").Array() {
			role := "user"
			if i == 0 {
				role = "system"
			} else if i%2 == 0 {
				role = "assistant"
			}
			assert.Equal(t, role, msg.Get("role").String())
			messages = append(messages, msg.Get("content").String())
		}
		record(messages)
		writeTranslationCompletion(w, fmt.Sprintf("translation-%d", len(messages)/2))
	}))
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
}

func TestGeneratedPromptSkipsTranslationAndHistory(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var requests csync.Slice[[]string]
	serveTranslationTurns(t, c, func(messages []string) { requests.Append(messages) })
	ctx := t.Context()
	_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: "generated command", Generated: true})
	require.NoError(t, err)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	calls := requests.Copy()
	require.Len(t, calls, 1)
	require.Contains(t, strings.Join(calls[0], ""), "answer-1")
	require.NotContains(t, strings.Join(calls[0], ""), "generated command")
	msgs, err := c.messages.ListUserMessages(ctx, id)
	require.NoError(t, err)
	for _, msg := range msgs {
		if msg.Content().Text == "generated command" {
			require.True(t, msg.Content().Generated)
			require.Empty(t, msg.Translation)
			return
		}
	}
	t.Fatal("missing generated prompt")
}

func TestTranslationRequestsExtendCompletedPairs(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var requests csync.Slice[[]string]
	serveTranslationTurns(t, c, func(messages []string) { requests.Append(messages) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, prompt := range []string{"问题一", "问题二"} {
		_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: prompt})
		require.NoError(t, err)
		require.NoError(t, c.WaitForTranslations(ctx, id))
	}
	calls := requests.Copy()
	require.Len(t, calls, 4)
	for i, source := range []string{"问题一", "answer-1", "问题二", "answer-2"} {
		require.Len(t, calls[i], 2*i+2)
		if i > 0 {
			require.Equal(t, calls[i-1], calls[i][:2*i])
			require.Equal(t, fmt.Sprintf("<translation>translation-%d</translation>", i), calls[i][2*i])
		}
		require.Contains(t, calls[i][2*i+1], "<request speaker=")
		require.Contains(t, calls[i][2*i+1], source)
	}
}

func TestTranslationFollowUpsOvertakePendingReplies(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	var requests csync.Slice[[]string]
	serveTranslationTurns(t, c, func(messages []string) {
		requests.Append(messages)
		if strings.Contains(messages[len(messages)-1], "answer-1") {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	run := func(n int) {
		t.Helper()
		res, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: fmt.Sprintf("问题%d", n)})
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("answer-%d", n), res.Response.Content.Text())
	}
	replyTranslations := func() []string {
		t.Helper()
		msgs, err := c.messages.List(ctx, id)
		require.NoError(t, err)
		var translations []string
		for _, msg := range msgs {
			if msg.Role == message.Assistant {
				translations = append(translations, msg.Translation)
			}
		}
		return translations
	}
	run(1)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	run(2)
	run(3)
	require.Equal(t, []string{"", "", ""}, replyTranslations())
	pending := requests.Copy()
	require.Len(t, pending, 4)
	third := pending[3]
	require.Len(t, third, 6)
	for i, text := range []string{"问题1", "translation-1", "问题2", "translation-2", "问题3"} {
		require.Contains(t, third[i+1], text)
	}
	require.NotContains(t, strings.Join(third, ""), "answer-")
	close(release)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	require.Equal(t, []string{"translation-2", "translation-4", "translation-6"}, replyTranslations())
	settled := requests.Copy()
	require.Len(t, settled, 6)
	require.Len(t, settled[4], 8)
	require.Equal(t, pending[1], settled[4][:4])
	require.Contains(t, settled[4][4], "<translation>translation-2</translation>")
	require.Equal(t, third[3:5], settled[4][5:7])
	require.Contains(t, settled[4][7], "answer-2")
	require.Len(t, settled[5], 12)
	require.Equal(t, settled[4], settled[5][:8])
	require.Contains(t, settled[5][11], "answer-3")
	run(4)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	calls := requests.Copy()
	require.Len(t, calls, 8)
	require.Len(t, calls[6], 14)
	require.Equal(t, settled[5], calls[6][:12])
	require.Contains(t, calls[6][12], "<translation>translation-6</translation>")
}

func TestTranslationFoldedInputsOnlyTranslateTypedText(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	var translated []string
	sa.translateInput = func(ctx context.Context, user *message.Message) (string, translationEstimate, error) {
		text := user.Content().Text
		translated = append(translated, text)
		return "translated " + text, translationEstimate{}, nil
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
	server := commitCompletionServer(t, "<translation>翻译</translation>", nil)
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
	const editor = "selected editor text"
	for _, fail := range []bool{false, true} {
		c, id := translationCoordinator(t)
		_, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{Role: message.User, Translation: "背景", Parts: []message.ContentPart{message.TextContent{Text: "background"}}})
		require.NoError(t, err)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
			if gjson.GetBytes(body, "model").String() == "small-model" {
				assert.Len(t, gjson.GetBytes(body, "messages").Array(), 4)
				assert.NotContains(t, string(body), editor)
				assert.Contains(t, gjson.GetBytes(body, "messages.1.content").String(), "背景")
				assert.Equal(t, "<translation>background</translation>", gjson.GetBytes(body, "messages.2.content").String())
			}
			var reply string
			switch {
			case strings.Contains(last, `target="English"`):
				assert.Contains(t, last, "问题")
				reply = "Question"
			case strings.Contains(last, `target="Chinese"`):
				assert.Contains(t, last, "Answer")
				reply = "回答"
			default:
				assert.Contains(t, string(body), editor)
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
			writeTranslationCompletion(w, reply)
		}))
		setMockProviderBaseURL(t, c, server.URL)
		exchange, err := c.AskSideQuestion(t.Context(), id, "问题", editor)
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
		tr, _ := c.newTranslator()
		history, _, err := tr.loadHistory(t.Context(), translationRequest{sessionID: id}, defaultTranslationWindow, 0)
		require.NoError(t, err)
		require.Len(t, history, 2)
		require.Equal(t, fantasy.NewUserMessage(tr.render(toWorkingLanguage, "背景")), history[0])
		require.Equal(t, "<translation>background</translation>", history[1].Content[0].(fantasy.TextPart).Text)
	}
}

func TestTranslationFailureWarnsOnlyWhileCallerIsActive(t *testing.T) {
	t.Parallel()
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	events := broker.Subscribe(t.Context())
	tr := translator{notify: broker}

	tr.reportFailure(t.Context(), "session", "Reply", context.DeadlineExceeded)
	n := recvNotification(t, events)
	require.Equal(t, notify.TypeTranslationFailed, n.Type)
	require.Equal(t, "session", n.SessionID)
	require.Equal(t, "Reply translation failed. Using the original text.", n.Message)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tr.reportFailure(ctx, "session", "Reply", context.DeadlineExceeded)
	require.Empty(t, events)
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
	sa.translateInput = func(context.Context, *message.Message) (string, translationEstimate, error) {
		cancel()
		return "", translationEstimate{}, context.Canceled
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
	tr, _ := c.newTranslator()
	got, err := tr.translateText(t.Context(), translationRequest{sessionID: id}, "prompt")
	require.Empty(t, got)
	require.ErrorContains(t, err, "truncated")
}

func TestTranslationCostReachesAncestorsOnce(t *testing.T) {
	t.Parallel()
	for _, delayed := range []bool{false, true} {
		c, root := translationCoordinator(t)
		ctx := t.Context()
		parent, err := c.sessions.CreateTaskSession(ctx, "parent", root, "branch")
		require.NoError(t, err)
		child, err := c.sessions.CreateTaskSession(ctx, "child", parent.ID, "nested")
		require.NoError(t, err)
		tr, _ := c.newTranslator()
		charge := func() { tr.recordTranslationUsage(ctx, child.ID, Model{}, fantasy.Usage{}, new(0.2)) }
		_, err = c.rollingUpCost(ctx, parent.ID, func() (*fantasy.AgentResult, error) {
			require.NoError(t, c.beginCostWindow(ctx, child.ID))
			if !delayed {
				charge()
			}
			require.NoError(t, c.sessions.AddCost(ctx, child.ID, 0.5))
			return nil, c.updateParentSessionCost(ctx, child.ID, parent.ID)
		})()
		require.NoError(t, err)
		if delayed {
			charge()
		}
		for _, id := range []string{child.ID, parent.ID, root} {
			sess, err := c.sessions.Get(ctx, id)
			require.NoError(t, err)
			require.InDelta(t, 0.7, sess.Cost, 1e-9)
			require.InDelta(t, 0.5, sess.TurnCost(), 1e-9)
		}
	}
}

func TestTranslationBillsProviderFinishBeforeCancellation(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"text", "summary", "structured"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c, id := translationCoordinator(t)
			tr, _ := c.newTranslator()
			model := NewMockLanguageModel(gomock.NewController(t))
			model.EXPECT().Provider().Return(openai.Name).AnyTimes()
			model.EXPECT().Model().Return("fake-model").AnyTimes()
			call := translationCall{request: "summarize", model: Model{Model: model}, modelProvider: func() fantasy.LanguageModel { return model }}
			call.model.CatwalkCfg.CostPer1MIn = 1000
			tr.modelFor = func(context.Context, string, config.TranslationPolicy) (translationCall, error) {
				return call, nil
			}
			usage := fantasy.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 3}
			metadata := fantasy.ProviderMetadata{openrouter.Name: &openrouter.ProviderMetadata{Usage: openrouter.UsageAccounting{Cost: 0.25}}}
			want := 0.25
			if kind == "summary" {
				metadata, want = nil, 0.01
			}
			req := translationRequest{sessionID: id}
			var err error
			if kind == "structured" {
				model.EXPECT().GenerateObject(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
					cancel()
					return &fantasy.ObjectResponse{Usage: usage, ProviderMetadata: metadata}, ctx.Err()
				})
				_, err = tr.translateTexts(ctx, req, []string{"input"})
			} else {
				stream := fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
					defer cancel()
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: usage, ProviderMetadata: metadata})
				})
				model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(stream, nil)
				if kind == "summary" {
					_, err = tr.summarizeTranslations(ctx, id, call)
				} else {
					_, err = tr.translateText(ctx, req, "input")
				}
			}
			require.ErrorIs(t, err, context.Canceled)
			sess, err := c.sessions.Get(t.Context(), id)
			require.NoError(t, err)
			require.InDelta(t, want, sess.Cost, 1e-9)
			require.Zero(t, sess.TurnCost())
			require.Zero(t, sess.PromptTokens)
			require.Zero(t, sess.CompletionTokens)
			require.Zero(t, sess.UncachedInputTokens)
			require.Zero(t, sess.CacheReadTokens)
			require.Zero(t, sess.GenOutputTokens)
		})
	}
}

func TestTranslationBillsRejectedResponse(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	priceMockModels(t, c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeTitleCompletion(w, " ", 10, 5) }))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	tr, _ := c.newTranslator()
	_, err := tr.translateText(t.Context(), translationRequest{sessionID: id}, "input")
	require.ErrorContains(t, err, "empty message")
	tr.recordTranslationUsage(t.Context(), id, Model{FlatRate: true}, fantasy.Usage{}, new(1.0))
	tr.recordTranslationUsage(t.Context(), id, Model{}, fantasy.Usage{}, new(0.1))
	sess, err := c.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	require.InDelta(t, 0.115, sess.Cost, 1e-8)
	require.Zero(t, sess.PromptTokens)
	require.Zero(t, sess.CompletionTokens)
}

func TestQueuedTranslationSkipsUndoneReplyWithoutHistoryBudget(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeTitleCompletion(w, "translation", 10, 5)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	priceMockModels(t, c)
	cfg := c.cfg.Config()
	provider, ok := cfg.Providers.Get("mock")
	require.True(t, ok)
	for i := range provider.Models {
		provider.Models[i].ContextWindow = 128
	}
	cfg.Providers.Set("mock", provider)
	agent := cfg.Agents[config.AgentTranslate]
	agent.MaxTokens = new(int64(128))
	cfg.Agents[config.AgentTranslate] = agent
	gate := make(chan struct{})
	c.translations.enqueue(ctx, id, "gate", func(ctx context.Context) string {
		select {
		case <-ctx.Done():
		case <-gate:
		}
		return ""
	})
	reply, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "removed reply"}}})
	require.NoError(t, err)
	tr, _ := c.newTranslator()
	req := translationRequest{sessionID: id, before: reply.ID, direction: toCommunicationLanguage}
	call, err := tr.prepareTranslation(ctx, req, reply.Content().Text, false)
	require.NoError(t, err)
	require.Empty(t, call.history)
	require.GreaterOrEqual(t, *call.maxTokens, int64(call.model.CatwalkCfg.ContextWindow))
	c.translateReply(reply)
	_, err = c.messages.DeleteFrom(ctx, id, reply.ID)
	require.NoError(t, err)
	close(gate)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	require.Zero(t, requests.Load())
	stored, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Zero(t, stored.Cost)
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

func TestTranslationShutdownCancelsInteractiveAuth(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	broker := pubsub.NewBroker[notify.Notification]()
	defer broker.Shutdown()
	c.notify = broker
	events := broker.Subscribe(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"expired","type":"auth"}}`)
	}))
	defer server.Close()
	provider, ok := c.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	provider.BaseURL = server.URL + "/v1"
	provider.AWSAuthRefresh = "echo https://login.example.org; sleep 15; exit 1"
	c.cfg.Config().Providers.Set("mock", provider)
	reply, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "answer"}}})
	require.NoError(t, err)
	c.translateReply(reply)
	require.Equal(t, notify.TypeAWSSSOAuth, recvNotification(t, events).Type)
	require.NotEmpty(t, recvNotification(t, events).AWSSOURL)
	stopped := make(chan struct{})
	go func() {
		c.CancelAll()
		close(stopped)
	}()
	require.Equal(t, notify.TypeAWSSSOAuthResult, recvNotification(t, events).Type)
	awaitScheduling(t, stopped)
	require.Empty(t, c.translations.snapshot(id))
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
		writeTranslationCompletion(w, reply)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	gate := make(chan struct{})
	c.translations.enqueue(c.lifetime, id, "gate", func(context.Context) string {
		<-gate
		return ""
	})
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
