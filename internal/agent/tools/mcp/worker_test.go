package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	mcpoauth "github.com/NaturalSelect/angela/internal/oauth/mcp"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// Marshal in both directions so the test cannot accidentally share SDK
// pointers, private fields, contexts or errors across the boundary.
type loopback func(context.Context, string, []byte) ([]byte, error)

func (l loopback) Call(ctx context.Context, method string, data []byte) ([]byte, error) {
	return l(ctx, method, data)
}

func (l loopback) Request(ctx context.Context, method string, in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	data, err = l(ctx, method, data)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(data, out)
}

type mcpBridge struct {
	parent *ClientSet
	worker atomic.Pointer[ClientSet]
	leaked atomic.Bool
}

func newMCPBridge(t *testing.T) *mcpBridge {
	t.Helper()
	b := &mcpBridge{parent: NewClientSet()}
	b.parent.stubNewSession(t, func() (*ClientSession, error) {
		t.Error("proxy attempted a local connection")
		return nil, context.Canceled
	})
	b.parent.UseWorker(loopback(func(ctx context.Context, method string, data []byte) ([]byte, error) {
		w := b.worker.Load()
		if w == nil {
			return nil, errNoWorker
		}
		body, err := w.WorkerRequest(ctx, method, data)
		if bytes.Contains(body, []byte("private-credential")) || bytes.Contains(data, []byte("private-credential")) {
			b.leaked.Store(true)
		}
		return body, err
	}))
	t.Cleanup(func() { require.NoError(t, b.parent.Close(context.Background())) })
	return b
}

func (b *mcpBridge) serve(t *testing.T, cfg *config.ConfigStore) *ClientSet {
	t.Helper()
	w := NewClientSet()
	w.ServeWorker(t.Context(), loopback(func(ctx context.Context, method string, data []byte) ([]byte, error) {
		if bytes.Contains(data, []byte("private-credential")) {
			b.leaked.Store(true)
		}
		return b.parent.WorkerEvent(ctx, method, data)
	}), cfg)
	b.worker.Store(w)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, w.Close(ctx))
	})
	return w
}

func bridgeSource(t *testing.T, clients *ClientSet, name string) ToolSource {
	t.Helper()
	for source, tools := range clients.Tools() {
		if source.Name == name {
			require.NotEmpty(t, tools)
			require.NotEmpty(t, source.WorkerID())
			return source
		}
	}
	t.Fatalf("no tools available from %q", name)
	return ToolSource{}
}

func TestMCPWorkerCatalogAndOperations(t *testing.T) {
	t.Parallel()
	server := mcp.NewServer(&mcp.Implementation{Name: "docs"}, &mcp.ServerOptions{Instructions: "read the index first"})
	addTool := func(name string) {
		mcp.AddTool(server, &Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	}
	addTool("search")
	addTool("hidden")
	server.AddPrompt(&Prompt{Name: "greet"}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{
			{Role: "user", Content: &mcp.TextContent{Text: "hello " + req.Params.Arguments["name"]}},
		}}, nil
	})
	server.AddResource(&Resource{Name: "index", URI: "docs://index"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*ResourceContents{{URI: "docs://index", Blob: []byte{0, 1, 255}}}}, nil
	})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(srv.Close)
	store := func() *config.ConfigStore {
		return config.NewTestStore(&config.Config{MCP: config.MCPs{"docs": {
			Type: config.MCPHttp, URL: srv.URL, DisabledTools: []string{"hidden"},
			Headers: map[string]string{"Authorization": "private-credential"},
		}}})
	}
	cfg, remote := store(), store()
	b := newMCPBridge(t)
	clients, w := b.parent, b.serve(t, remote)
	require.Empty(t, w.GetStates(), "ServeWorker must not initialize servers")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	clients.ArmInit()
	go clients.Initialize(ctx, cfg)
	require.NoError(t, clients.WaitForInit(ctx))
	info, ok := clients.GetState("docs")
	require.True(t, ok)
	require.Equal(t, StateConnected, info.State)
	require.Equal(t, Counts{Tools: 1, Prompts: 1}, info.Counts)
	require.Nil(t, info.Client.ClientSession)
	require.Zero(t, clients.sessions.Len())
	require.Equal(t, "read the index first", info.Client.InitializeResult().Instructions)
	source := bridgeSource(t, clients, "docs")
	actual := bridgeSource(t, w, "docs")
	require.Equal(t, actual.WorkerID(), source.WorkerID())
	_, err := clients.RunAdvertisedTool(ctx, cfg, source, "search", "{}")
	require.Error(t, err)
	result, err := w.RunAdvertisedTool(ctx, remote, actual, "search", "{}")
	require.NoError(t, err)
	require.Equal(t, "ok", result.Content)
	messages, err := clients.GetPromptMessages(ctx, cfg, "docs", "greet", map[string]string{"name": "Ada"})
	require.NoError(t, err)
	require.Equal(t, []string{"hello Ada"}, messages)
	resources, err := clients.ListResources(ctx, cfg, "docs")
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, "docs://index", resources[0].URI)
	contents, err := clients.ReadResource(ctx, cfg, "docs", resources[0].URI)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Equal(t, []byte{0, 1, 255}, contents[0].Blob)

	events := clients.SubscribeEvents(ctx)
	addTool("extra")
	// The SDK only pushes this notification for its older protocol.
	w.broker.Publish(pubsub.UpdatedEvent, Event{Type: EventToolsListChanged, Name: "docs"})
	event, ok := waitForEvent(t, events)
	require.True(t, ok)
	require.Equal(t, EventToolsListChanged, event.Type)
	clients.RefreshTools(ctx, cfg, event.Name)
	event, ok = waitForEvent(t, events)
	require.True(t, ok)
	require.Equal(t, EventStateChanged, event.Type)
	require.Equal(t, 2, event.Counts.Tools)
	clients.RefreshPrompts(ctx, "docs")
	clients.RefreshResources(ctx, "docs")
	info, _ = clients.GetState("docs")
	require.Equal(t, Counts{Tools: 2, Prompts: 1, Resources: 1}, info.Counts)
	require.Equal(t, source.WorkerID(), bridgeSource(t, clients, "docs").WorkerID())
	require.False(t, b.leaked.Load())
}

func TestMCPWorkerLaunchErrors(t *testing.T) {
	const secret = "private-credential"
	box := config.MCPConfig{Type: config.MCPContainer, Image: secret}
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "engine.sock"))
	for _, tc := range []struct {
		name    string
		server  config.MCPConfig
		host    string
		openErr error
		want    string
	}{
		{"validation", config.MCPConfig{Type: config.MCPContainer, Image: "img", Network: secret}, "", nil, "container configuration"},
		{"endpoint", box, "https://host.invalid/" + secret, nil, "DOCKER_HOST"},
		{"socket", box, "", fmt.Errorf("%w: %s", containermcp.ErrSandboxSocketDenied, secret), "--sandbox-allow-docker-socket"},
		{"non-unix", box, "", fmt.Errorf("%w: %s", containermcp.ErrSandboxNeedsUnixSocket, secret), "Unix socket"},
		{"engine", box, "", errors.New("engine failure: " + secret), "socket permissions"},
		{"image", box, "", fmt.Errorf("image %s is %w", secret, containermcp.ErrImageNotLocal), "pull it"},
		{"command", config.MCPConfig{Type: config.MCPStdio, Command: filepath.Join(t.TempDir(), secret)}, "", nil, "executable not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.host != "" {
				t.Setenv("DOCKER_HOST", tc.host)
			}
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"docs": tc.server}})
			b := newMCPBridge(t)
			p, w := b.parent, b.serve(t, cfg)
			w.stubOpenContainer(func(containermcp.Endpoint, containermcp.Group) (containerSession, error) {
				return nil, tc.openErr
			})
			p.Initialize(t.Context(), cfg)
			info := p.GetStates()["docs"]
			require.Equal(t, StateError, info.State)
			require.ErrorContains(t, info.Error, tc.want)
			require.ErrorContains(t, w.GetStates()["docs"].Error, secret)
			err := p.InitializeSingle(t.Context(), "docs", cfg)
			require.EqualError(t, err, info.Error.Error())
			require.NotContains(t, err.Error(), "://")
			require.False(t, b.leaked.Load())
		})
	}
}

func TestWorkerErrorOnlyReportsKnownCauses(t *testing.T) {
	t.Parallel()
	m := config.MCPConfig{Type: config.MCPStdio}
	const fallback = "MCP operation failed in the sandbox worker"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&exec.Error{Name: "private-credential", Err: exec.ErrNotFound}, "PATH"},
		{&os.PathError{Path: "private-credential", Err: os.ErrPermission}, "Permission denied"},
		{exec.ErrDot, "absolute path"},
		{errStdioCommand, "non-empty"},
		{errors.New("exec: private-credential: executable file not found in PATH"), fallback},
	} {
		got := workerError(fmt.Errorf("https://private-credential.invalid: %w", tc.err), m)
		require.Contains(t, got, tc.want)
		require.NotContains(t, got, "private-credential")
	}
	conflict := config.MCPConfig{Type: config.MCPContainer, Image: "private-credential", Compose: "file"}
	_, err := containermcp.FromConfig(t.Context(), "docs", conflict, "", nil, nil)
	require.Error(t, err)
	require.Equal(t, "container mcp config sets both 'image' and 'compose'; use one", workerError(err, conflict))
	spoof := errors.New("start container mcp: image private-credential is not present locally")
	require.Equal(t, fallback, workerError(spoof, config.MCPConfig{Type: config.MCPContainer}))
	require.Equal(t, fallback, workerError(os.ErrPermission, config.MCPConfig{Type: config.MCPHttp}))
}

func TestMCPWorkerGenerationAndGate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"test": {Type: config.MCPStdio}}})
	b := newMCPBridge(t)
	p, first := b.parent, b.serve(t, cfg)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	old, _ := liveSession(t, "old")
	first.stubNewSession(t, func() (*ClientSession, error) {
		close(started)
		<-release
		return old, nil
	})
	p.ArmInit()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		p.Initialize(ctx, cfg)
	}()
	awaitSignal(t, started)
	wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, p.WaitForInit(wait), context.DeadlineExceeded)
	require.Eventually(t, func() bool { return p.GetStates()["test"].State == StateStarting }, 5*time.Second, time.Millisecond)
	second := b.serve(t, cfg)
	fresh, _ := liveSession(t, "fresh")
	second.stubNewSession(t, func() (*ClientSession, error) { return fresh, nil })
	p.ArmInit()
	require.Empty(t, p.GetStates())
	p.Initialize(ctx, cfg)
	require.NoError(t, p.WaitForInit(ctx))
	unblock()
	awaitSignal(t, finished)
	stale := first.workerSnapshot("test")
	require.ErrorIs(t, loopback(p.WorkerEvent).Request(ctx, "mcp.event", workerEvent{
		Generation: first.worker.generation, Type: EventStateChanged, Name: "test", Server: &stale,
	}, nil), context.Canceled)
	require.ErrorIs(t, loopback(second.WorkerRequest).Request(ctx, "mcp.disable", workerRequest{
		Generation: first.worker.generation, Name: "test",
	}, nil), context.Canceled)
	require.NotEqual(t, stale.SourceID, bridgeSource(t, p, "test").WorkerID())
	tools, _ := p.allTools.Get("test")
	require.Equal(t, "fresh", tools[0].Name)
	stale = second.workerSnapshot("test")
	_, err := p.requestWorker(ctx, "mcp.disable", workerRequest{Name: "test", ConfigID: configID(config.MCPConfig{Command: "previous"})})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, StateConnected, second.GetStates()["test"].State)
	require.Equal(t, StateConnected, p.GetStates()["test"].State)
	require.NoError(t, p.DisableSingle(cfg, "test"))
	require.NoError(t, loopback(p.WorkerEvent).Request(ctx, "mcp.event", workerEvent{
		Generation: second.worker.generation, Type: EventStateChanged, Name: "test", Server: &stale,
	}, nil))
	require.Equal(t, StateDisabled, p.GetStates()["test"].State)
	require.Zero(t, p.allTools.Len())
	b.worker.Store(nil)
	p.Initialize(ctx, cfg)
	require.ErrorIs(t, p.WaitForInit(ctx), errNoWorker)
	require.Error(t, p.InitializeSingle(ctx, "test", cfg))
	require.Empty(t, p.GetStates())
}

func TestMCPWorkerReloadAfterHandshakeTimeout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"docs": {Type: config.MCPStdio}}})
	b := newMCPBridge(t)
	p, w := b.parent, b.serve(t, cfg)
	session, _ := liveSession(t, "search")
	w.stubNewSession(t, func() (*ClientSession, error) { return session, nil })
	client := p.proxy.client
	failHandshake := true
	p.proxy.client = loopback(func(ctx context.Context, method string, data []byte) ([]byte, error) {
		if method == "mcp.generation" && failHandshake {
			failHandshake = false
			return nil, context.DeadlineExceeded
		}
		return client.Call(ctx, method, data)
	})
	p.Initialize(ctx, cfg)
	require.ErrorIs(t, p.WaitForInit(ctx), context.DeadlineExceeded)
	var id string
	require.NoError(t, p.proxy.client.Request(ctx, "mcp.generation", nil, &id))
	require.Equal(t, w.worker.generation, id)
	require.NoError(t, p.Reinitialize(ctx, cfg))
	require.NoError(t, p.WaitForInit(ctx))
	require.Equal(t, StateConnected, p.GetStates()["docs"].State)
	require.Equal(t, bridgeSource(t, w, "docs").WorkerID(), bridgeSource(t, p, "docs").WorkerID())

	b.worker.Store(nil)
	require.ErrorIs(t, p.Reinitialize(ctx, cfg), errNoWorker)
}

func TestMCPWorkerSessionChoices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{"disable", false},
		{"enable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := func() *config.ConfigStore {
				return config.NewTestStore(&config.Config{MCP: config.MCPs{"docs": {
					Type: config.MCPStdio, Disabled: tc.disabled, Env: map[string]string{"KEY": "private-credential"},
				}}})
			}
			b := newMCPBridge(t)
			p, cfg := b.parent, store()
			connect := func(w *ClientSet) {
				s, _ := liveSession(t, "search")
				w.stubNewSession(t, func() (*ClientSession, error) { return s, nil })
			}
			start := func(disabled bool) *ClientSet {
				t.Helper()
				p.DisarmInit()
				require.Empty(t, p.GetStates())
				remote := store()
				w := b.serve(t, remote)
				want := StateConnected
				if disabled {
					want = StateDisabled
					w.stubNewSession(t, func() (*ClientSession, error) {
						t.Error("disabled server started a transport")
						return nil, context.Canceled
					})
				} else {
					connect(w)
				}
				p.ArmInit()
				p.Initialize(ctx, cfg)
				require.NoError(t, p.WaitForInit(ctx))
				require.Contains(t, p.GetStates(), "docs")
				require.Equal(t, want, p.GetStates()["docs"].State)
				require.Equal(t, want, w.GetStates()["docs"].State)
				require.Equal(t, tc.disabled, cfg.Config().MCP["docs"].Disabled)
				require.Equal(t, tc.disabled, remote.Config().MCP["docs"].Disabled)
				return w
			}
			toggle := func(w *ClientSet, disable bool) {
				t.Helper()
				if disable {
					require.NoError(t, p.DisableSingle(cfg, "docs"))
				} else {
					connect(w)
					require.NoError(t, p.InitializeSingle(ctx, "docs", cfg))
				}
			}

			first := start(tc.disabled)
			toggle(first, !tc.disabled)
			second := start(!tc.disabled)
			gen := second.currentGen("docs")
			p.Reinitialize(ctx, cfg)
			requireSettled(t, p.Attach(ctx, cfg, []string{"docs"}))
			require.Equal(t, gen, second.currentGen("docs"), "unchanged definitions keep their session choice")
			toggle(second, tc.disabled)
			start(tc.disabled)
			require.False(t, b.leaked.Load())
		})
	}
}

func TestMCPWorkerDisableSlowTeardown(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"reload", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := config.MCPConfig{Type: config.MCPContainer, Image: "docs"}
				cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"docs": m}})
				b := newMCPBridge(t)
				p, w := b.parent, b.serve(t, cfg)
				s, closed := liveSession(t, "search")
				s.addCancel(func() { time.Sleep(2 * workerControlTimeout) })
				w.stubNewSession(t, func() (*ClientSession, error) { return s, nil })
				p.Initialize(t.Context(), cfg)
				require.Equal(t, StateConnected, p.GetStates()["docs"].State)

				done := make(chan error, 1)
				go func() { done <- p.DisableSingle(cfg, "docs") }()
				synctest.Wait()
				require.Equal(t, StateDisabled, w.GetStates()["docs"].State)
				require.NoError(t, closed.Err(), "the old session is still retiring")
				if action == "shutdown" {
					require.NoError(t, p.Close(t.Context()))
					require.NoError(t, w.Close(t.Context()))
					require.ErrorIs(t, closed.Err(), context.Canceled, "shutdown must wait for retirement")
					require.ErrorIs(t, <-done, context.Canceled)
					require.Empty(t, p.GetStates())
					return
				}

				w.stubNewSession(t, func() (*ClientSession, error) { return nil, context.Canceled })
				gen := w.currentGen("docs")
				p.Reinitialize(t.Context(), cfg)

				require.NoError(t, <-done)
				require.Equal(t, gen, w.currentGen("docs"), "reload during teardown must not restart the server")
				require.ErrorIs(t, closed.Err(), context.Canceled)
				require.True(t, w.disabled("docs", m))
				require.True(t, p.disabled("docs", m))
				require.Equal(t, StateDisabled, p.GetStates()["docs"].State)
			})
		})
	}
}

func TestMCPWorkerSessionChoiceExpires(t *testing.T) {
	t.Parallel()
	original := config.MCPConfig{Type: config.MCPStdio, Command: "original", Disabled: true}
	for _, tc := range []struct {
		name    string
		servers config.MCPs
	}{
		{"changed", config.MCPs{"docs": {Type: config.MCPStdio, Command: "replacement", Disabled: true}}},
		{"removed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			b := newMCPBridge(t)
			p := b.parent
			start := func(servers config.MCPs) (*ClientSet, *config.ConfigStore) {
				t.Helper()
				cfg := config.NewTestStore(&config.Config{})
				cfg.AddRuntimeMCP(servers)
				w := b.serve(t, config.NewTestStore(&config.Config{}))
				w.stubNewSession(t, func() (*ClientSession, error) {
					t.Error("stale enable started a transport")
					return nil, context.Canceled
				})
				p.Initialize(ctx, cfg)
				require.NoError(t, p.WaitForInit(ctx))
				require.Len(t, p.GetStates(), len(servers))
				return w, cfg
			}
			w, cfg := start(config.MCPs{"docs": original})
			s, _ := liveSession(t, "search")
			w.stubNewSession(t, func() (*ClientSession, error) { return s, nil })
			require.NoError(t, p.InitializeSingle(ctx, "docs", cfg))
			start(tc.servers)
			start(config.MCPs{"docs": original})
			require.Equal(t, StateDisabled, p.GetStates()["docs"].State)
		})
	}
}

func TestMCPWorkerRuntimeAndEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg, remote := config.NewTestStore(&config.Config{}), config.NewTestStore(&config.Config{})
	cfg.Overrides().EnabledChannels = []string{"editor"}
	b := newMCPBridge(t)
	p, w := b.parent, b.serve(t, remote)
	p.Initialize(ctx, cfg)
	s, _ := liveSession(t, "one")
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	w.stubNewSession(t, func() (*ClientSession, error) {
		close(started)
		<-release
		return s, nil
	})
	m := config.MCPConfig{Type: config.MCPStdio, Command: "$(literal)"}
	names := cfg.AddRuntimeMCP(config.MCPs{"editor": m})
	done := p.Attach(ctx, cfg, names)
	awaitSignal(t, started)
	requirePending(t, done, "Attach returned before the remote attempt settled")
	unblock()
	requireSettled(t, done)
	require.True(t, remote.IsRuntimeMCP("editor"))
	require.False(t, p.RunningWithDifferentConfig("editor", m))
	require.Equal(t, m, remote.Config().MCP["editor"])
	source := bridgeSource(t, p, "editor")
	old := bridgeSource(t, w, "editor")
	s, _ = liveSession(t, "one")
	w.stubNewSession(t, func() (*ClientSession, error) { return s, nil })
	require.NoError(t, p.InitializeSingle(ctx, "editor", cfg))
	require.Equal(t, source.WorkerID(), bridgeSource(t, p, "editor").WorkerID())
	delayed := p.proxy.runtimeRequest(cfg)
	delayed.Names = names
	m.Command = "new-command"
	cfg.AddRuntimeMCP(config.MCPs{"editor": m})
	require.True(t, p.RunningWithDifferentConfig("editor", m))
	_, err := p.ListResources(ctx, cfg, "editor")
	require.ErrorIs(t, err, context.Canceled)
	s, _ = liveSession(t, "two")
	p.Reinitialize(ctx, cfg)
	require.Eventually(t, func() bool {
		info := p.GetStates()["editor"]
		return info.State == StateConnected && info.Config.Command == m.Command
	}, 5*time.Second, time.Millisecond)
	require.NotEqual(t, source.WorkerID(), bridgeSource(t, p, "editor").WorkerID())
	_, err = p.requestWorker(ctx, "mcp.attach", delayed)
	require.NoError(t, err)
	require.Equal(t, m, remote.Config().MCP["editor"])
	_, err = w.RunAdvertisedTool(ctx, remote, old, "one", "{}")
	require.Error(t, err)

	raw, shared := p.broker.Subscribe(ctx), p.SubscribeEvents(ctx)
	w.publishChannelMessage(ctx, "editor", json.RawMessage(`{"content":"hello <world>"}`))
	w.broker.Publish(pubsub.UpdatedEvent, Event{Type: EventPromptsListChanged, Name: "editor"})
	w.broker.Publish(pubsub.UpdatedEvent, Event{Type: EventResourcesListChanged, Name: "editor"})
	event, ok := waitForEvent(t, raw)
	require.True(t, ok)
	require.Equal(t, EventChannelMessage, event.Type)
	require.Equal(t, `<channel source="editor">hello &lt;world&gt;</channel>`, event.ChannelMessage)
	for _, want := range []EventType{EventPromptsListChanged, EventResourcesListChanged} {
		event, ok = waitForEvent(t, shared)
		require.True(t, ok)
		require.Equal(t, want, event.Type)
	}
	w.removeServer("editor")
	require.Eventually(t, func() bool { _, ok := p.GetState("editor"); return !ok }, 5*time.Second, time.Millisecond)
	p.requireNothingRegistered(t, "editor")
}

func TestMCPWorkerAuth(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"login": {
		Type: config.MCPHttp, URL: "https://login.test", OAuth: true, OAuthClientSecret: "private-credential",
	}}})
	b := newMCPBridge(t)
	p := b.parent
	start := func() (*ClientSet, PendingAuthServer) {
		w := b.serve(t, cfg)
		w.stubNewSession(t, func() (*ClientSession, error) { return nil, mcpoauth.ErrInteractiveAuthRequired })
		p.Initialize(ctx, cfg)
		pending := p.PendingAuthMCPs(cfg)
		require.Len(t, pending, 1)
		return w, pending[0]
	}
	_, stale := start()
	w, latest := start()
	require.False(t, w.AuthInProgress())
	require.NotEqual(t, stale.Generation, latest.Generation)
	require.ErrorIs(t, p.AuthenticatePendingMCP(ctx, cfg, stale), context.Canceled)
	s, _ := liveSession(t, "read")
	w.stubNewSession(t, func() (*ClientSession, error) { return s, nil })
	require.NoError(t, p.AuthenticatePendingMCP(ctx, cfg, latest))
	require.Empty(t, p.PendingAuthMCPs(cfg))
	require.Equal(t, StateConnected, p.GetStates()["login"].State)
	finish, abort, err := p.BeginAuth(cfg, "login")
	require.NoError(t, err)
	defer abort()
	require.True(t, w.AuthInProgress())
	_, _, err = p.BeginAuth(cfg, "login")
	require.Error(t, err)
	require.Empty(t, p.MCPAuthURL("login"))
	w.stubNewSession(t, func() (*ClientSession, error) { return nil, errors.New("private-credential") })
	err = finish(ctx)
	require.False(t, w.AuthInProgress())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-credential")
	require.NoError(t, p.DisableSingle(cfg, "login"))
	require.ErrorContains(t, p.AuthenticateMCP(ctx, cfg, "login"), "disabled")
	require.False(t, b.leaked.Load())
}

func TestMCPWorkerClosesUnfinishedAuth(t *testing.T) {
	t.Parallel()
	m := config.MCPConfig{Type: config.MCPHttp, OAuth: true, URL: "https://login.test"}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"login": m, "other": m}})
	b := newMCPBridge(t)
	p, w := b.parent, b.serve(t, cfg)
	w.stubNewSession(t, func() (*ClientSession, error) { return nil, mcpoauth.ErrInteractiveAuthRequired })
	p.Initialize(t.Context(), cfg)
	finish, abort, err := p.BeginAuth(cfg, "login")
	require.NoError(t, err)
	done := w.attemptDone("login")
	require.NotNil(t, done)
	abort()
	require.ErrorIs(t, finish(t.Context()), context.Canceled)
	awaitSignal(t, done)
	require.NotEqual(t, StateStarting, w.GetStates()["login"].State)
	_, abort, err = p.BeginAuth(cfg, "other")
	require.NoError(t, err)
	defer abort()
	done = w.attemptDone("other")
	require.NotNil(t, done)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, w.Close(ctx))
	awaitSignal(t, done)
	require.Zero(t, w.worker.flows.Len())
}

func TestMCPWorkerCloseDeadline(t *testing.T) {
	t.Parallel()
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"test": {Type: config.MCPStdio}}})
	b := newMCPBridge(t)
	p, w := b.parent, b.serve(t, cfg)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s, session := liveSession(t, "late")
	w.stubNewSession(t, func() (*ClientSession, error) {
		close(started)
		<-release
		return s, nil
	})
	go p.Initialize(t.Context(), cfg)
	awaitSignal(t, started)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, w.Close(ctx), context.DeadlineExceeded)
	unblock()
	awaitSignal(t, session.Done())
	require.Error(t, p.WaitForInit(t.Context()))
	require.Empty(t, p.GetStates())
}
