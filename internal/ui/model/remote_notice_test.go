package model

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

func TestRemoteTitleNotice(t *testing.T) {
	pinTTLs(t)
	for _, tc := range []struct {
		name  string
		err   error
		level string
		text  string
	}{
		{"success", nil, "success", "Session title updated"},
		{"busy", agent.ErrSessionBusy, "warning", "busy"},
		{"failure", errors.New("private provider key"), "error", "Check the host"},
		{"cancel", context.Canceled, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ws := remoteUI(t)
			m.state, m.session = uiChat, &session.Session{ID: "s1"}
			warmCaches(m, false)
			r := startControl(t, m)
			r.attach()
			ws.EXPECT().AgentRegenerateTitle(gomock.Any(), "s1", "").Return(tc.err)
			cmd := m.generateSessionTitle("s1", "")
			m.Update(plainMsg{})
			pending := r.receive("result").Notice
			require.True(t, pending.Pending)
			require.Contains(t, pending.Text, "Generating")
			for _, result := range runCmds(m, cmd) {
				m.Update(result)
			}
			n := r.receive("result").Notice
			require.Equal(t, tc.level, n.Level)
			require.Contains(t, n.Text, tc.text)
			require.False(t, n.Pending)
			if tc.err != nil && tc.err != context.Canceled {
				require.Contains(t, m.status.msg.Msg, tc.err.Error())
				require.NotContains(t, n.Text, "private")
			}
		})
	}
}

func TestRemoteNoticeLifetime(t *testing.T) {
	pinTTLs(t)
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, false)
	r := startControl(t, m)
	r.attach()
	start := func(text string) *remoteOperation {
		t.Helper()
		target := m.startRemoteNotice(text)
		m.Update(plainMsg{})
		require.Equal(t, &remote.Notice{Level: "info", Text: text, Pending: true}, r.receive("result").Notice)
		return target
	}
	first := start("First")
	second := start("Second")
	late := first.failed(errors.New("private"), "Late failure")
	m.Update(late)
	m.Update(util.ClearStatusMsg{})
	m.Update(remoteNoticeExpired{first})
	require.Equal(t, r.seq, m.control.seq)
	m.Update(second.result(util.NewInfoMsg("private result"), "success", "Done"))
	require.Equal(t, &remote.Notice{Level: "success", Text: "Done"}, r.receive("result").Notice)
	m.Update(util.ClearStatusMsg{})
	m.Update(remoteNoticeExpired{first})
	require.Equal(t, r.seq, m.control.seq)
	m.Update(remoteNoticeExpired{second})
	require.Equal(t, &remote.Notice{}, r.receive("result").Notice)

	old := start("Before reconnect")
	require.Equal(t, &remote.Notice{}, r.attach().Notice)
	m.Update(old.failed(errors.New("private"), "Late failure"))
	require.Equal(t, r.seq, m.control.seq)
	old = start("Before pause")
	m.openDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	m.Update(util.NewInfoMsg("private credentials"))
	m.dialog.CloseDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	require.Equal(t, &remote.Notice{}, r.receive("snapshot").Notice)
	m.Update(old.failed(errors.New("private"), "Late failure"))
	require.Equal(t, r.seq, m.control.seq)
	old = start("Before switch")
	for _, id := range []string{"s2", "s1"} {
		m.session = &session.Session{ID: id}
		m.Update(plainMsg{})
		require.Equal(t, &remote.Notice{}, r.receive("result").Notice)
	}
	m.Update(old.failed(errors.New("private"), "Late failure"))
	require.Equal(t, r.seq, m.control.seq)
}

func TestRemoteReloadKeepsReportLocal(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.transcript = transcriptWindow{sessionID: "s1"}
	warmCaches(m, false)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	r.attach()
	const sensitive = "https://private.invalid/oauth?code=private"
	ws.EXPECT().Reload(gomock.Any()).Return("Report\nWarning: "+sensitive, nil)
	ws.EXPECT().TranslationPolicy().Return(config.TranslationPolicy{})
	cmd := r.apply(panelKey(r.command("reload"), "enter"))
	require.True(t, r.receive("key").Notice.Pending)
	m.Update(workMsg(t, cmd))
	delta := r.receive("result")
	require.Equal(t, "warning", delta.Notice.Level)
	require.Contains(t, m.chat.MessageItem(delta.Viewport.IDs[0]).RawRender(120), sensitive)
	snap := r.attach()
	page := r.history(snap.Screen.HistoryCursor)
	require.Contains(t, page.Items[0].Text, "warnings")
	for _, payload := range []any{delta, snap, page} {
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		require.NotContains(t, string(data), "private")
	}
}

func TestRemoteCommitNotice(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	ws.EXPECT().StagedDiff(gomock.Any()).Return("+change", nil)
	ws.EXPECT().AgentGenerateCommitMessage(gomock.Any(), "", "+change").Return("fix: add y", nil)
	ws.EXPECT().CommitStaged(gomock.Any(), "fix: add y").Return(errors.New("gpg failed to sign: private path"))
	cmd := r.apply(panelKey(r.command("commit"), "enter"))
	require.True(t, r.receive("key").Notice.Pending)
	for _, result := range runCmds(m, cmd) {
		m.Update(result)
	}
	n := r.receive("result").Notice
	require.Equal(t, "error", n.Level)
	require.NotContains(t, n.Text, "private")
	require.Contains(t, m.status.msg.Msg, "private path")
}

func TestRemoteMissingSideQuestionNotice(t *testing.T) {
	pinTTLs(t)
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	notice := m.startRemoteNotice("Asking side question")
	m.Update(plainMsg{})
	require.True(t, r.receive("result").Notice.Pending)
	m.Update(sideQuestionAnsweredMsg{notice: notice, pendingID: "gone", err: errors.New("private error")})
	n := r.receive("result").Notice
	require.Equal(t, "error", n.Level)
	require.NotContains(t, n.Text, "private")
	require.Contains(t, n.Text, "side question")
}

func TestRemoteSessionNotices(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, true)
	r := startControl(t, m)
	r.attach()
	r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "n", Ctrl: true}})
	require.Equal(t, "warning", r.receive("key").Notice.Level)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s2", Title: "Next"}}}, nil)
	cmd := r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "s", Ctrl: true}})
	require.True(t, r.receive("key").Notice.Pending)
	m.Update(workMsg(t, cmd))
	listed := r.receive("result")
	require.Equal(t, &remote.Notice{}, listed.Notice)
	require.Equal(t, dialog.SessionsID, listed.Panel.ID)
	ws.EXPECT().GetSession(gomock.Any(), "s2").Return(session.Session{ID: "s2"}, nil)
	ws.EXPECT().ListSessionHistory(gomock.Any(), "s2").Return(nil, nil)
	ws.EXPECT().FileTrackerListReadFiles(gomock.Any(), "s2").Return(nil, nil)
	ws.EXPECT().AgentIsSessionBranch("s2").Return(false)
	ws.EXPECT().SetCurrentSession(gomock.Any(), "s2").Return(nil)
	cmd = r.apply(panelKey(listed.Panel, "enter"))
	require.True(t, r.receive("key").Notice.Pending)
	m.Update(workMsg(t, cmd))
	require.True(t, r.receive("session").Notice.Pending)
	m.Update(sessionMessagesMsg{transcriptRead: m.loadingTranscript, err: errors.New("private path")})
	n := r.receive("result").Notice
	require.Equal(t, "error", n.Level)
	require.NotContains(t, n.Text, "private")
}

func TestRemoteQueueRecoveryFailure(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, false)
	m.promptQueue = 1
	m.textarea.SetValue("draft")
	ws.EXPECT().AgentTakeQueuedPrompts("s1").Return(nil, errors.New("private backend error"))
	r := startControl(t, m)
	r.attach()
	cmd := m.restoreQueueOnAgentError("s1")
	m.Update(plainMsg{})
	require.True(t, r.receive("result").Notice.Pending)
	m.Update(workMsg(t, cmd))
	delta := r.receive("result")
	require.Equal(t, "warning", delta.Notice.Level)
	require.Contains(t, delta.Notice.Text, "still queued")
	require.NotContains(t, delta.Notice.Text, "private")
	require.Equal(t, 1, m.promptQueue)
	require.Equal(t, "draft", m.textarea.Value())
}

func TestRemoteQueueFallback(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, true)
	m.promptQueue = 1
	m.promptQueueItems = []message.QueuedPrompt{{Prompt: "queued"}}
	ws.EXPECT().AgentTakeQueuedPrompts("s1").Return(nil, errors.New("private"))
	ws.EXPECT().AgentClearQueue("s1")
	r := startControl(t, m)
	r.attach()
	cmd := r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "esc"}})
	require.True(t, r.receive("key").Notice.Pending)
	m.Update(workMsg(t, cmd))
	delta := r.receive("result")
	require.Equal(t, "queued", delta.Editor.Draft)
	require.Equal(t, "warning", delta.Notice.Level)
	require.Contains(t, delta.Notice.Text, "attachments may be missing")
	require.NotContains(t, delta.Notice.Text, "private")
}
