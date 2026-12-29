package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func testBackgroundInfo(id, parent string) backgroundAgentInfo {
	return backgroundAgentInfo{
		ID:              id,
		ParentSessionID: parent,
		ChildSessionID:  "child-" + id,
		StartedAt:       time.Now(),
	}
}

// cancelSpy is a cancel func that records whether it was called.
type cancelSpy struct{ called bool }

func (s *cancelSpy) cancel() { s.called = true }

func TestBackgroundAgentsStartRejectsDuplicates(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	require.NoError(t, r.start(testBackgroundInfo("a", "p"), func() {}))
	require.ErrorContains(t, r.start(testBackgroundInfo("a", "p"), func() {}), "already launched")
}

func TestBackgroundAgentsAbandonFreesAFailedLaunch(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	require.NoError(t, r.start(testBackgroundInfo("a", "p"), func() {}))
	r.abandon("a")

	_, ok := r.get("p", "a")
	require.False(t, ok)
	require.NoError(t, r.start(testBackgroundInfo("a", "p"), func() {}), "the id is free to launch again")
}

func TestBackgroundAgentsGetHidesAnotherSessionsAgent(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	require.NoError(t, r.start(testBackgroundInfo("a", "p1"), func() {}))

	info, ok := r.get("p1", "a")
	require.True(t, ok)
	require.Equal(t, tools.BackgroundAgentRunning, info.Status)

	_, ok = r.get("p2", "a")
	require.False(t, ok, "a session cannot see an agent it did not launch")
}

func TestBackgroundAgentsListIsOldestFirst(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	now := time.Now()
	for _, tc := range []struct {
		id string
		at time.Time
	}{
		{"late", now.Add(2 * time.Second)},
		{"b-tie", now},
		{"a-tie", now},
	} {
		info := testBackgroundInfo(tc.id, "p")
		info.StartedAt = tc.at
		require.NoError(t, r.start(info, func() {}))
	}
	require.NoError(t, r.start(testBackgroundInfo("elsewhere", "other"), func() {}))

	var ids []string
	for _, info := range r.list("p") {
		ids = append(ids, info.ID)
	}
	require.Equal(t, []string{"a-tie", "b-tie", "late"}, ids)
}

func TestBackgroundAgentsRunningExcludesFinishedAgents(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	require.NoError(t, r.start(testBackgroundInfo("a", "p"), func() {}))
	require.NoError(t, r.start(testBackgroundInfo("b", "p"), func() {}))
	require.True(t, r.finish("a", tools.BackgroundAgentFailed))

	running := r.running("p")
	require.Len(t, running, 1)
	require.Equal(t, "b", running[0].ID)
}

func TestBackgroundAgentsHasRunning(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	for _, info := range []backgroundAgentInfo{
		{ID: "a", ParentSessionID: "p", AgentType: config.AgentExplore},
		{ID: "b", ParentSessionID: "p", AgentType: config.AgentGeneral},
		{ID: "c", ParentSessionID: "other", AgentType: config.AgentExplore},
	} {
		require.NoError(t, r.start(info, func() {}))
	}
	allowed := scopeOf(config.AgentExplore)
	require.True(t, r.hasRunning("p", allowed))
	require.True(t, r.finish("a", tools.BackgroundAgentCompleted))
	require.False(t, r.hasRunning("p", allowed))
	require.True(t, r.hasRunning("p", nil))
}

func TestBackgroundAgentsStop(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	spy := &cancelSpy{}
	require.NoError(t, r.start(testBackgroundInfo("a", "p"), spy.cancel))

	require.Equal(t, stopUnknown, r.stop("p", "missing"))
	require.Equal(t, stopUnknown, r.stop("other", "a"), "another session cannot stop it")
	require.False(t, spy.called)

	require.Equal(t, stopRequested, r.stop("p", "a"))
	require.True(t, spy.called)

	info, _ := r.get("p", "a")
	require.Equal(t, tools.BackgroundAgentRunning, info.Status,
		"stop only asks; the agent records its own ending")

	require.True(t, r.finish("a", tools.BackgroundAgentStopped))
	require.Equal(t, stopNotRunning, r.stop("p", "a"))
}

func TestBackgroundAgentsFinishRecordsTheTimeAndReportsAMissingAgent(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	require.NoError(t, r.start(testBackgroundInfo("a", "p"), func() {}))
	require.True(t, r.finish("a", tools.BackgroundAgentCompleted))

	info, _ := r.get("p", "a")
	require.Equal(t, tools.BackgroundAgentCompleted, info.Status)
	require.False(t, info.FinishedAt.IsZero())

	require.False(t, r.finish("missing", tools.BackgroundAgentCompleted))
}

func TestBackgroundAgentsSessionDeleted(t *testing.T) {
	t.Parallel()

	t.Run("a deleted parent drops its agents and stops the running ones", func(t *testing.T) {
		t.Parallel()

		r := newBackgroundAgents()
		running, done := &cancelSpy{}, &cancelSpy{}
		require.NoError(t, r.start(testBackgroundInfo("running", "p"), running.cancel))
		require.NoError(t, r.start(testBackgroundInfo("done", "p"), done.cancel))
		require.True(t, r.finish("done", tools.BackgroundAgentCompleted))
		require.NoError(t, r.start(testBackgroundInfo("kept", "other"), func() {}))

		r.sessionDeleted("p")

		require.True(t, running.called)
		require.False(t, done.called, "a finished agent has nothing left to stop")
		require.Empty(t, r.list("p"))
		require.Len(t, r.list("other"), 1)
		require.False(t, r.finish("running", tools.BackgroundAgentStopped),
			"nobody is left to be told once the parent is gone")
	})

	t.Run("a deleted child stops its agent but keeps the entry", func(t *testing.T) {
		t.Parallel()

		r := newBackgroundAgents()
		spy := &cancelSpy{}
		require.NoError(t, r.start(testBackgroundInfo("a", "p"), spy.cancel))

		r.sessionDeleted("child-a")

		require.True(t, spy.called)
		info, ok := r.get("p", "a")
		require.True(t, ok, "the parent is still there to be told")
		require.Equal(t, tools.BackgroundAgentRunning, info.Status)
	})
}

func TestBackgroundAgentsShutdownStopsEverythingAndRefusesNewLaunches(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	a, b := &cancelSpy{}, &cancelSpy{}
	require.NoError(t, r.start(testBackgroundInfo("a", "p1"), a.cancel))
	require.NoError(t, r.start(testBackgroundInfo("b", "p2"), b.cancel))

	r.shutdown()

	require.True(t, a.called)
	require.True(t, b.called)
	require.ErrorIs(t, r.start(testBackgroundInfo("c", "p1"), func() {}), errBackgroundAgentsClosed)
	require.False(t, r.finish("a", tools.BackgroundAgentStopped),
		"an agent unwinding during shutdown has no one to wake")
	info, _ := r.get("p1", "a")
	require.Equal(t, tools.BackgroundAgentStopped, info.Status, "the status is still recorded")
}

func TestNilBackgroundAgentsIsSafeForTheCallsTheCoordinatorAlwaysMakes(t *testing.T) {
	t.Parallel()

	var r *backgroundAgents
	require.Empty(t, r.running("p"))
	require.NotPanics(t, func() {
		r.shutdown()
		r.sessionDeleted("p")
	})
}

func TestClassifyBackgroundOutcome(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name    string
		ctx     context.Context
		outcome subAgentOutcome
		want    tools.BackgroundAgentStatus
	}{
		{"an answer completes", t.Context(), subAgentOutcome{Text: "done"}, tools.BackgroundAgentCompleted},
		{"an answer wins over a stop that landed with it", canceled, subAgentOutcome{Text: "done"}, tools.BackgroundAgentCompleted},
		{"a stopped context stops", canceled, subAgentOutcome{Failure: "x", Err: errors.New("boom")}, tools.BackgroundAgentStopped},
		{"a cancelled run stops even when the context was untouched", t.Context(), subAgentOutcome{Failure: "x", Err: fmt.Errorf("wrapped: %w", context.Canceled)}, tools.BackgroundAgentStopped},
		{"any other failure fails", t.Context(), subAgentOutcome{Failure: "x", Err: errors.New("boom")}, tools.BackgroundAgentFailed},
		{"a failure without an error fails", t.Context(), subAgentOutcome{Failure: "no output"}, tools.BackgroundAgentFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, classifyBackgroundOutcome(tc.ctx, tc.outcome))
		})
	}
}

// newBackgroundTestCoordinator builds an interactive coordinator that
// offers background agents.
func newBackgroundTestCoordinator(t *testing.T) *coordinator {
	t.Helper()

	coord := newHermeticTestCoordinator(t, true, false)
	coord.cfg.Overrides().MaxConcurrentSubagents = config.DefaultMaxConcurrentSubagents
	coord.background = newBackgroundAgents()
	coord.subSessions = newSubSessionTree()
	coord.notices = newNoticeInbox()
	t.Cleanup(func() {
		coord.background.shutdown()
		require.Eventually(t, func() bool {
			coord.subagentMu.Lock()
			defer coord.subagentMu.Unlock()
			return len(coord.activeChildren) == 0 && !anyBackgroundAgentRunning(coord.background)
		}, 5*time.Second, 10*time.Millisecond, "background agents must unwind before the test ends")
	})
	return coord
}

func anyBackgroundAgentRunning(r *backgroundAgents) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.byID {
		if e.info.Status == tools.BackgroundAgentRunning {
			return true
		}
	}
	return false
}

// backgroundLaunch is one launched agent under test.
type backgroundLaunch struct {
	parentID string
	agentID  string
	response fantasy.ToolResponse
}

func launchTestAgent(
	t *testing.T,
	coord *coordinator,
	callID string,
	run func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error),
) backgroundLaunch {
	t.Helper()

	parent, err := coord.sessions.Create(t.Context(), "Parent "+callID)
	require.NoError(t, err)
	return launchTestAgentFrom(t, coord, parent.ID, callID, run)
}

func launchTestAgentFrom(
	t *testing.T,
	coord *coordinator,
	parentID, callID string,
	run func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error),
) backgroundLaunch {
	t.Helper()

	agent, resolved := newMockAgent(t, "mock", 4096, run)
	params := subAgentParams{
		Agent:          agent,
		Resolved:       resolved,
		SessionID:      parentID,
		AgentMessageID: "msg-" + callID,
		ToolCallID:     callID,
		Prompt:         "look into it",
		SessionTitle:   "Look into it",
	}
	resp := coord.launchBackgroundAgent(t.Context(), params, config.AgentExplore, "Look into it").Response()
	return backgroundLaunch{
		parentID: parentID,
		agentID:  tools.AgentID(coord.sessions, params.AgentMessageID, callID),
		response: resp,
	}
}

func (l backgroundLaunch) status(t *testing.T, coord *coordinator) tools.BackgroundAgentStatus {
	t.Helper()
	info, ok := coord.background.get(l.parentID, l.agentID)
	require.True(t, ok)
	return info.Status
}

func (l backgroundLaunch) awaitNotice(t *testing.T, coord *coordinator) tools.BackgroundAgentNotice {
	t.Helper()

	require.Eventually(t, func() bool { return coord.notices.Has(l.parentID) },
		5*time.Second, 10*time.Millisecond, "the finished agent must tell its parent")
	notices := tools.ParseBackgroundAgentNotices(joinNotices(coord.notices.Take(l.parentID)))
	require.Len(t, notices, 1)
	return notices[0]
}

func joinNotices(notices []string) string {
	return strings.Join(notices, "\n")
}

func TestLaunchBackgroundAgentReturnsAtOnceAndNotifiesOnCompletion(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	started := make(chan struct{})
	release := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-release
		return agentResultWithText("the findings"), nil
	})

	require.False(t, launch.response.IsError)
	require.Contains(t, launch.response.Content, "Async agent launched successfully")
	require.Contains(t, launch.response.Content, launch.agentID)
	require.Contains(t, launch.response.Content, "You know nothing about its results",
		"the receipt must say the model has nothing yet")
	meta := tools.ParseAgentResponseMetadata(launch.response.Metadata)
	require.Equal(t, tools.AgentResponseMetadata{Background: true, AgentID: launch.agentID}, meta)

	<-started
	require.Equal(t, tools.BackgroundAgentRunning, launch.status(t, coord))
	require.False(t, coord.notices.Has(launch.parentID), "nothing to report while it runs")

	close(release)
	notice := launch.awaitNotice(t, coord)

	require.Equal(t, launch.agentID, notice.AgentID)
	require.Equal(t, tools.BackgroundAgentCompleted, notice.Status)
	require.Contains(t, notice.Summary, "Look into it")
	require.Contains(t, notice.Result, "the findings")
	require.Contains(t, notice.Result, "agent="+config.AgentExplore, "the result carries the report banner")
	require.Equal(t, tools.BackgroundAgentCompleted, launch.status(t, coord))
}

func TestLaunchBackgroundAgentSurvivesTheLaunchingCallEnding(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	release := make(chan struct{})
	callCtx, endCall := context.WithCancel(t.Context())

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	agent, resolved := newMockAgent(t, "mock", 4096, func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		<-release
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return agentResultWithText("still alive"), nil
	})
	params := subAgentParams{
		Agent: agent, Resolved: resolved, SessionID: parent.ID,
		AgentMessageID: "msg-1", ToolCallID: "call-1", Prompt: "p", SessionTitle: "t",
	}
	resp := coord.launchBackgroundAgent(callCtx, params, config.AgentExplore, "Survive").Response()
	require.False(t, resp.IsError)
	launch := backgroundLaunch{parentID: parent.ID, agentID: tools.AgentID(coord.sessions, "msg-1", "call-1")}

	endCall()
	close(release)

	notice := launch.awaitNotice(t, coord)
	require.Equal(t, tools.BackgroundAgentCompleted, notice.Status,
		"ending the parent's turn or tool call must not take the agent with it")
}

// A cancel that lands after the agent is running must not turn the receipt
// into a cancellation: the agent exists, and its notice will name an ID the
// model has to have been given.
func TestLaunchBackgroundAgentReceiptSurvivesTheCallBeingCancelled(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	agent, resolved := newMockAgent(t, "mock", 4096, func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	params := subAgentParams{
		Agent: agent, Resolved: resolved, SessionID: parent.ID,
		AgentMessageID: "msg-1", ToolCallID: "call-1", Prompt: "p", SessionTitle: "t",
	}
	callCtx, endCall := context.WithCancel(t.Context())
	result := coord.launchBackgroundAgent(callCtx, params, config.AgentExplore, "Survive")
	agentID := tools.AgentID(coord.sessions, "msg-1", "call-1")

	endCall()
	resp, err := result.Deliver(callCtx)

	require.NoError(t, err, "the launch happened, so the call must not be recorded as canceled")
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, agentID)
	info, ok := coord.background.get(parent.ID, agentID)
	require.True(t, ok)
	require.Equal(t, tools.BackgroundAgentRunning, info.Status)
}

func TestLaunchBackgroundAgentStopReportsStopped(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 1}))
	unwind := make(chan struct{})
	finish := sync.OnceFunc(func() { close(unwind) })
	defer finish()
	started := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-ctx.Done()
		<-unwind
		return nil, ctx.Err()
	})
	<-started

	require.Equal(t, stopRequested, coord.background.stop(launch.parentID, launch.agentID))
	_, err := coord.reserveSubagent(launch.parentID, 0)
	require.ErrorContains(t, err, "limit 1")
	finish()
	notice := launch.awaitNotice(t, coord)
	release, err := coord.reserveSubagent(launch.parentID, 0)
	require.NoError(t, err)
	release()
	require.Equal(t, tools.BackgroundAgentStopped, notice.Status)
	require.Contains(t, notice.Summary, "stopped")
	require.Equal(t, tools.BackgroundAgentStopped, launch.status(t, coord))
}

func TestLaunchBackgroundAgentFailureCarriesTheError(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	launch := launchTestAgent(t, coord, "call-1", func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return nil, errors.New("provider exploded")
	})

	notice := launch.awaitNotice(t, coord)
	require.Equal(t, tools.BackgroundAgentFailed, notice.Status)
	require.Contains(t, notice.Result, "provider exploded")
	require.NotContains(t, notice.Result, "agent="+config.AgentExplore, "a failure has no report to reload")
}

func TestLaunchBackgroundAgentRefusesPastTheLimitWithoutLeavingASession(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	block := func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	for i := range config.DefaultMaxConcurrentSubagents {
		launch := launchTestAgentFrom(t, coord, parent.ID, fmt.Sprintf("call-%d", i), block)
		require.False(t, launch.response.IsError)
	}

	over := launchTestAgentFrom(t, coord, parent.ID, "call-over", block)

	require.True(t, over.response.IsError)
	require.Contains(t, over.response.Content, "limit 8")
	_, err = coord.sessions.Get(t.Context(), coord.sessions.CreateAgentToolSessionID("msg-call-over", "call-over"))
	require.Error(t, err, "a refused launch must not leave a sub-session behind")

	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 9}))
	ninth := launchTestAgentFrom(t, coord, parent.ID, "call-over", block)
	require.False(t, ninth.response.IsError, ninth.response.Content)
}

func TestFailedSubagentSetupReleasesSlot(t *testing.T) {
	t.Parallel()
	coord := newBackgroundTestCoordinator(t)
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 1}))
	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	params := subAgentParams{SessionID: parent.ID, AgentMessageID: "msg", ToolCallID: "duplicate"}
	childID := coord.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID)
	_, err = coord.sessions.CreateTaskSession(t.Context(), childID, parent.ID, "Existing child")
	require.NoError(t, err)
	for _, result := range []tools.Result{
		coord.runSubAgent(t.Context(), params),
		coord.runBranchAgent(t.Context(), params),
		coord.launchBackgroundAgent(t.Context(), params, config.AgentExplore, ""),
		coord.launchBackgroundBranch(t.Context(), params, config.AgentPlan, ""),
	} {
		resp := result.Response()
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "create")
	}
	require.Empty(t, coord.background.list(parent.ID))
	require.Empty(t, coord.activeChildren)
}

func TestCanceledBackgroundSetupReleasesReservation(t *testing.T) {
	t.Parallel()
	coord := newBackgroundTestCoordinator(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, launch := range []func(context.Context, subAgentParams, string, string) tools.Result{
		coord.launchBackgroundAgent, coord.launchBackgroundBranch,
	} {
		release, err := coord.reserveSubagent("parent", 0)
		require.NoError(t, err)
		params := subAgentParams{SessionID: "parent", AgentMessageID: "msg", ToolCallID: "call", releaseSlot: release}
		resp := launch(ctx, params, "agent", "task").Response()
		require.True(t, resp.IsError)
		require.Equal(t, context.Canceled.Error(), resp.Content)
		require.Empty(t, coord.activeChildren)
	}
}

func TestConcurrentSubagentReservations(t *testing.T) {
	t.Parallel()
	coord := &coordinator{cfg: config.NewTestStore(&config.Config{})}
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 3}))
	releases := make(chan func(), 32)
	var wg sync.WaitGroup
	for range cap(releases) {
		wg.Go(func() {
			if release, err := coord.reserveSubagent("parent", 0); err == nil {
				releases <- release
			}
		})
	}
	wg.Wait()
	close(releases)
	require.Len(t, releases, 3)
	for release := range releases {
		release()
		release()
	}
	require.Empty(t, coord.activeChildren)
}

func TestSubagentReservationNeverMixesLimits(t *testing.T) {
	t.Parallel()
	coord := &coordinator{cfg: config.NewTestStore(&config.Config{})}
	full := config.SubagentLimits{Depth: 2, MaxConcurrent: 1}
	shallow := config.SubagentLimits{Depth: 1, MaxConcurrent: 2}
	require.NoError(t, coord.cfg.SetSubagentLimits(full))
	release, err := coord.reserveSubagent("parent", 1)
	require.NoError(t, err)
	defer release()

	// NOTE: Only a mix of the two policies could admit a second child.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			if release, err := coord.reserveSubagent("parent", 1); err == nil {
				release()
				t.Error("admitted a child under a combination of limits that was never set")
				return
			}
		}
	})
	for range 1000 {
		require.NoError(t, coord.cfg.SetSubagentLimits(shallow))
		require.NoError(t, coord.cfg.SetSubagentLimits(full))
	}
	wg.Wait()
}

func TestSubagentLimitsSharedAcrossLaunchModes(t *testing.T) {
	t.Parallel()
	coord := newBackgroundTestCoordinator(t)
	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 2}))
	seen := make(chan string, 1)
	branch := launchTestBackgroundBranchFrom(t, coord, parent.ID, "branch", seen)
	require.False(t, branch.response.IsError, branch.response.Content)
	requireBranchStarted(t, seen)

	started := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	block := func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	agent, resolved := newMockAgent(t, "mock", 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		return block(ctx, call)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		coord.runSubAgent(ctx, subAgentParams{SessionID: parent.ID, Agent: agent, Resolved: resolved, AgentMessageID: "msg", ToolCallID: "fg"})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("foreground agent did not start")
	}
	refused := launchTestAgentFrom(t, coord, parent.ID, "over", block)
	require.Contains(t, refused.response.Content, "limit 2")
	for _, run := range []func(context.Context, subAgentParams) tools.Result{coord.runBranchAgent, coord.runSubAgent} {
		resp := run(ctx, subAgentParams{SessionID: parent.ID}).Response()
		require.Contains(t, resp.Content, "limit 2")
	}
	child := launchTestAgentFrom(t, coord, branch.branchID, "nested", block)
	require.False(t, child.response.IsError, child.response.Content)

	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 1}))
	cancel()
	<-done
	refused = launchTestAgentFrom(t, coord, parent.ID, "over", block)
	require.Contains(t, refused.response.Content, "limit 1")
	require.True(t, coord.AbandonBranch(branch.branchID))
	branch.awaitNotice(t, coord)
	next := launchTestAgentFrom(t, coord, parent.ID, "over", block)
	require.False(t, next.response.IsError, next.response.Content)
}

func TestLaunchBackgroundAgentRefusesOnceShutDown(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	coord.CancelAll()

	launch := launchTestAgent(t, coord, "call-1", func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		t.Error("a refused launch must not run the agent")
		return nil, nil
	})

	require.True(t, launch.response.IsError)
	require.Contains(t, launch.response.Content, "shutting down")
}

func TestCancelOfTheChildSessionStopsTheBackgroundAgent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	started := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-started
	childID := coord.sessions.CreateAgentToolSessionID("msg-call-1", "call-1")

	coord.Cancel(childID)

	notice := launch.awaitNotice(t, coord)
	require.Equal(t, tools.BackgroundAgentStopped, notice.Status,
		"a stop aimed at the sub-session must end the agent the way AgentStop does")
}

func TestCancelOfTheParentLeavesTheBackgroundAgentRunning(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	started := make(chan struct{})
	release := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-release
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return agentResultWithText("done anyway"), nil
	})
	<-started

	coord.Cancel(launch.parentID)

	require.Equal(t, tools.BackgroundAgentRunning, launch.status(t, coord),
		"Esc on the parent's turn must not take its background agents down")
	close(release)
	require.Equal(t, tools.BackgroundAgentCompleted, launch.awaitNotice(t, coord).Status)
}

func TestShutdownCancelAllStopsBackgroundAgentsWithoutWakingAnyone(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	started := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-started

	coord.CancelAll()

	require.Eventually(t, func() bool {
		return launch.status(t, coord) == tools.BackgroundAgentStopped
	}, 5*time.Second, 10*time.Millisecond)
	require.False(t, coord.notices.Has(launch.parentID), "a session that is going away is not told")
}

func TestWakeForNoticesRunsANoticeOnlyTurnOnTheCoordinatorLifetime(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	coord.lifetime = t.Context()

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	woken := make(chan SessionAgentCall, 1)
	coord.rootExecutor = newMockSessionAgent(t, config.AgentCoder, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		woken <- call
		return agentResultWithText("noted"), nil
	})

	coord.wakeForNotices(parent.ID)

	select {
	case call := <-woken:
		require.True(t, call.noticeWake, "the turn exists only to deliver notices")
		require.Empty(t, call.Prompt)
		require.Equal(t, parent.ID, call.SessionID)
	case <-time.After(5 * time.Second):
		t.Fatal("the wake never reached the session's executor")
	}
}

func TestWakeForNoticesWithoutALifetimeDoesNothing(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	coord.lifetime = nil

	require.NotPanics(t, func() { coord.wakeForNotices("any-session") })
}

func TestStopAllEndsOnlyTheRunningAgentsOfThatParent(t *testing.T) {
	t.Parallel()

	r := newBackgroundAgents()
	var cancelled []string
	var mu sync.Mutex
	register := func(id, parent string) {
		require.NoError(t, r.start(backgroundAgentInfo{ID: id, ParentSessionID: parent}, func() {
			mu.Lock()
			defer mu.Unlock()
			cancelled = append(cancelled, id)
		}))
	}
	register("mine-1", "branch")
	register("mine-2", "branch")
	register("done", "branch")
	register("theirs", "other")
	r.finish("done", tools.BackgroundAgentCompleted)

	r.stopAll("branch")

	require.ElementsMatch(t, []string{"mine-1", "mine-2"}, cancelled,
		"another parent's agent and an already finished one are left alone")
	info, ok := r.get("branch", "mine-1")
	require.True(t, ok, "the entry stays so the agent can still report how it ended")
	require.Equal(t, tools.BackgroundAgentRunning, info.Status, "the agent records its own terminal status as it unwinds")
}

func TestStopAllOnANilRegistryDoesNothing(t *testing.T) {
	t.Parallel()

	var r *backgroundAgents
	require.NotPanics(t, func() { r.stopAll("branch") })
}

// A branch agent accepts run_in_background both from the top-level
// conversation and from another branch: it forks immediately, returns a
// receipt with Branch: true metadata, and registers a running entry.
func TestDispatchingABranchInTheBackgroundReturnsAReceiptAndRegistersIt(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	branch := callerLike(coord, config.AgentModeBranch, nil)
	primary := callerLike(coord, config.AgentModePrimary, nil)

	tests := []struct {
		name   string
		caller config.Agent
		depth  int
	}{
		{"from the top-level conversation", primary, 0},
		{"from another branch", branch, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parent, err := coord.sessions.Create(t.Context(), "Parent "+tc.name)
			require.NoError(t, err)
			forking, err := coord.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{
				Role: message.Assistant,
				Parts: []message.ContentPart{
					message.ToolCall{ID: "call-1", Name: toolnames.Agent, Input: `{"prompt":"x","subagent_type":"plan","run_in_background":true}`, Finished: true},
				},
			})
			require.NoError(t, err)

			agentTool := buildAgentTool(t, coord, tc.caller, tc.depth)
			require.NotNil(t, agentTool)

			ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, parent.ID)
			ctx = context.WithValue(ctx, tools.MessageIDContextKey, forking.ID)
			resp, err := agentTool.Run(ctx, fantasy.ToolCall{
				ID:    "call-1",
				Name:  toolnames.Agent,
				Input: `{"prompt":"x","description":"plan the change","subagent_type":"plan","run_in_background":true}`,
			})
			require.NoError(t, err)
			require.False(t, resp.IsError, "unexpected error: %s", resp.Content)
			require.Contains(t, resp.Content, "The branch is open for the user in the background")

			meta := tools.ParseAgentResponseMetadata(resp.Metadata)
			require.True(t, meta.Background)
			require.True(t, meta.Branch)
			require.True(t, tools.IsAgentID(meta.AgentID))

			info, ok := coord.background.get(parent.ID, meta.AgentID)
			require.True(t, ok)
			require.True(t, info.Branch)
			require.Equal(t, tools.BackgroundAgentRunning, info.Status)
			require.True(t, coord.IsSessionBranch(info.ChildSessionID))
			require.Empty(t, coord.branches.branchesOf(parent.ID),
				"a background branch does not suspend its parent")
		})
	}
}

// A branch that ends takes its background agents with it, however it ends,
// and a result that lands afterwards has nobody to wake.
func TestAnEndedBranchStopsItsBackgroundAgentsAndRefusesTheirNotices(t *testing.T) {
	tests := []struct {
		name string
		end  func(t *testing.T, c *coordinator, branchID string, cancelParent context.CancelFunc)
	}{
		{"merged", func(t *testing.T, c *coordinator, branchID string, _ context.CancelFunc) {
			require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
		}},
		{"abandoned", func(t *testing.T, c *coordinator, branchID string, _ context.CancelFunc) {
			require.True(t, c.AbandonBranch(branchID))
		}},
		{"its parent cancelled", func(_ *testing.T, _ *coordinator, _ string, cancelParent context.CancelFunc) {
			cancelParent()
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnv(t)
			c := branchCoordinator(t, env)
			c.background = newBackgroundAgents()
			c.subSessions = newSubSessionTree()
			c.notices = newNoticeInbox()

			parent, err := env.sessions.Create(t.Context(), "Parent")
			require.NoError(t, err)
			forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
			require.NoError(t, err)

			seen := make(chan string, 1)
			agent, resolved := idleBranchAgent(t, seen)

			parentCtx, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.runBranchAgent(parentCtx, branchParams(agent, resolved, parent.ID, forking.ID))
			}()

			requireBranchStarted(t, seen)
			branchID := requireBranchSession(t, c, parent.ID)

			stopped := make(chan struct{})
			require.NoError(t, c.background.start(
				backgroundAgentInfo{ID: "bg-1", ParentSessionID: branchID},
				func() { close(stopped) },
			))
			require.True(t, c.notices.Post(branchID, "pending"))

			tc.end(t, c, branchID, cancelParent)
			wg.Wait()

			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("the branch ended with its background agent still running")
			}
			require.False(t, c.notices.Has(branchID), "what was pending is dropped")
			require.False(t, c.notices.Post(branchID, "late"), "a result landing after the end tells nobody")
		})
	}
}

// A background agent that finishes while its parent branch is idle runs
// outside any turn that would roll the cost up, so it is carried to the
// top-level session here. A top-level parent has no ancestors to carry it to.
func TestAnIdleBranchsBackgroundAgentCostReachesTheTopLevelSession(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	coord.lifetime = t.Context()

	top, err := coord.sessions.Create(t.Context(), "Top")
	require.NoError(t, err)
	branchID := coord.sessions.CreateAgentToolSessionID("msg-branch", "call-branch")
	_, err = coord.sessions.CreateTaskSession(t.Context(), branchID, top.ID, "Branch")
	require.NoError(t, err)
	// The finished agent wakes the branch, so its executor must be able to run.
	coord.registerSubagentRoute(branchID, config.AgentCoder, newMockSessionAgent(t, config.AgentCoder, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("noted"), nil
	}))

	launch := launchTestAgentFrom(t, coord, branchID, "call-1", func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.5))
		return agentResultWithText("the findings"), nil
	})
	launch.awaitNotice(t, coord)

	branchAfter, err := coord.sessions.Get(t.Context(), branchID)
	require.NoError(t, err)
	topAfter, err := coord.sessions.Get(t.Context(), top.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.5, branchAfter.Cost, 1e-9, "the parent is billed once by the sub-run")
	require.InDelta(t, 0.5, topAfter.Cost, 1e-9, "and the top-level session is billed for the idle parent")
}

func TestBackgroundCostDuringBranchTurnTeardown(t *testing.T) {
	t.Parallel()
	c := newBackgroundTestCoordinator(t)
	ctx := t.Context()
	root, err := c.sessions.Create(ctx, "Root")
	require.NoError(t, err)
	branchID := c.sessions.CreateAgentToolSessionID("branch-message", "branch-call")
	_, err = c.sessions.CreateTaskSession(ctx, branchID, root.ID, "Branch")
	require.NoError(t, err)
	finish := make(chan struct{})
	launch := launchTestAgentFrom(t, c, branchID, "child-call", func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		<-finish
		require.NoError(t, c.sessions.AddCost(ctx, call.SessionID, 2))
		return agentResultWithText("done"), nil
	})
	_, err = c.rollingUpCost(ctx, branchID, func() (*fantasy.AgentResult, error) {
		require.NoError(t, c.sessions.AddCost(ctx, branchID, 0.5))
		// NOTE: The executor is idle before its caller reads the final cost.
		require.False(t, c.IsSessionBusy(branchID))
		close(finish)
		launch.awaitNotice(t, c)
		return nil, nil
	})()
	require.NoError(t, err)
	for _, id := range []string{branchID, root.ID} {
		sess, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.InDelta(t, 2.5, sess.Cost, 1e-9)
	}
}

func TestOverlappingTurnsShareOneCostWindow(t *testing.T) {
	t.Parallel()
	c := newBackgroundTestCoordinator(t)
	ctx := t.Context()
	root, err := c.sessions.Create(ctx, "Root")
	require.NoError(t, err)
	branch, err := c.sessions.CreateTaskSession(ctx, "branch", root.ID, "Branch")
	require.NoError(t, err)
	child, err := c.sessions.CreateTaskSession(ctx, "child", branch.ID, "Child")
	require.NoError(t, err)
	_, err = c.rollingUpCost(ctx, branch.ID, func() (*fantasy.AgentResult, error) {
		require.NoError(t, c.sessions.AddCost(ctx, branch.ID, 1))
		_, err := c.rollingUpCost(ctx, branch.ID, func() (*fantasy.AgentResult, error) {
			return nil, c.addCostToAncestors(ctx, child.ID, 2)
		})()
		require.NoError(t, err)
		return nil, c.sessions.AddCost(ctx, branch.ID, 4)
	})()
	require.NoError(t, err)
	require.NoError(t, c.addCostToAncestors(ctx, child.ID, 8))
	for _, id := range []string{branch.ID, root.ID} {
		sess, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, 15.0, sess.Cost)
	}
}

func TestATopLevelParentIsNotBilledTwiceForABackgroundAgent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.5))
		return agentResultWithText("the findings"), nil
	})
	launch.awaitNotice(t, coord)

	parent, err := coord.sessions.Get(t.Context(), launch.parentID)
	require.NoError(t, err)
	require.InDelta(t, 0.5, parent.Cost, 1e-9)
}

// A run that fails or is stopped has spent what it spent, so its parent is
// billed as it would be for a run that finished.
func TestAFailedBackgroundAgentStillBillsItsParent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.4))
		return nil, errors.New("provider exploded")
	})
	require.Equal(t, tools.BackgroundAgentFailed, launch.awaitNotice(t, coord).Status)

	parent, err := coord.sessions.Get(t.Context(), launch.parentID)
	require.NoError(t, err)
	require.InDelta(t, 0.4, parent.Cost, 1e-9)
}

func TestAStoppedBackgroundAgentStillBillsItsParent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	started := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.4))
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-started
	require.Equal(t, stopRequested, coord.background.stop(launch.parentID, launch.agentID))
	require.Equal(t, tools.BackgroundAgentStopped, launch.awaitNotice(t, coord).Status)

	parent, err := coord.sessions.Get(t.Context(), launch.parentID)
	require.NoError(t, err)
	require.InDelta(t, 0.4, parent.Cost, 1e-9)
}

func TestAnIdleBranchsFailedBackgroundAgentCostReachesTheTopLevelSession(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	coord.lifetime = t.Context()

	top, err := coord.sessions.Create(t.Context(), "Top")
	require.NoError(t, err)
	branchID := coord.sessions.CreateAgentToolSessionID("msg-branch", "call-branch")
	_, err = coord.sessions.CreateTaskSession(t.Context(), branchID, top.ID, "Branch")
	require.NoError(t, err)
	coord.registerSubagentRoute(branchID, config.AgentCoder, newMockSessionAgent(t, config.AgentCoder, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("noted"), nil
	}))

	launch := launchTestAgentFrom(t, coord, branchID, "call-1", func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.4))
		return nil, errors.New("provider exploded")
	})
	require.Equal(t, tools.BackgroundAgentFailed, launch.awaitNotice(t, coord).Status)

	branchAfter, err := coord.sessions.Get(t.Context(), branchID)
	require.NoError(t, err)
	topAfter, err := coord.sessions.Get(t.Context(), top.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.4, branchAfter.Cost, 1e-9)
	require.InDelta(t, 0.4, topAfter.Cost, 1e-9)
}

// Canceling the run cancels the context the roll-up would otherwise use.
func TestACanceledForegroundSubAgentStillBillsItsParent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	callCtx, cancelCall := context.WithCancel(t.Context())
	defer cancelCall()
	agent, resolved := newMockAgent(t, "mock", 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.4))
		cancelCall()
		return nil, ctx.Err()
	})
	params := subAgentParams{
		Agent: agent, Resolved: resolved, SessionID: parent.ID,
		AgentMessageID: "msg-1", ToolCallID: "call-1", Prompt: "p", SessionTitle: "t",
	}

	require.True(t, coord.runSubAgent(callCtx, params).Response().IsError)

	parentAfter, err := coord.sessions.Get(t.Context(), parent.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.4, parentAfter.Cost, 1e-9)
}

func agentToolInfo(t *testing.T, coord *coordinator, caller config.Agent, depth int) fantasy.ToolInfo {
	t.Helper()

	tool, err := coord.agentTool(depth, caller, config.ActiveAgent{})
	require.NoError(t, err)
	require.NotNil(t, tool)
	return tool.Info()
}

func TestAgentToolDispatchMode(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	// NOTE: A second reservation would exceed the limit in every mode.
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 2, MaxConcurrent: 1}))
	for _, id := range []string{config.AgentExplore, config.AgentPlan} {
		entry, ok := coord.subagents.Get(id)
		require.True(t, ok)
		entry.executor(func(cfg config.Agent) SessionAgent {
			return newMockSessionAgent(t, cfg.ID, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
				if cfg.Mode == config.AgentModeBranch {
					coord.branches.Signal(call.SessionID, branchOutcome{Merged: true, Payload: "approved plan"})
				}
				return agentResultWithText("the findings"), nil
			})
		})
	}

	primary := callerLike(coord, config.AgentModePrimary, nil)
	branch := callerLike(coord, config.AgentModeBranch, nil)
	subagent := callerLike(coord, config.AgentModeSubagent, nil)
	tests := []struct {
		name       string
		caller     config.Agent
		depth      int
		input      string
		background bool
		result     string
	}{
		{"subagent by default", primary, 0, `{"prompt":"x","subagent_type":"explore"}`, true, "the findings"},
		{"branch by default", primary, 0, `{"prompt":"x","subagent_type":"plan"}`, true, "approved plan"},
		{"from a branch by default", branch, 1, `{"prompt":"x","subagent_type":"explore"}`, true, "the findings"},
		{"explicit background", primary, 0, `{"prompt":"x","subagent_type":"explore","run_in_background":true}`, true, "the findings"},
		{"foreground subagent", primary, 0, `{"prompt":"x","subagent_type":"explore","run_in_background":false}`, false, "the findings"},
		{"foreground branch", primary, 0, `{"prompt":"x","subagent_type":"plan","run_in_background":false}`, false, "approved plan"},
		{"nested subagent", subagent, 1, `{"prompt":"x","subagent_type":"explore"}`, false, "the findings"},
		{"background unavailable", subagent, 1, `{"prompt":"x","subagent_type":"explore","run_in_background":true}`, false, "the findings"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parent, err := coord.sessions.Create(t.Context(), tc.name)
			require.NoError(t, err)
			call := fantasy.ToolCall{ID: "call-1", Name: toolnames.Agent, Input: tc.input}
			msg, err := coord.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{
				Role: message.Assistant,
				Parts: []message.ContentPart{
					message.ToolCall{ID: call.ID, Name: call.Name, Input: call.Input, Finished: true},
				},
			})
			require.NoError(t, err)
			tool := buildAgentTool(t, coord, tc.caller, tc.depth)
			require.NotNil(t, tool)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, tools.SessionIDContextKey, parent.ID)
			ctx = context.WithValue(ctx, tools.MessageIDContextKey, msg.ID)
			resp, err := tool.Run(ctx, call)
			require.NoError(t, err)
			require.False(t, resp.IsError, resp.Content)
			meta := tools.ParseAgentResponseMetadata(resp.Metadata)
			require.Equal(t, tc.background, meta.Background)
			if !tc.background {
				require.Contains(t, resp.Content, tc.result)
				require.False(t, coord.notices.Has(parent.ID))
				return
			}

			require.True(t, tools.IsAgentID(meta.AgentID))
			require.NotContains(t, resp.Content, tc.result)
			launch := backgroundLaunch{parentID: parent.ID, agentID: meta.AgentID, response: resp}
			notice := launch.awaitNotice(t, coord)
			require.Equal(t, meta.AgentID, notice.AgentID)
			require.Contains(t, notice.Result, tc.result)
		})
	}
}

func TestAgentToolOffersRunInBackgroundOnlyWhereItCanWork(t *testing.T) {
	interactive := newBackgroundTestCoordinator(t)
	nonInteractive := newHermeticTestCoordinator(t, false, false)
	nonInteractive.background = newBackgroundAgents()
	nonInteractive.subSessions = newSubSessionTree()
	nonInteractive.notices = newNoticeInbox()
	handBuilt := newHermeticTestCoordinator(t, true, false)

	primary := config.Agent{Mode: config.AgentModePrimary}
	branch := config.Agent{Mode: config.AgentModeBranch}
	subagent := config.Agent{Mode: config.AgentModeSubagent}

	tests := []struct {
		name    string
		coord   *coordinator
		caller  config.Agent
		depth   int
		offered bool
	}{
		{"top-level turn of an interactive coordinator", interactive, primary, 0, true},
		{"a branch faces the user and is woken after its turn", interactive, branch, 1, true},
		{"a sub-agent has no user to wait on", interactive, subagent, 1, false},
		{"an agent with no mode is dispatched as a sub-agent", interactive, config.Agent{}, 1, false},
		{"angela run exits when its turn does", nonInteractive, primary, 0, false},
		{"a branch of a non-interactive coordinator", nonInteractive, branch, 1, false},
		{"a coordinator with nowhere to track an agent", handBuilt, primary, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := agentToolInfo(t, tc.coord, tc.caller, tc.depth)

			_, hasParam := info.Parameters[runInBackgroundParameter]
			require.Equal(t, tc.offered, hasParam, "schema")
			require.NotContains(t, info.Required, runInBackgroundParameter)
			require.Equal(t, tc.offered, tc.coord.backgroundAgentsAvailable(tc.caller, tc.depth), "gate")
			require.Equal(t, tc.offered, containsAll(info.Description, "Background agents", toolnames.AgentStatus, toolnames.AgentStop),
				"description")
			require.Contains(t, info.Parameters, "prompt", "hiding one parameter leaves the rest")
		})
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func TestWithoutParameterDoesNotMutateTheInnerSchema(t *testing.T) {
	coord := newHermeticTestCoordinator(t, false, false)

	tool, err := coord.agentTool(0, config.Agent{}, config.ActiveAgent{})
	require.NoError(t, err)
	hidden, ok := tool.(withoutParameter)
	require.True(t, ok)

	_ = hidden.Info()
	_, stillThere := hidden.AgentTool.Info().Parameters[runInBackgroundParameter]
	require.True(t, stillThere, "the wrapper hides the parameter from the model, not from the tool")
}

// The count has to be readable at the root of the tree while an agent runs
// deep below it, and has to go back to zero everywhere once it ends.
func TestARunningBackgroundAgentIsCountedAtEveryLevelAboveItsParent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 3, MaxConcurrent: 1}))
	coord.lifetime = t.Context()

	root, err := coord.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)
	childID := coord.sessions.CreateAgentToolSessionID("msg-child", "call-child")
	_, err = coord.sessions.CreateTaskSession(t.Context(), childID, root.ID, "Child")
	require.NoError(t, err)
	grandchildID := coord.sessions.CreateAgentToolSessionID("msg-grandchild", "call-grandchild")
	_, err = coord.sessions.CreateTaskSession(t.Context(), grandchildID, childID, "Grandchild")
	require.NoError(t, err)
	coord.registerSubagentRoute(grandchildID, config.AgentCoder, newMockSessionAgent(t, config.AgentCoder, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("noted"), nil
	}))

	release := make(chan struct{})
	launchTestAgentFrom(t, coord, grandchildID, "call-1", func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		<-release
		return agentResultWithText("the findings"), nil
	})

	for _, id := range []string{grandchildID, childID, root.ID} {
		require.Equal(t, 1, coord.BackgroundAgentsRunning(id), "running under %s", id)
	}

	close(release)
	require.Eventually(t, func() bool {
		return coord.BackgroundAgentsRunning(root.ID) == 0
	}, 5*time.Second, 10*time.Millisecond, "ending the agent must take it out of the root")
	require.Zero(t, coord.BackgroundAgentsRunning(childID))
	require.Zero(t, coord.BackgroundAgentsRunning(grandchildID))
}

// A session the user resumed after a restart is not in the tree. A
// foreground agent dispatched from it is filed under it, so the background
// agent that one launches must still be counted at the root.
func TestABackgroundAgentLaunchedBelowAForegroundAgentOfAResumedSessionIsCountedAtTheRoot(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	require.NoError(t, coord.cfg.SetSubagentLimits(config.SubagentLimits{Depth: 3, MaxConcurrent: 1}))

	root, err := coord.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)
	resumedID := coord.sessions.CreateAgentToolSessionID("msg-resumed", "call-resumed")
	_, err = coord.sessions.CreateTaskSession(t.Context(), resumedID, root.ID, "Resumed")
	require.NoError(t, err)

	release := make(chan struct{})
	defer close(release)
	var runningAtRoot, runningAtForeground int
	foreground, resolved := newMockAgent(t, "mock", 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		launchTestAgentFrom(t, coord, call.SessionID, "call-bg", func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
			<-release
			return agentResultWithText("the findings"), nil
		})
		runningAtForeground = coord.BackgroundAgentsRunning(call.SessionID)
		runningAtRoot = coord.BackgroundAgentsRunning(root.ID)
		return agentResultWithText("dispatched"), nil
	})

	resp := coord.runSubAgent(t.Context(), subAgentParams{
		Agent:          foreground,
		Resolved:       resolved,
		SessionID:      resumedID,
		AgentMessageID: "msg-fg",
		ToolCallID:     "call-fg",
		Prompt:         "dispatch a background agent",
		SessionTitle:   "Foreground",
	}).Response()

	require.False(t, resp.IsError)
	require.Equal(t, 1, runningAtForeground)
	require.Equal(t, 1, runningAtRoot, "the root sees what runs below its resumed session")
}

func TestALaunchThatCannotResolveItsSessionsCountsNothing(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	launch := launchTestAgentFrom(t, coord, "missing-session", "call-1", func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("never runs"), nil
	})

	require.True(t, launch.response.IsError)
	require.Zero(t, coord.BackgroundAgentsRunning("missing-session"))
}

func TestBackgroundAgentsRunningStopsCountingAnAgentOnceItIsStopped(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	started := make(chan struct{})
	launch := launchTestAgent(t, coord, "call-1", func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-started
	require.Equal(t, 1, coord.BackgroundAgentsRunning(launch.parentID))

	require.Equal(t, stopRequested, coord.background.stop(launch.parentID, launch.agentID))

	require.Eventually(t, func() bool {
		return coord.BackgroundAgentsRunning(launch.parentID) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

type backgroundBranchLaunch struct {
	parentID string
	branchID string
	agentID  string
	result   tools.Result
	response fantasy.ToolResponse
}

func launchTestBackgroundBranchFrom(
	t *testing.T,
	coord *coordinator,
	parentID, callID string,
	seen chan<- string,
) backgroundBranchLaunch {
	t.Helper()
	return launchTestBackgroundBranchUnder(t, t.Context(), coord, parentID, callID, seen)
}

// launchTestBackgroundBranchUnder launches with ctx as the launching tool
// call's context, so a test can end the call independently of the test.
func launchTestBackgroundBranchUnder(
	t *testing.T,
	ctx context.Context,
	coord *coordinator,
	parentID, callID string,
	seen chan<- string,
) backgroundBranchLaunch {
	t.Helper()

	forking, err := coord.messages.Create(t.Context(), parentID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: callID, Name: toolnames.Agent, Input: `{"subagent_type":"plan","run_in_background":true}`, Finished: true},
		},
	})
	require.NoError(t, err)

	agent, resolved := newMockAgent(t, "mock", 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		if seen != nil {
			seen <- call.Prompt
		}
		return agentResultWithText("hello"), nil
	})
	params := subAgentParams{
		Agent:          agent,
		Resolved:       resolved,
		SessionID:      parentID,
		AgentMessageID: forking.ID,
		ToolCallID:     callID,
		Prompt:         "plan the migration",
		SessionTitle:   "Plan migration",
	}
	result := coord.launchBackgroundBranch(ctx, params, config.AgentPlan, "Plan migration")
	return backgroundBranchLaunch{
		parentID: parentID,
		branchID: coord.sessions.CreateAgentToolSessionID(forking.ID, callID),
		agentID:  tools.AgentID(coord.sessions, forking.ID, callID),
		result:   result,
		response: result.Response(),
	}
}

func launchTestBackgroundBranch(t *testing.T, coord *coordinator, callID string, seen chan<- string) backgroundBranchLaunch {
	t.Helper()
	parent, err := coord.sessions.Create(t.Context(), "Parent "+callID)
	require.NoError(t, err)
	return launchTestBackgroundBranchFrom(t, coord, parent.ID, callID, seen)
}

func (l backgroundBranchLaunch) awaitNotice(t *testing.T, coord *coordinator) tools.BackgroundAgentNotice {
	t.Helper()
	require.Eventually(t, func() bool { return coord.notices.Has(l.parentID) },
		5*time.Second, 10*time.Millisecond, "the ended background branch must notify its parent")
	notices := tools.ParseBackgroundAgentNotices(joinNotices(coord.notices.Take(l.parentID)))
	require.Len(t, notices, 1)
	return notices[0]
}

// A background fork seeds the background placeholder, tells the branch the
// parent keeps working, and leaves branchesOf empty so the parent is not
// suspended on it.
func TestBackgroundBranchForkPlaceholderAndWaiter(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	seen := make(chan string, 1)
	launch := launchTestBackgroundBranch(t, coord, "call-1", seen)
	require.False(t, launch.response.IsError)
	prompt := requireBranchStarted(t, seen)

	require.Contains(t, flatten(prompt), "keeps working")
	require.True(t, coord.branches.Waiting(launch.branchID))
	require.Empty(t, coord.branches.branchesOf(launch.parentID))

	msgs, err := coord.messages.List(t.Context(), launch.branchID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	results := msgs[1].ToolResults()
	require.Len(t, results, 1)
	require.Equal(t, forkSelfBackgroundPlaceholder, results[0].Content)
}

func TestBackgroundBranchMergeNotifiesAndWakesParent(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	coord.lifetime = t.Context()
	broker := pubsub.NewBroker[notify.Notification]()
	coord.notify = broker
	events := broker.Subscribe(t.Context())

	woke := make(chan string, 1)
	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	coord.rootExecutor = newMockSessionAgent(t, config.AgentCoder, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		woke <- call.SessionID
		return agentResultWithText("received"), nil
	})

	seen := make(chan string, 1)
	launch := launchTestBackgroundBranchFrom(t, coord, parent.ID, "call-1", seen)
	require.False(t, launch.response.IsError)
	requireBranchStarted(t, seen)

	// Drain the TypeBranchForked event.
	ev := <-events
	require.Equal(t, notify.TypeBranchForked, ev.Payload.Type)

	require.True(t, coord.branches.Signal(launch.branchID, branchOutcome{Merged: true, Payload: "# The Plan\n1. Do it."}))

	// The wake runs on a goroutine; wait for it or inspect the notice before
	// it is drained if needed. Checking wake proves Post + wakeForNotices ran.
	select {
	case got := <-woke:
		require.Equal(t, parent.ID, got)
	case <-time.After(5 * time.Second):
		t.Fatal("merging a background branch must wake its idle parent")
	}

	// Verify TypeBranchEnded was published and branch is no longer waiting.
	require.Eventually(t, func() bool {
		return !coord.IsSessionBranch(launch.branchID)
	}, 5*time.Second, 10*time.Millisecond)
	var ended notify.Notification
	require.Eventually(t, func() bool {
		select {
		case e := <-events:
			if e.Payload.Type == notify.TypeBranchEnded {
				ended = e.Payload
				return true
			}
		default:
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, launch.branchID, ended.SessionID)

	info, ok := coord.background.get(parent.ID, launch.agentID)
	require.True(t, ok)
	require.Equal(t, tools.BackgroundAgentCompleted, info.Status)
}

func TestBackgroundBranchMergeNoticeCarriesProposalAndApprovalSummary(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	seen := make(chan string, 1)
	launch := launchTestBackgroundBranch(t, coord, "call-1", seen)
	requireBranchStarted(t, seen)

	require.True(t, coord.branches.Signal(launch.branchID, branchOutcome{Merged: true, Payload: "# The Plan\nStep 1"}))

	notice := launch.awaitNotice(t, coord)
	require.Equal(t, launch.agentID, notice.AgentID)
	require.Equal(t, tools.BackgroundAgentCompleted, notice.Status)
	require.Contains(t, notice.Summary, "was merged; the user approved the proposal below")
	require.Contains(t, notice.Result, "# The Plan\nStep 1")
	require.Contains(t, notice.Result, "rpt_")
}

func TestBackgroundBranchAbandonProducesStoppedNotice(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	seen := make(chan string, 1)
	launch := launchTestBackgroundBranch(t, coord, "call-1", seen)
	requireBranchStarted(t, seen)

	// AgentStatus marks a running background branch as waiting on the user.
	statusTool := coord.agentStatusTool()
	statusCtx := context.WithValue(t.Context(), tools.SessionIDContextKey, launch.parentID)
	statusResp, err := statusTool.Run(statusCtx, fantasy.ToolCall{
		ID:    "status-1",
		Name:  toolnames.AgentStatus,
		Input: fmt.Sprintf(`{"agent_id":%q}`, launch.agentID),
	})
	require.NoError(t, err)
	require.False(t, statusResp.IsError)
	require.Contains(t, statusResp.Content, "The user is working in this branch")

	require.True(t, coord.AbandonBranch(launch.branchID))

	notice := launch.awaitNotice(t, coord)
	require.Equal(t, launch.agentID, notice.AgentID)
	require.Equal(t, tools.BackgroundAgentStopped, notice.Status)
	require.Contains(t, notice.Summary, "ended without being merged")
	require.Empty(t, notice.Result)
	require.Eventually(t, func() bool {
		return !coord.IsSessionBranch(launch.branchID)
	}, 5*time.Second, 10*time.Millisecond)
}

// NOTE: AgentStop is approved without a prompt, so it must not end a branch the user is working in.
func TestAgentStopToolLeavesARunningBackgroundBranchToTheUser(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	seen := make(chan string, 1)
	launch := launchTestBackgroundBranch(t, coord, "call-1", seen)
	requireBranchStarted(t, seen)
	input := fmt.Sprintf(`{"agent_id":%q}`, launch.agentID)

	refused := runBackgroundTool(t, coord.agentStopTool(), launch.parentID, input)
	require.True(t, refused.IsError)
	require.Contains(t, refused.Content, "can only be ended by the user")
	require.True(t, coord.branches.Waiting(launch.branchID), "the refused stop must leave the branch waiting")
	require.True(t, coord.IsSessionBranch(launch.branchID))
	info, ok := coord.background.get(launch.parentID, launch.agentID)
	require.True(t, ok)
	require.Equal(t, tools.BackgroundAgentRunning, info.Status)
	require.False(t, coord.notices.Has(launch.parentID), "a refused stop must not queue a notice")

	require.True(t, coord.AbandonBranch(launch.branchID))
	launch.awaitNotice(t, coord)

	finished := runBackgroundTool(t, coord.agentStopTool(), launch.parentID, input)
	require.False(t, finished.IsError)
	require.Contains(t, finished.Content, "is not running")
}

// The branch is forked and registered before the receipt is returned, so
// cancelling the call afterwards must still hand the model its ID.
func TestLaunchBackgroundBranchReceiptSurvivesTheCallBeingCancelled(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	seen := make(chan string, 1)
	callCtx, endCall := context.WithCancel(t.Context())
	launch := launchTestBackgroundBranchUnder(t, callCtx, coord, parent.ID, "call-1", seen)
	requireBranchStarted(t, seen)

	endCall()
	resp, err := launch.result.Deliver(callCtx)

	require.NoError(t, err, "the fork happened, so the call must not be recorded as canceled")
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, launch.agentID)
	require.True(t, coord.branches.Waiting(launch.branchID))
}

func TestCancelParentLeavesBackgroundBranchWaiting(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	seen := make(chan string, 1)
	launch := launchTestBackgroundBranch(t, coord, "call-1", seen)
	requireBranchStarted(t, seen)

	coord.Cancel(launch.parentID)

	require.True(t, coord.branches.Waiting(launch.branchID),
		"cancelling the parent's turn must leave a background branch waiting")
	require.False(t, coord.notices.Has(launch.parentID))
}

func TestParentBranchEndingStopsItsBackgroundChildBranch(t *testing.T) {
	tests := []struct {
		name string
		end  func(t *testing.T, coord *coordinator, parentBranchID string)
	}{
		{
			name: "merged",
			end: func(t *testing.T, coord *coordinator, parentBranchID string) {
				require.True(t, coord.branches.Signal(parentBranchID, branchOutcome{Merged: true, Payload: "outer done"}))
			},
		},
		{
			name: "abandoned",
			end: func(t *testing.T, coord *coordinator, parentBranchID string) {
				require.True(t, coord.AbandonBranch(parentBranchID))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			coord := newBackgroundTestCoordinator(t)
			root, err := coord.sessions.Create(t.Context(), "Root")
			require.NoError(t, err)
			forking, err := coord.messages.Create(t.Context(), root.ID, message.CreateMessageParams{Role: message.Assistant})
			require.NoError(t, err)

			outerSeen := make(chan string, 1)
			outerAgent, outerResolved := newMockAgent(t, "mock", 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
				outerSeen <- call.Prompt
				return agentResultWithText("outer"), nil
			})

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				coord.runBranchAgent(t.Context(), branchParams(outerAgent, outerResolved, root.ID, forking.ID))
			}()

			requireBranchStarted(t, outerSeen)
			outerBranchID := requireBranchSession(t, coord, root.ID)

			innerSeen := make(chan string, 1)
			child := launchTestBackgroundBranchFrom(t, coord, outerBranchID, "call-inner", innerSeen)
			require.False(t, child.response.IsError)
			requireBranchStarted(t, innerSeen)
			require.True(t, coord.IsSessionBranch(child.branchID))

			tc.end(t, coord, outerBranchID)
			wg.Wait()

			require.Eventually(t, func() bool {
				return !coord.IsSessionBranch(child.branchID)
			}, 5*time.Second, 10*time.Millisecond, "ending the parent branch must stop its background child branch")
		})
	}
}

func TestBackgroundBranchInheritsDelayedTranslationsAcrossForks(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	coord.lifetime = ctx
	root, err := coord.sessions.Create(ctx, "root")
	require.NoError(t, err)
	reply, err := coord.messages.Create(ctx, root.ID, message.CreateMessageParams{
		Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "answer"}},
	})
	require.NoError(t, err)
	gate := make(chan struct{})
	coord.translations.enqueue(ctx, root.ID, reply.ID, func(ctx context.Context) string {
		select {
		case <-gate:
			return "回答"
		case <-ctx.Done():
			return ""
		}
	})
	writer := sessionAgent{messages: coord.messages}
	parent := root.ID
	for _, callID := range []string{"outer", "inner"} {
		seen := make(chan string, 1)
		launch := launchTestBackgroundBranchUnder(t, ctx, coord, parent, callID, seen)
		require.False(t, launch.response.IsError, launch.response.Content)
		parent = launch.branchID
		_, err = writer.createUserMessage(ctx, SessionAgentCall{SessionID: parent, Prompt: requireBranchStarted(t, seen)})
		require.NoError(t, err)
		_, err = writer.createUserMessage(ctx, SessionAgentCall{SessionID: parent, Prompt: callID, typed: true})
		require.NoError(t, err)
	}
	close(gate)
	require.NoError(t, coord.WaitForTranslations(ctx, parent))
	msgs, err := coord.messages.List(ctx, parent)
	require.NoError(t, err)
	require.Equal(t, "回答", msgs[0].Translation)
	tr, _ := coord.newTranslator()
	history, _, err := tr.loadHistory(ctx, translationRequest{sessionID: parent}, defaultTranslationWindow, 0)
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Equal(t, fantasy.NewUserMessage(tr.render(toCommunicationLanguage, "answer")), history[0])
	require.Equal(t, fantasy.MessageRoleAssistant, history[1].Role)
	require.Equal(t, "<translation>回答</translation>", history[1].Content[0].(fantasy.TextPart).Text)
}

func TestBackgroundBranchCountsTowardSessionLimit(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)
	parent, err := coord.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	for i := range config.DefaultMaxConcurrentSubagents {
		launch := launchTestBackgroundBranchFrom(t, coord, parent.ID, fmt.Sprintf("call-%d", i), nil)
		require.False(t, launch.response.IsError, "slot %d should succeed: %s", i, launch.response.Content)
	}

	ninth := launchTestBackgroundBranchFrom(t, coord, parent.ID, "call-over", nil)
	require.True(t, ninth.response.IsError)
	require.Contains(t, ninth.response.Content, "limit 8")
	_, err = coord.sessions.Get(t.Context(), ninth.branchID)
	require.Error(t, err)
}

func TestBackgroundBranchOpeningTurnCostReachesTopLevelWhenParentBranchIsIdle(t *testing.T) {
	coord := newBackgroundTestCoordinator(t)

	top, err := coord.sessions.Create(t.Context(), "Top")
	require.NoError(t, err)
	parentBranchID := coord.sessions.CreateAgentToolSessionID("msg-branch", "call-branch")
	_, err = coord.sessions.CreateTaskSession(t.Context(), parentBranchID, top.ID, "Parent Branch")
	require.NoError(t, err)
	forking, err := coord.messages.Create(t.Context(), parentBranchID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call-bg", Name: toolnames.Agent, Input: `{"subagent_type":"plan","run_in_background":true}`, Finished: true},
		},
	})
	require.NoError(t, err)

	billed := make(chan struct{})
	agent, resolved := newMockAgent(t, "mock", 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, coord.sessions.AddCost(ctx, call.SessionID, 0.25))
		close(billed)
		return agentResultWithText("hello"), nil
	})
	resp := coord.launchBackgroundBranch(t.Context(), subAgentParams{
		Agent:          agent,
		Resolved:       resolved,
		SessionID:      parentBranchID,
		AgentMessageID: forking.ID,
		ToolCallID:     "call-bg",
		Prompt:         "plan it",
		SessionTitle:   "Child Branch",
	}, config.AgentPlan, "Child Branch").Response()
	require.False(t, resp.IsError)

	<-billed
	require.Eventually(t, func() bool {
		topAfter, err := coord.sessions.Get(t.Context(), top.ID)
		return err == nil && topAfter.Cost >= 0.24
	}, 5*time.Second, 10*time.Millisecond)

	parentAfter, err := coord.sessions.Get(t.Context(), parentBranchID)
	require.NoError(t, err)
	topAfter, err := coord.sessions.Get(t.Context(), top.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.25, parentAfter.Cost, 1e-9)
	require.InDelta(t, 0.25, topAfter.Cost, 1e-9)
}
