package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/hooks"
	"github.com/NaturalSelect/angela/internal/imagegen"
	"github.com/NaturalSelect/angela/internal/permission"
	_ "github.com/NaturalSelect/angela/internal/permission/workerpreview"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// NOTE: Only in-flight calls have access to parent callbacks.
type ExecutionClient struct {
	client      shim.Client
	permissions permission.Service
	history     history.Service
	tracker     filetracker.Service
	live        *csync.Map[string, *liveToolCall]
	media       shim.MediaTransfers
}

func NewExecutionClient(client shim.Client, permissions permission.Service, history history.Service, tracker filetracker.Service) *ExecutionClient {
	c := &ExecutionClient{
		client: client, permissions: permissions, history: history, tracker: tracker,
		live: csync.NewMap[string, *liveToolCall](),
	}
	permission.OnWorkerRevision(permissions, func(revision uint64) {
		if c.live.Len() != 0 {
			go c.invalidatePermissions(revision)
		}
	})
	return c
}

func (c *ExecutionClient) invalidatePermissions(revision uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.client.Request(ctx, "tool.revision", revision, nil); err != nil {
		slog.Warn("Failed to invalidate worker permissions", "error", err)
	}
}

var errStaleTool = errors.New("sandbox changed; this turn's tools are no longer available")

// executionTurn is shared by the proxies built for one resolution. The
// model display name in Bash attribution can differ from the model name
// in a Read error, so it travels separately from the invocation context.
type executionTurn struct {
	owner         *ExecutionClient
	generation    uint64
	hooks         turnHooks
	model         string
	builtins      []byte
	builtinKey    string
	maxImageBytes int64
	workingDir    string
}

func (c *coordinator) bindExecution(agentID string, depth int, model string) *executionTurn {
	if c.execution == nil {
		return nil
	}
	return &executionTurn{
		owner: c.execution, generation: shim.Generation(c.execution.client),
		hooks: c.turnHooks(agentID, depth),
		model: model, workingDir: c.cfg.WorkingDir(),
	}
}

func (t *executionTurn) request(ctx context.Context, method string, in, out any) error {
	if shim.Generation(t.owner.client) != t.generation {
		return errStaleTool
	}
	return t.owner.client.Request(ctx, method, in, out)
}

// A generated MCP name is ambiguous. Check the original pair, source and
// advertised schema rather than parsing or looking up just the name.
type toolBinding struct {
	Name     string   `json:"name"`
	Server   string   `json:"server,omitempty"`
	MCPTool  string   `json:"mcp_tool,omitempty"`
	SourceID string   `json:"source_id,omitempty"`
	Schema   [32]byte `json:"schema"`
}

func bindingOf(tool fantasy.AgentTool) (toolBinding, error) {
	info := tool.Info()
	binding := toolBinding{Name: info.Name}
	if m, ok := tool.(*tools.Tool); ok {
		binding.Server, binding.MCPTool, binding.SourceID = m.MCP(), m.MCPToolName(), m.WorkerID()
	} else {
		// Built-in descriptions mention executables found on PATH. A worker
		// bootstrapped with a minimal environment can see a different set.
		// Compare the input schema and scheduling flag, not that prose.
		info.Description = ""
	}
	data, err := json.Marshal(info)
	if err != nil {
		return toolBinding{}, fmt.Errorf("encoding %s definition: %w", info.Name, err)
	}
	binding.Schema = sha256.Sum256(data)
	return binding, nil
}

// Keep the original definition and provider options but no local Run
// implementation to fall back to if the worker is unavailable.
type executionProxy struct {
	info    fantasy.ToolInfo
	options fantasy.ProviderOptions
	turn    *executionTurn
	binding toolBinding
	skills  *skills.Tracker
}

func (p *executionProxy) Info() fantasy.ToolInfo { return p.info }

func (p *executionProxy) ProviderOptions() fantasy.ProviderOptions { return p.options }

func (p *executionProxy) SetProviderOptions(options fantasy.ProviderOptions) { p.options = options }

func builtinSettingsKey(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (t *executionTurn) proxies(allowed []fantasy.AgentTool, tracker *skills.Tracker, settings builtinSettings) ([]fantasy.AgentTool, error) {
	// NOTE: Freeze pointer and slice values. Only cache misses need the bytes.
	data, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encoding sandbox built-ins: %w", err)
	}
	t.builtins = data
	t.maxImageBytes = int64(settings.Tools.Read.GetMaxImageSize())
	t.builtinKey = builtinSettingsKey(data)
	seen := make(map[string]bool, len(allowed))
	out := make([]fantasy.AgentTool, len(allowed))
	for i, tool := range allowed {
		binding, err := bindingOf(tool)
		if err != nil {
			return nil, err
		}
		if seen[binding.Name] {
			return nil, fmt.Errorf("ambiguous sandbox tool name %q", binding.Name)
		}
		seen[binding.Name] = true
		out[i] = newSafeTool(&executionProxy{
			info: tool.Info(), options: tool.ProviderOptions(),
			turn: t, binding: binding, skills: tracker,
		})
		if id, ok := tool.(tools.MCPIdentity); ok {
			out[i] = identifiedMCPTool{out[i], id}
		}
	}
	return out, nil
}

type executionRequest struct {
	Generation uint64                  `json:"generation"`
	ID         string                  `json:"id"`
	Binding    toolBinding             `json:"binding"`
	Hooks      turnHooks               `json:"hooks"`
	Model      string                  `json:"model"`
	BuiltinKey string                  `json:"builtin_key,omitempty"`
	Call       fantasy.ToolCall        `json:"call"`
	Context    tools.InvocationContext `json:"context"`
}

// NOTE: JSON escaping can expand a tracked edit beyond one message.
// Its metadata stream belongs to the same invocation as its history.
const maxEditMetadataBytes = 128 << 20

type jobReceipt struct {
	Generation uint64 `json:"generation"`
	SessionID  string `json:"session_id"`
	ShellID    string `json:"shell_id"`
}

type executionResult struct {
	CompletedJob string               `json:"completed_job,omitempty"`
	Unrecorded   []string             `json:"unrecorded,omitempty"`
	Response     fantasy.ToolResponse `json:"response"`
	Reads        []string             `json:"reads,omitempty"`
	Skill        *tools.SkillRead     `json:"skill,omitempty"`
	Stats        executionStats       `json:"stats"`
}

type executionStats struct {
	Duration  time.Duration `json:"duration"`
	Prompts   int           `json:"prompts"`
	LastReads int           `json:"last_reads"`
	Commits   int           `json:"commits"`
}

type liveToolCall struct {
	mu          sync.Mutex
	closed      bool
	gateReached bool
	commits     int
	sessionID   string
	callID      string
	binding     toolBinding
	builtins    []byte
	generation  uint64
}

func (t *executionTurn) invoke(ctx context.Context, req executionRequest) (executionResult, error) {
	var result executionResult
	if shim.Generation(t.owner.client) != t.generation {
		return result, errStaleTool
	}
	input := req.Call.Input
	req.Call.Input = ""
	body, err := shim.Pack(req, []byte(input))
	if err != nil {
		return result, err
	}
	call := shim.MediaRequest{Method: "tool.run", ID: req.ID, Body: body}
	if req.Binding.Name == toolnames.Read {
		call.Limit = req.Context.MaxRecordingBytes
		if req.Context.SupportsImages {
			call.Limit = max(call.Limit, t.maxImageBytes)
		}
	}
	var content, metadata, media []byte
	if req.Binding.transfersEditMetadata() {
		call.Limit = maxEditMetadataBytes
		err = t.owner.media.Call(ctx, t.owner.client, call, &result, &metadata, &content, &media)
	} else {
		err = t.owner.media.Call(ctx, t.owner.client, call, &result, &media, &content, &metadata)
	}
	if err != nil {
		return result, err
	}
	if req.Binding.Name == toolnames.JobOutput && result.CompletedJob != "" {
		// NOTE: A failed receipt must not replace output already received.
		receipt := jobReceipt{Generation: t.generation, SessionID: req.Context.SessionID, ShellID: result.CompletedJob}
		job := tools.JobReceipt{
			ShellID: result.CompletedJob,
			Release: func() {
				if err := t.request(context.WithoutCancel(ctx), "tool.jobRead", receipt, nil); err != nil {
					slog.Warn("Failed to release completed job", "error", err)
				}
			},
		}
		if !job.DeferRelease(ctx) {
			job.Release()
		}
	}
	result.Response.Content, result.Response.Metadata = string(content), string(metadata)
	if len(media) > 0 {
		result.Response.Data = media
	}
	return result, nil
}

func uncertain(err error) bool {
	return err != nil && !errors.Is(err, errStaleTool) && !errors.Is(err, shim.ErrUnavailable) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (c *ExecutionClient) interruptedWrite(ctx context.Context, sessionID string, result executionResult, cause error) fantasy.ToolResponse {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	message := "File changes are uncertain. Inspect the files before retrying."
	if len(result.Unrecorded) > 0 {
		message = "Changes reached disk but history was not confirmed for: " + strings.Join(result.Unrecorded, ", ") + ". Do not repeat the write."
	}
	if cause != nil {
		message += " " + cause.Error()
	}
	if c.tracker != nil {
		if err := c.tracker.InvalidateSessionReads(ctx, sessionID); err != nil {
			message += " Failed to invalidate previous reads: " + err.Error()
		}
	}
	response := result.Response
	if response.Type == "" {
		response = fantasy.NewTextErrorResponse(message)
	} else {
		response.Content += "\n" + message
	}
	response.StopTurn = true
	return response
}

func (p *executionProxy) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if call.Name != p.binding.Name {
		return tools.Fail("tool call does not match the advertised tool").Deliver(ctx)
	}
	values := tools.CaptureInvocationContext(ctx)
	if values.SessionID == "" {
		return tools.Failf("session ID is required to run %s", call.Name).Deliver(ctx)
	}
	owner := p.turn.owner
	// Model call IDs can repeat, including on simultaneous calls. The token
	// is unique to this dispatch and expires on its terminal reply.
	id := rand.Text()
	live := &liveToolCall{sessionID: values.SessionID, callID: call.ID, binding: p.binding, generation: p.turn.generation}
	req := executionRequest{
		Generation: p.turn.generation, ID: id, Binding: p.binding,
		Hooks: p.turn.hooks, Model: p.turn.model, Call: call, Context: values,
	}
	if p.binding.Server == "" {
		req.BuiltinKey = p.turn.builtinKey
		live.builtins = p.turn.builtins
	}
	owner.live.Set(id, live)
	result, err := p.turn.invoke(ctx, req)
	owner.live.Del(id)
	live.mu.Lock()
	live.closed = true
	commits, gateReached := live.commits, live.gateReached
	live.mu.Unlock()
	historyUnconfirmed := len(result.Unrecorded) > 0 || result.Stats.Commits != commits
	if p.binding.transfersEditMetadata() && (historyUnconfirmed || uncertain(err)) {
		response := owner.interruptedWrite(ctx, values.SessionID, result, err)
		if historyUnconfirmed || (response.Metadata == "" && (gateReached || commits > 0)) {
			response.Metadata = tools.MissingFileChangeMetadata
		}
		return response, nil
	}
	if err != nil {
		return tools.Fail(err.Error()).Deliver(ctx)
	}
	if owner.tracker != nil && (call.Name == toolnames.Read || call.Name == toolnames.LSPRename) {
		for _, path := range result.Reads {
			owner.tracker.RecordRead(context.WithoutCancel(ctx), values.SessionID, path)
		}
	}
	if call.Name == toolnames.Read && result.Skill != nil {
		result.Skill.Record(p.skills, values.SessionID, &result.Response)
	}
	slog.Debug("Sandbox tool completed", "tool", call.Name, "reads", len(result.Reads), "stats", result.Stats)
	return result.Response, nil
}

// Parent tools retain their own permissions and plans (notably Merge's
// proposal and translator). Shell hooks and spill files still live in the
// sandbox, in the same order as on the direct path.
func (t *executionTurn) parentTools(parent []fantasy.AgentTool, allowYoloMerge *bool) []fantasy.AgentTool {
	out := wrapToolsWithPermissions(parent, t.owner.permissions, t.workingDir, allowYoloMerge)
	for i, tool := range out {
		if _, exempt := spillExempt[tool.Info().Name]; !exempt {
			tool = &spillingTool{inner: tool, save: t.spill}
		}
		out[i] = newSafeTool(&parentTool{AgentTool: tool, turn: t})
	}
	return out
}

type parentTool struct {
	fantasy.AgentTool
	turn *executionTurn
}

type hookRequest struct {
	Generation uint64           `json:"generation"`
	Hooks      turnHooks        `json:"hooks"`
	SessionID  string           `json:"session_id"`
	Call       fantasy.ToolCall `json:"call"`
}

func (p *parentTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if call.Name != p.Info().Name {
		return tools.Fail("tool call does not match the advertised tool").Deliver(ctx)
	}
	req := hookRequest{Generation: p.turn.generation, Hooks: p.turn.hooks, SessionID: tools.GetSessionFromContext(ctx), Call: call}
	var result hooks.AggregateResult
	if err := p.turn.request(ctx, "tool.hooks", req, &result); err != nil {
		// A transport failure is not permission to bypass the hooks.
		return tools.Fail(err.Error()).Deliver(ctx)
	}
	return runAfterHooks(ctx, p.AgentTool, call, result)
}

type spillRequest struct {
	Generation uint64 `json:"generation"`
	SessionID  string `json:"session_id"`
	Content    string `json:"content"`
}

func (t *executionTurn) spill(ctx context.Context, sessionID, content string) (string, error) {
	var path string
	err := t.request(ctx, "tool.spill", spillRequest{Generation: t.generation, SessionID: sessionID, Content: content}, &path)
	return path, err
}

type imageRequest struct {
	Generation uint64 `json:"generation"`
	Path       string `json:"path"`
}

func (t *executionTurn) imageReader(workingDir string) tools.ImageFileReader {
	if t == nil {
		return tools.LocalImageReader(workingDir)
	}
	return func(ctx context.Context, path string) (imagegen.Source, error) {
		var source imagegen.Source
		if shim.Generation(t.owner.client) != t.generation {
			return source, errStaleTool
		}
		body, err := json.Marshal(imageRequest{Generation: t.generation, Path: path})
		if err != nil {
			return source, err
		}
		body, err = t.owner.client.Call(ctx, "tool.image", body)
		if err != nil {
			return source, err
		}
		var media []byte
		if err := shim.Unpack(body, &source, &media); err != nil {
			return source, err
		}
		source.Data = media
		return source, nil
	}
}
