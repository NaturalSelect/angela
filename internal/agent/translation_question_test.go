package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/question"
)

func TestTranslationQuestionFields(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	priceMockModels(t, c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		assert.NotContains(t, last, "pick_id")
		var translated []string
		if strings.Contains(last, "Target language: Chinese") {
			assert.Contains(t, last, "Ready to go?")
			assert.Contains(t, last, "Review your answers above and confirm.")
			translated = []string{"标签", "选哪个？", "描述", "第一个", "说明", "第二个", "备注？", "详情", "确认？", "复核"}
		} else {
			assert.Contains(t, last, "Target language: English")
			assert.Contains(t, last, "原文")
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
	display, ok := c.TranslateQuestions(t.Context(), original)
	require.True(t, ok)
	require.Equal(t, "first", display.Questions[0].ID)
	require.Equal(t, "标签", display.Questions[0].Label)
	require.Equal(t, "选哪个？", display.Questions[0].Text)
	require.Equal(t, question.Choice{ID: "pick_id", Label: "第一个", Description: "说明"}, display.Questions[0].Choices[0])
	require.Equal(t, "one", original.Questions[0].Choices[0].Label)
	require.Equal(t, "确认？", display.ConfirmTitle)
	require.Equal(t, "复核", display.ConfirmDescription)
	answers := []question.Answer{{SelectedIDs: []string{"pick_id"}, FillInText: "原文", Notes: map[string]string{"pick_id": "注释"}}}
	working, ok := c.TranslateAnswers(t.Context(), id, answers)
	require.True(t, ok)
	require.Equal(t, []string{"pick_id"}, working[0].SelectedIDs)
	require.Equal(t, "original", working[0].FillInText)
	require.Equal(t, "note", working[0].Notes["pick_id"])
	require.Equal(t, "注释", answers[0].Notes["pick_id"])
	_, ok = c.TranslateAnswers(t.Context(), id, []question.Answer{{SelectedIDs: []string{"pick_id"}}})
	require.False(t, ok)
	sess, err := c.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	require.InDelta(t, 0.03, sess.Cost, 1e-8)
	require.Zero(t, sess.PromptTokens)
	require.Zero(t, sess.CompletionTokens)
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
		display, ok := c.TranslateQuestions(t.Context(), original)
		server.Close()
		require.False(t, ok)
		require.Equal(t, original, display)
	}
}
