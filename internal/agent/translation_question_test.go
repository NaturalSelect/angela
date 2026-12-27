package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/question"
)

func TestTranslationQuestionFieldsInBranch(t *testing.T) {
	t.Parallel()
	c, parent := translationCoordinator(t)
	priceMockModels(t, c)
	ctx := t.Context()
	_, err := c.messages.Create(ctx, parent, message.CreateMessageParams{Role: message.Assistant, Translation: "旧译文", Parts: []message.ContentPart{message.TextContent{Text: "original answer"}}})
	require.NoError(t, err)
	cut, err := c.messages.Create(ctx, parent, message.CreateMessageParams{Role: message.Assistant, Translation: "仅父会话", Parts: []message.ContentPart{message.TextContent{Text: "parent only"}}})
	require.NoError(t, err)
	branch, err := c.sessions.CreateTaskSession(ctx, "call", parent, "branch")
	require.NoError(t, err)
	id := branch.ID
	_, err = c.messages.ForkSession(ctx, parent, id, "", cut.ID)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		assert.Equal(t, "json_schema", gjson.GetBytes(body, "response_format.type").String())
		assert.NotContains(t, last, "pick_id")
		assert.NotContains(t, string(body), "parent only")
		assert.Len(t, gjson.GetBytes(body, "messages").Array(), 4)
		assert.Contains(t, gjson.GetBytes(body, "messages.1.content").String(), "original answer")
		assert.Equal(t, "assistant", gjson.GetBytes(body, "messages.2.role").String())
		assert.Equal(t, "<translation>旧译文</translation>", gjson.GetBytes(body, "messages.2.content").String())
		assert.Equal(t, buildPromptCacheKey(id, config.AgentTranslate), gjson.GetBytes(body, "prompt_cache_key").String())
		var translated []string
		if strings.Contains(last, `target="Chinese"`) {
			assert.Contains(t, last, "Ready to go?")
			assert.Contains(t, last, "Review your answers above and confirm.")
			translated = []string{"标签", "选哪个？", "描述", "第一个", "说明", "第二个", "备注？", "详情", "确认？", "复核"}
		} else {
			assert.Contains(t, last, `target="English"`)
			assert.Contains(t, last, "原文")
			assert.NotContains(t, string(body), "选哪个？")
			translated = []string{"original", "note"}
		}
		content, _ := json.Marshal(translatedFields{Translations: translated})
		encoded, _ := json.Marshal(string(content))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, encoded)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	original := question.Request{SessionID: id, Questions: []question.Question{
		{ID: "first", Type: question.TypeSingleChoice, Label: "label", Text: "Which?", Description: "description", Choices: []question.Choice{{ID: "pick_id", Label: "one", Description: "help"}, {ID: "other", Label: "two"}}},
		{Type: question.TypeFreeText, Text: "Note?", Description: "details"},
	}}
	translator := c.questionTranslator()
	display, ok := translator.TranslateQuestions(t.Context(), original)
	require.True(t, ok)
	require.Equal(t, "first", display.Questions[0].ID)
	require.Equal(t, "标签", display.Questions[0].Label)
	require.Equal(t, "选哪个？", display.Questions[0].Text)
	require.Equal(t, question.Choice{ID: "pick_id", Label: "第一个", Description: "说明"}, display.Questions[0].Choices[0])
	require.Equal(t, "one", original.Questions[0].Choices[0].Label)
	require.Equal(t, "确认？", display.ConfirmTitle)
	require.Equal(t, "复核", display.ConfirmDescription)
	answers := []question.Answer{{SelectedIDs: []string{"pick_id"}, FillInText: "原文", Notes: map[string]string{"pick_id": "注释"}}}
	require.NoError(t, c.cfg.SetTranslationEnabled(false))
	require.Nil(t, c.questionTranslator())
	working, ok := translator.TranslateAnswers(t.Context(), id, answers)
	require.True(t, ok)
	require.Equal(t, []string{"pick_id"}, working[0].SelectedIDs)
	require.Equal(t, "original", working[0].FillInText)
	require.Equal(t, "note", working[0].Notes["pick_id"])
	require.Equal(t, "注释", answers[0].Notes["pick_id"])
	_, ok = translator.TranslateAnswers(t.Context(), id, []question.Answer{{SelectedIDs: []string{"pick_id"}}})
	require.False(t, ok)
	sess, err := c.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	require.InDelta(t, 0.03, sess.Cost, 1e-8)
	require.Zero(t, sess.PromptTokens)
	require.Zero(t, sess.CompletionTokens)
}

func TestQuestionTranslationIsLocalOnContinuationAndReplay(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	provider, ok := c.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	for i := range provider.Models {
		provider.Models[i].ContextWindow = 128000
	}
	c.cfg.Config().Providers.Set("mock", provider)
	c.questions = question.NewService()
	requests := c.questions.Subscribe(ctx)
	var mainCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		if gjson.GetBytes(body, "model").String() == "small-model" {
			if !gjson.GetBytes(body, "stream").Bool() {
				system := gjson.GetBytes(body, "messages.0.content").String()
				assert.NotContains(t, system, translationFormatInstruction)
				assert.Contains(t, system, "Return a JSON object")
				fields := []string{"为什么？", "请说明"}
				if strings.Contains(last, `target="English"`) {
					assert.Contains(t, last, "用户原因")
					fields = []string{"user reason"}
				}
				content, _ := json.Marshal(translatedFields{Translations: fields})
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, content)
				return
			}
			assert.NotContains(t, string(body), "为什么？")
			assert.NotContains(t, string(body), "用户原因")
			assert.NotContains(t, string(body), "User provided: user reason")
			writeTranslationCompletion(w, "translated")
			return
		}
		assert.NotContains(t, string(body), "为什么？")
		assert.NotContains(t, string(body), "用户原因")
		assert.NotContains(t, string(body), "client_metadata")
		if mainCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			args := `{"questions":[{"type":"free_text","question":"Why?","description":"Explain"}]}`
			fmt.Fprintf(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_q","type":"function","function":{"name":"Question","arguments":%q}}]}}]}`+"\n\n", args)
			fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		assert.Contains(t, string(body), "User provided: user reason")
		writeTitleCompletion(w, "done", 1, 1)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	done := c.Submit(ctx, c.BeginAccepted(ctx, id), id, "提问")
	select {
	case ev := <-requests:
		require.NotEmpty(t, ev.Payload.Questions)
		require.Equal(t, "为什么？", ev.Payload.Questions[0].Text)
		require.True(t, c.questions.Answer(ev.Payload.ID, []question.Answer{{FillInText: "用户原因"}}))
	case result := <-done:
		t.Fatalf("expected a question before completion: %v", result.Err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, (<-done).Err)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: "继续"})
	require.NoError(t, err)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	require.EqualValues(t, 3, mainCalls.Load())
}

func TestTranslationQuestionInvalidResponseFallsBack(t *testing.T) {
	t.Parallel()
	for _, values := range [][]string{nil, {"incomplete"}, {" ", "ok"}, {strings.Repeat("x", question.MaxQuestionLength+1), "description"}} {
		c, id := translationCoordinator(t)
		body, _ := json.Marshal(translatedFields{Translations: values})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, body)
		}))
		setMockProviderBaseURL(t, c, server.URL)
		original := question.Request{SessionID: id, Questions: []question.Question{{Type: question.TypeFreeText, Text: "Why?", Description: "Explain"}}}
		display, ok := c.questionTranslator().TranslateQuestions(t.Context(), original)
		server.Close()
		require.False(t, ok)
		require.Equal(t, original, display)
	}
}
