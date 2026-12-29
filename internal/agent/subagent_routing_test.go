package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// routingFixture is a coordinator holding one parent session and one child
// session produced by a sub-agent dispatch, with distinct executors for each
// so a misrouted call is visible.
type routingFixture struct {
	coord    *coordinator
	main     *mockSessionAgent
	child    *mockSessionAgent
	parentID string
	childID  string
}

func newRoutingFixture(t *testing.T) routingFixture {
	t.Helper()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	main := newMockSessionAgent(t, "coder", nil)
	coord.rootExecutor = main

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, err = env.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "explore run")
	require.NoError(t, err)

	child, _ := newMockAgent(t, providerID, 4096, nil)
	child.agentID = "explore"

	return routingFixture{
		coord: coord, main: main, child: child,
		parentID: parent.ID, childID: childID,
	}
}

func (f routingFixture) register() {
	f.coord.registerSubagentRoute(f.childID, "explore", f.child)
}

// Cancelling a child session must reach the executor actually running it.
// rootExecutor never ran that session, so addressing it there is a silent
// no-op — which is what happened before routing existed.
func TestCancelReachesTheSubAgentExecutor(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()

	f.coord.Cancel(f.childID)

	require.Equal(t, []string{f.childID}, f.child.cancelled)
	require.Empty(t, f.main.cancelled, "the main agent was asked to cancel a session it never ran")
}

func TestCancelOnANormalSessionStaysOnTheMainAgent(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()

	f.coord.Cancel(f.parentID)

	require.Equal(t, []string{f.parentID}, f.main.cancelled)
	require.Empty(t, f.child.cancelled)
}

// A sub-agent streaming into its session must read as busy, or the UI shows
// idle while output is arriving and Esc appears to do nothing.
func TestIsSessionBusyConsultsTheSubAgentExecutor(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()
	f.child.busy = true

	require.True(t, f.coord.IsSessionBusy(f.childID))
	require.False(t, f.coord.IsSessionBusy(f.parentID),
		"busyness leaked from the sub-agent to the parent session")
}

func TestQueueOperationsRouteToTheSubAgentExecutor(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()
	f.child.queued = []message.QueuedPrompt{{Prompt: "follow up"}}

	require.Equal(t, 1, f.coord.QueuedPrompts(f.childID))
	require.Equal(t, []message.QueuedPrompt{{Prompt: "follow up"}}, f.coord.QueuedPromptsList(f.childID))
	require.Equal(t, 0, f.coord.QueuedPrompts(f.parentID))

	f.coord.ClearQueue(f.childID)
	require.Equal(t, []string{f.childID}, f.child.cleared)
	require.Empty(t, f.main.cleared)
}

// An unrouted child session belongs to no executor in this process. It must
// not fall through to rootExecutor, which would then write the same
// transcript as the sub-run that produced it. This fixture's child session
// records no agent, so its route cannot be rebuilt either.
func TestUnroutedChildSessionIsNeverHandledByTheMainAgent(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)

	f.coord.Cancel(f.childID)
	f.coord.ClearQueue(f.childID)

	require.Empty(t, f.main.cancelled)
	require.Empty(t, f.main.cleared)
	require.False(t, f.coord.IsSessionBusy(f.childID))
	require.Equal(t, 0, f.coord.QueuedPrompts(f.childID))
	require.Nil(t, f.coord.QueuedPromptsList(f.childID))
	require.Nil(t, f.coord.BeginAccepted(t.Context(), f.childID))
}

// persistedChildSession creates the state a child session dispatched by an
// earlier process would leave behind: a session row naming the agent that
// produced it, and nothing at all in the in-memory route index.
func persistedChildSession(t *testing.T, coord *coordinator, agentID string) string {
	t.Helper()

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	childID := coord.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, err = coord.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "explore run")
	require.NoError(t, err)

	// Agent is a projection of ActiveAgent, so this is the only way to
	// record it — the same one the original dispatch used.
	require.NoError(t, coord.sessions.UpdateActiveAgent(t.Context(), childID,
		config.ActiveAgentState{Agent: agentID}))

	stored, err := coord.sessions.Get(t.Context(), childID)
	require.NoError(t, err)
	require.Equal(t, agentID, stored.Agent, "test premise: the session must name its agent")

	_, routed := coord.subagentRoutes.Get(childID)
	require.False(t, routed, "test premise: the route must not already be in memory")

	return childID
}

// Accepting a prompt for a child session that outlived the process which
// dispatched it must rebuild that session's route, not just fail to reserve.
// Cancel resolves through the memory-only index, so until the route is there
// every cancel is a silent no-op — which is exactly the window between
// accepting the prompt and the run reaching routeFor.
func TestBeginAcceptedRebuildsAPersistedChildRoute(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	childID := persistedChildSession(t, coord, config.AgentExplore)

	accept := coord.BeginAccepted(t.Context(), childID)
	require.NotNil(t, accept, "a persisted child session was dispatched with no accept reservation")

	route, routed := coord.subagentRoutes.Get(childID)
	require.True(t, routed, "the index Cancel resolves through was not rebuilt")
	require.Equal(t, config.AgentExplore, route.agentID)
	require.NotSame(t, coord.rootExecutor, route.executor,
		"the child session fell through to the main agent")

	// The cancel lands in the window this closes: after the prompt was
	// accepted, before the run registers itself in activeRequests.
	coord.Cancel(childID)

	executor, ok := route.executor.(*sessionAgent)
	require.True(t, ok)
	dispatchLock := executor.sessionMu(childID)
	dispatchLock.Lock()
	covered := executor.canceledBySeq(childID, accept.seq)
	dispatchLock.Unlock()
	require.True(t, covered, "a cancel arriving right after the accept was dropped")
}

// A child session whose route cannot be rebuilt has no executor to reserve
// on. Accepting reports that by returning nil; the run that follows is what
// reports why.
func TestBeginAcceptedOnAnUnresumableChildSessionReservesNothing(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	childID := persistedChildSession(t, coord, "an-agent-that-was-deleted")

	require.Nil(t, coord.BeginAccepted(t.Context(), childID))

	_, routed := coord.subagentRoutes.Get(childID)
	require.False(t, routed, "a route was cached for a session that cannot be resumed")
}

// Accepting a prompt for an ordinary session must stay on the main agent and
// must not consult the route index at all.
func TestBeginAcceptedOnANormalSessionStaysOnTheMainAgent(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)

	accept := f.coord.BeginAccepted(t.Context(), f.parentID)
	require.NotNil(t, accept)
	require.Equal(t, f.parentID, accept.SessionID())
}

// A compact triggered on a child session must reach the executor actually
// running it, the same as Cancel. rootExecutor never ran that session, so
// summarizing there would race whatever turn the sub-agent's own executor
// still has in flight on it.
func TestSummarizeExecutorForRoutesToTheSubAgentExecutor(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()

	executor, err := f.coord.summarizeExecutorFor(t.Context(), f.childID)
	require.NoError(t, err)
	require.Same(t, f.child, executor)
}

func TestSummarizeExecutorForOnANormalSessionStaysOnTheMainAgent(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()

	executor, err := f.coord.summarizeExecutorFor(t.Context(), f.parentID)
	require.NoError(t, err)
	require.Same(t, f.main, executor)
}

// A child session whose route cannot be rebuilt has no executor to
// summarize on. summarizeExecutorFor must report that rather than fall
// through to rootExecutor, which would then write the same transcript as
// whatever sub-run is still using that session.
func TestSummarizeExecutorForOnAnUnresumableChildSessionErrors(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	childID := persistedChildSession(t, coord, "an-agent-that-was-deleted")

	executor, err := coord.summarizeExecutorFor(t.Context(), childID)
	require.Error(t, err)
	require.Nil(t, executor)
}

// summarizeExecutorFor must rebuild a persisted child session's route the
// same way BeginAccepted does, not just fail to resolve one: a session
// dispatched by an earlier process has nothing in the in-memory index yet.
func TestSummarizeExecutorForRebuildsAPersistedChildRoute(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	childID := persistedChildSession(t, coord, config.AgentExplore)

	executor, err := coord.summarizeExecutorFor(t.Context(), childID)
	require.NoError(t, err)
	require.NotSame(t, coord.rootExecutor, executor,
		"the child session fell through to the main agent")

	route, routed := coord.subagentRoutes.Get(childID)
	require.True(t, routed, "the route was resolved but never registered")
	require.Equal(t, config.AgentExplore, route.agentID)
}

// routeFor must rebuild not just the in-memory route but the permission
// chain that goes with it: a child session resumed after a restart has to
// keep inheriting its parent's attendedness, the same as one dispatched in
// this same process would, not start out judged as its own root.
func TestRouteForRebuildsThePermissionChain(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	coord.permissions = permission.NewPermissionService(t.TempDir(), permission.ModeManual, nil)
	childID := persistedChildSession(t, coord, config.AgentExplore)

	child, err := coord.sessions.Get(t.Context(), childID)
	require.NoError(t, err)
	coord.permissions.SetSessionUnattended(child.ParentSessionID, true)

	require.False(t, coord.permissions.SessionUnattended(childID),
		"test premise: the permission chain must not exist before routeFor rebuilds it")

	_, routed, err := coord.routeFor(t.Context(), childID)
	require.NoError(t, err)
	require.True(t, routed)

	assert.True(t, coord.permissions.SessionUnattended(childID),
		"a resumed child session must still defer to its parent's attendedness")
}

// Quitting has to stop sub-agents too, and each executor should be told once
// however many of its sessions are routed to it.
func TestCancelAllReachesEveryExecutorExactlyOnce(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()

	second := f.coord.sessions.CreateAgentToolSessionID("msg-1", "call-2")
	f.coord.registerSubagentRoute(second, "explore", f.child)

	f.coord.CancelAll()

	require.Equal(t, 1, f.main.cancelAll)
	require.Equal(t, 1, f.child.cancelAll,
		"one executor serving two child sessions was cancelled twice")
}

func TestIsBusyIncludesSubAgents(t *testing.T) {
	t.Parallel()
	f := newRoutingFixture(t)
	f.register()

	require.False(t, f.coord.IsBusy())

	f.child.busy = true
	require.True(t, f.coord.IsBusy(), "a running sub-agent left the coordinator reading as idle")
}

// A turn on a child session must run as that sub-agent. The default path
// resolves an unknown session to coder, which would continue an explore
// transcript with coder's model and full tool set.
func TestTurnOnAChildSessionRunsAsTheSubAgent(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	childID := persistedChildSession(t, coord, config.AgentExplore)

	target, err := coord.turnExecutorFor(t.Context(), childID)
	require.NoError(t, err)

	require.True(t, target.child)
	require.Equal(t, config.AgentExplore, target.resolved.ID)
	require.NotSame(t, coord.rootExecutor, target.executor,
		"the child session's turn landed on the main agent")

	route, routed := coord.subagentRoutes.Get(childID)
	require.True(t, routed)
	require.True(t, route.executor == target.executor,
		"the turn ran on a different executor than the one cancellation addresses")
}

// A /btw side question asked inside a child session must be answered by
// that sub-agent's own model, system prompt and delegation depth, not the
// top-level agent's at depth zero. AskSideQuestion resolves its executor
// through the same route a real turn would use; it must resolve identity
// the same way too, or the executor it just picked runs with someone
// else's identity.
//
// The child runs as General rather than Explore: General inherits the
// coder's full tool set, so it keeps the agent (delegation) tool as long
// as the turn is within its delegation budget. Explore's own allowed-tool
// scope excludes that tool at every depth, so a depth-zero resolution and
// a depth-one resolution of Explore end up with the same tool list —
// resolving Explore would let this test pass even against the depth-zero
// bug this guards against. General's budget-gated tool makes the two
// depths observably different, which is the whole point of the test.
func TestAskSideQuestionOnAChildSessionUsesTheSubAgentIdentity(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	// Pinned explicitly rather than relying on the default budget, so
	// this test's premise holds regardless of what that default is.
	coord.cfg.Config().Options.SubagentDepth = ptrTo(1)
	childID := persistedChildSession(t, coord, config.AgentGeneral)

	// Route the child session to a mock executor so the assertion is
	// about which identity SideQuestion receives, not about a live
	// model call.
	mockChild := newMockSessionAgent(t, config.AgentGeneral, nil)
	var got resolvedAgent
	mockChild.EXPECT().
		SideQuestion(gomock.Any(), childID, "what now?", message.PromptContext("child context"), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, _ message.PromptContext, resolved resolvedAgent, _ fantasy.ProviderOptions) (string, error) {
			got = resolved
			return "the answer", nil
		})
	coord.registerSubagentRoute(childID, config.AgentGeneral, mockChild)

	want, err := coord.resolveSubagent(t.Context(), config.AgentGeneral, childID)
	require.NoError(t, err)
	require.Equal(t, 1, coord.dispatchDepth(t.Context(), childID),
		"test premise: a direct child sits at delegation depth 1")
	require.NotContains(t, toolNames(want), toolnames.Agent,
		"test premise: depth 1 already meets the default subagent_max_depth of 1, so the correct resolution must not carry the agent tool")

	answer, err := coord.AskSideQuestion(t.Context(), childID, "what now?", "child context")
	require.NoError(t, err)
	require.Equal(t, "the answer", answer.Answer.Working)

	require.Equal(t, config.AgentGeneral, got.ID, "the side question ran as the wrong agent")
	require.NotEqual(t, config.AgentCoder, got.ID,
		"the side question fell back to the top-level agent instead of the child's own")
	require.Equal(t, want.SystemPrompt, got.SystemPrompt,
		"the child session's own system prompt must be used")
	require.Equal(t, want.Model.ModelCfg, got.Model.ModelCfg,
		"the child session's own model must be used")
	require.NotContains(t, toolNames(got), toolnames.Agent,
		"resolving at delegation depth zero regranted the agent tool a direct child had already spent its budget on")
	require.Equal(t, len(want.FormalTools), len(got.FormalTools),
		"the child session's own delegation-depth tool budget must be used")
}

func TestResolveSubagentInheritsParentsCurrentModel(t *testing.T) {
	t.Parallel()
	coord := newModelPrefTestCoordinator(t, nil)
	coord.cfg.Config().Agents["inherits"] = config.Agent{
		ID:           "inherits",
		Mode:         config.AgentModeSubagent,
		Model:        config.ModelSelection{Inherited: true},
		AllowedTools: &config.AllowedToolSet{Kind: config.ToolSetScope},
		AllowedMCP:   &config.AllowedMCPSet{Kind: config.ToolSetScope},
	}
	coord.reconcileSubagents()

	childID := persistedChildSession(t, coord, "inherits")
	child, err := coord.sessions.Get(t.Context(), childID)
	require.NoError(t, err)

	resolved, err := coord.resolveSubagent(t.Context(), "inherits", childID)
	require.NoError(t, err)
	require.Equal(t, "small-model", resolved.Model.ModelCfg.Model,
		"before the parent ever switches models, the child follows the coder's own slot (chore)")

	_, err = coord.EditActiveAgent(t.Context(), child.ParentSessionID, switchModelEdit("large-model"))
	require.NoError(t, err)

	resolved, err = coord.resolveSubagent(t.Context(), "inherits", childID)
	require.NoError(t, err)
	require.Equal(t, "large-model", resolved.Model.ModelCfg.Model,
		"resuming the child must follow the parent's current model, not one frozen at dispatch time")
}

// A cached route must not freeze the identity the session was first resolved
// with. Replacing a registry entry on a config change is the only way a
// revoked tool stops being reachable, so a turn reusing a frozen resolution
// would keep serving it until the process restarts.
func TestTurnOnAChildSessionResolvesAgainstCurrentConfig(t *testing.T) {
	t.Parallel()

	t.Run("a narrowed tool set takes effect on the next turn", func(t *testing.T) {
		t.Parallel()
		coord := newGateTestCoordinator(t, false)
		childID := persistedChildSession(t, coord, config.AgentExplore)

		before, err := coord.turnExecutorFor(t.Context(), childID)
		require.NoError(t, err)
		require.NotEmpty(t, before.resolved.FormalTools, "test premise: explore starts with tools")

		cfg := coord.cfg.Config()
		narrowed := cfg.Agents[config.AgentExplore]
		narrowed.AllowedTools = &config.AllowedToolSet{Kind: config.ToolSetScope}
		cfg.Agents[config.AgentExplore] = narrowed
		coord.reconcileSubagents()

		after, err := coord.turnExecutorFor(t.Context(), childID)
		require.NoError(t, err)
		require.Less(t, len(after.resolved.FormalTools), len(before.resolved.FormalTools),
			"the turn kept the tool set its route was first resolved with")
	})

	t.Run("an agent dropped from config fails the turn", func(t *testing.T) {
		t.Parallel()
		coord := newGateTestCoordinator(t, false)
		childID := persistedChildSession(t, coord, config.AgentExplore)

		_, err := coord.turnExecutorFor(t.Context(), childID)
		require.NoError(t, err)

		delete(coord.cfg.Config().Agents, config.AgentExplore)
		coord.reconcileSubagents()

		_, err = coord.turnExecutorFor(t.Context(), childID)
		require.ErrorIs(t, err, ErrSubSessionNotResumable,
			"a cached route kept answering for an agent that left the config")
	})
}

// A deleted session must not leave its route behind: the entry pins an
// executor for a transcript that no longer exists, and nothing else ever
// removes it, so a long-lived process accumulates them.
func TestDeletingASessionForgetsItsRoute(t *testing.T) {
	f := newRoutingFixture(t)
	f.register()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go f.coord.forgetDeletedSessions(ctx, f.coord.sessions.Subscribe(ctx))

	_, routed := f.coord.subagentRoutes.Get(f.childID)
	require.True(t, routed, "precondition: the route is registered")

	require.NoError(t, f.coord.sessions.Delete(t.Context(), f.childID))

	require.Eventually(t, func() bool {
		_, routed := f.coord.subagentRoutes.Get(f.childID)
		return !routed
	}, 2*time.Second, 5*time.Millisecond,
		"a deleted child session kept its route")
}

// A child session this process never dispatched cannot be resumed: there is
// no executor for it and no identity to run it as. Falling back to a default
// agent would answer as the wrong agent on someone else's transcript.
func TestTurnOnAnUnresumableChildSessionFails(t *testing.T) {
	t.Parallel()

	t.Run("session records no agent", func(t *testing.T) {
		t.Parallel()
		f := newRoutingFixture(t)

		_, err := f.coord.turnExecutorFor(t.Context(), f.childID)
		require.ErrorIs(t, err, ErrSubSessionNotResumable)
	})

	t.Run("agent is no longer configured", func(t *testing.T) {
		t.Parallel()
		f := newRoutingFixture(t)

		sess, err := f.coord.sessions.Get(t.Context(), f.childID)
		require.NoError(t, err)
		sess.Agent = "an-agent-that-was-deleted"
		_, err = f.coord.sessions.Save(t.Context(), sess)
		require.NoError(t, err)

		_, err = f.coord.turnExecutorFor(t.Context(), f.childID)
		require.ErrorIs(t, err, ErrSubSessionNotResumable)
	})
}

// Dispatching a sub-agent is what makes its session addressable afterwards.
func TestRunSubAgentRegistersItsRoute(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	coord.rootExecutor = newMockSessionAgent(t, "coder", nil)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	child, resolved := newMockAgent(t, providerID, 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("done"), nil
	})
	resolved.ID = "explore"

	coord.runSubAgent(t.Context(), subAgentParams{
		Agent:          child,
		Resolved:       resolved,
		SessionID:      parent.ID,
		AgentMessageID: "msg-1",
		ToolCallID:     "call-1",
		Prompt:         "do something",
		SessionTitle:   "explore run",
	})

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	coord.Cancel(childID)
	require.Equal(t, []string{childID}, child.cancelled,
		"the dispatched sub-agent's session was not addressable after the run")
}

// A route that only lives in memory dies with the process. Recording the
// sub-agent on the session row is what lets a later process resume it.
func TestRunSubAgentRecordsItsAgentOnTheSession(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	coord.rootExecutor = newMockSessionAgent(t, "coder", nil)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	child, resolved := newMockAgent(t, providerID, 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("done"), nil
	})
	resolved.ID = "explore"
	resolved.Host = config.ActiveAgent{Agent: config.Agent{ID: "explore"}}

	coord.runSubAgent(t.Context(), subAgentParams{
		Agent:          child,
		Resolved:       resolved,
		SessionID:      parent.ID,
		AgentMessageID: "msg-1",
		ToolCallID:     "call-1",
		Prompt:         "do something",
		SessionTitle:   "explore run",
	})

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	stored, err := env.sessions.Get(t.Context(), childID)
	require.NoError(t, err)
	require.Equal(t, "explore", stored.Agent,
		"the child session does not say which agent produced it, so it cannot be resumed")
}

// A child session's row holds only the picks made in that child. Copying
// the dispatcher's table onto it would freeze a snapshot that outranks
// whatever the dispatcher picks afterwards.
func TestRunSubAgentDoesNotFreezeTheDispatchersPicks(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	coord.rootExecutor = newMockSessionAgent(t, "coder", nil)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	child, resolved := newMockAgent(t, providerID, 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("done"), nil
	})
	resolved.ID = "explore"
	resolved.Host = config.ActiveAgent{
		Agent:        config.Agent{ID: "explore"},
		SessionModel: config.ModelSelection{Provider: providerID, Model: "dispatcher-pick"},
		AgentPicks: map[string]config.ModelSelection{
			"explore": {Provider: providerID, Model: "tree-pick"},
		},
	}

	coord.runSubAgent(t.Context(), subAgentParams{
		Agent:          child,
		Resolved:       resolved,
		SessionID:      parent.ID,
		AgentMessageID: "msg-1",
		ToolCallID:     "call-1",
		Prompt:         "do something",
		SessionTitle:   "explore run",
	})

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	stored, err := env.sessions.Get(t.Context(), childID)
	require.NoError(t, err)
	require.Equal(t, "explore", stored.Agent, "test premise: the child still records its agent")
	require.True(t, stored.ActiveAgent.SessionModel.IsZero(),
		"the dispatcher's own model was copied onto the child's row and will outrank its later picks")
	require.Empty(t, stored.ActiveAgent.AgentPicks,
		"the tree's pick table was copied onto the child's row and will outrank its later picks")
	require.Nil(t, stored.ActiveAgent.Think,
		"the dispatcher's thinking flag was frozen onto the child's row")
}

type sessionReadCounter struct {
	session.Service
	reads map[string]int
}

func (s sessionReadCounter) Get(ctx context.Context, id string) (session.Session, error) {
	s.reads[id]++
	return s.Service.Get(ctx, id)
}

func TestCostWindowReusesClosingSnapshot(t *testing.T) {
	t.Parallel()
	c := newModelPrefTestCoordinator(t, nil)
	parent, child := exploreChild(t, c)
	reads := make(map[string]int)
	c.sessions = sessionReadCounter{c.sessions, reads}
	for _, id := range []string{parent, child} {
		finish := c.trackCost(t.Context(), id, "")
		require.NoError(t, c.sessions.AddCost(t.Context(), id, 0.25))
		finish()
		require.Equal(t, 2, reads[id])
	}
}

func (c *coordinator) addCostToAncestors(ctx context.Context, sessionID string, delta float64) error {
	sess, err := c.sessions.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	return c.rollUpCost(ctx, sess.ParentSessionID, delta)
}

// Cost has to climb the whole chain, one level at a time. Stats count only
// top-level sessions, so a grandchild's turn that stops at its parent is a
// turn nobody is billed for.
func TestCostRollsUpEveryAncestor(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	root, err := env.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, err = env.sessions.CreateTaskSession(t.Context(), childID, root.ID, "child")
	require.NoError(t, err)

	grandchildID := env.sessions.CreateAgentToolSessionID("msg-2", "call-2")
	_, err = env.sessions.CreateTaskSession(t.Context(), grandchildID, childID, "grandchild")
	require.NoError(t, err)

	require.NoError(t, coord.addCostToAncestors(t.Context(), grandchildID, 0.25))

	child, err := env.sessions.Get(t.Context(), childID)
	require.NoError(t, err)
	require.InDelta(t, 0.25, child.Cost, 1e-9)

	updatedRoot, err := env.sessions.Get(t.Context(), root.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.25, updatedRoot.Cost, 1e-9, "the cost stopped short of the top-level session")

	grandchild, err := env.sessions.Get(t.Context(), grandchildID)
	require.NoError(t, err)
	require.InDelta(t, 0, grandchild.Cost, 1e-9, "the originating session was billed twice")
}

// A top-level session has nobody to roll up to; walking must simply stop.
func TestCostRollUpStopsAtATopLevelSession(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	root, err := env.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)

	require.NoError(t, coord.addCostToAncestors(t.Context(), root.ID, 0.5))

	updated, err := env.sessions.Get(t.Context(), root.ID)
	require.NoError(t, err)
	require.InDelta(t, 0, updated.Cost, 1e-9)
}

// Sibling sub-sessions under one parent finish at the same time, and a
// nested chain adds a second writer per level. Each level is added
// independently, so no roll-up may swallow another's amount.
func TestConcurrentSiblingRollUpsKeepEveryCost(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	root, err := env.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)

	const siblings = 8
	var wg sync.WaitGroup
	for i := range siblings {
		childID := env.sessions.CreateAgentToolSessionID("msg-1", fmt.Sprintf("call-%d", i))
		_, err := env.sessions.CreateTaskSession(t.Context(), childID, root.ID, "child")
		require.NoError(t, err)

		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, coord.addCostToAncestors(t.Context(), childID, 0.01))
		}()
	}
	wg.Wait()

	updated, err := env.sessions.Get(t.Context(), root.ID)
	require.NoError(t, err)
	require.InDelta(t, siblings*0.01, updated.Cost, 1e-9,
		"concurrent sibling roll-ups overwrote each other on the shared parent")
}

// updateParentSessionCost is the one-level roll-up every finishing sub-run
// performs, and it lands on the same shared parent as its siblings.
func TestConcurrentParentCostUpdatesKeepEveryCost(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	const siblings = 8
	childIDs := make([]string, 0, siblings)
	for i := range siblings {
		childID := env.sessions.CreateAgentToolSessionID("msg-1", fmt.Sprintf("call-%d", i))
		child, err := env.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "child")
		require.NoError(t, err)
		require.NoError(t, coord.beginCostWindow(t.Context(), child.ID))
		child.Cost = 0.01
		_, err = env.sessions.Save(t.Context(), child)
		require.NoError(t, err)
		childIDs = append(childIDs, child.ID)
	}

	var wg sync.WaitGroup
	for _, childID := range childIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, coord.updateParentSessionCost(t.Context(), childID, parent.ID))
		}()
	}
	wg.Wait()

	updated, err := env.sessions.Get(t.Context(), parent.ID)
	require.NoError(t, err)
	require.InDelta(t, siblings*0.01, updated.Cost, 1e-9,
		"concurrent sub-run roll-ups overwrote each other on the shared parent")
}

// A grandchild session lives at dispatch depth 2. With
// subagent_max_depth = 2, depths 0 and 1 may delegate but depth 2 may
// not — so the grandchild must not receive the agent tool. This is the
// discriminating budget: the old code hard-coded depth 1, which is
// under the limit and therefore wrongly granted delegation.
func TestResumedGrandchildRespectsDepthBudget(t *testing.T) {
	t.Parallel()
	coord := newGateTestCoordinator(t, false)
	coord.cfg.Config().Options.SubagentDepth = ptrTo(2)

	agentToolNames := func(sessionID string) []string {
		target, err := coord.turnExecutorFor(t.Context(), sessionID)
		require.NoError(t, err)
		var names []string
		for _, tool := range target.resolved.FormalTools {
			names = append(names, tool.Info().Name)
		}
		return names
	}

	newChild := func(parentID, msgID, callID string) string {
		id := coord.sessions.CreateAgentToolSessionID(msgID, callID)
		_, err := coord.sessions.CreateTaskSession(t.Context(), id, parentID, "run")
		require.NoError(t, err)
		require.NoError(t, coord.sessions.UpdateActiveAgent(t.Context(), id,
			config.ActiveAgentState{Agent: config.AgentGeneral}))
		return id
	}

	root, err := coord.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)
	childID := newChild(root.ID, "msg-1", "call-1")
	grandchildID := newChild(childID, "msg-2", "call-2")

	require.Contains(t, agentToolNames(childID), toolnames.Agent,
		"test premise: at depth 1 the budget still permits delegation")

	require.NotContains(t, agentToolNames(grandchildID), toolnames.Agent,
		"a grandchild at depth 2 regained the agent tool despite subagent_max_depth=2")
}

// rollingUpCost wraps a turn so cost accrued during it reaches the
// session's parent. This pins the happy path: the turn adds cost to
// its own session, and that delta must land one level up.
func TestRollingUpCostAddsTheTurnsDeltaToTheParent(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, err = env.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "child")
	require.NoError(t, err)

	turn := coord.rollingUpCost(t.Context(), childID, func() (*fantasy.AgentResult, error) {
		require.NoError(t, env.sessions.AddCost(t.Context(), childID, 0.75))
		return agentResultWithText("done"), nil
	})

	result, err := turn()
	require.NoError(t, err)
	require.Equal(t, "done", result.Response.Content.Text())

	updatedParent, err := env.sessions.Get(t.Context(), parent.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.75, updatedParent.Cost, 1e-9, "the turn's cost never reached the parent")
}

// A turn that adds no cost must not touch the parent at all.
func TestRollingUpCostSkipsAncestorsWhenNoCostAccrued(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, err = env.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "child")
	require.NoError(t, err)

	turn := coord.rollingUpCost(t.Context(), childID, func() (*fantasy.AgentResult, error) {
		return agentResultWithText("done"), nil
	})
	_, err = turn()
	require.NoError(t, err)

	updatedParent, err := env.sessions.Get(t.Context(), parent.ID)
	require.NoError(t, err)
	require.Zero(t, updatedParent.Cost)
}

// A session that cannot be read (e.g. it was deleted concurrently)
// must not abort the turn: rollingUpCost logs a warning and still
// returns whatever the turn produced.
func TestRollingUpCostToleratesAnUnreadableSession(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	var ran bool
	turn := coord.rollingUpCost(t.Context(), "session-that-does-not-exist", func() (*fantasy.AgentResult, error) {
		ran = true
		return agentResultWithText("done"), nil
	})

	result, err := turn()
	require.NoError(t, err)
	require.True(t, ran, "the turn must still run even though its session cannot be read")
	require.Equal(t, "done", result.Response.Content.Text())
}

// The turn's own error and result must still surface even when its
// session cannot be re-read afterward to compute the cost delta.
func TestRollingUpCostPropagatesTheTurnsError(t *testing.T) {
	t.Parallel()

	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, err = env.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "child")
	require.NoError(t, err)

	wantErr := errors.New("turn failed")
	turn := coord.rollingUpCost(t.Context(), childID, func() (*fantasy.AgentResult, error) {
		return nil, wantErr
	})

	result, err := turn()
	require.ErrorIs(t, err, wantErr)
	require.Nil(t, result)
}
