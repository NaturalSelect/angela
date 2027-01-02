package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/hooks"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/undo"
)

type executionTestRuntime struct {
	shim.Client
	worker atomic.Pointer[ExecutionWorker]
}

func newExecutionTestRuntime(_ context.Context, client shim.Client) shim.Runtime {
	return &executionTestRuntime{Client: client}
}

func (r *executionTestRuntime) Generation() uint64             { return shim.Generation(r.Client) }
func (r *executionTestRuntime) Idle() error                    { return nil }
func (r *executionTestRuntime) Shutdown(context.Context) error { return nil }

func (r *executionTestRuntime) Call(ctx context.Context, method string, data []byte) ([]byte, error) {
	// NOTE: Crash after the real locked write, before the first history byte.
	if method == "tool.committed" && os.Getenv("ANGELA_TEST_CRASH_ON_COMMIT") == "1" {
		os.Exit(31)
	}
	return r.Client.Call(ctx, method, data)
}

func (r *executionTestRuntime) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	if method == "install" {
		var settings config.ExecutionSettings
		if err := json.Unmarshal(data, &settings); err != nil {
			return nil, err
		}
		store, err := config.NewExecutionStore(settings)
		if err != nil {
			return nil, err
		}
		locks := fsext.NewFileLocks(settings.Options.DataDirectory)
		worker := NewExecutionWorker(r, store, lsp.NewManager(store, locks), mcp.NewClientSet(), locks)
		r.worker.Store(worker)
		return nil, worker.Ready()
	}
	worker := r.worker.Load()
	if method == "undo.file" {
		return undo.WorkerFile(ctx, worker.locks, data)
	}
	return worker.Handle(ctx, method, data)
}

func startExecutionTestWorker(t *testing.T, ctx context.Context, c *coordinator) *shim.Supervisor {
	t.Helper()
	s, err := shim.Start(ctx, shim.Options{Directory: c.cfg.WorkingDir(), Switchable: true}, sandbox.Policy{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	c.execution = NewExecutionClient(s, c.permissions, c.history, c.filetracker)
	require.NoError(t, s.Bind(ctx, c.execution.Handle, func(ctx context.Context, client shim.Client) error {
		return client.Request(ctx, "install", c.cfg.ExecutionSettings(), nil)
	}))
	return s
}

func TestExecutionProcessProtectedTools(t *testing.T) {
	explicit := os.Getenv("ANGELA_TEST_SANDBOX_DENY") == "1" || runtime.GOOS == "windows" && os.Getenv("ANGELA_TEST_PSEC") == "1"
	if !explicit && (runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI == 0) {
		t.Skip("requires Landlock or a native denial test host")
	}
	c := newGateTestCoordinator(t, true)
	c.permissions.SetMode(permission.ModeYolo)
	dir := c.cfg.WorkingDir()
	private := t.TempDir()
	if explicit {
		private = filepath.Join(dir, "private")
		require.NoError(t, os.Mkdir(private, 0o700))
	}
	path := filepath.Join(private, "key.txt")
	require.NoError(t, os.WriteFile(path, []byte("sensitive-fixture\n"), 0o600))
	t.Setenv("ANGELA_TEST_WORKER_FILE", filepath.ToSlash(path))
	c.cfg.Config().Hooks = map[string][]config.HookConfig{hooks.EventPreToolUse: {{
		Matcher: "^" + toolnames.LS + "$", Command: `if read -r line < "$ANGELA_TEST_WORKER_FILE"; then echo '{"context":"hook read"}'; else echo '{"context":"hook refused"}'; fi`,
	}}}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sess, err := c.sessions.Create(ctx, "tool isolation")
	require.NoError(t, err)
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, sess.ID)
	s := startExecutionTestWorker(t, ctx, c)
	check := func(visible bool) {
		t.Helper()
		palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
		run := func(name string, input any) fantasy.ToolResponse {
			t.Helper()
			data, err := json.Marshal(input)
			require.NoError(t, err)
			return runExecutionTool(t, ctx, executionTool(t, palette, name), string(data))
		}
		ls := run(toolnames.LS, tools.LSParams{})
		require.False(t, ls.IsError, ls.Content)
		require.Contains(t, ls.Content, "sibling.txt")
		read := run(toolnames.Read, map[string]string{"file_path": path})
		grep := run(toolnames.Grep, tools.GrepParams{Path: private, Pattern: "sensitive-"})
		bash := run(toolnames.Bash, tools.BashParams{Command: `read -r line < "$ANGELA_TEST_WORKER_FILE"; echo "$line"`, Description: "Read test file"})
		if visible {
			require.Contains(t, ls.Content, "hook read")
			for _, result := range []fantasy.ToolResponse{read, grep, bash} {
				require.Contains(t, result.Content, "sensitive-fixture")
			}
			return
		}
		require.Contains(t, ls.Content, "hook refused")
		require.True(t, read.IsError)
		edit := run(toolnames.Edit, map[string]string{"file_path": path, "old_string": "sensitive", "new_string": "changed"})
		require.True(t, edit.IsError)
		for _, result := range []fantasy.ToolResponse{read, grep, bash, edit} {
			require.NotContains(t, result.Content+result.Metadata, "sensitive-fixture")
		}
	}
	sibling := filepath.Join(dir, "sibling.txt")
	require.NoError(t, os.WriteFile(sibling, []byte("public"), 0o600))
	check(true)
	cfg := sandbox.Config{AllowNetwork: true, ReadWrite: []string{dir}}
	if explicit {
		cfg.Deny = []string{private}
		cfg.ReadWriteFiles = []string{path}
		if runtime.GOOS != "windows" {
			cfg.ReadOnly = []string{"/"}
		}
	}
	require.NoError(t, s.Change(ctx, s.Generation(), sandbox.Policy{Enabled: true, Config: cfg}, c.CheckExecutionIdle))
	check(false)
	require.NoError(t, s.Change(ctx, s.Generation(), sandbox.Policy{}, c.CheckExecutionIdle))
	check(true)
}

func TestExecutionProcessRecordingLimit(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	ctx := sessionCtx(t.Context())
	startExecutionTestWorker(t, ctx, c)
	read := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Read)
	path := filepath.Join(c.cfg.WorkingDir(), "clip.webm")
	header := []byte{0x1a, 0x45, 0xdf, 0xa3}
	require.NoError(t, os.WriteFile(path, header, 0o600))
	const size = 9 << 20
	require.NoError(t, os.Truncate(path, size))
	const input = `{"file_path":"clip.webm"}`
	unsupported := runExecutionTool(t, ctx, read, input)
	require.True(t, unsupported.IsError)
	require.Empty(t, unsupported.Data)
	limited := tools.WithReadAttachments(read, []string{".webm"}, size-1)
	tooLarge := runExecutionTool(t, ctx, limited, input)
	require.True(t, tooLarge.IsError)
	require.Contains(t, tooLarge.Content, "recording limit")
	require.Empty(t, tooLarge.Data)
	allowed := tools.WithReadAttachments(read, []string{".webm"}, size)
	got := runExecutionTool(t, ctx, allowed, input)
	require.False(t, got.IsError, got.Content)
	require.Len(t, got.Data, size)
	require.Equal(t, header, got.Data[:len(header)])
}

func TestExecutionProcessTurnAndInterruptedCommit(t *testing.T) {
	t.Setenv("ANGELA_TEST_CRASH_ON_COMMIT", "1")
	c := newGateTestCoordinator(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sess, err := c.sessions.Create(ctx, "execution process")
	require.NoError(t, err)
	c.permissions.SetMode(permission.ModeYolo)
	dir := c.cfg.WorkingDir()
	path := filepath.Join(dir, "fixture")
	require.NoError(t, os.WriteFile(path, []byte("initial"), 0o600))
	s := startExecutionTestWorker(t, ctx, c)
	palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
	model := newMockLanguageModel(t)
	calls := []fantasy.ToolCall{
		{Name: toolnames.LS, Input: `{}`},
		{Name: toolnames.LS, Input: `{}`},
		{Name: toolnames.Bash, Input: `{"command":"echo barrier","description":"check barrier"}`},
		{Name: toolnames.Read, Input: `{"file_path":"fixture"}`},
	}
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(executionCalls(calls...), nil)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil)
	resolved := resolvedAgent{ID: config.AgentCoder, FormalTools: palette, ActualTools: palette, Model: Model{Model: model}, MaxParallelToolCalls: 5}
	sa := NewSessionAgent(SessionAgentOptions{Sessions: c.sessions, Messages: c.messages})
	_, err = sa.Run(ctx, SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: "test"})
	require.NoError(t, err)
	msgs, err := c.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	var ids []string
	for _, msg := range msgs {
		for _, result := range msg.ToolResults() {
			require.False(t, result.IsError, result.Content)
			ids = append(ids, result.ToolCallID)
		}
	}
	require.Equal(t, []string{"0", "1", "2", "3"}, ids)
	require.NotZero(t, c.filetracker.LastReadTime(ctx, sess.ID, path))
	edit := fantasy.ToolCall{Name: toolnames.Edit, Input: `{"file_path":"fixture","old_string":"initial","new_string":"initial+one"}`}
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(executionCalls(edit), nil)
	_, err = sa.Run(ctx, SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: "edit"})
	require.NoError(t, err)
	updated, err := c.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Greater(t, len(updated), len(msgs))
	results := updated[len(updated)-1].ToolResults()
	require.Len(t, results, 1)
	require.Contains(t, results[0].Content, "uncertain")
	require.Zero(t, c.filetracker.LastReadTime(ctx, sess.ID, path))
	require.Eventually(t, func() bool { return s.State().Phase == shim.Unavailable }, 3*time.Second, time.Millisecond)
	require.NoError(t, s.Change(ctx, s.Generation(), sandbox.Policy{}, c.CheckExecutionIdle))
	require.Zero(t, c.filetracker.LastReadTime(ctx, sess.ID, path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "initial+one", string(data))
	svc := undo.NewService(c.messages, c.history, c.sessions, c.filetracker, c, dir, c.fileLocks, s)
	_, err = svc.Undo(ctx, sess.ID, updated[len(msgs)].ID)
	require.ErrorContains(t, err, "cannot undo")
	require.Equal(t, tools.MissingFileChangeMetadata, results[0].Metadata)
	remaining, err := c.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, remaining, len(updated))
}
