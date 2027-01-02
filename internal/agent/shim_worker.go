package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/hooks"
	"github.com/NaturalSelect/angela/internal/imagegen"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// ExecutionWorker shares workspace services across calls, but never a
// database, conversation, permission snapshot or plan.
type ExecutionWorker struct {
	client      shim.Client
	cfg         *config.ConfigStore
	manager     *lsp.Manager
	clients     *mcp.ClientSet
	locks       *fsext.FileLocks
	permissions permission.Service
	revision    atomic.Uint64
	initErr     error
	cacheMu     sync.Mutex
	builtinKey  string
	cachedModel string
	builtins    map[toolBinding]fantasy.AgentTool
}

func NewExecutionWorker(client shim.Client, cfg *config.ConfigStore, manager *lsp.Manager, clients *mcp.ClientSet, locks *fsext.FileLocks, roots ...string) *ExecutionWorker {
	local, err := workerPermissions(cfg, roots)
	return &ExecutionWorker{
		client: client, cfg: cfg, manager: manager, clients: clients, locks: locks,
		permissions: local, initErr: err,
	}
}

// Compile the same static policy and read roots as app.New, inside the
// sandbox where path and symlink resolution must take place. Editor review
// and mutable session state belong to the parent.
func workerPermissions(store *config.ConfigStore, roots []string) (permission.Service, error) {
	cfg := store.Config()
	var rules []permission.Rule
	var allowed []string
	prompt := permission.PromptAsk
	if p := cfg.Permissions; p != nil {
		rules, allowed = p.Rules, p.AllowedTools
		if p.Prompt != "" {
			var ok bool
			prompt, ok = permission.ParsePromptPolicy(p.Prompt)
			if !ok {
				return nil, fmt.Errorf("invalid permissions prompt policy %q", p.Prompt)
			}
		}
	}
	policy, err := permission.CompilePolicy(rules, allowed, prompt)
	if err != nil {
		return nil, err
	}
	if roots == nil {
		roots = append(slices.Clone(cfg.Options.SkillsPaths), ToolOutputRoot(cfg.Options.DataDirectory))
	}
	overrides := store.Overrides()
	local := permission.NewPermissionService(store.WorkingDir(), overrides.PermissionMode, policy, roots...)
	local.SetYoloSkipMerge(overrides.YoloMerge)
	return local, nil
}

func (w *ExecutionWorker) Ready() error { return w.initErr }

func (w *ExecutionWorker) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	if w.initErr != nil {
		return nil, w.initErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch method {
	case "tool.revision":
		var revision uint64
		if err := json.Unmarshal(data, &revision); err != nil {
			return nil, err
		}
		w.observeRevision(revision)
		return nil, nil
	case "tool.run":
		var req executionRequest
		var input []byte
		if err := shim.Unpack(data, &req, &input); err != nil {
			return nil, err
		}
		req.Call.Input = string(input)
		result, err := w.run(ctx, req)
		if err != nil {
			return nil, err
		}
		response := result.Response
		result.Response.Content, result.Response.Metadata, result.Response.Data = "", "", nil
		if req.Binding.Name == toolnames.Read {
			return shim.PackMedia(ctx, w.client, "tool.media", req.ID, result, response.Data, []byte(response.Content), []byte(response.Metadata))
		}
		if req.Binding.transfersEditMetadata() {
			if len(response.Metadata) > maxEditMetadataBytes {
				return nil, errors.New("file change metadata exceeds the sandbox transfer limit")
			}
			// NOTE: Cancellation must not hide an already committed edit.
			if result.Stats.Commits > 0 {
				ctx = context.WithoutCancel(ctx)
			}
			return shim.PackMedia(ctx, w.client, "tool.media", req.ID, result, []byte(response.Metadata), []byte(response.Content), response.Data)
		}
		return shim.Pack(result, []byte(response.Content), []byte(response.Metadata), response.Data)
	case "tool.jobRead":
		var receipt jobReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			return nil, err
		}
		if w.stale(receipt.Generation) {
			return nil, errStaleTool
		}
		return nil, shell.GetBackgroundShellManager().Remove(receipt.ShellID, receipt.SessionID)
	case "tool.hooks":
		return shim.Handle(w.preHooks)(ctx, data)
	case "tool.spill":
		return shim.Handle(w.spill)(ctx, data)
	case "tool.image":
		var req imageRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		source, err := w.image(ctx, req)
		if err != nil {
			return nil, err
		}
		media := source.Data
		source.Data = nil
		return shim.Pack(source, media)
	default:
		return nil, fmt.Errorf("unknown sandbox tool method %q", method)
	}
}

// Check again after dispatch: a sandbox transition could have completed
// between the proxy's generation check and its transport acquisition.
func (w *ExecutionWorker) stale(generation uint64) bool {
	current := shim.Generation(w.client)
	return current != 0 && current != generation
}

func (w *ExecutionWorker) run(ctx context.Context, req executionRequest) (executionResult, error) {
	start := time.Now()
	if w.stale(req.Generation) {
		return executionResult{}, errStaleTool
	}
	if req.ID == "" || req.Context.SessionID == "" || req.Call.Name != req.Binding.Name {
		return executionResult{}, errors.New("invalid sandbox tool call")
	}
	call := &workerCall{client: w.client, id: req.ID, sessionID: req.Context.SessionID}
	tool, err := w.boundTool(ctx, req)
	if err != nil {
		return executionResult{}, err
	}
	gate := &invocationGate{Service: w.permissions, worker: w, call: call}
	c := coordinator{cfg: w.cfg, permissions: gate}
	ctx = context.WithValue(ctx, workerTracker{}, call)
	ctx = req.Context.WithValues(ctx)
	ctx = tools.WithFileChangeRecorder(ctx, call.record)
	var job tools.JobReceipt
	if req.Binding.Name == toolnames.JobOutput && req.Binding.Server == "" {
		ctx = tools.WithJobReceipt(ctx, &job)
	}
	if req.Binding.transfersEditMetadata() {
		ctx = tools.WithFileChangeLimits(ctx, tools.FileChangeLimits{Check: call.checkCommit, MetadataBytes: maxEditMetadataBytes})
	}
	if req.Call.Name == toolnames.Read {
		call.result.Skill = &tools.SkillRead{}
		ctx = tools.WithSkillRead(ctx, call.result.Skill)
	}
	// Keep the concrete tool directly inside the permission decorator.
	// Its planner and the closure applying the reviewed preview never
	// cross the transport, nor does the parent re-plan the change.
	runner := req.Hooks.runner(w.cfg.WorkingDir())
	wrapped := c.wrapTools([]fantasy.AgentTool{tool}, runner, nil)
	call.result.Response, err = wrapped[0].Run(ctx, req.Call)
	call.result.CompletedJob = job.ShellID
	call.result.Stats.Duration = time.Since(start)
	return call.result, err
}

func (w *ExecutionWorker) observeRevision(revision uint64) {
	for {
		current := w.revision.Load()
		if revision <= current || w.revision.CompareAndSwap(current, revision) {
			return
		}
	}
}

// NOTE: Static policy applies before planning. Mutable permissions must
// come from the parent after planning, even if no invalidation has arrived.
type invocationGate struct {
	permission.Service
	worker *ExecutionWorker
	call   *workerCall
}

func (g *invocationGate) Gate(ctx context.Context, req permission.GateRequest) permission.Decision {
	var snapshot permission.WorkerSnapshot
	err := g.call.client.Request(ctx, "tool.snapshot", g.call.id, &snapshot)
	if err != nil || snapshot.Revision == 0 || snapshot.Revision < g.worker.revision.Load() || snapshot.SessionID != g.call.sessionID {
		return permission.Decision{Outcome: permission.OutcomePolicyDeny, Reason: "permission state changed and could not be verified"}
	}
	g.worker.observeRevision(snapshot.Revision)
	return permission.NewWorkerGate(g.Service, snapshot, g.call.ask).Gate(ctx, req)
}

func (w *ExecutionWorker) ResetTools() {
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	w.builtins = nil
	w.builtinKey = ""
}

// NOTE: If a reload overtook the turn, retrieve the frozen inputs from
// the live proxy without replacing the current workspace settings.
func (w *ExecutionWorker) turnSettings(ctx context.Context, req executionRequest) (builtinSettings, error) {
	var data []byte
	current, err := newBuiltinSettings(w.cfg.Config())
	if err == nil {
		data, err = json.Marshal(current)
	}
	if err != nil || builtinSettingsKey(data) != req.BuiltinKey {
		data, err = w.client.Call(ctx, "tool.builtins", []byte(req.ID))
		if err != nil {
			return builtinSettings{}, err
		}
		if builtinSettingsKey(data) != req.BuiltinKey {
			return builtinSettings{}, errors.New("sandbox built-in settings do not match this turn")
		}
	}
	// NOTE: Cached closures must not retain pointers into the live store.
	var settings builtinSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return builtinSettings{}, err
	}
	return settings, nil
}

func (w *ExecutionWorker) boundTool(ctx context.Context, req executionRequest) (fantasy.AgentTool, error) {
	want := req.Binding
	if want.Server != "" {
		// NOTE: A server can renew without a config change.
		var candidates []fantasy.AgentTool
		for _, tool := range tools.GetMCPTools(w.cfg, w.cfg.WorkingDir(), w.clients) {
			candidates = append(candidates, tool)
		}
		return findExecutionTool(candidates, want)
	}
	if req.BuiltinKey == "" {
		return nil, errors.New("missing sandbox built-in settings key")
	}
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	if w.builtinKey != req.BuiltinKey || w.cachedModel != req.Model {
		settings, err := w.turnSettings(ctx, req)
		if err != nil {
			return nil, err
		}
		factory := coordinator{cfg: w.cfg, lspManager: w.manager, mcpClients: w.clients, fileLocks: w.locks, filetracker: workerTracker{}}
		available, err := factory.builtinExecutionTools(req.Model, settings)
		if err != nil {
			return nil, err
		}
		builtins := make(map[toolBinding]fantasy.AgentTool, len(available))
		for _, tool := range available {
			binding, err := bindingOf(tool)
			if err != nil {
				return nil, err
			}
			builtins[binding] = tool
		}
		w.builtinKey, w.cachedModel, w.builtins = req.BuiltinKey, req.Model, builtins
	}
	if tool := w.builtins[want]; tool != nil {
		return tool, nil
	}
	return nil, fmt.Errorf("sandbox tool %q unavailable or changed since it was advertised", want.Name)
}

func findExecutionTool(available []fantasy.AgentTool, want toolBinding) (fantasy.AgentTool, error) {
	for _, tool := range available {
		if tool.Info().Name != want.Name {
			continue
		}
		binding, err := bindingOf(tool)
		if err != nil {
			return nil, err
		}
		if binding == want {
			return tool, nil
		}
	}
	return nil, fmt.Errorf("sandbox tool %q unavailable or changed since it was advertised", want.Name)
}

func (w *ExecutionWorker) preHooks(ctx context.Context, req hookRequest) (hooks.AggregateResult, error) {
	if w.stale(req.Generation) {
		return hooks.AggregateResult{}, errStaleTool
	}
	if req.SessionID == "" || req.Call.Name == "" {
		return hooks.AggregateResult{}, errors.New("invalid sandbox hook call")
	}
	runner := req.Hooks.runner(w.cfg.WorkingDir())
	if runner == nil {
		return hooks.AggregateResult{}, nil
	}
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, req.SessionID)
	return runPreToolHooks(ctx, runner, req.Call), nil
}

func (w *ExecutionWorker) spill(_ context.Context, req spillRequest) (string, error) {
	if w.stale(req.Generation) {
		return "", errStaleTool
	}
	return spillToolOutput(ToolOutputRoot(w.cfg.Config().Options.DataDirectory), req.SessionID, req.Content)
}

func (w *ExecutionWorker) image(ctx context.Context, req imageRequest) (imagegen.Source, error) {
	if w.stale(req.Generation) {
		return imagegen.Source{}, errStaleTool
	}
	return tools.LocalImageReader(w.cfg.WorkingDir())(ctx, req.Path)
}
