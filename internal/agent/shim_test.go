package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/hooks"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/undo"
)

type executionTestPeer struct {
	*shim.Peer
	generation uint64
}

func (p *executionTestPeer) Generation() uint64 { return p.generation }

// Use the real wire codec in both directions. In particular the worker
// cannot inherit the caller's context values or database by accident.
func connectExecution(t *testing.T, c *coordinator, store *config.ConfigStore) (*executionTestPeer, *ExecutionWorker) {
	t.Helper()
	parent := &executionTestPeer{generation: 1}
	child := &executionTestPeer{generation: 1}
	c.execution = NewExecutionClient(parent, c.permissions, c.history, c.filetracker)
	worker := NewExecutionWorker(child, store, lsp.NewManager(store, nil), mcp.NewClientSet(), nil)
	require.NoError(t, worker.initErr)
	pr, pw := io.Pipe()
	wr, ww := io.Pipe()
	parent.Peer = shim.NewPeer(pr, ww, func(ctx context.Context, method string, data []byte) ([]byte, error) {
		if strings.HasPrefix(method, "mcp.") {
			return c.mcpClients.WorkerEvent(ctx, method, data)
		}
		return c.execution.Handle(ctx, method, data)
	})
	child.Peer = shim.NewPeer(wr, pw, func(ctx context.Context, method string, data []byte) ([]byte, error) {
		if strings.HasPrefix(method, "mcp.") {
			return worker.clients.WorkerRequest(ctx, method, data)
		}
		return worker.Handle(ctx, method, data)
	})
	t.Cleanup(func() {
		_ = parent.Close()
		_ = child.Close()
	})
	return parent, worker
}

func executionPalette(t *testing.T, c *coordinator, agent config.Agent) []fantasy.AgentTool {
	t.Helper()
	palette, err := c.buildTools(agent, config.ActiveAgent{}, "frozen-model", 1)
	require.NoError(t, err)
	return palette
}

func executionTool(t *testing.T, palette []fantasy.AgentTool, name string) fantasy.AgentTool {
	t.Helper()
	for _, tool := range palette {
		if tool.Info().Name == name {
			return tool
		}
	}
	t.Fatalf("missing tool %q", name)
	return nil
}

func runExecutionTool(t *testing.T, ctx context.Context, tool fantasy.AgentTool, input string) fantasy.ToolResponse {
	t.Helper()
	response, err := tool.Run(ctx, fantasy.ToolCall{Name: tool.Info().Name, ID: "repeated", Input: input})
	require.NoError(t, err)
	return response
}

func TestExecutionProxyPaletteAndGeneration(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	agent := config.Agent{ID: "restricted", AllowedTools: &config.AllowedToolSet{Tools: []string{toolnames.Read, toolnames.Write, toolnames.AngelaInfo, toolnames.Bash}}}
	direct := executionPalette(t, c, agent)
	parent, worker := connectExecution(t, c, c.cfg)
	remote := executionPalette(t, c, agent)
	require.Len(t, remote, 4)
	for i, tool := range direct {
		require.Equal(t, tool.Info(), remote[i].Info())
	}
	read := executionTool(t, remote, toolnames.Read)
	require.True(t, read.Info().Parallel)
	c.cfg.Config().Options.AutoLSP = new(true)
	withLSP := executionPalette(t, c, agent)
	require.False(t, executionTool(t, withLSP, toolnames.Read).Info().Parallel)
	require.True(t, read.Info().Parallel, "the previous turn must retain its definition")
	opts := fantasy.ProviderOptions{anthropic.Name: &anthropic.ProviderOptions{}}
	read.SetProviderOptions(opts)
	require.Equal(t, opts, read.ProviderOptions())
	ctx := sessionCtx(t.Context())
	response, err := read.Run(ctx, bashCall(t, "exit 1"))
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "does not match")
	binding, err := bindingOf(read)
	require.NoError(t, err)
	binding.Schema[0]++
	_, err = findExecutionTool(remote, binding)
	require.ErrorContains(t, err, "changed")
	parent.generation++
	for _, tool := range remote {
		response = runExecutionTool(t, ctx, tool, `{}`)
		require.True(t, response.IsError)
		require.Contains(t, response.Content, errStaleTool.Error())
	}
	_, err = worker.run(ctx, executionRequest{Generation: parent.generation})
	require.ErrorIs(t, err, errStaleTool)
	require.Zero(t, c.execution.live.Len())
}

func TestExecutionProxyReadAndPlan(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	session, err := c.sessions.Create(ctx, "sandbox")
	require.NoError(t, err)
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, session.ID)
	// The worker needs the workspace configuration, not any model slots.
	cfg, err := config.Load(c.cfg.WorkingDir(), t.TempDir(), false)
	require.NoError(t, err)
	cfg.Config().Providers = nil
	cfg.Config().Permissions = &config.Permissions{Rules: []permission.Rule{
		{Tool: toolnames.Edit, Action: permission.RuleDeny, Pattern: "**/.env"},
	}}
	connectExecution(t, c, cfg)
	palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
	read := executionTool(t, palette, toolnames.Read)
	edit := executionTool(t, palette, toolnames.Edit)
	refused := runExecutionTool(t, ctx, edit, `{"file_path":".env","old_string":"a","new_string":"b"}`)
	require.True(t, refused.IsError)
	require.Contains(t, refused.Content, "denied by configuration", "a denied file must not even be opened for a preview")
	path := filepath.Join(cfg.WorkingDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o600))
	const input = `{"file_path":"file","old_string":"before","new_string":"after"}`
	unread := runExecutionTool(t, ctx, edit, input)
	require.True(t, unread.IsError)
	require.Contains(t, unread.Content, "must read")
	response := runExecutionTool(t, ctx, read, `{"file_path":"file"}`)
	require.False(t, response.IsError, response.Content)
	require.NotZero(t, c.filetracker.LastReadTime(ctx, session.ID, path))
	c.permissions.SetMode(permission.ModeManual)
	events := c.permissions.Subscribe(ctx)
	type result struct {
		response fantasy.ToolResponse
		err      error
	}
	for _, race := range []bool{true, false} {
		if !race {
			require.NoError(t, os.WriteFile(path, []byte("before"), 0o600))
			runExecutionTool(t, ctx, read, `{"file_path":"file"}`)
		}
		done := make(chan result, 1)
		go func() {
			resp, runErr := edit.Run(ctx, fantasy.ToolCall{Name: toolnames.Edit, ID: "repeated", Input: input})
			done <- result{resp, runErr}
		}()
		select {
		case event := <-events:
			prompt := event.Payload
			require.Equal(t, "repeated", prompt.ToolCallID)
			require.Equal(t, session.ID, prompt.SessionID)
			require.Equal(t, tools.EditPermissionsParams{FilePath: path, OldContent: "before", NewContent: "after"}, prompt.Params)
			if race {
				require.NoError(t, os.WriteFile(path, []byte("other"), 0o600))
			}
			require.True(t, c.permissions.Grant(prompt))
		case got := <-done:
			t.Fatalf("expected a prompt, got %v (%v)", got.response, got.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		got := <-done
		require.NoError(t, got.err)
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		if race {
			require.True(t, got.response.IsError)
			require.Contains(t, got.response.Content, "changed after the preview")
			require.Equal(t, "other", string(content))
			_, err := c.history.GetByPathAndSession(ctx, path, session.ID)
			require.Error(t, err)
		} else {
			require.False(t, got.response.IsError, got.response.Content)
			require.Equal(t, "after", string(content))
			latest, err := c.history.GetByPathAndSession(ctx, path, session.ID)
			require.NoError(t, err)
			require.Equal(t, "after", latest.Content)
		}
	}
	require.Zero(t, c.execution.live.Len())
}

type cancelOnCommitTracker struct {
	filetracker.Service
	cancel context.CancelFunc
}

func (s cancelOnCommitTracker) RecordRead(ctx context.Context, sessionID, path string) {
	// Cancel before the parent acknowledges the write to the worker.
	s.cancel()
	s.Service.RecordRead(ctx, sessionID, path)
}

func TestExecutionProxyCommittedWriteSurvivesCancellation(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	session, err := c.sessions.Create(t.Context(), "sandbox")
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, session.ID)
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.filetracker = cancelOnCommitTracker{c.filetracker, cancel}

	// Separate directories expose accidental local execution. The parent
	// must record the effective write, not the model's original input.
	cfg, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	c.cfg.Config().Hooks = map[string][]config.HookConfig{hooks.EventPreToolUse: {
		{Matcher: "^" + toolnames.Write + "$", Command: `echo '{"updated_input":{"file_path":"rewritten","content":"worker content"}}'`},
	}}
	connectExecution(t, c, cfg)
	palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
	write := executionTool(t, palette, toolnames.Write)
	resp := runExecutionTool(t, writeCtx, write, `{"file_path":"original","content":"model content"}`)
	require.ErrorIs(t, writeCtx.Err(), context.Canceled)
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "successfully written")
	path := filepath.Join(cfg.WorkingDir(), "rewritten")
	require.Equal(t, []tools.FileChange{{Path: path, NewContent: "worker content", Created: true}},
		tools.DecodeFileChanges(toolnames.Write, `{"file_path":"original","content":"model content"}`, resp.Metadata))
	latest, err := c.history.GetByPathAndSession(ctx, path, session.ID)
	require.NoError(t, err)
	require.Equal(t, "worker content", latest.Content)
	require.NotZero(t, c.filetracker.LastReadTime(ctx, session.ID, path))
	require.NoFileExists(t, filepath.Join(c.cfg.WorkingDir(), "rewritten"))
	require.NoFileExists(t, filepath.Join(cfg.WorkingDir(), "original"))
	bash := executionTool(t, palette, toolnames.Bash)
	resp = runExecutionTool(t, ctx, bash, `{"command":"test -f rewritten && echo worker-only","description":"Check worker file"}`)
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "worker-only")
	require.Zero(t, c.execution.live.Len())
}

func TestExecutionProxyUndoHookWrites(t *testing.T) {
	for _, tc := range []struct {
		name, command, content string
		redirected             bool
	}{
		{"denied", `echo denied >&2; exit 2`, "next", false},
		{"unchanged", `echo '{"context":"checked"}'`, "keep me", false},
		{"redirected", `echo '{"updated_input":{"file_path":"other","content":"actual"}}'`, "next", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newGateTestCoordinator(t, true)
			c.permissions.SetMode(permission.ModeAutoAcceptEdits)
			sess, err := c.sessions.Create(t.Context(), "undo")
			require.NoError(t, err)
			ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, sess.ID)
			worker := startExecutionTestWorker(t, ctx, c)
			write := func(content string) fantasy.ToolResponse {
				t.Helper()
				palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
				input, err := json.Marshal(tools.WriteParams{FilePath: "fixture", Content: content})
				require.NoError(t, err)
				resp := runExecutionTool(t, ctx, executionTool(t, palette, toolnames.Write), string(input))
				for _, msg := range []message.CreateMessageParams{
					{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "write"}}},
					{Role: message.Assistant, Parts: []message.ContentPart{message.ToolCall{ID: "repeated", Name: toolnames.Write, Input: string(input), Finished: true}}},
					{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "repeated", Name: toolnames.Write, Metadata: resp.Metadata, Content: resp.Content, IsError: resp.IsError}}},
				} {
					_, err := c.messages.Create(ctx, sess.ID, msg)
					require.NoError(t, err)
				}
				return resp
			}
			require.False(t, write("keep me").IsError)
			c.cfg.Config().Hooks = map[string][]config.HookConfig{hooks.EventPreToolUse: {{Matcher: "^" + toolnames.Write + "$", Command: tc.command}}}
			resp := write(tc.content)
			require.Equal(t, !tc.redirected, resp.IsError, resp.Content)
			require.Contains(t, resp.Metadata, `"hook"`)
			dir := c.cfg.WorkingDir()
			other := filepath.Join(dir, "other")
			svc := undo.NewService(c.messages, c.history, c.sessions, c.filetracker, c, dir, c.fileLocks, worker)
			preview, err := svc.Preview(ctx, sess.ID)
			require.NoError(t, err)
			require.Empty(t, preview.Revert)
			if tc.redirected {
				require.Equal(t, []string{other}, preview.Delete)
				require.FileExists(t, other)
			} else {
				require.Empty(t, preview.Delete)
			}
			result, err := svc.Undo(ctx, sess.ID, preview.CutMessageID)
			require.NoError(t, err)
			require.Equal(t, preview.Delete, result.Deleted)
			require.Empty(t, result.Reverted)
			got, err := os.ReadFile(filepath.Join(dir, "fixture"))
			require.NoError(t, err)
			require.Equal(t, "keep me", string(got))
			require.NoFileExists(t, other)
		})
	}
}

func TestExecutionProxyLargeEditMetadata(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	c.permissions.SetMode(permission.ModeAutoAcceptEdits)
	sess, err := c.sessions.Create(t.Context(), "large edit")
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, sess.ID)
	worker := startExecutionTestWorker(t, ctx, c)
	path := filepath.Join(c.cfg.WorkingDir(), "fixture")
	// NOTE: The raw commit fits in one message, but the JSON-escaped file
	// versions exceed the message limit even for this one-word change.
	suffix := "\na\nb\nc\nd\n" + strings.Repeat(strings.Repeat("<", 1023)+"\n", 6*1024)
	before := "original" + suffix
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	c.filetracker.RecordRead(ctx, sess.ID, path)
	editCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.execution.tracker = cancelOnCommitTracker{c.filetracker, cancel}
	edit := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Edit)
	const input = `{"file_path":"fixture","old_string":"original","new_string":"changed"}`
	resp := runExecutionTool(t, editCtx, edit, input)
	require.ErrorIs(t, editCtx.Err(), context.Canceled)
	require.False(t, resp.StopTurn, resp.Content)
	require.False(t, resp.IsError, resp.Content)
	require.Empty(t, resp.Data)
	require.Greater(t, len(resp.Metadata), 64<<20)
	changes := tools.DecodeFileChanges(toolnames.Edit, input, resp.Metadata)
	require.Len(t, changes, 1)
	require.Equal(t, path, changes[0].Path)
	require.False(t, changes[0].Created)
	require.True(t, changes[0].OldContent == before)
	require.True(t, changes[0].NewContent == "changed"+suffix)
	latest, err := c.history.GetByPathAndSession(ctx, path, sess.ID)
	require.NoError(t, err)
	require.True(t, latest.Content == changes[0].NewContent)

	for _, msg := range []message.CreateMessageParams{
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "Change word"}}},
		{Role: message.Assistant, Parts: []message.ContentPart{message.ToolCall{ID: "repeated", Name: toolnames.Edit, Input: input, Finished: true}}},
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "repeated", Name: toolnames.Edit, Metadata: resp.Metadata, Content: resp.Content}}},
	} {
		_, err := c.messages.Create(ctx, sess.ID, msg)
		require.NoError(t, err)
	}
	svc := undo.NewService(c.messages, c.history, c.sessions, c.filetracker, c, c.cfg.WorkingDir(), c.fileLocks, worker)
	preview, err := svc.Preview(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, []string{path}, preview.Revert)
	result, err := svc.Undo(ctx, sess.ID, preview.CutMessageID)
	require.NoError(t, err)
	require.Equal(t, []string{path}, result.Reverted)
	require.Equal(t, 3, result.MessageCount)
	restored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, string(restored) == before)
}

func TestExecutionProxyDisconnectBeforeDispatch(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	parent, _ := connectExecution(t, c, c.cfg)
	write := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Write)
	require.NoError(t, parent.Close())
	resp := runExecutionTool(t, sessionCtx(t.Context()), write, `{"file_path":"fixture","content":"new"}`)
	require.True(t, resp.IsError)
	require.Empty(t, resp.Metadata, "an unsent request must not block Undo")
	require.NoFileExists(t, filepath.Join(c.cfg.WorkingDir(), "fixture"))
}

type failedWriteHistory struct {
	history.Service
}

func (failedWriteHistory) Create(context.Context, string, string, string) (history.File, error) {
	return history.File{}, io.ErrUnexpectedEOF
}

func TestExecutionProxyUnrecordedWriteBlocksUndo(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	sess, err := c.sessions.Create(t.Context(), "unrecorded write")
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, sess.ID)
	connectExecution(t, c, c.cfg)
	c.execution.history = failedWriteHistory{c.history}
	write := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Write)
	resp := runExecutionTool(t, ctx, write, `{"file_path":"fixture","content":"new"}`)

	path := filepath.Join(c.cfg.WorkingDir(), "fixture")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	require.True(t, resp.StopTurn, resp.Content)
	require.Contains(t, resp.Content, "history was not confirmed for: "+path)
	require.Equal(t, tools.MissingFileChangeMetadata, resp.Metadata)
	require.Zero(t, c.filetracker.LastReadTime(ctx, sess.ID, path))
}

func TestExecutionProxyDisconnectBeforeCommitAck(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	sess, err := c.sessions.Create(t.Context(), "interrupted edit")
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, sess.ID)
	parent, _ := connectExecution(t, c, c.cfg)
	palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
	path := filepath.Join(c.cfg.WorkingDir(), "fixture")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
	c.filetracker.RecordRead(ctx, sess.ID, path)
	c.execution.tracker = cancelOnCommitTracker{c.filetracker, func() { _ = parent.Close() }}
	edit := executionTool(t, palette, toolnames.Edit)
	resp := runExecutionTool(t, ctx, edit, `{"file_path":"fixture","old_string":"original","new_string":"original+one"}`)
	require.True(t, resp.StopTurn, resp.Content)
	require.Contains(t, resp.Content, "uncertain")
	require.Equal(t, tools.MissingFileChangeMetadata, resp.Metadata)
	require.Empty(t, tools.DecodeFileChanges(toolnames.Edit, `{"file_path":"fixture"}`, resp.Metadata))
	require.Zero(t, c.filetracker.LastReadTime(ctx, sess.ID, path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original+one", string(data))
	require.Zero(t, c.execution.live.Len())
}

func TestExecutionProxyCommitSequence(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	ctx := t.Context()
	sess, err := c.sessions.Create(ctx, "commit sequence")
	require.NoError(t, err)
	parent, _ := connectExecution(t, c, c.cfg)
	live := &liveToolCall{generation: parent.generation, sessionID: sess.ID, binding: toolBinding{Name: toolnames.Write}}
	c.execution.live.Set("call", live)
	req := commitRequest{Sequence: 1, ID: "call", SessionID: sess.ID, Path: "fixture", After: []byte("one")}
	require.NoError(t, c.execution.committed(ctx, req))
	require.ErrorIs(t, c.execution.committed(ctx, req), errInvalidCallback)
	req.Sequence = 3
	require.ErrorIs(t, c.execution.committed(ctx, req), errInvalidCallback)
	require.NotZero(t, c.filetracker.LastReadTime(ctx, sess.ID, req.Path))
	response := c.execution.interruptedWrite(ctx, sess.ID, executionResult{}, io.ErrUnexpectedEOF)
	require.True(t, response.StopTurn)
	require.Contains(t, response.Content, "uncertain")
	require.Zero(t, c.filetracker.LastReadTime(ctx, sess.ID, req.Path))
}

func TestExecutionProxyReadCapabilitiesAndSkills(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	c.skillTracker = skills.NewTracker(skills.DiscoverBuiltin())
	connectExecution(t, c, c.cfg)
	read := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Read)
	ctx := context.WithValue(sessionCtx(t.Context()), tools.ModelNameContextKey, "turn-model")
	data := []byte("%PDF-1.7\n\xff\x00\n%%EOF")
	require.NoError(t, os.WriteFile(filepath.Join(c.cfg.WorkingDir(), "report.pdf"), data, 0o600))
	const input = `{"file_path":"report.pdf"}`
	denied := runExecutionTool(t, ctx, read, input)
	require.True(t, denied.IsError)
	require.Contains(t, denied.Content, "turn-model")
	pdf := tools.WithReadAttachments(read, []string{".pdf"}, 0)
	got := runExecutionTool(t, ctx, pdf, input)
	require.False(t, got.IsError, got.Content)
	require.Equal(t, "application/pdf", got.MediaType)
	require.Equal(t, data, got.Data)
	params := tools.ReadParams{FilePath: skills.BuiltinPrefix + "jq/SKILL.md"}
	body, err := json.Marshal(params)
	require.NoError(t, err)
	got = runExecutionTool(t, ctx, read, string(body))
	require.False(t, got.IsError, got.Content)
	require.Equal(t, []string{"jq"}, c.skillTracker.LoadedNames("s1"))
	_, full := tools.SkillReadFromMetadata(got.Metadata)
	require.Equal(t, &params, full)
}

func TestExecutionBuiltinsStayWithTurn(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	store, err := config.NewExecutionStore(c.cfg.ExecutionSettings())
	require.NoError(t, err)
	_, worker := connectExecution(t, c, store)
	agent := c.cfg.Config().Agents[config.AgentCoder]
	ctx := sessionCtx(t.Context())
	read := func(palette []fantasy.AgentTool, parallel bool) {
		t.Helper()
		tool := executionTool(t, palette, toolnames.Read)
		require.Equal(t, parallel, tool.Info().Parallel)
		got := runExecutionTool(t, ctx, tool, `{"file_path":"angela://skills/jq/SKILL.md"}`)
		require.False(t, got.IsError, got.Content)
	}

	before := executionPalette(t, c, agent)
	read(before, true)
	c.cfg.Config().Options.AutoLSP = new(true)
	require.NoError(t, store.Install(c.cfg.ExecutionSettings()))
	read(before, true)
	after := executionPalette(t, c, agent)
	read(after, false)
	// NOTE: A cached tool cannot be the only copy of the turn's settings.
	worker.ResetTools()
	read(before, true)
	read(after, false)
}

func TestExecutionLimitsStayWithTurn(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	c.cfg.Config().Tools.Ls.MaxItems = new(1)
	store, err := config.NewExecutionStore(c.cfg.ExecutionSettings())
	require.NoError(t, err)
	connectExecution(t, c, store)
	dir := filepath.Join(c.cfg.WorkingDir(), "items")
	require.NoError(t, os.Mkdir(dir, 0o700))
	for _, name := range []string{"first", "second"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	agent := c.cfg.Config().Agents[config.AgentCoder]
	before := executionTool(t, executionPalette(t, c, agent), toolnames.LS)
	// NOTE: LS has the same schema despite the change in its limits.
	c.cfg.Config().Tools.Ls.MaxItems = new(100)
	require.NoError(t, store.Install(c.cfg.ExecutionSettings()))
	after := executionTool(t, executionPalette(t, c, agent), toolnames.LS)
	check := func(tool fantasy.AgentTool, files int) {
		t.Helper()
		got := runExecutionTool(t, sessionCtx(t.Context()), tool, `{"path":"items"}`)
		require.False(t, got.IsError, got.Content)
		var meta tools.LSResponseMetadata
		require.NoError(t, json.Unmarshal([]byte(got.Metadata), &meta))
		require.Equal(t, files, meta.NumberOfFiles, got.Content)
	}
	check(before, 1)
	check(after, 2)
	check(before, 1)
}

func TestExecutionHooksStayWithTurn(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	worker, err := config.NewExecutionStore(c.cfg.ExecutionSettings())
	require.NoError(t, err)
	connectExecution(t, c, worker)
	agent := config.Agent{ID: "branch", Mode: config.AgentModeBranch, AllowedTools: &config.AllowedToolSet{Tools: []string{toolnames.Read}}}
	ctx := sessionCtx(t.Context())
	inputs := map[string]string{
		toolnames.Read:          `{"file_path":"angela://skills/jq/SKILL.md"}`,
		toolnames.ProposalWrite: `{"content":"proposal"}`,
	}
	before := executionPalette(t, c, agent)
	c.cfg.Config().Hooks = map[string][]config.HookConfig{hooks.EventPreToolUse: {{Command: "echo new-hook >&2; exit 49"}}}
	require.NoError(t, worker.Install(c.cfg.ExecutionSettings()))
	for name, input := range inputs {
		got := runExecutionTool(t, ctx, executionTool(t, before, name), input)
		require.False(t, got.IsError, got.Content)
	}

	after := executionPalette(t, c, agent)
	c.cfg.Config().Hooks = nil
	require.NoError(t, worker.Install(c.cfg.ExecutionSettings()))
	for name, input := range inputs {
		got := runExecutionTool(t, ctx, executionTool(t, after, name), input)
		require.True(t, got.StopTurn, got.Content)
		require.Contains(t, got.Content, "new-hook")
	}
}

type dropJobReply struct {
	*executionTestPeer
}

func (p dropJobReply) Call(ctx context.Context, method string, body []byte) ([]byte, error) {
	reply, err := p.executionTestPeer.Call(ctx, method, body)
	if method == "tool.run" && err == nil {
		return nil, io.ErrUnexpectedEOF
	}
	return reply, err
}

func TestExecutionProxyJobOutput(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	parent, _ := connectExecution(t, c, c.cfg)
	palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
	tool := executionTool(t, palette, toolnames.JobOutput)
	ctx := sessionCtx(t.Context())
	manager := shell.GetBackgroundShellManager()
	owner := tools.GetSessionFromContext(ctx)
	job, err := manager.Start(t.Context(), owner, t.TempDir(), nil, "echo done", "")
	require.NoError(t, err)
	t.Cleanup(func() { manager.Kill(job.ID, owner) })
	input, err := json.Marshal(tools.JobOutputParams{ShellID: job.ID, Wait: true})
	require.NoError(t, err)

	c.execution.client = dropJobReply{parent}
	lost := runExecutionTool(t, ctx, tool, string(input))
	require.True(t, lost.IsError)
	require.Contains(t, lost.Content, io.ErrUnexpectedEOF.Error())
	_, pending := manager.Get(job.ID, owner)
	require.True(t, pending, "failed delivery must not consume a job")

	c.execution.client = parent
	got := runExecutionTool(t, ctx, tool, string(input))
	require.False(t, got.IsError, got.Content)
	require.Equal(t, "Status: completed\n\ndone\n", got.Content)
	_, pending = manager.Get(job.ID, owner)
	require.False(t, pending, "successful delivery must release the job")
}

func TestExecutionProxyParentHooksAndSpill(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	cfg, err := config.Load(c.cfg.WorkingDir(), t.TempDir(), false)
	require.NoError(t, err)
	c.cfg.Config().Hooks = map[string][]config.HookConfig{hooks.EventPreToolUse: {
		{Matcher: "^" + toolnames.ProposalWrite + "$", Command: `echo '{"updated_input":{"content":"worker rewrite"},"context":"hook context"}'`},
		{Matcher: "^" + toolnames.Read + "$", Command: `echo blocked >&2; exit 49`},
	}}
	connectExecution(t, c, cfg)
	agent := config.Agent{ID: "branch", Mode: config.AgentModeBranch, AllowedTools: &config.AllowedToolSet{Tools: []string{toolnames.Read}}}
	palette := executionPalette(t, c, agent)
	ctx := sessionCtx(t.Context())
	got := runExecutionTool(t, ctx, executionTool(t, palette, toolnames.ProposalWrite), `{"content":"original"}`)
	require.False(t, got.IsError, got.Content)
	require.Contains(t, got.Content, "hook context")
	require.Contains(t, got.Metadata, `"input_rewrite":true`)
	doc, ok := c.proposals.Get("s1")
	require.True(t, ok)
	require.Equal(t, "worker rewrite", doc)
	got = runExecutionTool(t, ctx, executionTool(t, palette, toolnames.Read), `{"file_path":"absent"}`)
	require.True(t, got.StopTurn)
	require.Contains(t, got.Content, "blocked")
	turn := c.bindExecution("branch", 1, "")
	content := strings.Repeat("a", tools.MaxOutputLength+1)
	inner, _ := newFakeTool(t, toolnames.AngelaInfo, fantasy.NewTextResponse(content))
	wrapped := turn.parentTools([]fantasy.AgentTool{inner}, nil)
	got = runExecutionTool(t, ctx, wrapped[0], `{}`)
	require.Contains(t, got.Content, ToolOutputRoot(cfg.Config().Options.DataDirectory))
	saved, err := filepath.Glob(filepath.Join(ToolOutputRoot(cfg.Config().Options.DataDirectory), "s1", "output-*.txt"))
	require.NoError(t, err)
	require.Len(t, saved, 1)
	data, err := os.ReadFile(saved[0])
	require.NoError(t, err)
	require.Equal(t, content, string(data))
}

func TestExecutionProxyImagePaths(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	parent, _ := connectExecution(t, c, c.cfg)
	data := []byte("\x89PNG\r\n\x1a\n")
	require.NoError(t, os.WriteFile(filepath.Join(c.cfg.WorkingDir(), "source.png"), data, 0o600))
	other := t.TempDir()
	read := c.bindExecution("coder", 0, "").imageReader(other)
	source, err := read(t.Context(), "source.png")
	require.NoError(t, err)
	require.Equal(t, "image/png", source.MIMEType)
	require.Equal(t, data, source.Data)
	escape := filepath.Join(other, "outside.png")
	require.NoError(t, os.WriteFile(escape, data, 0o600))
	_, err = read(t.Context(), escape)
	require.ErrorContains(t, err, "outside the working directory")
	parent.generation++
	_, err = read(t.Context(), "source.png")
	require.ErrorIs(t, err, errStaleTool)
}

type pausedReadTracker struct {
	filetracker.Service
	started chan struct{}
	resume  chan struct{}
}

func (s pausedReadTracker) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	close(s.started)
	select {
	case <-s.resume:
	case <-ctx.Done():
		return time.Time{}
	}
	return s.Service.LastReadTime(ctx, sessionID, path)
}

func TestExecutionProxyPermissionChangeDuringPlan(t *testing.T) {
	t.Run("before invalidation", func(t *testing.T) { testPermissionChangeDuringPlan(t, false) })
	t.Run("after invalidation", func(t *testing.T) { testPermissionChangeDuringPlan(t, true) })
}

func testPermissionChangeDuringPlan(t *testing.T, notify bool) {
	t.Helper()
	c := newGateTestCoordinator(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sess, err := c.sessions.Create(ctx, "permission revision")
	require.NoError(t, err)
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, sess.ID)
	path := filepath.Join(c.cfg.WorkingDir(), "sample")
	require.NoError(t, os.WriteFile(path, []byte("initial"), 0o600))
	tracker := pausedReadTracker{c.filetracker, make(chan struct{}), make(chan struct{})}
	tracker.RecordRead(ctx, sess.ID, path)
	c.filetracker = tracker
	c.permissions.SetSessionUnattended(sess.ID, true)
	c.permissions.SetMode(permission.ModeYolo)
	_, worker := connectExecution(t, c, c.cfg)
	edit := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Edit)
	done := make(chan fantasy.ToolResponse, 1)
	go func() {
		resp, _ := edit.Run(ctx, fantasy.ToolCall{ID: "edit", Name: toolnames.Edit, Input: `{"file_path":"sample","old_string":"initial","new_string":"modified"}`})
		done <- resp
	}()
	select {
	case <-tracker.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !notify {
		permission.OnWorkerRevision(c.permissions, nil)
	}
	c.permissions.SetMode(permission.ModeManual)
	if notify {
		revision := permission.SnapshotForWorker(c.permissions, sess.ID).Revision
		require.Eventually(t, func() bool { return worker.revision.Load() == revision }, 3*time.Second, time.Millisecond)
		worker.observeRevision(revision - 1)
	}
	close(tracker.resume)
	resp := <-done
	require.True(t, resp.IsError, resp.Content)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "initial", string(content))
}

func TestExecutionProxyConcurrentCallScope(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	t.Setenv("ANGELA_DEEPSEEK_API_KEY", "model-only-secret")
	_, worker := connectExecution(t, c, c.cfg)
	c.permissions.SetMode(permission.ModeManual)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	write := executionTool(t, executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder]), toolnames.Write)
	events := c.permissions.Subscribe(ctx)
	done := make(chan fantasy.ToolResponse, 2)
	for _, id := range []string{"first", "second"} {
		go func() {
			call := fantasy.ToolCall{ID: "same-model-id", Name: toolnames.Write, Input: `{"file_path":"new","content":"pending"}`}
			resp, _ := write.Run(context.WithValue(ctx, tools.SessionIDContextKey, id), call)
			done <- resp
		}()
	}
	var prompts []permission.PermissionRequest
	for range 2 {
		select {
		case ev := <-events:
			prompts = append(prompts, ev.Payload)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.Equal(t, 2, c.execution.live.Len())
	var expired lastReadRequest
	for id, live := range c.execution.live.Seq2() {
		require.NotEqual(t, live.callID, id)
		settings, err := worker.client.Call(ctx, "tool.builtins", []byte(id))
		require.NoError(t, err)
		require.False(t, strings.Contains(string(settings), "model-only-secret"))
		expired = lastReadRequest{ID: id, SessionID: live.sessionID, Path: "new"}
		for _, p := range []permission.WorkerPrompt{
			{SessionID: "wrong", ToolCallID: live.callID, ToolName: toolnames.Write},
			{SessionID: live.sessionID, ToolCallID: "wrong", ToolName: toolnames.Write},
			{SessionID: live.sessionID, ToolCallID: live.callID, ToolName: toolnames.Edit},
		} {
			err := worker.client.Request(ctx, "tool.prompt", promptRequest{ID: id, Prompt: p}, nil)
			require.ErrorContains(t, err, errInvalidCallback.Error())
		}
	}
	for _, p := range prompts {
		require.True(t, c.permissions.Deny(p))
		require.True(t, (<-done).StopTurn)
	}
	require.Zero(t, c.execution.live.Len())
	_, err := worker.client.Call(ctx, "tool.builtins", []byte(expired.ID))
	require.ErrorContains(t, err, errInvalidCallback.Error())
	require.ErrorContains(t, worker.client.Request(ctx, "tool.lastRead", expired, nil), errInvalidCallback.Error())
	require.ErrorContains(t, worker.client.Request(ctx, "tool.run", nil, nil), "unknown tool callback")
}

func TestExecutionProxyMCPBinding(t *testing.T) {
	c := newGateTestCoordinator(t, true)
	server := sdk.NewServer(&sdk.Implementation{Name: "docs"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "lookup_entry"}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "found"}}}, nil, nil
	})
	srv := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, nil))
	t.Cleanup(srv.Close)
	settings := config.MCPs{"team_docs": {Type: config.MCPHttp, URL: srv.URL}}
	c.cfg.AddRuntimeMCP(settings)
	cfg, err := config.Load(c.cfg.WorkingDir(), t.TempDir(), false)
	require.NoError(t, err)
	cfg.AddRuntimeMCP(settings)
	parent, worker := connectExecution(t, c, cfg)
	ctx, cancel := context.WithTimeout(sessionCtx(t.Context()), 10*time.Second)
	defer cancel()
	worker.clients.ServeWorker(ctx, worker.client, cfg)
	c.mcpClients.UseWorker(parent)
	t.Cleanup(func() {
		_ = c.mcpClients.Close(context.Background())
		_ = worker.clients.Close(context.Background())
	})
	c.mcpClients.Initialize(ctx, c.cfg)
	require.NoError(t, c.mcpClients.WaitForInit(ctx))
	agent := config.Agent{ID: "research", AllowedMCP: &config.AllowedMCPSet{Servers: map[string][]string{"team_docs": {"lookup_entry"}}}}
	palette := executionPalette(t, c, agent)
	require.Len(t, palette, 1)
	tool := palette[0]
	id := tool.(tools.MCPIdentity)
	require.Equal(t, "team_docs", id.MCP())
	require.Equal(t, "lookup_entry", id.MCPToolName())
	resp := runExecutionTool(t, ctx, tool, `{}`)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, "found", resp.Content)
	actual := tools.GetMCPTools(cfg, cfg.WorkingDir(), worker.clients)[0]
	binding, err := bindingOf(actual)
	require.NoError(t, err)
	require.NotEmpty(t, binding.SourceID)
	other := binding
	other.Server, other.MCPTool = "team", "docs_lookup_entry"
	_, err = findExecutionTool([]fantasy.AgentTool{actual}, other)
	require.Error(t, err)
	binding.SourceID = "replaced"
	_, err = findExecutionTool([]fantasy.AgentTool{actual}, binding)
	require.Error(t, err)
}
