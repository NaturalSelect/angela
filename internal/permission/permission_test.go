package permission

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NaturalSelect/angela/internal/editorapproval"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// editAccess is an access that no rung of the ladder settles on its
// own, so every test using it reaches the prompt.
func editAccess(path string) Access {
	return Access{Tool: "edit", Action: ActionEdit, Path: path}
}

func gate(ctx context.Context, svc Service, sessionID, callID string, access Access) Decision {
	return svc.Gate(ctx, GateRequest{
		SessionID:  sessionID,
		ToolCallID: callID,
		Access:     access,
	})
}

// gateAsync runs a gate call that is expected to prompt, and returns a
// function that waits for its decision.
func gateAsync(ctx context.Context, svc Service, sessionID, callID string, access Access) func() Decision {
	var (
		wg       sync.WaitGroup
		decision Decision
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		decision = gate(ctx, svc, sessionID, callID, access)
	}()
	return func() Decision {
		wg.Wait()
		return decision
	}
}

func TestPromptSurvivesFullSubscription(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		svc := NewPermissionService(dir, ModeManual, nil).(*permissionService)
		svc.Broker = pubsub.NewBrokerWithOptions[PermissionRequest](1)
		sub := svc.Subscribe(t.Context())
		svc.Publish(pubsub.CreatedEvent, PermissionRequest{ID: "previous"})
		wait := gateAsync(t.Context(), svc, "session", "call", editAccess(filepath.Join(dir, "test.txt")))
		time.Sleep(time.Second)
		require.Equal(t, "previous", (<-sub).Payload.ID)
		synctest.Wait()
		select {
		case ev := <-sub:
			require.Equal(t, "call", ev.Payload.ToolCallID)
			require.True(t, svc.Grant(ev.Payload))
		default:
			t.Fatal("approval did not reach the subscriber after the buffer drained")
		}
		require.True(t, wait().Allowed())
	})
}

func TestSkipRace(t *testing.T) {
	svc := NewPermissionService("/tmp", ModeManual, nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		svc.SetMode(ModeYolo)
	}()
	go func() {
		defer wg.Done()
		svc.Mode()
	}()
	wg.Wait()
}

func TestPermissionService_SkipMode(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)

	decision := gate(t.Context(), service, "test-session", "call-1", editAccess("/tmp/test.txt"))
	assert.True(t, decision.Allowed(), "skip mode should grant without prompting")
}

// TestPermissionService_YoloSkipsMergeByDefault pins the historical
// behavior: yolo mode auto-approves a merge just like anything else
// unless YoloSkipMerge has been turned off.
func TestPermissionService_YoloSkipsMergeByDefault(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)
	assert.True(t, service.YoloSkipMerge(), "yolo should skip merge approval by default")

	decision := gate(t.Context(), service, "test-session", "call-1", Access{Tool: "merge", Action: ActionMerge})
	assert.True(t, decision.Allowed(), "yolo mode should grant a merge without prompting by default")
}

// TestPermissionService_YoloSkipMergeDisabled pins the default behavior
// (no --yolo-merge): YoloSkipMerge is off, so a merge reaches the
// prompt even in yolo mode, while every other action keeps sailing
// through untouched.
func TestPermissionService_YoloSkipMergeDisabled(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)
	service.SetYoloSkipMerge(false)
	assert.False(t, service.YoloSkipMerge())

	edit := gate(t.Context(), service, "s1", "call-1", editAccess("/tmp/test.txt"))
	assert.True(t, edit.Allowed(), "yolo mode must keep skipping every other action")

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "call-2", Access{Tool: "merge", Action: ActionMerge})
	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("merge must still reach the prompt in yolo mode once YoloSkipMerge is disabled")
	}
	assert.True(t, wait().Allowed(), "the user's approval must still let the merge through")
}

// TestPermissionService_AllowYoloMerge_NilAllowsMerge pins the default:
// when the per-agent AllowYoloMerge is nil, the workspace-wide
// YoloSkipMerge flag is the only gate.
func TestPermissionService_AllowYoloMerge_NilAllowsMerge(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)

	decision := service.Gate(t.Context(), GateRequest{
		SessionID:      "s1",
		ToolCallID:     "call-1",
		Access:         Access{Tool: "merge", Action: ActionMerge},
		AllowYoloMerge: nil,
	})
	assert.True(t, decision.Allowed(), "nil AllowYoloMerge must defer to the workspace flag")
}

// TestPermissionService_AllowYoloMerge_FalseBlocksYoloMerge pins the
// per-agent override: even when the workspace YoloSkipMerge is on,
// setting AllowYoloMerge to false forces the merge to prompt.
func TestPermissionService_AllowYoloMerge_FalseBlocksYoloMerge(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)
	assert.True(t, service.YoloSkipMerge(), "precondition: workspace flag is on")

	events := service.Subscribe(t.Context())
	deny := false
	done := make(chan Decision, 1)
	go func() {
		done <- service.Gate(t.Context(), GateRequest{
			SessionID:      "s1",
			ToolCallID:     "call-1",
			Access:         Access{Tool: "merge", Action: ActionMerge},
			AllowYoloMerge: &deny,
		})
	}()

	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("merge must reach the prompt when per-agent AllowYoloMerge is false")
	}
	assert.True(t, (<-done).Allowed())
}

// TestPermissionService_AllowYoloMerge_FalseDoesNotAffectOtherActions
// pins that a per-agent AllowYoloMerge=false only restricts the merge
// action; every other yolo skip is unaffected.
func TestPermissionService_AllowYoloMerge_FalseDoesNotAffectOtherActions(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)
	deny := false

	decision := service.Gate(t.Context(), GateRequest{
		SessionID:      "s1",
		ToolCallID:     "call-1",
		Access:         editAccess("/tmp/test.txt"),
		AllowYoloMerge: &deny,
	})
	assert.True(t, decision.Allowed(), "AllowYoloMerge must not restrict non-merge actions")
}

// TestPermissionService_AllowYoloMerge_WorkspaceFlagTakesPrecedence
// pins that both flags must agree: if the workspace YoloSkipMerge is
// off, a per-agent AllowYoloMerge=true cannot override it.
func TestPermissionService_AllowYoloMerge_WorkspaceFlagTakesPrecedence(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/tmp", ModeYolo, nil)
	service.SetYoloSkipMerge(false)
	allow := true

	events := service.Subscribe(t.Context())
	done := make(chan Decision, 1)
	go func() {
		done <- service.Gate(t.Context(), GateRequest{
			SessionID:      "s1",
			ToolCallID:     "call-1",
			Access:         Access{Tool: "merge", Action: ActionMerge},
			AllowYoloMerge: &allow,
		})
	}()

	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("merge must still prompt when workspace YoloSkipMerge is off, even with AllowYoloMerge=true")
	}
	assert.True(t, (<-done).Allowed())
}

// TestPermissionService_AutoAcceptEditsMode pins that ModeAutoAcceptEdits
// only widens the ladder for edits: an edit is granted without a
// prompt, but every other action still runs the normal ladder.
func TestPermissionService_AutoAcceptEditsMode(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	outside := t.TempDir()
	service := NewPermissionService(dir, ModeAutoAcceptEdits, nil)

	edit := gate(t.Context(), service, "s1", "call-1", editAccess(filepath.Join(dir, "main.go")))
	assert.True(t, edit.Allowed(), "auto-accept-edits mode should grant an edit without prompting")

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "call-2", Access{
		Tool: "read", Action: ActionRead, Path: filepath.Join(outside, "secret"),
	})
	select {
	case ev := <-events:
		service.Deny(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a non-edit action must still reach the prompt under auto-accept-edits mode")
	}
	assert.False(t, wait().Allowed())
}

// TestPermissionService_DenyRuleOutranksAutoAcceptEdits pins that a
// deny rule still refuses an edit even when auto-accept-edits mode
// would otherwise grant it without asking.
func TestPermissionService_DenyRuleOutranksAutoAcceptEdits(t *testing.T) {
	t.Parallel()

	policy, err := CompilePolicy([]Rule{
		{Action: RuleDeny, Tool: "edit", Pattern: "**/.env"},
	}, nil, PromptAsk)
	require.NoError(t, err)

	service := NewPermissionService("/work", ModeAutoAcceptEdits, policy)

	decision := gate(t.Context(), service, "s1", "call-1", editAccess("/work/.env"))
	assert.Equal(t, OutcomePolicyDeny, decision.Outcome, "a deny rule must survive auto-accept-edits mode")

	other := gate(t.Context(), service, "s1", "call-2", editAccess("/work/main.go"))
	assert.True(t, other.Allowed())
}

// TestPermissionService_DenyRuleOutranksSkip pins the priority the
// user chose: a deny rule is the configuration's word, and turning off
// prompts must not turn it off too.
func TestPermissionService_DenyRuleOutranksSkip(t *testing.T) {
	t.Parallel()

	policy, err := CompilePolicy([]Rule{
		{Action: RuleDeny, Tool: "edit", Pattern: "**/.env"},
	}, nil, PromptAsk)
	require.NoError(t, err)

	service := NewPermissionService("/work", ModeYolo, policy)

	decision := gate(t.Context(), service, "s1", "call-1", editAccess("/work/.env"))
	assert.Equal(t, OutcomePolicyDeny, decision.Outcome,
		"a deny rule must survive --yolo")
	assert.False(t, decision.Allowed())

	// Anything the rule does not cover still rides the skip switch.
	other := gate(t.Context(), service, "s1", "call-2", editAccess("/work/main.go"))
	assert.True(t, other.Allowed())
}

// TestPermissionService_DangerousCommandAlwaysPrompts pins that no
// stored grant and no allow rule can wave a dangerous verb through:
// the user has to see it every time.
func TestPermissionService_DangerousCommandAlwaysPrompts(t *testing.T) {
	t.Parallel()

	policy, err := CompilePolicy([]Rule{{Action: RuleAllow, Tool: "bash"}}, nil, PromptAsk)
	require.NoError(t, err)
	service := NewPermissionService("/work", ModeManual, policy)

	access := Access{
		Tool:    "bash",
		Action:  ActionExecute,
		Command: "rm -rf build",
		Path:    "/work",
	}

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "call-1", access)

	select {
	case ev := <-events:
		assert.Contains(t, ev.Payload.Description, "rm -rf build")
		// Approving for the session must not mint a reusable grant.
		service.GrantPersistent(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a dangerous command must reach the prompt")
	}
	require.True(t, wait().Allowed())

	// The very same command must prompt again.
	wait2 := gateAsync(t.Context(), service, "s1", "call-2", access)
	select {
	case ev := <-events:
		service.Deny(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a dangerous command must prompt again despite the grant")
	}
	assert.Equal(t, OutcomeUserDeny, wait2().Outcome)
}

// TestPermissionService_SafeCommandNeedsNoPrompt pins that a read-only
// command confined to the working directory runs without asking.
func TestPermissionService_SafeCommandNeedsNoPrompt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil)

	decision := gate(t.Context(), service, "s1", "call-1", Access{
		Tool:    "bash",
		Action:  ActionExecute,
		Command: "ls -la",
		Path:    dir,
	})
	assert.True(t, decision.Allowed(), "a read-only command should not prompt")
}

// TestPermissionService_ReadOnlyCommandsOnReadRootsNeedNoPrompt pins that
// a read-only command may touch a read root outside the working
// directory, such as the folder spilled tool output lives in, while
// anything that writes there or reaches elsewhere still asks.
func TestPermissionService_ReadOnlyCommandsOnReadRootsNeedNoPrompt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	spill := t.TempDir()
	elsewhere := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil, spill)
	spilled := filepath.Join(spill, "s1", "output-1.txt")

	allowed := map[string]string{
		"byte range": "tail -c +60001 " + spilled + " | head -c 2000",
		"pattern":    "grep -oE '.{0,200}foo.{0,200}' " + spilled,
		"plain read": "head -n 5 " + spilled,
	}
	for name, command := range allowed {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			decision := gate(t.Context(), service, "s1", "c-"+name, Access{
				Tool: "bash", Action: ActionExecute, Command: command, Path: dir,
			})
			assert.True(t, decision.Allowed(), "a read-only command on a read root should not prompt")
		})
	}

	asks := map[string]string{
		"write to the root":     "tee " + spilled + " < /dev/null",
		"remove from the root":  "rm " + spilled,
		"read elsewhere":        "cat " + filepath.Join(elsewhere, "secret"),
		"root plus elsewhere":   "cat " + spilled + " " + filepath.Join(elsewhere, "secret"),
		"pipe into elsewhere":   "cat " + spilled + " | tee " + filepath.Join(elsewhere, "copy"),
		"recursive over a root": "grep -r foo " + spill,
	}
	for name, command := range asks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, ok := service.(*permissionService).withinScope(Access{
				Tool: "bash", Action: ActionExecute, Command: command, Path: dir,
			})
			assert.False(t, ok, "this must still reach the user")
		})
	}
}

// TestPermissionService_CommandMustRunInTheWorkingDirectory pins that a
// read root widens what a command may read, not where it may run: a
// command started inside a read root is outside the directory the user
// pointed Angela at.
func TestPermissionService_CommandMustRunInTheWorkingDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	spill := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil, spill).(*permissionService)

	_, ok := service.withinScope(Access{
		Tool: "bash", Action: ActionExecute, Command: "ls", Path: spill,
	})
	assert.False(t, ok)
}

// TestPermissionService_ReadScope pins that reading inside the
// working directory is free while reading outside it is not.
func TestPermissionService_ReadScope(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	outside := t.TempDir()
	skills := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil, skills)

	inside := gate(t.Context(), service, "s1", "c1", Access{
		Tool: "read", Action: ActionRead, Path: filepath.Join(dir, "main.go"),
	})
	assert.True(t, inside.Allowed(), "reads inside the working directory are free")

	skill := gate(t.Context(), service, "s1", "c2", Access{
		Tool: "read", Action: ActionRead, Path: filepath.Join(skills, "SKILL.md"),
	})
	assert.True(t, skill.Allowed(), "reads inside a skills directory are free")

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "c3", Access{
		Tool: "read", Action: ActionRead, Path: filepath.Join(outside, "secret"),
	})
	select {
	case ev := <-events:
		service.Deny(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a read outside the working directory must prompt")
	}
	assert.False(t, wait().Allowed())
}

// TestPermissionService_MergeAlwaysPrompts pins that a merge is never
// waved through by scope. It reaches no file and runs no command, so
// every heuristic that auto-allows harmless-looking access would let it
// past — but approving it is the user's only say over whether a branch
// ends and its result crosses back into the parent conversation.
func TestPermissionService_MergeAlwaysPrompts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil)

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "c1", Access{
		Tool: "merge", Action: ActionMerge,
	})
	select {
	case ev := <-events:
		service.Deny(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a merge must reach the user")
	}
	assert.Equal(t, OutcomeUserDeny, wait().Outcome)
}

// A rejected merge must not be remembered: the branch stays alive so the
// user can have it adjust the summary, and the retry has to ask again.
func TestPermissionService_MergeDenialIsNotRemembered(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil)
	merge := Access{Tool: "merge", Action: ActionMerge}

	events := service.Subscribe(t.Context())

	first := gateAsync(t.Context(), service, "s1", "c1", merge)
	service.Deny((<-events).Payload)
	require.False(t, first().Allowed())

	second := gateAsync(t.Context(), service, "s1", "c2", merge)
	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a second merge must prompt again rather than inherit the refusal")
	}
	assert.True(t, second().Allowed())
}

// TestPermissionService_DenyOutcomesDiffer pins the semantic split: a
// refusal from the configuration is an obstacle the model may route
// around, while a refusal from the user ends the turn.
func TestPermissionService_DenyOutcomesDiffer(t *testing.T) {
	t.Parallel()

	policy, err := CompilePolicy([]Rule{
		{Action: RuleDeny, Tool: "edit", Pattern: "**/vendor/**"},
	}, nil, PromptAsk)
	require.NoError(t, err)
	service := NewPermissionService("/work", ModeManual, policy)

	byPolicy := gate(t.Context(), service, "s1", "c1", editAccess("/work/vendor/x.go"))
	assert.Equal(t, OutcomePolicyDeny, byPolicy.Outcome)
	assert.NotEmpty(t, byPolicy.Reason, "a policy denial must explain itself")

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "c2", editAccess("/work/main.go"))
	service.Deny((<-events).Payload)
	assert.Equal(t, OutcomeUserDeny, wait().Outcome)
}

// TestPermissionService_DenyReasonReachesDecision pins that the text a
// user attaches to a denial rides through Deny to the Decision the
// caller gets back, since that's the only path a typed explanation has
// to reach the model's tool response. A plain deny with no reason must
// leave Decision.Reason empty, matching the pre-existing behavior
// DecisionResponse relies on for its generic "User denied permission"
// text.
func TestPermissionService_DenyReasonReachesDecision(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "c1", editAccess("/work/a.go"))
	request := (<-events).Payload
	request.DenyReason = "not needed for this task"
	service.Deny(request)
	decision := wait()
	assert.Equal(t, OutcomeUserDeny, decision.Outcome)
	assert.Equal(t, "not needed for this task", decision.Reason)

	events2 := service.Subscribe(t.Context())
	wait2 := gateAsync(t.Context(), service, "s2", "c2", editAccess("/work/b.go"))
	service.Deny((<-events2).Payload)
	decision2 := wait2()
	assert.Equal(t, OutcomeUserDeny, decision2.Outcome)
	assert.Empty(t, decision2.Reason, "a plain deny must not invent a reason")
}

// TestPermissionService_SessionsPromptConcurrently pins that one
// session waiting on the user does not block another. The old service
// held a single global lock for the whole prompt.
func TestPermissionService_SessionsPromptConcurrently(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	events := service.Subscribe(t.Context())

	waitA := gateAsync(t.Context(), service, "session-a", "a1", editAccess("/work/a.go"))
	waitB := gateAsync(t.Context(), service, "session-b", "b1", editAccess("/work/b.go"))

	pending := map[string]PermissionRequest{}
	for range 2 {
		select {
		case ev := <-events:
			pending[ev.Payload.SessionID] = ev.Payload
		case <-time.After(2 * time.Second):
			t.Fatal("both sessions should be able to prompt at once")
		}
	}
	require.Len(t, pending, 2, "each session must get its own prompt")

	service.Grant(pending["session-a"])
	service.Deny(pending["session-b"])

	assert.True(t, waitA().Allowed())
	assert.Equal(t, OutcomeUserDeny, waitB().Outcome)
}

// TestPermissionService_CancelledWhileQueued pins that a caller whose
// context ends while it waits for the session's prompt slot gives up
// its place instead of deadlocking behind the request ahead of it.
func TestPermissionService_CancelledWhileQueued(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	events := service.Subscribe(t.Context())

	// First request takes the session's slot and holds it.
	holder := gateAsync(t.Context(), service, "s1", "c1", editAccess("/work/a.go"))
	var first PermissionRequest
	select {
	case ev := <-events:
		first = ev.Payload
	case <-time.After(2 * time.Second):
		t.Fatal("first request never prompted")
	}

	// Second request queues behind it, then is cancelled.
	ctx, cancel := context.WithCancel(t.Context())
	queued := gateAsync(ctx, service, "s1", "c2", editAccess("/work/b.go"))
	cancel()
	assert.Equal(t, OutcomeCancelled, queued().Outcome)

	service.Grant(first)
	assert.True(t, holder().Allowed())
}

func TestConcurrentReadPromptResponsesStayWithTheirCall(t *testing.T) {
	t.Parallel()
	work, outside := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		svc := NewPermissionService(work, ModeManual, nil)
		requests := svc.Subscribe(t.Context())
		calls := map[string]func() Decision{}
		for _, id := range []string{"allow", "deny"} {
			calls[id] = gateAsync(t.Context(), svc, "s", id, Access{Tool: toolnames.Read, Action: ActionRead, Path: filepath.Join(outside, id)})
		}
		ids := map[string]bool{}
		for range calls {
			synctest.Wait()
			require.Len(t, requests, 1)
			req := (<-requests).Payload
			require.False(t, ids[req.ID])
			ids[req.ID] = true
			require.Equal(t, filepath.Join(outside, req.ToolCallID), req.Path)
			if req.ToolCallID == "allow" {
				require.True(t, svc.Grant(req))
			} else {
				require.Equal(t, "deny", req.ToolCallID)
				req.DenyReason = "not this file"
				require.True(t, svc.Deny(req))
			}
			require.True(t, req.Resolved())
			require.False(t, svc.GrantPersistent(req))
		}
		require.True(t, calls["allow"]().Allowed())
		require.Equal(t, Decision{Outcome: OutcomeUserDeny, Reason: "not this file"}, calls["deny"]())
		require.Len(t, ids, 2)
	})
}

func TestConcurrentReadPromptCancellation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	synctest.Test(t, func(t *testing.T) {
		svc := NewPermissionService(dir, ModeManual, nil)
		requests := svc.Subscribe(t.Context())
		notes := svc.SubscribeNotifications(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := make([]func() Decision, len(paths))
		for i, path := range paths {
			wait[i] = gateAsync(ctx, svc, "session", path, Access{Tool: toolnames.Read, Action: ActionRead, Path: path})
		}
		synctest.Wait()
		require.Len(t, requests, 1, "one prompt at a time in a session")
		req := (<-requests).Payload
		require.Len(t, notes, 2)
		<-notes
		<-notes
		cancel()
		for _, done := range wait {
			require.Equal(t, OutcomeCancelled, done().Outcome)
		}
		synctest.Wait()
		require.Len(t, notes, 2, "cancelled active and queued calls must leave the pending state")
		var closed []string
		for range 2 {
			n := (<-notes).Payload
			require.True(t, n.Denied)
			closed = append(closed, n.ToolCallID)
		}
		require.ElementsMatch(t, paths, closed)
		require.False(t, svc.GrantPersistent(req))
		require.Empty(t, requests)
	})
}

func TestPermissionService_HookApproval(t *testing.T) {
	t.Parallel()

	t.Run("matching tool call ID short-circuits the prompt", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		ctx := WithHookApproval(t.Context(), "call-42")
		decision := gate(ctx, service, "s1", "call-42", editAccess("/work/a.go"))
		assert.True(t, decision.Allowed(), "hook-approved call should bypass the prompt")
	})

	t.Run("approval is scoped to the stamped tool call ID", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		ctx := WithHookApproval(t.Context(), "call-42")
		events := service.Subscribe(t.Context())
		wait := gateAsync(ctx, service, "s1", "call-other", editAccess("/work/a.go"))

		service.Deny((<-events).Payload)
		assert.False(t, wait().Allowed(),
			"stamped approval must not apply to a different tool call")
	})

	t.Run("a hook cannot approve a dangerous command", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		ctx := WithHookApproval(t.Context(), "call-7")
		events := service.Subscribe(t.Context())
		wait := gateAsync(ctx, service, "s1", "call-7", Access{
			Tool: "bash", Action: ActionExecute, Command: "sudo rm -rf /", Path: "/work",
		})

		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("a dangerous command must prompt even when a hook approved it")
		}
		assert.False(t, wait().Allowed())
	})

	t.Run("notifies subscribers that permission was granted", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		notifications := service.SubscribeNotifications(t.Context())

		ctx := WithHookApproval(t.Context(), "call-99")
		decision := gate(ctx, service, "s1", "call-99", editAccess("/work/a.go"))
		require.True(t, decision.Allowed())

		event := <-notifications
		assert.Equal(t, "call-99", event.Payload.ToolCallID)
		assert.True(t, event.Payload.Granted, "subscribers should see a granted notification")
	})
}

func TestPermissionService_SequentialProperties(t *testing.T) {
	t.Parallel()

	t.Run("persistent grant covers the repeat", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		events := service.Subscribe(t.Context())

		access := editAccess("/work/test.txt")
		wait := gateAsync(t.Context(), service, "session1", "c1", access)
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed(), "first request should be granted")

		repeat := gate(t.Context(), service, "session1", "c2", access)
		assert.True(t, repeat.Allowed(), "second request should be auto-approved")
	})

	t.Run("a one-off grant does not cover the repeat", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		events := service.Subscribe(t.Context())

		access := editAccess("/work/test.txt")
		wait := gateAsync(t.Context(), service, "session2", "c1", access)
		service.Grant((<-events).Payload)
		require.True(t, wait().Allowed(), "first request should be granted")

		wait2 := gateAsync(t.Context(), service, "session2", "c2", access)
		service.Deny((<-events).Payload)
		assert.False(t, wait2().Allowed(), "second request should be denied")
	})

	t.Run("a grant does not leak across sessions", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		events := service.Subscribe(t.Context())

		access := editAccess("/work/test.txt")
		wait := gateAsync(t.Context(), service, "session-a", "c1", access)
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed())

		wait2 := gateAsync(t.Context(), service, "session-b", "c2", access)
		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("another session must not inherit the grant")
		}
		assert.False(t, wait2().Allowed())
	})
}

// TestPermissionService_ResolveIdempotency covers the multi-subscriber
// resolve guarantees: exactly one notification per resolution, racing
// callers see "already resolved", and stray Grant/Deny calls for unknown
// IDs are safe no-ops.
func TestPermissionService_ResolveIdempotency(t *testing.T) {
	t.Parallel()

	t.Run("concurrent grants resolve exactly once", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		events := service.Subscribe(t.Context())
		notifications := service.SubscribeNotifications(t.Context())

		wait := gateAsync(t.Context(), service, "race-session", "race-call",
			editAccess("/work/race"))

		var pending PermissionRequest
		select {
		case ev := <-events:
			pending = ev.Payload
		case <-time.After(2 * time.Second):
			t.Fatal("permission request was never published")
		}

		// Drain the initial "request opened" notification (Granted ==
		// false && Denied == false) so the next read is the resolution
		// itself.
		select {
		case ev := <-notifications:
			require.False(t, ev.Payload.Granted, "initial notification must not be granted")
			require.False(t, ev.Payload.Denied, "initial notification must not be denied")
		case <-time.After(2 * time.Second):
			t.Fatal("initial notification was never published")
		}

		// Race two grants from two goroutines.
		var (
			resolvedCount atomic.Int32
			start         = make(chan struct{})
			racers        sync.WaitGroup
		)
		for range 2 {
			racers.Go(func() {
				<-start
				if service.Grant(pending) {
					resolvedCount.Add(1)
				}
			})
		}
		close(start)
		racers.Wait()

		assert.True(t, wait().Allowed(), "request should observe its grant")

		assert.Equal(t, int32(1), resolvedCount.Load(),
			"exactly one Grant should report it resolved the request")

		select {
		case ev := <-notifications:
			assert.True(t, ev.Payload.Granted, "resolution notification should be granted")
			assert.Equal(t, "race-call", ev.Payload.ToolCallID)
		case <-time.After(2 * time.Second):
			t.Fatal("resolution notification was never published")
		}
		select {
		case ev := <-notifications:
			t.Fatalf("unexpected duplicate notification: %+v", ev.Payload)
		case <-time.After(50 * time.Millisecond):
			// good: no duplicate.
		}

		ps := service.(*permissionService)
		assert.Equal(t, 0, len(ps.pendingRequests),
			"pendingRequests must be empty after resolution")

		assert.False(t, service.Grant(pending),
			"a third Grant should report already-resolved")
	})

	t.Run("grant after deny is a no-op", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		events := service.Subscribe(t.Context())
		notifications := service.SubscribeNotifications(t.Context())

		wait := gateAsync(t.Context(), service, "deny-first", "df-call",
			editAccess("/work/df"))

		var pending PermissionRequest
		select {
		case ev := <-events:
			pending = ev.Payload
		case <-time.After(2 * time.Second):
			t.Fatal("permission request was never published")
		}

		<-notifications

		assert.True(t, service.Deny(pending), "Deny should resolve the request")
		assert.Equal(t, OutcomeUserDeny, wait().Outcome)

		assert.False(t, service.Grant(pending),
			"Grant after Deny should report already-resolved")

		select {
		case ev := <-notifications:
			require.True(t, ev.Payload.Denied,
				"the only post-initial notification must be the denial")
		case <-time.After(2 * time.Second):
			t.Fatal("denial notification was never published")
		}
		select {
		case ev := <-notifications:
			t.Fatalf("Grant after Deny must not publish: %+v", ev.Payload)
		case <-time.After(50 * time.Millisecond):
			// good.
		}
	})

	t.Run("losing GrantPersistent does not record session permission", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		events := service.Subscribe(t.Context())
		notifications := service.SubscribeNotifications(t.Context())

		access := editAccess("/work/rp")
		wait := gateAsync(t.Context(), service, "race-persist", "rp-call", access)

		var pending PermissionRequest
		select {
		case ev := <-events:
			pending = ev.Payload
		case <-time.After(2 * time.Second):
			t.Fatal("permission request was never published")
		}

		<-notifications

		// Deny wins, then a competing GrantPersistent loses.
		assert.True(t, service.Deny(pending), "Deny should resolve the request")
		assert.False(t, service.GrantPersistent(pending),
			"GrantPersistent after Deny should report already-resolved")
		assert.False(t, wait().Allowed(), "request should observe denial")

		// The losing GrantPersistent must not have inserted an
		// auto-approve entry, so a matching follow-up still prompts.
		wait2 := gateAsync(t.Context(), service, "race-persist", "rp-call-2", access)
		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("follow-up request was auto-approved; persistent grant leaked")
		}
		assert.False(t, wait2().Allowed(),
			"follow-up request should be denied, not auto-approved")
	})

	t.Run("grant for unknown id is a safe no-op", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)

		notifications := service.SubscribeNotifications(t.Context())

		bogus := PermissionRequest{
			ID:         "does-not-exist",
			ToolCallID: "ghost",
			ToolName:   "tool",
			Action:     "act",
			Path:       "/work/ghost",
		}

		assert.NotPanics(t, func() {
			assert.False(t, service.Grant(bogus),
				"Grant for unknown ID should report already-resolved")
			assert.False(t, service.GrantPersistent(bogus),
				"GrantPersistent for unknown ID should report already-resolved")
			assert.False(t, service.Deny(bogus),
				"Deny for unknown ID should report already-resolved")
		})

		select {
		case ev := <-notifications:
			t.Fatalf("unknown-ID resolution must not publish: %+v", ev.Payload)
		case <-time.After(50 * time.Millisecond):
			// good: no notification.
		}
	})
}

// TestPermissionService_GrantScopeIsPerPath pins that approving one
// file does not approve its neighbours. The scope used to be derived
// with filepath.Dir, and only when the file already existed, so the
// same tool and action silently changed granularity.
func TestPermissionService_GrantScopeIsPerPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	approved := filepath.Join(dir, "approved.go")
	neighbour := filepath.Join(dir, "neighbour.go")

	service := NewPermissionService(dir, ModeManual, nil)
	events := service.Subscribe(t.Context())

	wait := gateAsync(t.Context(), service, "session1", "c1", editAccess(approved))
	service.GrantPersistent((<-events).Payload)
	require.True(t, wait().Allowed())

	// The same file is now covered by the grant.
	repeat := gate(t.Context(), service, "session1", "c2", editAccess(approved))
	require.True(t, repeat.Allowed())

	// A sibling in the same directory is not.
	wait2 := gateAsync(t.Context(), service, "session1", "c3", editAccess(neighbour))
	prompted := <-events
	require.Equal(t, neighbour, prompted.Payload.Path)
	service.Deny(prompted.Payload)
	assert.False(t, wait2().Allowed(), "a sibling file must be asked about separately")
}

// TestPermissionService_CommandGrantScope pins how far a session grant
// for a command reaches: it follows the verb and its flags, and never
// spills onto a different command.
func TestPermissionService_CommandGrantScope(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil).(*permissionService)

	tests := []struct {
		name    string
		command string
		want    string
	}{
		{"safe verb keeps its prefix", "git status --short", "git status"},
		{"ordinary command keeps verb and flags", "cargo -q build", "cargo -q"},
		{"dangerous verb is pinned whole", "rm -rf build", "rm -rf build"},
		{"a command that can carry another is pinned whole", "sudo apt install x", "sudo apt install x"},
		{"a build runner is pinned whole", "make -j4 build", "make -j4 build"},
		{"a chain is pinned whole", "make && ./run", "make && ./run"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := service.grantScope(Access{
				Tool: "bash", Action: ActionExecute, Command: tt.command, Path: dir,
			})
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestDownloadGrantCoversWhereItLands pins that approving one download
// approves where it landed, not the whole host. Without this, allowing
// a file into the workspace would silently allow the next one into any
// directory the process can write.
func TestDownloadGrantCoversWhereItLands(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	outside := t.TempDir()

	download := func(dir, name string) Access {
		return Access{
			Tool:   "download",
			Action: ActionNetwork,
			URL:    "https://example.com/" + name,
			Path:   filepath.Join(dir, name),
		}
	}

	t.Run("a grant does not follow the host to another directory", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService(workDir, ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s1", "c1", download(workDir, "a.sh"))
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed())

		// Same host, a directory the user never saw: must ask again.
		wait2 := gateAsync(t.Context(), service, "s1", "c2", download(outside, "b.sh"))
		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-t.Context().Done():
			t.Fatal("the second download never prompted; the host grant covered it")
		}
		require.False(t, wait2().Allowed())
	})

	t.Run("a grant still covers the same directory", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService(workDir, ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s2", "c1", download(outside, "a.sh"))
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed())

		repeat := gate(t.Context(), service, "s2", "c2", download(outside, "b.sh"))
		assert.True(t, repeat.Allowed(),
			"a batch of downloads into one directory must not prompt per file")
	})

	t.Run("a fetch that writes nothing still grants by host", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService(workDir, ModeManual, nil).(*permissionService)

		first := Access{Tool: "web_fetch", Action: ActionNetwork, URL: "https://example.com/a"}
		second := Access{Tool: "web_fetch", Action: ActionNetwork, URL: "https://example.com/b"}
		assert.Equal(t, service.grantScope(first), service.grantScope(second))
	})
}

// TestCommandGrantCoversWhereItRuns pins that approving a command
// approves it where the user watched it run. The same words do
// different things in different places — `go build ./...` builds one
// project in the workspace and another somewhere else — so a grant
// carried by the words alone would run the second on the strength of
// the user having agreed to the first.
func TestCommandGrantCoversWhereItRuns(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	outside := t.TempDir()

	command := func(dir, c string) Access {
		return Access{Tool: "bash", Action: ActionExecute, Command: c, Path: dir}
	}

	t.Run("a grant does not follow the command elsewhere", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService(workDir, ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s1", "c1", command(workDir, "go build ./..."))
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed())

		// The same words against a directory the user never saw.
		wait2 := gateAsync(t.Context(), service, "s1", "c2", command(outside, "go build ./..."))
		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-t.Context().Done():
			t.Fatal("the second run never prompted; the grant travelled with the words")
		}
		require.False(t, wait2().Allowed())
	})

	t.Run("a grant still covers the directory it was given for", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService(workDir, ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s2", "c1", command(workDir, "go build ./..."))
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed())

		repeat := gate(t.Context(), service, "s2", "c2", command(workDir, "go build ./cmd/..."))
		assert.True(t, repeat.Allowed(),
			"the same command in the approved directory must not prompt again")
	})

	t.Run("two spellings of one directory share the approval", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService(workDir, ModeManual, nil)
		events := service.Subscribe(t.Context())

		link := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(workDir, link))

		wait := gateAsync(t.Context(), service, "s3", "c1", command(workDir, "go build ./..."))
		service.GrantPersistent((<-events).Payload)
		require.True(t, wait().Allowed())

		repeat := gate(t.Context(), service, "s3", "c2", command(link, "go build ./..."))
		assert.True(t, repeat.Allowed(),
			"a link to the approved directory is the approved directory")
	})
}

// TestChdirInsideTheCommandIsFollowed pins the other half of "where
// does this run": the working_dir parameter is only the starting point,
// and `cd` in the command string moves it. A check that trusted the
// parameter alone would clear `cd /elsewhere && ...` on the strength of
// a directory the command leaves in its first word.
func TestChdirInsideTheCommandIsFollowed(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "sub"), 0o755))

	service := NewPermissionService(workDir, ModeManual, nil).(*permissionService)
	scoped := func(command string) bool {
		_, ok := service.withinScope(Access{
			Tool: "bash", Action: ActionExecute, Command: command, Path: workDir,
		})
		return ok
	}

	t.Run("cd within the workspace stays quiet", func(t *testing.T) {
		t.Parallel()
		assert.True(t, scoped("cd sub && git status"))
	})

	t.Run("cd to an absolute path outside is the user's call", func(t *testing.T) {
		t.Parallel()
		assert.False(t, scoped("cd "+outside+" && git status"))
	})

	t.Run("cd out by a relative path is the user's call", func(t *testing.T) {
		t.Parallel()
		assert.False(t, scoped("cd .. && git status"))
	})

	t.Run("operands after cd resolve against the directory it moved to", func(t *testing.T) {
		t.Parallel()
		// From sub/, "../x" is workDir/x — inside. Reading it against
		// the starting directory instead would place it above the
		// workspace and refuse a file the user plainly allowed.
		assert.True(t, scoped("cd sub && cat ../x"))
	})

	t.Run("cd does not buy a way out through relative operands", func(t *testing.T) {
		t.Parallel()
		assert.False(t, scoped("cd sub && cat ../../../etc/passwd"))
	})

	t.Run("a chain is pinned whole, so no prefix of it is granted", func(t *testing.T) {
		t.Parallel()
		chain := "cd " + outside + " && git status"
		assert.Equal(t, chain, service.grantScope(Access{
			Tool: "bash", Action: ActionExecute, Command: chain, Path: workDir,
		}), "approving a chain must not mint a grant that a bare verb can match")
	})
}

// TestReadOnlyCommandsStayInTheWorkspace pins that the quiet path for a
// read-only command is the workspace, not the machine. A command with
// no file operands — `git status`, `ls` with no argument — reads
// whatever directory it runs in, so running it elsewhere reports on a
// project the user never pointed Angela at.
func TestReadOnlyCommandsStayInTheWorkspace(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	outside := t.TempDir()
	service := NewPermissionService(workDir, ModeManual, nil).(*permissionService)

	t.Run("inside the workspace it runs unprompted", func(t *testing.T) {
		t.Parallel()
		_, ok := service.withinScope(Access{
			Tool: "bash", Action: ActionExecute, Command: "git status", Path: workDir,
		})
		assert.True(t, ok, "looking around the workspace is the job")
	})

	t.Run("outside the workspace it is the user's call", func(t *testing.T) {
		t.Parallel()
		_, ok := service.withinScope(Access{
			Tool: "bash", Action: ActionExecute, Command: "git status", Path: outside,
		})
		assert.False(t, ok,
			"git status reports on whatever repository it runs in")
	})
}

// settle runs a gate call that must not need anyone, and fails the test
// if it parks on a prompt instead of deciding. A plain assertion on the
// outcome cannot tell "refused" from "still waiting" — a blocked call
// only surfaces once the context dies, which in a headless run means
// the whole invocation is spent before anyone learns why.
func settle(t *testing.T, svc Service, sessionID string, access Access) Decision {
	t.Helper()
	done := make(chan Decision, 1)
	go func() { done <- gate(t.Context(), svc, sessionID, "call-1", access) }()
	select {
	case decision := <-done:
		return decision
	case <-time.After(5 * time.Second):
		t.Fatal("gate blocked waiting for an approval nothing in this session can give")
		return Decision{}
	}
}

func forcedCommand(command string) Access {
	return Access{Tool: "bash", Action: ActionExecute, Command: command, Path: "/work"}
}

// TestUnattendedSessionRefusesRatherThanWaits covers the headless case:
// `angela run`, CI, anything piping a prompt in. Such a session has
// nobody to answer a prompt, so whatever the ladder cannot settle on
// its own — a dangerous or unreadable command, chief among them — must
// be refused outright instead of parking the run until its context
// dies.
func TestUnattendedSessionRefusesRatherThanWaits(t *testing.T) {
	t.Parallel()

	unattendedRun := func(t *testing.T) Service {
		t.Helper()
		service := NewPermissionService("/work", ModeManual, nil)
		// Exactly what App.RunNonInteractive does.
		service.SetSessionUnattended("s1", true)
		return service
	}

	t.Run("a dangerous verb is refused, not awaited", func(t *testing.T) {
		t.Parallel()
		decision := settle(t, unattendedRun(t), "s1", forcedCommand("rm -rf build"))

		assert.Equal(t, OutcomePolicyDeny, decision.Outcome)
		assert.False(t, decision.Allowed())
	})

	t.Run("a command that cannot be read is refused, not awaited", func(t *testing.T) {
		t.Parallel()
		decision := settle(t, unattendedRun(t), "s1", forcedCommand("echo $(whoami)"))

		assert.Equal(t, OutcomePolicyDeny, decision.Outcome)
		assert.False(t, decision.Allowed())
	})

	t.Run("the refusal says why, and keeps the original reason", func(t *testing.T) {
		t.Parallel()
		decision := settle(t, unattendedRun(t), "s1", forcedCommand("rm -rf build"))

		assert.Contains(t, decision.Reason, "rm",
			"the reason must still name what tripped the prompt")
		assert.Contains(t, decision.Reason, "attached",
			"the reason must say nobody could have approved it")
	})

	t.Run("work that needs no prompt still runs", func(t *testing.T) {
		t.Parallel()
		// Being unattended only changes what happens once a request
		// reaches a prompt; refusing the unanswerable must not refuse
		// work the ladder already settles on its own via scope.
		decision := settle(t, unattendedRun(t), "s1", forcedCommand("git status"))

		assert.True(t, decision.Allowed(),
			"an unattended session must still do the work it can settle alone")
	})

	t.Run("a deny rule still outranks everything", func(t *testing.T) {
		t.Parallel()
		policy, err := CompilePolicy([]Rule{{Action: RuleDeny, Tool: "edit"}}, nil, PromptAsk)
		require.NoError(t, err)
		service := NewPermissionService("/work", ModeManual, policy)
		service.SetSessionUnattended("s1", true)

		decision := settle(t, service, "s1", editAccess("/work/main.go"))
		assert.Equal(t, OutcomePolicyDeny, decision.Outcome)
	})
}

// TestUnattendedIsInheritedByDispatchedWork pins the rule a sub-agent
// dispatch relies on: whether anyone can answer depends on where the
// run started, not on how deep it nested. A child of a headless run is
// itself headless, all the way down; a child of a session someone is
// watching still gets to ask.
func TestUnattendedIsInheritedByDispatchedWork(t *testing.T) {
	t.Parallel()

	// What Coordinator does when it spawns a sub-agent session: it
	// registers the parent, and nothing else. Attendedness resolves by
	// walking the chain rather than being copied at spawn time.
	dispatch := func(svc Service, parent, child string) {
		svc.RegisterChild(child, parent)
	}

	t.Run("a child of a headless run refuses too", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		service.SetSessionUnattended("root", true)

		dispatch(service, "root", "child")
		dispatch(service, "child", "grandchild")

		require.True(t, service.SessionUnattended("grandchild"),
			"nesting must not lose track of there being no one to ask")
		decision := settle(t, service, "grandchild", forcedCommand("rm -rf build"))
		assert.Equal(t, OutcomePolicyDeny, decision.Outcome)
	})

	t.Run("a child of a watched session still asks", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		// A TUI session: nothing marks it unattended.
		dispatch(service, "root", "child")

		require.False(t, service.SessionUnattended("child"))

		events := service.Subscribe(t.Context())
		wait := gateAsync(t.Context(), service, "child", "call-1", forcedCommand("rm -rf build"))

		select {
		case ev := <-events:
			assert.Contains(t, ev.Payload.Description, "rm -rf build")
			service.Grant(ev.Payload)
		case <-time.After(5 * time.Second):
			t.Fatal("a dispatched sub-agent must still be able to ask the user")
		}
		assert.True(t, wait().Allowed())
	})
}

// TestCommandsThatLeaveTheMachineReachTheUser pins at the gate what the
// scan pins on its own: reading a cluster or a git remote is not the
// same as reading the workspace, and the scope check must not settle it
// on the user's behalf.
//
// An unattended session makes the answer observable without a
// subscriber: whatever the scope check would have waved through comes
// back allowed, and whatever needs a human comes back refused rather
// than parking on a prompt nobody is there to answer.
func TestCommandsThatLeaveTheMachineReachTheUser(t *testing.T) {
	t.Parallel()

	command := func(c string) Access {
		return Access{Tool: "bash", Action: ActionExecute, Command: c, Path: "/work"}
	}

	t.Run("a remote read is not auto-approved", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		service.SetSessionUnattended("s", true)

		for _, c := range []string{
			"kubectl get secrets -o yaml",
			"kubectl logs some-pod",
			"git ls-remote https://private.example/repo",
		} {
			decision := settle(t, service, "s", command(c))
			assert.False(t, decision.Allowed(),
				"%q leaves the machine and must be the user's call", c)
		}
	})

	t.Run("a local read-only command still runs unprompted", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		service.SetSessionUnattended("s", true)

		for _, c := range []string{"ls -la", "git status", "git log --oneline"} {
			decision := settle(t, service, "s", command(c))
			assert.True(t, decision.Allowed(),
				"%q stays on the machine and looking around is the job", c)
		}
	})

	t.Run("an explicit rule still allows them", func(t *testing.T) {
		t.Parallel()
		policy := mustPolicy(t, []Rule{
			{Action: RuleAllow, Tool: "bash", Pattern: "kubectl get *"},
		}, nil)
		service := NewPermissionService("/work", ModeManual, policy)
		service.SetSessionUnattended("s", true)

		decision := settle(t, service, "s", command("kubectl get pods"))
		assert.True(t, decision.Allowed(),
			"taking it off the safe list must leave it configurable")
	})
}

// TestAskRuleIsForced pins that an `ask` rule gets exactly the same
// treatment as a dangerous command: it survives every form of
// pre-approval below it in the ladder, and it never mints a reusable
// grant, so the user sees it on every matching call. Only Yolo, which
// skips before the ladder is even consulted, still skips it.
func TestAskRuleIsForced(t *testing.T) {
	t.Parallel()

	policy := mustPolicy(t, []Rule{
		{Action: RuleAsk, Tool: "edit", Pattern: "**/.env"},
	}, nil)

	t.Run("auto-accepting edits does not skip it", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeAutoAcceptEdits, policy)
		events := service.Subscribe(t.Context())
		wait := gateAsync(t.Context(), service, "s1", "call-1", editAccess("/work/.env"))

		select {
		case ev := <-events:
			service.Grant(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("an ask rule must reach the prompt even under auto-accept-edits")
		}
		assert.True(t, wait().Allowed())
	})

	t.Run("a hook approval does not skip it", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, policy)
		ctx := WithHookApproval(t.Context(), "call-1")
		events := service.Subscribe(t.Context())
		wait := gateAsync(ctx, service, "s1", "call-1", editAccess("/work/.env"))

		select {
		case ev := <-events:
			service.Grant(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("an ask rule must reach the prompt despite the hook approval")
		}
		assert.True(t, wait().Allowed())
	})

	t.Run("GrantPersistent does not mint a grant", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, policy)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s1", "call-1", editAccess("/work/.env"))
		select {
		case ev := <-events:
			service.GrantPersistent(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("an ask rule must reach the prompt")
		}
		require.True(t, wait().Allowed())

		wait2 := gateAsync(t.Context(), service, "s1", "call-2", editAccess("/work/.env"))
		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("an ask rule must prompt again despite the grant")
		}
		assert.Equal(t, OutcomeUserDeny, wait2().Outcome)
	})

	t.Run("yolo still skips it", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeYolo, policy)
		decision := gate(t.Context(), service, "s1", "call-1", editAccess("/work/.env"))
		assert.True(t, decision.Allowed())
	})
}

// TestAlwaysAskAccessIsForced pins that an access marked AlwaysAsk, which is
// what AngelaReload sends, is asked about every time. No stored grant or
// hook approval may stand in for the user. Only Yolo skips it.
func TestAlwaysAskAccessIsForced(t *testing.T) {
	t.Parallel()

	access := Access{Tool: toolnames.AngelaReload, Action: ActionExecute, AlwaysAsk: true}

	t.Run("the prompt is marked forced", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s1", "call-1", access)
		select {
		case ev := <-events:
			assert.True(t, ev.Payload.Forced, "front ends read this to hide the always-allow choice")
			service.Grant(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("the call must reach the prompt")
		}
		require.True(t, wait().Allowed())
	})

	t.Run("GrantPersistent does not mint a grant", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s1", "call-1", access)
		select {
		case ev := <-events:
			service.GrantPersistent(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("the first call must reach the prompt")
		}
		require.True(t, wait().Allowed())

		wait2 := gateAsync(t.Context(), service, "s1", "call-2", access)
		select {
		case ev := <-events:
			service.Deny(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("the second call must prompt again despite the earlier grant")
		}
		assert.Equal(t, OutcomeUserDeny, wait2().Outcome)
	})

	t.Run("a hook approval does not skip it", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		ctx := WithHookApproval(t.Context(), "call-1")
		events := service.Subscribe(t.Context())

		wait := gateAsync(ctx, service, "s1", "call-1", access)
		select {
		case ev := <-events:
			service.Grant(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("the call must reach the prompt despite the hook approval")
		}
		assert.True(t, wait().Allowed())
	})

	t.Run("an unattended session is refused", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		service.SetSessionUnattended("s1", true)

		decision := gate(t.Context(), service, "s1", "call-1", access)
		assert.Equal(t, OutcomePolicyDeny, decision.Outcome)
	})

	t.Run("yolo still skips it", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeYolo, nil)
		assert.True(t, gate(t.Context(), service, "s1", "call-1", access).Allowed())
	})
}

// TestExecuteWithoutCommandIsNotForced pins that an empty command alone is
// no reason to force a prompt. Only an access marked AlwaysAsk is forced, so
// a Bash call with no command keeps the ordinary ladder.
func TestExecuteWithoutCommandIsNotForced(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil).(*permissionService)

	forced, _ := service.forcedPrompt(Access{Tool: toolnames.Bash, Action: ActionExecute})
	assert.False(t, forced)

	forced, _ = service.forcedPrompt(Access{Tool: toolnames.Bash, Action: ActionExecute, AlwaysAsk: true})
	assert.True(t, forced)
}

// TestAskRuleReachesCommandOperands pins the one behavioural change
// bash commands see from folding ask rules into forced: evaluateCommand
// already computes RuleAsk for a file a command touches, but until now
// Gate ignored it and withinScope waved the read through anyway. An
// ask rule written against a path must reach that file regardless of
// which tool touches it, the same way a deny rule already does.
func TestAskRuleReachesCommandOperands(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	policy := mustPolicy(t, []Rule{
		{Action: RuleAsk, Tool: "read", Pattern: "**/.env"},
	}, nil)
	service := NewPermissionService(dir, ModeManual, policy)

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "call-1", Access{
		Tool: "bash", Action: ActionExecute, Command: "cat .env", Path: dir,
	})
	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("an ask rule on a path must stop a command that reaches it, not just the read tool")
	}
	assert.True(t, wait().Allowed())

	// A file the rule does not name is untouched by it and still runs
	// straight off scope, unprompted.
	decision := gate(t.Context(), service, "s1", "call-2", Access{
		Tool: "bash", Action: ActionExecute, Command: "cat README.md", Path: dir,
	})
	assert.True(t, decision.Allowed())
}

// TestBashReadPathUnchanged is a regression anchor for the one part of
// the ladder this rework must not touch: a safe, read-only command
// confined to the working directory still runs straight off scope, and
// one that is not still needs a real decision. Run identically on a
// root and a session registered under it, since a child must never
// land anywhere different from its root.
func TestBashReadPathUnchanged(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	allowed := []string{
		"git status",
		"cat README.md",
		"grep -n foo internal/agent/coordinator.go",
		"cat foo.txt | grep bar",
	}
	denied := []string{
		"grep foo /etc/passwd",
		"grep -r foo .",
		"rm -rf build",
		"grep foo $(find .)",
	}

	for _, sessionID := range []string{"root", "child"} {
		t.Run(sessionID, func(t *testing.T) {
			t.Parallel()
			service := NewPermissionService(dir, ModeManual, nil)
			service.SetSessionUnattended("root", true)
			service.RegisterChild("child", "root")

			for _, c := range allowed {
				decision := settle(t, service, sessionID, Access{Tool: "bash", Action: ActionExecute, Command: c, Path: dir})
				assert.True(t, decision.Allowed(), "%q should run unprompted", c)
			}
			for _, c := range denied {
				decision := settle(t, service, sessionID, Access{Tool: "bash", Action: ActionExecute, Command: c, Path: dir})
				assert.False(t, decision.Allowed(), "%q must not be auto-approved", c)
			}
		})
	}
}

// TestUnattendedResolvesUpTheChain pins SessionUnattended's exact
// resolution order: a session's own mark always wins, and only a
// session nothing ever marked defers to its parent.
func TestUnattendedResolvesUpTheChain(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	service.SetSessionUnattended("root", true)
	service.RegisterChild("child", "root")
	service.RegisterChild("grandchild", "child")

	assert.True(t, service.SessionUnattended("child"), "an unmarked child defers to its root")
	assert.True(t, service.SessionUnattended("grandchild"), "an unmarked grandchild defers all the way to the root")

	// An explicit mark partway up the chain shadows anything further
	// up: the nearest answer wins, not the root's.
	service.SetSessionUnattended("child", false)
	assert.False(t, service.SessionUnattended("child"))
	assert.False(t, service.SessionUnattended("grandchild"),
		"grandchild must see child's own mark before it ever reaches root")

	// A session's own mark always wins over anything inherited, and
	// never leaks back up to an ancestor.
	service.SetSessionUnattended("grandchild", true)
	assert.True(t, service.SessionUnattended("grandchild"))
	assert.False(t, service.SessionUnattended("child"))
}

// TestGrantsAreSharedAcrossTheTree pins that a grant is keyed on the
// root of the session chain, not the session that happened to ask, so
// approving something once covers it everywhere in the same dispatch
// tree.
func TestGrantsAreSharedAcrossTheTree(t *testing.T) {
	t.Parallel()

	t.Run("a grant from the root covers a child", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		service.RegisterChild("child", "root")

		events := service.Subscribe(t.Context())
		wait := gateAsync(t.Context(), service, "root", "call-1", editAccess("/work/main.go"))
		select {
		case ev := <-events:
			service.GrantPersistent(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("expected the root's edit to reach a prompt")
		}
		require.True(t, wait().Allowed())

		decision := gate(t.Context(), service, "child", "call-2", editAccess("/work/main.go"))
		assert.True(t, decision.Allowed(), "a child must see a grant its root already earned")
	})

	t.Run("a grant from a child covers the root", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		service.RegisterChild("child", "root")

		events := service.Subscribe(t.Context())
		wait := gateAsync(t.Context(), service, "child", "call-1", editAccess("/work/other.go"))
		select {
		case ev := <-events:
			service.GrantPersistent(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("expected the child's edit to reach a prompt")
		}
		require.True(t, wait().Allowed())

		decision := gate(t.Context(), service, "root", "call-2", editAccess("/work/other.go"))
		assert.True(t, decision.Allowed(), "the root must see a grant its own dispatched child already earned")
	})
}

// TestPermissionService_GrantPersistentReleasesPendingSiblings pins
// the concurrent sub-agent bug this rework fixes: GrantPersistent
// must not only record the session-wide grant for future callers, it
// must also release every other request already parked in prompt()
// that shares the same GrantKey. Two sibling sub-agents dispatched
// from the same root each ask for the identical access; approving
// only the first must not leave the second blocked forever, since a
// fresh Gate call for the same access would now auto-allow anyway.
func TestPermissionService_GrantPersistentReleasesPendingSiblings(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	service := NewPermissionService(dir, ModeManual, nil)
	service.RegisterChild("agent-a", "root")
	service.RegisterChild("agent-b", "root")

	path := filepath.Join(dir, "shared.go")
	events := service.Subscribe(t.Context())
	waitA := gateAsync(t.Context(), service, "agent-a", "call-a", editAccess(path))
	waitB := gateAsync(t.Context(), service, "agent-b", "call-b", editAccess(path))

	pending := map[string]PermissionRequest{}
	for range 2 {
		select {
		case ev := <-events:
			pending[ev.Payload.ToolCallID] = ev.Payload
		case <-time.After(2 * time.Second):
			t.Fatal("both sibling sub-agents should reach the prompt")
		}
	}
	require.Len(t, pending, 2, "each sibling must get its own prompt")

	service.GrantPersistent(pending["call-a"])

	assert.True(t, waitA().Allowed(), "the request granted directly must be allowed")
	assert.True(t, waitB().Allowed(),
		"a sibling sharing the same GrantKey must be released too, not left blocked forever")
}

// nextRequest waits for the next request to reach the prompt.
func nextRequest(t *testing.T, events <-chan pubsub.Event[PermissionRequest]) PermissionRequest {
	t.Helper()
	select {
	case ev := <-events:
		return ev.Payload
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the prompt")
		return PermissionRequest{}
	}
}

// requireNoPrompt fails if a request reaches the prompt shortly after.
func requireNoPrompt(t *testing.T, events <-chan pubsub.Event[PermissionRequest]) {
	t.Helper()
	select {
	case ev := <-events:
		t.Fatalf("the request should not have prompted: %+v", ev.Payload)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestPermissionService_DenyPersistent(t *testing.T) {
	t.Parallel()

	t.Run("refuses the same access later without asking", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := NewPermissionService(dir, ModeManual, nil)
		events := service.Subscribe(t.Context())
		path := filepath.Join(dir, "a.go")

		wait := gateAsync(t.Context(), service, "s1", "c1", editAccess(path))
		require.True(t, service.DenyPersistent(nextRequest(t, events)))
		require.Equal(t, OutcomeUserDeny, wait().Outcome)

		again := gate(t.Context(), service, "s1", "c2", editAccess(path))
		assert.Equal(t, OutcomeUserDeny, again.Outcome)
		assert.NotEmpty(t, again.Reason,
			"a reason lets the model take another route instead of ending the turn")
		requireNoPrompt(t, events)
	})

	t.Run("a different access still asks", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := NewPermissionService(dir, ModeManual, nil)
		events := service.Subscribe(t.Context())

		wait := gateAsync(t.Context(), service, "s1", "c1", editAccess(filepath.Join(dir, "a.go")))
		service.DenyPersistent(nextRequest(t, events))
		wait()

		wait2 := gateAsync(t.Context(), service, "s1", "c2", editAccess(filepath.Join(dir, "b.go")))
		service.Grant(nextRequest(t, events))
		assert.True(t, wait2().Allowed(), "the refusal covers a.go only")
	})

	t.Run("another session still asks", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := NewPermissionService(dir, ModeManual, nil)
		events := service.Subscribe(t.Context())
		path := filepath.Join(dir, "a.go")

		wait := gateAsync(t.Context(), service, "s1", "c1", editAccess(path))
		service.DenyPersistent(nextRequest(t, events))
		wait()

		wait2 := gateAsync(t.Context(), service, "s2", "c2", editAccess(path))
		service.Grant(nextRequest(t, events))
		assert.True(t, wait2().Allowed(), "a refusal lasts for its own session tree")
	})

	t.Run("also covers a command that always needs approval", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := NewPermissionService(dir, ModeManual, nil)
		events := service.Subscribe(t.Context())
		access := Access{Tool: "bash", Action: ActionExecute, Command: "rm -rf build", Path: dir}

		wait := gateAsync(t.Context(), service, "s1", "c1", access)
		service.DenyPersistent(nextRequest(t, events))
		wait()

		again := gate(t.Context(), service, "s1", "c2", access)
		assert.Equal(t, OutcomeUserDeny, again.Outcome)
		requireNoPrompt(t, events)
	})

	t.Run("refuses a sibling sub-agent already waiting on the same access", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := NewPermissionService(dir, ModeManual, nil)
		service.RegisterChild("agent-a", "root")
		service.RegisterChild("agent-b", "root")
		events := service.Subscribe(t.Context())
		path := filepath.Join(dir, "shared.go")

		waitA := gateAsync(t.Context(), service, "agent-a", "call-a", editAccess(path))
		waitB := gateAsync(t.Context(), service, "agent-b", "call-b", editAccess(path))
		pending := map[string]PermissionRequest{}
		for range 2 {
			req := nextRequest(t, events)
			pending[req.ToolCallID] = req
		}

		require.True(t, service.DenyPersistent(pending["call-a"]))
		assert.Equal(t, OutcomeUserDeny, waitA().Outcome)
		assert.Equal(t, OutcomeUserDeny, waitB().Outcome,
			"the sibling must not stay blocked on a question already answered")
	})

	t.Run("a call that loses the race records nothing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := NewPermissionService(dir, ModeManual, nil)
		events := service.Subscribe(t.Context())
		path := filepath.Join(dir, "a.go")

		wait := gateAsync(t.Context(), service, "s1", "c1", editAccess(path))
		pending := nextRequest(t, events)
		require.True(t, service.Grant(pending))
		require.False(t, service.DenyPersistent(pending), "already resolved by the grant")
		require.True(t, wait().Allowed())

		wait2 := gateAsync(t.Context(), service, "s1", "c2", editAccess(path))
		service.Grant(nextRequest(t, events))
		assert.True(t, wait2().Allowed(), "a losing call must not leave a refusal behind")
	})

	t.Run("an unknown request is a safe no-op", func(t *testing.T) {
		t.Parallel()
		service := NewPermissionService("/work", ModeManual, nil)
		notifications := service.SubscribeNotifications(t.Context())

		assert.False(t, service.DenyPersistent(PermissionRequest{ID: "ghost", ToolCallID: "ghost"}))
		select {
		case ev := <-notifications:
			t.Fatalf("an unknown request must not publish: %+v", ev.Payload)
		case <-time.After(50 * time.Millisecond):
		}
	})
}

// TestChildNeverWiderThanRoot is the hard constraint this rework
// exists to guarantee: a session registered as a child of a root that
// cannot answer a prompt must reach exactly the same outcome as the
// root would for the same access. Nothing about being a child ever
// widens what it can do.
func TestChildNeverWiderThanRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	policy := mustPolicy(t, []Rule{
		{Action: RuleDeny, Tool: "edit", Pattern: "**/.env"},
	}, nil)

	cases := []struct {
		name   string
		access Access
	}{
		{"read inside workdir", Access{Tool: "read", Action: ActionRead, Path: filepath.Join(dir, "main.go")}},
		{"read outside workdir", Access{Tool: "read", Action: ActionRead, Path: "/etc/passwd"}},
		{"list inside workdir", Access{Tool: "ls", Action: ActionList, Path: dir}},
		{"edit denied by rule", Access{Tool: "edit", Action: ActionEdit, Path: filepath.Join(dir, ".env")}},
		{"edit not covered by any rule", Access{Tool: "edit", Action: ActionEdit, Path: filepath.Join(dir, "main.go")}},
		{"safe command", Access{Tool: "bash", Action: ActionExecute, Command: "git status", Path: dir}},
		{"dangerous command", Access{Tool: "bash", Action: ActionExecute, Command: "rm -rf build", Path: dir}},
		{"network", Access{Tool: "fetch", Action: ActionNetwork, URL: "https://example.com"}},
		{"mcp", Access{Tool: "mcp", Action: ActionMCP, Server: "docker", MCPTool: "list"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			service := NewPermissionService(dir, ModeManual, policy)
			service.SetSessionUnattended("root", true)
			service.RegisterChild("child", "root")

			rootDecision := settle(t, service, "root", tc.access)
			childDecision := settle(t, service, "child", tc.access)
			assert.Equal(t, rootDecision.Outcome, childDecision.Outcome,
				"child and root must reach the same outcome for %q", tc.name)
		})
	}
}

// fakeDiffParams stands in for tools.EditPermissionsParams and its
// write/multiedit/merge equivalents: something outside this package
// that satisfies diffPreview structurally. permission can't import
// tools to use the real thing without an import cycle (tools imports
// permission).
type fakeDiffParams struct {
	filePath, oldContent, newContent string
}

func (p fakeDiffParams) DiffPreview() (filePath, oldContent, newContent string) {
	return p.filePath, p.oldContent, p.newContent
}

// diffPreviewOf builds a Preview whose Params satisfies diffPreview,
// the shape prompt looks for before asking an EditorReviewer.
func diffPreviewOf(filePath, oldContent, newContent string) Preview {
	return Preview{Params: fakeDiffParams{filePath: filePath, oldContent: oldContent, newContent: newContent}}
}

// fakeBashParams looks like a Preview.Params with nothing to do with a
// file diff, e.g. tools.BashPermissionsParams.
type fakeBashParams struct {
	Command string
}

// fakeEditor is a scriptable EditorReviewer.
type fakeEditor struct {
	available bool
	// reviewed, if set, receives every request Review is called with.
	reviewed chan editorapproval.Request
	// NOTE: Hold the reply until cancellation to simulate a late answer.
	hold bool
	// cancelled, if set, is closed once a held Review observes ctx
	// cancellation.
	cancelled chan struct{}
	decision  editorapproval.Decision
	err       error
}

func (f *fakeEditor) Available() bool { return f.available }

func (f *fakeEditor) Review(ctx context.Context, req editorapproval.Request) (editorapproval.Decision, error) {
	if f.reviewed != nil {
		f.reviewed <- req
	}
	if f.hold {
		<-ctx.Done()
		if f.cancelled != nil {
			close(f.cancelled)
		}
	}
	return f.decision, f.err
}

// gateWithPreviewAsync is gateAsync for tests that need to control
// what Preview an EditorReviewer sees.
func gateWithPreviewAsync(ctx context.Context, svc Service, req GateRequest) func() Decision {
	var (
		wg       sync.WaitGroup
		decision Decision
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		decision = svc.Gate(ctx, req)
	}()
	return func() Decision {
		wg.Wait()
		return decision
	}
}

type fakePromptTranslator struct {
	document func(context.Context) (string, error)
	reason   func(context.Context, string) string
}

func (f fakePromptTranslator) TranslateDocument(ctx context.Context) (string, error) {
	return f.document(ctx)
}

func (f fakePromptTranslator) TranslateReason(ctx context.Context, reason string) string {
	return f.reason(ctx, reason)
}

func mergeRequest(translator PromptTranslator) GateRequest {
	preview := diffPreviewOf("PROPOSAL.md", "", "original")
	preview.Translator = translator
	return GateRequest{
		SessionID: "branch",
		Access:    Access{Tool: toolnames.Merge, Action: ActionMerge, AlwaysAsk: true},
		Preview:   preview,
	}
}

func TestMergeReviewSharesTranslation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"translated", nil, "译文"},
		{"failed", errors.New("truncated"), "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				svc := NewPermissionService("/work", ModeManual, nil)
				reviewed := make(chan editorapproval.Request, 1)
				svc.SetEditorReviewer(&fakeEditor{available: true, reviewed: reviewed, hold: true})
				events := svc.Subscribe(t.Context())
				var calls atomic.Int32
				wait := gateWithPreviewAsync(t.Context(), svc, mergeRequest(fakePromptTranslator{
					document: func(context.Context) (string, error) {
						calls.Add(1)
						return "译文", tc.err
					},
				}))
				request := (<-events).Payload
				translated, err := request.Translation()
				require.ErrorIs(t, err, tc.err)
				if err == nil {
					require.Equal(t, tc.want, translated)
				}
				require.Equal(t, tc.want, (<-reviewed).NewContent)
				require.Equal(t, "original", request.Params.(fakeDiffParams).newContent)
				require.EqualValues(t, 1, calls.Load())
				require.True(t, svc.Grant(request))
				require.True(t, wait().Allowed())
			})
		})
	}
}

func TestMergeAnswerCancelsTranslationBeforeEditorOpens(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		svc := NewPermissionService("/work", ModeManual, nil)
		reviewed := make(chan editorapproval.Request, 1)
		svc.SetEditorReviewer(&fakeEditor{available: true, reviewed: reviewed})
		events := svc.Subscribe(t.Context())
		started := make(chan struct{})
		cancelled := make(chan struct{})
		wait := gateWithPreviewAsync(t.Context(), svc, mergeRequest(fakePromptTranslator{
			document: func(ctx context.Context) (string, error) {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return "", ctx.Err()
			},
		}))
		request := (<-events).Payload
		<-started
		require.True(t, svc.Grant(request))
		require.True(t, wait().Allowed())
		<-cancelled
		synctest.Wait()
		require.Empty(t, reviewed)
	})
}

func TestMergeTranslatesOnlyUserSuppliedReasons(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		svc := NewPermissionService("/work", ModeManual, nil)
		events := svc.Subscribe(t.Context())
		req := mergeRequest(fakePromptTranslator{
			reason: func(ctx context.Context, reason string) string {
				assert.NoError(t, ctx.Err())
				assert.Equal(t, "请补测试", reason)
				return "Add tests"
			},
		})
		wait := gateWithPreviewAsync(t.Context(), svc, req)
		request := (<-events).Payload
		request.DenyReason = "请补测试"
		require.True(t, svc.Deny(request))
		require.Equal(t, Decision{Outcome: OutcomeUserDeny, Reason: "Add tests"}, wait())

		wait = gateWithPreviewAsync(t.Context(), svc, req)
		require.True(t, svc.Deny((<-events).Payload))
		require.Equal(t, Decision{Outcome: OutcomeUserDeny}, wait())

		svc.SetMode(ModeYolo)
		require.True(t, svc.Gate(t.Context(), req).Allowed())
	})
}

// TestPermissionService_EditorReviewer_ApproveSettlesWithoutTerminal
// pins that an editor approval alone is enough to let the call
// through: prompt never needs a Grant from a terminal caller.
func TestPermissionService_EditorReviewer_ApproveSettlesWithoutTerminal(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	service.SetEditorReviewer(&fakeEditor{
		available: true,
		decision:  editorapproval.Decision{Outcome: editorapproval.OutcomeApprove},
	})

	decision := service.Gate(t.Context(), GateRequest{
		SessionID:  "s1",
		ToolCallID: "call-1",
		Access:     editAccess("/work/main.go"),
		Preview:    diffPreviewOf("/work/main.go", "old", "new"),
	})
	assert.True(t, decision.Allowed(), "an editor approval must let the call through on its own")
}

// TestPermissionService_EditorReviewer_DenyReachesDecision pins that a
// editor reviewer denial carries its reason all the way to the caller,
// the same way a terminal denial with a reason does. Real editor
// reviewers (VS Code) send a bare denial with no reason so the turn
// stops instead, but the plumbing must still forward a reason if one
// is ever supplied.
func TestPermissionService_EditorReviewer_DenyReachesDecision(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	service.SetEditorReviewer(&fakeEditor{
		available: true,
		decision:  editorapproval.Decision{Outcome: editorapproval.OutcomeDeny, Reason: "not the change I wanted"},
	})

	decision := service.Gate(t.Context(), GateRequest{
		SessionID:  "s1",
		ToolCallID: "call-1",
		Access:     editAccess("/work/main.go"),
		Preview:    diffPreviewOf("/work/main.go", "old", "new"),
	})
	assert.Equal(t, OutcomeUserDeny, decision.Outcome)
	assert.Equal(t, "not the change I wanted", decision.Reason)
}

// TestPermissionService_EditorReviewer_TerminalAnswerCancelsEditor pins
// the parallel design: the terminal dialog is asked at the same time
// as the editor, and whichever answers first wins and cancels the
// other.
func TestPermissionService_EditorReviewer_TerminalAnswerCancelsEditor(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	reviewed := make(chan editorapproval.Request, 1)
	cancelled := make(chan struct{})
	service.SetEditorReviewer(&fakeEditor{available: true, hold: true, reviewed: reviewed, cancelled: cancelled})

	events := service.Subscribe(t.Context())
	wait := gateWithPreviewAsync(t.Context(), service, GateRequest{
		SessionID:  "s1",
		ToolCallID: "call-1",
		Access:     editAccess("/work/main.go"),
		Preview:    diffPreviewOf("/work/main.go", "old", "new"),
	})

	select {
	case <-reviewed:
	case <-time.After(2 * time.Second):
		t.Fatal("an edit-shaped request must be offered to the editor")
	}

	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("the terminal dialog must still be published alongside the editor review")
	}
	assert.True(t, wait().Allowed(), "the terminal's answer must settle the request")

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt returning must cancel the editor review still in flight")
	}
}

func TestPermissionService_EditorReviewer_DetachCancelsOnlyEditor(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		service := NewPermissionService("/work", ModeManual, nil)
		reviewed := make(chan editorapproval.Request, 1)
		cancelled := make(chan struct{})
		service.SetEditorReviewer(&fakeEditor{
			available: true, hold: true, reviewed: reviewed, cancelled: cancelled,
			decision: editorapproval.Decision{Outcome: editorapproval.OutcomeDeny},
		})
		events := service.Subscribe(t.Context())
		wait := gateWithPreviewAsync(t.Context(), service, GateRequest{
			SessionID: "review", ToolCallID: "edit",
			Access: editAccess("/work/main.go"), Preview: diffPreviewOf("/work/main.go", "old", "new"),
		})
		request := (<-events).Payload
		<-reviewed
		service.SetEditorReviewer(nil)
		<-cancelled
		synctest.Wait()
		require.False(t, request.Resolved())
		require.True(t, service.Grant(request))
		require.True(t, wait().Allowed())
	})
}

// TestPermissionService_EditorReviewer_ErrorLeavesTerminalPrompting
// pins the failure-degrades-silently rule: a broken editor channel
// never surfaces to the caller, it just leaves the terminal prompt as
// the only way to answer.
func TestPermissionService_EditorReviewer_ErrorLeavesTerminalPrompting(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	service.SetEditorReviewer(&fakeEditor{available: true, err: errors.New("dial: connection refused")})

	events := service.Subscribe(t.Context())
	wait := gateWithPreviewAsync(t.Context(), service, GateRequest{
		SessionID:  "s1",
		ToolCallID: "call-1",
		Access:     editAccess("/work/main.go"),
		Preview:    diffPreviewOf("/work/main.go", "old", "new"),
	})

	select {
	case ev := <-events:
		service.Deny(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("a broken editor channel must still leave the terminal prompt reachable")
	}
	assert.Equal(t, OutcomeUserDeny, wait().Outcome)
}

// TestPermissionService_EditorReviewer_UnavailableSkipsReview pins
// that prompt checks Available before ever calling Review, so an
// editor that reports itself unavailable is never dialed.
func TestPermissionService_EditorReviewer_UnavailableSkipsReview(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	reviewed := make(chan editorapproval.Request, 1)
	service.SetEditorReviewer(&fakeEditor{available: false, reviewed: reviewed})

	events := service.Subscribe(t.Context())
	wait := gateAsync(t.Context(), service, "s1", "call-1", editAccess("/work/main.go"))

	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("the terminal prompt must still fire when the editor is unavailable")
	}
	assert.True(t, wait().Allowed())

	select {
	case <-reviewed:
		t.Fatal("Review must not be called when Available reports false")
	default:
	}
}

// TestPermissionService_EditorReviewer_NonDiffParamsSkipsReview pins
// that only requests whose Preview.Params look like a file diff are
// offered to the editor; a request like a bash command never is.
func TestPermissionService_EditorReviewer_NonDiffParamsSkipsReview(t *testing.T) {
	t.Parallel()

	service := NewPermissionService("/work", ModeManual, nil)
	reviewed := make(chan editorapproval.Request, 1)
	service.SetEditorReviewer(&fakeEditor{available: true, reviewed: reviewed})

	events := service.Subscribe(t.Context())
	wait := gateWithPreviewAsync(t.Context(), service, GateRequest{
		SessionID:  "s1",
		ToolCallID: "call-1",
		Access:     editAccess("/work/main.go"),
		Preview:    Preview{Params: fakeBashParams{Command: "echo hi"}},
	})

	select {
	case ev := <-events:
		service.Grant(ev.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("the terminal prompt must still fire for a non-diff request")
	}
	assert.True(t, wait().Allowed())

	select {
	case <-reviewed:
		t.Fatal("Review must not be called for Params that aren't diff-shaped")
	default:
	}
}
