package workspace

import (
	"context"
	"errors"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestAppWorkspace_Agent_NilCoordinator pins the fallback behavior of
// every Agent* method before the coder agent has been initialized
// (e.g. no model configured yet): each must report a safe zero value
// or a descriptive error instead of dereferencing a nil coordinator.
func TestAppWorkspace_Agent_NilCoordinator(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.app.AgentCoordinator = nil

	require.Error(t, fx.ws.AgentRun(t.Context(), "sess-1", message.QueuedPrompt{Prompt: "hi"}))

	fx.ws.AgentCancel("sess-1")
	fx.ws.AgentAbandonBranch("sess-1")

	require.False(t, fx.ws.AgentIsBusy())
	require.False(t, fx.ws.AgentIsSessionBusy("sess-1"))
	require.False(t, fx.ws.AgentIsSessionBranch("sess-1"))
	require.False(t, fx.ws.AgentIsReady())
	require.ErrorIs(t, fx.ws.AgentReadyErr(), ErrAgentNotInitialized)
	require.Equal(t, 0, fx.ws.AgentQueuedPrompts("sess-1"))
	require.Nil(t, fx.ws.AgentQueuedPromptsList("sess-1"))
	taken, err := fx.ws.AgentTakeQueuedPrompts("sess-1")
	require.NoError(t, err)
	require.Nil(t, taken)
	fx.ws.AgentClearQueue("sess-1")

	require.Error(t, fx.ws.AgentSummarize(t.Context(), "sess-1"))
	require.Error(t, fx.ws.AgentRegenerateTitle(t.Context(), "sess-1", ""))

	_, err = fx.ws.AgentAskSideQuestion(t.Context(), "sess-1", "hi")
	require.Error(t, err)

	_, _, err = fx.ws.GenerateAgent(t.Context(), "generate an agent")
	require.EqualError(t, err, "agent coordinator not initialized")

	_, err = fx.ws.AgentGenerateCommitMessage(t.Context(), "sess-1", "diff --git a/x b/x")
	require.Error(t, err)

	_, err = fx.ws.AgentActive(t.Context(), "sess-1")
	require.Error(t, err)

	_, err = fx.ws.AgentEditActive(t.Context(), "sess-1", config.ActiveAgentEdit{})
	require.Error(t, err)

	require.Error(t, fx.ws.AgentSeedDraft(t.Context(), "sess-1"))

	require.Error(t, fx.ws.UpdateAgentModel(t.Context()))
}

func TestAppWorkspace_AgentRun(t *testing.T) {
	t.Parallel()
	prompt := message.QueuedPrompt{Prompt: "hello", Context: "submitted context"}

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().Run(gomock.Any(), "sess-1", prompt).Return(&fantasy.AgentResult{}, nil)

		require.NoError(t, fx.ws.AgentRun(t.Context(), "sess-1", prompt))
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("run failed")
		fx.coord.EXPECT().Run(gomock.Any(), "sess-1", prompt).Return(nil, boom)

		require.ErrorIs(t, fx.ws.AgentRun(t.Context(), "sess-1", prompt), boom)
	})
}

func TestAppWorkspace_AgentCancel(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().Cancel("sess-1")

	fx.ws.AgentCancel("sess-1")
}

func TestAppWorkspace_AgentAcceptedRun(t *testing.T) {
	t.Parallel()

	t.Run("without a coordinator", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.app.AgentCoordinator = nil

		require.Nil(t, fx.ws.AgentBeginAccepted(t.Context(), "sess-1"))
		results, err := fx.ws.AgentSubmit(t.Context(), nil, "sess-1", "hi")
		require.Error(t, err)
		require.Nil(t, results)
	})

	t.Run("reserves through the coordinator", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		want := &agent.AcceptedRun{}
		fx.coord.EXPECT().BeginAccepted(gomock.Any(), "sess-1").Return(want)

		require.Same(t, want, fx.ws.AgentBeginAccepted(t.Context(), "sess-1"))
	})

	t.Run("submits under the reservation and returns its result channel", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		ctx := t.Context()
		accept := &agent.AcceptedRun{}
		attachment := message.Attachment{FileName: "x.txt"}
		results := make(chan agent.RunResult, 1)
		want := (<-chan agent.RunResult)(results)
		fx.coord.EXPECT().Submit(ctx, accept, "sess-1", "hello", attachment).Return(want)

		got, err := fx.ws.AgentSubmit(ctx, accept, "sess-1", "hello", attachment)
		require.NoError(t, err)
		require.Equal(t, want, got)
		boom := errors.New("run failed")
		results <- agent.RunResult{Err: boom}
		require.ErrorIs(t, (<-got).Err, boom)
	})
}

func TestAppWorkspace_AgentAbandonBranch(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().AbandonBranch("sess-1").Return(true)

	fx.ws.AgentAbandonBranch("sess-1")
}

func TestAppWorkspace_AgentIsBusy(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().IsBusy().Return(true)

	require.True(t, fx.ws.AgentIsBusy())
}

func TestAppWorkspace_AgentIsSessionBusy(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().IsSessionBusy("sess-1").Return(true)

	require.True(t, fx.ws.AgentIsSessionBusy("sess-1"))
}

func TestAppWorkspace_AgentIsSessionBranch(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().IsSessionBranch("sess-1").Return(true)

	require.True(t, fx.ws.AgentIsSessionBranch("sess-1"))
}

func TestAppWorkspace_AgentIsReady(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)

	require.True(t, fx.ws.AgentIsReady())
	require.NoError(t, fx.ws.AgentReadyErr())
}

func TestAppWorkspace_AgentQueuedPrompts(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().QueuedPrompts("sess-1").Return(3)
	fx.coord.EXPECT().QueuedPromptsList("sess-1").Return([]message.QueuedPrompt{{Prompt: "a"}, {Prompt: "b"}, {Prompt: "c"}})

	require.Equal(t, 3, fx.ws.AgentQueuedPrompts("sess-1"))
	require.Equal(t, []message.QueuedPrompt{{Prompt: "a"}, {Prompt: "b"}, {Prompt: "c"}}, fx.ws.AgentQueuedPromptsList("sess-1"))
}

func TestAppWorkspace_AgentTakeQueuedPrompts(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().TakeQueuedPrompts("sess-1").Return([]message.QueuedPrompt{
		{Prompt: "a", Attachments: []message.Attachment{{FileName: "x.txt", Content: []byte("hi")}}},
	})

	got, err := fx.ws.AgentTakeQueuedPrompts("sess-1")
	require.NoError(t, err)
	require.Equal(t, []message.QueuedPrompt{
		{Prompt: "a", Attachments: []message.Attachment{{FileName: "x.txt", Content: []byte("hi")}}},
	}, got)
}

func TestAppWorkspace_AgentClearQueue(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.coord.EXPECT().ClearQueue("sess-1")

	fx.ws.AgentClearQueue("sess-1")
}

func TestAppWorkspace_AgentSummarize(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().Summarize(gomock.Any(), "sess-1").Return(nil)

		require.NoError(t, fx.ws.AgentSummarize(t.Context(), "sess-1"))
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("summarize failed")
		fx.coord.EXPECT().Summarize(gomock.Any(), "sess-1").Return(boom)

		require.ErrorIs(t, fx.ws.AgentSummarize(t.Context(), "sess-1"), boom)
	})
}

func TestAppWorkspace_AgentRegenerateTitle(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().RegenerateTitle(gomock.Any(), "sess-1", "").Return(nil)

		require.NoError(t, fx.ws.AgentRegenerateTitle(t.Context(), "sess-1", ""))
	})

	t.Run("passes the guidance on", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().RegenerateTitle(gomock.Any(), "sess-1", "the migration").Return(nil)

		require.NoError(t, fx.ws.AgentRegenerateTitle(t.Context(), "sess-1", "the migration"))
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("title failed")
		fx.coord.EXPECT().RegenerateTitle(gomock.Any(), "sess-1", "").Return(boom)

		require.ErrorIs(t, fx.ws.AgentRegenerateTitle(t.Context(), "sess-1", ""), boom)
	})
}

func TestAppWorkspace_AgentAskSideQuestion(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().AskSideQuestion(gomock.Any(), "sess-1", "what now?").Return("here's the answer", nil)

		got, err := fx.ws.AgentAskSideQuestion(t.Context(), "sess-1", "what now?")
		require.NoError(t, err)
		require.Equal(t, "here's the answer", got)
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("side question failed")
		fx.coord.EXPECT().AskSideQuestion(gomock.Any(), "sess-1", "what now?").Return("", boom)

		_, err := fx.ws.AgentAskSideQuestion(t.Context(), "sess-1", "what now?")
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_AgentGenerateCommitMessage(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().GenerateCommitMessage(gomock.Any(), "sess-1", "diff --git a/x b/x").Return("fix: correct the bug", nil)

		got, err := fx.ws.AgentGenerateCommitMessage(t.Context(), "sess-1", "diff --git a/x b/x")
		require.NoError(t, err)
		require.Equal(t, "fix: correct the bug", got)
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("commit message failed")
		fx.coord.EXPECT().GenerateCommitMessage(gomock.Any(), "sess-1", "diff --git a/x b/x").Return("", boom)

		_, err := fx.ws.AgentGenerateCommitMessage(t.Context(), "sess-1", "diff --git a/x b/x")
		require.ErrorIs(t, err, boom)
	})
}

// TestAppWorkspace_AgentActive verifies the ActiveAgent -> ActiveAgent
// field mapping, since a swapped field here would silently show the
// wrong model or agent name in the UI.
func TestAppWorkspace_AgentTranslateText(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().TranslateText(gomock.Any(), "sess-1", "Rewrite this").Return("Simpler text", nil)

		got, err := fx.ws.AgentTranslateText(t.Context(), "sess-1", "Rewrite this")
		require.NoError(t, err)
		require.Equal(t, "Simpler text", got)
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("translation failed")
		fx.coord.EXPECT().TranslateText(gomock.Any(), "sess-1", "Rewrite this").Return("", boom)

		_, err := fx.ws.AgentTranslateText(t.Context(), "sess-1", "Rewrite this")
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_AgentActive(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		sessionPick := config.AgentModelPick{Model: config.SelectedModel{Provider: "anthropic", Model: "claude"}}
		treePicks := map[string]config.AgentModelPick{
			"explore": {Model: config.SelectedModel{Provider: "anthropic", Model: "haiku"}},
		}
		active := config.ActiveAgent{
			Agent:        config.Agent{ID: "coder", Name: "Coder", Variant: config.VariantStack{"default"}},
			Slot:         "main",
			SessionModel: sessionPick,
			AgentPicks:   treePicks,
		}
		model := agent.Model{
			ModelCfg:   config.SelectedModel{Provider: "anthropic", Model: "claude"},
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "claude"}},
			Variants:   config.VariantStack{"default", "fast"},
		}
		fx.coord.EXPECT().ActiveAgent(gomock.Any(), "sess-1").Return(active, model, nil)

		got, err := fx.ws.AgentActive(t.Context(), "sess-1")
		require.NoError(t, err)
		require.Equal(t, ActiveAgent{
			AgentID:      "coder",
			AgentName:    "Coder",
			Slot:         "main",
			ModelCfg:     model.ModelCfg,
			CatwalkCfg:   model.CatwalkCfg,
			Variants:     config.VariantStack{"default", "fast"},
			SessionModel: sessionPick,
			AgentPicks:   treePicks,
		}, got)
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("resolve failed")
		fx.coord.EXPECT().ActiveAgent(gomock.Any(), "sess-1").Return(config.ActiveAgent{}, agent.Model{}, boom)

		_, err := fx.ws.AgentActive(t.Context(), "sess-1")
		require.ErrorIs(t, err, boom)
	})
}

// TestAppWorkspace_AgentSeedDraft verifies the call reaches the
// coordinator with the session being left and returns its error as is.
func TestAppWorkspace_AgentSeedDraft(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().SeedDraft(gomock.Any(), "sess-1").Return(nil)

		require.NoError(t, fx.ws.AgentSeedDraft(t.Context(), "sess-1"))
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("seed failed")
		fx.coord.EXPECT().SeedDraft(gomock.Any(), "sess-1").Return(boom)

		require.ErrorIs(t, fx.ws.AgentSeedDraft(t.Context(), "sess-1"), boom)
	})
}

// TestAppWorkspace_AgentEditActive verifies that a successful edit
// re-reads state through ActiveAgent (the only path that folds a
// session's preset into the reported model) rather than translating
// EditActiveAgent's own return value, and that a failed edit skips
// that re-read entirely.
func TestAppWorkspace_AgentEditActive(t *testing.T) {
	t.Parallel()

	t.Run("success re-reads through ActiveAgent", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		edit := config.ActiveAgentEdit{Agent: "task"}
		active := config.ActiveAgent{
			Agent: config.Agent{ID: "task", Name: "Task", Variant: config.VariantStack{"v1"}},
			Slot:  "main",
		}
		model := agent.Model{
			ModelCfg:   config.SelectedModel{Provider: "anthropic", Model: "claude"},
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ID: "claude"}},
			Variants:   config.VariantStack{"v1"},
		}
		fx.coord.EXPECT().EditActiveAgent(gomock.Any(), "sess-1", edit).Return(config.ActiveAgent{}, nil)
		fx.coord.EXPECT().ActiveAgent(gomock.Any(), "sess-1").Return(active, model, nil)

		got, err := fx.ws.AgentEditActive(t.Context(), "sess-1", edit)
		require.NoError(t, err)
		require.Equal(t, ActiveAgent{
			AgentID:    "task",
			AgentName:  "Task",
			Slot:       "main",
			ModelCfg:   model.ModelCfg,
			CatwalkCfg: model.CatwalkCfg,
			Variants:   config.VariantStack{"v1"},
		}, got)
	})

	t.Run("edit error skips the re-read", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("edit failed")
		fx.coord.EXPECT().EditActiveAgent(gomock.Any(), "sess-1", gomock.Any()).Return(config.ActiveAgent{}, boom)
		// No ActiveAgent expectation: a failed edit must not re-read.

		_, err := fx.ws.AgentEditActive(t.Context(), "sess-1", config.ActiveAgentEdit{})
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_UpdateAgentModel(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.coord.EXPECT().UpdateModels(gomock.Any()).Return(nil)

		require.NoError(t, fx.ws.UpdateAgentModel(t.Context()))
	})

	t.Run("propagates coordinator error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("update failed")
		fx.coord.EXPECT().UpdateModels(gomock.Any()).Return(boom)

		require.ErrorIs(t, fx.ws.UpdateAgentModel(t.Context()), boom)
	})
}

// NOTE: Subtests share a config store that uses t.Setenv.
func TestAppWorkspace_AgentRunShellCommand(t *testing.T) {
	fx := newAWFixture(t)
	fx.ws.store = newTestConfigStore(t)

	t.Run("captures output without persisting when sessionID is empty", func(t *testing.T) {
		resp, err := fx.ws.AgentRunShellCommand(t.Context(), "", "echo hello", 80, nil, true)
		require.NoError(t, err)
		require.Contains(t, resp.Output, "hello")
		require.Equal(t, 0, resp.ExitCode)
	})

	t.Run("persists output and generates a title on the first message", func(t *testing.T) {
		fx.messages.EXPECT().Create(gomock.Any(), "sess-1", gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, params message.CreateMessageParams) (message.Message, error) {
				require.Len(t, params.Parts, 1)
				cmd, ok := params.Parts[0].(message.ShellCommand)
				require.True(t, ok, "expected message.ShellCommand, got %T", params.Parts[0])
				require.Equal(t, "echo persisted", cmd.Command)
				require.Contains(t, cmd.Output, "persisted")
				return message.Message{}, nil
			})
		fx.coord.EXPECT().GenerateTitle(gomock.Any(), "sess-1", "$ echo persisted")

		resp, err := fx.ws.AgentRunShellCommand(t.Context(), "sess-1", "echo persisted", 80, nil, true)
		require.NoError(t, err)
		require.Contains(t, resp.Output, "persisted")
	})

	t.Run("a blocked title does not delay shell completion", func(t *testing.T) {
		local := newAWFixture(t)
		local.ws.store = fx.ws.store
		local.messages.EXPECT().Create(gomock.Any(), "blocked", gomock.Any()).Return(message.Message{}, nil)
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		defer close(release)
		local.coord.EXPECT().GenerateTitle(gomock.Any(), "blocked", "$ echo ready").Do(func(ctx context.Context, _, _ string) {
			started <- ctx
			select {
			case <-release:
			case <-ctx.Done():
			}
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		returned := make(chan struct{})
		var resp ShellCommandResponse
		var err error
		go func() {
			defer close(returned)
			resp, err = local.ws.AgentRunShellCommand(ctx, "blocked", "echo ready", 80, func(string) {}, true)
		}()
		var titleCtx context.Context
		select {
		case titleCtx = <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("title generation did not start")
		}
		select {
		case <-returned:
			require.NoError(t, err)
			require.Zero(t, resp.ExitCode)
			require.Contains(t, resp.Output, "ready")
		case <-time.After(5 * time.Second):
			t.Fatal("shell result waited for title generation")
		}
		cancel()
		require.NoError(t, titleCtx.Err(), "the UI releases the shell context as soon as it gets the result")
		local.app.ShutdownForTest()
		require.ErrorIs(t, titleCtx.Err(), context.Canceled)
	})

	t.Run("streams progress and still persists exactly once after completion", func(t *testing.T) {
		fx.messages.EXPECT().Create(gomock.Any(), "sess-2", gomock.Any()).Return(message.Message{}, nil)

		var chunks []string
		resp, err := fx.ws.AgentRunShellCommand(t.Context(), "sess-2", "echo streamed", 80, func(s string) {
			chunks = append(chunks, s)
		}, false)
		require.NoError(t, err)
		require.NotEmpty(t, chunks, "onProgress should have been invoked with output chunks")
		require.Contains(t, resp.Output, "streamed")
	})

	t.Run("storage errors do not discard the command result", func(t *testing.T) {
		fx.messages.EXPECT().Create(gomock.Any(), "sess-3", gomock.Any()).Return(message.Message{}, errors.New("disk full"))
		resp, err := fx.ws.AgentRunShellCommand(t.Context(), "sess-3", "exit 7", 80, nil, true)
		require.NoError(t, err)
		require.Equal(t, 7, resp.ExitCode)
	})

	t.Run("deleted session does not get titled", func(t *testing.T) {
		fx.messages.EXPECT().Create(gomock.Any(), "gone", gomock.Any()).Return(message.Message{}, session.ErrSessionNotFound)
		resp, err := fx.ws.AgentRunShellCommand(t.Context(), "gone", "echo gone", 80, nil, true)
		require.NoError(t, err)
		require.Contains(t, resp.Output, "gone")
	})

	t.Run("cancelled stream never schedules an unsaved title", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _ = fx.ws.AgentRunShellCommand(ctx, "cancelled", "echo cancelled", 80, func(string) {}, true)
	})

	t.Run("malformed command surfaces as a non-zero exit code, not a Go error", func(t *testing.T) {
		resp, err := fx.ws.AgentRunShellCommand(t.Context(), "", "echo 'unterminated", 80, nil, false)
		require.NoError(t, err)
		require.NotZero(t, resp.ExitCode)
	})
}
