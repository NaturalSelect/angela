package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	mcptools "github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
)

func toolEndpoint(t *testing.T, calls *atomic.Int32) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "docs"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "write"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestMCPToolBinding(t *testing.T) {
	for _, change := range []string{"endpoint", "environment", "deny list", "allow list"} {
		t.Run(change, func(t *testing.T) {
			var first, second atomic.Int32
			url := toolEndpoint(t, &first)
			replacement := toolEndpoint(t, &second)
			m := config.MCPConfig{Type: config.MCPHttp, URL: url}
			cfg := config.NewTestStore(&config.Config{})
			if change == "environment" {
				t.Setenv("TEST_MCP_TOOL_ENDPOINT", url)
				m.URL = "$TEST_MCP_TOOL_ENDPOINT"
				cfg = config.NewTestStore(&config.Config{MCP: config.MCPs{"docs": m}})
			} else {
				cfg.AddRuntimeMCP(config.MCPs{"docs": m})
			}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
			clients := mcptools.NewClientSet()
			defer clients.Close(ctx)
			require.NoError(t, clients.InitializeSingle(ctx, "docs", cfg))
			advertised := GetMCPTools(cfg, "", clients)
			require.Len(t, advertised, 1)
			call := fantasy.ToolCall{Input: `{}`}
			switch change {
			case "endpoint":
				m.URL = replacement
			case "environment":
				t.Setenv("TEST_MCP_TOOL_ENDPOINT", replacement)
			case "deny list":
				m.DisabledTools = []string{"write"}
			case "allow list":
				m.EnabledTools = []string{"read"}
			}
			if change != "environment" {
				cfg.AddRuntimeMCP(config.MCPs{"docs": m})
			}
			// NOTE: A reload can precede reconciliation. The old
			// schema must still belong to the old server.
			during := GetMCPTools(cfg, "", clients)
			require.NoError(t, clients.InitializeSingle(ctx, "docs", cfg))
			for _, stale := range append(advertised, during...) {
				resp, err := stale.Run(ctx, call)
				require.NoError(t, err)
				require.True(t, resp.IsError)
			}
			require.Zero(t, first.Load())
			require.Zero(t, second.Load())

			fresh := GetMCPTools(cfg, "", clients)
			if change == "deny list" || change == "allow list" {
				require.Empty(t, fresh)
				_, err := clients.RunTool(ctx, cfg, "docs", "write", `{}`)
				require.ErrorContains(t, err, "disabled")
				require.Zero(t, first.Load())
				return
			}
			require.Len(t, fresh, 1)
			resp, err := fresh[0].Run(ctx, call)
			require.NoError(t, err)
			require.False(t, resp.IsError, resp.Content)
			require.EqualValues(t, 1, second.Load())
		})
	}
}

func TestMCPToolBindingSurvivesRenewal(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		"docs": {Type: config.MCPHttp, URL: toolEndpoint(t, &calls)},
	}})
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	clients := mcptools.NewClientSet()
	defer clients.Close(ctx)
	require.NoError(t, clients.InitializeSingle(ctx, "docs", cfg))
	advertised := GetMCPTools(cfg, "", clients)
	require.Len(t, advertised, 1)
	before, _ := clients.GetState("docs")
	require.NoError(t, before.Client.Close())
	resp, err := advertised[0].Run(ctx, fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	require.EqualValues(t, 1, calls.Load())
	after, _ := clients.GetState("docs")
	require.NotSame(t, before.Client, after.Client)
}
