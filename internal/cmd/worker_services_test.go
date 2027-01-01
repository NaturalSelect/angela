package cmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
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
	case "lsp":
		serveWorkerLanguageFixture(t, path)
	}
}

func serveWorkerLanguageFixture(t *testing.T, path string) {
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

func TestInteractiveWorkerServices(t *testing.T) {
	explicit := os.Getenv("ANGELA_TEST_SANDBOX_DENY") == "1" || runtime.GOOS == "windows" && os.Getenv("ANGELA_TEST_PSEC") == "1"
	if !explicit && (runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI == 0) {
		t.Skip("requires Landlock or a native denial test host")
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
	if explicit {
		settings["sandbox"] = true
		settings["sandbox_deny"] = []string{private}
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
		ws.LSPStart(ctx, sibling)
		marker := filepath.Join(project, "lsp-result")
		require.Eventually(t, func() bool {
			result, err := os.ReadFile(marker)
			return err == nil && string(result) == fmt.Sprintf("read=%t applied=%t", visible, visible)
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
	check(!explicit)
	limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{
		AllowNetwork: true, ReadWrite: []string{project, data, config.GlobalWorkspaceDir()},
		ReadOnly: []string{"/usr", "/lib", "/lib64", "/etc"}, ReadOnlyFiles: []string{exe},
	}}
	if explicit {
		limited = state.Policy
		limited.Config.Deny = []string{key}
		limited.Config.ReadWriteFiles = []string{key}
	}
	state, err = ws.ChangeSandbox(ctx, state.Generation, limited)
	require.NoError(t, err)
	check(false)
	state, err = ws.ChangeSandbox(ctx, state.Generation, sandbox.Policy{})
	require.NoError(t, err)
	check(true)
	_, err = ws.ChangeSandbox(ctx, state.Generation, limited)
	require.NoError(t, err)
	check(false)
}
