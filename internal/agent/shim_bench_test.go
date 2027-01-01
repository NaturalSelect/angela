package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

const benchmarkImageSize = 2 << 20

func BenchmarkExecutionWorkerWarm(b *testing.B) {
	// LS and Grep consult global ignore files even in a temporary project.
	home := b.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME"} {
		b.Setenv(key, home)
	}
	for _, key := range webSearchEnvKeyFallback {
		b.Setenv(key, "")
	}
	dir := b.TempDir()
	b.Chdir(dir)
	for i := range 8 {
		path := filepath.Join(dir, fmt.Sprintf("item%d.go", i))
		require.NoError(b, os.WriteFile(path, []byte("package fixture\nvar target = 42\n"), 0o600))
	}
	image := make([]byte, benchmarkImageSize)
	copy(image, "\x89PNG\r\n\x1a\n")
	require.NoError(b, os.WriteFile(filepath.Join(dir, "image.png"), image, 0o600))

	ls := fantasy.ToolCall{ID: "ls", Name: toolnames.LS, Input: `{}`}
	grep := fantasy.ToolCall{ID: "grep", Name: toolnames.Grep, Input: `{"pattern":"target","include":"*.go"}`}
	lookup := fantasy.ToolCall{ID: "lookup", Name: toolnames.MCPPrefix + "docs_lookup", Input: `{}`}
	read := fantasy.ToolCall{ID: "read", Name: toolnames.Read, Input: `{"file_path":"image.png"}`}
	for _, workload := range []struct {
		name  string
		calls []fantasy.ToolCall
	}{
		{"LS", []fantasy.ToolCall{ls}},
		{"Grep", []fantasy.ToolCall{grep}},
		{"MockMCP", []fantasy.ToolCall{lookup}},
		{"MixedMedia", []fantasy.ToolCall{read, ls, grep, lookup}},
	} {
		for _, mode := range []string{"direct", "pipes"} {
			b.Run(workload.name+"/"+mode, func(b *testing.B) {
				settings := config.ExecutionSettings{
					Directory: dir,
					Options:   &config.Options{DataDirectory: b.TempDir()},
					Tools:     config.Tools{Read: config.ToolRead{MaxImageSize: new(benchmarkImageSize)}},
				}
				if slices.ContainsFunc(workload.calls, func(c fantasy.ToolCall) bool { return c.Name == lookup.Name }) {
					settings.MCP = benchmarkMCP(b)
				}
				var wire benchmarkWire
				palette := benchmarkExecutionPalette(b, settings, mode == "pipes", &wire)
				for _, n := range []int{1, 5, 16} {
					b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
						benchmarkExecutionCalls(b, n, palette, workload.calls, &wire)
					})
				}
			})
		}
	}
}

func benchmarkMCP(b *testing.B) config.MCPs {
	server := sdk.NewServer(&sdk.Implementation{Name: "docs"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "lookup"}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "found"}}}, nil, nil
	})
	srv := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, nil))
	b.Cleanup(srv.Close)
	return config.MCPs{"docs": {Type: config.MCPHttp, URL: srv.URL}}
}

func benchmarkExecutionPalette(b *testing.B, settings config.ExecutionSettings, pipes bool, wire *benchmarkWire) map[string]fantasy.AgentTool {
	cfg, err := config.NewExecutionStore(settings)
	require.NoError(b, err)
	permissions, err := workerPermissions(cfg, nil)
	require.NoError(b, err)
	permissions.SetMode(permission.ModeYolo)
	c := &coordinator{cfg: cfg, mcpClients: mcp.NewClientSet(), permissions: permissions}
	if pipes {
		wire.connect(b, c)
	}
	b.Cleanup(func() { require.NoError(b, c.mcpClients.Close(context.Background())) })
	c.mcpClients.Initialize(b.Context(), cfg)
	require.NoError(b, c.mcpClients.WaitForInit(b.Context()))
	palette, err := c.buildTools(config.Agent{
		ID:           "bench",
		AllowedTools: &config.AllowedToolSet{Tools: []string{toolnames.LS, toolnames.Grep, toolnames.Read}},
		AllowedMCP:   &config.AllowedMCPSet{Kind: config.ToolSetAll},
	}, config.ActiveAgent{}, "bench", 1)
	require.NoError(b, err)
	byName := make(map[string]fantasy.AgentTool)
	for _, tool := range palette {
		byName[tool.Info().Name] = tool
	}
	return byName
}

type benchmarkWire struct {
	bytes, frames atomic.Uint64
}

type benchmarkPipeWriter struct {
	*os.File
	wire *benchmarkWire
}

func (w benchmarkPipeWriter) Write(frame []byte) (int, error) {
	// Peer.writeLoop writes exactly one frame per Write. Count before the
	// receiver can finish the call. Any short write fails the benchmark.
	w.wire.bytes.Add(uint64(len(frame)))
	w.wire.frames.Add(1)
	return w.File.Write(frame)
}

func (wire *benchmarkWire) connect(b *testing.B, c *coordinator) {
	parent := &executionTestPeer{generation: 1}
	child := &executionTestPeer{generation: 1}
	c.execution = NewExecutionClient(parent, c.permissions, nil, nil)
	worker := NewExecutionWorker(child, c.cfg, lsp.NewManager(c.cfg, nil), mcp.NewClientSet(), nil)
	require.NoError(b, worker.Ready())
	pr, pw, err := os.Pipe()
	require.NoError(b, err)
	wr, ww, err := os.Pipe()
	require.NoError(b, err)
	parent.Peer = shim.NewPeer(pr, benchmarkPipeWriter{ww, wire}, func(ctx context.Context, method string, data []byte) ([]byte, error) {
		if strings.HasPrefix(method, "mcp.") {
			return c.mcpClients.WorkerEvent(ctx, method, data)
		}
		return c.execution.Handle(ctx, method, data)
	})
	child.Peer = shim.NewPeer(wr, benchmarkPipeWriter{pw, wire}, func(ctx context.Context, method string, data []byte) ([]byte, error) {
		if strings.HasPrefix(method, "mcp.") {
			return worker.clients.WorkerRequest(ctx, method, data)
		}
		return worker.Handle(ctx, method, data)
	})
	b.Cleanup(func() {
		_ = parent.Close()
		_ = child.Close()
	})
	worker.clients.ServeWorker(b.Context(), child, c.cfg)
	b.Cleanup(func() { require.NoError(b, worker.clients.Close(context.Background())) })
	c.mcpClients.UseWorker(parent)
}

func benchmarkExecutionCalls(b *testing.B, concurrency int, palette map[string]fantasy.AgentTool, calls []fantasy.ToolCall, wire *benchmarkWire) {
	ctx := context.WithValue(sessionCtx(b.Context()), tools.SupportsImagesContextKey, true)
	for _, call := range calls {
		tool := palette[call.Name]
		require.NotNil(b, tool, call.Name)
		got, err := tool.Run(ctx, call)
		require.NoError(b, err)
		require.False(b, got.IsError, got.Content)
		switch call.Name {
		case toolnames.LS:
			require.Contains(b, got.Content, "item7.go")
		case toolnames.Grep:
			require.Contains(b, got.Content, "Found 8 matches")
		case toolnames.Read:
			require.Equal(b, "image/png", got.MediaType)
			require.Len(b, got.Data, benchmarkImageSize)
		default:
			require.Equal(b, "found", got.Content)
		}
	}

	// Assign calls globally so slow media reads don't strand the other
	// callers when concurrency happens to be a multiple of the mix length.
	latency := make([]time.Duration, b.N)
	var next atomic.Int64
	next.Store(int64(concurrency))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := range concurrency {
		wg.Go(func() {
			<-start
			for i := worker; i < b.N; i = int(next.Add(1)) - 1 {
				call := calls[i%len(calls)]
				tool := palette[call.Name]
				begin := time.Now()
				got, err := tool.Run(ctx, call)
				latency[i] = time.Since(begin)
				if err != nil || got.IsError || (call.Name == toolnames.Read && len(got.Data) != benchmarkImageSize) {
					b.Errorf("%s: %v, %s (%d bytes)", call.Name, err, got.Content, len(got.Data))
					return
				}
			}
		})
	}
	wire.bytes.Store(0)
	wire.frames.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	close(start)
	wg.Wait()
	b.StopTimer()
	slices.Sort(latency)
	b.ReportMetric(float64(latency[(b.N-1)/2]), "p50-ns")
	b.ReportMetric(float64(latency[(95*b.N-1)/100]), "p95-ns")
	b.ReportMetric(float64(wire.bytes.Load())/float64(b.N), "wire-B/op")
	b.ReportMetric(float64(wire.frames.Load())/float64(b.N), "frames/op")
}
