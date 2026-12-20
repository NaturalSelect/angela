package model

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// newSummarizeGateUI builds a UI backed by a mock workspace with the
// commands dialog open, so ActionSummarize dispatch can be driven the same
// way the command palette drives it. The mock enforces its expectations
// structurally: an unexpected call fails the test via ctrl.Finish, and an
// expected call that never happens fails it too.
func newSummarizeGateUI(t *testing.T, ws *MockWorkspace) *UI {
	t.Helper()

	m := &UI{
		com:             &common.Common{Workspace: ws},
		session:         &session.Session{ID: "current"},
		workspaceProbes: workspaceProbes{agentReady: true},
	}
	m.dialog = dialog.NewOverlay(passThroughDialog{})
	return m
}

// TestSummarizeIgnoresUnrelatedSessionBusy is the regression for the
// /compact bug: another session's run must not block a manual compact on
// an idle one. The mock only expects the session-scoped check for
// "current" — if the dispatch fell back to a process-wide busy cache
// reflecting another session's activity, the call sequence here would not
// match and the test would fail.
func TestSummarizeIgnoresUnrelatedSessionBusy(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().AgentIsSessionBusy("current").Return(false)
	ws.EXPECT().AgentSummarize(gomock.Any(), "current").Return(nil)

	m := newSummarizeGateUI(t, ws)

	cmd := m.handleDialogMsg(dialog.ActionSummarize{SessionID: "current"})
	require.NotNil(t, cmd, "an idle session's summarize must be dispatched, not refused")
	drain(cmd)
}

// TestSummarizeCancelledIsNotAnError pins that a user-cancelled compact
// stays silent: the coordinator reports the cancellation as an error so the
// auto-compaction caller can react, but the manual path must not turn it
// into an error toast or a queue restore.
func TestSummarizeCancelledIsNotAnError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().AgentIsSessionBusy("current").Return(false)
	ws.EXPECT().AgentSummarize(gomock.Any(), "current").
		Return(errors.Join(context.Canceled, errors.New("delete failed")))

	m := newSummarizeGateUI(t, ws)

	synctest.Test(t, func(t *testing.T) {
		prior := m.promptDispatch.Reserve("current")
		defer prior.Release()
		cmd := m.handleDialogMsg(dialog.ActionSummarize{SessionID: "current"})
		require.NotNil(t, cmd)
		next := m.promptDispatch.Reserve("current")
		defer next.Release()

		done := make(chan any, 1)
		go func() { done <- cmd() }()
		synctest.Wait()
		require.Empty(t, done, "a summary cannot overtake an earlier submission")
		prior.Release()
		require.Nil(t, <-done, "a cancelled compact must not report a failure")
		next.Wait(t.Context())
	})
}

func TestSummarizeFailureBeforeRegistrationLeavesActiveQueueAlone(t *testing.T) {
	pinTTLs(t)
	for _, failure := range []error{agent.ErrSessionBusy, errors.New("resolve the compact agent")} {
		t.Run(failure.Error(), func(t *testing.T) {
			m, ws := newMockBusyUI(t)
			m.dialog = dialog.NewOverlay(passThroughDialog{})
			warmCaches(m, false)
			ws.EXPECT().AgentIsSessionBusy("s1").Return(false)
			ws.EXPECT().AgentSummarize(gomock.Any(), "s1").Return(failure)
			cmd := m.handleDialogMsg(dialog.ActionSummarize{SessionID: "s1"})
			require.NotNil(t, cmd)

			// NOTE: Another turn won the session after the UI's busy check.
			warmCaches(m, true)
			queued := []message.QueuedPrompt{{Prompt: "queued for the other turn"}}
			m.promptQueue, m.promptQueueItems = len(queued), queued
			m.textarea.SetValue("draft")
			stubBusyProbe(ws, true, true, permission.ModeManual, &workspace.ActiveAgent{})
			ws.EXPECT().AgentQueuedPromptsList("s1").Return(queued)

			failed, ok := cmd().(promptFailedMsg)
			require.True(t, ok)
			require.Equal(t, "s1", failed.sessionID)
			require.ErrorIs(t, failed.err, failure)
			require.Empty(t, failed.prompts)
			_, refresh := m.Update(failed)
			require.Contains(t, runCmds(m, refresh), util.NewErrorMsg(failure))
			require.Equal(t, "draft", m.textarea.Value())
			require.Equal(t, 1, m.promptQueue)
			require.Equal(t, queued, m.promptQueueItems)
		})
	}
}

// TestSummarizeRefusesItsOwnSessionBusy pins the other half: a summarize
// request for a session that is itself busy must still be refused, and
// must never reach AgentSummarize — the mock has no expectation for it, so
// any call to it would fail the test immediately.
func TestSummarizeRefusesItsOwnSessionBusy(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().AgentIsSessionBusy("current").Return(true)

	m := newSummarizeGateUI(t, ws)

	cmd := m.handleDialogMsg(dialog.ActionSummarize{SessionID: "current"})
	require.NotNil(t, cmd)
	msg := cmd()

	info, ok := msg.(util.InfoMsg)
	require.True(t, ok, "a busy session must report the warning message, got %T", msg)
	require.Equal(t, util.InfoTypeWarn, info.Type)
}
