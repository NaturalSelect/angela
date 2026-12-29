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

func todoTranslationRunner(
	t *testing.T, c *coordinator, id string, translate func(string) []string,
) func(string) tools.TodosResponseMetadata {
	t.Helper()
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, id)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		assert.Equal(t, "json_schema", gjson.GetBytes(body, "response_format.type").String())
		assert.NotContains(t, last, "in_progress")
		content, _ := json.Marshal(translatedFields{Translations: translate(last)})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, content)
	}))
	t.Cleanup(server.Close)
	setMockProviderBaseURL(t, c, server.URL)
	tool := tools.NewTodosTool(c.sessions, c.translateTodos)
	return func(input string) tools.TodosResponseMetadata {
		t.Helper()
		result, err := tool.Run(ctx, fantasy.ToolCall{Input: input})
		require.NoError(t, err)
		require.False(t, result.IsError)
		var meta tools.TodosResponseMetadata
		require.NoError(t, json.Unmarshal([]byte(result.Metadata), &meta))
		for _, todo := range meta.Todos {
			if todo.Translation.Content != "" {
				require.NotContains(t, result.Content, todo.Translation.Content)
			}
		}
		s, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, meta.Todos, s.Todos)
		return meta
	}
}

func TestTranslationTodos(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var calls atomic.Int32
	run := todoTranslationRunner(t, c, id, func(last string) []string {
		assert.Contains(t, last, `target="Chinese"`)
		switch calls.Add(1) {
		case 1:
			assert.Contains(t, last, `["Write tests","Writing tests","Ship"]`)
			return []string{"编写测试", "正在编写测试", "发布"}
		case 2:
			assert.Contains(t, last, `["Ship","Shipping"]`)
			return []string{"incomplete"}
		default:
			t.Error("unexpected translation request")
			return nil
		}
	})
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
}

func TestTranslationTodosDuplicateDescriptions(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var calls atomic.Int32
	run := todoTranslationRunner(t, c, id, func(last string) []string {
		if calls.Add(1) == 1 {
			assert.Contains(t, last, `["Test","Testing API","Test","Testing UI"]`)
			return []string{"测试接口", "正在测试接口", "测试界面", "正在测试界面"}
		}
		assert.Contains(t, last, `["Ship"]`)
		return []string{}
	})
	first := run(`{"todos":[
		{"content":"Test","active_form":"Testing API","status":"in_progress"},
		{"content":"Test","active_form":"Testing UI","status":"pending"}
	]}`)
	updated := run(`{"todos":[
		{"content":"Test","active_form":"Testing UI","status":"in_progress"},
		{"content":"Test","active_form":"Testing API","status":"completed"},
		{"content":"Ship","status":"pending"}
	]}`)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, first.Todos[1].Translation, updated.Todos[0].Translation)
	require.Equal(t, first.Todos[0].Translation, updated.Todos[1].Translation)
	require.Equal(t, "正在测试界面", updated.Todos[0].DisplayText(true))
	require.Equal(t, "测试接口", updated.Todos[1].DisplayText(true))
	require.Empty(t, updated.Todos[2].Translation)

	completed := run(`{"todos":[
		{"content":"Test","active_form":"Testing UI","status":"completed"},
		{"content":"Test","active_form":"Testing API","status":"completed"}
	]}`)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, "测试界面", completed.Todos[0].DisplayText(true))
	require.Equal(t, "测试接口", completed.Todos[1].DisplayText(true))
}

func TestTranslationTodosActiveFormOnly(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var calls atomic.Int32
	run := todoTranslationRunner(t, c, id, func(last string) []string {
		assert.Contains(t, last, `["Testing"]`)
		if calls.Add(1) == 1 {
			return []string{}
		}
		return []string{"正在测试"}
	})
	input := `{"todos":[{"content":"","active_form":"Testing","status":"pending"}]}`
	failed := run(input)
	require.Empty(t, failed.Todos[0].Translation)

	retried := run(input)
	require.Equal(t, session.TodoTranslation{
		ActiveForm:            "正在测试",
		WorkingLanguage:       "English",
		CommunicationLanguage: "Chinese",
	}, retried.Todos[0].Translation)
	started := run(strings.Replace(input, "pending", "in_progress", 1))
	require.Equal(t, "正在测试", started.Todos[0].DisplayText(true))
	require.EqualValues(t, 2, calls.Load())
}

func TestTranslationTodosDisabledUpdate(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var calls atomic.Int32
	run := todoTranslationRunner(t, c, id, func(string) []string {
		calls.Add(1)
		return []string{"测试", "正在测试", "发布"}
	})
	first := run(`{"todos":[
		{"content":"Test","active_form":"Testing","status":"pending"},
		{"content":"Ship","status":"pending"}
	]}`)
	require.NoError(t, c.cfg.SetTranslationEnabled(false))
	disabled := run(`{"todos":[
		{"content":"Test","active_form":"Testing","status":"in_progress"},
		{"content":"Ship","active_form":"Shipping","status":"pending"}
	]}`)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, "Testing", disabled.Todos[0].DisplayText(false))
	require.Equal(t, first.Todos[0].Translation, disabled.Todos[0].Translation)
	require.Empty(t, disabled.Todos[1].Translation)

	require.NoError(t, c.cfg.SetTranslationEnabled(true))
	require.Equal(t, "正在测试", disabled.Todos[0].DisplayText(true))
	enabled := run(`{"todos":[{"content":"Test","active_form":"Testing","status":"completed"}]}`)
	require.Equal(t, "测试", enabled.Todos[0].DisplayText(true))
	require.EqualValues(t, 1, calls.Load())
}

func TestTranslationTodosLanguageChanges(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	var calls atomic.Int32
	run := todoTranslationRunner(t, c, id, func(string) []string {
		n := calls.Add(1)
		return []string{fmt.Sprintf("task %d", n), fmt.Sprintf("active %d", n)}
	})
	options := c.cfg.Config().Options.Translation
	for i, pair := range []struct{ working, communication string }{
		{"English", "Chinese"},
		{"German", "Chinese"},
		{"German", "French"},
	} {
		options.WorkingLanguage = pair.working
		options.CommunicationLanguage = pair.communication
		meta := run(`{"todos":[{"content":"Test","active_form":"Testing","status":"pending"}]}`)
		require.Equal(t, session.TodoTranslation{
			Content:               fmt.Sprintf("task %d", i+1),
			ActiveForm:            fmt.Sprintf("active %d", i+1),
			WorkingLanguage:       pair.working,
			CommunicationLanguage: pair.communication,
		}, meta.Todos[0].Translation)
	}
}

func TestTranslationTodosCancelWhileProviderBlocked(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	previous := []session.Todo{{
		Content: "Existing", ActiveForm: "Working", Status: session.TodoStatusPending,
		Translation: session.TodoTranslation{
			Content: "已有任务", ActiveForm: "正在处理",
			WorkingLanguage: "English", CommunicationLanguage: "Chinese",
		},
	}}
	require.NoError(t, c.sessions.UpdateTodos(t.Context(), id, previous))
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	setMockProviderBaseURL(t, c, server.URL)
	tool := tools.NewTodosTool(c.sessions, c.translateTodos)
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), tools.SessionIDContextKey, id))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"todos":[{"content":"Replacement","status":"pending"}]}`})
		done <- err
	}()
	awaitScheduling(t, started)
	cancel()
	require.ErrorIs(t, awaitScheduling(t, done), context.Canceled)
	stored, err := c.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, previous, stored.Todos)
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
