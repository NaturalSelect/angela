package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/session"
)

type todoSessionReader struct {
	session.Service
	afterRead func(session.Session)
}

func (s todoSessionReader) Get(ctx context.Context, id string) (session.Session, error) {
	snapshot, err := s.Service.Get(ctx, id)
	if err == nil {
		s.afterRead(snapshot)
	}
	return snapshot, err
}

func TestTodosToolPreservesBackgroundUpdates(t *testing.T) {
	t.Parallel()
	env := newReportEnv(t)
	id := env.newSession(t, "test")
	ctx := context.WithValue(t.Context(), SessionIDContextKey, id)
	tool := NewTodosTool(todoSessionReader{env.sessions, func(sess session.Session) {
		sess.SummaryMessageID = "background-summary"
		_, err := env.sessions.Save(ctx, sess)
		require.NoError(t, err)
		require.NoError(t, env.sessions.AddCost(ctx, id, 0.75))
	}}, nil)

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"todos":[{"content":"new task","status":"pending"}]}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	after, err := env.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []session.Todo{{Content: "new task", Status: session.TodoStatusPending}}, after.Todos)
	require.Equal(t, 0.75, after.Cost)
	require.Equal(t, "background-summary", after.SummaryMessageID)
}

// TestTodosTool_RequiresSession pins that a call outside a session
// fails fast with a tool-error result rather than reaching the
// session store at all.
func TestTodosTool_RequiresSession(t *testing.T) {
	t.Parallel()

	tool := NewTodosTool(NewMockSessionService(gomock.NewController(t)), nil)

	resp, err := tool.Run(t.Context(), fantasy.ToolCall{Input: `{"todos":[]}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "session ID is required")
}

// TestTodosTool_GetSessionError pins that a lookup failure is wrapped
// with enough context to say what failed, rather than surfaced bare.
func TestTodosTool_GetSessionError(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{}, errors.New("no such session"))

	tool := NewTodosTool(sessions, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session-1")

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"todos":[]}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "failed to get session")
}

// TestTodosTool_InvalidStatus pins that an unrecognized status is
// rejected before the session is ever saved, so a malformed call
// cannot overwrite a valid todo list with a partially-built one.
func TestTodosTool_InvalidStatus(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{ID: "session-1"}, nil)

	tool := NewTodosTool(sessions, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session-1")

	input, err := json.Marshal(TodosParams{Todos: []TodoItem{{Content: "task", Status: "bogus"}}})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: string(input)})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, `invalid status "bogus"`)
}

// NOTE: Cancellation must not rely on the store rejecting the write.
func TestTodosTool_CancelDuringTranslationSkipsSave(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{ID: "session-1"}, nil)
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), SessionIDContextKey, "session-1"))
	defer cancel()
	tool := NewTodosTool(sessions, func(context.Context, string, []session.Todo, []session.Todo) {
		cancel()
	})

	_, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"todos":[{"content":"task","status":"pending"}]}`})
	require.ErrorIs(t, err, context.Canceled)
}

// TestTodosTool_SaveError pins that a save failure is wrapped with
// enough context to say what failed.
func TestTodosTool_SaveError(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{ID: "session-1"}, nil)
	sessions.EXPECT().UpdateTodos(gomock.Any(), "session-1", gomock.Any()).Return(errors.New("disk full"))

	tool := NewTodosTool(sessions, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session-1")

	input, err := json.Marshal(TodosParams{Todos: []TodoItem{{Content: "task", Status: "pending"}}})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: string(input)})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "failed to save todos")
}

// TestTodosTool_CreateNewList pins the first-ever write: IsNew is
// set, and starting an in_progress todo with no prior state marks it
// JustStarted.
func TestTodosTool_CreateNewList(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{ID: "session-1"}, nil)
	sessions.EXPECT().UpdateTodos(gomock.Any(), "session-1", gomock.Any()).Return(nil)

	tool := NewTodosTool(sessions, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session-1")

	input, err := json.Marshal(TodosParams{Todos: []TodoItem{
		{Content: "write tests", Status: "in_progress", ActiveForm: "Writing tests"},
		{Content: "ship it", Status: "pending"},
	}})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Status: 1 pending, 1 in progress, 0 completed")

	var meta TodosResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.IsNew)
	require.Equal(t, "Writing tests", meta.JustStarted)
	require.Empty(t, meta.JustCompleted)
	require.Equal(t, 0, meta.Completed)
	require.Equal(t, 2, meta.Total)
}

// TestTodosTool_JustCompletedTransition pins that a todo moving from
// in_progress to completed is reported in JustCompleted, and counted.
func TestTodosTool_JustCompletedTransition(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{
		ID:    "session-1",
		Todos: []session.Todo{{Content: "write tests", Status: session.TodoStatusInProgress}},
	}, nil)
	sessions.EXPECT().UpdateTodos(gomock.Any(), "session-1", gomock.Any()).Return(nil)

	tool := NewTodosTool(sessions, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session-1")

	input, err := json.Marshal(TodosParams{Todos: []TodoItem{
		{Content: "write tests", Status: "completed"},
	}})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: string(input)})
	require.NoError(t, err)

	var meta TodosResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.False(t, meta.IsNew)
	require.Equal(t, []string{"write tests"}, meta.JustCompleted)
	require.Equal(t, 1, meta.Completed)
	require.Equal(t, 1, meta.Total)
}

func TestTodosTool_DuplicateDescriptions(t *testing.T) {
	t.Parallel()

	env := newReportEnv(t)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, env.newSession(t, "test"))
	tool := NewTodosTool(env.sessions, nil)
	update := func(items ...TodoItem) TodosResponseMetadata {
		t.Helper()
		input, err := json.Marshal(TodosParams{Todos: items})
		require.NoError(t, err)
		resp, err := tool.Run(ctx, fantasy.ToolCall{Input: string(input)})
		require.NoError(t, err)
		require.False(t, resp.IsError, resp.Content)
		var meta TodosResponseMetadata
		require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
		return meta
	}

	api := TodoItem{Content: "Test", ActiveForm: "Testing API", Status: "in_progress"}
	ui := TodoItem{Content: "Test", ActiveForm: "Testing UI", Status: "pending"}
	first := update(api, ui)
	require.Equal(t, api.ActiveForm, first.JustStarted)
	require.Empty(t, first.JustCompleted)

	unchanged := update(api, ui)
	require.Empty(t, unchanged.JustStarted)
	require.Empty(t, unchanged.JustCompleted)
	reordered := update(ui, api)
	require.Empty(t, reordered.JustStarted)
	require.Empty(t, reordered.JustCompleted)

	api.Status = "completed"
	ui.Status = "in_progress"
	next := update(ui, api)
	require.Equal(t, ui.ActiveForm, next.JustStarted)
	require.Equal(t, []string{"Test"}, next.JustCompleted)

	ui.Status = "completed"
	done := update(ui, api)
	require.Equal(t, []string{"Test"}, done.JustCompleted)
	require.Equal(t, 2, done.Completed)
}

// TestTodosTool_JustStartedOnlyOnTransition pins that a todo already
// in_progress before the call is not reported as JustStarted again on
// a call that merely restates it, so the UI does not replay the
// "started" notification on every unrelated update.
func TestTodosTool_JustStartedOnlyOnTransition(t *testing.T) {
	t.Parallel()

	sessions := NewMockSessionService(gomock.NewController(t))
	sessions.EXPECT().Get(gomock.Any(), "session-1").Return(session.Session{
		ID:    "session-1",
		Todos: []session.Todo{{Content: "write tests", Status: session.TodoStatusInProgress}},
	}, nil)
	sessions.EXPECT().UpdateTodos(gomock.Any(), "session-1", gomock.Any()).Return(nil)

	tool := NewTodosTool(sessions, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session-1")

	input, err := json.Marshal(TodosParams{Todos: []TodoItem{
		{Content: "write tests", Status: "in_progress"},
	}})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: string(input)})
	require.NoError(t, err)

	var meta TodosResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Empty(t, meta.JustStarted)
}
