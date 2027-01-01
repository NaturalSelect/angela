package permission

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func workerSnapshot(t *testing.T, parent Service, sessionID string) WorkerSnapshot {
	t.Helper()
	snapshot := SnapshotForWorker(parent, sessionID)
	data, err := json.Marshal(snapshot)
	require.NoError(t, err)
	var decoded WorkerSnapshot
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, snapshot, decoded)
	return decoded
}

func workerAsk(parent Service) func(context.Context, WorkerPrompt) (Decision, error) {
	return func(ctx context.Context, prompt WorkerPrompt) (Decision, error) {
		data, err := json.Marshal(prompt)
		if err != nil {
			return Decision{}, err
		}
		var decoded WorkerPrompt
		if err := json.Unmarshal(data, &decoded); err != nil {
			return Decision{}, err
		}
		return ResolveWorkerPrompt(ctx, parent, decoded)
	}
}

func TestWorkerGateAutomaticDecisionsMatchLocal(t *testing.T) {
	t.Parallel()
	dir, skills := t.TempDir(), t.TempDir()
	policy := mustPolicy(t, []Rule{
		{Tool: "edit", Pattern: "**/.env", Action: RuleDeny},
		{Tool: "edit", Pattern: "**/review", Action: RuleAsk},
		{Tool: "network", Action: RuleAllow},
	}, nil)
	local := NewPermissionService(dir, ModeYolo, policy, skills)
	edit := editAccess(filepath.Join(dir, "file"))
	merge := Access{Tool: "merge", Action: ActionMerge}
	for _, tc := range []struct {
		name   string
		access Access
		mode   PermissionMode
		hook   string
		want   Outcome
	}{
		{"read root", Access{Action: ActionRead, Path: filepath.Join(skills, "skill")}, ModeManual, "", OutcomeAllow},
		{"safe command", Access{Action: ActionExecute, Command: "git status"}, ModeManual, "", OutcomeAllow},
		{"policy allow", Access{Action: ActionNetwork, URL: "https://example.org"}, ModeManual, "", OutcomeAllow},
		{"policy before yolo", editAccess(filepath.Join(dir, ".env")), ModeYolo, "call", OutcomePolicyDeny},
		{"auto accept", edit, ModeAutoAcceptEdits, "", OutcomeAllow},
		{"hook", edit, ModeManual, "call", OutcomeAllow},
		{"wrong hook", edit, ModeManual, "other", OutcomePolicyDeny},
		{"ask before hook", editAccess(filepath.Join(dir, "review")), ModeAutoAcceptEdits, "call", OutcomePolicyDeny},
		{"danger before hook", Access{Action: ActionExecute, Command: "rm file"}, ModeManual, "call", OutcomePolicyDeny},
		{"yolo", edit, ModeYolo, "", OutcomeAllow},
		{"merge exception", merge, ModeYolo, "", OutcomePolicyDeny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := NewPermissionService(dir, tc.mode, policy, skills)
			parent.RegisterChild("child", "root")
			parent.SetSessionUnattended("root", true)
			parent.SetYoloSkipMerge(false)
			worker := NewWorkerGate(local, workerSnapshot(t, parent, "child"), func(context.Context, WorkerPrompt) (Decision, error) {
				t.Fatal("automatic decision reached the parent")
				return Decision{}, nil
			})
			ctx := WithHookApproval(t.Context(), tc.hook)
			direct := gate(ctx, parent, "child", "call", tc.access)
			require.Equal(t, tc.want, direct.Outcome)
			require.Equal(t, direct, gate(ctx, worker, "child", "call", tc.access))
			require.Equal(t, ModeYolo, local.Mode())
			require.True(t, local.YoloSkipMerge())
		})
	}
}

func TestWorkerGateUsesLocalPolicyAndReadRoots(t *testing.T) {
	t.Parallel()
	workerDir, hostDir := t.TempDir(), t.TempDir()
	policy, err := CompilePolicy([]Rule{{Tool: "edit", Action: RuleDeny}}, nil, PromptDeny)
	require.NoError(t, err)
	parent := NewPermissionService(hostDir, ModeManual, nil)
	local := NewPermissionService(workerDir, ModeYolo, policy)
	worker := NewWorkerGate(local, workerSnapshot(t, parent, "s"), func(context.Context, WorkerPrompt) (Decision, error) {
		t.Fatal("the worker's policy disables prompting")
		return Decision{}, nil
	})
	_, denied := worker.PolicyDenial(editAccess(filepath.Join(workerDir, "file")))
	require.True(t, denied)
	read := Access{Tool: "read", Action: ActionRead, Path: workerDir}
	require.True(t, gate(t.Context(), worker, "s", "inside", read).Allowed())
	read.Path = hostDir
	require.Equal(t, OutcomePolicyDeny, gate(t.Context(), worker, "s", "outside", read).Outcome)
}

func TestWorkerSnapshotScopesDecisionsToRoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parent := NewPermissionService(dir, ModeManual, nil)
	parent.RegisterChild("child", "root")
	parent.RegisterChild("other", "root")
	events := parent.Subscribe(t.Context())
	edit := editAccess(filepath.Join(dir, "a"))
	wait := gateAsync(t.Context(), parent, "other", "granted", edit)
	require.True(t, parent.GrantPersistent((<-events).Payload))
	require.True(t, wait().Allowed())
	service := Access{Tool: "fetch", Action: ActionNetwork, URL: "https://proxy.example"}
	wait = gateAsync(t.Context(), parent, "root", "denied", service)
	require.True(t, parent.DenyPersistent((<-events).Payload))
	require.False(t, wait().Allowed())
	wait = gateAsync(t.Context(), parent, "unrelated", "unrelated", edit)
	require.True(t, parent.DenyPersistent((<-events).Payload))
	require.False(t, wait().Allowed())

	parent.SetSessionUnattended("root", true)
	parent.SetSessionUnattended("child", false)
	snapshot := workerSnapshot(t, parent, "child")
	require.False(t, snapshot.Unattended)
	require.Len(t, snapshot.Grants, 1)
	require.Len(t, snapshot.Denials, 1)
	worker := NewWorkerGate(NewPermissionService(dir, ModeManual, nil), snapshot, nil)
	via := Access{Tool: "fetch", Action: ActionNetwork, URL: "https://docs.example", ViaURL: service.URL + "/path"}
	ctx := WithHookApproval(t.Context(), "via")
	require.Equal(t, gate(ctx, parent, "child", "edit", edit), gate(ctx, worker, "child", "edit", edit))
	require.Equal(t, sessionDenial(), gate(ctx, worker, "child", "via", via))
	require.Equal(t, OutcomePolicyDeny, gate(ctx, worker, "other", "edit", edit).Outcome)
}

func TestWorkerPromptSharesParentQueueAndLiveDecisions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, grant := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			parent := NewPermissionService(dir, ModeManual, nil)
			parent.RegisterChild("child", "root")
			local := NewPermissionService(dir, ModeManual, nil)
			worker := NewWorkerGate(local, workerSnapshot(t, parent, "child"), workerAsk(parent))
			events := parent.Subscribe(t.Context())
			notifications := parent.SubscribeNotifications(t.Context())
			edit := editAccess(filepath.Join(dir, "file"))
			first := gateAsync(t.Context(), parent, "child", "direct", edit)
			request := (<-events).Payload
			require.Equal(t, "direct", (<-notifications).Payload.ToolCallID)
			second := gateAsync(t.Context(), worker, "child", "worker", edit)
			require.Equal(t, "worker", (<-notifications).Payload.ToolCallID)
			synctest.Wait()
			require.Empty(t, events)
			if grant {
				require.True(t, parent.GrantPersistent(request))
			} else {
				require.True(t, parent.DenyPersistent(request))
			}
			require.Equal(t, grant, first().Allowed())
			decision := second()
			require.Equal(t, grant, decision.Allowed())
			require.Equal(t, decision, gate(t.Context(), parent, "root", "direct-again", edit))
			fresh := NewWorkerGate(local, workerSnapshot(t, parent, "child"), nil)
			require.Equal(t, decision, gate(t.Context(), fresh, "child", "fresh", edit))
			require.Empty(t, events)
		})
	}
}

func TestWorkerPromptForcedAndUnattended(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	policy := mustPolicy(t, []Rule{{Tool: "edit", Action: RuleAsk}}, nil)
	parent := NewPermissionService(dir, ModeManual, policy)
	parent.RegisterChild("child", "root")
	local := NewPermissionService(dir, ModeManual, policy)
	worker := NewWorkerGate(local, workerSnapshot(t, parent, "child"), workerAsk(parent))
	events := parent.Subscribe(t.Context())
	ctx := WithHookApproval(t.Context(), "call")
	edit := editAccess(filepath.Join(dir, "file"))
	wait := gateAsync(ctx, worker, "child", "call", edit)
	request := (<-events).Payload
	require.Equal(t, "child", request.SessionID)
	require.Equal(t, "call", request.ToolCallID)
	require.Equal(t, describe(edit), request.Description)
	require.True(t, request.Forced)
	require.True(t, parent.GrantPersistent(request))
	require.True(t, wait().Allowed())
	require.True(t, request.Resolved())
	require.Empty(t, workerSnapshot(t, parent, "child").Grants)
	parent.SetSessionUnattended("root", true)
	require.Equal(t, gate(ctx, parent, "child", "call", edit), gate(ctx, worker, "child", "call", edit))
}

func TestWorkerPromptUsesWorkerResolvedDirectory(t *testing.T) {
	t.Parallel()
	dir, target := t.TempDir(), t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	parent := NewPermissionService(dir, ModeManual, nil)
	local := NewPermissionService(dir, ModeManual, nil)
	command := Access{Tool: "bash", Action: ActionExecute, Command: "build project", Path: link}
	var prompt WorkerPrompt
	worker := NewWorkerGate(local, workerSnapshot(t, parent, "s"), func(_ context.Context, p WorkerPrompt) (Decision, error) {
		prompt = p
		return cancelledPrompt(), nil
	})
	require.Equal(t, OutcomeCancelled, gate(t.Context(), worker, "s", "call", command).Outcome)
	require.Equal(t, resolvePath(target, ""), prompt.ResolvedDir)
	// The host now sees a different directory at the same path.
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Mkdir(link, 0o755))
	events := parent.Subscribe(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := workerAsk(parent)(t.Context(), prompt)
		done <- err
	}()
	require.True(t, parent.GrantPersistent((<-events).Payload))
	require.NoError(t, <-done)
	parent.SetSessionUnattended("s", true)
	require.False(t, gate(t.Context(), parent, "s", "changed", command).Allowed())
	command.Path = target
	require.True(t, gate(t.Context(), parent, "s", "original", command).Allowed())
}

func TestWorkerPromptCancellationRetiresParentTicket(t *testing.T) {
	t.Parallel()
	parent := NewPermissionService(t.TempDir(), ModeManual, nil)
	worker := NewWorkerGate(parent, workerSnapshot(t, parent, "s"), workerAsk(parent))
	events := parent.Subscribe(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	wait := gateAsync(ctx, worker, "s", "call", editAccess("file"))
	req := (<-events).Payload
	cancel()
	require.Equal(t, OutcomeCancelled, wait().Outcome)
	require.True(t, req.Resolved())
	require.False(t, parent.GrantPersistent(req))
	require.Empty(t, workerSnapshot(t, parent, "s").Grants)
}

func TestWorkerGateFailsClosed(t *testing.T) {
	t.Parallel()
	local := NewPermissionService(t.TempDir(), ModeManual, nil)
	edit := editAccess("file")
	invalid := NewWorkerGate(local, WorkerSnapshot{}, nil)
	_, denied := invalid.PolicyDenial(edit)
	require.True(t, denied)
	snapshot := workerSnapshot(t, local, "s")
	asked := false
	worker := NewWorkerGate(local, snapshot, func(context.Context, WorkerPrompt) (Decision, error) {
		asked = true
		return Decision{}, errors.New("broken transport")
	})
	req := GateRequest{SessionID: "s", ToolCallID: "call", Access: edit}
	for _, params := range []any{make(chan int), func() {}, map[string]string{"private": "data"}} {
		req.Preview.Params = params
		require.Equal(t, OutcomePolicyDeny, worker.Gate(t.Context(), req).Outcome)
	}
	require.False(t, asked)
	require.Equal(t, OutcomePolicyDeny, gate(t.Context(), worker, "s", "call", edit).Outcome)
	require.True(t, asked)
	cancelled := NewWorkerGate(local, snapshot, func(context.Context, WorkerPrompt) (Decision, error) {
		return Decision{}, context.Canceled
	})
	require.Equal(t, OutcomeCancelled, gate(t.Context(), cancelled, "s", "call", edit).Outcome)
}
