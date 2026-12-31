package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
)

func TestMCPInstructionsFollowServerNameOrder(t *testing.T) {
	t.Parallel()

	connected := func(instructions string) mcp.ClientInfo {
		serverTransport, clientTransport := sdk.NewInMemoryTransports()
		server := sdk.NewServer(&sdk.Implementation{Name: "server", Version: "test"}, &sdk.ServerOptions{Instructions: instructions})
		serverSession, err := server.Connect(t.Context(), serverTransport, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = serverSession.Close() })
		client := sdk.NewClient(&sdk.Implementation{Name: "client", Version: "test"}, nil)
		session, err := client.Connect(t.Context(), clientTransport, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = session.Close() })
		return mcp.ClientInfo{State: mcp.StateConnected, Client: &mcp.ClientSession{ClientSession: session}}
	}
	states := map[string]mcp.ClientInfo{
		"z": connected("second"),
		"b": connected(""),
		"a": connected("first"),
		"c": {State: mcp.StateDisabled},
	}
	const want = "system\n\n<mcp-instructions>\nfirst\n\nsecond\n\n\n</mcp-instructions>"
	for range 10 {
		require.Equal(t, want, withMCPInstructions("system", states))
	}
	require.Equal(t, "system", withMCPInstructions("system", nil))
}

// newGateTestCoordinator builds a minimal coordinator against a hermetic
// config: one openai-typed provider pointed at a closed port, with large and
// small models selected so model resolution and the system-prompt build both
// succeed without any network access.
func newGateTestCoordinator(t *testing.T, interactive bool) *coordinator {
	t.Helper()
	return newHermeticTestCoordinator(t, interactive, false)
}

// newTrustedGateTestCoordinator is like newGateTestCoordinator, but writes
// the hermetic provider config as the global (trusted) config layer
// instead of a project-level angela.json. The "mock" provider's api_key
// and base_url are otherwise classified as set by an untrusted layer,
// which routes their resolution through the env-only fallback instead of
// the full shell resolver -- see dataFieldTrust. Use this for tests that
// need a malformed APIKeyTemplate to actually produce a resolution error.
//
// Callers must not use t.Parallel, since this sets ANGELA_GLOBAL_CONFIG
// via t.Setenv.
func newTrustedGateTestCoordinator(t *testing.T, interactive bool) *coordinator {
	t.Helper()
	return newHermeticTestCoordinator(t, interactive, true)
}

// newHermeticTestCoordinator builds a minimal coordinator against a
// hermetic config: one openai-typed provider pointed at a closed port,
// with large and small models selected so model resolution and the
// system-prompt build both succeed without any network access.
func newHermeticTestCoordinator(t *testing.T, interactive, trusted bool) *coordinator {
	t.Helper()

	env := testEnv(t)

	angelaJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "max_tokens": 128}]}},
  "slots": {"main": {"provider": "mock", "model": "mock-model"},
             "chore": {"provider": "mock", "model": "mock-model"}}
}`
	if trusted {
		t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
		globalPath := config.GlobalConfig()
		require.NoError(t, os.MkdirAll(filepath.Dir(globalPath), 0o755))
		require.NoError(t, os.WriteFile(globalPath, []byte(angelaJSON), 0o644))
	} else {
		require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "angela.json"), []byte(angelaJSON), 0o644))
	}

	cfg, err := config.Init(env.workingDir, "", false)
	require.NoError(t, err)
	cfg.SetupAgents()

	coord := &coordinator{
		mcpClients:     env.mcpClients,
		cfg:            cfg,
		sessions:       env.sessions,
		messages:       env.messages,
		permissions:    env.permissions,
		history:        env.history,
		filetracker:    *env.filetracker,
		subagents:      newSubagentRegistry(),
		branches:       newBranchController(),
		proposals:      tools.NewProposalStore(),
		subagentRoutes: csync.NewMap[string, subagentRoute](),
		interactive:    interactive,
	}
	coord.reconcileSubagents()

	agentCfg := cfg.Config().Agents[config.AgentCoder]
	coord.rootExecutor = coord.buildAgent(agentCfg.ID, false)

	return coord
}

// TestRunWaitsForMCPOnlyWhenNonInteractive pins the split behavior for
// in-flight MCP initialization.
//
// MCP servers connect asynchronously. Interactive runs must not wait for them:
// blocking the send path meant a slow stdio server (e.g. Python via uv) froze
// the TUI for the length of its connect timeout, most visibly on the first
// message of a session. Tools from late servers simply miss that run's palette
// and show up on the next one.
//
// Non-interactive runs (`angela run`) get a single shot at the palette, so
// they still wait for initialization to settle.
func TestRunWaitsForMCPOnlyWhenNonInteractive(t *testing.T) {
	t.Run("non-interactive waits", func(t *testing.T) {
		coord := newGateTestCoordinator(t, false)

		// Arm the gate and never complete initialization, standing in for an
		// MCP server that is still connecting.
		coord.mcpClients.ArmInit()
		t.Cleanup(coord.mcpClients.DisarmInit)

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		_, err := coord.Run(ctx, "test-session", message.QueuedPrompt{Prompt: "hello"})
		require.ErrorContains(t, err, "MCP initialization",
			"non-interactive run must block on MCP initialization")
	})

	t.Run("interactive does not wait", func(t *testing.T) {
		coord := newGateTestCoordinator(t, true)

		coord.mcpClients.ArmInit()
		t.Cleanup(coord.mcpClients.DisarmInit)

		done := make(chan error, 1)
		go func() {
			_, err := coord.Run(context.Background(), "test-session", message.QueuedPrompt{Prompt: "hello"})
			done <- err
		}()

		select {
		case err := <-done:
			// The run fails for unrelated reasons (no such session, closed
			// provider port); all that matters is that it got past the gate
			// instead of parking on MCP initialization.
			if err != nil {
				require.NotContains(t, err.Error(), "MCP initialization",
					"interactive run must not block on MCP initialization")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("interactive run blocked; it must not wait for MCP initialization")
		}
	})
}
