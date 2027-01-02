package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

type promptRequest struct {
	ID     string                  `json:"id"`
	Prompt permission.WorkerPrompt `json:"prompt"`
}

type lastReadRequest struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
}

type commitRequest struct {
	Sequence  int    `json:"sequence"`
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	Before    []byte `json:"-"`
	After     []byte `json:"-"`
}

// Handle deliberately offers no filesystem, shell, general database or
// tool access back into the unconfined parent.
func (c *ExecutionClient) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch method {
	case "tool.builtins":
		call, ok := c.live.Get(string(data))
		if !ok || call.generation != shim.Generation(c.client) || call.builtins == nil {
			return nil, errInvalidCallback
		}
		return call.builtins, nil
	case "tool.media":
		return nil, c.media.Receive(data)
	case "tool.snapshot":
		return shim.Handle(func(_ context.Context, id string) (permission.WorkerSnapshot, error) {
			call, ok := c.live.Get(id)
			if !ok || call.generation != shim.Generation(c.client) {
				return permission.WorkerSnapshot{}, errInvalidCallback
			}
			// NOTE: A worker must fetch this snapshot before applying an edit.
			// After that it can die between the write and its first callback.
			call.mu.Lock()
			call.gateReached = true
			call.mu.Unlock()
			return permission.SnapshotForWorker(c.permissions, call.sessionID), nil
		})(ctx, data)
	case "tool.prompt":
		return shim.Handle(c.prompt)(ctx, data)
	case "tool.lastRead":
		return shim.Handle(c.lastRead)(ctx, data)
	case "tool.committed":
		var req commitRequest
		if err := shim.Unpack(data, &req, &req.Before, &req.After); err != nil {
			return nil, err
		}
		return nil, c.committed(ctx, req)
	default:
		return nil, fmt.Errorf("unknown tool callback %q", method)
	}
}

var errInvalidCallback = errors.New("tool callback does not match a live call")

func (c *ExecutionClient) lookup(id, sessionID string) (*liveToolCall, bool) {
	call, ok := c.live.Get(id)
	return call, ok && call.sessionID == sessionID && call.generation == shim.Generation(c.client)
}

func (c *ExecutionClient) prompt(ctx context.Context, req promptRequest) (permission.Decision, error) {
	p := req.Prompt
	call, ok := c.lookup(req.ID, p.SessionID)
	if !ok || call.callID != p.ToolCallID || call.binding.Name != p.ToolName {
		return permission.Decision{}, errInvalidCallback
	}
	if call.binding.Server != "" {
		if p.Access.Action != permission.ActionMCP || p.Access.Server != call.binding.Server || p.Access.MCPTool != call.binding.MCPTool {
			return permission.Decision{}, errInvalidCallback
		}
	} else {
		// NOTE: Hooks can rewrite input but never change a tool's action.
		access, known := tools.AccessOf(call.binding.Name, "", "")
		if !known || access.Action != p.Access.Action {
			return permission.Decision{}, errInvalidCallback
		}
	}
	return permission.ResolveWorkerPrompt(ctx, c.permissions, p)
}

func (c *ExecutionClient) lastRead(ctx context.Context, req lastReadRequest) (time.Time, error) {
	call, ok := c.lookup(req.ID, req.SessionID)
	if !ok || req.Path == "" || c.tracker == nil {
		return time.Time{}, errInvalidCallback
	}
	switch call.binding.Name {
	case toolnames.Edit, toolnames.MultiEdit, toolnames.Write:
		return c.tracker.LastReadTime(ctx, call.sessionID, req.Path), nil
	default:
		return time.Time{}, errInvalidCallback
	}
}

func (b toolBinding) transfersEditMetadata() bool {
	return b.Server == "" && tools.RecordsFileChanges(b.Name)
}

func (c *ExecutionClient) committed(ctx context.Context, req commitRequest) error {
	call, ok := c.lookup(req.ID, req.SessionID)
	if !ok || req.Path == "" || !call.binding.transfersEditMetadata() {
		return errInvalidCallback
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.closed || req.Sequence != call.commits+1 {
		return errInvalidCallback
	}
	call.commits++
	return tools.RecordFileChange(ctx, c.history, c.tracker, call.sessionID, tools.FileChange{
		Path: req.Path, OldContent: string(req.Before), NewContent: string(req.After),
	})
}

// workerCall belongs to exactly one invocation. Read notifications ride
// back with the result. Commits must cross immediately, before diagnostics
// or cancellation can obscure a write that already reached disk.
type workerCall struct {
	client    shim.Client
	id        string
	sessionID string
	result    executionResult
}

func (w *workerCall) ask(ctx context.Context, prompt permission.WorkerPrompt) (permission.Decision, error) {
	w.result.Stats.Prompts++
	// The zero value is allow. A missing or empty reply must not grant it.
	decision := permission.Decision{Outcome: permission.OutcomePolicyDeny, Reason: "missing permission decision"}
	err := w.client.Request(ctx, "tool.prompt", promptRequest{ID: w.id, Prompt: prompt}, &decision)
	return decision, err
}

func (w *workerCall) commitHeader(path string, index int) commitRequest {
	return commitRequest{
		ID: w.id, SessionID: w.sessionID, Path: path,
		Sequence: index + 1,
	}
}

func (w *workerCall) checkCommit(change tools.FileChange, index int) error {
	if err := shim.CheckPayload(w.commitHeader(change.Path, index), change.OldContent, change.NewContent); err != nil {
		return fmt.Errorf("cannot transfer file change to sandbox history: %w", err)
	}
	return nil
}

func (w *workerCall) record(ctx context.Context, change tools.FileChange) {
	req := w.commitHeader(change.Path, w.result.Stats.Commits)
	w.result.Stats.Commits++
	payload, err := shim.Pack(req, []byte(change.OldContent), []byte(change.NewContent))
	if err == nil {
		_, err = w.client.Call(ctx, "tool.committed", payload)
	}
	if err != nil {
		w.result.Unrecorded = append(w.result.Unrecorded, change.Path)
		slog.Warn("Failed to record committed file change", "path", change.Path, "error", err)
	}
}

// NOTE: Cached tools must never capture a previous invocation's authority.
type workerTracker struct{}

func (workerTracker) RecordRead(ctx context.Context, sessionID, path string) {
	w := ctx.Value(workerTracker{}).(*workerCall)
	if sessionID == w.sessionID {
		w.result.Reads = append(w.result.Reads, path)
	}
}

func (workerTracker) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	w := ctx.Value(workerTracker{}).(*workerCall)
	w.result.Stats.LastReads++
	var last time.Time
	req := lastReadRequest{ID: w.id, SessionID: sessionID, Path: path}
	if err := w.client.Request(ctx, "tool.lastRead", req, &last); err != nil {
		slog.Warn("Failed to look up last read time", "error", err)
		return time.Time{}
	}
	return last
}

func (workerTracker) InvalidateSessionReads(context.Context, string) error {
	return errors.New("only the parent can invalidate session reads")
}

func (workerTracker) ListReadFiles(context.Context, string) ([]string, error) {
	return nil, errors.New("listing session files is unavailable in the sandbox")
}
