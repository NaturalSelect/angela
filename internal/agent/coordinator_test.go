package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// mockSessionAgent pairs a gomock MockSessionAgent with the mutable state
// tests poke directly, the way the old hand-written mockSessionAgent worked.
type mockSessionAgent struct {
	*MockSessionAgent
	agentID    string
	busy       bool
	queued     []message.QueuedPrompt
	cancelled  []string
	cleared    []string
	summarized []string
	compacted  []resolvedAgent
	cancelAll  int
}

// newMockSessionAgent wires a MockSessionAgent so every SessionAgent method
// reads or updates the fields above, the way the old hand-written mock
// worked. runFunc may be nil when the test never calls Run on this agent.
func newMockSessionAgent(t *testing.T, agentID string, runFunc func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)) *mockSessionAgent {
	t.Helper()
	a := &mockSessionAgent{MockSessionAgent: NewMockSessionAgent(gomock.NewController(t)), agentID: agentID}
	a.EXPECT().Run(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		return runFunc(ctx, call)
	}).AnyTimes()
	a.EXPECT().BeginAccepted(gomock.Any()).DoAndReturn(func(sessionID string) *AcceptedRun {
		return &AcceptedRun{sessionID: sessionID}
	}).AnyTimes()
	a.EXPECT().AgentID().DoAndReturn(func() string { return a.agentID }).AnyTimes()
	a.EXPECT().Cancel(gomock.Any()).Do(func(sessionID string) { a.cancelled = append(a.cancelled, sessionID) }).AnyTimes()
	a.EXPECT().CancelAll().Do(func() { a.cancelAll++ }).AnyTimes()
	a.EXPECT().IsSessionBusy(gomock.Any()).DoAndReturn(func(string) bool { return a.busy }).AnyTimes()
	a.EXPECT().IsBusy().DoAndReturn(func() bool { return a.busy }).AnyTimes()
	a.EXPECT().QueuedPrompts(gomock.Any()).DoAndReturn(func(string) int { return len(a.queued) }).AnyTimes()
	a.EXPECT().QueuedPromptsList(gomock.Any()).DoAndReturn(func(string) []message.QueuedPrompt { return a.queued }).AnyTimes()
	a.EXPECT().ClearQueue(gomock.Any()).Do(func(sessionID string) { a.cleared = append(a.cleared, sessionID) }).AnyTimes()
	a.EXPECT().TakeQueuedPrompts(gomock.Any()).DoAndReturn(func(string) []message.QueuedPrompt {
		taken := a.queued
		a.queued = nil
		return taken
	}).AnyTimes()
	a.EXPECT().Summarize(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, sessionID string, compact resolvedAgent, _ fantasy.ProviderOptions, _ func(context.Context, *fantasy.ProviderError) error) error {
			a.summarized = append(a.summarized, sessionID)
			a.compacted = append(a.compacted, compact)
			return nil
		},
	).AnyTimes()
	return a
}

// newTestCoordinator creates a minimal coordinator for unit testing runSubAgent.
func newTestCoordinator(t *testing.T, env fakeEnv, providerID string, providerCfg config.ProviderConfig) *coordinator {
	cfg, err := config.Init(env.workingDir, "", false)
	require.NoError(t, err)
	cfg.Config().Providers.Set(providerID, providerCfg)
	return &coordinator{
		mcpClients:     env.mcpClients,
		cfg:            cfg,
		sessions:       env.sessions,
		messages:       env.messages,
		permissions:    env.permissions,
		subagents:      newSubagentRegistry(),
		branches:       newBranchController(),
		subSessions:    newSubSessionTree(),
		proposals:      tools.NewProposalStore(),
		subagentRoutes: csync.NewMap[string, subagentRoute](),
	}
}

// newMockAgent creates a mockSessionAgent plus the resolution a
// dispatch would hand it, since model and token budget now travel on
// the call rather than living on the agent.
func newMockAgent(t *testing.T, providerID string, maxTokens int64, runFunc func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)) (*mockSessionAgent, resolvedAgent) {
	t.Helper()
	model := Model{
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			DefaultMaxTokens: maxTokens,
		}},
		ModelCfg: config.SelectedModel{
			Provider: providerID,
		},
	}
	return newMockSessionAgent(t, "", runFunc),
		resolvedAgent{Model: model, MaxTokens: maxTokensFor(config.Agent{}, model)}
}

// agentResultWithText creates a minimal AgentResult with the given text response.
func agentResultWithText(text string) *fantasy.AgentResult {
	return &fantasy.AgentResult{
		Response: fantasy.Response{
			Content: fantasy.ResponseContent{
				fantasy.TextContent{Text: text},
			},
		},
	}
}

// truncatedAgentResult is a run whose last step stopped on the output token
// limit after producing text.
func truncatedAgentResult(text string) *fantasy.AgentResult {
	response := fantasy.Response{FinishReason: fantasy.FinishReasonLength}
	if text != "" {
		response.Content = fantasy.ResponseContent{fantasy.TextContent{Text: text}}
	}
	return &fantasy.AgentResult{
		Steps:    []fantasy.StepResult{{Response: response}},
		Response: response,
	}
}

func TestOutputTruncated(t *testing.T) {
	t.Parallel()

	stopped := fantasy.StepResult{Response: fantasy.Response{FinishReason: fantasy.FinishReasonStop}}
	cutOff := fantasy.StepResult{Response: fantasy.Response{FinishReason: fantasy.FinishReasonLength}}

	assert.False(t, OutputTruncated(nil))
	assert.False(t, OutputTruncated(&fantasy.AgentResult{}))
	assert.False(t, OutputTruncated(&fantasy.AgentResult{Steps: []fantasy.StepResult{stopped}}))
	assert.True(t, OutputTruncated(&fantasy.AgentResult{Steps: []fantasy.StepResult{cutOff}}))
	assert.True(t, OutputTruncated(&fantasy.AgentResult{Steps: []fantasy.StepResult{stopped, cutOff}}))
	assert.False(t, OutputTruncated(&fantasy.AgentResult{Steps: []fantasy.StepResult{cutOff, stopped}}),
		"only the last step decides: an earlier cut-off was followed by a normal finish")
}

func TestRunSubAgent(t *testing.T) {
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	t.Run("happy path", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			assert.Equal(t, "do something", call.Prompt)
			assert.Equal(t, int64(4096), call.MaxOutputTokens)
			return agentResultWithText("done"), nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "do something",
			SessionTitle:   "Test Session",
		}).Response()
		assert.Equal(t, "done", resp.Content)
		assert.False(t, resp.IsError)
	})

	t.Run("cost update failure preserves output", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return agentResultWithText("output before cost failure"), nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      "missing-parent-session",
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.False(t, resp.IsError)
		assert.Equal(t, "output before cost failure", resp.Content)
	})

	t.Run("response with text returns it", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			result := agentResultWithText("the ")
			result.Response.Content = append(result.Response.Content, fantasy.ReasoningContent{Text: "hidden"}, fantasy.TextContent{Text: "answer"})
			return result, nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.False(t, resp.IsError)
		assert.Equal(t, "the answer", resp.Content)
	})

	t.Run("nil result returns error response", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return nil, nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.True(t, resp.IsError)
		assert.Equal(t, "Sub-agent completed but produced no text output.", resp.Content)
	})

	t.Run("empty result returns error response", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return &fantasy.AgentResult{}, nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.True(t, resp.IsError)
		assert.Equal(t, "Sub-agent completed but produced no text output.", resp.Content)
	})

	t.Run("output cut off by the token limit is an error carrying the partial text", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return truncatedAgentResult("report that stops mid-sen"), nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.True(t, resp.IsError)
		assert.Contains(t, resp.Content, "cut off by the output token limit")
		assert.Contains(t, resp.Content, "report that stops mid-sen")
	})

	t.Run("truncated output without text still reports the cut-off", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return truncatedAgentResult(""), nil
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.True(t, resp.IsError)
		assert.Contains(t, resp.Content, "cut off by the output token limit")
	})

	t.Run("agent MaxTokens overrides the catalog default", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
				DefaultMaxTokens: 4096,
			}},
			ModelCfg: config.SelectedModel{
				Provider: providerID,
			},
		}
		agentCfg := config.Agent{MaxTokens: ptrTo(int64(8192))}
		agent := newMockSessionAgent(t, "", func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			assert.Equal(t, int64(8192), call.MaxOutputTokens)
			return agentResultWithText("ok"), nil
		})
		resolved := resolvedAgent{Model: model, MaxTokens: maxTokensFor(agentCfg, model)}

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.Equal(t, "ok", resp.Content)
	})

	t.Run("session creation failure with canceled context", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, nil)

		// Use a canceled context to trigger CreateTaskSession failure.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		resp := coord.runSubAgent(ctx, subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "create session")
	})

	t.Run("provider not configured", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		// Agent references a provider that doesn't exist in config.
		agent, resolved := newMockAgent(t, "unknown-provider", 4096, nil)

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		require.True(t, resp.IsError)
		assert.Contains(t, resp.Content, "model provider not configured")
	})

	t.Run("agent run error returns error response", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return nil, errors.New("provider request failed")
		})

		resp := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		}).Response()
		assert.True(t, resp.IsError)
		assert.Equal(t, "Failed to generate response: provider request failed", resp.Content)
	})

	t.Run("cost propagation to parent session", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent, resolved := newMockAgent(t, providerID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			// Simulate the agent incurring cost by updating the child session.
			childSession, err := env.sessions.Get(ctx, call.SessionID)
			if err != nil {
				return nil, err
			}
			childSession.Cost = 0.05
			_, err = env.sessions.Save(ctx, childSession)
			if err != nil {
				return nil, err
			}
			return agentResultWithText("ok"), nil
		})

		coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})

		updated, err := env.sessions.Get(t.Context(), parentSession.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.05, updated.Cost, 1e-9)
	})

	// TestRunSubAgent/child session is not pre-approved pins the fix for
	// a permission bypass: runSubAgent used to grant its child session a
	// blanket PromptAllow, so any permission-gated tool a subagent used
	// skipped the ladder entirely regardless of what its parent session
	// was allowed to do. A sub-agent must now be judged exactly as its
	// parent would be, linked only through RegisterChild.
	t.Run("child session is not pre-approved", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)
		coord.permissions = permission.NewPermissionService(env.workingDir, permission.ModeManual, nil)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		// Mirrors what a headless run marks on its own session: nothing
		// is attached to answer a prompt, so an unsettled access must
		// be refused rather than silently allowed just because it
		// happened to run inside a sub-agent.
		coord.permissions.SetSessionUnattended(parentSession.ID, true)

		var decision permission.Decision
		agent, resolved := newMockAgent(t, providerID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			decision = coord.permissions.Gate(ctx, permission.GateRequest{
				SessionID:  call.SessionID,
				ToolCallID: "child-call",
				Access: permission.Access{
					Tool:   toolnames.WebFetch,
					Action: permission.ActionNetwork,
					URL:    "https://example.com",
				},
			})
			return agentResultWithText("fetched"), nil
		})

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		resp := coord.runSubAgent(ctx, subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "fetch it",
			SessionTitle:   "Test",
		}).Response()
		require.False(t, resp.IsError, resp.Content)
		assert.Equal(t, permission.OutcomePolicyDeny, decision.Outcome,
			"a sub-agent must not inherit a blanket approval its parent never had")
	})

	// This is the flip side of the previous case: RegisterChild must
	// still let a child see a grant its parent legitimately earned,
	// since grants live at the root of the session tree.
	t.Run("child sees a grant its parent already earned", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)
		coord.permissions = permission.NewPermissionService(env.workingDir, permission.ModeManual, nil)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		access := permission.Access{
			Tool:   toolnames.WebFetch,
			Action: permission.ActionNetwork,
			URL:    "https://example.com",
		}

		events := coord.permissions.Subscribe(t.Context())
		parentDone := make(chan permission.Decision, 1)
		go func() {
			parentDone <- coord.permissions.Gate(t.Context(), permission.GateRequest{
				SessionID:  parentSession.ID,
				ToolCallID: "parent-call",
				Access:     access,
			})
		}()
		select {
		case ev := <-events:
			coord.permissions.GrantPersistent(ev.Payload)
		case <-time.After(2 * time.Second):
			t.Fatal("expected the parent's request to reach a prompt")
		}
		require.True(t, (<-parentDone).Allowed())

		var decision permission.Decision
		agent, resolved := newMockAgent(t, providerID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			decision = coord.permissions.Gate(ctx, permission.GateRequest{
				SessionID:  call.SessionID,
				ToolCallID: "child-call",
				Access:     access,
			})
			return agentResultWithText("fetched"), nil
		})

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		resp := coord.runSubAgent(ctx, subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "fetch it",
			SessionTitle:   "Test",
		}).Response()
		require.False(t, resp.IsError, resp.Content)
		assert.True(t, decision.Allowed(), "the child must see the grant its parent already earned")
	})
}

func TestUpdateParentSessionCost(t *testing.T) {
	t.Run("accumulates cost correctly", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)

		require.NoError(t, coord.beginCostWindow(t.Context(), child.ID))
		child.Cost = 0.10
		_, err = env.sessions.Save(t.Context(), child)
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), child.ID, parent.ID)
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parent.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.10, updated.Cost, 1e-9)
	})

	t.Run("accumulates multiple child costs", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		child1, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child1")
		require.NoError(t, err)
		require.NoError(t, coord.beginCostWindow(t.Context(), child1.ID))
		child1.Cost = 0.05
		_, err = env.sessions.Save(t.Context(), child1)
		require.NoError(t, err)

		child2, err := env.sessions.CreateTaskSession(t.Context(), "tool-2", parent.ID, "Child2")
		require.NoError(t, err)
		require.NoError(t, coord.beginCostWindow(t.Context(), child2.ID))
		child2.Cost = 0.03
		_, err = env.sessions.Save(t.Context(), child2)
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), child1.ID, parent.ID)
		require.NoError(t, err)
		err = coord.updateParentSessionCost(t.Context(), child2.ID, parent.ID)
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parent.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.08, updated.Cost, 1e-9)
	})

	t.Run("child session not found", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)
		require.NoError(t, coord.beginCostWindow(t.Context(), child.ID))
		require.NoError(t, env.sessions.Delete(t.Context(), child.ID))
		err = coord.updateParentSessionCost(t.Context(), child.ID, parent.ID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get child session")
	})

	t.Run("parent session not found", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)

		require.NoError(t, coord.beginCostWindow(t.Context(), child.ID))
		require.NoError(t, env.sessions.AddCost(t.Context(), child.ID, 0.01))
		err = coord.updateParentSessionCost(t.Context(), child.ID, "non-existent")
		require.Error(t, err)
		require.ErrorIs(t, err, session.ErrSessionNotFound)
	})

	t.Run("zero cost handled correctly", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)

		require.NoError(t, coord.beginCostWindow(t.Context(), child.ID))
		err = coord.updateParentSessionCost(t.Context(), child.ID, parent.ID)
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parent.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.0, updated.Cost, 1e-9)
	})
}

func TestGetProviderOptionsReasoningEffort(t *testing.T) {
	// Bedrock is Fantasy's Anthropic under a different provider name; options
	// must land under anthropic.Name so the Anthropic language model picks them up.
	tests := []struct {
		name         string
		providerType catwalk.Type
	}{
		{"anthropic honors reasoning_effort", catwalk.Type(anthropic.Name)},
		{"bedrock honors reasoning_effort", catwalk.Type(bedrock.Name)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := Model{
				CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
					ID:                     "claude-opus-4-7",
					CanReason:              true,
					ReasoningLevels:        []string{"max"},
					DefaultReasoningEffort: "max",
				}},
				ModelCfg: config.SelectedModel{
					Provider: "test",
				},
			}
			providerCfg := config.ProviderConfig{ID: "test", Type: tc.providerType}

			opts := getProviderOptions(model, providerCfg, "")

			raw, ok := opts[anthropic.Name]
			require.True(t, ok, "options should be keyed under anthropic.Name for type %q", tc.providerType)
			parsed, ok := raw.(*anthropic.ProviderOptions)
			require.True(t, ok)
			require.NotNil(t, parsed.Effort)
			assert.Equal(t, anthropic.Effort("max"), *parsed.Effort)
		})
	}
}

func TestGetProviderOptionsAnthropicUserID(t *testing.T) {
	model := Model{
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "claude-opus-4-7"}},
		ModelCfg:   config.SelectedModel{Provider: "test"},
	}

	t.Run("anthropic sets extra_body.metadata.user_id from the prompt cache key", func(t *testing.T) {
		providerCfg := config.ProviderConfig{ID: "test", Type: catwalk.Type(anthropic.Name)}

		opts := getProviderOptions(model, providerCfg, "cache-key-1")

		raw, ok := opts[anthropic.Name]
		require.True(t, ok)
		parsed := raw.(*anthropic.ProviderOptions)
		metadata, ok := parsed.ExtraBody["metadata"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, buildAnthropicUserID("cache-key-1"), metadata["user_id"])
	})

	t.Run("bedrock does not get metadata.user_id", func(t *testing.T) {
		providerCfg := config.ProviderConfig{ID: "test", Type: catwalk.Type(bedrock.Name)}

		opts := getProviderOptions(model, providerCfg, "cache-key-2")

		raw, ok := opts[anthropic.Name]
		require.True(t, ok)
		parsed := raw.(*anthropic.ProviderOptions)
		_, hasMetadata := parsed.ExtraBody["metadata"]
		require.False(t, hasMetadata, "bedrock has a fixed request schema and does not support metadata.user_id")
	})

	t.Run("alibaba anthropic-compat endpoint does not get metadata.user_id", func(t *testing.T) {
		providerCfg := config.ProviderConfig{
			ID:   string(catwalk.InferenceProviderAlibabaSingapore),
			Type: catwalk.Type(anthropic.Name),
		}

		opts := getProviderOptions(model, providerCfg, "cache-key-3")

		raw, ok := opts[anthropic.Name]
		require.True(t, ok)
		parsed := raw.(*anthropic.ProviderOptions)
		_, hasMetadata := parsed.ExtraBody["metadata"]
		require.False(t, hasMetadata, "Alibaba's anthropic-compatible endpoint is not official Anthropic")
	})

	t.Run("empty prompt cache key sets no metadata", func(t *testing.T) {
		providerCfg := config.ProviderConfig{ID: "test", Type: catwalk.Type(anthropic.Name)}

		opts := getProviderOptions(model, providerCfg, "")

		raw, ok := opts[anthropic.Name]
		require.True(t, ok)
		parsed := raw.(*anthropic.ProviderOptions)
		_, hasMetadata := parsed.ExtraBody["metadata"]
		require.False(t, hasMetadata)
	})

	t.Run("does not override a user-configured metadata.user_id", func(t *testing.T) {
		modelWithOverride := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
				ID: "claude-opus-4-7",
				Options: catwalk.ModelOptions{
					ProviderOptions: map[string]any{
						"extra_body": map[string]any{
							"metadata": map[string]any{"user_id": "user-configured-id"},
						},
					},
				},
			}},
			ModelCfg: config.SelectedModel{
				Provider: "test",
			},
		}
		providerCfg := config.ProviderConfig{ID: "test", Type: catwalk.Type(anthropic.Name)}

		opts := getProviderOptions(modelWithOverride, providerCfg, "generated-key")

		raw, ok := opts[anthropic.Name]
		require.True(t, ok)
		parsed := raw.(*anthropic.ProviderOptions)
		metadata := parsed.ExtraBody["metadata"].(map[string]any)
		require.Equal(t, "user-configured-id", metadata["user_id"])
	})
}

func TestIsUnauthorized(t *testing.T) {
	t.Run("nil error", func(t *testing.T) {
		assert.False(t, isUnauthorized(nil))
	})

	t.Run("non-provider error", func(t *testing.T) {
		assert.False(t, isUnauthorized(errors.New("something broke")))
	})

	t.Run("provider error with 401", func(t *testing.T) {
		err := &fantasy.ProviderError{StatusCode: http.StatusUnauthorized, Message: "unauthorized"}
		assert.True(t, isUnauthorized(err))
	})

	t.Run("provider error with non-401", func(t *testing.T) {
		err := &fantasy.ProviderError{StatusCode: http.StatusForbidden, Message: "forbidden"}
		assert.False(t, isUnauthorized(err))
	})

	t.Run("wrapped provider error with 401", func(t *testing.T) {
		inner := &fantasy.ProviderError{StatusCode: http.StatusUnauthorized, Message: "expired"}
		err := fmt.Errorf("request failed: %w", inner)
		assert.True(t, isUnauthorized(err))
	})
}

func TestGetProviderOptionsReasoningEffortFallback(t *testing.T) {
	model := Model{
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			ID:              "glm-5.2",
			CanReason:       true,
			ReasoningLevels: []string{"high", "max"},
		}},
		ModelCfg: config.SelectedModel{
			Provider: "zai",
		},
	}
	providerCfg := config.ProviderConfig{
		ID:   string(catwalk.InferenceProviderZAI),
		Type: openaicompat.Name,
	}

	opts := getProviderOptions(model, providerCfg, "")

	raw, ok := opts[openaicompat.Name]
	require.True(t, ok)
	parsed, ok := raw.(*openaicompat.ProviderOptions)
	require.True(t, ok)
	require.NotNil(t, parsed.ReasoningEffort)
	assert.Equal(t, "high", string(*parsed.ReasoningEffort))

	thinking, ok := parsed.ExtraBody["thinking"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "enabled", thinking["type"])
}

func TestGetProviderOptionsPromptCacheKey(t *testing.T) {
	t.Run("openai chat completions model sets prompt_cache_key", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "not-a-responses-model"}},
			ModelCfg:   config.SelectedModel{Provider: "openai"},
		}
		providerCfg := config.ProviderConfig{ID: "openai", Type: openai.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-1")

		raw, ok := opts[openai.Name]
		require.True(t, ok)
		parsed, ok := raw.(*openai.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, parsed.PromptCacheKey)
		require.Equal(t, "cache-key-1", *parsed.PromptCacheKey)
	})

	t.Run("openai responses model sets prompt_cache_key under the same options key", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "gpt-5.2"}},
			ModelCfg:   config.SelectedModel{Provider: "openai"},
		}
		providerCfg := config.ProviderConfig{ID: "openai", Type: openai.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-2")

		raw, ok := opts[openai.Name]
		require.True(t, ok)
		parsed, ok := raw.(*openai.ResponsesProviderOptions)
		require.True(t, ok, "responses models must produce *openai.ResponsesProviderOptions")
		require.NotNil(t, parsed.PromptCacheKey)
		require.Equal(t, "cache-key-2", *parsed.PromptCacheKey)
	})

	t.Run("azure shares the openai code path", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "not-a-responses-model"}},
			ModelCfg:   config.SelectedModel{Provider: "azure"},
		}
		providerCfg := config.ProviderConfig{ID: "azure", Type: azure.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-3")

		raw, ok := opts[openai.Name]
		require.True(t, ok, "azure options must be keyed under openai.Name")
		parsed, ok := raw.(*openai.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, parsed.PromptCacheKey)
		require.Equal(t, "cache-key-3", *parsed.PromptCacheKey)
	})

	t.Run("openai does not override a user-configured prompt_cache_key", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
				ID: "not-a-responses-model",
				Options: catwalk.ModelOptions{
					ProviderOptions: map[string]any{"prompt_cache_key": "user-key"},
				},
			}},
			ModelCfg: config.SelectedModel{
				Provider: "openai",
			},
		}
		providerCfg := config.ProviderConfig{ID: "openai", Type: openai.Name}

		opts := getProviderOptions(model, providerCfg, "generated-key")

		parsed := opts[openai.Name].(*openai.ProviderOptions)
		require.NotNil(t, parsed.PromptCacheKey)
		require.Equal(t, "user-key", *parsed.PromptCacheKey)
	})

	t.Run("openaicompat sets prompt_cache_key via extra_body and does not mirror for non-Copilot providers", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "some-model"}},
			ModelCfg:   config.SelectedModel{Provider: "custom"},
		}
		providerCfg := config.ProviderConfig{ID: "custom", Type: openaicompat.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-4")

		raw, ok := opts[openaicompat.Name]
		require.True(t, ok)
		parsed := raw.(*openaicompat.ProviderOptions)
		require.Equal(t, "cache-key-4", parsed.ExtraBody["prompt_cache_key"])

		_, mirrored := opts[openai.Name]
		require.False(t, mirrored, "non-Copilot openai-compat providers must not get an openai.Name mirror")
	})

	t.Run("openaicompat does not override a user-configured extra_body prompt_cache_key", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
				ID: "some-model",
				Options: catwalk.ModelOptions{
					ProviderOptions: map[string]any{
						"extra_body": map[string]any{"prompt_cache_key": "user-key", "other_field": "keep-me"},
					},
				},
			}},
			ModelCfg: config.SelectedModel{
				Provider: "custom",
			},
		}
		providerCfg := config.ProviderConfig{ID: "custom", Type: openaicompat.Name}

		opts := getProviderOptions(model, providerCfg, "generated-key")

		parsed := opts[openaicompat.Name].(*openaicompat.ProviderOptions)
		require.Equal(t, "user-key", parsed.ExtraBody["prompt_cache_key"])
		require.Equal(t, "keep-me", parsed.ExtraBody["other_field"], "existing extra_body fields must survive")
	})

	t.Run("copilot responses model mirrors prompt_cache_key under openai.Name", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "gpt-5.2"}},
			ModelCfg:   config.SelectedModel{Provider: string(catwalk.InferenceProviderCopilot)},
		}
		providerCfg := config.ProviderConfig{ID: string(catwalk.InferenceProviderCopilot), Type: openaicompat.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-5")

		compatRaw, ok := opts[openaicompat.Name]
		require.True(t, ok)
		compatParsed := compatRaw.(*openaicompat.ProviderOptions)
		require.Equal(t, "cache-key-5", compatParsed.ExtraBody["prompt_cache_key"])

		respRaw, ok := opts[openai.Name]
		require.True(t, ok, "Copilot models dispatched via the Responses API must also get options keyed under openai.Name")
		respParsed, ok := respRaw.(*openai.ResponsesProviderOptions)
		require.True(t, ok)
		require.NotNil(t, respParsed.PromptCacheKey)
		require.Equal(t, "cache-key-5", *respParsed.PromptCacheKey)
	})

	t.Run("copilot responses model mirrors other extra_body fields too, not just prompt_cache_key", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
				ID: "gpt-5.2",
				Options: catwalk.ModelOptions{
					ProviderOptions: map[string]any{
						"extra_body": map[string]any{
							"metadata":     map[string]any{"tenant": "acme"},
							"service_tier": "priority",
						},
					},
				},
			}},
			ModelCfg: config.SelectedModel{
				Provider: string(catwalk.InferenceProviderCopilot),
			},
		}
		providerCfg := config.ProviderConfig{ID: string(catwalk.InferenceProviderCopilot), Type: openaicompat.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-7")

		respRaw, ok := opts[openai.Name]
		require.True(t, ok)
		respParsed := respRaw.(*openai.ResponsesProviderOptions)
		require.NotNil(t, respParsed.PromptCacheKey)
		require.Equal(t, "cache-key-7", *respParsed.PromptCacheKey)
		require.Equal(t, "acme", respParsed.Metadata["tenant"])
		require.NotNil(t, respParsed.ServiceTier)
		require.Equal(t, "priority", string(*respParsed.ServiceTier))
	})

	t.Run("copilot non-responses model does not get an openai.Name mirror", func(t *testing.T) {
		model := Model{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "gpt-4o"}}, // not in copilotResponsesModels
			ModelCfg:   config.SelectedModel{Provider: string(catwalk.InferenceProviderCopilot)},
		}
		providerCfg := config.ProviderConfig{ID: string(catwalk.InferenceProviderCopilot), Type: openaicompat.Name}

		opts := getProviderOptions(model, providerCfg, "cache-key-6")

		_, ok := opts[openai.Name]
		require.False(t, ok, "only models listed in copilotResponsesModels should get the openai.Name mirror")
	})
}

func TestOpenaiCompatResponsesAPIFunc(t *testing.T) {
	t.Run("copilot returns a filter matching its responses models", func(t *testing.T) {
		fn, ok := openaiCompatResponsesAPIFunc(string(catwalk.InferenceProviderCopilot))
		require.True(t, ok)
		require.True(t, fn("gpt-5.2"))
		require.False(t, fn("gpt-4o"))
	})

	t.Run("unknown provider has no responses API filter", func(t *testing.T) {
		_, ok := openaiCompatResponsesAPIFunc("some-other-provider")
		require.False(t, ok)
	})
}

func TestWithPromptCacheKey(t *testing.T) {
	t.Run("sets the key on a nil map", func(t *testing.T) {
		result := withPromptCacheKey(nil, "key-1")
		require.Equal(t, "key-1", result["prompt_cache_key"])
	})

	t.Run("preserves existing extra_body fields", func(t *testing.T) {
		result := withPromptCacheKey(map[string]any{"reasoning_effort": "high"}, "key-1")
		require.Equal(t, "key-1", result["prompt_cache_key"])
		require.Equal(t, "high", result["reasoning_effort"])
	})

	t.Run("does not override an existing prompt_cache_key", func(t *testing.T) {
		result := withPromptCacheKey(map[string]any{"prompt_cache_key": "user-key"}, "generated-key")
		require.Equal(t, "user-key", result["prompt_cache_key"])
	})

	t.Run("empty generated key leaves extra_body untouched", func(t *testing.T) {
		result := withPromptCacheKey(map[string]any{"reasoning_effort": "high"}, "")
		_, ok := result["prompt_cache_key"]
		require.False(t, ok)
	})
}

// TestSubAgentInheritsWhetherAnyoneCanApprove pins the rule that keeps a
// headless run from stalling: whether a permission prompt can ever be
// answered depends on where the run started, not on how deep the work
// nested. Without the hand-down, a sub-agent dispatched by `angela run`
// parks on a prompt nothing is watching and burns the whole invocation.
func TestSubAgentInheritsWhetherAnyoneCanApprove(t *testing.T) {
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	// dispatch runs one sub-agent under parentID and reports the
	// session the child actually ran in.
	dispatch := func(t *testing.T, coord *coordinator, parentID, callID string) string {
		t.Helper()
		var childID string
		agent, resolved := newMockAgent(t, providerID, 4096,
			func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
				childID = call.SessionID
				return agentResultWithText("done"), nil
			})

		coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parentID,
			AgentMessageID: "msg-" + callID,
			ToolCallID:     callID,
			Prompt:         "work",
			SessionTitle:   "Child",
		})
		require.NotEmpty(t, childID, "the sub-agent must have run in a session")
		return childID
	}

	t.Run("a headless run hands it down at every level", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		// Exactly what App.RunNonInteractive marks.
		env.permissions.SetSessionUnattended(parent.ID, true)

		child := dispatch(t, coord, parent.ID, "call-1")
		require.True(t, env.permissions.SessionUnattended(child),
			"a sub-agent of a headless run has no one to approve for it either")

		grandchild := dispatch(t, coord, child, "call-2")
		assert.True(t, env.permissions.SessionUnattended(grandchild),
			"nesting must not quietly regain an approver")
	})

	t.Run("a watched session hands down being watched", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		child := dispatch(t, coord, parent.ID, "call-1")
		assert.False(t, env.permissions.SessionUnattended(child),
			"a sub-agent under a TUI session must still be able to ask the user")
	})
}

func subSessionStatusOf(t *testing.T, coord *coordinator, parentID, childID string) tools.SubSessionStatus {
	t.Helper()
	for _, c := range coord.subSessions.childrenOf(parentID) {
		if c.ID == childID {
			return c.Status
		}
	}
	require.FailNow(t, "child not in the tree", childID)
	return ""
}

func TestRunSubAgentRecordsTheChildInTheSubSessionTree(t *testing.T) {
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	run := func(t *testing.T, runFunc func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)) (coord *coordinator, parentID, childID string, done <-chan tools.Result) {
		env := testEnv(t)
		coord = newTestCoordinator(t, env, providerID, providerCfg)
		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		agent, resolved := newMockAgent(t, providerID, 4096, runFunc)
		resolved.ID = "explore"

		result := make(chan tools.Result, 1)
		go func() {
			result <- coord.runSubAgent(t.Context(), subAgentParams{
				Agent:          agent,
				Resolved:       resolved,
				SessionID:      parent.ID,
				AgentMessageID: "msg-1",
				ToolCallID:     "call-1",
				Prompt:         "look around",
				SessionTitle:   "Survey",
			})
		}()
		return coord, parent.ID, env.sessions.CreateAgentToolSessionID("msg-1", "call-1"), result
	}

	t.Run("running while it runs and completed after", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		coord, parentID, childID, done := run(t, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
			close(started)
			<-release
			return agentResultWithText("found it"), nil
		})
		<-started

		listed := coord.subSessions.childrenOf(parentID)
		require.Len(t, listed, 1)
		require.Equal(t, childID, listed[0].ID)
		require.Equal(t, parentID, listed[0].ParentID)
		require.Equal(t, "explore", listed[0].Agent)
		require.Equal(t, "Survey", listed[0].Task)
		require.Equal(t, tools.SubSessionKindForeground, listed[0].Kind)
		require.Equal(t, tools.SubSessionRunning, listed[0].Status)

		close(release)
		require.False(t, (<-done).Response().IsError)
		require.Equal(t, tools.SubSessionCompleted, subSessionStatusOf(t, coord, parentID, childID))
	})

	t.Run("failed when the run errors", func(t *testing.T) {
		coord, parentID, childID, done := run(t, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
			return nil, errors.New("provider request failed")
		})
		require.True(t, (<-done).Response().IsError)
		require.Equal(t, tools.SubSessionFailed, subSessionStatusOf(t, coord, parentID, childID))
	})
}

func TestRunSubAgentStoppedByTheUserReadsAsAStop(t *testing.T) {
	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	started := make(chan struct{})
	agent, resolved := newMockAgent(t, providerID, 4096, func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	parentCtx, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	result := make(chan tools.Result, 1)
	go func() {
		result <- coord.runSubAgent(parentCtx, subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parent.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "look around",
			SessionTitle:   "Survey",
		})
	}()
	<-started
	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")

	coord.Cancel(childID)

	resp := (<-result).Response()
	require.True(t, resp.IsError)
	require.Equal(t, subAgentStoppedMessage, resp.Content)
	require.Equal(t, tools.SubSessionStopped, subSessionStatusOf(t, coord, parent.ID, childID))
	require.NoError(t, parentCtx.Err(), "stopping the child must not take the parent's turn down")
}

func TestRunSubAgentCancelledWithItsParentIsNotReportedAsAUserStop(t *testing.T) {
	const providerID = "test-provider"
	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	started := make(chan struct{})
	agent, resolved := newMockAgent(t, providerID, 4096, func(ctx context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	parentCtx, cancelParent := context.WithCancel(t.Context())
	result := make(chan tools.Result, 1)
	go func() {
		result <- coord.runSubAgent(parentCtx, subAgentParams{
			Agent:          agent,
			Resolved:       resolved,
			SessionID:      parent.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "look around",
			SessionTitle:   "Survey",
		})
	}()
	<-started
	cancelParent()

	resp := (<-result).Response()
	require.True(t, resp.IsError)
	require.NotEqual(t, subAgentStoppedMessage, resp.Content)
	require.Contains(t, resp.Content, "Failed to generate response")
}

func TestSubAgentOutcomeStoppedWhileParentLives(t *testing.T) {
	t.Parallel()

	live := t.Context()
	dead, cancel := context.WithCancel(t.Context())
	cancel()

	cancelled := subAgentOutcome{Failure: "Failed to generate response: context canceled", Err: context.Canceled}
	require.True(t, cancelled.stoppedWhileParentLives(live))
	require.False(t, cancelled.stoppedWhileParentLives(dead))
	require.False(t, subAgentOutcome{Failure: "boom", Err: errors.New("boom")}.stoppedWhileParentLives(live))
	require.False(t, subAgentOutcome{Text: "answer"}.stoppedWhileParentLives(live))
}
