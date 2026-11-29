package permission

import (
	"context"
	"log/slog"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/editorapproval"
	"github.com/NaturalSelect/angela/internal/permission/shellscan"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/google/uuid"
)

// hookApprovalKey is the unexported context key used to mark a tool call as
// pre-approved by a PreToolUse hook. The value is the tool call ID so an
// approval can't be reused across calls that happen to share a context.
type hookApprovalKey struct{}

// WithHookApproval returns a context that marks the given tool call ID as
// pre-approved by a hook. When the permission service sees a matching
// request it short-circuits the normal prompt and grants immediately.
func WithHookApproval(ctx context.Context, toolCallID string) context.Context {
	return context.WithValue(ctx, hookApprovalKey{}, toolCallID)
}

// hookApproved reports whether the context carries a hook approval for the
// given tool call ID.
func hookApproved(ctx context.Context, toolCallID string) bool {
	if toolCallID == "" {
		return false
	}
	v, _ := ctx.Value(hookApprovalKey{}).(string)
	return v == toolCallID
}

// Outcome is how a permission request ended.
type Outcome uint8

const (
	// OutcomeAllow lets the call proceed.
	OutcomeAllow Outcome = iota
	// OutcomePolicyDeny refuses on the configuration's behalf. The
	// reason goes back to the model so it can take another route.
	OutcomePolicyDeny
	// OutcomeUserDeny refuses on the user's behalf. A bare denial ends
	// the turn; a denial with a reason lets the model route around it.
	OutcomeUserDeny
	// OutcomeCancelled reports that the caller's context ended first.
	OutcomeCancelled
)

// Decision is the result of gating one access.
type Decision struct {
	Outcome Outcome
	Reason  string
}

func (d Decision) Allowed() bool { return d.Outcome == OutcomeAllow }

// GateRequest asks the service to settle one access.
type GateRequest struct {
	SessionID  string
	ToolCallID string
	Access     Access
	// Preview is what the user sees if the request reaches the prompt.
	Preview Preview
	// AllowYoloMerge is the per-agent override for whether yolo mode
	// may auto-approve merges. Nil means allowed (the default).
	AllowYoloMerge *bool
}

// Preview is what the user is shown when a request reaches the prompt.
type Preview struct {
	Description string
	Params      any
}

// Ticket carries an access the gate has already evaluated, from the
// decision ladder to the prompt it ends at.
type Ticket struct {
	sessionID  string
	toolCallID string
	access     Access
	grant      GrantKey
	// forced marks a request no stored grant may satisfy, because the
	// access always needs approval, the command is dangerous or it could
	// not be analysed.
	forced bool
	reason string
}

// GrantKey scopes a session grant. Deriving it from the access rather
// than the tool means one approval covers exactly what the user saw.
type GrantKey struct {
	SessionID string
	Action    Action
	// Dir is where a command was approved to run. It is a field of its
	// own rather than part of Scope because a directory name may hold
	// the same characters a command does, and one joined string would
	// let a crafted pair land on a key the user approved for another.
	// Empty for everything but ActionExecute, whose Scope is the
	// command alone and means nothing without it.
	Dir   string
	Scope string
}

// PermissionMode is the runtime-wide permission behavior the user
// controls by cycling Shift+Tab. It replaces the old skip-only switch
// with a third, narrower state that auto-approves edits but leaves
// everything else on the normal ladder.
type PermissionMode uint8

const (
	// ModeManual asks about every access the ladder does not already
	// settle on its own.
	ModeManual PermissionMode = iota
	// ModeAutoAcceptEdits auto-approves ActionEdit accesses and asks
	// about everything else, same as ModeManual would.
	ModeAutoAcceptEdits
	// ModeYolo skips every prompt. Only a deny rule, or the merge tool
	// when YoloSkipMerge has been turned off, survives it.
	ModeYolo
)

var permissionModeNames = [...]string{
	ModeManual:          "manual",
	ModeAutoAcceptEdits: "auto_accept_edits",
	ModeYolo:            "yolo",
}

func (m PermissionMode) String() string {
	if int(m) >= len(permissionModeNames) {
		return "manual"
	}
	return permissionModeNames[m]
}

// ParsePermissionMode parses the wire representation produced by
// String. It reports false and ModeManual for anything else, so a
// stale or corrupt value never escalates into a wider grant than the
// caller asked for.
func ParsePermissionMode(s string) (PermissionMode, bool) {
	for i, name := range permissionModeNames {
		if name == s {
			return PermissionMode(i), true
		}
	}
	return ModeManual, false
}

// Next returns the mode after this one in the Shift+Tab cycle,
// wrapping back to ModeManual after ModeYolo.
func (m PermissionMode) Next() PermissionMode {
	return PermissionMode((int(m) + 1) % len(permissionModeNames))
}

type CreatePermissionRequest struct {
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
}

type PermissionNotification struct {
	ToolCallID string `json:"tool_call_id"`
	Granted    bool   `json:"granted"`
	Denied     bool   `json:"denied"`
}

type PermissionRequest struct {
	ID          string `json:"id"`
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
	MCPServer   string `json:"mcp_server,omitempty"`
	MCPTool     string `json:"mcp_tool,omitempty"`
	// DenyReason is an optional explanation the user attaches when
	// denying this request. It rides along on the same request value
	// passed back to Deny, and is empty for every other action.
	DenyReason string `json:"deny_reason,omitempty"`
	// Forced reports that the gate never stores a session grant for this
	// request, so an "always allow" choice would promise a skip that
	// never happens. Refusing for the session still works.
	Forced bool `json:"forced,omitempty"`
}

// EditorReviewer is the one call prompt makes on an external code
// editor when a request looks like a file diff. editorapproval.Editor
// satisfies it; the narrower interface lets this package depend on
// only what prompt actually uses, and lets tests fake it without
// building a real Editor.
type EditorReviewer interface {
	Available() bool
	Review(ctx context.Context, req editorapproval.Request) (editorapproval.Decision, error)
}

type Service interface {
	pubsub.Subscriber[PermissionRequest]
	// GrantPersistent grants a permission request and remembers the grant
	// for the session. It returns true if this call actually resolved the
	// pending request; false if the request had already been resolved
	// (e.g., by another concurrent caller) or is unknown.
	GrantPersistent(permission PermissionRequest) bool
	// Grant grants a permission request. It returns true if this call
	// actually resolved the pending request; false if the request had
	// already been resolved or is unknown.
	Grant(permission PermissionRequest) bool
	// Deny denies a permission request. It returns true if this call
	// actually resolved the pending request; false if the request had
	// already been resolved or is unknown.
	Deny(permission PermissionRequest) bool
	// DenyPersistent denies a permission request and remembers the refusal
	// for the session: the same access is refused later without asking, and
	// other pending requests for it are refused now. It returns true if
	// this call actually resolved the pending request.
	DenyPersistent(permission PermissionRequest) bool
	// Gate settles one access. Unless the request asks to defer, it
	// prompts when it must and blocks until the user answers.
	Gate(ctx context.Context, req GateRequest) Decision
	// PolicyDenial reports the deny rule that refuses this access, if
	// any. A caller that must do work before it can describe a request
	// asks first, so a refused path is never read in order to build a
	// preview of reading it.
	PolicyDenial(access Access) (Decision, bool)
	// RegisterChild records that childID was spawned by parentID, e.g.
	// a sub-agent or branch session. Nothing about a child ever grants
	// it more than the parent already has: RegisterChild only lets
	// SessionUnattended and a session grant resolve by walking up to
	// the root instead of being copied once at spawn time and left to
	// go stale when the root's own state changes later. Idempotent.
	RegisterChild(childID, parentID string)
	// SetSessionUnattended records whether anything is attached to this
	// session that could answer a prompt. An unattended session refuses
	// a request that must be asked about instead of blocking on a
	// prompt nobody will ever see.
	SetSessionUnattended(sessionID string, unattended bool)
	// SessionUnattended reports whether sessionID, or the nearest
	// ancestor RegisterChild connects it to, was marked unattended by
	// SetSessionUnattended. A session with no explicit mark anywhere
	// on its chain is attended.
	SessionUnattended(sessionID string) bool
	// Mode reports the current permission mode.
	Mode() PermissionMode
	// SetMode changes the current permission mode.
	SetMode(mode PermissionMode)
	// YoloSkipMerge reports whether yolo mode is still allowed to skip
	// the merge tool's approval prompt. True by default.
	YoloSkipMerge() bool
	// SetYoloSkipMerge changes whether yolo mode skips the merge
	// tool's approval prompt. Turning it off means merging a branch
	// always reaches the user, even in yolo mode.
	SetYoloSkipMerge(enabled bool)
	// SetEditorReviewer attaches an external editor as a second,
	// parallel channel for edit-shaped approval prompts: prompt asks
	// it alongside the terminal dialog and takes whichever answers
	// first. Nil disables it, which is also the default.
	SetEditorReviewer(editor EditorReviewer)
	SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification]
}

// resolution is what a pending prompt receives once Grant,
// GrantPersistent, or Deny settles it. reason carries the user's
// explanation for a denial and is empty otherwise.
type resolution struct {
	granted bool
	reason  string
}

type permissionService struct {
	*pubsub.Broker[PermissionRequest]

	notificationBroker *pubsub.Broker[PermissionNotification]
	workingDir         string
	// readRoots are the directories reading is free in. The working
	// directory is always one; skill directories are added because the
	// agent is expected to read the skills the user installed.
	readRoots          []string
	policy             *Policy
	sessionPermissions *csync.Map[GrantKey, bool]
	// sessionDenials holds what the user refused for the rest of the
	// session. It is checked before any form of approval.
	sessionDenials  *csync.Map[GrantKey, bool]
	pendingRequests *csync.Map[string, chan resolution]
	pendingGrants   *csync.Map[string, Ticket]
	// sessionParents maps a derived session (sub-agent, branch) to
	// whichever session spawned it, so attendedness and grants can be
	// resolved by walking up to the root rather than copied at spawn
	// time and left to go stale.
	sessionParents *csync.Map[string, string]
	// sessionUnattended marks sessions with no one to answer a prompt.
	sessionUnattended *csync.Map[string, bool]
	// sessionGates serialises prompts per session, so one session
	// waiting on the user never blocks another.
	sessionGates *csync.Map[string, chan struct{}]
	mode         atomic.Uint32
	// yoloSkipMerge controls whether ModeYolo's blanket skip reaches
	// the merge tool. Defaults to true, matching the historical
	// behavior of yolo mode approving everything.
	yoloSkipMerge atomic.Bool
	// editor is the optional external editor prompt races against the
	// terminal dialog for edit-shaped requests. A nil pointer, which
	// is also the zero value, means the channel is disabled.
	editor atomic.Pointer[EditorReviewer]
}

// NewPermissionService builds the service. A nil policy settles nothing
// on its own, leaving every request to the prompt. Reads are free
// inside workingDir and any extra readRoots.
func NewPermissionService(workingDir string, initialMode PermissionMode, policy *Policy, readRoots ...string) Service {
	// Roots are resolved once here so every later comparison is
	// link-to-link rather than link-to-name.
	workingDir = resolvePath(workingDir, "")
	roots := make([]string, 0, len(readRoots)+1)
	roots = append(roots, workingDir)
	for _, root := range readRoots {
		if root != "" {
			roots = append(roots, resolvePath(root, workingDir))
		}
	}
	svc := &permissionService{
		Broker:             pubsub.NewBroker[PermissionRequest](),
		notificationBroker: pubsub.NewBroker[PermissionNotification](),
		workingDir:         workingDir,
		readRoots:          roots,
		policy:             policy,
		sessionPermissions: csync.NewMap[GrantKey, bool](),
		sessionDenials:     csync.NewMap[GrantKey, bool](),
		pendingRequests:    csync.NewMap[string, chan resolution](),
		pendingGrants:      csync.NewMap[string, Ticket](),
		sessionParents:     csync.NewMap[string, string](),
		sessionUnattended:  csync.NewMap[string, bool](),
		sessionGates:       csync.NewMap[string, chan struct{}](),
	}
	svc.mode.Store(uint32(initialMode))
	svc.yoloSkipMerge.Store(true)
	return svc
}

// Gate walks the decision ladder. The order is load bearing: a deny
// rule is the configuration's word and outranks even the user's own
// yolo mode, while a dangerous or unanalysable command — and an ask
// rule, which asks for exactly the same reason — outranks every form
// of pre-approval below it.
func (s *permissionService) Gate(ctx context.Context, req GateRequest) Decision {
	access := req.Access

	verdict := s.policy.Evaluate(access, s.workingDir)
	if decision, denied := denialOf(verdict); denied {
		return decision
	}

	mode := s.Mode()
	// A merge is the one moment a branch's result crosses back into
	// the conversation that forked it, so YoloSkipMerge lets yolo mode
	// keep asking about it while everything else sails through. The
	// per-agent AllowYoloMerge further restricts: both the workspace
	// flag and the agent flag must allow it.
	agentAllowsYoloMerge := req.AllowYoloMerge == nil || *req.AllowYoloMerge
	yoloSkips := access.Action != ActionMerge || (s.YoloSkipMerge() && agentAllowsYoloMerge)
	if mode == ModeYolo && yoloSkips {
		return Decision{Outcome: OutcomeAllow, Reason: "permission prompts are disabled"}
	}

	forced, forcedReason := s.forcedPrompt(access)
	if !forced && verdict.Matched && verdict.Action == RuleAsk {
		forced, forcedReason = true, verdict.Reason
	}

	// Grants live at the session tree's root, so a sub-agent and the
	// session that dispatched it share one approval rather than each
	// asking on its own.
	grant := GrantKey{
		SessionID: s.rootOf(req.SessionID),
		Action:    access.Action,
		Dir:       s.grantDir(access),
		Scope:     s.grantScope(access),
	}

	// The user's own refusal outranks every automatic approval below,
	// and unlike a grant it applies to a forced request too, since
	// refusing is never the unsafe direction.
	if _, ok := s.sessionDenials.Get(grant); ok {
		return sessionDenial()
	}

	if !forced && hookApproved(ctx, req.ToolCallID) {
		s.notify(req.ToolCallID, true, false)
		return Decision{Outcome: OutcomeAllow, Reason: "approved by a PreToolUse hook"}
	}

	if !forced {
		if mode == ModeAutoAcceptEdits && access.Action == ActionEdit {
			return Decision{Outcome: OutcomeAllow, Reason: "auto-accepting edits"}
		}
		if _, ok := s.sessionPermissions.Get(grant); ok {
			s.notify(req.ToolCallID, true, false)
			return Decision{Outcome: OutcomeAllow, Reason: "granted earlier in this session"}
		}
		if verdict.Matched && verdict.Action == RuleAllow {
			return Decision{Outcome: OutcomeAllow, Reason: verdict.Reason}
		}
		if reason, ok := s.withinScope(access); ok {
			return Decision{Outcome: OutcomeAllow, Reason: reason}
		}
	}

	if decision, refused := s.promptRefusal(req.SessionID, forcedReason); refused {
		return decision
	}

	ticket := &Ticket{
		sessionID:  req.SessionID,
		toolCallID: req.ToolCallID,
		access:     access,
		grant:      grant,
		forced:     forced,
		reason:     forcedReason,
	}
	return s.prompt(ctx, ticket, req.Preview)
}

// sessionDenial is what a request gets when the user already refused it
// for the session. The reason keeps the turn going, because the model can
// still take another route, which a bare denial would cut off.
func sessionDenial() Decision {
	return Decision{
		Outcome: OutcomeUserDeny,
		Reason:  "the user refused this earlier in the session; use a different approach",
	}
}

// promptRefusal settles a request that must never reach a prompt. Two
// separate things can put it there: the configuration refuses whatever
// a prompt would have asked, or nothing is attached to the session to
// answer one. The second is the reason this exists — prompt below
// blocks on a channel only a reply can close, so an unattended session
// that reached it would stall until its context died, which for a
// headless run means burning the whole timeout on a question no one
// was ever going to see.
func (s *permissionService) promptRefusal(sessionID, forcedReason string) (Decision, bool) {
	switch {
	case s.SessionUnattended(sessionID):
		reason := "nothing is attached to this session to approve it"
		if forcedReason != "" {
			reason = forcedReason + "; " + reason
		}
		return Decision{Outcome: OutcomePolicyDeny, Reason: reason}, true
	case s.policy.Prompt() == PromptDeny:
		reason := forcedReason
		if reason == "" {
			reason = "permission prompts are disabled"
		}
		return Decision{Outcome: OutcomePolicyDeny, Reason: reason}, true
	default:
		return Decision{}, false
	}
}

func (s *permissionService) prompt(ctx context.Context, ticket *Ticket, preview Preview) Decision {
	// Announce the request before queueing behind other prompts, so a
	// waiting call shows as pending rather than silently stalling.
	s.notify(ticket.toolCallID, false, false)

	release, ok := s.acquireSession(ctx, ticket.sessionID)
	if !ok {
		return Decision{Outcome: OutcomeCancelled, Reason: "cancelled while waiting to prompt"}
	}
	defer release()

	// A grant or a refusal may have arrived while this request waited
	// its turn.
	if _, ok := s.sessionDenials.Get(ticket.grant); ok {
		s.notify(ticket.toolCallID, false, true)
		return sessionDenial()
	}
	if !ticket.forced {
		if _, ok := s.sessionPermissions.Get(ticket.grant); ok {
			s.notify(ticket.toolCallID, true, false)
			return Decision{Outcome: OutcomeAllow, Reason: "granted earlier in this session"}
		}
	}

	description := preview.Description
	if description == "" {
		description = describe(ticket.access)
	}
	request := PermissionRequest{
		ID:          uuid.New().String(),
		SessionID:   ticket.sessionID,
		ToolCallID:  ticket.toolCallID,
		ToolName:    ticket.access.Tool,
		Action:      ticket.access.Action.String(),
		Path:        ticket.access.Path,
		MCPServer:   ticket.access.Server,
		MCPTool:     ticket.access.MCPTool,
		Description: description,
		Params:      preview.Params,
		Forced:      ticket.forced,
	}

	respCh := make(chan resolution, 1)
	s.pendingRequests.Set(request.ID, respCh)
	defer s.pendingRequests.Del(request.ID)
	s.pendingGrants.Set(request.ID, *ticket)
	defer s.pendingGrants.Del(request.ID)

	s.PublishReliable(ctx, pubsub.CreatedEvent, request)

	if reviewer := s.editorReviewer(); reviewer != nil && reviewer.Available() {
		if edReq, ok := editorRequest(preview); ok {
			reviewCtx, cancelReview := context.WithCancel(ctx)
			defer cancelReview()
			go s.editorReview(reviewCtx, reviewer, request, edReq)
		}
	}

	select {
	case <-ctx.Done():
		return Decision{Outcome: OutcomeCancelled, Reason: "cancelled while waiting for approval"}
	case res := <-respCh:
		if res.granted {
			return Decision{Outcome: OutcomeAllow, Reason: "approved by the user"}
		}
		return Decision{Outcome: OutcomeUserDeny, Reason: res.reason}
	}
}

// diffPreview is implemented by the Params of edit-shaped requests
// (tools.EditPermissionsParams and its write/multiedit/merge
// equivalents). permission cannot import the tools package without
// creating an import cycle, so the match is structural: any Params
// satisfying this interface is offered to the editor.
type diffPreview interface {
	// DiffPreview returns the file identity and both sides of the
	// change, in the order editorapproval.Request wants them.
	DiffPreview() (filePath, oldContent, newContent string)
}

// editorRequest builds an editorapproval.Request from a Preview whose
// Params describes a file diff. It reports false for anything else,
// such as a bash command or an MCP call.
func editorRequest(preview Preview) (editorapproval.Request, bool) {
	dp, ok := preview.Params.(diffPreview)
	if !ok {
		return editorapproval.Request{}, false
	}
	filePath, oldContent, newContent := dp.DiffPreview()
	return editorapproval.Request{
		FilePath:    filePath,
		OldContent:  oldContent,
		NewContent:  newContent,
		Description: preview.Description,
	}, true
}

// editorReviewer loads the attached EditorReviewer, if any.
func (s *permissionService) editorReviewer() EditorReviewer {
	p := s.editor.Load()
	if p == nil {
		return nil
	}
	return *p
}

// editorReview asks an external editor to review req and feeds its
// decision into the same resolution path a terminal answer takes.
// resolve makes the first answer from either side win and turns the
// other into a no-op, so this needs no coordination with prompt's own
// select beyond the context it's passed.
func (s *permissionService) editorReview(ctx context.Context, reviewer EditorReviewer, request PermissionRequest, req editorapproval.Request) {
	decision, err := reviewer.Review(ctx, req)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("VS Code diff review failed; waiting on the terminal prompt", "error", err)
		}
		return
	}
	switch decision.Outcome {
	case editorapproval.OutcomeApprove:
		s.Grant(request)
	case editorapproval.OutcomeDeny:
		request.DenyReason = decision.Reason
		s.Deny(request)
	}
}

// forcedPrompt reports a request that must reach the user whatever the
// stored grants say. Analysis that could not decompose a command is
// treated the same as a dangerous one: not knowing what a command
// touches is a reason to ask, never a reason to allow.
func (s *permissionService) forcedPrompt(access Access) (bool, string) {
	if access.AlwaysAsk {
		return true, "this action always needs approval"
	}
	if access.Action != ActionExecute || access.Command == "" {
		return false, ""
	}
	scan := shellscan.Scan(access.Command, s.commandDir(access))
	if scan.Opaque {
		return true, "command could not be analysed: " + scan.Reason
	}
	for _, segment := range scan.Segments {
		if len(segment.Words) == 0 {
			continue
		}
		if segment.Dangerous {
			return true, "command runs " + segment.Words[0] + ", which always needs approval"
		}
		// A vehicle carries whatever it is handed, so approving it once
		// says nothing about what it will run next time.
		if segment.Vehicle {
			return true, "command runs " + segment.Words[0] +
				", which can carry any other command"
		}
	}
	return false, ""
}

// grantDir is the directory a grant is tied to. Only a command has
// one: the same words mean different things in different places, so
// `go test ./...` approved in the workspace must not also approve it
// against a directory the user never saw.
//
// Resolved, so that two spellings of one directory share the approval
// the user already gave rather than asking twice.
func (s *permissionService) grantDir(access Access) string {
	if access.Action != ActionExecute {
		return ""
	}
	return resolvePath(s.commandDir(access), "")
}

// grantScope narrows an access to what a session grant may cover, so
// that approving one thing does not approve its neighbours.
func (s *permissionService) grantScope(access Access) string {
	switch access.Action {
	case ActionExecute:
		if access.Command == "" {
			return access.Path
		}
		return s.commandGrantScope(access.Command)
	case ActionNetwork:
		host := urlHost(access.URL)
		if access.Path == "" {
			return host
		}
		// A download that lands on disk is approved for where it
		// lands, not just for the host. The directory rather than the
		// file keeps a batch of downloads to one prompt.
		return host + " -> " + filepath.Dir(access.Path)
	case ActionMCP:
		if access.MCPTool == "" {
			return access.Server
		}
		return access.Server + "/" + access.MCPTool
	default:
		return access.Path
	}
}

// commandGrantScope picks the command words a grant covers. A safe verb
// grants its own prefix, an ordinary command grants its verb plus
// flags, and anything dangerous or able to carry another command is
// pinned to the exact string it was approved for.
func (s *permissionService) commandGrantScope(command string) string {
	scan := shellscan.Scan(command, s.workingDir)
	if scan.Opaque || len(scan.Segments) != 1 {
		return command
	}
	segment := scan.Segments[0]
	words := segment.Words

	n := len(words)
	if !segment.Dangerous && !segment.Vehicle {
		if safe := shellscan.SafePrefix(words); safe > 0 {
			n = safe
		} else {
			n = min(2, len(words))
			for n < len(words) && strings.HasPrefix(words[n], "-") {
				n++
			}
		}
	}

	scope := strings.Join(words[:n], " ")
	// The stored key must parse back to the very words it was cut from.
	// Otherwise a quoted argument holding a space or a metacharacter
	// could mint a key that later matches a different command.
	check := shellscan.Scan(scope, s.workingDir)
	if check.Opaque || len(check.Segments) != 1 ||
		!slices.Equal(check.Segments[0].Words, words[:n]) {
		return command
	}
	return scope
}

// acquireSession takes the session's prompt slot, or reports false when
// the caller's context ends first. Waiting in a select rather than on a
// mutex is what lets a cancelled call give up its place in the queue.
func (s *permissionService) acquireSession(ctx context.Context, sessionID string) (func(), bool) {
	gate := s.sessionGates.GetOrSet(sessionID, func() chan struct{} {
		return make(chan struct{}, 1)
	})
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, true
	case <-ctx.Done():
		return nil, false
	}
}

// RegisterChild records that childID was spawned by parentID, e.g. a
// sub-agent or branch session. It never grants childID anything on
// its own; it only lets sessionChain resolve attendedness and grants
// by walking up to the root instead of copying state once at spawn
// time. Calling it more than once for the same child simply updates
// the parent it points at.
func (s *permissionService) RegisterChild(childID, parentID string) {
	if childID == "" || parentID == "" || childID == parentID {
		return
	}
	s.sessionParents.Set(childID, parentID)
}

// sessionChain lists sessionID and every ancestor RegisterChild
// connects it to, root last. The cap guards a RegisterChild misuse
// that formed a cycle; it never triggers on the tree any caller in
// this codebase actually builds.
func (s *permissionService) sessionChain(sessionID string) []string {
	chain := []string{sessionID}
	seen := map[string]bool{sessionID: true}
	for len(chain) < 64 {
		parent, ok := s.sessionParents.Get(chain[len(chain)-1])
		if !ok {
			break
		}
		if seen[parent] {
			slog.Warn("Permission session chain has a cycle", "session", sessionID, "at", parent)
			break
		}
		chain = append(chain, parent)
		seen[parent] = true
	}
	return chain
}

// rootOf reports the top of sessionID's RegisterChild chain, or
// sessionID itself when nothing ever registered it as a child. Grants
// are keyed on the root so a sub-agent and the session that
// dispatched it share one approval instead of asking twice.
func (s *permissionService) rootOf(sessionID string) string {
	chain := s.sessionChain(sessionID)
	return chain[len(chain)-1]
}

func (s *permissionService) SetSessionUnattended(sessionID string, unattended bool) {
	s.sessionUnattended.Set(sessionID, unattended)
}

// SessionUnattended reports the nearest explicit mark on sessionID's
// chain, checking sessionID itself before any ancestor. A session
// nothing ever marked, anywhere on its chain, is attended: the
// ordinary, interactive case.
func (s *permissionService) SessionUnattended(sessionID string) bool {
	for _, id := range s.sessionChain(sessionID) {
		if unattended, ok := s.sessionUnattended.Get(id); ok {
			return unattended
		}
	}
	return false
}

func (s *permissionService) notify(toolCallID string, granted, denied bool) {
	s.notificationBroker.PublishReliable(context.Background(), pubsub.CreatedEvent, PermissionNotification{
		ToolCallID: toolCallID,
		Granted:    granted,
		Denied:     denied,
	})
}

// resolve atomically removes the pending request entry for the given
// permission and, if it was still pending, publishes exactly one
// PermissionNotification and forwards the outcome to the waiter on
// respCh. It returns true if this call resolved the request, false if
// it had already been resolved (e.g., by another concurrent caller) or
// the request ID is unknown.
//
// If onResolve is non-nil it runs after the pending entry has been
// taken but before the notification is published or the waiter is
// unblocked. This lets GrantPersistent record the session permission
// only when it actually wins the race, so a losing GrantPersistent
// that lost to a Deny does not leak an auto-approve entry.
//
// All three public resolution methods (Grant, GrantPersistent, Deny)
// route through this helper so multi-subscriber UIs can race safely:
// the first caller wins, the rest become no-ops.
func (s *permissionService) resolve(permission PermissionRequest, granted, denied bool, onResolve func()) bool {
	respCh, ok := s.pendingRequests.Take(permission.ID)
	if !ok {
		return false
	}

	if onResolve != nil {
		onResolve()
	}

	s.notify(permission.ToolCallID, granted, denied)

	// respCh is buffered (cap 1) and only ever has at most one sender
	// per request because Take removes the entry under the map lock,
	// so this send never blocks.
	respCh <- resolution{granted: granted, reason: permission.DenyReason}
	return true
}

func (s *permissionService) GrantPersistent(permission PermissionRequest) bool {
	// Record the persistent grant only if this call wins the
	// pending-request race. Otherwise a losing GrantPersistent that
	// lost to a Deny would still leave an auto-approve entry behind,
	// silently flipping later denied calls to allowed.
	return s.resolve(permission, true, false, func() {
		ticket, ok := s.pendingGrants.Get(permission.ID)
		// A forced request is one the user must see every time, so it
		// never mints a grant that would skip the next prompt.
		if !ok || ticket.forced {
			return
		}
		s.sessionPermissions.Set(ticket.grant, true)
		s.releasePendingSiblings(permission.ID, ticket.grant)
	})
}

// releasePendingSiblings grants every other still-pending request that
// shares grant's key. Without this, a sibling sub-agent whose identical
// access was already parked in prompt() before this session-wide grant
// landed would stay blocked forever, even though the exact same access
// would now auto-allow on a fresh Gate call.
func (s *permissionService) releasePendingSiblings(exclude string, grant GrantKey) {
	for id, ticket := range s.pendingGrants.Seq2() {
		if id == exclude || ticket.forced || ticket.grant != grant {
			continue
		}
		s.resolve(PermissionRequest{ID: id, ToolCallID: ticket.toolCallID}, true, false, nil)
	}
}

func (s *permissionService) Grant(permission PermissionRequest) bool {
	return s.resolve(permission, true, false, nil)
}

func (s *permissionService) Deny(permission PermissionRequest) bool {
	return s.resolve(permission, false, true, nil)
}

// DenyPersistent records the refusal only if this call wins the
// pending-request race, for the same reason GrantPersistent does: a
// losing call must not leave a rule behind that the user never chose.
func (s *permissionService) DenyPersistent(permission PermissionRequest) bool {
	return s.resolve(permission, false, true, func() {
		ticket, ok := s.pendingGrants.Get(permission.ID)
		if !ok {
			return
		}
		s.sessionDenials.Set(ticket.grant, true)
		s.denyPendingSiblings(permission.ID, ticket.grant)
	})
}

// denyPendingSiblings refuses every other still-pending request that
// shares grant's key, so a sibling sub-agent parked in prompt() is not
// left waiting on a question whose answer is already known.
func (s *permissionService) denyPendingSiblings(exclude string, grant GrantKey) {
	for id, ticket := range s.pendingGrants.Seq2() {
		if id == exclude || ticket.grant != grant {
			continue
		}
		s.resolve(PermissionRequest{ID: id, ToolCallID: ticket.toolCallID}, false, true, nil)
	}
}

func (s *permissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification] {
	return s.notificationBroker.Subscribe(ctx)
}

func (s *permissionService) Mode() PermissionMode {
	return PermissionMode(s.mode.Load())
}

func (s *permissionService) SetMode(mode PermissionMode) {
	s.mode.Store(uint32(mode))
}

func (s *permissionService) YoloSkipMerge() bool {
	return s.yoloSkipMerge.Load()
}

func (s *permissionService) SetYoloSkipMerge(enabled bool) {
	s.yoloSkipMerge.Store(enabled)
}

// SetEditorReviewer implements Service.
func (s *permissionService) SetEditorReviewer(editor EditorReviewer) {
	if editor == nil {
		s.editor.Store(nil)
		return
	}
	s.editor.Store(&editor)
}

// withinScope reports the accesses that need no approval because they
// stay inside the directory the user pointed Angela at. Looking around
// the workspace is the job; reaching outside it is the user's business,
// and so is every write, every network call and every MCP call.
//
// A deny rule still outranks this: the ladder checks rules first, so
// `deny read **/.env` keeps working on a file sitting in the workspace.
func (s *permissionService) withinScope(access Access) (string, bool) {
	switch access.Action {
	case ActionRead, ActionList:
		if access.Path == "" {
			return "reads state Angela already holds", true
		}
		if root, ok := s.readRootOf(resolvePath(access.Path, s.workingDir)); ok {
			return "reads inside " + root, true
		}
		return "", false

	case ActionExecute:
		if access.Command == "" {
			return "", false
		}
		// A command is only safe when every link in it is read-only and
		// touches nothing outside the read roots — starting with the
		// directory it runs in, which must be the working directory
		// itself. Operands alone do not settle that: a command carrying
		// none of them still reads whatever sits around it, so
		// `git status` pointed at another checkout reports on a project
		// the user never opened.
		cwd := s.commandDir(access)
		if !withinResolvedDir(resolvePath(cwd, s.workingDir), s.workingDir) {
			return "", false
		}
		inside := func(path string) bool {
			_, ok := s.readRootOf(resolvePath(path, cwd))
			return ok
		}
		if shellscan.Scan(access.Command, cwd).Safe(inside) {
			return "read-only command inside the read roots", true
		}
		return "", false

	default:
		return "", false
	}
}

// readRootOf returns the read root that contains the resolved path.
func (s *permissionService) readRootOf(resolved string) (string, bool) {
	for _, root := range s.readRoots {
		if withinResolvedDir(resolved, root) {
			return root, true
		}
	}
	return "", false
}

// commandDir is the directory a command runs in, which is the path the
// bash tool resolved rather than the service's own working directory.
func (s *permissionService) commandDir(access Access) string {
	if access.Path != "" {
		return access.Path
	}
	return s.workingDir
}

// PolicyDenial reports the deny rule refusing this access, without
// prompting or recording anything.
func (s *permissionService) PolicyDenial(access Access) (Decision, bool) {
	return denialOf(s.policy.Evaluate(access, s.workingDir))
}

// denialOf turns a verdict into a refusal, so the gate and the early
// check that runs before it cannot drift apart.
func denialOf(verdict Verdict) (Decision, bool) {
	if verdict.Matched && verdict.Action == RuleDeny {
		return Decision{Outcome: OutcomePolicyDeny, Reason: verdict.Reason}, true
	}
	return Decision{}, false
}

// describe renders the fallback prompt text for a tool that does not
// supply its own preview.
func describe(access Access) string {
	switch access.Action {
	case ActionExecute:
		if access.Command != "" {
			return "Execute command: " + access.Command
		}
		return "Run " + access.Tool
	case ActionNetwork:
		return "Reach " + access.URL
	case ActionMCP:
		if access.MCPTool != "" {
			return "Call " + access.Server + "/" + access.MCPTool
		}
		return "Use MCP server " + access.Server
	case ActionEdit:
		return "Write " + access.Path
	case ActionList:
		return "List " + access.Path
	case ActionMerge:
		return "Merge this branch into the conversation it forked from"
	default:
		if access.Path == "" {
			return "Run " + access.Tool
		}
		return "Read " + access.Path
	}
}

func urlHost(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	return parsed.Hostname()
}
