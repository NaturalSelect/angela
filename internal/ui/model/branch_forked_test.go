package model

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// TestBranchForkedNotifiesWhenNotOnScreen pins the common case: a branch
// forked from a session other than the one on screen must reach the user
// as a toast, since nothing already visible shows that it exists.
func TestBranchForkedNotifiesWhenNotOnScreen(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	ws.EXPECT().ParseAgentToolSessionID("msg-1$$call-1").Return("msg-1", "call-1", true)

	_, cmd := m.Update(pubsub.Event[notify.Notification]{
		Type: pubsub.CreatedEvent,
		Payload: notify.Notification{
			Type:         notify.TypeBranchForked,
			SessionID:    "msg-1$$call-1",
			SessionTitle: "fix the flaky test",
		},
	})

	require.NotNil(t, cmd, "a fork off screen must be surfaced")
	info, ok := cmd().(util.InfoMsg)
	require.True(t, ok, "expected a util.InfoMsg toast, got %T", cmd())
	require.Contains(t, info.Msg, "fix the flaky test")
}

func TestBranchForkedWhileViewingChild(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	m.session.ParentSessionID = "parent"
	m.textarea.Blur()
	warmCaches(m, false)
	require.True(t, m.viewingSubAgent())
	ws.EXPECT().AgentIsSessionBranch("s1").Return(true)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "", transcriptPageSize).
		Return(message.Page{Messages: []message.Message{prompt("first", 1), prompt("second", 2)}}, nil)
	fork := notify.Notification{Type: notify.TypeBranchForked, SessionID: "s1"}
	msgs := runCmds(m, m.handleAgentNotification(fork))
	opening := prompt("opening", 3)
	m.handleMessageEvent(pubsub.Event[message.Message]{Type: pubsub.CreatedEvent, Payload: opening})
	for _, text := range []string{"draft", "latest"} {
		updated := opening.Clone()
		updated.SetContent(text)
		m.handleMessageEvent(pubsub.Event[message.Message]{Type: pubsub.UpdatedEvent, Payload: updated})
	}
	for _, msg := range msgs {
		if page, ok := msg.(sessionMessagesMsg); ok {
			m.handleSessionMessages(page)
		}
	}
	require.Equal(t, 3, m.chat.Len())
	for _, id := range []string{"first", "second", "opening"} {
		require.NotNil(t, m.chat.MessageItem(id))
	}
	require.Contains(t, renderedItem(m.chat.MessageItem("opening")), "latest")
	require.True(t, m.viewingBranch())
	require.True(t, m.textarea.Focused())
	require.Equal(t, uiFocusEditor, m.focus)
}

func TestBranchForkedDuringChildLoad(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	child := &session.Session{ID: "child", ParentSessionID: m.currentSessionID()}
	load := loadSessionMsg{session: child, branchEventGen: m.branchEventGen}
	ws.EXPECT().ParseAgentToolSessionID(child.ID).Return("", "", false)
	m.handleAgentNotification(notify.Notification{Type: notify.TypeBranchForked, SessionID: child.ID})
	ws.EXPECT().AgentIsSessionBranch(child.ID).Return(true)
	cmds := m.activateSession(load)
	require.NotEmpty(t, cmds)
	status, ok := cmds[0]().(branchStatusMsg)
	require.True(t, ok)
	m.applyBranchStatus(status)
	require.True(t, m.viewingBranch())
	require.True(t, m.textarea.Focused())
}

func TestBranchForkedIgnoresOutOfOrderProbes(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	m.session.ParentSessionID = "parent"
	fork := notify.Notification{Type: notify.TypeBranchForked, SessionID: m.currentSessionID()}
	end := notify.Notification{Type: notify.TypeBranchEnded, SessionID: m.currentSessionID()}
	ws.EXPECT().AgentIsSessionBranch(m.currentSessionID()).Return(false)
	before := m.dispatchBranchStatusRefresh()().(branchStatusMsg)
	ws.EXPECT().AgentIsSessionBranch(m.currentSessionID()).Return(true).Times(2)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "", transcriptPageSize).Return(message.Page{}, nil)
	runCmds(m, m.handleAgentNotification(fork))
	m.applyBranchStatus(before)
	require.True(t, m.viewingBranch())
	delayed := m.handleAgentNotification(fork)().(branchStatusMsg)
	m.handleAgentNotification(end)
	m.applyBranchStatus(delayed)
	require.True(t, m.viewingSubAgent())
	require.False(t, m.textarea.Focused())
}

func TestBranchForkedTitleTranslation(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	ws.EXPECT().ParseAgentToolSessionID("msg-1$$call-1").Return("msg-1", "call-1", true).Times(2)
	event := notify.Notification{
		Type:                    notify.TypeBranchForked,
		SessionID:               "msg-1$$call-1",
		SessionTitle:            "Login issue",
		SessionTitleTranslation: "登录问题",
	}
	for _, show := range []bool{true, false} {
		m.translation.Enabled = show
		cmd := m.handleAgentNotification(event)
		require.NotNil(t, cmd)
		info := cmd().(util.InfoMsg)
		if show {
			require.Contains(t, info.Msg, event.SessionTitleTranslation)
			require.NotContains(t, info.Msg, event.SessionTitle)
		} else {
			require.Contains(t, info.Msg, event.SessionTitle)
			require.NotContains(t, info.Msg, event.SessionTitleTranslation)
		}
	}
}

// TestBranchForkedStaysQuietWhenOnScreen pins the other side: when the
// agent tool call that forked the branch is already part of the
// transcript on screen, its waiting state is visible there, so a toast
// would only repeat what the user can already see.
func TestBranchForkedStaysQuietWhenOnScreen(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	ws.EXPECT().ParseAgentToolSessionID("msg-1$$call-1").Return("msg-1", "call-1", true)
	m.chat.SetMessages(agentItem(m, "msg-1", "call-1"))

	_, cmd := m.Update(pubsub.Event[notify.Notification]{
		Type: pubsub.CreatedEvent,
		Payload: notify.Notification{
			Type:         notify.TypeBranchForked,
			SessionID:    "msg-1$$call-1",
			SessionTitle: "fix the flaky test",
		},
	})

	require.Nil(t, cmd, "a fork already visible on screen needs no extra notification")
}

// TestBranchForkedNotifiesWhenSessionIDDoesNotParse pins that a branch
// session ID which fails to parse is treated the same as one that
// simply isn't on screen: branchForkVisible has nothing to look up,
// so it must fail closed to "not visible" rather than silently
// swallowing the notification.
func TestBranchForkedNotifiesWhenSessionIDDoesNotParse(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	ws.EXPECT().ParseAgentToolSessionID("not-a-real-session-id").Return("", "", false)

	cmd := m.handleBranchForked(notify.Notification{
		Type:         notify.TypeBranchForked,
		SessionID:    "not-a-real-session-id",
		SessionTitle: "fix the flaky test",
	})

	require.NotNil(t, cmd, "an unparseable session id must not be treated as already visible")
	info, ok := cmd().(util.InfoMsg)
	require.True(t, ok, "expected a util.InfoMsg toast, got %T", cmd())
	require.Contains(t, info.Msg, "fix the flaky test")
}

// TestBranchForkVisibleFalseWhenDependenciesMissing pins the guard
// clause ahead of the session-ID lookup: a UI missing its chat model
// or workspace (as happens before either finishes wiring up) must
// report "not visible" instead of dereferencing them.
func TestBranchForkVisibleFalseWhenDependenciesMissing(t *testing.T) {
	var m UI
	require.False(t, m.branchForkVisible("anything"),
		"a zero-value UI has no chat or workspace to check against")
}

// TestBranchEndedFreezesAnIdleViewedBranch pins that a background branch
// ended from outside while idle (e.g. AgentStop or session deletion) freezes
// the view immediately instead of leaving its editor active until the next
// turn.
func TestBranchEndedFreezesAnIdleViewedBranch(t *testing.T) {
	pinTTLs(t)

	m, _ := newMockBusyUI(t)
	m.session.ParentSessionID = "parent-1"
	m.sessionIsBranch = true
	m.textarea.Focus()
	warmCaches(m, false)

	m.Update(pubsub.Event[notify.Notification]{
		Type: pubsub.CreatedEvent,
		Payload: notify.Notification{
			Type:      notify.TypeBranchEnded,
			SessionID: "s1",
		},
	})
	require.False(t, m.sessionIsBranch)
	require.True(t, m.viewingSubAgent())
	require.False(t, m.textarea.Focused())
	require.Equal(t, uiFocusMain, m.focus)
}

func TestBranchPromptRejectedAfterEndRestoresDraft(t *testing.T) {
	t.Parallel()
	m, ws := newMockBusyUI(t)
	m.session.ParentSessionID = "parent"
	m.sessionIsBranch = true
	warmCaches(m, false)
	prompt := message.QueuedPrompt{Prompt: "Unsent question", Attachments: []message.Attachment{{FileName: "example.txt"}}}
	ws.EXPECT().AgentReadyErr().Return(nil)
	submit := m.submitMessage(prompt)
	m.handleAgentNotification(notify.Notification{Type: notify.TypeBranchEnded, SessionID: m.session.ID})
	require.True(t, m.viewingSubAgent())
	ws.EXPECT().AgentRun(gomock.Any(), m.session.ID, prompt).Return(agent.ErrBranchNotReady)
	msgs := runCmds(m, submit)
	require.Len(t, msgs, 1)
	failed := msgs[0].(promptFailedMsg)
	m.textarea.SetValue("new draft")
	m.Update(failed)
	require.Equal(t, "Unsent question\n\nnew draft", m.textarea.Value())
	require.Equal(t, prompt.Attachments, m.attachments.List())
}

func TestBranchEndedForAnotherSessionDoesNothing(t *testing.T) {
	pinTTLs(t)

	m, _ := newMockBusyUI(t)
	m.session.ParentSessionID = "parent-1"
	m.sessionIsBranch = true
	warmCaches(m, false)

	_, cmd := m.Update(pubsub.Event[notify.Notification]{
		Type: pubsub.CreatedEvent,
		Payload: notify.Notification{
			Type:      notify.TypeBranchEnded,
			SessionID: "other-branch",
		},
	})

	require.Nil(t, cmd)
	require.True(t, m.sessionIsBranch)
}
