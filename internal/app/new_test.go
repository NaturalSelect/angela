package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/update"
)

func TestMain(m *testing.M) {
	if shim.IsWorker(os.Args) {
		if err := shim.Serve(os.Args, func(ctx context.Context, client shim.Client) shim.Runtime {
			return testWorker{NewWorker(ctx, client)}
		}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

type testWorker struct{ shim.Runtime }

func (w testWorker) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	if method == "app.install" && os.Getenv("ANGELA_TEST_EXIT_ON_INSTALL") == "1" {
		os.Exit(31)
	}
	return w.Runtime.Handle(ctx, method, data)
}

// mustConnectTestDB opens a real, migrated SQLite database in dataDir for
// New to wrap, mirroring how production connects before calling New.
// Cleanup releases the pooled connection.
func mustConnectTestDB(t *testing.T, dataDir string) *sql.DB {
	t.Helper()
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	return conn
}

// stubUpdateDefault replaces update.Default with a client that always
// fails, so New's background checkForUpdates goroutine never attempts a
// real network call during these tests.
func stubUpdateDefault(t *testing.T) {
	t.Helper()
	original := update.Default
	update.Default = fakeUpdateClient{err: errors.New("network disabled in test")}
	t.Cleanup(func() { update.Default = original })
}

// newUnconfiguredStore returns a ConfigStore with no providers, so
// Config.IsConfigured reports false and New skips coder-agent
// initialization.
func newUnconfiguredStore(dataDir string) *config.ConfigStore {
	cfg := &config.Config{
		Options:   &config.Options{DataDirectory: dataDir},
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}
	return config.NewTestStore(cfg)
}

// newOfflineConfiguredStore returns a ConfigStore with a single
// openai-compatible provider pointed at an unroutable local address, so
// Config.IsConfigured reports true and agent.NewCoordinator can build a
// real coordinator without ever making network I/O. It mirrors the recipe
// internal/agent/agenttest.NewCoordinator uses.
func newOfflineConfiguredStore(dataDir string) *config.ConfigStore {
	return newConfiguredStore(dataDir, "http://127.0.0.1:0/v1")
}

// newConfiguredStore is newOfflineConfiguredStore with the provider's base
// URL left to the caller, for tests that serve the model from a local
// httptest server.
func newConfiguredStore(dataDir, baseURL string) *config.ConfigStore {
	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: baseURL,
		APIKey:  "test",
		Models:  []config.ProviderModel{{Model: catwalk.Model{ID: "test-model", DefaultMaxTokens: 4096}}},
	})
	selected := config.SlotDefinition{Provider: "test-openai-compat", Model: "test-model"}
	cfg := &config.Config{
		Options:   &config.Options{DataDirectory: dataDir},
		Providers: providers,
		Slots: map[config.SlotName]config.SlotDefinition{
			config.SlotMain:  selected,
			config.SlotChore: selected,
		},
	}
	store := config.NewTestStore(cfg)
	store.SetupAgents()

	// Keep coordinator construction cheap and free of sub-agent tool
	// wiring, mirroring agenttest.NewCoordinator.
	coderCfg := store.Config().Agents[config.AgentCoder]
	coderCfg.AllowedTools = &config.AllowedToolSet{Kind: config.ToolSetScope}
	store.Config().Agents[config.AgentCoder] = coderCfg

	return store
}

func TestListCompletionFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "src"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "src", "test.go"), nil, 0o600))
	store, err := config.NewExecutionStore(config.ExecutionSettings{Directory: root, Options: &config.Options{}})
	require.NoError(t, err)

	files, err := ListCompletionFiles(t.Context(), store, 0, 0)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"main.go", filepath.FromSlash("src/"), filepath.Join("src", "test.go")}, files)

	w := worker{store: store}
	body, err := w.Handle(t.Context(), "workspace.listCompletionFiles", []byte(`{"depth":1,"limit":10}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &files))
	require.ElementsMatch(t, []string{"main.go", filepath.FromSlash("src/")}, files)
	body, err = w.Handle(t.Context(), "workspace.listCompletionFiles", []byte(`{"depth":0,"limit":1}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &files))
	require.Len(t, files, 1)
}

func newWorkerStore(t *testing.T, switchable bool) *config.ConfigStore {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("ANGELA_GLOBAL_CONFIG", filepath.Join(home, ".config", "angela"))
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")

	ctx := t.Context()
	project, dataDir := t.TempDir(), t.TempDir()
	cfg := newOfflineConfiguredStore(dataDir).Config()
	data, err := json.Marshal(config.Config{Providers: cfg.Providers, Slots: cfg.Slots})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), data, 0o600))
	worker, err := shim.Start(ctx, shim.Options{Directory: project, Switchable: switchable}, sandbox.Policy{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.Close() })
	store, err := config.LoadWorkspace(ctx, project, dataDir, false, worker)
	require.NoError(t, err)

	return store
}

func TestNew_WorkerLossDuringBind(t *testing.T) {
	t.Setenv("ANGELA_TEST_EXIT_ON_INSTALL", "1")
	ctx := t.Context()
	store := newWorkerStore(t, false)
	worker := store.Execution()
	dataDir := store.Config().Options.DataDirectory

	// NOTE: Close joins the loss callback even when Bind returns first.
	before := lspStates.Copy()
	t.Cleanup(func() { lspStates.Reset(before) })
	lspStates.Set(t.Name(), LSPClientInfo{})
	application, err := New(ctx, mustConnectTestDB(t, dataDir), store, nil)
	require.Error(t, err)
	require.Nil(t, application)
	require.Equal(t, shim.Unavailable, worker.State().Phase)
	files, err := ListCompletionFiles(ctx, store, 1, 10)
	require.ErrorIs(t, err, shim.ErrUnavailable)
	require.Empty(t, files, "worker loss must not expose the host's angela.json")
	require.NoError(t, worker.Close())
	require.NotContains(t, GetLSPStates(), t.Name())
}

func TestNew_WorkerReplacement(t *testing.T) {
	stubUpdateDefault(t)
	before := lspStates.Copy()
	t.Cleanup(func() { lspStates.Reset(before) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store := newWorkerStore(t, true)
	root := t.TempDir()
	mgr := skills.NewManager(nil, nil, nil, skills.WithResolvedPaths([]string{root}), skills.WithDiscoverySource(func() skills.DiscoveryConfig {
		return skills.DiscoveryConfig{Worker: store.Execution(), WorkingDir: store.WorkingDir(), SkillsPaths: []string{root}}
	}))
	defer mgr.Shutdown()
	app, err := New(ctx, mustConnectTestDB(t, store.Config().Options.DataDirectory), store, mgr)
	require.NoError(t, err)
	defer app.Shutdown()
	require.NoError(t, app.MCPClients.WaitForInit(ctx))
	generation := app.Worker.Generation()
	release, err := app.Admit()
	require.NoError(t, err)
	err = app.ChangeSandbox(ctx, generation, sandbox.Policy{})
	release()
	require.ErrorIs(t, err, shim.ErrActiveOperations)
	require.Equal(t, generation, app.Worker.Generation())

	writeReloadSkill(t, root, "replacement")
	require.NotContains(t, reloadActiveNames(app), "replacement")
	// NOTE: Startup can still hold a lease after MCP reports ready.
	for {
		err = app.ChangeSandbox(ctx, generation, sandbox.Policy{})
		if !errors.Is(err, shim.ErrActiveOperations) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	require.NoError(t, err)
	require.Equal(t, generation+1, app.Worker.Generation())
	require.Contains(t, reloadActiveNames(app), "replacement")
	require.NoError(t, app.MCPClients.WaitForInit(ctx))
	require.ErrorContains(t, app.ChangeSandbox(ctx, generation, sandbox.Policy{}), "review")

	var progress bytes.Buffer
	opts := shell.RunOptions{Command: "echo first; echo second >&2; exit 3"}
	result, err := app.RunShell(ctx, opts, func(text string) { progress.WriteString(text) })
	require.NoError(t, err)
	require.Equal(t, 3, result.ExitCode)
	require.Equal(t, "first\nsecond\n", result.Output)
	require.Equal(t, result.Output, progress.String())
	result, err = app.RunShell(ctx, shell.RunOptions{Command: "echo buffered"}, nil)
	require.NoError(t, err)
	require.Equal(t, "buffered\n", result.Output)

	path := filepath.Join(store.WorkingDir(), "document.pdf")
	content := []byte("%PDF-1.7\n\x00\xff\n%%EOF")
	require.NoError(t, os.WriteFile(path, content, 0o600))
	files, err := app.ReadAttachments(ctx, []string{"document.pdf"})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, content, files[0].Content)

	require.NoError(t, app.Worker.Close())
	_, err = app.ReadAttachments(ctx, []string{path})
	require.ErrorIs(t, err, shim.ErrUnavailable)
	_, err = app.RunShell(ctx, opts, nil)
	require.ErrorIs(t, err, shim.ErrUnavailable)
	_, err = app.Reload(ctx)
	require.ErrorIs(t, err, shim.ErrUnavailable)
}

// TestNew_Unconfigured_WiresCoreServicesAndSkipsAgentInit drives New
// through its full construction path with no providers configured: it
// wires every core service against a real (temp) database, runs
// setupEvents for real, and returns before ever touching InitCoderAgent or
// the LSP callback wiring.
func TestNew_Unconfigured_WiresCoreServicesAndSkipsAgentInit(t *testing.T) {
	stubUpdateDefault(t)

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	store := newUnconfiguredStore(dataDir)
	skillsMgr := skills.NewManager(nil, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	application, err := New(ctx, conn, store, skillsMgr)
	require.NoError(t, err)
	require.NotNil(t, application)
	defer application.Shutdown()

	require.NotNil(t, application.Sessions)
	require.NotNil(t, application.Messages)
	require.NotNil(t, application.History)
	require.NotNil(t, application.Permissions)
	require.NotNil(t, application.Questions)
	require.NotNil(t, application.FileTracker)
	require.NotNil(t, application.Undo)
	require.NotNil(t, application.LSPManager)
	require.Nil(t, application.AgentCoordinator, "unconfigured config must not initialize a coder agent")

	// setupEvents wires app.Sessions into app.events for real; creating a
	// session should surface as an event on Events.
	events := application.Events(ctx)
	time.Sleep(20 * time.Millisecond)

	_, err = application.Sessions.Create(ctx, "hello")
	require.NoError(t, err)

	select {
	case ev := <-events:
		require.NotNil(t, ev.Payload)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session creation to fan into app.Events")
	}
}

// TestNew_Configured_InitializesCoderAgent drives New with a single
// offline-resolvable provider configured, so Config.IsConfigured reports
// true and New must run InitCoderAgent through to a real agent.Coordinator.
func TestNew_Configured_InitializesCoderAgent(t *testing.T) {
	stubUpdateDefault(t)

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	store := newOfflineConfiguredStore(dataDir)
	skillsMgr := skills.NewManager(nil, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	application, err := New(ctx, conn, store, skillsMgr)
	require.NoError(t, err)
	require.NotNil(t, application)
	defer application.Shutdown()

	require.NotNil(t, application.AgentCoordinator, "configured provider must initialize a coder agent")
	require.False(t, application.AgentCoordinator.IsSessionBusy("nonexistent-session"))
}

// TestNew_ConfiguredButNoCoderAgent_ReturnsWrappedError verifies that
// New wraps the InitCoderAgent error rather than swallowing it: a
// config with an enabled provider (so IsConfigured is true) but no
// coder agent set up (SetupAgents was never called) must fail New
// itself instead of returning a half-initialized App.
func TestNew_ConfiguredButNoCoderAgent_ReturnsWrappedError(t *testing.T) {
	stubUpdateDefault(t)

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []config.ProviderModel{{Model: catwalk.Model{ID: "test-model", DefaultMaxTokens: 4096}}},
	})
	cfg := &config.Config{
		Options:   &config.Options{DataDirectory: dataDir},
		Providers: providers,
	}
	// Deliberately skip store.SetupAgents(), so cfg.Agents[config.AgentCoder]
	// stays unset and initCoderAgent fails.
	store := config.NewTestStore(cfg)
	skillsMgr := skills.NewManager(nil, nil, nil)

	application, err := New(context.Background(), conn, store, skillsMgr)
	require.Nil(t, application)
	require.ErrorContains(t, err, "failed to initialize coder agent")
	// NOTE: No caller can run Shutdown after New fails.
	require.Eventually(t, func() bool { return lspBroker.GetSubscriberCount() == 0 }, time.Second, time.Millisecond)
}

// TestApp_RunNonInteractive_InvalidModelOverride verifies that
// RunNonInteractive surfaces a wrapped model-override error before
// touching MCP initialization, UpdateModels, or session resolution:
// with an offline-resolvable coordinator successfully (re)initialized,
// an unmatched --model flag must fail fast without ever dispatching an
// agent run.
func TestApp_RunNonInteractive_InvalidModelOverride(t *testing.T) {
	stubUpdateDefault(t)

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	store := newOfflineConfiguredStore(dataDir)
	skillsMgr := skills.NewManager(nil, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	application, err := New(ctx, conn, store, skillsMgr)
	require.NoError(t, err)
	defer application.Shutdown()

	_, err = application.RunNonInteractive(ctx, io.Discard, "prompt", "does-not-exist-model", "", nil, "", false)
	require.ErrorContains(t, err, "failed to override models")
}

// newModelServer serves one chat-completions SSE reply carrying text for
// every request. When started is non-nil it is closed once the first
// request arrives, and every reply is held back until the request is
// cancelled or the test ends, which lets a test cancel a run that is
// mid-flight.
func newModelServer(t *testing.T, text string, started chan<- struct{}) *httptest.Server {
	t.Helper()
	var once sync.Once
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if started != nil {
			once.Do(func() { close(started) })
			// NOTE: The session title is requested on a context the run's
			// cancel does not reach, so that request outlives the run and
			// must be let go for the server to close.
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		encoded, err := json.Marshal(text)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"}}]}`+"\n\n")
		fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", encoded)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	return server
}

// newRunApp builds an App whose coder agent talks to baseURL, the way
// `angela run` does before RunNonInteractive.
func newRunApp(t *testing.T, baseURL string) *App {
	t.Helper()
	stubUpdateDefault(t)

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	store := newConfiguredStore(dataDir, baseURL)
	// NOTE: Loading a real config fills in the default attribution, which
	// the Bash tool's description needs; the test store skips that step.
	store.Config().Options.Attribution = &config.Attribution{
		TrailerStyle:  config.TrailerStyleAssistedBy,
		GeneratedWith: true,
	}
	application, err := New(t.Context(), conn, store, skills.NewManager(nil, nil, nil))
	require.NoError(t, err)
	t.Cleanup(application.Shutdown)
	return application
}

// TestApp_RunNonInteractive_ReturnsTheFinalResponse drives the default,
// in-process path of `angela run` against a fake model and checks the text
// it hands back, which is what --output writes to its file.
func TestApp_RunNonInteractive_ReturnsTheFinalResponse(t *testing.T) {
	server := newModelServer(t, "the final answer", nil)
	application := newRunApp(t, server.URL+"/v1")

	var streamed bytes.Buffer
	final, err := application.RunNonInteractive(t.Context(), &streamed, "prompt", "", "", nil, "", false)
	require.NoError(t, err)
	require.Equal(t, "the final answer", final)
	require.Contains(t, streamed.String(), "the final answer", "the conversation still streams to the output writer")
}

type gatedOutput struct {
	writer io.Writer
	ready  <-chan struct{}
}

func (w gatedOutput) Write(p []byte) (int, error) {
	<-w.ready
	return w.writer.Write(p)
}

func completedReply(text string) agent.RunResult {
	return agent.RunResult{
		RunComplete: notify.RunComplete{SessionID: "session", MessageID: "reply", Text: text},
		Result: &fantasy.AgentResult{Response: fantasy.Response{
			Content: fantasy.ResponseContent{fantasy.TextContent{Text: text}},
		}},
	}
}

func TestStreamRunOutput(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		snapshots []string
		final     string
		stdout    string
		slow      bool
	}{
		{"completion while writing prefix", []string{"OLD"}, "OLDTAIL", "OLDTAIL\n", true},
		{"short retry", []string{"OLD", "", "XY"}, "XY", "OLD\nXY\n", false},
		{"long retry with explicit reset", []string{"OLD", "", "OLDTAIL"}, "OLDTAIL", "OLD\nOLDTAIL\n", false},
		{"long retry without common prefix", []string{"OLD", "ABCDE"}, "ABCDE", "OLD\nABCDE\n", false},
		{"reset only seen at completion", []string{"OLD"}, "NEW", "OLD\nNEW\n", false},
		{"ordinary deltas", []string{"OLD", "OLDTAIL", "OLDTAIL"}, "OLDTAIL", "OLDTAIL\n", false},
		{"ordinary leading whitespace", []string{"\n", "\nanswer"}, "\nanswer", "answer\n", false},
		{"no snapshots", nil, "answer", "answer\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			events := make(chan pubsub.Event[message.Message])
			done := make(chan agent.RunResult, 1)
			ready := make(chan struct{})
			go func() {
				for _, text := range tc.snapshots {
					msg := message.Message{ID: "reply", SessionID: "session", Role: message.Assistant}
					if text != "" {
						msg.AppendContent(text)
					}
					select {
					case events <- pubsub.Event[message.Message]{Type: pubsub.UpdatedEvent, Payload: msg}:
					case <-t.Context().Done():
						return
					}
				}
				done <- completedReply(tc.final)
				close(ready)
			}()

			file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
			require.NoError(t, err)
			defer file.Close()
			var output io.Writer = file
			if tc.slow {
				output = gatedOutput{writer: file, ready: ready}
			}
			final, err := streamRunOutput(t.Context(), output, "session", events, done, func() {}, false)
			require.NoError(t, err)
			require.Equal(t, tc.final, final)
			stdout, err := os.ReadFile(file.Name())
			require.NoError(t, err)
			require.Equal(t, tc.stdout, string(stdout))
		})
	}
}

func TestStreamRunOutput_FinalWriteError(t *testing.T) {
	t.Parallel()

	done := make(chan agent.RunResult, 1)
	done <- completedReply("answer")
	reader, writer := io.Pipe()
	require.NoError(t, reader.Close())
	defer writer.Close()
	final, err := streamRunOutput(t.Context(), writer, "session", nil, done, func() {}, false)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Empty(t, final)
}

// TestApp_RunNonInteractive_CancelledRunIsAnError pins that a run cut short
// reports an error instead of empty text. An empty result with no error
// would let --output empty its file and exit 0.
func TestApp_RunNonInteractive_CancelledRunIsAnError(t *testing.T) {
	started := make(chan struct{})
	server := newModelServer(t, "", started)
	application := newRunApp(t, server.URL+"/v1")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()

	final, err := application.RunNonInteractive(ctx, io.Discard, "prompt", "", "", nil, "", false)
	require.Error(t, err)
	require.Empty(t, final)
}

// TestFinalResponseText covers how a coordinator outcome becomes the text
// of a run's final response.
func TestFinalResponseText(t *testing.T) {
	t.Parallel()

	result := func(text string) *fantasy.AgentResult {
		return &fantasy.AgentResult{Response: fantasy.Response{
			Content: fantasy.ResponseContent{fantasy.TextContent{Text: text}},
		}}
	}

	t.Run("text of the final response", func(t *testing.T) {
		t.Parallel()
		run := result("\nfirst ")
		run.Response.Content = append(run.Response.Content, fantasy.ReasoningContent{Text: "private"}, &fantasy.TextContent{Text: "second\n"})
		got, err := finalResponseText(run, nil)
		require.NoError(t, err)
		require.Equal(t, "\nfirst second\n", got)
	})

	t.Run("a response without text is an empty result, not an error", func(t *testing.T) {
		t.Parallel()
		got, err := finalResponseText(&fantasy.AgentResult{}, nil)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("cancellation", func(t *testing.T) {
		t.Parallel()
		for name, cancelled := range map[string]error{
			"context canceled":  context.Canceled,
			"wrapped":           fmt.Errorf("stream: %w", context.Canceled),
			"request cancelled": agent.ErrRequestCancelled,
		} {
			got, err := finalResponseText(result("partial"), cancelled)
			require.ErrorIs(t, err, agent.ErrRequestCancelled, name)
			require.Empty(t, got, name)
		}
	})

	t.Run("failure", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("boom")
		got, err := finalResponseText(nil, boom)
		require.ErrorIs(t, err, boom)
		require.ErrorContains(t, err, "agent processing failed")
		require.Empty(t, got)
	})

	t.Run("output cut off by the token limit is an error", func(t *testing.T) {
		t.Parallel()
		response := fantasy.Response{
			Content:      fantasy.ResponseContent{fantasy.TextContent{Text: "stops mid-sen"}},
			FinishReason: fantasy.FinishReasonLength,
		}
		truncated := &fantasy.AgentResult{
			Steps:    []fantasy.StepResult{{Response: response}},
			Response: response,
		}
		got, err := finalResponseText(truncated, nil)
		require.ErrorIs(t, err, agent.ErrOutputTruncated)
		require.Empty(t, got)
	})

	t.Run("no result", func(t *testing.T) {
		t.Parallel()
		got, err := finalResponseText(nil, nil)
		require.ErrorContains(t, err, "without a result")
		require.Empty(t, got)
	})
}

// TestNew_SpilledToolOutputIsReadableWithoutPrompt pins the wiring in New:
// the model is told to Read spilled tool output by path, and that read
// must not prompt even though the data directory lies outside the
// working directory.
func TestNew_SpilledToolOutputIsReadableWithoutPrompt(t *testing.T) {
	stubUpdateDefault(t)

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	store := newUnconfiguredStore(dataDir)
	skillsMgr := skills.NewManager(nil, nil, nil)

	application, err := New(t.Context(), conn, store, skillsMgr)
	require.NoError(t, err)
	defer application.Shutdown()

	// An unattended session refuses what would need a prompt instead of
	// blocking on one, which keeps the negative case below from hanging.
	application.Permissions.SetSessionUnattended("s1", true)
	gateRead := func(callID, path string) permission.Decision {
		return application.Permissions.Gate(t.Context(), permission.GateRequest{
			SessionID:  "s1",
			ToolCallID: callID,
			Access:     permission.Access{Tool: "read", Action: permission.ActionRead, Path: path},
		})
	}

	spilled := filepath.Join(agent.ToolOutputRoot(dataDir), "s1", "output-1.txt")
	require.True(t, gateRead("c1", spilled).Allowed(), "reading spilled output must not prompt")

	elsewhere := filepath.Join(dataDir, "other", "file.txt")
	require.False(t, gateRead("c2", elsewhere).Allowed(),
		"the rest of the data directory must stay behind the prompt")
}

// TestNew_InvalidPermissionsPromptPolicy verifies New rejects an
// unrecognized permissions.prompt value before constructing any service,
// matching the validation ParsePromptPolicy performs.
func TestNew_InvalidPermissionsPromptPolicy(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	cfg := &config.Config{
		Options:     &config.Options{DataDirectory: dataDir},
		Providers:   csync.NewMap[string, config.ProviderConfig](),
		Permissions: &config.Permissions{Prompt: "not-a-real-policy"},
	}
	store := config.NewTestStore(cfg)
	skillsMgr := skills.NewManager(nil, nil, nil)

	application, err := New(context.Background(), conn, store, skillsMgr)
	require.Nil(t, application)
	require.ErrorContains(t, err, "invalid permissions prompt policy")
}

// TestNew_InvalidPermissionRule verifies New surfaces a CompilePolicy error
// for a malformed permission rule pattern.
func TestNew_InvalidPermissionRule(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	conn := mustConnectTestDB(t, dataDir)
	cfg := &config.Config{
		Options:   &config.Options{DataDirectory: dataDir},
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Permissions: &config.Permissions{
			Rules: []permission.Rule{{Pattern: "["}},
		},
	}
	store := config.NewTestStore(cfg)
	skillsMgr := skills.NewManager(nil, nil, nil)

	application, err := New(context.Background(), conn, store, skillsMgr)
	require.Nil(t, application)
	require.ErrorContains(t, err, "invalid pattern")
}

// TestNew_SandboxRespectsNoDockerSandboxOverride covers the
// store.Overrides().NoDockerSandbox wiring feeding New's Sandbox
// field: with InDocker forced true, New must still resolve a
// DockerSandbox passthrough (IsInSandbox always true) by default, but
// switch to a not-yet-entered LandlockSandbox (IsInSandbox false) once
// the --no-docker-sandbox override is set. Not parallel: it mutates
// the package-level sandbox.InDocker var, and no other test in this
// package calls EnterSandbox for real, so the process-global "entered"
// state Landlock tracks never gets set here.
func TestNew_SandboxRespectsNoDockerSandboxOverride(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Docker detection only matters on Linux")
	}

	orig := sandbox.InDocker
	sandbox.InDocker = func() bool { return true }
	t.Cleanup(func() { sandbox.InDocker = orig })

	tests := []struct {
		name            string
		noDockerSandbox bool
		wantInSandbox   bool
	}{
		{"unset defers to the Docker/OCI container", false, true},
		{"set forces Landlock even inside the container", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubUpdateDefault(t)

			dataDir := t.TempDir()
			conn := mustConnectTestDB(t, dataDir)
			store := newUnconfiguredStore(dataDir)
			store.Overrides().NoDockerSandbox = tt.noDockerSandbox
			skillsMgr := skills.NewManager(nil, nil, nil)

			application, err := New(context.Background(), conn, store, skillsMgr)
			require.NoError(t, err)
			defer application.Shutdown()

			require.Equal(t, tt.wantInSandbox, application.Sandbox.IsInSandbox())
		})
	}
}
