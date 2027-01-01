package model

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/editorcontext"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/completions"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// newKeyRoutingUI builds a full UI (chat, textarea, attachments,
// completions, keyMap) wired to a MockWorkspace with a rich Config
// (Providers, Agents, TUI options), a resolved active agent offering two
// reasoning-level variants, and a session list — everything every
// global dialog-opening key and cycleVariant need to succeed without
// panicking. Mirrors newDialogUI's config (open_dialog_test.go) on top
// of the full newBusyUIWithWorkspace fixture that newDialogUI omits.
func newKeyRoutingUI(t *testing.T) (*UI, *MockWorkspace) {
	t.Helper()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{TUI: &config.TUIOptions{}},
		Agents: map[string]config.Agent{
			"coder": {ID: "coder", Name: "Coder", Mode: config.AgentModePrimary},
		},
	}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1"}}}, nil).AnyTimes()
	ws.EXPECT().CanEnterSandbox().Return(true).AnyTimes()
	ws.EXPECT().PermissionYoloSkipMerge().Return(true).AnyTimes()
	ws.EXPECT().DataMaskingPolicy().Return(config.DataMaskingPolicy{}).AnyTimes()

	m := newBusyUIWithWorkspace(ws)
	m.agentReady = true
	m.agentActiveKnown = true
	m.agentActiveSession = "s1"
	m.agentActive = workspace.ActiveAgent{
		AgentID:    "coder",
		ModelCfg:   config.SelectedModel{Model: "test-model"},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ReasoningLevels: []string{"low", "high"}}},
	}
	return m, ws
}

func keyMsg(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	default:
		// Runes and ctrl/alt combos parse from their string form (e.g.
		// "ctrl+c", "x", "!").
		k := tea.KeyPressMsg{Text: s}
		if len(s) == 1 {
			k.Code = rune(s[0])
		}
		return k
	}
}

// ctrlKey builds a KeyPressMsg matching a "ctrl+X" binding.
func ctrlKey(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl}
}

func TestHandleKeyPressMsg_QuitKeyAlwaysWinsFirst(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	m.handleKeyPressMsg(ctrlKey('c'))

	require.True(t, m.dialog.ContainsDialog(dialog.QuitID))
}

func TestHandleKeyPressMsg_QuitKeyNoOpWhenQuitDialogAlreadyOpen(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.dialog.OpenDialogWithGrace(idOnlyDialog{id: dialog.QuitID})

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(ctrlKey('c'))
	})
	require.True(t, m.dialog.ContainsDialog(dialog.QuitID))
}

func TestHandleKeyPressMsg_RoutesToOpenDialog(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.dialog.OpenDialogWithGrace(idOnlyDialog{id: dialog.ModelsID})

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(keyMsg("x"))
	})
}

func TestHandleKeyPressMsg_TabTogglesActiveInlineFocus(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	editor := newMockInlineEditor(gomock.NewController(t))
	editor.MockMouseClickableEditor.EXPECT().Height(gomock.Any()).Return(3).AnyTimes()
	m.activeInline = editor
	m.focus = uiFocusEditor

	editor.MockMouseClickableEditor.EXPECT().SetFocused(false)
	m.handleKeyPressMsg(keyMsg("tab"))

	require.Equal(t, uiFocusMain, m.focus)

	editor.MockMouseClickableEditor.EXPECT().SetFocused(true)
	m.handleKeyPressMsg(keyMsg("tab"))

	require.Equal(t, uiFocusEditor, m.focus)
}

func TestHandleKeyPressMsg_ActiveInlineHandlesKeys(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusEditor
	editor := newMockInlineEditor(gomock.NewController(t))
	editor.MockMouseClickableEditor.EXPECT().HandleKey(gomock.Any()).Return(false, nil)
	editor.MockMouseClickableEditor.EXPECT().HeightChanged().Return(false)
	m.activeInline = editor

	m.handleKeyPressMsg(keyMsg("x"))

	require.NotNil(t, m.activeInline, "HandleKey returning done=false must keep the inline editor active")
}

func TestHandleKeyPressMsg_ChatCancelWhenEscapeCancelsTrue(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	m.agentReady = true
	m.isCanceling = true
	m.agentBusyCache.set(true)
	m.sessionBusyCache.set(true)
	m.busyFetchInFlight = true // keeps dispatchBusyRefresh's returned cmd nil
	// NOTE: Keeps the TTL backstop in Update from probing LSP state.
	m.lspCheckedAt = time.Now()
	ws.EXPECT().AgentTakeQueuedPrompts("s1").Return(nil, nil)
	ws.EXPECT().AgentCancel("s1")

	runCmds(m, m.handleKeyPressMsg(keyMsg("esc")))

	require.False(t, m.turnIsSpinning)
}

func TestHandleKeyPressMsg_ChatCancelFallsThroughWhenEscapeCancelsFalse(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	// Default fixture: not busy, not viewing a sub-agent, not a branch,
	// so escapeCancels() is false and esc must not reach AgentCancel (no
	// expectation is set, so gomock fails loudly if it does).

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(keyMsg("esc"))
	})
}

func TestHandleKeyPressMsg_GlobalHelp(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	require.False(t, m.status.ShowingAll())

	m.handleKeyPressMsg(ctrlKey('g'))

	require.True(t, m.status.ShowingAll())
}

func TestHandleKeyPressMsg_GlobalCommands(t *testing.T) {
	t.Parallel()

	m, _ := newKeyRoutingUI(t)

	m.handleKeyPressMsg(ctrlKey('p'))

	require.True(t, m.dialog.ContainsDialog(dialog.CommandsID))
}

func TestHandleKeyPressMsg_GlobalModels(t *testing.T) {
	t.Parallel()

	m, _ := newKeyRoutingUI(t)

	m.handleKeyPressMsg(ctrlKey('l'))

	require.True(t, m.dialog.ContainsDialog(dialog.ModelsID))
}

// TestHandleKeyPressMsg_ModelShortcutsInASubAgent pins that a sub-agent's
// transcript refuses the shortcuts that would edit a model of its own,
// and says where the model is changed instead, while a branch keeps them.
func TestHandleKeyPressMsg_ModelShortcutsInASubAgent(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		key  tea.KeyPressMsg
		open string
	}{
		{"ctrl+l", ctrlKey('l'), dialog.ModelsID},
		{"ctrl+e", ctrlKey('e'), dialog.VariantsID},
	} {
		t.Run(tt.name+" warns in a sub-agent", func(t *testing.T) {
			t.Parallel()
			m, _ := newKeyRoutingUI(t)
			m.session = &session.Session{ID: "child1", ParentSessionID: "parent1"}
			m.sessionIsBranch = false

			cmd := m.handleKeyPressMsg(tt.key)

			require.NotNil(t, cmd)
			msg, ok := cmd().(util.InfoMsg)
			require.True(t, ok, "the shortcut must answer with a message")
			require.Equal(t, util.InfoTypeWarn, msg.Type)
			require.Contains(t, msg.Msg, "Switch Agent Model")
			require.False(t, m.dialog.ContainsDialog(tt.open), "no dialog may open")
		})
	}

	t.Run("ctrl+l opens the dialog in a branch", func(t *testing.T) {
		t.Parallel()
		m, _ := newKeyRoutingUI(t)
		m.session = &session.Session{ID: "child1", ParentSessionID: "parent1"}
		m.sessionIsBranch = true

		m.handleKeyPressMsg(ctrlKey('l'))

		require.True(t, m.dialog.ContainsDialog(dialog.ModelsID))
	})
}

func TestHandleKeyPressMsg_GlobalSessions(t *testing.T) {
	t.Parallel()

	m, _ := newKeyRoutingUI(t)

	cmd := m.handleKeyPressMsg(ctrlKey('s'))
	require.NotNil(t, cmd)
	m.Update(workMsg(t, cmd))

	require.True(t, m.dialog.ContainsDialog(dialog.SessionsID))
}

func TestHandleKeyPressMsg_GlobalCycleVariant(t *testing.T) {
	t.Parallel()

	t.Run("no active agent warns", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		cmd := m.handleKeyPressMsg(ctrlKey('e'))

		require.NotNil(t, cmd)
	})

	t.Run("a resolved agent with variants cycles", func(t *testing.T) {
		t.Parallel()
		m, _ := newKeyRoutingUI(t)

		// cycleVariant only builds the AgentEditActive closure here; it
		// is not invoked unless the returned cmd tree is drained, so no
		// workspace expectation is needed to prove this path succeeds.
		cmd := m.handleKeyPressMsg(ctrlKey('e'))

		require.NotNil(t, cmd)
	})
}

func TestHandleKeyPressMsg_GlobalDetailsTogglesWhenHasSession(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	require.False(t, m.detailsOpen)

	m.handleKeyPressMsg(ctrlKey('d'))

	require.True(t, m.detailsOpen)
}

func TestHandleKeyPressMsg_GlobalEndFollow(t *testing.T) {
	t.Parallel()

	t.Run("ctrl+end", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.updateLayoutAndSize()

		require.NotPanics(t, func() {
			m.handleKeyPressMsg(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
		})
	})

	t.Run("ctrl+down", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.updateLayoutAndSize()

		require.NotPanics(t, func() {
			m.handleKeyPressMsg(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModCtrl})
		})
	})
}

func TestHandleKeyPressMsg_GlobalSuspend(t *testing.T) {
	t.Parallel()

	t.Run("busy warns instead of suspending", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentBusyCache.set(true)
		m.sessionBusyCache.set(true)

		cmd := m.handleKeyPressMsg(ctrlKey('z'))

		require.NotNil(t, cmd)
	})

	t.Run("idle suspends", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		cmd := m.handleKeyPressMsg(ctrlKey('z'))

		require.NotNil(t, cmd)
	})
}

func TestHandleKeyPressMsg_GlobalCyclePermissionMode(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	shiftTab := tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}

	ws.EXPECT().PermissionMode().Return(permission.ModeManual)
	ws.EXPECT().PermissionSetMode(permission.ModeAutoAcceptEdits)
	require.NotPanics(t, func() {
		m.handleKeyPressMsg(shiftTab)
	})
	require.Equal(t, permission.ModeAutoAcceptEdits, m.permissionModeCached())

	ws.EXPECT().PermissionMode().Return(permission.ModeAutoAcceptEdits)
	ws.EXPECT().PermissionSetMode(permission.ModeYolo)
	m.handleKeyPressMsg(shiftTab)
	require.Equal(t, permission.ModeYolo, m.permissionModeCached())

	ws.EXPECT().PermissionMode().Return(permission.ModeYolo)
	ws.EXPECT().PermissionSetMode(permission.ModeManual)
	m.handleKeyPressMsg(shiftTab)
	require.Equal(t, permission.ModeManual, m.permissionModeCached())
}

func TestHandleKeyPressMsg_OnboardingStateIsNoOp(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.state = uiOnboarding

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(keyMsg("x"))
	})
}

func TestHandleKeyPressMsg_InitializeState(t *testing.T) {
	t.Parallel()

	t.Run("Switch flips the selection", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.state = uiInitialize
		before := m.onboarding.yesInitializeSelected

		m.handleKeyPressMsg(keyMsg("tab"))

		require.NotEqual(t, before, m.onboarding.yesInitializeSelected)
	})

	t.Run("No declines and returns to landing", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.state = uiInitialize

		m.handleKeyPressMsg(keyMsg("n"))

		require.Equal(t, uiLanding, m.state)
	})
}

func TestHandleKeyPressMsg_CompletionsOpenGateDoesNotPanic(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.completionsOpen = true

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(keyMsg("x"))
	})
}

func TestHandleKeyPressMsg_AddImage(t *testing.T) {
	t.Parallel()

	t.Run("unsupported model is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentReady = true
		m.agentActiveKnown = true
		m.agentActiveSession = "s1"
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: false}}}

		m.handleKeyPressMsg(ctrlKey('f'))

		require.False(t, m.dialog.ContainsDialog(dialog.FilePickerID))
	})

	t.Run("supported opens the file picker", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentReady = true
		m.agentActiveKnown = true
		m.agentActiveSession = "s1"
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: true}}}

		m.handleKeyPressMsg(ctrlKey('f'))

		require.True(t, m.dialog.ContainsDialog(dialog.FilePickerID))
	})
}

func TestHandleKeyPressMsg_PasteImage(t *testing.T) {
	t.Parallel()

	t.Run("unsupported model is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentReady = true
		m.agentActiveKnown = true
		m.agentActiveSession = "s1"
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: false}}}

		require.NotPanics(t, func() {
			m.handleKeyPressMsg(ctrlKey('v'))
		})
	})

	t.Run("supported queues a clipboard read without executing it", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentReady = true
		m.agentActiveKnown = true
		m.agentActiveSession = "s1"
		m.agentActive = workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: true}}}

		require.NotPanics(t, func() {
			m.handleKeyPressMsg(ctrlKey('v'))
		})
	})
}

func TestPasteIdx(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	require.Equal(t, 1, m.pasteIdx(), "first paste starts at 1")

	m.attachments.Update(message.Attachment{FileName: "paste_1.png", MimeType: "image/png"})
	require.Equal(t, 2, m.pasteIdx(), "an existing image attachment bumps the next index")

	m.attachments.Update(message.Attachment{FileName: "paste_2.txt", MimeType: "text/plain"})
	require.Equal(t, 3, m.pasteIdx(), "text and image paste attachments share one counter regardless of extension")
}

func TestHandleKeyPressMsg_SendMessage(t *testing.T) {
	t.Parallel()

	t.Run("backslash continuation inserts a newline instead of sending", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.textarea.SetValue(`line one\`)

		m.handleKeyPressMsg(keyMsg("enter"))

		require.Contains(t, m.textarea.Value(), "line one")
		require.False(t, m.dialog.HasDialogs())
	})

	t.Run("exit opens the quit dialog", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.textarea.SetValue("exit")

		m.handleKeyPressMsg(keyMsg("enter"))

		require.True(t, m.dialog.ContainsDialog(dialog.QuitID))
	})

	t.Run("empty prompt with no attachments is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.textarea.SetValue("")

		cmd := m.handleKeyPressMsg(keyMsg("enter"))

		require.Nil(t, cmd)
	})

	t.Run("empty prompt with a pasted image attachment sends the image", func(t *testing.T) {
		t.Parallel()
		m, ws := newMockBusyUI(t)
		ws.EXPECT().AgentReadyErr().Return(nil)
		m.textarea.SetValue("")
		m.attachments.Update(message.Attachment{
			FileName: "paste_1.png",
			MimeType: "image/png",
			Content:  []byte("fake-png-bytes"),
		})
		require.Len(t, m.attachments.List(), 1, "the pasted image must be queued before Enter is pressed")

		cmd := m.handleKeyPressMsg(keyMsg("enter"))

		require.NotNil(t, cmd, "an image-only prompt is sent even without typed text")
		require.Empty(t, m.attachments.List(), "attachments are cleared once handed off to the send")
	})

	t.Run("bang mode runs a shell command instead of sending", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.bangMode = true
		m.textarea.SetValue("ls")

		cmd := m.handleKeyPressMsg(keyMsg("enter"))

		require.NotNil(t, cmd)
		require.False(t, m.bangMode)
	})

	t.Run("a normal prompt sends the message", func(t *testing.T) {
		t.Parallel()
		m, ws := newMockBusyUI(t)
		ws.EXPECT().AgentReadyErr().Return(nil)
		m.textarea.SetValue("hello")

		cmd := m.handleKeyPressMsg(keyMsg("enter"))

		require.NotNil(t, cmd)
		require.Empty(t, m.textarea.Value())
	})
}

// NOTE: The shell stream reader waits for a sibling command in the batch.
func runInputBatch(cmd tea.Cmd) []tea.Msg {
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	var wg sync.WaitGroup
	results := make([][]tea.Msg, len(batch))
	for i, c := range batch {
		wg.Go(func() { results[i] = runInputBatch(c) })
	}
	wg.Wait()
	return slices.Concat(results...)
}

func TestLandingInputStartsSession(t *testing.T) {
	t.Parallel()

	landing := func(t *testing.T) (*UI, *MockWorkspace) {
		t.Helper()
		m, ws := newKeyRoutingUI(t)
		m.session, m.state = nil, uiLanding
		m.textarea.Focus()
		warmCaches(m, false)
		ws.EXPECT().AgentIsReady().Return(false).AnyTimes()
		ws.EXPECT().PermissionMode().Return(permission.ModeManual).AnyTimes()
		ws.EXPECT().LSPGetStates().Return(nil).AnyTimes()
		return m, ws
	}

	t.Run("pending prompts precede the first prompt after activation", func(t *testing.T) {
		t.Parallel()
		m, ws := landing(t)
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{ID: "new"}, nil)
		ws.EXPECT().SetCurrentSession(gomock.Any(), "new").Return(nil)
		ws.EXPECT().ListUserMessages(gomock.Any(), "new").Return(nil, nil)
		att := message.Attachment{FileName: "note.txt", Content: []byte("test")}
		failed := errors.New("preparation failed")
		ws.EXPECT().AgentReadyErr().Return(nil).Times(4)
		m.vscode = editorcontext.Snapshot{
			Connected: true, ActiveFile: "a.go", RecentFiles: []string{"old.go"},
			Selection: &editorcontext.Selection{StartLine: 3, EndLine: 4, Text: "selected"},
		}
		first := message.QueuedPrompt{Prompt: "first", Context: message.PromptContext(m.vscode.Notice())}
		require.NotEmpty(t, first.Context)
		create := m.sendMessage("first")
		require.Contains(t, infoText(t, m.openSandboxDialog()()), "pending prompts")
		require.False(t, m.dialog.ContainsDialog(dialog.SandboxID))
		m.vscode.Selection.Text = "changed"
		m.vscode.RecentFiles[0] = "new.go"
		require.Nil(t, m.sendMessage("second", att))
		second := message.QueuedPrompt{Prompt: "second", Attachments: []message.Attachment{att}, Context: message.PromptContext(m.vscode.Notice())}
		m.vscode = editorcontext.Snapshot{}
		require.Nil(t, m.sendMessage("third"))
		_, pending := m.Update(create())
		require.NotEmpty(t, m.sandboxChangeBlocker(), "session creation must hand off directly to dispatch")
		m.vscode = editorcontext.Snapshot{Connected: true, ActiveFile: "b.go"}
		last := m.sendMessage("fourth")
		fourth := message.QueuedPrompt{Prompt: "fourth", Context: message.PromptContext(m.vscode.Notice())}
		m.vscode.ActiveFile = "not-submitted.go"
		gomock.InOrder(
			ws.EXPECT().AgentRun(gomock.Any(), "new", first).Return(nil),
			ws.EXPECT().AgentRun(gomock.Any(), "new", second).Return(failed),
			ws.EXPECT().AgentRun(gomock.Any(), "new", message.QueuedPrompt{Prompt: "third"}).Return(nil),
			ws.EXPECT().AgentRun(gomock.Any(), "new", fourth).Return(nil),
		)
		msgs := runInputBatch(tea.Batch(last, pending))
		// NOTE: The error arrives after the next submission has registered.
		var rejected promptFailedMsg
		for _, msg := range msgs {
			switch msg := msg.(type) {
			case agentRunSubmittedMsg:
				m.Update(msg)
			case promptFailedMsg:
				rejected = msg
			}
		}
		require.Equal(t, "new", rejected.sessionID)
		require.ErrorIs(t, rejected.err, failed)
		require.Equal(t, []message.QueuedPrompt{second}, rejected.prompts)
		require.NotEmpty(t, m.sandboxChangeBlocker(), "the failed prompt has not yet been restored")
		m.promptQueue = 2
		m.promptQueueItems = []message.QueuedPrompt{{Prompt: "third"}, {Prompt: "fourth"}}
		m.textarea.SetValue("draft")
		_, cmd := m.Update(rejected)
		runCmds(m, cmd)
		require.Empty(t, m.pendingDispatches)
		require.NotEmpty(t, m.sandboxChangeBlocker(), "accepted prompts are still queued")
		require.Equal(t, "second\n\ndraft", m.textarea.Value())
		require.Equal(t, []message.Attachment{att}, m.attachments.List())
		require.Equal(t, 2, m.promptQueue)
		require.Equal(t, []message.QueuedPrompt{{Prompt: "third"}, {Prompt: "fourth"}}, m.promptQueueItems)
	})

	t.Run("only the opening shell command requests a title", func(t *testing.T) {
		t.Parallel()
		m, ws := landing(t)
		m.forceCompactMode = true
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{ID: "new"}, nil)
		ws.EXPECT().SetCurrentSession(gomock.Any(), "new").Return(nil)
		ws.EXPECT().ListUserMessages(gomock.Any(), "new").Return(nil, nil)

		for i, command := range []string{"pwd", "echo next"} {
			ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", command, gomock.Any(), gomock.Not(nil), i == 0).
				Return(workspace.ShellCommandResponse{Output: "done"}, nil)
			m.handleKeyPressMsg(keyMsg("!"))
			m.textarea.SetValue(command)
			cmd := m.handleKeyPressMsg(keyMsg("enter"))
			require.False(t, m.bangMode)
			if i == 0 {
				require.False(t, m.hasSession())
				_, cmd = m.Update(cmd())
			}
			require.Equal(t, uiChat, m.state)
			require.Equal(t, "new", m.currentSessionID())
			require.True(t, m.isCompact)
			require.True(t, m.isSessionBusy())
			for _, msg := range runInputBatch(cmd) {
				if result, ok := msg.(shellResultMsg); ok {
					require.NotNil(t, m.chat.MessageItem(result.PendingID))
					m.Update(result)
					require.Contains(t, m.chat.MessageItem(result.PendingID).Render(80), "done")
				}
			}
			require.False(t, m.isSessionBusy())
			require.Equal(t, i+1, m.chat.Len())
		}
	})

	queuedShells := func(t *testing.T) (*UI, *MockWorkspace, tea.Cmd) {
		t.Helper()
		m, ws := landing(t)
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{ID: "new"}, nil)
		ws.EXPECT().SetCurrentSession(gomock.Any(), "new").Return(nil)
		ws.EXPECT().ListUserMessages(gomock.Any(), "new").Return(nil, nil).AnyTimes()
		submit := func(command string) tea.Cmd {
			m.handleKeyPressMsg(keyMsg("!"))
			m.textarea.SetValue(command)
			return m.handleKeyPressMsg(keyMsg("enter"))
		}
		create := submit("first")
		require.Nil(t, submit("second"))
		require.False(t, m.hasSession())
		_, cmd := m.Update(create())
		require.Equal(t, 1, m.chat.Len(), "only the running command has a pending item")
		return m, ws, cmd
	}

	oneResult := func(t *testing.T, msgs []tea.Msg) shellResultMsg {
		t.Helper()
		var results []shellResultMsg
		for _, msg := range msgs {
			if result, ok := msg.(shellResultMsg); ok {
				results = append(results, result)
			}
		}
		require.Len(t, results, 1)
		return results[0]
	}

	t.Run("shells submitted before and after creation run one at a time", func(t *testing.T) {
		t.Parallel()
		m, ws, cmd := queuedShells(t)
		require.Nil(t, m.submitInput(sessionInput{command: "third"}))
		for i, command := range []string{"first", "second", "third"} {
			ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", command, gomock.Any(), gomock.Not(nil), i == 0).
				DoAndReturn(func(ctx context.Context, _, _ string, _ int, progress func(string), _ bool) (workspace.ShellCommandResponse, error) {
					progress("streaming")
					return workspace.ShellCommandResponse{Output: "done"}, ctx.Err()
				})
			require.Equal(t, i+1, m.chat.Len())
			require.True(t, m.isSessionBusy())
			msgs := runInputBatch(cmd)
			result := oneResult(t, msgs)
			require.Equal(t, command, result.Command)
			require.Zero(t, result.ExitCode)
			require.Contains(t, infoText(t, m.openSandboxDialog()()), "shell commands")
			require.False(t, m.dialog.ContainsDialog(dialog.SandboxID))
			for _, msg := range msgs {
				if chunk, ok := msg.(shellStreamMsg); ok {
					m.Update(chunk)
				}
			}
			item := m.chat.MessageItem(result.PendingID)
			require.Contains(t, item.Render(80), "streaming")
			_, cmd = m.Update(result)
			require.Contains(t, item.Render(80), "done")
		}
		require.False(t, m.isAgentBusy())
		require.False(t, m.isSessionBusy())
		require.Empty(t, m.sandboxChangeBlocker())
	})

	t.Run("cancel stops the batch and waits for the running shell to finish", func(t *testing.T) {
		t.Parallel()
		m, ws, cmd := queuedShells(t)
		m.agentReady = false
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "first", gomock.Any(), gomock.Not(nil), true).
			Return(workspace.ShellCommandResponse{}, nil)
		m.handleKeyPressMsg(keyMsg("esc"))
		m.handleKeyPressMsg(keyMsg("esc"))
		require.True(t, m.isSessionBusy())
		require.Nil(t, m.submitInput(sessionInput{command: "after cancel"}))
		result := oneResult(t, runInputBatch(cmd))
		require.Equal(t, 130, result.ExitCode)
		require.NoError(t, result.Err)
		_, cmd = m.Update(result)
		require.Contains(t, m.chat.MessageItem(result.PendingID).Render(80), "exit 130")
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "after cancel", gomock.Any(), gomock.Not(nil), false).
			Return(workspace.ShellCommandResponse{}, nil)
		m.Update(oneResult(t, runInputBatch(cmd)))
		require.False(t, m.isSessionBusy())
	})

	t.Run("shell failure completes the item and advances the queue", func(t *testing.T) {
		t.Parallel()
		m, ws, cmd := queuedShells(t)
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "first", gomock.Any(), gomock.Not(nil), true).
			Return(workspace.ShellCommandResponse{}, errors.New("spawn failed"))
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "second", gomock.Any(), gomock.Not(nil), false).
			Return(workspace.ShellCommandResponse{}, nil)
		failed := oneResult(t, runInputBatch(cmd))
		_, cmd = m.Update(failed)
		require.Contains(t, m.chat.MessageItem(failed.PendingID).Render(80), "exit 1")
		require.True(t, m.isSessionBusy())
		msgs := runInputBatch(cmd)
		require.Contains(t, msgs, util.NewErrorMsg(errors.New("shell: spawn failed")))
		m.Update(oneResult(t, msgs))
		require.False(t, m.isSessionBusy())
	})

	t.Run("sessions start independently and advance their own shells in order", func(t *testing.T) {
		t.Parallel()
		m, ws, firstCmd := queuedShells(t)
		ws.EXPECT().ListUserMessages(gomock.Any(), "other").Return(nil, nil).AnyTimes()
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "first", gomock.Any(), gomock.Not(nil), true).
			Return(workspace.ShellCommandResponse{Output: "old output"}, nil)
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "second", gomock.Any(), gomock.Not(nil), false).
			DoAndReturn(func(ctx context.Context, _, _ string, _ int, progress func(string), _ bool) (workspace.ShellCommandResponse, error) {
				progress("offscreen chunk")
				return workspace.ShellCommandResponse{Output: "second output"}, ctx.Err()
			})
		for _, command := range []string{"other first", "other second"} {
			ws.EXPECT().AgentRunShellCommand(gomock.Any(), "other", command, gomock.Any(), gomock.Not(nil), false).
				Return(workspace.ShellCommandResponse{Output: command}, nil)
		}

		m.Update(loadSessionMsg{session: &session.Session{ID: "other"}})
		require.False(t, m.isSessionBusy())
		require.True(t, m.isAgentBusy())
		otherCmd := m.submitInput(sessionInput{command: "other first"})
		require.NotNil(t, otherCmd, "the new session must not wait for the old shell")
		require.True(t, m.isSessionBusy())
		require.Nil(t, m.submitInput(sessionInput{command: "other second"}))
		other := oneResult(t, runInputBatch(otherCmd))
		require.Equal(t, "other first", other.Command)

		first := oneResult(t, runInputBatch(firstCmd))
		_, secondCmd := m.Update(first)
		require.NotNil(t, secondCmd, "the old queue must keep moving off screen")
		msgs := runInputBatch(secondCmd)
		second := oneResult(t, msgs)
		require.Equal(t, "second", second.Command)
		for _, msg := range msgs {
			if chunk, ok := msg.(shellStreamMsg); ok {
				m.Update(chunk)
			}
		}
		require.Equal(t, 1, m.chat.Len())
		require.NotContains(t, m.chat.MessageItem(other.PendingID).Render(80), "offscreen chunk")
		_, otherCmd = m.Update(other)
		last := oneResult(t, runInputBatch(otherCmd))
		require.Equal(t, "other second", last.Command)
		m.Update(last)
		require.Equal(t, 2, m.chat.Len())
		require.False(t, m.isSessionBusy())
		require.True(t, m.isAgentBusy(), "the first session still has a running shell")
		require.NotEmpty(t, m.sandboxChangeBlocker(), "the offscreen shell still owns its queue")

		m.Update(loadSessionMsg{session: &session.Session{ID: "new"}})
		items, _ := m.buildSessionItems("new", []message.Message{{
			Role: message.User, Parts: []message.ContentPart{message.ShellCommand{Command: first.Command, Output: first.Output}},
		}})
		m.Update(sessionMessagesMsg{transcriptRead: m.loadingTranscript, items: items})
		require.True(t, m.isSessionBusy())
		require.Equal(t, 2, m.chat.Len(), "the persisted result and the live shell must both be present")
		item := m.chat.MessageItem(second.PendingID)
		require.NotNil(t, item)
		require.Contains(t, item.Render(80), "offscreen chunk")
		m.Update(second)
		require.Contains(t, item.Render(80), "second output")
		require.Equal(t, 2, m.chat.Len())
		require.False(t, m.isAgentBusy())
	})

	t.Run("cancel only stops the visible session and clears its waiting commands", func(t *testing.T) {
		t.Parallel()
		m, ws, firstCmd := queuedShells(t)
		m.agentReady = false
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "first", gomock.Any(), gomock.Not(nil), true).
			Return(workspace.ShellCommandResponse{}, nil)
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "second", gomock.Any(), gomock.Not(nil), false).
			Return(workspace.ShellCommandResponse{}, nil)
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "other", "cancel me", gomock.Any(), gomock.Not(nil), false).
			Return(workspace.ShellCommandResponse{}, nil)

		m.handleKeyPressMsg(keyMsg("esc"))
		m.Update(loadSessionMsg{session: &session.Session{ID: "other"}})
		require.False(t, m.isCanceling, "the first escape belongs to the previous session")
		otherCmd := m.submitInput(sessionInput{command: "cancel me"})
		require.NotNil(t, otherCmd)
		require.Nil(t, m.submitInput(sessionInput{command: "never run"}))
		m.handleKeyPressMsg(keyMsg("esc"))
		m.Update(cancelTimerExpiredMsg{sessionID: "new"})
		require.True(t, m.isCanceling)
		m.handleKeyPressMsg(keyMsg("esc"))
		other := oneResult(t, runInputBatch(otherCmd))
		require.Equal(t, 130, other.ExitCode)
		m.Update(other)
		require.False(t, m.isSessionBusy())
		require.True(t, m.isAgentBusy())

		first := oneResult(t, runInputBatch(firstCmd))
		require.Zero(t, first.ExitCode)
		_, next := m.Update(first)
		require.NotNil(t, next)
		second := oneResult(t, runInputBatch(next))
		require.Zero(t, second.ExitCode)
		m.Update(second)
		require.Equal(t, 1, m.chat.Len())
		require.False(t, m.isAgentBusy())
	})

	t.Run("deleting an offscreen session stops its queue and ignores its late result", func(t *testing.T) {
		t.Parallel()
		m, ws, cmd := queuedShells(t)
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "first", gomock.Any(), gomock.Not(nil), true).
			Return(workspace.ShellCommandResponse{Output: "discard me"}, nil)
		m.Update(loadSessionMsg{session: &session.Session{ID: "other"}})
		m.Update(pubsub.Event[session.Session]{Type: pubsub.DeletedEvent, Payload: session.Session{ID: "new"}})
		require.False(t, m.isAgentBusy())
		result := oneResult(t, runInputBatch(cmd))
		require.Equal(t, 130, result.ExitCode)
		m.Update(result)
		require.False(t, m.isAgentBusy())
		require.Zero(t, m.chat.Len())
	})

	t.Run("creation failure never executes the command", func(t *testing.T) {
		t.Parallel()
		m, ws := landing(t)
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{}, errors.New("disk full"))
		m.handleKeyPressMsg(keyMsg("!"))
		m.textarea.SetValue("pwd")
		cmd := m.handleKeyPressMsg(keyMsg("enter"))
		_, cmd = m.Update(cmd())
		require.Contains(t, collectInfoMsgs(cmd)[0].Msg, "disk full")
		require.Equal(t, uiLanding, m.state)
		require.False(t, m.hasSession())
		require.False(t, m.isSessionBusy())
		require.Empty(t, m.pendingSessionInputs)
		require.Zero(t, m.chat.Len())
		require.Equal(t, editorText{text: "pwd", shell: true}, m.currentEditorText())
		require.Empty(t, m.sandboxChangeBlocker(), "a recovered draft is no longer pending")
	})

	t.Run("failed creation restores the batch ahead of the new draft", func(t *testing.T) {
		t.Parallel()
		m, ws := landing(t)
		ws.EXPECT().AgentReadyErr().Return(nil).Times(2)
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{}, errors.New("disk full"))
		m.handleKeyPressMsg(keyMsg("!"))
		m.textarea.SetValue("pwd")
		create := m.handleKeyPressMsg(keyMsg("enter"))
		att := message.Attachment{FileName: "first.txt", Content: []byte("first")}
		m.attachments.Update(att)
		m.textarea.SetValue("one")
		m.handleKeyPressMsg(keyMsg("enter"))
		m.textarea.SetValue("two")
		m.handleKeyPressMsg(keyMsg("enter"))
		draft := message.Attachment{FileName: "draft.txt", Content: []byte("draft")}
		m.attachments.Update(draft)
		m.textarea.SetValue("typing")
		m.Update(create())
		require.Equal(t, editorText{text: "!pwd\n\none\n\ntwo\n\ntyping"}, m.currentEditorText())
		require.Equal(t, []message.Attachment{att, draft}, m.attachments.List())
		require.Empty(t, m.pendingSessionInputs)
		require.Empty(t, m.bangQueues)
	})

	t.Run("late creation cannot consume a new batch after switching away and back", func(t *testing.T) {
		t.Parallel()
		m, ws := landing(t)
		att := message.Attachment{FileName: "first.txt", Content: []byte("first")}
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{ID: "old"}, nil)
		ws.EXPECT().AgentReadyErr().Return(nil)
		create := m.sendMessage("!literal", att)
		m.Update(loadSessionMsg{session: &session.Session{ID: "other"}, draftAfter: &editorDraft{}})
		require.Empty(t, m.textarea.Value())
		require.Empty(t, m.attachments.List())
		m.newSession()
		require.Equal(t, editorText{text: "!literal"}, m.currentEditorText())
		require.Equal(t, []message.Attachment{att}, m.attachments.List())
		ws.EXPECT().AgentReadyErr().Return(nil)
		next := m.handleKeyPressMsg(keyMsg("enter"))
		require.NotNil(t, next)
		m.Update(create())
		require.False(t, m.hasSession())
		require.Equal(t, []sessionInput{{prompt: message.QueuedPrompt{Prompt: "!literal", Attachments: []message.Attachment{att}}}}, m.pendingSessionInputs)
		require.Empty(t, m.interruptedInputs)
	})

	t.Run("a prompt with an attachment and a shell start independently", func(t *testing.T) {
		t.Parallel()
		m, ws := landing(t)
		att := message.Attachment{FileName: "note.txt", MimeType: "text/plain", Content: []byte("test")}
		ws.EXPECT().AgentReadyErr().Return(nil)
		ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{ID: "new"}, nil)
		ws.EXPECT().SetCurrentSession(gomock.Any(), "new").Return(nil)
		ws.EXPECT().ListUserMessages(gomock.Any(), "new").Return(nil, nil)
		ws.EXPECT().AgentRun(gomock.Any(), "new", message.QueuedPrompt{Prompt: "read this", Attachments: []message.Attachment{att}}).Return(nil)
		ws.EXPECT().AgentRunShellCommand(gomock.Any(), "new", "pwd", gomock.Any(), gomock.Not(nil), false).
			Return(workspace.ShellCommandResponse{}, nil)
		cmd := m.sendMessage("read this", att)
		require.Nil(t, m.submitInput(sessionInput{command: "pwd"}))
		_, cmd = m.Update(cmd())
		msgs := runInputBatch(cmd)
		require.Contains(t, msgs, agentRunSubmittedMsg{dispatch: m.nextDispatch})
		m.Update(oneResult(t, msgs))
		require.Equal(t, "new", m.currentSessionID())
	})
}

func TestFailedLiteralPromptRetriesAsPrompt(t *testing.T) {
	t.Parallel()
	m, ws := newKeyRoutingUI(t)
	m.textarea.Focus()
	warmCaches(m, false)
	ws.EXPECT().AgentReadyErr().Return(nil).Times(2)
	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return(nil, nil).Times(2)
	ws.EXPECT().AgentRun(gomock.Any(), "s1", message.QueuedPrompt{Prompt: "!pwd"}).Return(errors.New("not configured"))
	m.Update(tea.KeyPressMsg{Code: tea.KeyExtended, Text: "!pwd"})
	require.Equal(t, editorText{text: "!pwd"}, m.currentEditorText())
	for _, msg := range runInputBatch(m.handleKeyPressMsg(keyMsg("enter"))) {
		if failed, ok := msg.(promptFailedMsg); ok {
			m.Update(failed)
		}
	}
	require.Equal(t, editorText{text: "!pwd"}, m.currentEditorText())
	ws.EXPECT().AgentRun(gomock.Any(), "s1", message.QueuedPrompt{Prompt: "!pwd"}).Return(nil)
	msgs := runInputBatch(m.handleKeyPressMsg(keyMsg("enter")))
	require.Contains(t, msgs, agentRunSubmittedMsg{dispatch: m.nextDispatch})
	require.Empty(t, m.bangQueues)
}

func TestLiteralBangSurvivesDraftEdits(t *testing.T) {
	t.Parallel()
	m, _ := newKeyRoutingUI(t)
	m.textarea.Focus()
	warmCaches(m, false)
	m.setEditorText(editorText{text: "!pwd"})
	m.Update(tea.PasteMsg{Content: " output"})
	require.Equal(t, editorText{text: "!pwd output"}, m.currentEditorText())
	m.Update(openEditorMsg{Text: "!pwd edited"})
	require.Equal(t, editorText{text: "!pwd edited"}, m.currentEditorText())
	m.setEditorText(editorText{})
	m.Update(openEditorMsg{Text: "!pwd"})
	require.Equal(t, editorText{text: "pwd", shell: true}, m.currentEditorText())
}

func TestHandleKeyPressMsg_NewSession(t *testing.T) {
	t.Parallel()

	t.Run("no session is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.session = nil

		require.NotPanics(t, func() {
			m.handleKeyPressMsg(ctrlKey('n'))
		})
	})

	t.Run("busy warns instead of starting a new session", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentBusyCache.set(true)
		m.sessionBusyCache.set(true)

		cmd := m.handleKeyPressMsg(ctrlKey('n'))

		require.NotNil(t, cmd)
		require.Equal(t, "s1", m.session.ID, "a busy agent must not be interrupted by a new session")
	})
}

func TestHandleKeyPressMsg_EditorTabSwitchesFocusToChat(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusEditor

	m.handleKeyPressMsg(keyMsg("tab"))

	require.Equal(t, uiFocusMain, m.focus)
}

func TestHandleKeyPressMsg_OpenEditor(t *testing.T) {
	t.Parallel()

	t.Run("busy warns instead of opening the editor", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)
		m.agentBusyCache.set(true)
		m.sessionBusyCache.set(true)

		cmd := m.handleKeyPressMsg(ctrlKey('o'))

		require.NotNil(t, cmd)
	})

	t.Run("idle opens the external editor", func(t *testing.T) {
		t.Parallel()
		m, _ := newMockBusyUI(t)

		cmd := m.handleKeyPressMsg(ctrlKey('o'))

		require.NotNil(t, cmd)
	})
}

func TestHandleKeyPressMsg_Newline(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)

	m.handleKeyPressMsg(tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl})

	require.Equal(t, "\n", m.textarea.Value())
}

func TestHandleKeyPressMsg_HistoryNavigation(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.promptHistory.messages = []editorText{{text: "first"}, {text: "second"}}
	m.promptHistory.index = -1

	m.handleKeyPressMsg(keyMsg("up"))
	require.Equal(t, "first", m.textarea.Value())

	// historyPrev() leaves the cursor at column 0, so the first down only
	// walks the cursor back to the end of the line; the second down (now
	// at editor end) is what actually returns to the saved draft.
	m.handleKeyPressMsg(keyMsg("down"))
	m.handleKeyPressMsg(keyMsg("down"))
	require.Empty(t, m.textarea.Value())
}

func TestHandleKeyPressMsg_EditorEscapeRestoresDraft(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.promptHistory.messages = []editorText{{text: "first"}}
	m.promptHistory.index = -1
	m.handleKeyPressMsg(keyMsg("up"))
	require.Equal(t, "first", m.textarea.Value())

	m.handleKeyPressMsg(keyMsg("esc"))

	require.Equal(t, -1, m.promptHistory.index)
}

func TestHandleKeyPressMsg_EditorCommandsOnlyWhenEmpty(t *testing.T) {
	t.Parallel()

	t.Run("empty textarea opens commands", func(t *testing.T) {
		t.Parallel()
		m, _ := newKeyRoutingUI(t)
		m.textarea.SetValue("")

		m.handleKeyPressMsg(keyMsg("/"))

		require.True(t, m.dialog.ContainsDialog(dialog.CommandsID))
	})

	t.Run("non-empty textarea types the slash instead", func(t *testing.T) {
		t.Parallel()
		m, _ := newKeyRoutingUI(t)
		m.textarea.Focus()
		m.textarea.SetValue("hello")

		m.handleKeyPressMsg(keyMsg("/"))

		require.False(t, m.dialog.HasDialogs())
		require.Contains(t, m.textarea.Value(), "/")
	})
}

func TestHandleKeyPressMsg_PlainTypingUpdatesTextareaAndDraft(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.textarea.Focus()

	m.handleKeyPressMsg(keyMsg("x"))

	require.Equal(t, "x", m.textarea.Value())
}

func TestHandleKeyPressMsg_BangModeEntryAndExit(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.textarea.Focus()
	require.False(t, m.bangMode)

	m.handleKeyPressMsg(keyMsg("!"))

	require.True(t, m.bangMode)
	require.True(t, m.bangWasEmpty)

	m.handleKeyPressMsg(keyMsg("backspace"))

	require.False(t, m.bangMode)
}

func TestHandleKeyPressMsg_MentionAgentTriggerOpensCompletions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{
		Agents: map[string]config.Agent{
			"reviewer": {ID: "reviewer", Name: "Reviewer", Mode: config.AgentModeSubagent},
		},
	}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)

	m.handleKeyPressMsg(keyMsg("@"))

	require.True(t, m.completionsOpen)
}

func TestHandleKeyPressMsg_MentionSkillTriggerOpensCompletions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	m := newBusyUIWithWorkspace(ws)
	m.skillEntries = []skills.CatalogEntry{{Name: "jq", Description: "Query JSON"}}

	m.handleKeyPressMsg(keyMsg("&"))

	require.True(t, m.completionsOpen)
}

// TestHandleKeyPressMsg_EnterOnFileCompletionQueuesCommand pins that
// selecting a file completion by keyboard queues the command
// applyCompletionSelection returns instead of dropping it: a file
// selection always carries a non-nil attachment-loading command
// alongside any layout command, so it must never be silently lost.
func TestHandleKeyPressMsg_EnterOnFileCompletionQueuesCommand(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.completions.SetItems([]completions.FileCompletionValue{{Path: "main.go"}}, nil)
	m.completionsOpen = true

	cmd := m.handleKeyPressMsg(keyMsg("enter"))

	require.NotNil(t, cmd, "a file selection's attachment command must not be dropped")
	require.False(t, m.completionsOpen, "selecting without KeepOpen must close the popup")
}

// TestHandleKeyPressMsg_EscapeClosesCompletionsPopup pins the other
// branch of the same switch: Cancel reports completions.ClosedMsg,
// which must close the popup directly without routing through
// applyCompletionSelection.
func TestHandleKeyPressMsg_EscapeClosesCompletionsPopup(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.completions.SetItems([]completions.FileCompletionValue{{Path: "main.go"}}, nil)
	m.completionsOpen = true

	cmd := m.handleKeyPressMsg(keyMsg("esc"))

	require.Nil(t, cmd)
	require.False(t, m.completionsOpen)
}

func TestHandleKeyPressMsg_MainFocusTabReturnsToEditor(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain

	m.handleKeyPressMsg(keyMsg("tab"))

	require.Equal(t, uiFocusEditor, m.focus)
}

func TestHandleKeyPressMsg_MainFocusTabStaysWhenViewingSubAgent(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain
	m.session = &session.Session{ID: "child1", ParentSessionID: "parent1"}
	m.sessionIsBranch = false

	m.handleKeyPressMsg(keyMsg("tab"))

	require.Equal(t, uiFocusMain, m.focus)
}

func TestHandleKeyPressMsg_MainFocusNewSession(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain
	m.agentBusyCache.set(true)
	m.sessionBusyCache.set(true)

	cmd := m.handleKeyPressMsg(ctrlKey('n'))

	require.NotNil(t, cmd)
}

func TestHandleKeyPressMsg_MainFocusOpenSubSessionWithoutSelectionIsNoOp(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(keyMsg("enter"))
	})
}

func TestHandleKeyPressMsg_MainFocusExpand(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain

	require.NotPanics(t, func() {
		m.handleKeyPressMsg(keyMsg(" "))
	})
}

func TestHandleKeyPressMsg_MainFocusScrolling(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain
	m.updateLayoutAndSize()

	for _, k := range []tea.KeyPressMsg{
		keyMsg("up"), keyMsg("down"),
		{Code: 'K', Text: "K"},
		{Code: 'J', Text: "J"},
		keyMsg("u"), keyMsg("d"),
		{Code: tea.KeyPgUp},
		{Code: tea.KeyPgDown},
		{Code: 'g', Text: "g"},
		{Code: 'G', Text: "G"},
	} {
		require.NotPanics(t, func() {
			m.handleKeyPressMsg(k)
		})
	}
}

func TestHandleKeyPressMsg_MainFocusDefaultFallsThroughToGlobalKeys(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	m.focus = uiFocusMain
	require.False(t, m.status.ShowingAll())

	m.handleKeyPressMsg(ctrlKey('g'))

	require.True(t, m.status.ShowingAll())
}
