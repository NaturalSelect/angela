package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/branchdiff"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/scratch"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/vscodemcp"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// describeTestChanges is what the git outputs stubbed by expectBranchChanges
// add up to, which is what the agent must be handed.
const describeTestChanges = "Commits (oldest first, at most 100):\n- feat: add x\n\n" +
	"Diffstat:\nx.txt | 1 +\n\n" +
	"Diff:\ndiff --git a/x.txt b/x.txt\n+x"

func expectBranchChanges(ws *MockWorkspace, base, head string) {
	ws.EXPECT().BranchChanges(gomock.Any(), base, head).Return(describeTestChanges, nil)
}

// TestHandleDialogMsg_ActionDescribe_EmptyBaseOpensArguments verifies that
// picking "Describe Branch Changes" from the palette asks for the branches
// first and touches neither git nor the model.
func TestHandleDialogMsg_ActionDescribe_EmptyBaseOpensArguments(t *testing.T) {
	t.Parallel()

	m := newHandleDialogUI(t, NewMockWorkspace(gomock.NewController(t)))

	cmd := m.handleDialogMsg(dialog.ActionDescribe{SessionID: "s1"})
	require.Nil(t, cmd)
	require.False(t, m.dialog.ContainsDialog(dialog.CommandsID), "the palette must close before the form opens")
	require.True(t, m.dialog.ContainsDialog(dialog.ArgumentsID))
}

// TestArgumentsDialog_DescribeFillsBaseAndHead verifies the form hands the
// typed branches to the action, trimmed, and keeps the session it was
// opened for.
func TestArgumentsDialog_DescribeFillsBaseAndHead(t *testing.T) {
	t.Parallel()

	a := argumentsDlg(t, []commands.Argument{
		{ID: "BASE", Title: "Base Branch", Required: true},
		{ID: "HEAD", Title: "Head Branch"},
	}, dialog.ActionDescribe{SessionID: "s1"})

	a.HandleMsg(keyMsg(" main "))
	a.HandleMsg(keyMsg("down"))
	a.HandleMsg(keyMsg("feature"))

	require.Equal(t, dialog.ActionDescribe{SessionID: "s1", Base: "main", Head: "feature"}, a.HandleMsg(keyMsg("enter")))
}

// TestArgumentsDialog_DescribeLeavesHeadEmpty verifies an untouched head
// reaches the action empty, which means the checked out commit.
func TestArgumentsDialog_DescribeLeavesHeadEmpty(t *testing.T) {
	t.Parallel()

	a := argumentsDlg(t, []commands.Argument{
		{ID: "BASE", Title: "Base Branch", Required: true},
		{ID: "HEAD", Title: "Head Branch"},
	}, dialog.ActionDescribe{})

	a.HandleMsg(keyMsg("main"))
	a.HandleMsg(keyMsg("down"))

	require.Equal(t, dialog.ActionDescribe{Base: "main"}, a.HandleMsg(keyMsg("enter")))
}

func TestHandleDialogMsg_ActionDescribe_OutsideVSCodeOpensViewer(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	expectBranchChanges(ws, "main", "feature")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "s1", "main", "feature", describeTestChanges).
		Return("## Summary\nAdds x.", nil)
	stubBusyProbe(ws, true, false, permission.ModeManual, &workspace.ActiveAgent{})
	ws.EXPECT().LSPGetStates().Return(nil).AnyTimes()

	m := newHandleDialogUI(t, ws)
	m.openInVSCode = func(context.Context, vscodemcp.OpenRequest) error {
		t.Error("the opener must not run outside VS Code")
		return nil
	}

	cmd := m.handleDialogMsg(dialog.ActionDescribe{SessionID: "s1", Base: "main", Head: "feature"})
	require.Equal(t, describingInfo, m.status.msg, "the user must be told the description is being written")

	ready, ok := workMsg(t, cmd).(describeReadyMsg)
	require.True(t, ok, "expected the description to come back for the viewer")
	require.Equal(t, "## Summary\nAdds x.", ready.description)
	require.NoError(t, ready.openErr)

	m.Update(ready)
	require.True(t, m.dialog.ContainsDialog(dialog.ViewerID))
	require.True(t, m.status.msg.IsEmpty(), "the pending notice must end")
}

// TestHandleDialogMsg_ActionDescribe_HeadDefaultsToCheckedOutCommit verifies
// an empty head compares against HEAD.
func TestHandleDialogMsg_ActionDescribe_HeadDefaultsToCheckedOutCommit(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	expectBranchChanges(ws, "main", "HEAD")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "", "main", "HEAD", describeTestChanges).
		Return("## Summary\nAdds x.", nil)

	m := newHandleDialogUI(t, ws)

	cmd := m.handleDialogMsg(dialog.ActionDescribe{Base: "main"})
	ready, ok := workMsg(t, cmd).(describeReadyMsg)
	require.True(t, ok)
	require.Equal(t, "HEAD", ready.head)
}

// TestHandleDialogMsg_ActionDescribe_InVSCodeWritesFileAndOpensIt verifies
// the description lands under the data directory's viewer directory, that
// exact path is handed to the opener, and no viewer is shown on top.
func TestHandleDialogMsg_ActionDescribe_InVSCodeWritesFileAndOpensIt(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	want := filepath.Join(dataDir, scratch.ViewerDir, describeViewerFile)

	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().Config().Return(&config.Config{Options: &config.Options{DataDirectory: dataDir}}).AnyTimes()
	expectBranchChanges(ws, "main", "feature")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "s1", "main", "feature", describeTestChanges).
		Return("## Summary\nAdds x.", nil)

	var opened vscodemcp.OpenRequest
	m := newHandleDialogUI(t, ws)
	m.caps.Env = uv.Environ{"TERM_PROGRAM=vscode"}
	m.openInVSCode = func(_ context.Context, req vscodemcp.OpenRequest) error {
		opened = req
		return nil
	}

	cmd := m.handleDialogMsg(dialog.ActionDescribe{SessionID: "s1", Base: "main", Head: "feature"})

	msg := workMsg(t, cmd)
	info, ok := msg.(util.InfoMsg)
	require.True(t, ok, "expected a result toast, got %T: %v", msg, msg)
	require.Equal(t, util.InfoTypeInfo, info.Type)
	require.False(t, m.dialog.ContainsDialog(dialog.ViewerID), "VS Code shows it, so no viewer")

	require.Equal(t, want, opened.Path)
	data, err := os.ReadFile(want)
	require.NoError(t, err)
	require.Equal(t, "## Summary\nAdds x.\n", string(data))
}

// TestHandleDialogMsg_ActionDescribe_OpenerFailureFallsBackToViewer verifies
// a failed VS Code open is not lost: the text is handed back so Update can
// show it in the TUI along with a warning.
func TestHandleDialogMsg_ActionDescribe_OpenerFailureFallsBackToViewer(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().Config().Return(&config.Config{Options: &config.Options{DataDirectory: t.TempDir()}}).AnyTimes()
	expectBranchChanges(ws, "main", "feature")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "", "main", "feature", describeTestChanges).
		Return("## Summary\nAdds x.", nil)
	stubBusyProbe(ws, true, false, permission.ModeManual, &workspace.ActiveAgent{})
	ws.EXPECT().LSPGetStates().Return(nil).AnyTimes()

	m := newHandleDialogUI(t, ws)
	m.caps.Env = uv.Environ{"TERM_PROGRAM=vscode"}
	m.openInVSCode = func(context.Context, vscodemcp.OpenRequest) error {
		return errors.New("code: not found")
	}

	cmd := m.handleDialogMsg(dialog.ActionDescribe{Base: "main", Head: "feature"})

	ready, ok := workMsg(t, cmd).(describeReadyMsg)
	require.True(t, ok, "expected the description to come back for the fallback")
	require.ErrorContains(t, ready.openErr, "code: not found")
	require.Equal(t, "## Summary\nAdds x.", ready.description)

	_, next := m.Update(ready)
	require.True(t, m.dialog.ContainsDialog(dialog.ViewerID))
	require.True(t, m.status.msg.IsEmpty(), "the pending notice must end")

	var warned bool
	for _, msg := range runCmds(m, next) {
		if info, ok := msg.(util.InfoMsg); ok && info.Type == util.InfoTypeWarn {
			warned = true
		}
	}
	require.True(t, warned, "the user must be told why VS Code was skipped")
}

func TestHandleDialogMsg_ActionDescribe_LiteralRefs(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().BranchChanges(gomock.Any(), "$(touch pwned)", "feature").
		Return("", errors.New(`unknown branch or commit "$(touch pwned)"`))

	m := newHandleDialogUI(t, ws)

	cmd := m.handleDialogMsg(dialog.ActionDescribe{Base: "$(touch pwned)", Head: "feature"})
	info, ok := workMsg(t, cmd).(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeError, info.Type)
	require.Contains(t, info.Msg, `unknown branch or commit "$(touch pwned)"`)
}

func TestRemoteDescribeUsesHostGitAndSharedViewer(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.sandboxActive = true
	m.caps.Env = uv.Environ{"TERM_PROGRAM=vscode"}
	r := startControl(t, m)
	r.attach()
	r.apply(panelKey(r.command("describe"), "enter"))
	base := r.receive("key").Panel
	require.Equal(t, dialog.ArgumentsID, base.ID)
	require.Equal(t, "Base Branch", base.Fields[0].Label)
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "main"}})
	require.Equal(t, "main", r.receive("paste").Panel.Input)
	advance := panelKey(base, "enter")
	r.apply(advance)
	head := r.receive("key").Panel
	require.Equal(t, "main", head.Fields[0].Value)
	require.Equal(t, "Head Branch", head.Fields[1].Label)
	require.Empty(t, head.Input)
	require.Nil(t, r.filter.Filter(m, r.queue(advance)), "a delayed Enter must not submit the next field")
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "feature"}})
	require.Equal(t, "feature", r.receive("paste").Panel.Input)

	expectBranchChanges(ws, "main", "feature")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "", "main", "feature", describeTestChanges).
		Return("## Summary\nAdds x.", nil)
	cmd := r.apply(panelKey(head, "enter"))
	require.True(t, r.receive("key").Notice.Pending)
	ready := workMsg(t, cmd).(describeReadyMsg)
	require.NoError(t, ready.openErr, "remote requests must not try the host editor")
	m.Update(ready)
	result := r.receive("result")
	require.Equal(t, &remote.Notice{}, result.Notice)
	require.Equal(t, dialog.ViewerID, result.Panel.ID)
	require.Equal(t, "## Summary\nAdds x.", result.Panel.Text)
	for _, key := range []string{"c", "y"} {
		require.Nil(t, r.filter.Filter(m, r.queue(panelKey(result.Panel, key))))
	}
	r.apply(panelKey(result.Panel, "esc"))
	require.Empty(t, r.receive("key").Panel.ID)
	require.True(t, m.sandboxActive)
}

func (r *testControl) describe() tea.Cmd {
	r.t.Helper()
	r.apply(panelKey(r.command("describe"), "enter"))
	base := r.receive("key").Panel
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "main"}})
	r.receive("paste")
	r.apply(panelKey(base, "enter"))
	head := r.receive("key").Panel
	cmd := r.apply(panelKey(head, "enter"))
	r.receive("key")
	require.NotNil(r.t, cmd)
	return cmd
}

func TestRemoteDescribeSurvivesSessions(t *testing.T) {
	pinTTLs(t)
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("listed=%t", listed), func(t *testing.T) {
			m, ws := remoteUI(t)
			r := startControl(t, m)
			r.attach()
			expectBranchChanges(ws, "main", "HEAD")
			ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "", "main", "HEAD", describeTestChanges).Return("Summary", nil)
			describe := r.describe()
			list := r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "s", Ctrl: true}})
			require.True(t, r.receive("key").Notice.Pending)
			if listed {
				ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{}, nil)
				m.Update(workMsg(t, list))
				require.Equal(t, dialog.SessionsID, r.receive("result").Panel.ID)
			}
			m.Update(workMsg(t, describe))
			require.True(t, m.dialog.ContainsDialog(dialog.ViewerID))
			result := r.receive("result")
			require.Equal(t, "Summary", result.Panel.Text)
			require.Nil(t, result.Notice, "the description must not clear a newer notice")
		})
	}
}

func TestRemoteDescribeDiscardsStaleResult(t *testing.T) {
	pinTTLs(t)
	for _, reason := range []string{"reconnect", "disconnect", "switch back", "newer description"} {
		t.Run(reason, func(t *testing.T) {
			m, ws := remoteUI(t)
			r := startControl(t, m)
			r.attach()
			expectBranchChanges(ws, "main", "HEAD")
			ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "", "main", "HEAD", describeTestChanges).Return("late result", nil)
			cmd := r.describe()
			switch reason {
			case "reconnect":
				r.attach()
			case "disconnect":
				m.com.Remote.Stop()
			case "switch back":
				m.session = &session.Session{ID: "other"}
				m.Update(plainMsg{})
				r.receive("result")
				m.session = nil
				m.Update(plainMsg{})
				r.receive("result")
			case "newer description":
				r.describe()
			}
			m.Update(workMsg(t, cmd))
			require.False(t, m.dialog.HasDialogs())
			require.Equal(t, r.seq, m.control.seq)
		})
	}
}

func TestRemoteDescribeFailureKeepsDetailsLocal(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.handleDescribe(dialog.ActionDescribe{})
	args := m.dialog.DialogLast().(*dialog.Arguments)
	args.SetValue("BASE", "main")
	r := startControl(t, m)
	base := r.attach().Panel
	r.apply(panelKey(base, "enter"))
	head := r.receive("key").Panel
	ws.EXPECT().BranchChanges(gomock.Any(), "main", "HEAD").Return("", errors.New("private git error"))
	cmd := r.apply(panelKey(head, "enter"))
	require.True(t, r.receive("key").Notice.Pending)
	m.Update(workMsg(t, cmd))
	n := r.receive("result").Notice
	require.Equal(t, "error", n.Level)
	require.NotContains(t, n.Text, "private")
	require.Contains(t, m.status.msg.Msg, "private git error")
}

// TestHandleDialogMsg_ActionDescribe_OutsideRepositoryWarns verifies a
// workspace that is not a git repository is reported as a warning and goes no
// further.
func TestHandleDialogMsg_ActionDescribe_OutsideRepositoryWarns(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().BranchChanges(gomock.Any(), "main", "HEAD").Return("", branchdiff.ErrNotRepository)

	m := newHandleDialogUI(t, ws)

	cmd := m.handleDialogMsg(dialog.ActionDescribe{Base: "main"})
	info, ok := workMsg(t, cmd).(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeWarn, info.Type)
	require.Contains(t, info.Msg, "git repository")
}

// TestHandleDialogMsg_ActionDescribe_NoChangesWarns verifies two sides that
// do not differ are a warning, not an error, and never reach the model.
func TestHandleDialogMsg_ActionDescribe_NoChangesWarns(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().BranchChanges(gomock.Any(), "main", "feature").
		Return("", fmt.Errorf("%w between main and feature", branchdiff.ErrNoChanges))

	m := newHandleDialogUI(t, ws)

	cmd := m.handleDialogMsg(dialog.ActionDescribe{Base: "main", Head: "feature"})
	info, ok := workMsg(t, cmd).(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeWarn, info.Type)
	require.Contains(t, info.Msg, "no changes between main and feature")
}

// TestHandleDialogMsg_ActionDescribe_GenerationErrorIsReported verifies a
// model failure surfaces as an error and opens nothing.
func TestHandleDialogMsg_ActionDescribe_GenerationErrorIsReported(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	expectBranchChanges(ws, "main", "feature")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "", "main", "feature", describeTestChanges).
		Return("", errors.New("model unavailable"))

	m := newHandleDialogUI(t, ws)
	m.openInVSCode = func(context.Context, vscodemcp.OpenRequest) error {
		t.Error("nothing was generated, so nothing may be opened")
		return nil
	}

	cmd := m.handleDialogMsg(dialog.ActionDescribe{Base: "main", Head: "feature"})
	info, ok := workMsg(t, cmd).(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeError, info.Type)
	require.Contains(t, info.Msg, "failed to generate change description")
	require.Contains(t, info.Msg, "model unavailable")
	require.False(t, m.dialog.ContainsDialog(dialog.ViewerID))
}

// TestHandleDialogMsg_ActionDescribe_RunsWhileSessionBusy pins that /describe
// runs without waiting on an active turn, matching /btw: neither opening the
// arguments form nor generating the description queries AgentIsSessionBusy or
// alters the main-turn busy state.
func TestHandleDialogMsg_ActionDescribe_RunsWhileSessionBusy(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	expectBranchChanges(ws, "main", "feature")
	ws.EXPECT().AgentGenerateChangeDescription(gomock.Any(), "s1", "main", "feature", describeTestChanges).
		Return("## Summary\nAdds x.", nil)

	m := newHandleDialogUI(t, ws)
	m.agentBusyCache.set(true)
	m.sessionBusyCache.set(true)

	require.Nil(t, m.handleDialogMsg(dialog.ActionDescribe{SessionID: "s1"}))
	require.True(t, m.dialog.ContainsDialog(dialog.ArgumentsID))
	require.True(t, m.isAgentBusy())
	require.True(t, m.isSessionBusy())

	m.handleDialogMsg(keyMsg("main"))
	m.handleDialogMsg(keyMsg("down"))
	m.handleDialogMsg(keyMsg("feature"))
	cmd := m.handleDialogMsg(keyMsg("enter"))
	require.False(t, m.dialog.ContainsDialog(dialog.ArgumentsID))
	require.True(t, m.isAgentBusy(), "describe must not disturb the main-turn busy state")
	require.True(t, m.isSessionBusy(), "describe must not disturb the session busy state")

	ready, ok := workMsg(t, cmd).(describeReadyMsg)
	require.True(t, ok, "expected the description to come back while the session is busy")
	require.Equal(t, "## Summary\nAdds x.", ready.description)
}
