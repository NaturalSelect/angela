package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

const branchProviderID = "test-provider"

// branchAgent returns a mock whose run blocks until released, which is what
// a real branch does: its opening turn ends, and the session then sits
// waiting for the user rather than for anything this dispatch controls.
func idleBranchAgent(t *testing.T, seen chan<- string) (SessionAgent, resolvedAgent) {
	t.Helper()
	return newMockAgent(t, branchProviderID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		if seen != nil {
			seen <- call.Prompt
		}
		return agentResultWithText("hello"), nil
	})
}

func branchCoordinator(t *testing.T, env fakeEnv) *coordinator {
	t.Helper()
	c := newTestCoordinator(t, env, branchProviderID, config.ProviderConfig{ID: branchProviderID})
	c.interactive = true
	return c
}

func branchParams(agent SessionAgent, resolved resolvedAgent, parentID, agentMessageID string) subAgentParams {
	return subAgentParams{
		Agent:          agent,
		Resolved:       resolved,
		SessionID:      parentID,
		AgentMessageID: agentMessageID,
		ToolCallID:     "call-1",
		Prompt:         "decide with me which sessions to invalidate",
		SessionTitle:   "Pairing",
	}
}

func forkDispatchBranch(t *testing.T, model fantasy.LanguageModel, background bool) (*coordinator, forkedBranch, subAgentParams) {
	t.Helper()
	ctx := t.Context()
	c := newGateTestCoordinator(t, true)
	c.subSessions = newSubSessionTree()
	parent, err := c.sessions.Create(ctx, "Parent")
	require.NoError(t, err)
	step, err := c.messages.Create(ctx, parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)
	resolved, err := c.resolveAgent(ctx, instantiate(t, c, config.AgentPlan), 1)
	require.NoError(t, err)
	resolved.Model.Model = model
	params := branchParams(c.buildAgent(config.AgentPlan, true), resolved, parent.ID, step.ID)
	branch, err := c.forkBranch(ctx, params, background)
	require.NoError(t, err)
	t.Cleanup(func() { c.branches.Forget(branch.Session.ID) })
	return c, branch, params
}

type branchCostRead struct {
	session.Service
	onRead func()
}

func (s branchCostRead) Get(ctx context.Context, id string) (session.Session, error) {
	s.onRead()
	return s.Service.Get(ctx, id)
}

func TestAbandonBranchDuringOpeningCostRead(t *testing.T) {
	t.Parallel()
	c, branch, params := forkDispatchBranch(t, newMockLanguageModel(t), false)
	id := branch.Session.ID
	sa := params.Agent.(*sessionAgent)
	c.sessions = branchCostRead{c.sessions, sync.OnceFunc(func() {
		require.False(t, sa.IsSessionBusy(id))
		require.True(t, c.AbandonBranch(id))
		require.True(t, sa.hasPendingCancel(id), "the executor must already know about the opening")
	})}
	out, ok := c.awaitBranch(t.Context(), branch, params)
	require.True(t, ok)
	require.Equal(t, branchAbandonedMessage, out.Payload)
	require.Zero(t, sa.acceptedCount(id))
	require.False(t, sa.hasPendingCancel(id))
	msgs, err := c.messages.List(t.Context(), id)
	require.NoError(t, err)
	require.Empty(t, msgs)
}

// NOTE: Observing Done puts the follow-up at the registration barrier.
type branchWaitContext struct {
	context.Context
	waiting func()
}

func (ctx branchWaitContext) Done() <-chan struct{} {
	ctx.waiting()
	return ctx.Context.Done()
}

func TestBranchFollowUpWaitsForOpeningRegistrationNotCompletion(t *testing.T) {
	t.Parallel()
	model := newStagedStreamModel(1)
	c, branch, params := forkDispatchBranch(t, model, true)
	id := branch.Session.ID
	require.True(t, c.IsSessionBranch(id))
	require.Equal(t, 1, params.Agent.(*sessionAgent).acceptedCount(id))

	// NOTE: A run ID keeps the follow-up out of the opening step.
	waiting := make(chan struct{})
	ctx := branchWaitContext{WithRunID(t.Context(), "second"), sync.OnceFunc(func() { close(waiting) })}
	followUp := make(chan error, 1)
	go func() {
		_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: "follow-up"})
		followUp <- err
	}()
	awaitScheduling(t, waiting)
	require.False(t, c.IsSessionBusy(id))

	release := sync.OnceFunc(func() { close(model.gates[0]) })
	defer release()
	opening := make(chan error, 1)
	go func() { opening <- c.startBranchTurn(t.Context(), branch, params) }()
	awaitScheduling(t, model.entered[0])
	require.NoError(t, awaitScheduling(t, followUp))
	require.True(t, c.IsSessionBusy(id))
	require.Equal(t, []message.QueuedPrompt{{Prompt: "follow-up"}}, c.TakeQueuedPrompts(id))
	msgs, err := c.messages.List(t.Context(), id)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(msgs), 2)
	require.Contains(t, msgs[len(msgs)-2].Content().Text, params.Prompt)
	release()
	require.NoError(t, awaitScheduling(t, opening))
}

// NOTE: Terminate after setup but before the executor takes its lock.
type delayedBranchExecutor struct {
	SessionAgent
	entered chan struct{}
	resume  chan struct{}
}

func (a *delayedBranchExecutor) Run(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	close(a.entered)
	<-a.resume
	call.Agent.Model.Model = fastModel{}
	return a.SessionAgent.Run(ctx, call)
}

func TestBranchPromptRejectedAtDispatchAfterTermination(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"merge", "abandon", "forget"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			c := newGateTestCoordinator(t, true)
			id := persistedChildSession(t, c, config.AgentPlan)
			c.branches.Register(id, "parent")
			sa := c.buildAgent(config.AgentPlan, true).(*sessionAgent)
			exec := &delayedBranchExecutor{sa, make(chan struct{}), make(chan struct{})}
			c.registerSubagentRoute(id, config.AgentPlan, exec)
			slot := new(DispatchOrder).Reserve(id)
			defer slot.Release()
			ctx := slot.Wait(t.Context())
			done := make(chan error, 1)
			go func() {
				if end == "abandon" {
					result := <-c.Submit(ctx, c.BeginAccepted(ctx, id), id, "unsent")
					done <- result.Err
					return
				}
				_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: "unsent"})
				done <- err
			}()
			awaitScheduling(t, exec.entered)
			switch end {
			case "merge":
				require.True(t, (&mergeTool{c: c}).apply(id, "proposal").Response().StopTurn)
			case "abandon":
				require.True(t, c.AbandonBranch(id))
			case "forget":
				c.branches.Forget(id)
			}
			close(exec.resume)
			require.ErrorIs(t, awaitScheduling(t, done), ErrBranchNotReady)
			require.False(t, slot.Registered())
			require.Zero(t, sa.acceptedCount(id))
			require.Zero(t, sa.QueuedPrompts(id))
			msgs, err := c.messages.List(ctx, id)
			require.NoError(t, err)
			require.Empty(t, msgs)
		})
	}
}

func TestBranchPromptRequiresALiveReadyWaiter(t *testing.T) {
	t.Parallel()
	c := newGateTestCoordinator(t, true)
	id := persistedChildSession(t, c, config.AgentPlan)
	prompt := message.QueuedPrompt{Prompt: "unsent"}
	_, err := c.Run(t.Context(), id, prompt)
	require.ErrorIs(t, err, ErrBranchNotReady, "a persisted branch has no waiter after restart")
	c.branches.register(id, "parent", func() {})
	_, err = c.Run(t.Context(), id, prompt)
	require.ErrorIs(t, err, ErrBranchNotReady, "a preparing branch cannot accept prompts")
	require.True(t, c.AbandonBranch(id))
	_, err = c.Run(t.Context(), id, prompt)
	require.ErrorIs(t, err, ErrBranchNotReady)
}

func TestBranchAdmissionLeavesNormalSessionsAndSubagentsAlone(t *testing.T) {
	t.Parallel()
	c := newGateTestCoordinator(t, true)
	id := persistedChildSession(t, c, config.AgentExplore)
	child, err := c.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	run := func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText(call.Agent.ID), nil
	}
	c.rootExecutor = newMockSessionAgent(t, config.AgentCoder, run)
	c.registerSubagentRoute(id, config.AgentExplore, newMockSessionAgent(t, config.AgentExplore, run))
	for sessionID, agentID := range map[string]string{child.ParentSessionID: config.AgentCoder, id: config.AgentExplore} {
		result, err := c.Run(t.Context(), sessionID, message.QueuedPrompt{Prompt: "continue"})
		require.NoError(t, err)
		require.Equal(t, agentID, ResponseText(result))
	}
}

// TestRunBranchAgentForkBoundary pins what the branch inherits. It must see
// the conversation as it stood when the fork was requested, then the step
// that made the call with a placeholder answering each of its calls, and
// nothing after: a sibling's real result belongs to a call the branch never
// answers, and what comes after it is the parent's own to write.
func TestRunBranchAgentForkBoundary(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Refactor the auth layer")
	require.NoError(t, err)

	first, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.User})
	require.NoError(t, err)
	second, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	// The forking step: some words, the call that forks the branch and a
	// sibling call made in the same step. The branch's own call ID is the
	// one branchParams dispatches with. The step is unfinished, as it is
	// while its tools run.
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)
	forking.Parts = []message.ContentPart{
		message.TextContent{Text: "Let me hand this to you."},
		message.ToolCall{ID: "call-1", Name: toolnames.Agent, Input: `{"subagent_type":"pairing"}`, Finished: true},
		message.ToolCall{ID: "call-sibling", Name: toolnames.Agent, Input: `{"subagent_type":"explore"}`, Finished: true},
	}
	require.NoError(t, env.messages.Update(t.Context(), forking))
	c.lifetime = t.Context()
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	c.translations.enqueue(c.lifetime, parent.ID, forking.ID, func(context.Context) string {
		<-gate
		assert.NoError(t, env.messages.SetTranslation(t.Context(), forking.ID, "交给你了。"))
		return "交给你了。"
	})

	// A parallel sibling's result, landing after the fork point.
	sibling, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call-sibling", Name: toolnames.Agent, Content: "real sibling output"}},
	})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	go func() {
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID))
	}()

	prompt := requireBranchStarted(t, seen)
	require.Contains(t, prompt, "decide with me which sessions to invalidate")
	require.Contains(t, prompt, "Refactor the auth layer",
		"the fork prompt must name the conversation it came from")

	branchID := requireBranchSession(t, c, parent.ID)
	release()
	require.NoError(t, c.WaitForTranslations(t.Context(), branchID))
	msgs, err := env.messages.List(t.Context(), branchID)
	require.NoError(t, err)

	// The two messages that preceded the fork, the forking step and the
	// placeholders. The opening turn's own message is absent because the
	// agent here is a mock and never writes one; what it was asked is
	// asserted through the prompt above.
	require.Len(t, msgs, 4)
	for _, m := range msgs {
		require.NotEqual(t, forking.ID, m.ID, "copied messages must get fresh IDs")
		require.NotEqual(t, sibling.ID, m.ID, "a message after the fork point must not be copied")
		require.NotEqual(t, first.ID, m.ID, "copied messages must get fresh IDs")
		require.NotEqual(t, second.ID, m.ID, "copied messages must get fresh IDs")
	}
	require.Equal(t, message.User, msgs[0].Role)
	require.Equal(t, message.Assistant, msgs[1].Role)

	step := msgs[2]
	require.Equal(t, message.Assistant, step.Role)
	require.Equal(t, "Let me hand this to you.", step.Content().Text)
	require.Equal(t, "交给你了。", step.DisplayText(true))
	require.Len(t, step.ToolCalls(), 2)
	require.Equal(t, message.FinishReasonToolUse, step.FinishReason(),
		"the copied step must not look like it is still streaming")

	placeholders := msgs[3]
	require.Equal(t, message.Tool, placeholders.Role)
	results := placeholders.ToolResults()
	require.Len(t, results, 2, "every call in the step needs an answer")
	for _, result := range results {
		require.False(t, result.IsError, "a placeholder is not a failure")
		require.True(t, tools.ParseAgentResponseMetadata(result.Metadata).ForkPlaceholder)
		require.NotContains(t, result.Content, "real sibling output")
	}
	require.Equal(t, "call-1", results[0].ToolCallID)
	require.Equal(t, forkSelfPlaceholder, results[0].Content)
	require.Equal(t, "call-sibling", results[1].ToolCallID)
	require.Equal(t, forkSiblingPlaceholder, results[1].Content)

	// The last inherited message is the branch's starting point, so undo
	// can tell where the parent's history ends and the branch's own begins.
	branch, err := env.sessions.Get(t.Context(), branchID)
	require.NoError(t, err)
	require.Equal(t, placeholders.ID, branch.BaseMessageID)
}

// A forking step that has no tool call to answer cannot have dispatched the
// branch, so it is left out rather than copied as a bare unfinished message.
func TestRunBranchAgentSkipsAForkingStepWithoutToolCalls(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	_, err = env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.User})
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	go func() {
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID))
	}()

	requireBranchStarted(t, seen)
	msgs, err := env.messages.List(t.Context(), requireBranchSession(t, c, parent.ID))
	require.NoError(t, err)
	require.Len(t, msgs, 1, "only what preceded the fork is copied")
}

// TestRunBranchAgentForkBoundaryAfterCompaction pins the same boundary as
// TestRunBranchAgentForkBoundary, but for a parent that was compacted
// first. The parent's own turns never see anything before its summary, so
// a branch forked from it must not either — only the summary and what
// came after it, both here and once the branch is running turns of its
// own.
func TestRunBranchAgentForkBoundaryAfterCompaction(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Refactor the auth layer")
	require.NoError(t, err)

	stale, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.User})
	require.NoError(t, err)

	summary, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{
		Role:             message.Assistant,
		IsSummaryMessage: true,
	})
	require.NoError(t, err)

	parent.SummaryMessageID = summary.ID
	parent, err = env.sessions.Save(t.Context(), parent)
	require.NoError(t, err)

	afterSummary, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.User})
	require.NoError(t, err)

	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	go func() {
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID))
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)

	msgs, err := env.messages.List(t.Context(), branchID)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "only the summary and what came after it should be copied")
	for _, m := range msgs {
		require.NotEqual(t, stale.ID, m.ID, "history before the summary must not be copied")
	}
	require.True(t, msgs[0].IsSummaryMessage, "the copy's first message must still be marked as the summary")
	require.Equal(t, afterSummary.Content(), msgs[1].Content())

	branchSession, err := env.sessions.Get(t.Context(), branchID)
	require.NoError(t, err)
	require.Equal(t, msgs[0].ID, branchSession.SummaryMessageID,
		"the branch must inherit the summary boundary so its own turns trim the same way")
}

func requireBranchStarted(t *testing.T, seen <-chan string) string {
	t.Helper()
	select {
	case prompt := <-seen:
		return prompt
	case <-time.After(5 * time.Second):
		t.Fatal("the branch never ran its opening turn")
		return ""
	}
}

func requireBranchSession(t *testing.T, c *coordinator, parentID string) string {
	t.Helper()
	return requireBranchSessions(t, c, parentID, 1)[0]
}

// NOTE: Registration precedes setup. Tests that need the opening turn must
// also wait for the agent to run.
func requireBranchSessions(t *testing.T, c *coordinator, parentID string, want int) []string {
	t.Helper()
	for range 100 {
		if ids := c.branches.branchesOf(parentID); len(ids) >= want {
			return ids
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the parent never registered %d branches", want)
	return nil
}

// Forking several branches at once is what lets the user hold alternative
// directions apart and resolve each on its own, so both dispatches have to
// land: one dropped for having lost the race would leave the model suspended
// on a call nothing can resolve, since the branch it waits on never existed.
func TestParallelBranchDispatchesBothLand(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 2)
	agent, resolved := idleBranchAgent(t, seen)

	responses := make(chan fantasy.ToolResponse, 2)
	start := make(chan struct{})
	for _, callID := range []string{"call-1", "call-2"} {
		go func() {
			<-start
			if refusal := c.branchForkRefusal(config.Agent{Mode: config.AgentModePrimary}, 0); refusal != "" {
				t.Errorf("a parallel branch dispatch was refused: %s", refusal)
				return
			}
			p := branchParams(agent, resolved, parent.ID, forking.ID)
			p.ToolCallID = callID
			resp := c.runBranchAgent(t.Context(), p).Response()
			if resp.IsError {
				t.Errorf("branch dispatch failed: %s", resp.Content)
				return
			}
			responses <- resp
		}()
	}
	close(start)

	requireBranchStarted(t, seen)
	requireBranchStarted(t, seen)

	branches := requireBranchSessions(t, c, parent.ID, 2)
	require.Len(t, branches, 2, "each call must fork its own session")

	// Resolved separately, because each suspended call is waiting on its
	// own rendezvous: a summary must reach the dispatch that forked it
	// rather than whichever one happens to be listening.
	want := make([]string, 0, 2)
	for _, id := range branches {
		payload := "summary of " + id
		want = append(want, payload)
		require.True(t, c.branches.Signal(id, branchOutcome{Merged: true, Payload: payload}))
	}

	got := []string{
		requireBranchResponse(t, responses).Content,
		requireBranchResponse(t, responses).Content,
	}
	require.ElementsMatch(t, want, got)
}

func requireBranchResponse(t *testing.T, responses <-chan fantasy.ToolResponse) fantasy.ToolResponse {
	t.Helper()
	select {
	case resp := <-responses:
		return resp
	case <-time.After(5 * time.Second):
		t.Fatal("a merged branch never resolved its dispatch")
		return fantasy.ToolResponse{}
	}
}

// A merge is what the suspended call has been waiting for, and the summary
// crosses back verbatim.
func TestRunBranchAgentReturnsTheMergedSummary(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)
	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "invalidate all but the current"}))

	wg.Wait()
	require.False(t, resp.IsError)
	require.Equal(t, "invalidate all but the current", resp.Content)
}

// The opening turn reads the whole inherited history, so it is usually the
// costliest turn a branch runs. It starts outside the session path that
// rolls cost up, so runBranchAgent has to bill it to the parent itself.
func TestRunBranchAgentBillsTheOpeningTurnToTheParent(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := newMockAgent(t, branchProviderID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, env.sessions.AddCost(ctx, call.SessionID, 0.75))
		seen <- call.Prompt
		return agentResultWithText("hello"), nil
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID))
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)
	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()

	updatedParent, err := env.sessions.Get(t.Context(), parent.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.75, updatedParent.Cost, 1e-9, "the opening turn's cost never reached the parent")
}

// A sub-agent that forks a branch rolls its whole total up to the root
// when it finishes, the branch's opening turn included. Billing that turn
// to every ancestor as well would count it at the root twice.
func TestRunBranchAgentBillsTheOpeningTurnOnlyToItsDirectParent(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	root, err := env.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)
	subID := env.sessions.CreateAgentToolSessionID("msg-0", "call-0")
	sub, err := env.sessions.CreateTaskSession(t.Context(), subID, root.ID, "Sub-agent")
	require.NoError(t, err)
	require.NoError(t, c.beginCostWindow(t.Context(), sub.ID))
	forking, err := env.messages.Create(t.Context(), sub.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := newMockAgent(t, branchProviderID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, env.sessions.AddCost(ctx, call.SessionID, 0.75))
		seen <- call.Prompt
		return agentResultWithText("hello"), nil
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, sub.ID, forking.ID))
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, sub.ID)
	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()

	// The sub-agent finishing is what carries its total up to the root.
	require.NoError(t, c.updateParentSessionCost(t.Context(), sub.ID, root.ID))

	updatedSub, err := env.sessions.Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.75, updatedSub.Cost, 1e-9, "the opening turn's cost never reached its direct parent")

	updatedRoot, err := env.sessions.Get(t.Context(), root.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.75, updatedRoot.Cost, 1e-9, "the opening turn was billed to the root more than once")
}

// A branch is easy to miss when a sub-agent forks it in the background
// rather than in front of the user, so runBranchAgent announces every
// branch it creates — including one forked from the top-level session
// — and leaves it to the subscriber to decide whether that fork is
// already visible on screen.
func TestRunBranchAgentPublishesBranchForked(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	c.notify = broker

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	events := broker.Subscribe(subCtx)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID))
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)

	notification := recvNotification(t, events)
	require.Equal(t, notify.TypeBranchForked, notification.Type)
	require.Equal(t, branchID, notification.SessionID)
	require.Equal(t, "Pairing", notification.SessionTitle)

	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
}

// Abandoning is not merging: the caller has to be able to tell that no
// result was approved, and its turn ends rather than looping on a branch
// that no longer exists. /abort reaches this through AbandonBranch, not
// Cancel, which spares an idle branch on purpose.
func TestRunBranchAgentReportsAbandonment(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)

	require.True(t, c.AbandonBranch(branchID))

	wg.Wait()
	require.True(t, resp.IsError)
	require.True(t, resp.StopTurn, "an abandoned branch must not leave the caller retrying")
	require.Contains(t, resp.Content, "ended this branch")
}

// A cancel racing an idle branch must not read as "give this up": the
// TUI's own busy check runs off a cache that can lag the turn actually
// finishing, and if Cancel treated an idle branch as abandoned, that lag
// alone would orphan a branch the user only meant to interrupt. A branch
// only ever ends three ways — a successful merge, an explicit
// AbandonBranch, or its parent's own cancel — and this Cancel call,
// aimed at the branch itself rather than its parent, is none of those.
func TestCancelOnAnIdleBranchDoesNotAbandonIt(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := newMockAgent(t, branchProviderID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		seen <- call.Prompt
		return agentResultWithText("hello"), nil
	})

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)
	require.False(t, c.IsSessionBusy(branchID), "the fixture must present an idle branch")
	require.ErrorContains(t, c.CheckExecutionIdle(), "active branches")

	// Falls through to the ordinary interrupt path, same as any other
	// session; on the real agent that is a no-op with nothing active to
	// cancel. What matters here is what it must not do.
	c.Cancel(branchID)
	require.True(t, c.branches.Waiting(branchID),
		"an idle branch must survive a cancel aimed at itself; ending it takes a merge, AbandonBranch, or its parent's own cancel")

	// Still suspended, so it takes an explicit outcome to unblock the
	// dispatch and let the goroutine finish.
	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
	require.Equal(t, "done", resp.Content)
}

// busyBranchFixture is a branch whose opening turn has started and not
// finished, with the parent's dispatch still suspended on it. That is the
// state the two abandonment gestures have to be told apart in.
type busyBranchFixture struct {
	c        *coordinator
	agent    *mockSessionAgent
	parentID string
	branchID string
	release  chan struct{}
	resp     fantasy.ToolResponse
	wg       sync.WaitGroup
}

// forkBusyBranch drives a dispatch up to the point where the branch is
// registered and its opening turn is mid-flight. turnErr is what that turn
// eventually fails with, which is how a test can race a startup failure
// against an outcome the user already chose.
func forkBusyBranch(t *testing.T, turnErr error) *busyBranchFixture {
	t.Helper()

	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	f := &busyBranchFixture{c: c, parentID: parent.ID, release: make(chan struct{})}

	// The turn ends on release rather than on ctx: mockSessionAgent.Cancel
	// only records the call, so a turn waiting to be cancelled for real
	// would never return and its goroutine would leak.
	agent, resolved := newMockAgent(t, branchProviderID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		seen <- call.Prompt
		<-f.release
		if turnErr != nil {
			return nil, turnErr
		}
		return agentResultWithText("hello"), nil
	})
	agent.busy = true
	f.agent = agent

	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		f.resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	f.branchID = requireBranchSession(t, c, parent.ID)
	require.True(t, c.branches.Waiting(f.branchID))
	require.True(t, c.IsSessionBusy(f.branchID),
		"the fixture must present a branch that is still generating")
	return f
}

// finish releases the opening turn and reports what the parent's suspended
// dispatch resolved to. The branch must already be resolved, or there is
// nothing for that dispatch to wake on.
func (f *busyBranchFixture) finish(t *testing.T) fantasy.ToolResponse {
	t.Helper()
	close(f.release)
	f.wg.Wait()
	return f.resp
}

// Abandoning by name has to land on a branch that is still generating.
// Cancel spares one on purpose, which left the gesture half-applied: the
// view returned to the parent while the branch stayed live and the parent
// stayed suspended, with nothing on screen to say so.
func TestAbandonBranchGivesUpABusyBranch(t *testing.T) {
	f := forkBusyBranch(t, nil)

	require.True(t, f.c.AbandonBranch(f.branchID))
	require.False(t, f.c.branches.Waiting(f.branchID),
		"the parent must no longer be suspended on a branch the user gave up")
	require.Equal(t, []string{f.branchID}, f.agent.cancelled,
		"the branch must stop working for a result nobody will read")

	resp := f.finish(t)
	require.True(t, resp.IsError)
	require.True(t, resp.StopTurn, "an abandoned branch must not leave the caller retrying")
	require.Contains(t, resp.Content, "ended this branch")
}

// The cancelled turn fails on its way out, but it never touches the
// rendezvous: only a merge or an AbandonBranch resolves a branch through
// Signal — a parent's own cancel ends one without going through Signal at
// all — so the abandonment the user already chose is what the parent sees
// regardless of what the interrupted turn goes on to return.
func TestAbandonBranchOutlivesTheCancelledTurnsFailure(t *testing.T) {
	f := forkBusyBranch(t, context.DeadlineExceeded)

	require.True(t, f.c.AbandonBranch(f.branchID))

	resp := f.finish(t)
	require.Contains(t, resp.Content, "ended this branch")
	require.NotContains(t, resp.Content, "could not be started",
		"the turn's own failure must not overwrite the outcome the user chose")
}

// A session that is not a branch has nothing to abandon, and must not have
// its run torn down on the way to finding that out.
func TestAbandonBranchLeavesAnOrdinarySessionAlone(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	c := branchCoordinator(t, env)

	require.False(t, c.AbandonBranch("nobody"))
}

// A branch does not consume the delegation budget, so it can fork a branch
// of its own exactly like a top-level conversation can. Abandoning the
// outer one must reach the inner one too: once the outer branch is gone,
// nothing else is left to resolve whatever it forked, and the nested
// branch would otherwise wait forever on a parent that no longer exists.
func TestAbandonBranchCascadesToNestedBranches(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	outerSeen := make(chan string, 1)
	outerAgent, outerResolved := idleBranchAgent(t, outerSeen)
	go func() {
		c.runBranchAgent(t.Context(), branchParams(outerAgent, outerResolved, parent.ID, forking.ID))
	}()
	requireBranchStarted(t, outerSeen)
	outerID := requireBranchSession(t, c, parent.ID)

	nestedForking, err := env.messages.Create(t.Context(), outerID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	innerSeen := make(chan string, 1)
	innerAgent, innerResolved := newMockAgent(t, branchProviderID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		innerSeen <- call.Prompt
		return agentResultWithText("hello"), nil
	})
	go func() {
		c.runBranchAgent(t.Context(), branchParams(innerAgent, innerResolved, outerID, nestedForking.ID))
	}()
	requireBranchStarted(t, innerSeen)
	innerID := requireBranchSession(t, c, outerID)
	require.True(t, c.branches.Waiting(innerID))

	require.True(t, c.AbandonBranch(outerID))
	require.False(t, c.branches.Waiting(outerID), "the outer branch must be resolved")
	require.False(t, c.branches.Waiting(innerID),
		"a branch nested under an abandoned branch must not be left dangling with no one left to resolve it")
	require.Equal(t, []string{innerID}, innerAgent.cancelled,
		"the nested branch must stop working for a result nobody will read")
}

// The escape gesture keeps its own meaning on a busy branch: it interrupts
// the turn and leaves the branch itself alive, which is what lets the user
// stop it mid-thought and redirect it. Only the named command gives up the
// branch as well.
func TestCancelOnABusyBranchStillOnlyInterruptsTheTurn(t *testing.T) {
	f := forkBusyBranch(t, nil)

	f.c.Cancel(f.branchID)
	require.True(t, f.c.branches.Waiting(f.branchID),
		"a busy branch must survive a cancel so the user can redirect it")
	require.Equal(t, []string{f.branchID}, f.agent.cancelled,
		"the turn itself must still be interrupted")

	// Still suspended, so the branch has to be resolved explicitly before
	// the dispatch has anything to wake on.
	require.True(t, f.c.branches.Signal(f.branchID, branchOutcome{Merged: true, Payload: "done"}))
	require.Equal(t, "done", f.finish(t).Content)
}

// A cancel that lands on the parent while it is suspended on a branch must
// leave that branch alone rather than treat "nothing of the parent's own is
// running" as "give up what it is waiting on". The parent looks busy for
// the whole time its tool call is outstanding — including before the
// branch has produced even its first response — so this is exactly what
// pressing escape there used to hit by accident, abandoning a branch
// nobody had asked to give up. Only /abort may end it; this fixture's
// branch is idle by the time the cancel lands, so the companion test
// TestCancelOnTheParentInterruptsABusyBranch covers the busy case, where
// the cancel still has to do something.
func TestCancelOnTheParentDoesNotAbandonTheBranch(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)
	// Cancel resolves a plain top-level session like the parent through
	// rootExecutor, which the other fixtures here never need.
	c.rootExecutor = newMockSessionAgent(t, "coder", nil)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)

	c.Cancel(parent.ID)
	require.True(t, c.branches.Waiting(branchID),
		"cancelling the parent must not give up a branch it is waiting on")

	// Still suspended, so it takes an explicit outcome to unblock the
	// dispatch and let the goroutine finish.
	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
	require.Equal(t, "done", resp.Content)
}

// A parent suspended on a branch has nothing of its own running, so its
// cancel has to reach through and interrupt the branch's turn instead —
// the same interrupt the user would get by cancelling the branch directly
// — or escape pressed after switching back to look at the parent (see
// docs/agents/README.md's session-switcher note) would silently do
// nothing to the branch still running behind it. It still must not
// abandon the branch: that outcome belongs to /abort alone.
func TestCancelOnTheParentInterruptsABusyBranch(t *testing.T) {
	f := forkBusyBranch(t, nil)
	// Cancel resolves a plain top-level session like the parent through
	// rootExecutor, which the other fixtures here never need.
	f.c.rootExecutor = newMockSessionAgent(t, "coder", nil)

	f.c.Cancel(f.parentID)
	require.True(t, f.c.branches.Waiting(f.branchID),
		"cancelling the parent must not give up a branch it is waiting on")
	require.Equal(t, []string{f.branchID}, f.agent.cancelled,
		"cancelling the parent must reach through and interrupt the branch's turn")

	// Still suspended, so it takes an explicit outcome to unblock the
	// dispatch and let the goroutine finish.
	require.True(t, f.c.branches.Signal(f.branchID, branchOutcome{Merged: true, Payload: "done"}))
	require.Equal(t, "done", f.finish(t).Content)
}

// The reach-through cannot stop at one hop: a branch suspended on a fork
// of its own has nothing of its own running either, the same way the
// parent above it does not, so cancelling all the way from the root must
// still reach a branch two forks down. Otherwise switching back to the
// root and pressing escape would silently do nothing to it, the same gap
// TestCancelOnTheParentInterruptsABusyBranch closes for a single fork.
func TestCancelOnTheRootInterruptsANestedBusyBranch(t *testing.T) {
	f := forkBusyBranch(t, nil)
	// Cancel resolves a plain top-level session like the root through
	// rootExecutor, which the other fixtures here never need.
	f.c.rootExecutor = newMockSessionAgent(t, "coder", nil)

	nestedForking, err := f.c.messages.Create(t.Context(), f.branchID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	innerSeen := make(chan string, 1)
	innerRelease := make(chan struct{})
	innerAgent, innerResolved := newMockAgent(t, branchProviderID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		innerSeen <- call.Prompt
		<-innerRelease
		return agentResultWithText("hello"), nil
	})
	innerAgent.busy = true

	var innerResp fantasy.ToolResponse
	var innerWG sync.WaitGroup
	innerWG.Add(1)
	go func() {
		defer innerWG.Done()
		innerResp = f.c.runBranchAgent(t.Context(), branchParams(innerAgent, innerResolved, f.branchID, nestedForking.ID)).Response()
	}()
	requireBranchStarted(t, innerSeen)
	innerID := requireBranchSession(t, f.c, f.branchID)

	f.c.Cancel(f.parentID)
	require.True(t, f.c.branches.Waiting(f.branchID), "cancelling the root must not give up the outer branch")
	require.True(t, f.c.branches.Waiting(innerID), "cancelling the root must not give up a branch nested two forks down")
	require.Equal(t, []string{f.branchID}, f.agent.cancelled,
		"cancelling the root must reach through and interrupt the outer branch's turn")
	require.Equal(t, []string{innerID}, innerAgent.cancelled,
		"cancelling the root must also reach a branch the outer one forked in turn")

	require.True(t, f.c.branches.Signal(innerID, branchOutcome{Merged: true, Payload: "inner done"}))
	close(innerRelease)
	innerWG.Wait()
	require.Equal(t, "inner done", innerResp.Content)

	require.True(t, f.c.branches.Signal(f.branchID, branchOutcome{Merged: true, Payload: "outer done"}))
	require.Equal(t, "outer done", f.finish(t).Content)
}

// A cancel that names neither a branch nor a suspended conversation must be
// left entirely to the pre-existing path.
func TestCancelOnAnOrdinarySessionIsUnchanged(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	c := branchCoordinator(t, env)
	c.rootExecutor = newMockSessionAgent(t, "coder", nil)

	c.Cancel("nobody")

	// And a live branch does not make its neighbours look like one.
	c.branches.Register("branch-1", "parent-1")
	c.Cancel("unrelated")
	require.True(t, c.branches.Waiting("branch-1"))
}

// A generic failure on the opening turn lands the same way a cancellation
// or a transport error does: a branch only ever ends three ways — a
// successful merge, an explicit AbandonBranch, or its parent's own
// cancel — and a generic failure is none of those, so the branch is left
// alive and idle for the user to see the failure in its own history and
// decide what to do about it.
func TestRunBranchAgentSurvivesAGenericOpeningTurnFailure(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := newMockAgent(t, branchProviderID, 4096,
		func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			seen <- call.Prompt
			return nil, context.DeadlineExceeded
		})

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)
	require.True(t, c.branches.Waiting(branchID),
		"a generic failure on the opening turn must leave the branch alive, not report it as failed to start")

	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
	require.Equal(t, "done", resp.Content)
}

// Interrupting the opening turn must land exactly where interrupting any
// later one does: the branch survives, idle, waiting for the user. Before
// this, any error out of that turn — cancellation included — was reported
// as "could not be started" and ended the branch, so escaping out of a
// branch's first response abandoned it under an outcome nobody had chosen.
func TestRunBranchAgentSurvivesACancelledOpeningTurn(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := newMockAgent(t, branchProviderID, 4096,
		func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			seen <- call.Prompt
			return nil, context.Canceled
		})

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)
	require.True(t, c.branches.Waiting(branchID),
		"a cancelled opening turn must leave the branch alive, not report it as failed to start")

	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
	require.Equal(t, "done", resp.Content)
}

// A transport error on the opening turn lands the same way a cancellation
// does. Fantasy already retried it and gave up by the time it reaches
// here, so all it proves is that the provider's own connection dropped
// mid-stream, not that the branch is broken. Ending it outright would
// make that call for the user instead of leaving it to AbandonBranch.
func TestRunBranchAgentSurvivesATransportErrorOnOpeningTurn(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := newMockAgent(t, branchProviderID, 4096,
		func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			seen <- call.Prompt
			return nil, errors.New("http2: connection error: PROTOCOL_ERROR")
		})

	var resp fantasy.ToolResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp = c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID)).Response()
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)
	require.True(t, c.branches.Waiting(branchID),
		"a transport error on the opening turn must leave the branch alive, not report it as failed to start")

	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
	require.Equal(t, "done", resp.Content)
}

// TestBranchDispatchRefusals covers the two ways a fork is turned down, and
// the case that looks like a third but is not. Each refusal has to explain
// itself: the model can only act on it if it says what to do instead.
// TestBranchForkRefusal covers who may fork a branch. The chain it allows is
// primary -> branch* -> subagent*, decided by the caller's own type. Each
// refusal has to explain itself: the model can only act on it if it says what
// to do instead.
func TestBranchForkRefusal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		interactive    bool
		noBranchAgents bool
		caller         config.Agent
		depth          int
		refused        []string
	}{
		{
			name:        "a headless run cannot fork",
			interactive: false,
			caller:      config.Agent{Mode: config.AgentModePrimary},
			depth:       0,
			refused:     []string{"interactive", "subagent instead"},
		},
		{
			name:        "a headless branch cannot fork either",
			interactive: false,
			caller:      config.Agent{Mode: config.AgentModeBranch},
			depth:       1,
			refused:     []string{"interactive", "subagent instead"},
		},
		{
			name:           "a front end without branches refuses even when interactive",
			interactive:    true,
			noBranchAgents: true,
			caller:         config.Agent{Mode: config.AgentModePrimary},
			depth:          0,
			refused:        []string{"front end", "subagent instead"},
		},
		{
			name:        "the top-level conversation may fork",
			interactive: true,
			caller:      config.Agent{Mode: config.AgentModePrimary},
			depth:       0,
		},
		{
			name:        "a subagent cannot fork",
			interactive: true,
			caller:      config.Agent{Mode: config.AgentModeSubagent},
			depth:       1,
			refused:     []string{"only the top-level conversation or another branch", "subagent instead"},
		},
		{
			name:        "an agent with no mode is dispatched as a subagent and cannot fork",
			interactive: true,
			caller:      config.Agent{},
			depth:       1,
			refused:     []string{"only the top-level conversation or another branch", "subagent instead"},
		},
		{
			name:        "a branch may fork",
			interactive: true,
			caller:      config.Agent{Mode: config.AgentModeBranch},
			depth:       1,
		},
		{
			name:        "a branch under a branch may fork",
			interactive: true,
			caller:      config.Agent{Mode: config.AgentModeBranch},
			depth:       2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := testEnv(t)
			c := branchCoordinator(t, env)
			c.interactive = tt.interactive
			c.noBranchAgents = tt.noBranchAgents

			refusal := strings.ToLower(c.branchForkRefusal(tt.caller, tt.depth))
			if len(tt.refused) == 0 {
				require.Empty(t, refusal)
				return
			}
			for _, want := range tt.refused {
				require.Contains(t, refusal, want)
			}
		})
	}

	t.Run("an outstanding branch does not block another", func(t *testing.T) {
		t.Parallel()

		env := testEnv(t)
		c := branchCoordinator(t, env)

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		c.branches.Register("branch-1", parent.ID)

		require.Empty(t, c.branchForkRefusal(config.Agent{Mode: config.AgentModePrimary}, 0))
	})
}

// A branch forked by another branch must still be able to prompt the user.
// Attendedness threads through the same RegisterChild chain a regular
// subagent dispatch already builds (see runBranchAgent), so being reached
// one hop further away must not make a branch auto-reject prompts as if
// it were part of a headless run.
func TestBranchForkedByBranchStaysAttended(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)

	root, err := env.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)
	outer, err := env.sessions.CreateTaskSession(t.Context(), "branch-1", root.ID, "Outer")
	require.NoError(t, err)
	env.permissions.RegisterChild(outer.ID, root.ID)

	forking, err := env.messages.Create(t.Context(), outer.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runBranchAgent(t.Context(), branchParams(agent, resolved, outer.ID, forking.ID))
	}()

	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, outer.ID)
	require.False(t, env.permissions.SessionUnattended(branchID),
		"a branch forked by a branch under an attended session must still be able to prompt the user")

	require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "done"}))
	wg.Wait()
}

// A branch hop now counts toward the delegation budget like any other hop,
// so a chain that mixes subagent and branch dispatches is bounded the same
// way a chain of only subagents would be.
func TestDispatchDepthCountsTheBranchHop(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)
	c.cfg.Config().Agents = map[string]config.Agent{
		"pairing": {ID: "pairing", Mode: config.AgentModeBranch},
		"general": {ID: "general", Mode: config.AgentModeSubagent},
	}

	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	branch, err := env.sessions.CreateTaskSession(t.Context(), "branch-1", parent.ID, "Branch")
	require.NoError(t, err)
	require.NoError(t, env.sessions.UpdateActiveAgent(t.Context(), branch.ID, config.ActiveAgentState{Agent: "pairing"}))

	sub, err := env.sessions.CreateTaskSession(t.Context(), "sub-1", branch.ID, "Sub")
	require.NoError(t, err)
	require.NoError(t, env.sessions.UpdateActiveAgent(t.Context(), sub.ID, config.ActiveAgentState{Agent: "general"}))

	require.Equal(t, 0, c.dispatchDepth(t.Context(), parent.ID))
	require.Equal(t, 1, c.dispatchDepth(t.Context(), branch.ID),
		"a branch hop costs a level like any other dispatch")
	require.Equal(t, 2, c.dispatchDepth(t.Context(), sub.ID),
		"a delegation under a branch stacks on top of the branch's own depth")
}

func TestRunBranchAgentRecordsTheBranchInTheSubSessionTree(t *testing.T) {
	startBranch := func(t *testing.T) (c *coordinator, parentID, branchID string, done <-chan tools.Result) {
		env := testEnv(t)
		c = branchCoordinator(t, env)
		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
		require.NoError(t, err)

		seen := make(chan string, 1)
		agent, resolved := idleBranchAgent(t, seen)
		result := make(chan tools.Result, 1)
		go func() {
			result <- c.runBranchAgent(t.Context(), branchParams(agent, resolved, parent.ID, forking.ID))
		}()
		requireBranchStarted(t, seen)
		return c, parent.ID, requireBranchSession(t, c, parent.ID), result
	}

	t.Run("waiting branch is running and abort stops it", func(t *testing.T) {
		c, parentID, branchID, done := startBranch(t)

		listed := c.subSessions.childrenOf(parentID)
		require.Len(t, listed, 1)
		require.Equal(t, branchID, listed[0].ID)
		require.Equal(t, tools.SubSessionKindBranch, listed[0].Kind)
		require.Equal(t, tools.SubSessionRunning, listed[0].Status)
		require.False(t, c.subSessions.stop(branchID), "a branch has no run of its own to cancel")

		require.True(t, c.AbandonBranch(branchID))
		<-done
		require.Equal(t, tools.SubSessionStopped, subSessionStatusOf(t, c, parentID, branchID))
	})

	t.Run("merged branch is completed", func(t *testing.T) {
		c, parentID, branchID, done := startBranch(t)

		require.True(t, c.branches.Signal(branchID, branchOutcome{Merged: true, Payload: "the plan"}))
		require.False(t, (<-done).Response().IsError)
		require.Equal(t, tools.SubSessionCompleted, subSessionStatusOf(t, c, parentID, branchID))
	})
}

// A branch forked from a session the user resumed after a restart hangs
// under a session the tree never saw. What runs inside the branch must
// still be counted at the root above that session.
func TestRunBranchAgentCountsItsBackgroundAgentsAtTheRootOfAResumedSession(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)
	root, err := env.sessions.Create(t.Context(), "Root")
	require.NoError(t, err)
	resumedID := c.sessions.CreateAgentToolSessionID("msg-resumed", "call-resumed")
	_, err = c.sessions.CreateTaskSession(t.Context(), resumedID, root.ID, "Resumed")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), resumedID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan tools.Result, 1)
	go func() {
		done <- c.runBranchAgent(ctx, branchParams(agent, resolved, resumedID, forking.ID))
	}()
	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, resumedID)

	addBackground(c.subSessions, "bg-1", branchID)
	require.Equal(t, 1, c.BackgroundAgentsRunning(resumedID))
	require.Equal(t, 1, c.BackgroundAgentsRunning(root.ID), "the root sees what runs below its resumed session")

	cancel()
	<-done
}

// The user pressing Esc while the parent waits on a branch is a stop they
// chose, so the sub-session list must not show it as a failure.
func TestRunBranchAgentMarksAParentCancelAsStopped(t *testing.T) {
	env := testEnv(t)
	c := branchCoordinator(t, env)
	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)
	forking, err := env.messages.Create(t.Context(), parent.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	seen := make(chan string, 1)
	agent, resolved := idleBranchAgent(t, seen)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan tools.Result, 1)
	go func() {
		done <- c.runBranchAgent(ctx, branchParams(agent, resolved, parent.ID, forking.ID))
	}()
	requireBranchStarted(t, seen)
	branchID := requireBranchSession(t, c, parent.ID)

	cancel()
	<-done
	require.Equal(t, tools.SubSessionStopped, subSessionStatusOf(t, c, parent.ID, branchID))
}
