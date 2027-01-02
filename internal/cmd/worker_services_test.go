package cmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/editorcontext"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/vscodemcp/vscodemcptest"
	"github.com/NaturalSelect/angela/internal/workspace"
)

const workerFixtureURI = "fixture://access"

func TestWorkerServiceHelper(t *testing.T) {
	args := flag.Args()
	if len(args) != 3 || args[0] != "worker-service" {
		return
	}
	path := args[2]
	switch args[1] {
	case "mcp":
		instance := rand.Text()
		server := mcp.NewServer(&mcp.Implementation{Name: "fixture"}, nil)
		server.AddResource(&mcp.Resource{Name: "access", URI: workerFixtureURI}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			_, err := os.ReadFile(path)
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: workerFixtureURI, Text: fmt.Sprintf("%s:%t", instance, err == nil)}}}, nil
		})
		require.NoError(t, server.Run(t.Context(), &mcp.StdioTransport{}))
	case "lsp", "diagnostics":
		serveWorkerLanguageFixture(t, path, args[1] == "diagnostics")
	}
}

func serveWorkerLanguageFixture(t *testing.T, path string, diagnosticsOnly bool) {
	t.Helper()
	codec := jsonrpc2.VSCodeObjectCodec{}
	input := bufio.NewReader(os.Stdin)
	_, readErr := os.ReadFile(path)
	for {
		var msg struct {
			ID     json.RawMessage
			Method string
			Result protocol.ApplyWorkspaceEditResult
		}
		require.NoError(t, codec.ReadObject(input, &msg))
		switch msg.Method {
		case "initialized":
			if diagnosticsOnly {
				params := protocol.PublishDiagnosticsParams{
					URI: protocol.URIFromPath(path),
					Diagnostics: []protocol.Diagnostic{
						{Severity: protocol.SeverityError, Message: "initial error"},
						{Severity: protocol.SeverityWarning, Message: "initial warning"},
						{Message: "severity omitted"},
					},
				}
				require.NoError(t, codec.WriteObject(os.Stdout, map[string]any{
					"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": params,
				}))
				continue
			}
			edit := protocol.WorkspaceEdit{Changes: map[protocol.DocumentURI][]protocol.TextEdit{
				protocol.URIFromPath(path): {{NewText: "+"}},
			}}
			require.NoError(t, codec.WriteObject(os.Stdout, map[string]any{
				"jsonrpc": "2.0", "method": "workspace/applyEdit", "id": 42, "params": protocol.ApplyWorkspaceEditParams{Edit: edit},
			}))
		case "":
			require.Equal(t, "42", string(msg.ID))
			result := fmt.Sprintf("read=%t applied=%t", readErr == nil, msg.Result.Applied)
			require.NoError(t, os.WriteFile("lsp-result", []byte(result), 0o600))
		case "exit":
			return
		default:
			if msg.ID != nil {
				var result any
				if msg.Method == "initialize" {
					result = protocol.InitializeResult{}
				}
				require.NoError(t, codec.WriteObject(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result}))
			}
		}
	}
}

// NOTE: Services can report ready before their startup requests return.
// Only retry a refusal that precedes the start of the switch.
func changeSandboxWhenIdle(t *testing.T, ctx context.Context, ws *workspace.AppWorkspace, generation uint64, policy sandbox.Policy) shim.State {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for {
		next, err := ws.ChangeSandbox(ctx, generation, policy)
		if !errors.Is(err, shim.ErrActiveOperations) {
			require.NoError(t, err)
			return next
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for worker generation %d to become idle: %v", generation, err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestWorkerLanguageServerLogging(t *testing.T) {
	if sandbox.CurrentStatus(true).Backend == sandbox.BackendNone {
		t.Skip("platform has no execution worker")
	}
	isolateSessionEnv(t)
	project := t.TempDir()
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("cwd", project))
	settings, err := json.Marshal(map[string]config.LSPs{"lsp": {"log-fixture": {
		Command: filepath.Join(project, "absent-executable"), FileTypes: []string{"fixture"},
	}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.GlobalConfig(), settings, 0o600))
	writeModelsFixtureConfig(t, project)
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NoError(t, ws.MCPWaitForInit(t.Context()))
	logs, err := os.CreateTemp(t.TempDir(), "worker-log")
	require.NoError(t, err)
	defer logs.Close()
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	// NOTE: A new worker picks up the parent's current log level.
	changeSandboxWhenIdle(t, t.Context(), ws, ws.SandboxState().Generation, sandbox.Policy{})
	ws.LSPStart(t.Context(), filepath.Join(project, "file.fixture"))
	data, err := os.ReadFile(logs.Name())
	require.NoError(t, err)
	require.Contains(t, string(data), "log-fixture")
	require.Contains(t, string(data), `"level":"ERROR"`)
	require.Contains(t, string(data), `"level":"DEBUG"`)
	require.NotContains(t, string(data), "absent-executable")
}

func TestInteractiveWorkerInitialDiagnostics(t *testing.T) {
	if sandbox.CurrentStatus(true).Backend == sandbox.BackendNone {
		t.Skip("platform has no execution worker")
	}
	isolateSessionEnv(t)
	project := t.TempDir()
	path := filepath.Join(project, "test.fixture")
	require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o600))
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := newSetupWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("cwd", project))
	require.NoError(t, cmd.Flags().Set("sandbox", "false"))
	const name = "early-diagnostics"
	settings, err := json.Marshal(map[string]config.LSPs{"lsp": {name: {
		Command: exe, Args: []string{"-test.run=^TestWorkerServiceHelper$", "--", "worker-service", "diagnostics", path},
		FileTypes: []string{"fixture"}, Timeout: 5,
	}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.GlobalConfig(), settings, 0o600))
	writeModelsFixtureConfig(t, project)
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NotNil(t, ws.App().Worker)

	ws.LSPStart(t.Context(), path)
	require.Equal(t, lsp.StateReady, ws.LSPGetStates()[name].State)
	require.Equal(t, 3, ws.LSPGetStates()[name].DiagnosticCount)
	require.Equal(t, lsp.DiagnosticCounts{Error: 1, Warning: 1}, ws.LSPGetDiagnosticCounts(name))
	require.NoError(t, ws.MCPWaitForInit(t.Context()))
	changeSandboxWhenIdle(t, t.Context(), ws, ws.SandboxState().Generation, sandbox.Policy{})
	require.Eventually(t, func() bool {
		return ws.LSPGetStates()[name].State == lsp.StateReady && ws.LSPGetStates()[name].DiagnosticCount == 3
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, lsp.DiagnosticCounts{Error: 1, Warning: 1}, ws.LSPGetDiagnosticCounts(name))
	ws.LSPStopAll(t.Context())
	// NOTE: A delayed startup request must not undo an explicit stop.
	require.NoError(t, ws.App().Worker.Request(t.Context(), "lsp.track", map[string]string{name: path}, nil))
	require.Equal(t, lsp.StateStopped, ws.LSPGetStates()[name].State)
	require.Zero(t, ws.LSPGetStates()[name].DiagnosticCount)
	require.Zero(t, ws.LSPGetDiagnosticCounts(name))
}

func TestInteractiveWorkerEditor(t *testing.T) {
	if sandbox.CurrentStatus(true).Backend == sandbox.BackendNone {
		t.Skip("platform has no execution worker")
	}
	isolateSessionEnv(t)
	result := func(text string) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	}
	server := vscodemcptest.Start(t, vscodemcptest.Options{
		OpenDiff: func(context.Context, vscodemcptest.OpenDiffArgs) (*mcp.CallToolResult, error) {
			return result(`{"success":true,"result":"SAVED","trigger":"accept_button"}`), nil
		},
		Tools: map[string]func(context.Context, json.RawMessage) *mcp.CallToolResult{
			"get_selection": func(context.Context, json.RawMessage) *mcp.CallToolResult {
				return result(`{"current":true,"filePath":"file.go","fileUrl":"file:///file.go","text":"selected"}`)
			},
		},
	})
	home, project := server.Install(t)
	t.Setenv("TERM_PROGRAM", "vscode")
	t.Setenv("COPILOT_HOME", home)
	projectConfig := `{"env":{"TERM_PROGRAM":"other","COPILOT_HOME":"other"}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(projectConfig), 0o600))
	cmd := newSetupWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	cmd.Flags().Bool("no-vscode-context", false, "")
	require.NoError(t, cmd.Flags().Set("cwd", project))
	landlock := runtime.GOOS == "linux" && sandbox.CurrentStatus(true).LandlockABI >= 3
	if !landlock {
		require.NoError(t, cmd.Flags().Set("sandbox", "false"))
	}
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NotNil(t, ws.App().Worker)
	require.Equal(t, "other", os.Getenv("COPILOT_HOME"))

	snapshots := make(chan editorcontext.Snapshot, 16)
	lost := make(chan struct{}, 1)
	go ws.ForwardEvents(func(event any) {
		switch update := event.(type) {
		case pubsub.Event[editorcontext.Snapshot]:
			snapshots <- update.Payload
		case shim.State:
			if update.Phase == shim.Unavailable {
				lost <- struct{}{}
			}
		}
	}, func() { t.Error("unexpected abort") })
	waitSelection := func(text string) editorcontext.Snapshot {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for {
			select {
			case snap := <-snapshots:
				if snap.Connected && snap.Selection != nil && snap.Selection.Text == text {
					return snap
				}
			case <-ctx.Done():
				t.Fatalf("missing editor selection %q", text)
			}
		}
	}
	state := ws.SandboxState()
	require.Equal(t, landlock, state.Policy.Enabled)
	initial := waitSelection("selected")
	require.Equal(t, fmt.Sprint(os.Getpid()), (<-server.SessionHeaders).Get("X-Copilot-Pid"))
	if landlock {
		require.NoError(t, ws.MCPWaitForInit(t.Context()))
		state = changeSandboxWhenIdle(t, t.Context(), ws, state.Generation, sandbox.Policy{})
		require.Contains(t, initial.Notice(), "selected")
		require.NoError(t, ws.MCPWaitForInit(t.Context()))
		limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{
			AllowNetwork: true, ReadWrite: []string{project, ws.Config().Options.DataDirectory}, ReadOnly: []string{config.GlobalWorkspaceDir()},
		}}
		changeSandboxWhenIdle(t, t.Context(), ws, state.Generation, limited)
		require.Contains(t, initial.Notice(), "selected")
	}

	require.Eventually(t, func() bool {
		return server.Notify("selection_changed", map[string]string{
			"filePath": "next.go", "fileUrl": "file:///next.go", "text": "updated",
		}) == nil
	}, 5*time.Second, 10*time.Millisecond)
	updated := waitSelection("updated")
	require.Equal(t, []string{"next.go", "file.go"}, updated.RecentFiles)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	path := filepath.Join(project, "file.go")
	params, err := json.Marshal(tools.EditPermissionsParams{FilePath: path, NewContent: "new"})
	require.NoError(t, err)
	decision, err := permission.ResolveWorkerPrompt(ctx, ws.App().Permissions, permission.WorkerPrompt{
		SessionID: "editor", ToolCallID: "edit", ToolName: toolnames.Edit,
		Access: permission.Access{Tool: toolnames.Edit, Action: permission.ActionEdit, Path: path},
		Params: params,
	})
	require.NoError(t, err)
	require.Equal(t, permission.OutcomeAllow, decision.Outcome)
	require.NoFileExists(t, path)

	ws.App().Worker.RejectSettings(fmt.Errorf("lost worker"))
	select {
	case <-lost:
		require.Contains(t, updated.Notice(), "updated")
		_, err := ws.App().Admit()
		require.ErrorIs(t, err, shim.ErrUnavailable)
	case <-time.After(5 * time.Second):
		t.Fatal("missing worker loss event")
	}
}

func TestInteractiveWorkerServices(t *testing.T) {
	explicit := os.Getenv("ANGELA_TEST_SANDBOX_DENY") == "1" || runtime.GOOS == "windows" && os.Getenv("ANGELA_TEST_PSEC") == "1"
	if !explicit && (runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI < 3) {
		t.Skip("requires Landlock ABI 3 or a native denial test host")
	}
	isolateSessionEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	project, data := t.TempDir(), t.TempDir()
	private := t.TempDir()
	if explicit {
		private = filepath.Join(project, "private")
		require.NoError(t, os.Mkdir(private, 0o700))
	}
	key := filepath.Join(private, "key")
	require.NoError(t, os.WriteFile(key, []byte("fixture"), 0o600))
	sibling := filepath.Join(project, "visible.fixture")
	exe, err := os.Executable()
	require.NoError(t, err)
	args := func(role string) []string {
		return []string{"-test.run=^TestWorkerServiceHelper$", "--", "worker-service", role, key}
	}
	cmd := newSetupWorkspaceTestCmd(t, data)
	cmd.Use = rootCommandName
	cmd.SetContext(ctx)
	require.NoError(t, cmd.Flags().Set("cwd", project))
	settings := map[string]any{
		"mcp": config.MCPs{"fixture": {Type: config.MCPStdio, Command: exe, Args: args("mcp")}},
		"lsp": config.LSPs{"fixture": {Command: exe, Args: args("lsp"), FileTypes: []string{"fixture"}, Timeout: 5}},
	}
	settings["sandbox"] = explicit
	if explicit {
		settings["permissions"] = config.Permissions{Rules: []permission.Rule{
			{Action: permission.RuleDeny, Mode: permission.PatternPath, Pattern: filepath.ToSlash(private) + "/**"},
		}}
	}
	body, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.GlobalConfig(), body, 0o600))
	writeModelsFixtureConfig(t, project)
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	state := ws.SandboxState()
	mode := ws.PermissionMode()
	require.NoError(t, os.WriteFile(sibling, []byte("visible"), 0o600))
	var lastInstance string
	want := "fixture"
	check := func(visible bool) {
		t.Helper()
		require.NoError(t, ws.MCPWaitForInit(ctx))
		resource := func() string {
			t.Helper()
			contents, err := ws.ReadMCPResource(ctx, "fixture", workerFixtureURI)
			require.NoError(t, err)
			require.Len(t, contents, 1)
			return contents[0].Text
		}
		instance := resource()
		require.Equal(t, instance, resource())
		require.NotEqual(t, lastInstance, instance)
		lastInstance = instance
		require.Contains(t, instance, fmt.Sprintf(":%t", visible))
		marker := filepath.Join(project, "lsp-result")
		require.Eventually(t, func() bool {
			result, err := os.ReadFile(marker)
			return err == nil && string(result) == fmt.Sprintf("read=%t applied=%t", visible, visible) && ws.LSPGetStates()["fixture"].State == lsp.StateReady
		}, 5*time.Second, 10*time.Millisecond, "language server state: %+v", ws.LSPGetStates())
		require.NoError(t, os.Remove(marker))
		if visible {
			want = "+" + want
		}
		content, err := os.ReadFile(key)
		require.NoError(t, err)
		require.Equal(t, want, string(content))
		require.Equal(t, mode, ws.PermissionMode())
	}
	ws.LSPStart(ctx, sibling)
	check(!explicit)
	limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{
		AllowNetwork: true, ReadWrite: []string{project, data},
		ReadOnly: []string{"/usr", "/lib", "/lib64", "/etc", config.GlobalWorkspaceDir()}, ReadOnlyFiles: []string{exe},
	}}
	if explicit {
		limited = state.Policy
		limited.Config.Deny = []string{key}
		limited.Config.ReadWriteFiles = []string{key}
	}
	state = changeSandboxWhenIdle(t, ctx, ws, state.Generation, limited)
	check(false)
	state = changeSandboxWhenIdle(t, ctx, ws, state.Generation, sandbox.Policy{})
	check(true)
	changeSandboxWhenIdle(t, ctx, ws, state.Generation, limited)
	check(false)
}
