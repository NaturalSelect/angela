package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

const mcpEventsServerName = "events-srv"

// stallableMCPServer serves one tool, one prompt and one resource, and can
// make tools/list hang the way a stuck server does.
type stallableMCPServer struct {
	server      *sdk.Server
	stall       atomic.Bool
	release     chan struct{}
	releaseOnce sync.Once
}

// unstall lets every stalled request finish. Closing a session waits for the
// requests the server is still handling, so this has to happen before it.
func (s *stallableMCPServer) unstall() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func newStallableMCPServer(t *testing.T) (*stallableMCPServer, string) {
	t.Helper()
	s := &stallableMCPServer{
		server:  sdk.NewServer(&sdk.Implementation{Name: mcpEventsServerName}, nil),
		release: make(chan struct{}),
	}
	s.server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method == "tools/list" && s.stall.Load() {
				select {
				case <-s.release:
				case <-ctx.Done():
				}
			}
			return next(ctx, method, req)
		}
	})
	s.addTool("ping")
	s.addPrompt("greet")
	s.addResource("guide")
	srv := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s.server }, nil))
	t.Cleanup(srv.Close)
	t.Cleanup(s.unstall)
	return s, srv.URL
}

func (s *stallableMCPServer) addTool(name string) {
	sdk.AddTool(s.server, &sdk.Tool{Name: name, Description: "test tool"},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{}, nil, nil
		})
}

func (s *stallableMCPServer) addPrompt(name string) {
	s.server.AddPrompt(&sdk.Prompt{Name: name},
		func(context.Context, *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
			return &sdk.GetPromptResult{}, nil
		})
}

func (s *stallableMCPServer) addResource(name string) {
	s.server.AddResource(&sdk.Resource{Name: name, URI: "docs://" + name},
		func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{}, nil
		})
}

// newMCPEventsApp connects a test app to a stallable server and waits until
// it has loaded the tool and the prompt.
func newMCPEventsApp(t *testing.T) (*App, *stallableMCPServer) {
	t.Helper()
	srv, url := newStallableMCPServer(t)
	store := config.NewTestStore(&config.Config{MCP: config.MCPs{mcpEventsServerName: {Type: config.MCPHttp, URL: url}}})
	app := NewForTest(t.Context())
	app.SetConfigForTest(store)
	t.Cleanup(app.ShutdownForTest)
	t.Cleanup(func() { _ = app.MCPClients.Close(context.Background()) })
	// NOTE: Cleanups run last in, first out, so stalled requests are released
	// before the client set closes its sessions.
	t.Cleanup(srv.unstall)

	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	app.MCPClients.ArmInit()
	app.MCPClients.Initialize(ctx, store)
	require.NoError(t, app.MCPClients.WaitForInit(ctx))
	counts := app.mcpCounts()
	require.Equal(t, 1, counts.Tools)
	require.Equal(t, 1, counts.Prompts)
	return app, srv
}

func (app *App) mcpCounts() mcp.Counts {
	return app.MCPClients.GetStates()[mcpEventsServerName].Counts
}

func TestApp_MCPListChangesRefreshTheMatchingList(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		event  mcp.EventType
		change func(*stallableMCPServer)
		count  func(mcp.Counts) int
	}{
		{"tools", mcp.EventToolsListChanged, func(s *stallableMCPServer) { s.addTool("extra") }, func(c mcp.Counts) int { return c.Tools }},
		{"prompts", mcp.EventPromptsListChanged, func(s *stallableMCPServer) { s.addPrompt("extra") }, func(c mcp.Counts) int { return c.Prompts }},
		{"resources", mcp.EventResourcesListChanged, func(s *stallableMCPServer) { s.addResource("extra") }, func(c mcp.Counts) int { return c.Resources }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, srv := newMCPEventsApp(t)
			before := tc.count(app.mcpCounts())

			tc.change(srv)
			app.refreshForMCPEvent(t.Context(), mcp.Event{Type: tc.event, Name: mcpEventsServerName})

			require.Eventually(t, func() bool { return tc.count(app.mcpCounts()) > before }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// NOTE: The TUI and ACP act on the state change that follows a list change,
// not on the list change itself, so each refresh must end with one that
// already carries the new count.
func TestApp_MCPListRefreshEndsWithAStateChangeCarryingTheNewCount(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		event  mcp.EventType
		change func(*stallableMCPServer)
		count  func(mcp.Counts) int
	}{
		{"tools", mcp.EventToolsListChanged, func(s *stallableMCPServer) { s.addTool("extra") }, func(c mcp.Counts) int { return c.Tools }},
		{"prompts", mcp.EventPromptsListChanged, func(s *stallableMCPServer) { s.addPrompt("extra") }, func(c mcp.Counts) int { return c.Prompts }},
		{"resources", mcp.EventResourcesListChanged, func(s *stallableMCPServer) { s.addResource("extra") }, func(c mcp.Counts) int { return c.Resources }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, srv := newMCPEventsApp(t)
			before := tc.count(app.mcpCounts())
			events := app.MCPClients.SubscribeEvents(t.Context())

			tc.change(srv)
			app.refreshForMCPEvent(t.Context(), mcp.Event{Type: tc.event, Name: mcpEventsServerName})

			timeout := time.After(5 * time.Second)
			for {
				select {
				case event := <-events:
					if event.Payload.Type == mcp.EventStateChanged && tc.count(event.Payload.Counts) > before {
						return
					}
				case <-timeout:
					t.Fatal("the refresh did not publish a state change with the new count")
				}
			}
		})
	}
}

// NOTE: One server that never answers tools/list must not hold up the
// refreshes and the events behind it.
func TestApp_MCPStalledListRefreshDoesNotBlockLaterEvents(t *testing.T) {
	t.Parallel()

	app, srv := newMCPEventsApp(t)
	srv.stall.Store(true)
	srv.addPrompt("second")

	returned := make(chan struct{})
	go func() {
		app.refreshForMCPEvent(t.Context(), mcp.Event{Type: mcp.EventToolsListChanged, Name: mcpEventsServerName})
		app.refreshForMCPEvent(t.Context(), mcp.Event{Type: mcp.EventPromptsListChanged, Name: mcpEventsServerName})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled tools refresh held up the next MCP event")
	}
	require.Eventually(t, func() bool { return app.mcpCounts().Prompts == 2 }, 5*time.Second, 10*time.Millisecond)
}

// NOTE: The loop is driven by a state change that a manual refresh causes,
// because the SDK server only pushes list change notifications to sessions
// that speak its older protocol.
func TestApp_ForwardMCPEventsPublishesToAppEvents(t *testing.T) {
	t.Parallel()

	app, _ := newMCPEventsApp(t)
	events := app.Events(t.Context())
	app.forwardMCPEvents(t.Context())

	app.MCPClients.RefreshPrompts(t.Context(), mcpEventsServerName)

	select {
	case event := <-events:
		forwarded, ok := event.Payload.(pubsub.Event[mcp.Event])
		require.True(t, ok, "unexpected payload %T", event.Payload)
		require.Equal(t, mcp.EventStateChanged, forwarded.Payload.Type)
		require.Equal(t, mcpEventsServerName, forwarded.Payload.Name)
	case <-time.After(5 * time.Second):
		t.Fatal("the MCP state change was not forwarded to the app events")
	}
}

type recordingHandler struct {
	mu       sync.Mutex
	messages []string
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, record.Message)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *recordingHandler) WithGroup(string) slog.Handler { return h }

func (h *recordingHandler) logged(message string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, logged := range h.messages {
		if logged == message {
			return true
		}
	}
	return false
}

// NOTE: Not parallel, because it replaces the default logger.
func TestApp_MCPStateChangeBeforeTheAgentIsConfiguredLogsNothing(t *testing.T) {
	handler := &recordingHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })

	app := &App{}
	app.refreshForMCPEvent(t.Context(), mcp.Event{Type: mcp.EventStateChanged, Name: mcpEventsServerName})

	require.False(t, handler.logged("Failed to refresh agent model after MCP state change"))
}
