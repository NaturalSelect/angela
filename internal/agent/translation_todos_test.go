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

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
)

func TestTranslationTodos(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, id)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		assert.Contains(t, last, `target="Chinese"`)
		assert.Equal(t, "json_schema", gjson.GetBytes(body, "response_format.type").String())
		assert.NotContains(t, last, "in_progress")
		var values []string
		switch calls.Add(1) {
		case 1:
			assert.Contains(t, last, `["Write tests","Writing tests","Ship"]`)
			values = []string{"编写测试", "正在编写测试", "发布"}
		case 2:
			assert.Contains(t, last, `["Ship","Shipping"]`)
			values = []string{"incomplete"}
		default:
			t.Error("unexpected translation request")
		}
		content, _ := json.Marshal(translatedFields{Translations: values})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, content)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	tool := tools.NewTodosTool(c.sessions, c.translateTodos)
	run := func(input string) tools.TodosResponseMetadata {
		t.Helper()
		result, err := tool.Run(ctx, fantasy.ToolCall{Input: input})
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.NotContains(t, result.Content, "编写测试")
		var meta tools.TodosResponseMetadata
		require.NoError(t, json.Unmarshal([]byte(result.Metadata), &meta))
		s, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, meta.Todos, s.Todos)
		return meta
	}
	input := `{"todos":[{"content":"Write tests","active_form":"Writing tests","status":"in_progress"},{"content":"Ship","status":"pending"}]}`
	meta := run(input)
	require.Equal(t, "Writing tests", meta.JustStarted)
	require.Equal(t, "正在编写测试", meta.Todos[0].DisplayText(true))
	require.Equal(t, "Writing tests", meta.Todos[0].DisplayText(false))
	require.Equal(t, "发布", meta.Todos[1].DisplayText(true))
	input = strings.Replace(input, "in_progress", "completed", 1)
	meta = run(input)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, []string{"Write tests"}, meta.JustCompleted)
	require.Equal(t, "编写测试", meta.Todos[0].DisplayText(true))
	require.Contains(t, buildSummaryPrompt(meta.Todos), "[completed] Write tests")
	require.NotContains(t, buildSummaryPrompt(meta.Todos), "编写测试")
	meta = run(strings.Replace(input, `"pending"`, `"in_progress","active_form":"Shipping"`, 1))
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, "编写测试", meta.Todos[0].DisplayText(true))
	require.Equal(t, "Shipping", meta.Todos[1].DisplayText(true))
	require.Empty(t, meta.Todos[1].Translation)
	require.NoError(t, c.cfg.SetTranslationEnabled(false))
	meta = run(input)
	require.Equal(t, "Write tests", meta.Todos[0].DisplayText(true))
	require.EqualValues(t, 2, calls.Load())
}

func TestTodoTranslationStaysLocalOnContinuationAndReplay(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx := t.Context()
	setTranslationWindow(t, c, 128_000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.NotContains(t, string(body), "任务译文")
		if gjson.GetBytes(body, "model").String() == "small-model" {
			if gjson.GetBytes(body, "stream").Bool() {
				writeTranslationCompletion(w, "translated")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, `{"translations":["任务译文"]}`)
			return
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			args := `{"todos":[{"content":"Write tests","status":"pending"}]}`
			fmt.Fprintf(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_todos","type":"function","function":{"name":"Todos","arguments":%q}}]}}]}`+"\n\n", args)
			fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		assert.Contains(t, string(body), "Write tests")
		assert.NotContains(t, string(body), "client_metadata")
		writeTitleCompletion(w, "Done", 1, 1)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	for _, prompt := range []string{"开始", "继续"} {
		_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: prompt})
		require.NoError(t, err)
		require.NoError(t, c.WaitForTranslations(ctx, id))
	}
	require.EqualValues(t, 3, calls.Load())
	s, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Len(t, s.Todos, 1)
	require.Equal(t, session.TodoStatusPending, s.Todos[0].Status)
	require.Equal(t, "任务译文", s.Todos[0].DisplayText(true))
}
