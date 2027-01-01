package permission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/NaturalSelect/angela/internal/csync"
)

// WorkerSnapshot is the parent's mutable permission state for one call.
// The compiled policy and resolved read roots stay in the worker.
type WorkerSnapshot struct {
	Revision      uint64         `json:"revision"`
	SessionID     string         `json:"session_id"`
	Mode          PermissionMode `json:"mode"`
	YoloSkipMerge bool           `json:"yolo_skip_merge"`
	Unattended    bool           `json:"unattended"`
	Grants        []GrantKey     `json:"grants,omitempty"`
	Denials       []GrantKey     `json:"denials,omitempty"`
}

// SnapshotForWorker exports only decisions applicable to this session. The
// worker sees the session as its own root, never the parent's session tree.
func SnapshotForWorker(s Service, sessionID string) WorkerSnapshot {
	parent, ok := s.(*permissionService)
	if !ok || sessionID == "" {
		return WorkerSnapshot{}
	}
	parent.mu.Lock()
	defer parent.mu.Unlock()
	root := parent.rootOf(sessionID)
	forSession := func(decisions *csync.Map[GrantKey, bool]) []GrantKey {
		var keys []GrantKey
		for key := range decisions.Seq2() {
			if key.SessionID == root {
				key.SessionID = sessionID
				keys = append(keys, key)
			}
		}
		return keys
	}
	return WorkerSnapshot{
		Revision:      parent.revision,
		SessionID:     sessionID,
		Mode:          parent.Mode(),
		YoloSkipMerge: parent.YoloSkipMerge(),
		Unattended:    parent.SessionUnattended(sessionID),
		Grants:        forSession(parent.sessionPermissions),
		Denials:       forSession(parent.sessionDenials),
	}
}

// NOTE: The listener must not block. It only invalidates in-flight snapshots.
func OnWorkerRevision(service Service, notify func(uint64)) {
	if parent, ok := service.(*permissionService); ok {
		parent.mu.Lock()
		defer parent.mu.Unlock()
		parent.onRevision = notify
	}
}

func (s *permissionService) advanceRevision() {
	s.revision++
	if s.onRevision != nil {
		s.onRevision(s.revision)
	}
}

// WorkerPrompt carries an unresolved access, not a grant, request ID or
// reply channel. Params is encoded only by the codec for the named tool.
type WorkerPrompt struct {
	SessionID    string          `json:"session_id"`
	ToolCallID   string          `json:"tool_call_id"`
	ToolName     string          `json:"tool_name"`
	Access       Access          `json:"access"`
	ResolvedDir  string          `json:"resolved_dir,omitempty"`
	Forced       bool            `json:"forced,omitempty"`
	ForcedReason string          `json:"forced_reason,omitempty"`
	Description  string          `json:"description,omitempty"`
	Params       json.RawMessage `json:"params,omitempty"`
}

type workerGate struct {
	*permissionService
	sessionID string
	ask       func(context.Context, WorkerPrompt) (Decision, error)
}

// NewWorkerGate binds a single call to the parent's snapshot without
// changing the worker's long-lived local service or other in-flight calls.
func NewWorkerGate(local Service, snapshot WorkerSnapshot, ask func(context.Context, WorkerPrompt) (Decision, error)) Service {
	base, ok := local.(*permissionService)
	if !ok || snapshot.Revision == 0 || snapshot.SessionID == "" {
		// A missing snapshot must also fail the pre-planning policy check.
		return NewPermissionService("", ModeManual, &Policy{rules: []Rule{{Action: RuleDeny}}, prompt: PromptDeny})
	}
	s := newPermissionService(base.workingDir, snapshot.Mode, base.policy, base.readRoots)
	s.SetYoloSkipMerge(snapshot.YoloSkipMerge)
	s.SetSessionUnattended(snapshot.SessionID, snapshot.Unattended)
	for _, grant := range snapshot.Grants {
		s.sessionPermissions.Set(grant, true)
	}
	for _, denial := range snapshot.Denials {
		s.sessionDenials.Set(denial, true)
	}
	return &workerGate{permissionService: s, sessionID: snapshot.SessionID, ask: ask}
}

func (w *workerGate) Gate(ctx context.Context, req GateRequest) Decision {
	if req.SessionID != w.sessionID {
		return Decision{Outcome: OutcomePolicyDeny, Reason: "permission snapshot belongs to another session"}
	}
	decision, need := w.evaluate(ctx, req)
	if need == nil {
		return decision
	}
	if ctx.Err() != nil {
		return cancelledPrompt()
	}
	if w.ask == nil {
		return Decision{Outcome: OutcomePolicyDeny, Reason: "permission prompt unavailable"}
	}
	prompt := WorkerPrompt{
		SessionID:    req.SessionID,
		ToolCallID:   req.ToolCallID,
		ToolName:     req.Access.Tool,
		Access:       req.Access,
		ResolvedDir:  need.grant.Dir,
		Forced:       need.forced,
		ForcedReason: need.reason,
		Description:  req.Preview.Description,
	}
	if req.Preview.Params != nil {
		params, err := paramsForTool(prompt.ToolName).encode(req.Preview.Params)
		if err != nil {
			return Decision{Outcome: OutcomePolicyDeny, Reason: err.Error()}
		}
		prompt.Params = params
	}
	decision, err := w.ask(ctx, prompt)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cancelledPrompt()
		}
		return Decision{Outcome: OutcomePolicyDeny, Reason: "permission prompt failed: " + err.Error()}
	}
	return decision
}

// ResolveWorkerPrompt runs the interactive part of Gate on the parent. The
// caller checks the session, call and tool against the dispatched call.
// Rebuild the grant here, without resolving any paths on the host. Prompt
// registration rechecks live grants and denials under the parent's lock.
func ResolveWorkerPrompt(ctx context.Context, s Service, prompt WorkerPrompt) (Decision, error) {
	parent, ok := s.(*permissionService)
	if !ok || prompt.SessionID == "" || prompt.ToolCallID == "" || prompt.ToolName == "" ||
		prompt.Access.Tool != prompt.ToolName || prompt.Access.Action >= actionCount ||
		(prompt.Access.Action != ActionExecute && prompt.ResolvedDir != "") {
		return Decision{Outcome: OutcomePolicyDeny}, errors.New("invalid worker permission prompt")
	}
	if decision, refused := parent.promptRefusal(prompt.SessionID, prompt.ForcedReason); refused {
		return decision, nil
	}
	preview := Preview{Description: prompt.Description}
	if len(prompt.Params) != 0 {
		params, err := paramsForTool(prompt.ToolName).decode(prompt.Params)
		if err != nil {
			return Decision{Outcome: OutcomePolicyDeny}, fmt.Errorf("decode %s permission preview: %w", prompt.ToolName, err)
		}
		preview.Params = params
	}
	req := GateRequest{
		SessionID:  prompt.SessionID,
		ToolCallID: prompt.ToolCallID,
		Access:     prompt.Access,
		Preview:    preview,
	}
	grant := parent.grantKey(req.SessionID, req.Access, prompt.ResolvedDir)
	return parent.prompt(ctx, req, grant, prompt.Forced || req.Access.AlwaysAsk), nil
}

// The UI type-asserts each tool's preview. Register the concrete types at
// the tool boundary, since permission cannot import the tools it gates.
type paramsCodec struct {
	encode func(any) (json.RawMessage, error)
	decode func(json.RawMessage) (any, error)
}

var workerParams = csync.NewMap[string, paramsCodec]()

// RegisterWorkerParams binds a tool to its data-only permission preview.
func RegisterWorkerParams[T any](toolName string) {
	workerParams.Set(toolName, codecFor[T]())
}

func paramsForTool(toolName string) paramsCodec {
	if codec, ok := workerParams.Get(toolName); ok {
		return codec
	}
	// Dynamic MCP tools display the raw arguments as a string.
	return codecFor[string]()
}

func codecFor[T any]() paramsCodec {
	return paramsCodec{
		encode: func(params any) (json.RawMessage, error) {
			value, ok := params.(T)
			if !ok {
				return nil, fmt.Errorf("unsupported permission preview %T", params)
			}
			return json.Marshal(value)
		},
		decode: func(data json.RawMessage) (any, error) {
			var value *T
			if err := json.Unmarshal(data, &value); err != nil {
				return nil, err
			}
			if value == nil {
				return nil, errors.New("missing permission preview")
			}
			return *value, nil
		},
	}
}
