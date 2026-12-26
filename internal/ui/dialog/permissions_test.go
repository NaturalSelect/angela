package dialog

import (
	"context"
	"errors"
	"image"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func newTestPermissions(t *testing.T) *Permissions {
	t.Helper()
	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	perm := permission.PermissionRequest{
		ID:         "perm-test",
		ToolCallID: "tool-call-test",
		ToolName:   "bash",
	}
	return NewPermissions(com, testWorkingDir(""), perm)
}

func TestPermissionsBashUsesExecutionDirectory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, workingDir, command, want string
	}{
		{"change from subdirectory", "sub", "cd /work && pwd", "cd /work && pwd"},
		{"resolved subdirectory", "/work/sub", "cd /work && pwd", "cd /work && pwd"},
		{"relative cd is another change", "sub", "cd sub && pwd", "cd sub && pwd"},
		{"already in subdirectory", "sub", "cd /work/sub && pwd", "pwd"},
		{"already in absolute directory", "/other", "cd /other && pwd", "pwd"},
		{"default directory", "", "cd /work && pwd", "pwd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newTestPermissions(t)
			p.workingDir = testWorkingDir("/work")
			p.permission.Params = tools.BashPermissionsParams{WorkingDir: tc.workingDir, Command: tc.command}
			require.Equal(t, tc.want, strings.TrimSpace(ansi.Strip(p.renderBashContent(100))))
		})
	}
}

func TestPermissionsBashShowsSameDirectoryChangeAsRemote(t *testing.T) {
	t.Parallel()
	p := newTestPermissions(t)
	p.workingDir = testWorkingDir("/work")
	p.permission.ToolName = toolnames.Bash
	p.permission.Path = "/work/sub"
	p.permission.Params = tools.PreviewOf(toolnames.Bash, `{"working_dir":"sub","command":"cd /work && pwd"}`, "/work").Params
	panel, ok := RemotePanel(p)
	require.True(t, ok)
	require.Equal(t, "Working directory: /work/sub\nCommand:\ncd /work && pwd", panel.Text)
	require.Contains(t, ansi.Strip(p.renderContent(100)), "cd /work && pwd")
}

func TestPermissionsWebFetchRoute(t *testing.T) {
	t.Parallel()
	p := newTestPermissions(t)
	params := tools.WebFetchPermissionsParams{URL: "https://docs.example/page?lang=zh"}
	p.permission.Params = params
	direct := ansi.Strip(p.renderWebFetchContent(100))
	require.Contains(t, direct, params.URL)
	require.NotContains(t, direct, "DeepSeek")

	params.ViaOrigin = "https://proxy.example:8443"
	params.Notice = "Full query forwarded. May fetch directly."
	p.permission.Params = params
	via := ansi.Strip(p.renderWebFetchContent(100))
	require.Contains(t, via, params.ViaOrigin)
	require.Contains(t, via, params.Notice)
	require.Contains(t, via, params.URL)
}

func TestPermissionsMCPIdentity(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	svc := permission.NewPermissionService(t.TempDir(), permission.ModeManual, nil)
	events := svc.Subscribe(ctx)
	const name = toolnames.MCPPrefix + "team_docs_search"
	done := make(chan permission.Decision, 1)
	go func() {
		done <- svc.Gate(ctx, permission.GateRequest{
			SessionID: "session", ToolCallID: "call",
			Access: permission.Access{Action: permission.ActionMCP, Tool: name, Server: "team_docs", MCPTool: "search"},
		})
	}()

	ev, ok := <-events
	require.True(t, ok, "no permission prompt")
	require.True(t, svc.Grant(ev.Payload))
	require.True(t, (<-done).Allowed())
	p := newTestPermissions(t)
	p.permission = ev.Payload
	require.Contains(t, ansi.Strip(p.renderToolName(100)), "team_docs "+styles.ArrowRightIcon+" search")
}

func TestPermissionsLegacyMCPIdentity(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	p.permission.ToolName = toolnames.MCPPrefix + "team_docs_search"
	require.Contains(t, ansi.Strip(p.renderToolName(100)), p.permission.ToolName)
}

// TestPermissions_ActionKeysResolve verifies that action keys produce the
// correct permission response.
func TestPermissions_ActionKeysResolve(t *testing.T) {
	t.Parallel()

	tests := []struct {
		key    tea.KeyPressMsg
		action PermissionAction
	}{
		{keyMsg('a'), PermissionAllow},
		{keyMsg('A'), PermissionAllow},
		{keyMsg('d'), PermissionDeny},
		{keyMsg('D'), PermissionDeny},
		{keyMsg('s'), PermissionAllowForSession},
		{keyMsg('S'), PermissionAllowForSession},
	}

	for _, tc := range tests {
		p := newTestPermissions(t)
		action := p.HandleMsg(tc.key)
		resp, ok := action.(ActionPermissionResponse)
		require.Truef(t, ok, "key %q should produce ActionPermissionResponse", tc.key.Text)
		require.Equal(t, tc.action, resp.Action)
	}
}

// TestPermissions_NavigationCyclesOptions verifies that tab and arrow keys
// cycle through the four permission options.
func TestPermissions_NavigationCyclesOptions(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	require.Equal(t, 0, p.selectedOption)

	// Tab cycles forward.
	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 1, p.selectedOption)

	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 2, p.selectedOption)

	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 3, p.selectedOption)

	// Wrap around.
	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 0, p.selectedOption)

	// Left cycles backward.
	p.HandleMsg(keyMsg('h'))
	require.Equal(t, 3, p.selectedOption)
}

// TestPermissions_EnterConfirmsSelection verifies that enter confirms the
// currently selected option.
func TestPermissions_EnterConfirmsSelection(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	p.selectedOption = 1 // Allow for session.

	action := p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	resp, ok := action.(ActionPermissionResponse)
	require.True(t, ok)
	require.Equal(t, PermissionAllowForSession, resp.Action)
}

// TestPermissions_EscapeDenies verifies that escape denies the request.
func TestPermissions_EscapeDenies(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	action := p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	resp, ok := action.(ActionPermissionResponse)
	require.True(t, ok)
	require.Equal(t, PermissionDeny, resp.Action)
}

// TestPermissions_DenyWithReasonEntersTextMode verifies that choosing
// the "Reason" option, whether by its key shortcut or by selecting it
// and pressing enter, opens the text box instead of resolving the
// request right away.
func TestPermissions_DenyWithReasonEntersTextMode(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	action := p.HandleMsg(keyMsg('r'))
	require.Nil(t, action, "the shortcut should switch modes, not resolve the request")
	require.True(t, p.denyReasonMode)
	require.True(t, p.denyReasonInput.Focused())

	p2 := newTestPermissions(t)
	p2.selectedOption = len(p2.options()) - 1 // "Reason" is always last.
	action = p2.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, action)
	require.True(t, p2.denyReasonMode)
}

// TestPermissions_DenyWithReasonSubmitsTypedText verifies that text
// typed into the reason box travels through to the response on
// PermissionRequest.DenyReason, which is how it eventually reaches the
// model's tool response.
func TestPermissions_DenyWithReasonSubmitsTypedText(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	p.enterDenyReasonMode()

	for _, r := range "not now" {
		p.HandleMsg(keyMsg(r))
	}

	action := p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	resp, ok := action.(ActionPermissionResponse)
	require.True(t, ok, "enter should submit and resolve the request")
	require.Equal(t, PermissionDeny, resp.Action)
	require.Equal(t, "not now", resp.Permission.DenyReason)
}

// TestPermissions_DenyWithReasonEscapeCancels verifies that escape
// inside the reason box backs out to the button row instead of
// resolving or closing the dialog, so a user who opened it by mistake
// isn't forced to submit a denial.
func TestPermissions_DenyWithReasonEscapeCancels(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	p.enterDenyReasonMode()

	action := p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.Nil(t, action)
	require.False(t, p.denyReasonMode)
}

// TestPermissions_DenyWithReasonEmptySubmit verifies that submitting
// with no typed text still denies, just without a reason attached.
func TestPermissions_DenyWithReasonEmptySubmit(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	p.enterDenyReasonMode()

	action := p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	resp, ok := action.(ActionPermissionResponse)
	require.True(t, ok)
	require.Equal(t, PermissionDeny, resp.Action)
	require.Empty(t, resp.Permission.DenyReason)
}

// TestPermissions_DenyWithReasonPasteInsertsText verifies that a
// terminal paste (bracketed-paste, as opposed to individual key
// presses) lands in the reason box instead of being silently dropped.
// This is the path a clipboard paste takes, including IME-composed
// CJK text some terminals deliver as one paste burst rather than a
// run of key presses.
func TestPermissions_DenyWithReasonPasteInsertsText(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t)
	p.enterDenyReasonMode()

	p.HandleMsg(tea.PasteMsg{Content: "不需要执行这个操作"})

	action := p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	resp, ok := action.(ActionPermissionResponse)
	require.True(t, ok, "enter should submit and resolve the request")
	require.Equal(t, PermissionDeny, resp.Action)
	require.Equal(t, "不需要执行这个操作", resp.Permission.DenyReason)
}

// TestPermissions_DenyReasonCursorAccountsForWideRunes verifies that
// the reason box's screen cursor lands past double-width runes (CJK
// text) by their real display width, not by rune count. textinput's
// own Cursor() offsets by rune count, which would park the cursor in
// the middle of the text for any non-ASCII reason.
func TestPermissions_DenyReasonCursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	const w, h = 100, 30
	scr := uv.NewScreenBuffer(w, h)

	pASCII := newTestPermissions(t)
	pASCII.enterDenyReasonMode()
	for _, r := range "abc" {
		pASCII.HandleMsg(keyMsg(r))
	}
	curASCII := pASCII.Draw(scr, image.Rect(0, 0, w, h))
	require.NotNil(t, curASCII)

	pCJK := newTestPermissions(t)
	pCJK.enterDenyReasonMode()
	pCJK.HandleMsg(tea.PasteMsg{Content: "不好呀"})
	curCJK := pCJK.Draw(scr, image.Rect(0, 0, w, h))
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}

// TestPermissions_RenameShowsSymbolChange pins that approving a rename
// tells the user which symbol becomes which. A rename spans files the
// dialog never shows, so the two names are the whole basis for the
// decision.
func TestPermissions_RenameShowsSymbolChange(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	p := NewPermissions(com, testWorkingDir(""), permission.PermissionRequest{
		ID:         "perm-test",
		ToolCallID: "tool-call-test",
		ToolName:   toolnames.LSPRename,
		Params: tools.RenamePermissionsParams{
			Symbol:  "OldName",
			NewName: "NewName",
		},
	})

	content := ansi.Strip(p.renderContent(80))
	require.Contains(t, content,
		"Symbol: OldName "+styles.ArrowRightIcon+" NewName",
		"the rename must read as a symbol change, not a dump of the raw params")
}

func newMergePermissions(doc string) *Permissions {
	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	p := NewPermissions(com, testWorkingDir(""), permission.PermissionRequest{
		ID:         "perm-test",
		ToolCallID: "tool-call-test",
		ToolName:   toolnames.Merge,
		Params: tools.MergePermissionsParams{
			Name:       tools.ProposalDocumentName,
			NewContent: doc,
		},
	})
	// Some render paths (renderDiff) cache until something marks the
	// viewport dirty; Draw does that on its first pass by sizing it.
	p.viewportDirty = true
	return p
}

func newWritePermissions(filePath, oldContent, newContent string) *Permissions {
	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	p := NewPermissions(com, testWorkingDir(""), permission.PermissionRequest{
		ID:         "perm-test",
		ToolCallID: "tool-call-test",
		ToolName:   toolnames.Write,
		Params: tools.WritePermissionsParams{
			FilePath:   filePath,
			OldContent: oldContent,
			NewContent: newContent,
		},
	})
	p.viewportDirty = true
	return p
}

// A merge proposal always hands back a fresh document (mergeTool.plan
// hardcodes its OldContent to ""), so there is nothing to diff it
// against. It renders as plain syntax-highlighted content instead of a
// diff where every line would show as an addition.
func TestPermissions_MergeShowsTheProposalAsPlainContent(t *testing.T) {
	t.Parallel()

	p := newMergePermissions("# Plan\n\nRewrite the parser.")
	require.False(t, p.hasDiffView(),
		"a merge proposal has no old content, so there is nothing to diff against")

	content := ansi.Strip(p.renderContent(80))
	require.Contains(t, content, "Rewrite the parser.")

	header := ansi.Strip(p.renderHeader(80))
	require.Contains(t, header, "Document")
	require.Contains(t, header, tools.ProposalDocumentName)
	require.NotContains(t, header, "Path",
		"the proposal is held in memory and has no path to show")
}

func drawPermissions(p *Permissions) string {
	scr := uv.NewScreenBuffer(120, 30)
	p.Draw(scr, scr.Bounds())
	return ansi.Strip(scr.Render())
}

func TestPermissions_MergeTranslation(t *testing.T) {
	t.Parallel()

	p := newMergePermissions(strings.Repeat("Rewrite the parser.\n", 50))
	params := p.permission.Params
	p.permission.Translation = func() (string, error) {
		return strings.Repeat("重写解析器。\n", 50), nil
	}
	cmd := p.InitialCmd()
	require.NotNil(t, cmd)
	view := drawPermissions(p)
	require.Contains(t, view, tools.ProposalDocumentName+" (translating…)")
	require.Contains(t, view, "Rewrite the parser.")
	require.NotContains(t, view, "o show")
	p.viewport.SetYOffset(4)
	require.Nil(t, p.HandleMsg(keyMsg('o')))
	require.False(t, p.viewportDirty)

	msg := cmd().(ProposalTranslatedMsg)
	require.False(t, p.viewportDirty, "the command must not update the dialog")
	p.SetTranslation(msg)
	view = drawPermissions(p)
	require.Contains(t, view, tools.ProposalDocumentName+" (translated)")
	require.Contains(t, view, "重写解析器。")
	require.NotContains(t, view, "Rewrite the parser.")
	require.Contains(t, view, "o show original")
	require.Equal(t, 4, p.viewport.YOffset())

	require.Nil(t, p.HandleMsg(keyMsg('o')))
	view = drawPermissions(p)
	require.Contains(t, view, tools.ProposalDocumentName+" (original)")
	require.Contains(t, view, "Rewrite the parser.")
	require.NotContains(t, view, "重写解析器。")
	require.Contains(t, view, "o show translation")
	require.Equal(t, 4, p.viewport.YOffset())

	require.Nil(t, p.HandleMsg(keyMsg('o')))
	require.Contains(t, drawPermissions(p), "重写解析器。")
	resp := p.HandleMsg(keyMsg('a')).(ActionPermissionResponse)
	require.Equal(t, params, resp.Permission.Params)
}

func TestPermissions_MergeTranslationDisabled(t *testing.T) {
	t.Parallel()

	p := newMergePermissions("Rewrite the parser.")
	require.Nil(t, p.InitialCmd())
	view := drawPermissions(p)
	require.Contains(t, view, "Rewrite the parser.")
	require.NotContains(t, view, tools.ProposalDocumentName+" (")
	require.NotContains(t, view, "o show")
	require.Nil(t, p.HandleMsg(keyMsg('o')))
	require.False(t, p.viewportDirty)
}

func TestPermissions_MergeTranslationFailure(t *testing.T) {
	t.Parallel()

	p := newMergePermissions("Rewrite the parser.")
	p.permission.Translation = func() (string, error) { return "partial text", errors.New("provider unavailable") }
	cmd := p.InitialCmd()
	drawPermissions(p)
	p.SetTranslation(cmd().(ProposalTranslatedMsg))
	require.True(t, p.viewportDirty)
	view := drawPermissions(p)
	require.Contains(t, view, tools.ProposalDocumentName+" (translation failed, showing original)")
	require.Contains(t, view, "Rewrite the parser.")
	require.NotContains(t, view, "partial text")
	require.NotContains(t, view, "o show")
	require.Nil(t, p.HandleMsg(keyMsg('o')))
	require.False(t, p.viewportDirty)
}

func TestPermissions_MergeTranslationIgnoresStaleResult(t *testing.T) {
	t.Parallel()

	p := newMergePermissions("Review this.")
	id := p.RequestID()
	p.permission.Translation = func() (string, error) { return "earlier translation", nil }
	cmd := p.InitialCmd()
	p.permission.ID = "next-request"
	p.permission.Translation = func() (string, error) { return "next translation", nil }
	drawPermissions(p)
	msg := cmd().(ProposalTranslatedMsg)
	require.Equal(t, id, msg.RequestID)
	require.Equal(t, "earlier translation", msg.Translation)
	p.SetTranslation(msg)
	require.False(t, p.viewportDirty)
	require.Contains(t, drawPermissions(p), "translating…")
}

// The split/unified switch is offered only where it does something: a
// merge proposal has no old content to diff against, so there is no
// second side to switch between. The fullscreen toggle is different —
// a proposal document can still run long, so it keeps that control
// (and defaults to fullscreen, mirroring Edit/MultiEdit) even though
// it renders as plain content rather than a diff.
func TestPermissions_MergeOffersFullscreenButNotDiffMode(t *testing.T) {
	t.Parallel()

	p := newMergePermissions("# Plan\n\nRewrite the parser.")
	require.True(t, p.fullscreen, "a merge proposal should default to fullscreen like a diff does")

	var names []string
	for _, b := range p.ShortHelp() {
		names = append(names, b.Help().Key)
	}
	require.Contains(t, names, p.keyMap.ToggleFullscreen.Help().Key)
	require.NotContains(t, names, p.keyMap.ToggleDiffMode.Help().Key)
}

// Creating a new file has nothing to diff against, so the dialog shows
// the new content as plain code rather than a diff where every line
// would show as an addition.
func TestPermissions_WriteNewFileShowsPlainContent(t *testing.T) {
	t.Parallel()

	p := newWritePermissions("main.go", "", "package main\n")
	require.False(t, p.hasDiffView(),
		"a new file has no old content, so there is nothing to diff against")

	content := ansi.Strip(p.renderContent(80))
	require.Contains(t, content, "package main")
}

// Overwriting an existing file does have old content to compare
// against, so it keeps the diff view.
func TestPermissions_WriteOverwriteShowsDiff(t *testing.T) {
	t.Parallel()

	p := newWritePermissions("main.go", "package old\n", "package main\n")
	require.True(t, p.hasDiffView(),
		"overwriting a file has old content to diff against")

	content := ansi.Strip(p.renderContent(80))
	require.Contains(t, content, "package main")
}

// A merge ends the branch the instant it's approved (mergeTool.apply sets
// StopTurn), so a session-wide grant for it could never be consulted
// again. Offering "Allow for Session" would mislead the user into
// thinking it does something distinct from Allow.
func TestPermissions_MergeOffersNoAllowForSession(t *testing.T) {
	t.Parallel()

	p := newMergePermissions("# Plan\n\nRewrite the parser.")

	var actions []PermissionAction
	for _, o := range p.options() {
		actions = append(actions, o.action)
	}
	require.Equal(t, []PermissionAction{PermissionAllow, PermissionDeny, PermissionDenyWithReason}, actions)

	rendered, _, _ := p.renderButtons(p.buttonOpts(), 80, false)
	require.NotContains(t, ansi.Strip(rendered), "Allow for Session")

	// Tab must cycle between exactly the three remaining options.
	require.Equal(t, 0, p.selectedOption)
	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 1, p.selectedOption)
	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 2, p.selectedOption)
	p.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, 0, p.selectedOption)

	// The direct "s" shortcut must also be a no-op.
	require.Nil(t, p.HandleMsg(keyMsg('s')))
}

// A forced request is asked every time and the gate never stores a grant for
// it. Offering "Allow for Session" would promise a skip that never happens.
func TestPermissions_ForcedRequestOffersNoAllowForSession(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	p := NewPermissions(com, testWorkingDir(""), permission.PermissionRequest{
		ID:         "perm-reload",
		ToolCallID: "tool-call-reload",
		ToolName:   toolnames.AngelaReload,
		Forced:     true,
	})

	var actions []PermissionAction
	for _, o := range p.options() {
		actions = append(actions, o.action)
	}
	require.Equal(t, []PermissionAction{PermissionAllow, PermissionDeny, PermissionDenyWithReason}, actions)
	require.Nil(t, p.HandleMsg(keyMsg('s')), "the session shortcut must be a no-op")
}

// buttonScreenPos scans a drawn dialog for the screen cell whose hit
// compositor resolves to the given button index, mirroring how a real
// mouse click would land on it.
func buttonScreenPos(t *testing.T, p *Permissions, idx, maxW, maxH int) (x, y int) {
	t.Helper()
	for y := range maxH {
		for x := range maxW {
			if common.HitButtonIndex(p.buttonHit, x, y) == idx {
				return x, y
			}
		}
	}
	t.Fatalf("button %d not found on screen", idx)
	return 0, 0
}

// TestPermissions_MouseClickSelectsButton verifies that clicking a
// button with the mouse resolves it, the same as pressing its key
// shortcut would.
func TestPermissions_MouseClickSelectsButton(t *testing.T) {
	t.Parallel()

	const w, h = 100, 30
	p := newTestPermissions(t)
	scr := uv.NewScreenBuffer(w, h)
	p.Draw(scr, image.Rect(0, 0, w, h))
	require.NotNil(t, p.buttonHit, "a normal-width dialog should offer a single-row button layout")

	x, y := buttonScreenPos(t, p, 2, w, h) // Deny
	action := p.HandleMsg(tea.MouseClickMsg{X: x, Y: y, Button: uv.MouseLeft})
	resp, ok := action.(ActionPermissionResponse)
	require.True(t, ok, "clicking the Deny button should produce a response")
	require.Equal(t, PermissionDeny, resp.Action)
	require.Equal(t, 2, p.selectedOption, "the click should also update the visible selection")
}

// TestPermissions_MouseHoverTracksButton verifies that mouse motion is
// recorded and resolves to the hovered button through the same
// compositor used for clicks.
func TestPermissions_MouseHoverTracksButton(t *testing.T) {
	t.Parallel()

	const w, h = 100, 30
	p := newTestPermissions(t)
	scr := uv.NewScreenBuffer(w, h)
	p.Draw(scr, image.Rect(0, 0, w, h))

	x, y := buttonScreenPos(t, p, 0, w, h) // Allow
	p.HandleMsg(tea.MouseMotionMsg{X: x, Y: y})
	require.Equal(t, 0, common.HitButtonIndex(p.buttonHit, p.hoverX, p.hoverY))
}

// TestPermissions_MergeWithOldContentRendersAsDiff verifies that a merge
// proposal carrying prior content (unlike the fresh-document case) has
// something to diff against and renders through the diff path.
func TestPermissions_MergeWithOldContentRendersAsDiff(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	p := NewPermissions(com, testWorkingDir(""), permission.PermissionRequest{
		ID:         "perm-test",
		ToolCallID: "tool-call-test",
		ToolName:   toolnames.Merge,
		Params: tools.MergePermissionsParams{
			Name:       tools.ProposalDocumentName,
			OldContent: "# Plan\n\nOld version.\n",
			NewContent: "# Plan\n\nNew version.\n",
		},
	})
	p.viewportDirty = true

	require.True(t, p.hasDiffView(), "a merge with prior content has something to diff against")

	content := ansi.Strip(p.renderContent(80))
	require.Contains(t, content, "New version.")
}

// TestPermissions_RenderDiffSplitMode verifies that split mode computes
// and caches the split-formatted diff rather than the unified one.
func TestPermissions_RenderDiffSplitMode(t *testing.T) {
	t.Parallel()

	p := newWritePermissions("main.go", "package old\n", "package main\n")
	split := true
	p.diffSplitMode = &split
	p.viewportDirty = true

	content := p.renderDiff("main.go", "package old\n", "package main\n", 120)
	require.NotEmpty(t, content)
	require.Equal(t, content, p.splitDiffContent)
	require.Empty(t, p.unifiedDiffContent, "split mode must not populate the unified cache")
}

// TestPermissions_RenderDiffUsesCachedContentWhenNotDirty verifies that
// renderDiff skips recomputation and returns the cached content matching
// the current split mode once the viewport is no longer dirty.
func TestPermissions_RenderDiffUsesCachedContentWhenNotDirty(t *testing.T) {
	t.Parallel()

	p := newWritePermissions("main.go", "package old\n", "package main\n")
	p.renderContent(80) // populate the caches through a real render pass.
	p.viewportDirty = false
	p.unifiedDiffContent = "cached-unified"
	p.splitDiffContent = "cached-split"

	require.Equal(t, "cached-unified", p.renderDiff("main.go", "package old\n", "package main\n", 80))

	split := true
	p.diffSplitMode = &split
	require.Equal(t, "cached-split", p.renderDiff("main.go", "package old\n", "package main\n", 80))
}

// TestPermissions_DrawInDenyReasonModeRendersInputAndCursor verifies that
// Draw replaces the button row with the reason text box, disables
// button hit-testing, and hands the cursor to the reason input while
// the dialog is in deny-with-reason mode.
func TestPermissions_DrawInDenyReasonModeRendersInputAndCursor(t *testing.T) {
	t.Parallel()

	const w, h = 100, 30
	p := newTestPermissions(t)
	p.enterDenyReasonMode()

	scr := uv.NewScreenBuffer(w, h)
	cur := p.Draw(scr, image.Rect(0, 0, w, h))

	require.Nil(t, p.buttonHit, "the reason box replaces the button row, so there is nothing to hit-test")
	require.NotNil(t, cur, "the reason input should own the cursor while open")
}

// TestPermissions_CanScrollFalseWhenDiffFreeAndNothingToScroll verifies
// that a small, non-diff prompt with nothing to scroll omits the Scroll
// hint from the help line.
func TestPermissions_CanScrollFalseWhenDiffFreeAndNothingToScroll(t *testing.T) {
	t.Parallel()

	p := newTestPermissions(t) // bash tool: no diff view, empty viewport.
	require.False(t, p.canScroll())

	var keys []string
	for _, b := range p.ShortHelp() {
		keys = append(keys, b.Help().Key)
	}
	require.NotContains(t, keys, p.keyMap.Scroll.Help().Key)
}

// TestPermissions_CanScrollTrueForDiffView verifies that a diff view can
// always scroll and therefore always offers the Scroll hint, regardless
// of whether the content currently overflows the viewport.
func TestPermissions_CanScrollTrueForDiffView(t *testing.T) {
	t.Parallel()

	p := newWritePermissions("main.go", "package old\n", "package main\n")
	require.True(t, p.canScroll())

	var keys []string
	for _, b := range p.ShortHelp() {
		keys = append(keys, b.Help().Key)
	}
	require.Contains(t, keys, p.keyMap.Scroll.Help().Key)
}
