package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/undo"
)

type worker struct {
	ctx        context.Context
	peer       shim.Client
	mu         sync.RWMutex
	store      *config.ConfigStore
	clients    *mcp.ClientSet
	manager    *lsp.Manager
	lspMu      sync.Mutex
	lspStartup sync.Once
	tools      *agent.ExecutionWorker
	locks      *fsext.FileLocks
	output     *os.File
}

func NewWorker(ctx context.Context, peer shim.Client) shim.Runtime {
	shell.GetBackgroundShellManager().SetGeneration(shim.Generation(peer))
	return &worker{ctx: ctx, peer: peer}
}

func (w *worker) install(_ context.Context, settings config.ExecutionSettings) (struct{}, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.store != nil {
		if err := w.store.Install(settings); err != nil {
			return struct{}{}, err
		}
		w.clients.PruneSessionChoices(settings.MCP)
		return struct{}{}, nil
	}
	level := slog.LevelInfo
	if settings.Options.Debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(workerLogHandler{peer: w.peer, level: level}))
	store, err := config.NewExecutionStore(settings)
	if err != nil {
		return struct{}{}, err
	}
	w.store = store
	w.locks = fsext.NewFileLocks(settings.Options.DataDirectory)
	w.manager = lsp.NewManager(store, w.locks)
	w.manager.SetCallback(w.lspChanged)
	w.clients = mcp.NewClientSet()
	w.clients.ServeWorker(w.ctx, w.peer, store)
	w.tools = agent.NewExecutionWorker(w.peer, store, w.manager, w.clients, w.locks, settings.ReadRoots...)
	return struct{}{}, w.tools.Ready()
}

func (w *worker) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch {
	case strings.HasPrefix(method, "config."):
		return config.WorkerRequest(ctx, method, data)
	case method == "skills.discover":
		return skills.WorkerDiscover(ctx, data)
	case method == "app.install":
		return shim.Handle(w.install)(ctx, data)
	case method == "app.env":
		return shim.Handle(func(_ context.Context, in EnvChange) (struct{}, error) {
			if !shim.CanSetEnv(in.Name) {
				return struct{}{}, errors.New("reserved worker bootstrap variable")
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.tools != nil {
				defer w.tools.ResetTools()
			}
			if in.Remove {
				return struct{}{}, os.Unsetenv(in.Name)
			}
			return struct{}{}, os.Setenv(in.Name, in.Value)
		})(ctx, data)
	}
	w.mu.RLock()
	ready := w.store != nil
	w.mu.RUnlock()
	if !ready {
		return nil, shim.ErrUnavailable
	}
	switch {
	case strings.HasPrefix(method, "workspace."):
		return w.workspaceRequest(ctx, method, data)
	case strings.HasPrefix(method, "tool."):
		return w.tools.Handle(ctx, method, data)
	case strings.HasPrefix(method, "mcp."):
		return w.clients.WorkerRequest(ctx, method, data)
	case strings.HasPrefix(method, "agent."):
		return agent.WorkerRequest(ctx, w.peer, w.store, method, data)
	case method == "prompt.context":
		return prompt.WorkerContext(ctx, w.store, data)
	case method == "undo.file":
		return undo.WorkerFile(ctx, w.locks, data)
	case method == "shell.run":
		return shim.Handle(w.runShell)(ctx, data)
	case method == "lsp.status":
		return json.Marshal(w.manager.Snapshot())
	case method == "lsp.track":
		var paths map[string]string
		if err := json.Unmarshal(data, &paths); err != nil {
			return nil, err
		}
		w.lspStartup.Do(func() {
			w.manager.TrackConfigured(w.ctx)
			w.manager.Resume(paths)
		})
		return nil, nil
	case method == "lsp.start":
		var path string
		if err := json.Unmarshal(data, &path); err != nil {
			return nil, err
		}
		w.manager.Start(w.ctx, path)
		return nil, nil
	case method == "lsp.stop":
		// NOTE: Finish or suppress a pending restart before stopping servers.
		w.lspStartup.Do(func() {})
		return nil, w.manager.StopChecked(ctx)
	case method == "app.commands":
		list, err := commands.LoadCustomCommands(w.store.Config())
		if err != nil {
			return nil, err
		}
		return json.Marshal(list)
	case method == "app.attachment":
		var req attachmentRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		file, err := message.ReadAttachment(ctx, req.Path, req.Remaining)
		if err != nil {
			return nil, err
		}
		content := file.Content
		file.Content = nil
		return shim.PackMedia(ctx, w.peer, "app.media", req.ID, file, content)
	case method == "app.openOutput":
		// NOTE: Unix paths need not be valid UTF-8. Never JSON-decode them.
		path := string(data)
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.output != nil {
			return nil, errors.New("output file already open")
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
		w.output = file
		return nil, err
	case method == "app.saveOutput":
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.output == nil {
			return nil, errors.New("no output file open")
		}
		file := w.output
		w.output = nil
		return nil, errors.Join(WriteRunOutput(file, string(data)), file.Close())
	}
	return nil, fmt.Errorf("unknown execution request %q", method)
}

func (a *App) ReadAttachments(ctx context.Context, paths []string) ([]message.Attachment, error) {
	if a.Worker == nil {
		return message.ReadAttachments(ctx, paths, a.config.Config().RecordingByteLimit())
	}
	release, err := a.Worker.Admit()
	if err != nil {
		return nil, err
	}
	defer release()
	return message.ReadAttachmentsWith(ctx, paths, a.config.Config().RecordingByteLimit(), a.readAttachment)
}

type attachmentRequest struct {
	ID        string
	Path      string
	Remaining int64
}

func (a *App) readAttachment(ctx context.Context, path string, remaining int64) (message.Attachment, error) {
	var file message.Attachment
	req := attachmentRequest{ID: rand.Text(), Path: path, Remaining: remaining}
	body, err := json.Marshal(req)
	if err != nil {
		return file, err
	}
	call := shim.MediaRequest{Method: "app.attachment", ID: req.ID, Limit: remaining, Body: body}
	err = a.attachments.Call(ctx, a.Worker, call, &file, &file.Content)
	return file, err
}

func WriteRunOutput(file *os.File, final string) error {
	// NOTE: Redirected stdout may be a regular file containing prior output.
	if info, err := file.Stat(); file != os.Stdout && err == nil && info.Mode().IsRegular() {
		if err := file.Truncate(0); err != nil {
			return fmt.Errorf("failed to clear output file: %w", err)
		}
	}
	if final = strings.TrimSpace(final); final != "" {
		if _, err := file.WriteString(final + "\n"); err != nil {
			return fmt.Errorf("failed to write output file: %w", err)
		}
	}
	return nil
}

func (w *worker) Idle() error {
	if shell.GetBackgroundShellManager().HasPendingJobs() {
		return errors.New("collect output or stop background jobs before changing sandbox")
	}
	if w.clients != nil && w.clients.AuthInProgress() {
		return errors.New("finish pending MCP authorization before changing sandbox")
	}
	return nil
}

func (w *worker) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.store == nil {
		return nil
	}
	if w.output != nil {
		_ = w.output.Close()
	}
	shell.GetBackgroundShellManager().KillAll(ctx)
	err := errors.Join(w.clients.Close(ctx), w.manager.StopChecked(ctx))
	if busy := containermcp.WaitIdle(ctx); len(busy) > 0 {
		err = errors.Join(err, fmt.Errorf("container servers still running: %s", strings.Join(busy, ", ")))
	}
	return errors.Join(err, ctx.Err())
}

type EnvChange struct {
	Name, Value string
	Remove      bool
}

type shellRequest struct {
	Command string
	Width   int
	ID      string
	Stream  bool
}

type shellProgress struct {
	ID   string
	Data []byte
}

type shellReply struct {
	ExitCode int
	Tail     []byte
}

func (w *worker) runShell(ctx context.Context, in shellRequest) (shellReply, error) {
	// NOTE: Bound even a single large builtin write. Byte slices survive split
	// UTF-8 characters and don't expand HTML characters into JSON escapes.
	const chunkSize = 1 << 20
	var sent int
	var sendErr error
	send := func(text string) {
		for len(text) > 0 && sendErr == nil {
			n := min(len(text), chunkSize)
			sendErr = w.peer.Request(ctx, "shell.progress", shellProgress{in.ID, []byte(text[:n])}, nil)
			if sendErr != nil {
				return
			}
			sent += n
			text = text[n:]
		}
	}

	opts := shell.RunOptions{Command: in.Command, Cwd: w.store.WorkingDir(), TermWidth: in.Width}
	var result shell.CaptureResult
	var err error
	if in.Stream {
		result, err = shell.RunAndCaptureStream(ctx, opts, send)
	} else {
		// NOTE: The non-streaming path orders stdout before stderr.
		result, err = shell.RunAndCapturePTY(ctx, opts)
		if len(result.Output) > chunkSize {
			send(result.Output)
		}
	}
	if err != nil {
		return shellReply{}, err
	}
	// NOTE: Short output can still fit in a reply after cancellation.
	tail := result.Output[sent:]
	if sendErr != nil && len(tail) > chunkSize {
		return shellReply{}, sendErr
	}
	return shellReply{ExitCode: result.ExitCode, Tail: []byte(tail)}, nil
}

func (a *App) RunShell(ctx context.Context, opts shell.RunOptions, progress func(string)) (shell.CaptureResult, error) {
	if a.Worker == nil {
		if progress == nil {
			return shell.RunAndCapturePTY(ctx, opts)
		}
		return shell.RunAndCaptureStream(ctx, opts, progress)
	}
	in := shellRequest{Command: opts.Command, Width: opts.TermWidth, ID: rand.Text(), Stream: progress != nil}
	var mu sync.Mutex
	var output strings.Builder
	var finished bool
	receive := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		// NOTE: A disconnect can leave a progress callback in flight.
		if finished {
			return
		}
		output.WriteString(text)
		if progress != nil {
			progress(text)
		}
	}
	a.progress.Store(in.ID, receive)
	defer a.progress.Delete(in.ID)

	var reply shellReply
	err := a.Worker.Request(ctx, "shell.run", in, &reply)
	if err == nil && len(reply.Tail) > 0 {
		receive(string(reply.Tail))
	}
	mu.Lock()
	defer mu.Unlock()
	finished = true
	return shell.CaptureResult{Output: output.String(), ExitCode: reply.ExitCode}, err
}

type lspChange struct {
	Name       string
	StartPath  string
	State      lsp.ServerState
	Diagnostic bool
	Count      int
	Counts     lsp.DiagnosticCounts
}

func (w *worker) lspChanged(name string, client *lsp.Client) {
	// NOTE: Register before sampling so diagnostics published during
	// initialization are included and new ones cannot overtake the snapshot.
	w.lspMu.Lock()
	defer w.lspMu.Unlock()
	// NOTE: TrackConfigured may finish after an on-demand start.
	if current, ok := w.manager.Clients().Get(name); ok && current != client {
		return
	}
	msg := lspChange{Name: name, State: lsp.StateUnstarted}
	if client != nil {
		msg.State = client.GetServerState()
		if msg.State == lsp.StateReady {
			msg.StartPath = client.StartPath()
		}
		switch msg.State {
		case lsp.StateUnstarted, lsp.StateStopped, lsp.StateDisabled:
			client.SetDiagnosticsCallback(nil)
		default:
			client.SetDiagnosticsCallback(func(name string, count int) {
				w.lspDiagnostics(name, client, count)
			})
			msg.Count = client.DiagnosticCount()
			msg.Counts = client.GetDiagnosticCounts()
		}
	}
	_ = w.peer.Request(w.ctx, "lsp.event", msg, nil)
}

func (w *worker) lspDiagnostics(name string, client *lsp.Client, count int) {
	w.lspMu.Lock()
	defer w.lspMu.Unlock()
	if current, _ := w.manager.Clients().Get(name); current != client {
		return
	}
	change := lspChange{Name: name, Diagnostic: true, Count: count, Counts: client.GetDiagnosticCounts()}
	_ = w.peer.Request(w.ctx, "lsp.event", change, nil)
}

func (a *App) workerEvent(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch {
	case strings.HasPrefix(method, "tool."):
		return a.execution.Handle(ctx, method, data)
	case strings.HasPrefix(method, "mcp."):
		return a.MCPClients.WorkerEvent(ctx, method, data)
	case method == "agent.authURL":
		return nil, agent.WorkerAuthURL(a.Worker, data)
	case method == "app.media":
		return nil, a.attachments.Receive(data)
	case method == "app.log":
		return shim.Handle(logWorkerEvent)(ctx, data)
	case method == "shell.progress":
		var msg shellProgress
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		fn, ok := a.progress.Load(msg.ID)
		if !ok {
			return nil, errors.New("unknown shell progress request")
		}
		fn.(func(string))(string(msg.Data))
		return nil, nil
	case method == "lsp.event":
		var msg lspChange
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		// NOTE: Loss can race a callback admitted before the disconnect.
		a.lspMu.Lock()
		defer a.lspMu.Unlock()
		if a.Worker != nil && a.Worker.State().Phase != shim.Ready {
			return nil, shim.ErrUnavailable
		}
		if a.diagnostics == nil {
			a.diagnostics = make(map[string]lsp.DiagnosticCounts)
		}
		a.diagnostics[msg.Name] = msg.Counts
		if msg.Diagnostic {
			updateLSPDiagnostics(msg.Name, msg.Count)
		} else {
			if msg.StartPath != "" {
				if a.lspStartPaths == nil {
					a.lspStartPaths = make(map[string]string)
				}
				a.lspStartPaths[msg.Name] = msg.StartPath
			} else {
				delete(a.lspStartPaths, msg.Name)
			}
			updateLSPState(msg.Name, msg.State, nil, nil, msg.Count)
		}
		return nil, nil
	}
	return nil, errors.New("unrecognized worker callback")
}

func (a *App) DiagnosticCounts(name string) lsp.DiagnosticCounts {
	a.lspMu.Lock()
	defer a.lspMu.Unlock()
	return a.diagnostics[name]
}

func (a *App) configureWorker(ctx context.Context, client shim.Client) error {
	install := func(ctx context.Context, settings config.ExecutionSettings) error {
		a.MCPClients.PruneSessionChoices(settings.MCP)
		settings.Options.Debug = slog.Default().Enabled(ctx, slog.LevelDebug)
		settings.Permissions = a.startupPermissions
		settings.ReadRoots = a.startupReadRoots
		if client == a.Worker {
			return a.Worker.Control(ctx, "app.install", settings)
		}
		return client.Request(ctx, "app.install", settings, nil)
	}
	if client == a.Worker {
		return a.config.BindExecutionSettings(ctx, install)
	}
	return install(ctx, a.config.ExecutionSettings())
}

func (a *App) IsInSandbox() bool {
	if a.Worker != nil {
		return a.Worker.State().Status.Active
	}
	return a.Sandbox.IsInSandbox()
}

func (a *App) Admit() (func(), error) {
	if a.Worker == nil {
		return func() {}, nil
	}
	return a.Worker.Admit()
}
