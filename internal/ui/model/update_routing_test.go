package model

import (
	"errors"
	"maps"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/anim"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/completions"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// mockInlineEditor combines three gomock-generated doubles into one
// concrete value so it satisfies every interface the UI type-asserts an
// activeInline component against: MouseClickableEditor (which embeds
// InlineEditor), PasteableEditor, and common.WheelScrollable. mockgen
// generates one mock per interface; embedding all three lets Update's
// activeInline routing branches be driven and verified through .EXPECT()
// like every other gomock-backed double in this package, instead of a
// hand-rolled fake with boolean fields a test reads after the fact.
type mockInlineEditor struct {
	*MockMouseClickableEditor
	*MockPasteableEditor
	*MockWheelScrollable
}

func newMockInlineEditor(ctrl *gomock.Controller) *mockInlineEditor {
	return &mockInlineEditor{
		MockMouseClickableEditor: NewMockMouseClickableEditor(ctrl),
		MockPasteableEditor:      NewMockPasteableEditor(ctrl),
		MockWheelScrollable:      NewMockWheelScrollable(ctrl),
	}
}

var (
	_ dialog.InlineEditor         = (*mockInlineEditor)(nil)
	_ dialog.MouseClickableEditor = (*mockInlineEditor)(nil)
	_ dialog.PasteableEditor      = (*mockInlineEditor)(nil)
	_ common.WheelScrollable      = (*mockInlineEditor)(nil)
)

func TestUpdate_EnvMsg_DetectsWindowsTerminal(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	require.False(t, m.sendProgressBar)

	m.Update(tea.EnvMsg{"WT_SESSION"})

	require.True(t, m.sendProgressBar)
}

func TestUpdate_ModeReportMsg_UpdatesNotificationBackend(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.notifyBackend = nil

	m.Update(tea.ModeReportMsg{})

	require.NotNil(t, m.notifyBackend)
}

func TestUpdate_UnknownOscEvent_UpdatesNotificationBackend(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.notifyBackend = nil

	m.Update(uv.UnknownOscEvent(""))

	require.NotNil(t, m.notifyBackend)
}

func TestUpdate_FocusAndBlurMsg(t *testing.T) {
	t.Parallel()

	t.Run("focus marks the window focused", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.notifyWindowFocused = false

		m.Update(tea.FocusMsg{})

		require.True(t, m.notifyWindowFocused)
	})

	t.Run("blur clears window focus", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.notifyWindowFocused = true

		m.Update(tea.BlurMsg{})

		require.False(t, m.notifyWindowFocused)
	})
}

func TestUpdate_SessionMessagesMsg(t *testing.T) {
	t.Parallel()

	t.Run("matching session applies the transcript", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}

		m.loadSessionMessagesCmd("s1")
		m.Update(sessionMessagesMsg{transcriptRead: m.loadingTranscript, lastUserMessageTime: 42})

		require.EqualValues(t, 42, m.lastUserMessageTime)
	})

	t.Run("stale session is dropped", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}
		m.lastUserMessageTime = 7

		m.loadSessionMessagesCmd("some-other-session")
		m.Update(sessionMessagesMsg{transcriptRead: m.loadingTranscript, lastUserMessageTime: 99})

		require.EqualValues(t, 7, m.lastUserMessageTime,
			"a load for a session the user navigated away from must not overwrite state")
	})
}

func TestUpdate_TransparentToggledMsg(t *testing.T) {
	// Not t.Parallel(): the "enabled" subtest pins package-level TTL
	// globals (pinTTLs), which would race against unrelated parallel
	// tests reading them through Update's TTL backstop.

	t.Run("enabled", func(t *testing.T) {
		pinTTLs(t)
		m, _ := newMockBusyUI(t)
		warmCaches(m, false)

		_, cmd := m.Update(transparentToggledMsg{on: true})

		require.True(t, m.isTransparent)
		found := false
		for _, msg := range runCmds(m, cmd) {
			if info, ok := msg.(util.InfoMsg); ok && info.Msg == "Transparent background enabled" {
				found = true
			}
		}
		require.True(t, found, "expected an info message reporting the enabled status")
	})

	t.Run("disabled", func(t *testing.T) {
		m, _ := newMockBusyUI(t)
		m.isTransparent = true

		m.Update(transparentToggledMsg{on: false})

		require.False(t, m.isTransparent)
	})
}

func TestUpdate_SummaryDisplayToggledMsg(t *testing.T) {
	// Not t.Parallel(): pinTTLs pins package-level TTL globals, which
	// would race against unrelated parallel tests (see the transparent
	// test above).

	tests := []struct {
		name       string
		show       bool
		wantFolded bool
		wantInfo   string
	}{
		{"shown", true, false, "Summaries shown"},
		{"folded", false, true, "Summaries folded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pinTTLs(t)
			m, _ := newMockBusyUI(t)
			warmCaches(m, false)
			m.chat.SetSummaryFolded(!tt.wantFolded)

			_, cmd := m.Update(summaryDisplayToggledMsg{show: tt.show})

			require.Equal(t, tt.wantFolded, m.chat.SummaryFolded())
			found := false
			for _, msg := range runCmds(m, cmd) {
				if info, ok := msg.(util.InfoMsg); ok && info.Msg == tt.wantInfo {
					found = true
				}
			}
			require.True(t, found, "expected an info message %q", tt.wantInfo)
		})
	}
}

func TestUpdate_AgentRunSubmittedMsg_DispatchesRefreshes(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	_, cmd := m.Update(agentRunSubmittedMsg{})

	require.NotNil(t, cmd)
}

func TestUpdate_LoadSessionMsg(t *testing.T) {
	t.Parallel()

	t.Run("applies the session and switches to chat", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		child := &session.Session{ID: "child1"}

		m.Update(loadSessionMsg{session: child})

		require.Same(t, child, m.session)
		require.Equal(t, uiChat, m.state)
	})

	t.Run("enterFrame pushes the session stack", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		frame := &sessionStackFrame{id: "parent1", title: "Parent"}

		m.Update(loadSessionMsg{session: &session.Session{ID: "child1"}, enterFrame: frame})

		require.Len(t, m.sessionStack, 1)
		require.Equal(t, "parent1", m.sessionStack[0].id)
	})

	t.Run("leaveLevel pops the session stack", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.sessionStack = []sessionStackFrame{{id: "parent1"}}

		m.Update(loadSessionMsg{session: &session.Session{ID: "parent1"}, leaveLevel: true})

		require.Empty(t, m.sessionStack)
	})

	t.Run("clearStack empties the session stack", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.sessionStack = []sessionStackFrame{{id: "a"}, {id: "b"}}

		m.Update(loadSessionMsg{session: &session.Session{ID: "top"}, clearStack: true})

		require.Nil(t, m.sessionStack)
	})

	t.Run("a branch keeps the editor focused", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.focus = uiFocusEditor

		m.Update(loadSessionMsg{
			session:  &session.Session{ID: "branch1", ParentSessionID: "parent1"},
			isBranch: true,
		})

		require.Equal(t, uiFocusEditor, m.focus)
	})

	t.Run("a non-branch child session moves focus to the chat", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.focus = uiFocusEditor

		m.Update(loadSessionMsg{
			session:  &session.Session{ID: "child1", ParentSessionID: "parent1"},
			isBranch: false,
		})

		require.Equal(t, uiFocusMain, m.focus)
	})

	t.Run("forceCompactMode enables compact mode", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.forceCompactMode = true

		m.Update(loadSessionMsg{session: &session.Session{ID: "s1"}})

		require.True(t, m.isCompact)
	})
}

func TestUpdate_SessionFilesUpdatesMsg_StartsLSPs(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	files := []SessionFile{{LatestVersion: history.File{Path: "main.go"}}}

	_, cmd := m.Update(sessionFilesUpdatesMsg{sessionID: m.currentSessionID(), sessionFiles: files})

	require.Equal(t, files, m.sessionFiles)
	require.NotNil(t, cmd)
}

func TestUpdate_SendMessageMsg_RoutesToSendMessage(t *testing.T) {
	pinTTLs(t)

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return((*config.Config)(nil)).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	ws.EXPECT().AgentReadyErr().Return(errors.New("agent not ready"))
	m := newBusyUIWithWorkspace(ws)
	warmCaches(m, false)

	_, cmd := m.Update(sendMessageMsg{prompt: message.QueuedPrompt{Prompt: "hello"}})

	require.NotNil(t, cmd)
	found := false
	for _, msg := range runCmds(m, cmd) {
		if info, ok := msg.(util.InfoMsg); ok && info.Type == util.InfoTypeError {
			found = true
		}
	}
	require.True(t, found, "an unready agent must report an error, not silently drop the send")
}

func TestUpdate_UserCommandsLoadedMsg(t *testing.T) {
	t.Parallel()

	t.Run("without a Commands dialog it just stores the commands", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		m.Update(userCommandsLoadedMsg{Commands: []commands.CustomCommand{{}}})

		require.Len(t, m.customCommands, 1)
	})

	t.Run("with a Commands dialog open it forwards the commands", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		ws := NewMockWorkspace(ctrl)
		ws.EXPECT().Config().Return(&config.Config{}).AnyTimes()
		ws.EXPECT().WorkingDir().Return("").AnyTimes()
		ws.EXPECT().CanEnterSandbox().Return(true).AnyTimes()
		ws.EXPECT().PermissionYoloSkipMerge().Return(true).AnyTimes()
		ws.EXPECT().DataMaskingPolicy().Return(config.DataMaskingPolicy{})
		m := newBusyUIWithWorkspace(ws)
		m.openCommandsDialog()
		require.True(t, m.dialog.ContainsDialog(dialog.CommandsID))

		m.Update(userCommandsLoadedMsg{Commands: []commands.CustomCommand{{}}})

		require.Len(t, m.customCommands, 1)
		_, ok := m.dialog.Dialog(dialog.CommandsID).(*dialog.Commands)
		require.True(t, ok)
	})
}

func TestUpdate_MCPStateChangedMsg_NoPendingAuthIsNoOp(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return((*config.Config)(nil)).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	ws.EXPECT().MCPPendingAuth().Return(nil)
	m := newBusyUIWithWorkspace(ws)

	m.Update(mcpStateChangedMsg{states: map[string]mcp.ClientInfo{}})

	require.False(t, m.dialog.ContainsDialog(dialog.MCPAuthID))
}

func TestUpdate_MCPPromptsLoadedMsg(t *testing.T) {
	t.Parallel()

	t.Run("without a Commands dialog it just stores the prompts", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		m.Update(mcpPromptsLoadedMsg{Prompts: []commands.MCPPrompt{{}}})

		require.Len(t, m.mcpPrompts, 1)
	})

	t.Run("with a Commands dialog open it forwards the prompts", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		ws := NewMockWorkspace(ctrl)
		ws.EXPECT().Config().Return(&config.Config{}).AnyTimes()
		ws.EXPECT().WorkingDir().Return("").AnyTimes()
		ws.EXPECT().CanEnterSandbox().Return(true).AnyTimes()
		ws.EXPECT().PermissionYoloSkipMerge().Return(true).AnyTimes()
		ws.EXPECT().DataMaskingPolicy().Return(config.DataMaskingPolicy{})
		m := newBusyUIWithWorkspace(ws)
		m.openCommandsDialog()

		m.Update(mcpPromptsLoadedMsg{Prompts: []commands.MCPPrompt{{}}})

		require.Len(t, m.mcpPrompts, 1)
	})
}

func TestUpdate_PromptHistoryLoadedMsg_SetsFields(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.promptHistory.index = 3
	m.promptHistory.draft = editorText{text: "unsent"}

	m.Update(promptHistoryLoadedMsg{sessionID: "s1", messages: []editorText{{text: "one"}, {text: "two"}}})

	require.Equal(t, []editorText{{text: "one"}, {text: "two"}}, m.promptHistory.messages)
	require.Equal(t, -1, m.promptHistory.index)
	require.Empty(t, m.promptHistory.draft)
}

func TestUpdate_CloseDialogMsg_ClosesFrontDialog(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

	m.Update(closeDialogMsg{})

	require.False(t, m.dialog.HasDialogs())
}

func TestUpdate_SessionEvent(t *testing.T) {
	t.Parallel()

	t.Run("deleting the current session returns to landing", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}

		m.Update(pubsub.Event[session.Session]{Type: pubsub.DeletedEvent, Payload: session.Session{ID: "s1"}})

		require.Nil(t, m.session)
	})

	t.Run("deleting a different session is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}

		m.Update(pubsub.Event[session.Session]{Type: pubsub.DeletedEvent, Payload: session.Session{ID: "other"}})

		require.NotNil(t, m.session)
		require.Equal(t, "s1", m.session.ID)
	})

	t.Run("an update for the current session refreshes it in place", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1", Title: "old"}

		m.Update(pubsub.Event[session.Session]{Type: pubsub.UpdatedEvent, Payload: session.Session{ID: "s1", Title: "new"}})

		require.Equal(t, "new", m.session.Title)
	})
}

func TestUpdate_MessageEvent(t *testing.T) {
	t.Parallel()

	t.Run("without a current session it is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = nil

		require.NotPanics(t, func() {
			m.Update(pubsub.Event[message.Message]{Payload: message.Message{ID: "m1", SessionID: "s1"}})
		})
	})

	t.Run("a created message for the current session is appended", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}
		before := m.chat.Len()

		m.Update(pubsub.Event[message.Message]{
			Type: pubsub.CreatedEvent,
			Payload: message.Message{
				ID:        "m1",
				Role:      message.User,
				SessionID: "s1",
				CreatedAt: 100,
			},
		})

		require.Greater(t, m.chat.Len(), before)
	})

	t.Run("a deleted message for the current session is removed", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}
		m.Update(pubsub.Event[message.Message]{
			Type: pubsub.CreatedEvent,
			Payload: message.Message{
				ID:        "m1",
				Role:      message.User,
				SessionID: "s1",
			},
		})
		require.NotNil(t, m.chat.MessageItem("m1"))

		m.Update(pubsub.Event[message.Message]{
			Type:    pubsub.DeletedEvent,
			Payload: message.Message{ID: "m1", SessionID: "s1"},
		})

		require.Nil(t, m.chat.MessageItem("m1"))
	})

	t.Run("a message for a different session routes to the child-session handler", func(t *testing.T) {
		t.Parallel()
		m, ws := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}
		ws.EXPECT().ParseAgentToolSessionID("child-session").Return("", "", false)

		require.NotPanics(t, func() {
			m.Update(pubsub.Event[message.Message]{
				Type:    pubsub.CreatedEvent,
				Payload: message.Message{ID: "m1", SessionID: "child-session"},
			})
		})
	})
}

// TestObserveToolCallTracksNewCalls pins that a tool call appearing for
// the first time — whether the message that carries it is brand new or an
// existing one being updated mid-stream — starts the clock the turn
// status line uses to flag a slow tool or MCP call, and that the Agent
// tool is excluded since a long nested turn is expected rather than a
// stall.
func TestObserveToolCallTracksNewCalls(t *testing.T) {
	t.Parallel()

	t.Run("a brand-new assistant message with a tool call", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}

		m.Update(pubsub.Event[message.Message]{
			Type:    pubsub.CreatedEvent,
			Payload: assistantWithCall("m1", "call-1"),
		})

		require.NotNil(t, m.activeTool)
		require.Equal(t, "call-1", m.activeTool.id)
	})

	t.Run("a tool call added to an already-known message", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}
		m.Update(pubsub.Event[message.Message]{
			Type:    pubsub.CreatedEvent,
			Payload: message.Message{ID: "m1", SessionID: "s1", Role: message.Assistant},
		})

		m.Update(pubsub.Event[message.Message]{
			Type:    pubsub.UpdatedEvent,
			Payload: assistantWithCall("m1", "call-1"),
		})

		require.NotNil(t, m.activeTool)
		require.Equal(t, "call-1", m.activeTool.id)
	})

	t.Run("the Agent tool is not tracked", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = &session.Session{ID: "s1"}

		m.Update(pubsub.Event[message.Message]{
			Type: pubsub.CreatedEvent,
			Payload: message.Message{
				ID:        "m1",
				SessionID: "s1",
				Role:      message.Assistant,
				Parts: []message.ContentPart{
					message.ToolCall{ID: "call-1", Name: toolnames.Agent, Input: "{}"},
				},
			},
		})

		require.Nil(t, m.activeTool, "a nested sub-agent turn is expected to run long, not stalling")
	})
}

func TestUpdate_HistoryFileEvent_NoSessionIsNoOp(t *testing.T) {
	pinTTLs(t)

	m, _ := newMockBusyUI(t)
	warmCaches(m, false)
	m.session = nil

	_, cmd := m.Update(pubsub.Event[history.File]{Payload: history.File{SessionID: "s1"}})

	require.Nil(t, cmd)
}

func TestUpdate_AppLSPEvent_DispatchesRefresh(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	_, cmd := m.Update(pubsub.Event[app.LSPEvent]{Payload: app.LSPEvent{Type: app.LSPEventStateChanged}})

	require.NotNil(t, cmd)
}

func TestUpdate_SkillsEvent_SetsStates(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	states := []*skills.SkillState{{Name: "jq"}}

	m.Update(pubsub.Event[skills.Event]{Payload: skills.Event{States: states}})

	require.Equal(t, states, m.skillStates)
}

func TestUpdate_MCPEvent(t *testing.T) {
	t.Parallel()

	t.Run("state changed dispatches a refresh batch", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		_, cmd := m.Update(pubsub.Event[mcp.Event]{Payload: mcp.Event{Type: mcp.EventStateChanged}})

		require.NotNil(t, cmd)
	})

	t.Run("prompts list changed needs no UI command", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		_, cmd := m.Update(pubsub.Event[mcp.Event]{Payload: mcp.Event{Type: mcp.EventPromptsListChanged, Name: "srv"}})

		require.Nil(t, cmd)
	})

	t.Run("tools list changed needs no UI command", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		_, cmd := m.Update(pubsub.Event[mcp.Event]{Payload: mcp.Event{Type: mcp.EventToolsListChanged, Name: "srv"}})

		require.Nil(t, cmd)
	})

	t.Run("resources list changed needs no UI command", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		_, cmd := m.Update(pubsub.Event[mcp.Event]{Payload: mcp.Event{Type: mcp.EventResourcesListChanged, Name: "srv"}})

		require.Nil(t, cmd)
	})
}

func TestUpdate_PermissionRequestEvent_OpensDialog(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{Options: &config.Options{TUI: &config.TUIOptions{}}}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)

	m.Update(pubsub.Event[permission.PermissionRequest]{
		Payload: permission.PermissionRequest{ID: "p1", ToolCallID: "t1", ToolName: "bash"},
	})

	require.True(t, m.dialog.ContainsDialog(dialog.PermissionsID))
}

func TestUpdate_ProposalTranslatedMsg_ReachesCoveredReasonInput(t *testing.T) {
	t.Parallel()

	m := newDialogUI(t, NewMockWorkspace(gomock.NewController(t)))
	cmd := m.openPermissionsDialog(permission.PermissionRequest{
		ID:          "proposal",
		ToolName:    toolnames.Merge,
		Params:      tools.MergePermissionsParams{Name: tools.ProposalDocumentName, NewContent: "Review this."},
		Translation: func() (string, error) { return "请审阅。", nil },
	})
	require.NotNil(t, cmd)
	p := m.dialog.Dialog(dialog.PermissionsID).(*dialog.Permissions)
	p.HandleMsg(keyMsg("r"))
	p.HandleMsg(keyMsg("n"))
	m.dialog.OpenDialog(idOnlyDialog{id: dialog.QuitID})
	m.Update(cmd())
	require.Equal(t, dialog.QuitID, m.dialog.DialogLast().ID())
	m.dialog.CloseFrontDialog()

	m.dialog.Update(keyMsg("o"))
	buf := uv.NewScreenBuffer(120, 30)
	m.dialog.Draw(&buf, buf.Bounds())
	view := ansi.Strip(buf.Render())
	require.Contains(t, view, "请审阅。")
	require.NotContains(t, view, "o show original")
	resp := m.dialog.Update(keyMsg("enter")).(dialog.ActionPermissionResponse)
	require.Equal(t, dialog.PermissionDeny, resp.Action)
	require.Equal(t, "no", resp.Permission.DenyReason)
}

func TestUpdate_ProposalTranslatedMsg_IgnoresClosedDialog(t *testing.T) {
	t.Parallel()

	m := newDialogUI(t, NewMockWorkspace(gomock.NewController(t)))
	cmd := m.openPermissionsDialog(permission.PermissionRequest{
		ID:          "proposal",
		ToolName:    toolnames.Merge,
		Translation: func() (string, error) { return "译文", nil },
	})
	require.NotNil(t, cmd)
	m.dialog.CloseDialog(dialog.PermissionsID)
	m.Update(cmd())
	require.False(t, m.dialog.HasDialogs())
}

func TestUpdate_PermissionNotificationEvent_ClosesMatchingDialog(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return((*config.Config)(nil)).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)
	perm := permission.PermissionRequest{ID: "p1", ToolCallID: "t1", ToolName: "bash"}
	m.dialog.OpenDialogWithGrace(dialog.NewPermissions(m.com, m.com.Workspace, perm))
	require.True(t, m.dialog.ContainsDialog(dialog.PermissionsID))

	m.Update(pubsub.Event[permission.PermissionNotification]{
		Payload: permission.PermissionNotification{RequestID: perm.ID, ToolCallID: "t1", Granted: true},
	})

	require.False(t, m.dialog.ContainsDialog(dialog.PermissionsID))
}

func TestUpdate_QuestionRequestEvent_OpensBatchForm(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return((*config.Config)(nil)).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)

	m.Update(pubsub.Event[question.Request]{
		Payload: question.Request{
			ID:        "b1",
			Questions: []question.Question{{ID: "q1", Type: question.TypeFreeText, Text: "Continue?"}},
		},
	})

	require.NotNil(t, m.activeInline)
}

func TestUpdate_QuestionNotificationEvent_DismissesForm(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	form := newMockInlineEditor(gomock.NewController(t))
	m.activeInline = form

	require.NotPanics(t, func() {
		m.Update(pubsub.Event[question.Notification]{Payload: question.Notification{BatchID: "b1"}})
	})
	// handleQuestionNotification only dismisses *dialog.QuestionForm, not
	// an arbitrary InlineEditor, so the mock is left in place untouched
	// (no .EXPECT() calls were set, so any call on it would fail the
	// test); this exercises the type-assertion-fails branch.
	require.Same(t, form, m.activeInline)
}

func TestUpdate_TerminalVersionMsg_DetectsKnownTerminal(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	require.False(t, m.sendProgressBar)

	m.Update(tea.TerminalVersionMsg{Name: "ghostty"})

	require.True(t, m.sendProgressBar)
}

func TestUpdate_WindowSizeMsg_UpdatesDimensionsAndLayout(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})

	require.Equal(t, 100, m.width)
	require.Equal(t, 40, m.height)
	require.NotZero(t, m.layout.main.Dx())
}

func TestUpdate_KeyboardEnhancementsMsg_StoresCapabilities(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	m.Update(tea.KeyboardEnhancementsMsg{})

	require.Equal(t, tea.KeyboardEnhancementsMsg{}, m.keyenh)
}

func TestUpdate_CopyChatHighlightMsg_Dispatches(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	_, cmd := m.Update(copyChatHighlightMsg{})

	require.NotNil(t, cmd)
}

func TestUpdate_DelayedClickMsg_Dispatches(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	require.NotPanics(t, func() {
		m.Update(DelayedClickMsg{ClickID: 1, ItemIdx: 0})
	})
}

// permissionClickDialog stands in for the real Permissions dialog: like
// idOnlyDialog, it reports PermissionsID so handleDialogMsg's
// dialog.ActionPermissionResponse branch has something to close, but
// unlike idOnlyDialog it only reacts to a mouse click — exactly like a
// rendered "Allow" button would — rather than echoing every message
// back. This isolates the routing bug from real button geometry: the
// dialog layer that turns a click into an action is already covered by
// dialog.TestPermissions_MouseClickSelectsButton.
type permissionClickDialog struct {
	dialog.Dialog
	perm permission.PermissionRequest
}

func (permissionClickDialog) ID() string { return dialog.PermissionsID }

func (d permissionClickDialog) HandleMsg(msg tea.Msg) dialog.Action {
	if _, ok := msg.(tea.MouseClickMsg); ok {
		return dialog.ActionPermissionResponse{Permission: d.perm, Action: dialog.PermissionAllow}
	}
	return nil
}

func TestUpdate_MouseClickMsg(t *testing.T) {
	t.Parallel()

	t.Run("routes to an open dialog first", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

		require.NotPanics(t, func() {
			m.Update(tea.MouseClickMsg{X: 5, Y: 5})
		})
	})

	// Regression test: a click used to reach dialog.HandleMsg (which
	// resolved to the clicked button, per
	// dialog.TestPermissions_MouseClickSelectsButton) but Update then
	// discarded the returned Action instead of routing it through
	// handleDialogMsg like every other message type does, so approving
	// or denying a permission request with the mouse silently did
	// nothing. Compare TestCompactPaletteMouseClickNeverReachesWorkspace
	// in compact_pipeline_test.go, which documents a still-open, unrelated
	// gap in the Commands dialog.
	t.Run("an allow response reaches the workspace and closes the dialog", func(t *testing.T) {
		t.Parallel()
		m, ws := newMockBusyUI(t)
		perm := permission.PermissionRequest{ID: "p1", ToolCallID: "t1", ToolName: "bash"}
		ws.EXPECT().PermissionGrant(perm).Return(true)
		m.dialog = dialog.NewOverlay(permissionClickDialog{perm: perm})

		m.Update(tea.MouseClickMsg{X: 5, Y: 5, Button: uv.MouseLeft})

		require.False(t, m.dialog.ContainsDialog(dialog.PermissionsID),
			"clicking Allow with the mouse should close the permissions dialog")
	})

	t.Run("a completed click clears the active inline editor", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		editor := newMockInlineEditor(gomock.NewController(t))
		editor.MockMouseClickableEditor.EXPECT().HandleMouseClick(gomock.Any(), gomock.Any()).Return(true, true)
		m.activeInline = editor
		m.focus = uiFocusEditor

		m.Update(tea.MouseClickMsg{X: 5, Y: 5})

		require.Nil(t, m.activeInline)
	})

	t.Run("without a dialog or active inline it routes to the chat", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay()
		m.updateLayoutAndSize()

		require.NotPanics(t, func() {
			m.Update(tea.MouseClickMsg{X: m.layout.main.Min.X, Y: m.layout.main.Min.Y})
		})
	})
}

func TestUpdate_MouseMotionMsg(t *testing.T) {
	t.Parallel()

	t.Run("routes to an open dialog first", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

		require.NotPanics(t, func() {
			m.Update(tea.MouseMotionMsg{X: 5, Y: 5})
		})
	})

	t.Run("tracks hover for the active inline editor", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay()
		editor := newMockInlineEditor(gomock.NewController(t))
		editor.MockMouseClickableEditor.EXPECT().SetHover(3, 4)
		m.activeInline = editor

		m.Update(tea.MouseMotionMsg{X: 3, Y: 4})
	})

	t.Run("edge motion scrolls the chat", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay()
		m.updateLayoutAndSize()

		require.NotPanics(t, func() {
			m.Update(tea.MouseMotionMsg{X: m.layout.main.Min.X, Y: 0})
		})
	})
}

func TestUpdate_MouseReleaseMsg(t *testing.T) {
	t.Parallel()

	t.Run("routes to an open dialog first", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

		require.NotPanics(t, func() {
			m.Update(tea.MouseReleaseMsg{X: 5, Y: 5})
		})
	})

	t.Run("releases in the chat", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay()
		m.updateLayoutAndSize()

		require.NotPanics(t, func() {
			m.Update(tea.MouseReleaseMsg{X: m.layout.main.Min.X, Y: m.layout.main.Min.Y})
		})
	})
}

func TestUpdate_CoalescedWheelMsg(t *testing.T) {
	t.Parallel()

	t.Run("routes to the active inline editor when the mouse is over the editor", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.updateLayoutAndSize()
		editor := newMockInlineEditor(gomock.NewController(t))
		editor.MockWheelScrollable.EXPECT().HandleWheel(gomock.Any(), gomock.Any())
		m.activeInline = editor

		m.Update(common.CoalescedWheelMsg{
			Mouse:  tea.Mouse{X: m.layout.editor.Min.X, Y: m.layout.editor.Min.Y},
			DeltaY: 1,
		})
	})

	t.Run("routes to an open dialog when there is no active inline editor", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.updateLayoutAndSize()
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

		require.NotPanics(t, func() {
			m.Update(common.CoalescedWheelMsg{Mouse: tea.Mouse{X: -100, Y: -100}, DeltaY: 1})
		})
	})

	t.Run("scrolls the chat otherwise", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.updateLayoutAndSize()
		m.dialog = dialog.NewOverlay()

		require.NotPanics(t, func() {
			m.Update(common.CoalescedWheelMsg{Mouse: tea.Mouse{X: -100, Y: -100}, DeltaX: 1, DeltaY: 1})
		})
	})
}

func TestUpdate_AnimStepMsg_AnimatesChat(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	require.NotPanics(t, func() {
		m.Update(anim.StepMsg{ID: "spinner", Gen: 1})
	})
}

func TestUpdate_ScrollbarHideMsg_HidesScrollbar(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	require.NotPanics(t, func() {
		m.Update(scrollbarHideMsg{seq: 1})
	})
}

func TestUpdate_ChatWarmMsg_WarmsStep(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	require.NotPanics(t, func() {
		m.Update(chatWarmMsg{seq: 1})
	})
}

func TestUpdate_SpinnerTickMsg(t *testing.T) {
	t.Parallel()

	t.Run("routes to an open dialog", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

		require.NotPanics(t, func() {
			m.Update(spinner.TickMsg{})
		})
	})

	t.Run("updates the turn spinner while spinning", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay()
		m.turnIsSpinning = true

		require.NotPanics(t, func() {
			m.Update(spinner.TickMsg{})
		})
	})
}

func TestUpdate_KeyPressMsg_Dispatches(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.dialog = dialog.NewOverlay()

	require.NotPanics(t, func() {
		m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	})
}

func TestUpdate_PasteMsg(t *testing.T) {
	t.Parallel()

	t.Run("routes to the active inline editor when focused", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		editor := newMockInlineEditor(gomock.NewController(t))
		editor.MockPasteableEditor.EXPECT().HandlePaste(tea.PasteMsg{Content: "pasted"}).Return(nil)
		m.activeInline = editor
		m.focus = uiFocusEditor

		m.Update(tea.PasteMsg{Content: "pasted"})
	})

	t.Run("without an active inline editor it routes to handlePasteMsg", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay()
		m.focus = uiFocusEditor

		require.NotPanics(t, func() {
			m.Update(tea.PasteMsg{Content: "hello world"})
		})
	})
}

// TestHandlePasteMsg_EmptyContentFallsBackToClipboardImage covers the
// common real-world path for image paste: most terminals intercept the
// paste gesture themselves and deliver it as a bracketed-paste PasteMsg
// rather than forwarding the raw PasteImage key chord, so an image-only
// clipboard (no text form to paste) arrives here as empty content.
func TestHandlePasteMsg_EmptyContentFallsBackToClipboardImage(t *testing.T) {
	t.Parallel()

	t.Run("unsupported model is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.focus = uiFocusEditor
		m.agentReady = true
		m.agentActiveKnown = true
		m.agentActiveSession = "s1"
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: false}}}

		require.NotPanics(t, func() {
			m.handlePasteMsg(tea.PasteMsg{Content: ""})
		})
	})

	t.Run("supported model queues a clipboard image read", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.focus = uiFocusEditor
		m.agentReady = true
		m.agentActiveKnown = true
		m.agentActiveSession = "s1"
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: true}}}

		cmd := m.handlePasteMsg(tea.PasteMsg{Content: "   "})

		require.NotNil(t, cmd, "whitespace-only paste content falls back to a clipboard image read")
	})

	t.Run("non-empty content is not treated as an image fallback", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.focus = uiFocusEditor
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: true}}}

		require.NotPanics(t, func() {
			m.handlePasteMsg(tea.PasteMsg{Content: "hello"})
		})
	})
}

func TestUpdate_OpenEditorMsg_SetsTextareaValue(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	m.Update(openEditorMsg{Text: "edited content"})

	require.Equal(t, "edited content", m.textarea.Value())
}

func newRunningShell(t *testing.T) (*UI, *chat.ShellItem) {
	t.Helper()
	m, _ := newMockBusyUI(t)
	warmCaches(m, false)
	m.enqueueShellCommand("ls", false)
	q := m.bangQueues[m.currentSessionID()]
	t.Cleanup(q.cancel)
	return m, q.pending
}

func TestShellCancelGestureDoesNotFollowQueueHead(t *testing.T) {
	t.Parallel()
	m, first := newRunningShell(t)
	m.enqueueShellCommand("ls", false)
	m.cancelAgent()
	old := m.cancelGesture
	require.True(t, m.isCanceling)
	m.Update(shellResultMsg{SessionID: "s1", PendingID: first.ID()})
	require.False(t, m.isCanceling, "natural completion ends the gesture")
	q := m.bangQueues["s1"]
	defer q.cancel()
	m.cancelAgent()
	require.True(t, m.isCanceling)
	require.NotEqual(t, old.pendingID, m.cancelGesture.pendingID)
	m.expireCancel(old)
	require.True(t, m.isCanceling)
	m.expireCancel(m.cancelGesture)
	require.False(t, m.isCanceling)
}

func TestShellCancelGestureDoesNotFollowSessionRoundTrip(t *testing.T) {
	t.Parallel()
	m, item := newRunningShell(t)
	m.cancelAgent()
	old := m.cancelGesture
	m.activateSession(loadSessionMsg{session: &session.Session{ID: "s2"}})
	m.activateSession(loadSessionMsg{session: &session.Session{ID: "s1"}})
	require.Same(t, item, m.chat.MessageItem(item.ID()))
	require.False(t, m.isCanceling)
	m.cancelAgent()
	require.Equal(t, item.ID(), m.cancelGesture.pendingID)
	require.Greater(t, m.cancelGesture.gen, old.gen)
	m.expireCancel(old)
	require.True(t, m.isCanceling)
	// NOTE: An overdue timer cannot extend the gesture.
	m.cancelGesture.deadline = time.Time{}
	m.cancelAgent()
	require.True(t, m.isCanceling)
	require.Nil(t, m.cancelAgent(), "shell-only cancel must not send a delayed agent cancellation")
	require.False(t, m.isCanceling)
}

func TestUpdate_ShellStreamMsg(t *testing.T) {
	t.Parallel()

	t.Run("appends output to an existing pending item", func(t *testing.T) {
		t.Parallel()
		m, item := newRunningShell(t)
		m.Update(shellStreamMsg{SessionID: "s1", PendingID: item.ID(), Chunk: "output chunk"})
		require.Contains(t, item.Render(80), "output chunk")
	})

	t.Run("continues draining the stream channel", func(t *testing.T) {
		t.Parallel()
		m, item := newRunningShell(t)
		ch := make(chan string, 1)
		ch <- "next"
		close(ch)

		_, cmd := m.Update(shellStreamMsg{SessionID: "s1", PendingID: item.ID(), Chunk: "chunk", streamCh: ch})
		require.NotNil(t, cmd)
		require.Contains(t, runInputBatch(cmd), shellStreamMsg{SessionID: "s1", PendingID: item.ID(), Chunk: "next", streamCh: ch})
	})
}

func TestUpdate_ShellResultMsg(t *testing.T) {
	t.Parallel()

	t.Run("completes an existing pending item", func(t *testing.T) {
		t.Parallel()
		m, item := newRunningShell(t)
		m.Update(shellResultMsg{SessionID: "s1", PendingID: item.ID(), Command: "ls", Output: "done"})
		require.True(t, item.Finished())
		require.Contains(t, item.Render(80), "done")
		require.Equal(t, 1, m.chat.Len())
	})

	t.Run("restores the result once if navigation cleared the pending item", func(t *testing.T) {
		t.Parallel()
		m, item := newRunningShell(t)
		m.chat.ClearMessages()
		result := shellResultMsg{SessionID: "s1", PendingID: item.ID(), Command: "ls", Output: "done"}
		m.Update(result)
		m.Update(result)
		require.Equal(t, 1, m.chat.Len())
		require.Contains(t, m.chat.MessageItem(item.ID()).Render(80), "done")
	})
}

func TestUpdate_ModelsCatalogMsg_UpdatesOpenDialog(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)
	m.openModelsDialog()
	require.True(t, m.dialog.ContainsDialog(dialog.ModelsID))

	require.NotPanics(t, func() {
		target := m.dialog.Dialog(dialog.ModelsID).(*dialog.Models)
		m.Update(dialog.ModelsCatalogMsg{Target: target, Providers: []catwalk.Provider{}})
	})
}

func TestUpdate_ProvidersCatalogMsg_UpdatesOpenDialog(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)
	m.dialog = dialog.NewOverlay(dialog.NewProviders(m.com, false))
	require.True(t, m.dialog.ContainsDialog(dialog.ProvidersID))

	require.NotPanics(t, func() {
		m.Update(dialog.ProvidersCatalogMsg{Providers: []catwalk.Provider{}})
	})
}

func TestUpdate_SessionsPageMsg_ExtendsOpenDialog(t *testing.T) {
	t.Parallel()

	first := session.Page{
		Sessions: []session.Session{{ID: "s1"}, {ID: "s2"}, {ID: "s3"}},
		HasMore:  true,
		Next:     session.PageCursor{UpdatedAt: 3, ID: "s3"},
	}
	second := session.Page{
		Sessions: []session.Session{{ID: "s4"}, {ID: "s5"}},
		Next:     session.PageCursor{UpdatedAt: 5, ID: "s5"},
	}
	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(first, nil)
	ws.EXPECT().ListSessionPage(gomock.Any(), first.Next, dialog.SessionsPageSize).Return(second, nil)
	m := newDialogUI(t, ws)
	openSessions(t, m)

	ac, ok := m.dialog.Update(keyMsg("down")).(dialog.ActionCmd)
	require.True(t, ok, "moving near the end of the loaded sessions must ask for the next page")
	msg := ac.Cmd()
	require.IsType(t, dialog.SessionsPageMsg{}, msg)
	m.Update(msg)

	for range 3 {
		m.dialog.Update(keyMsg("down"))
	}
	selected, ok := m.dialog.Update(keyMsg("enter")).(dialog.ActionSelectSession)
	require.True(t, ok)
	require.Equal(t, "s5", selected.Session.ID, "the page must have reached the dialog's list")
}

func TestUpdate_InfoMsg_SetsStatusAndSchedulesClear(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	_, cmd := m.Update(util.InfoMsg{Type: util.InfoTypeSuccess, Msg: "done"})

	require.NotNil(t, cmd)
}

// TestUpdate_InfoMsg_Animated_DoesNotScheduleClear pins the fix for a
// slow commit's "still working" toast disappearing before git actually
// finished: an animated message marks an action of unknown duration,
// so it must stay up until replaced by that action's own outcome
// message instead of being wiped by a fixed TTL timer that has no way
// of knowing when the action will actually complete.
func TestUpdate_InfoMsg_Animated_DoesNotScheduleClear(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	// Update also opportunistically batches in cache-refresh probes
	// (busy state, LSP, prompt queue) alongside the InfoMsg handling.
	// Warming the caches keeps those out of the returned command tree
	// so walking it below only exercises the InfoMsg path this test
	// actually cares about.
	warmCaches(m, false)

	_, cmd := m.Update(util.InfoMsg{Type: util.InfoTypeInfo, Msg: "Committing staged changes", TTL: time.Millisecond, Animated: true})
	require.NotNil(t, cmd, "an animated message must still start its own animation tick")

	var sawClear bool
	var walk func(tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		switch msg := c().(type) {
		case util.ClearStatusMsg:
			sawClear = true
		case tea.BatchMsg:
			for _, sub := range msg {
				walk(sub)
			}
		}
	}
	walk(cmd)

	require.False(t, sawClear, "an animated message must not arm a TTL-based clear")
}

func TestUpdate_UpdateAvailableMsg_SetsStatus(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	_, cmd := m.Update(app.UpdateAvailableMsg{CurrentVersion: "1.0.0", LatestVersion: "1.1.0"})

	require.NotNil(t, cmd)
}

func TestUpdate_ClearStatusMsg_ClearsStatus(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.status.SetInfoMsg(util.InfoMsg{Type: util.InfoTypeSuccess, Msg: "hi"})

	m.Update(util.ClearStatusMsg{})

	require.Empty(t, m.status.msg.Msg)
}

func TestUpdate_CompletionItemsLoadedMsg(t *testing.T) {
	t.Parallel()

	t.Run("ignored while completions are closed", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.completionsOpen = false

		require.NotPanics(t, func() {
			m.Update(completions.CompletionItemsLoadedMsg{})
		})
	})

	t.Run("applied while completions are open", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.completionsOpen = true

		require.NotPanics(t, func() {
			m.Update(completions.CompletionItemsLoadedMsg{})
		})
	})
}

func TestUpdate_KittyGraphicsEvent_WarnsOnNonOKPayload(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	require.NotPanics(t, func() {
		m.Update(uv.KittyGraphicsEvent{Payload: []byte("ERROR")})
	})
}

// TestUpdate_KittyGraphicsEvent_ReportsClientImageSupportOnce pins the
// one-shot image-support report: an OK payload flips
// Capabilities.KittyGraphics (see capabilities_test.go) and the handler
// reports it to the workspace exactly once. The mock's default
// exactly-once expectation fails the test if a second OK event in the
// same session reports it again.
func TestUpdate_KittyGraphicsEvent_ReportsClientImageSupportOnce(t *testing.T) {
	// Not t.Parallel(): pinTTLs mutates package-level TTL globals,
	// which would race against unrelated parallel tests reading them
	// through Update's TTL backstop.
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	// Set TerminalVersion so SupportsKittyPlaceholders() returns true:
	// the one-shot report now requires placeholder capability, not
	// just basic Kitty graphics.
	m.caps.TerminalVersion = "kitty(0.35.2)"
	ws.EXPECT().SetClientImageSupport(gomock.Any(), true).Return(nil)

	_, cmd := m.Update(uv.KittyGraphicsEvent{Payload: []byte("OK")})
	runCmds(m, cmd)
	require.True(t, m.imageSupportReported)

	// A second OK event in the same session must not report again.
	_, cmd = m.Update(uv.KittyGraphicsEvent{Payload: []byte("OK")})
	runCmds(m, cmd)
}

// TestUpdate_KittyGraphicsEvent_ERRORPayloadNeverReportsImageSupport
// pins the flip side: a failed handshake must never flag
// imageSupportReported or call SetClientImageSupport. No expectation
// is set on the mock, so an unexpected call fails the test on its own.
func TestUpdate_KittyGraphicsEvent_ERRORPayloadNeverReportsImageSupport(t *testing.T) {
	// Not t.Parallel(): pinTTLs mutates package-level TTL globals.
	pinTTLs(t)

	m, _ := newMockBusyUI(t)
	warmCaches(m, false)

	_, cmd := m.Update(uv.KittyGraphicsEvent{Payload: []byte("ERROR")})
	runCmds(m, cmd)

	require.False(t, m.imageSupportReported)
}

// TestUpdate_KittyGraphicsEvent_NonPlaceholderTerminalDoesNotReport
// pins that a terminal answering the basic Kitty query OK but not
// identified as placeholder-capable must NOT fire the one-shot
// image-support report. No expectation is set on the mock workspace,
// so an unexpected SetClientImageSupport call fails the test on its own.
func TestUpdate_KittyGraphicsEvent_NonPlaceholderTerminalDoesNotReport(t *testing.T) {
	// Not t.Parallel(): pinTTLs mutates package-level TTL globals.
	pinTTLs(t)

	m, _ := newMockBusyUI(t)
	warmCaches(m, false)
	m.caps.TerminalVersion = "xterm.js(5.6.0)"

	_, cmd := m.Update(uv.KittyGraphicsEvent{Payload: []byte("OK")})
	runCmds(m, cmd)

	require.True(t, m.caps.KittyGraphics)
	require.False(t, m.imageSupportReported)
	require.True(t, m.placeholderMismatchLogged)
}

// TestUpdate_KittyGraphicsEvent_ThenTerminalVersionMsg pins the
// ordering fix: the Kitty graphics query reply arrives before the
// XTVERSION response, so the one-shot report must not fire until the
// TerminalVersionMsg identifies the terminal as placeholder-capable.
func TestUpdate_KittyGraphicsEvent_ThenTerminalVersionMsg(t *testing.T) {
	// Not t.Parallel(): pinTTLs mutates package-level TTL globals.
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	ws.EXPECT().SetClientImageSupport(gomock.Any(), true).Return(nil)

	// First the Kitty query replies OK — no XTVERSION yet.
	_, cmd := m.Update(uv.KittyGraphicsEvent{Payload: []byte("OK")})
	runCmds(m, cmd)
	require.True(t, m.caps.KittyGraphics)
	require.False(t, m.imageSupportReported)

	// Then XTVERSION arrives, identifying the terminal.
	_, cmd = m.Update(tea.TerminalVersionMsg{Name: "ghostty 1.1.0"})
	runCmds(m, cmd)
	require.True(t, m.imageSupportReported)
}

// TestMaybeReportImageSupport_OverrideTrueWithoutTerminalReply pins the
// forced-on path: when the Kitty graphics query is never sent or
// answered (e.g. SSH with an unrecognized TERM), an explicit
// kitty_placeholders=true override must still report image support,
// and only once.
func TestMaybeReportImageSupport_OverrideTrueWithoutTerminalReply(t *testing.T) {
	// Not t.Parallel(): pinTTLs mutates package-level TTL globals.
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	forced := true
	m.caps.KittyPlaceholdersOverride = &forced
	ws.EXPECT().SetClientImageSupport(gomock.Any(), true).Return(nil)

	require.False(t, m.caps.KittyGraphics)
	runCmds(m, m.maybeReportImageSupport())
	require.True(t, m.imageSupportReported)

	require.Nil(t, m.maybeReportImageSupport())
}

// TestMaybeReportImageSupport_OverrideFalseNeverReports pins that an
// explicit kitty_placeholders=false override wins over a terminal that
// would otherwise be auto-detected as placeholder-capable.
func TestMaybeReportImageSupport_OverrideFalseNeverReports(t *testing.T) {
	// Not t.Parallel(): pinTTLs mutates package-level TTL globals.
	pinTTLs(t)

	m, _ := newMockBusyUI(t)
	warmCaches(m, false)
	forced := false
	m.caps.KittyPlaceholdersOverride = &forced
	m.caps.KittyGraphics = true
	m.caps.TerminalVersion = "kitty(0.35.2)"

	require.Nil(t, m.maybeReportImageSupport())
	require.False(t, m.imageSupportReported)
}

func TestUpdate_MCPAuthStarted_DispatchesAuthentication(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	_, cmd := m.Update(&dialog.ActionMCPAuthStarted{Server: mcp.PendingAuthServer{Name: "srv"}, Ctx: t.Context()})

	require.NotNil(t, cmd)
}

func TestUpdate_MCPAuthCompleteErrored_RoutesToDialogWhenOpen(t *testing.T) {
	t.Parallel()

	t.Run("complete", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.MCPAuthID})

		require.NotPanics(t, func() {
			m.Update(dialog.ActionMCPAuthComplete{})
		})
	})

	t.Run("errored", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.MCPAuthID})

		require.NotPanics(t, func() {
			m.Update(dialog.ActionMCPAuthErrored{Error: errors.New("boom")})
		})
	})
}

func TestUpdate_DefaultCase_RoutesUnknownMsgToDialog(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.QuitID})

	type unknownMsg struct{}

	require.NotPanics(t, func() {
		m.Update(unknownMsg{})
	})
}

func TestUpdate_SandboxUnavailableChangeIsNotSuccess(t *testing.T) {
	pinTTLs(t)
	for _, failure := range []string{"worker disconnected", ""} {
		m, ws := newMockBusyUI(t)
		warmCaches(m, false)
		d := dialog.NewSandbox(m.com)
		m.dialog.OpenDialog(d)
		lost := shim.State{Generation: 9, Phase: shim.Unavailable, Switchable: true, Failure: failure}
		ws.EXPECT().ChangeSandbox(gomock.Any(), uint64(8), sandbox.Policy{}).Return(lost, nil)
		change := m.changeSandbox(d, dialog.ActionChangeSandbox{ExpectedGeneration: 8})
		if failure != "" {
			ws.EXPECT().SandboxState().Return(lost)
			m.Update(lost)
			require.NotEmpty(t, m.sandboxChangeBlocker(), "the change reply is still outstanding")
		} else {
			failure = shim.ErrUnavailable.Error()
		}
		_, cmd := m.Update(workMsg(t, change))
		info := workMsg(t, cmd).(util.InfoMsg)
		require.Equal(t, util.InfoTypeError, info.Type)
		require.Contains(t, info.Msg, failure)
		require.True(t, m.sandboxUnavailable)
		require.False(t, m.sandboxActive)
		require.Same(t, d, m.dialog.Dialog(dialog.SandboxID))
		require.Empty(t, m.sandboxChangeBlocker(), "the recovery dialog must be usable")
		require.IsType(t, dialog.ActionClose{}, d.HandleMsg(keyMsg("esc")))
	}
}

func TestUpdate_SandboxLossWinsOverLateSuccess(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	stale := userCommandsLoadedMsg{Commands: []commands.CustomCommand{{ID: "stale"}}}
	m.Update(stale)
	m.openCompletions("#", 0)
	m.completions.SetItems([]completions.FileCompletionValue{{Path: "stale.go"}}, nil)
	ready := shim.State{Generation: 7, Phase: shim.Ready, Status: sandbox.Status{Active: true}}
	lost := shim.State{Generation: 7, Phase: shim.Unavailable, Failure: "worker disconnected"}
	ws.EXPECT().SandboxState().Return(lost)
	m.Update(lost)
	m.Update(stale)
	require.Empty(t, m.customCommands)
	require.False(t, m.completionsOpen)
	m.Update(sandboxChangedMsg{state: ready})
	require.False(t, m.sandboxActive)
	ready.Generation++
	m.Update(sandboxChangedMsg{state: ready})
	require.True(t, m.sandboxActive)
	ws.EXPECT().SandboxState().Return(ready)
	m.Update(lost)
	require.True(t, m.sandboxActive)
}

func TestUpdate_SandboxReplacementRefreshesDiscoveryWhenReady(t *testing.T) {
	pinTTLs(t)
	limits := config.Completions{MaxDepth: ptrTo(3), MaxItems: ptrTo(17)}
	m := newRealUIWithTUI(t, true, config.TUIOptions{Completions: limits}, nil)
	ws := m.com.Workspace.(*MockWorkspace)
	warmCaches(m, false)
	ws.EXPECT().ListCustomCommands(gomock.Any()).Return([]commands.CustomCommand{{ID: "old"}}, nil)
	ws.EXPECT().ListSkills(gomock.Any()).Return([]skills.CatalogEntry{{Name: "old"}}, nil)
	ws.EXPECT().ListCompletionFiles(gomock.Any(), 3, 17).Return([]string{"old.go"}, nil)
	ws.EXPECT().MCPListResources().Return(maps.All(map[string][]*mcp.Resource(nil))).Times(2)
	oldCommands := m.loadCustomCommands()()
	m.Update(oldCommands)
	m.openCompletions("#", 0)
	oldFiles := m.loadFileCompletions()()
	m.Update(oldFiles)
	m.completionsQuery = "go"
	m.completions.Filter(m.completionsQuery)
	require.True(t, m.completions.HasItems())

	d := dialog.NewSandbox(m.com)
	m.dialog.OpenDialog(d)
	change := m.changeSandbox(d, dialog.ActionChangeSandbox{ExpectedGeneration: 4})
	_, early := m.Update(pubsub.Event[skills.Event]{})
	require.Nil(t, early, "skill discovery can precede worker admission")
	ready := shim.State{Generation: 5, Phase: shim.Ready, Status: sandbox.Status{Active: true}}
	ws.EXPECT().ChangeSandbox(gomock.Any(), uint64(4), sandbox.Policy{}).Return(ready, nil)
	_, refresh := m.Update(workMsg(t, change))
	require.Empty(t, m.customCommands)
	require.Empty(t, m.skillEntries)
	require.False(t, m.completions.HasItems())
	m.Update(oldFiles)
	require.False(t, m.completions.HasItems())

	fresh := []commands.CustomCommand{{ID: "new"}}
	ws.EXPECT().ListCustomCommands(gomock.Any()).Return(fresh, nil)
	ws.EXPECT().ListSkills(gomock.Any()).Return(nil, nil)
	ws.EXPECT().ListCompletionFiles(gomock.Any(), 3, 17).Return([]string{"new.go", "other.txt"}, nil)
	for _, msg := range runCmds(m, refresh) {
		m.Update(msg)
	}
	m.Update(oldCommands)
	require.Equal(t, fresh, m.customCommands)
	require.Empty(t, m.skillEntries)
	require.Equal(t, "go", m.completions.Query())
	options := m.completions.RemotePanel().Options
	require.Len(t, options, 1)
	require.Equal(t, "new.go", options[0].Label)
}

func TestUpdate_SandboxLossDuringSwitch(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	d := dialog.NewSandbox(m.com)
	m.dialog.OpenDialog(d)
	state := shim.State{Generation: 7, Phase: shim.Ready, Switchable: true}
	d.SetState(state, sandbox.ContainerGrants{})
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	buf := uv.NewScreenBuffer(100, 30)
	m.dialog.Draw(&buf, buf.Bounds())
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyLeft})
	require.IsType(t, dialog.ActionChangeSandbox{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
	require.Nil(t, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))

	state.Generation++
	lost := shim.State{Generation: state.Generation, Phase: shim.Unavailable, Switchable: true, Failure: "worker disconnected"}
	ws.EXPECT().SandboxState().Return(lost)
	m.Update(lost)
	m.Update(sandboxChangedMsg{target: d, state: state})
	require.Same(t, d, m.dialog.Dialog(dialog.SandboxID))
	buf = uv.NewScreenBuffer(100, 30)
	m.dialog.Draw(&buf, buf.Bounds())
	require.Contains(t, ansi.Strip(buf.Render()), lost.Failure)
	require.IsType(t, dialog.ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

func TestUpdate_SandboxChangePreservesPermissionMode(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	ws.EXPECT().ListCustomCommands(gomock.Any()).Return(nil, nil).AnyTimes()
	ws.EXPECT().ListSkills(gomock.Any()).Return(nil, nil).AnyTimes()
	warmCaches(m, false)
	for _, mode := range []permission.PermissionMode{permission.ModeManual, permission.ModeAutoAcceptEdits, permission.ModeYolo} {
		m.permissionModeCache.set(mode)
		cache, gen := m.permissionModeCache, m.busyFetchGen
		for _, enabled := range []bool{true, false} {
			state := shim.State{Phase: shim.Ready, Status: sandbox.Status{Active: enabled}, Policy: sandbox.Policy{Enabled: enabled}}
			_, cmd := m.Update(sandboxChangedMsg{state: state})
			require.Equal(t, enabled, m.sandboxActive)
			require.Equal(t, cache, m.permissionModeCache)
			require.Equal(t, gen, m.busyFetchGen)
			infos := infoMsgsIn(runCmds(m, cmd))
			require.Len(t, infos, 1)
			require.NotContains(t, infos[0].Msg, "yolo")
		}
	}
}

// TestUpdate_MCPStateChangedMsg_RefreshesOpenDialog pins the branch
// TestUpdate_MCPStateChangedMsg_NoPendingAuthIsNoOp does not reach: with
// a real MCPServers dialog open, a fresh state snapshot must be pushed
// into it via SetStates, not just stored on the UI.
func TestUpdate_MCPStateChangedMsg_RefreshesOpenDialog(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return((*config.Config)(nil)).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	ws.EXPECT().MCPPendingAuth().Return(nil)
	ws.EXPECT().MCPGetStates().Return(map[string]mcp.ClientInfo{
		"alpha": {Name: "alpha", State: mcp.StateConnected},
	})
	m := newBusyUIWithWorkspace(ws)
	m.dialog.OpenDialog(dialog.NewMCPServers(m.com, m.com.Workspace))

	newStates := map[string]mcp.ClientInfo{
		"beta": {Name: "beta", State: mcp.StateConnected},
	}
	m.Update(mcpStateChangedMsg{states: newStates})

	require.Equal(t, newStates, m.mcpStates)

	buf := uv.NewScreenBuffer(100, 40)
	m.dialog.Draw(&buf, buf.Bounds())
	rendered := ansi.Strip(buf.Render())
	require.Contains(t, rendered, "beta", "the open dialog must be rebuilt from the fresh state snapshot")
	require.NotContains(t, rendered, "alpha", "the stale server must be gone once SetStates rebuilds the list")
}

func TestChangeSandbox_RechecksPendingInputsAtConfirmation(t *testing.T) {
	pinTTLs(t)
	m, ws := newKeyRoutingUI(t)
	warmCaches(m, false)
	state := shim.State{Generation: 7, Phase: shim.Ready, Switchable: true}
	ws.EXPECT().SandboxState().Return(state)
	ws.EXPECT().SandboxContainerGrants().Return(sandbox.ContainerGrants{})
	m.Update(m.openSandboxDialog()())
	m.handleDialogMsg(keyMsg("up"))
	m.handleDialogMsg(keyMsg("enter"))
	buf := uv.NewScreenBuffer(100, 30)
	m.dialog.Draw(&buf, buf.Bounds())
	m.handleDialogMsg(tea.KeyPressMsg{Code: tea.KeyLeft})

	// NOTE: A prompt arrives after review, before either command can run.
	ws.EXPECT().AgentReadyErr().Return(nil)
	run := m.sendMessage("pending")
	warmCaches(m, false)
	warn := m.handleDialogMsg(keyMsg("enter"))
	require.Contains(t, infoText(t, workMsg(t, warn)), "pending prompts")
	require.Nil(t, m.sandboxChange)
	require.Nil(t, m.status.msgAnim)
	require.True(t, m.dialog.ContainsDialog(dialog.SandboxID))

	// NOTE: An unrelated summary error must not free this submission's slot.
	m.Update(promptFailedMsg{sessionID: "s1", err: errors.New("summary failed")})
	require.NotEmpty(t, m.sandboxChangeBlocker())
	ws.EXPECT().AgentRun(gomock.Any(), "s1", message.QueuedPrompt{Prompt: "pending"}).Return(nil)
	m.Update(workMsg(t, run))
	require.Empty(t, m.sandboxChangeBlocker())
	require.Nil(t, m.handleDialogMsg(keyMsg("enter")), "the old confirmation cannot be reused")
	m.handleDialogMsg(keyMsg("esc"))
	require.False(t, m.dialog.HasDialogs(), "the dialog must not be stuck switching")
}

func TestChangeSandbox_PreservesInputDuringSwitch(t *testing.T) {
	pinTTLs(t)
	m, ws := newKeyRoutingUI(t)
	warmCaches(m, false)
	d := dialog.NewSandbox(m.com)
	m.dialog.OpenDialog(d)
	state := shim.State{Generation: 7, Phase: shim.Ready, Switchable: true}
	ws.EXPECT().ChangeSandbox(gomock.Any(), uint64(7), sandbox.Policy{}).Return(state, errors.New("busy"))
	change := m.changeSandbox(d, dialog.ActionChangeSandbox{ExpectedGeneration: 7})
	// NOTE: Losing the overlay or status notice cannot reopen admission.
	m.dialog.CloseDialog(dialog.SandboxID)
	m.status.ClearInfoMsg()
	m.Update(sandboxChangedMsg{target: dialog.NewSandbox(m.com), state: state})
	att := message.Attachment{FileName: "note.txt", Content: []byte("draft")}
	m.attachments.Update(att)
	for _, shell := range []bool{false, true} {
		draft := editorText{text: "  keep this  ", shell: shell}
		m.setEditorText(draft)
		warn := m.handleKeyPressMsg(keyMsg("enter"))
		require.Equal(t, sandboxInputWarning, infoText(t, workMsg(t, warn)))
		require.Equal(t, draft, m.currentEditorText())
		require.Equal(t, []message.Attachment{att}, m.attachments.List())
	}
	_, safe := m.remotePanel()
	require.False(t, safe, "a paired editor must remain paused during the switch")
	m.sendMessage("delayed")
	require.Equal(t, editorText{text: "delayed\n\n!  keep this  "}, m.currentEditorText())
	require.Empty(t, m.pendingSessionInputs)
	require.Empty(t, m.pendingDispatches)
	require.Empty(t, m.bangQueues)
	m.Update(workMsg(t, change))
	require.Empty(t, m.sandboxChangeBlocker())
}

func TestChangeSandbox_WaitsForGeneratedPrompts(t *testing.T) {
	pinTTLs(t)
	m, ws := newKeyRoutingUI(t)
	warmCaches(m, false)
	for _, err := range []error{errors.New("prompt unavailable"), nil} {
		load := m.preparePrompt(func() (string, error) { return "", err })
		require.NotEmpty(t, m.sandboxChangeBlocker())
		m.Update(load())
		require.Empty(t, m.sandboxChangeBlocker())
	}
	load := m.preparePrompt(func() (string, error) { return "generated", nil })
	ws.EXPECT().AgentReadyErr().Return(nil)
	_, run := m.Update(load())
	require.NotEmpty(t, m.sandboxChangeBlocker())
	ws.EXPECT().AgentRun(gomock.Any(), "s1", message.QueuedPrompt{Prompt: "generated", Generated: true}).Return(nil)
	m.Update(workMsg(t, run))
	require.Empty(t, m.sandboxChangeBlocker())
}

func TestChangeSandbox_BlockedThenUnavailable(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	d := dialog.NewSandbox(m.com)
	m.dialog.OpenDialog(d)
	state := shim.State{
		Generation: 7, Phase: shim.Ready, Switchable: true,
		Policy: sandbox.Policy{Enabled: true}, Status: sandbox.Status{Active: true},
	}
	d.SetState(state, sandbox.ContainerGrants{})
	change := dialog.ActionChangeSandbox{ExpectedGeneration: 7}
	for _, reason := range []string{"running jobs", "worker unavailable"} {
		if reason == "worker unavailable" {
			state.Generation++
			state.Phase, state.Failure = shim.Unavailable, reason
			state.Status = sandbox.Status{}
		}
		ws.EXPECT().ChangeSandbox(gomock.Any(), uint64(7), sandbox.Policy{}).Return(state, errors.New(reason))
		_, cmd := m.Update(workMsg(t, m.changeSandbox(d, change)))
		require.Contains(t, infoText(t, workMsg(t, cmd)), reason)
		require.Equal(t, state.Status.Active, m.sandboxActive)
		require.Equal(t, permission.ModeManual, m.permissionModeCached())
		buf := uv.NewScreenBuffer(100, 30)
		m.dialog.Draw(&buf, buf.Bounds())
		form := ansi.Strip(buf.Render())
		require.Contains(t, form, reason)
		require.Contains(t, form, "Leave sandbox")
	}
}

// TestLoadCustomCommands_ReturnsSkillDerivedCommands pins that the
// async load command reports both the user-invocable skill catalog
// (as Skills) and its command-palette form folded into Commands —
// not just loaded and then dropped on the floor.
func TestLoadCustomCommands_ReturnsSkillDerivedCommands(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{Options: &config.Options{}}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	custom := commands.CustomCommand{ID: "project:review", Content: "Review this"}
	ws.EXPECT().ListCustomCommands(gomock.Any()).Return([]commands.CustomCommand{custom}, nil)
	entries := []skills.CatalogEntry{{Name: "jq", UserInvocable: true, Label: "user:jq"}}
	ws.EXPECT().ListSkills(gomock.Any()).Return(entries, nil)
	m := newBusyUIWithWorkspace(ws)

	msg := m.loadCustomCommands()()

	loaded, ok := msg.(userCommandsLoadedMsg)
	require.True(t, ok, "loadCustomCommands must report userCommandsLoadedMsg")
	require.Equal(t, entries, loaded.Skills)

	require.Len(t, loaded.Commands, 2)
	require.Equal(t, custom, loaded.Commands[0])
	require.Equal(t, "user:jq", loaded.Commands[1].ID)
}

func TestUpdate_CommandReloadFailureKeepsSkillsOnly(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	m.customCommands = []commands.CustomCommand{{ID: "stale"}}
	ws.EXPECT().ListCustomCommands(gomock.Any()).Return([]commands.CustomCommand{{ID: "partial"}}, shim.ErrUnavailable)
	entries := []skills.CatalogEntry{{Name: "jq", UserInvocable: true, Label: "user:jq"}}
	ws.EXPECT().ListSkills(gomock.Any()).Return(entries, nil)

	_, reload := m.Update(pubsub.Event[skills.Event]{})
	m.Update(workMsg(t, reload))
	require.Equal(t, entries, m.skillEntries)
	require.Len(t, m.customCommands, 1)
	require.Equal(t, "user:jq", m.customCommands[0].ID)
}
