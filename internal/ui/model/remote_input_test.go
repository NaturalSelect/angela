package model

import (
	"bytes"
	"image"
	"image/png"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/editorcontext"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/completions"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
)

func (r *testControl) nativeInput(in remote.Input) tea.Msg {
	r.t.Helper()
	msg := r.filter.Filter(r.m, r.queue(in))
	require.IsType(r.t, remoteInputMsg{}, msg, "input: %+v", in)
	return msg.(remoteInputMsg).msg
}

func TestRemoteKeyBindings(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	strokes := map[string]string{}
	for _, km := range []any{DefaultKeyMap(), completions.DefaultKeyMap(), textarea.DefaultKeyMap(), textinput.DefaultKeyMap()} {
		for name, binding := range bindingsIn(reflect.ValueOf(km), "") {
			for _, stroke := range binding.Keys() {
				strokes[stroke] = name
			}
		}
	}
	require.Contains(t, strokes, "super+v")
	for i, stroke := range slices.Sorted(maps.Keys(strokes)) {
		// NOTE: Stay below the per-connection burst without timer sleeps.
		if i%50 == 0 {
			r.attach()
		}
		p := remote.Controls{Key: stroke}
		for len(p.Key) > 1 && strings.Contains(p.Key, "+") {
			var mod string
			mod, p.Key, _ = strings.Cut(p.Key, "+")
			switch mod {
			case "ctrl":
				p.Ctrl = true
			case "shift":
				p.Shift = true
			case "alt":
				p.Alt = true
			case "super":
				p.Super = true
			case "hyper":
				p.Hyper = true
			case "meta":
				p.Meta = true
			default:
				t.Fatalf("%s: unsupported modifier in %q", strokes[stroke], stroke)
			}
		}
		got := r.nativeInput(remote.Input{Kind: "key", Payload: p}).(tea.KeyPressMsg)
		want := stroke
		if stroke == " " {
			want = tea.KeyPressMsg{Code: ' ', Text: " "}.String()
		}
		require.Equal(t, want, got.String(), "%s binding %q", strokes[stroke], stroke)
	}
}

func TestRemoteSpecialKeys(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	codes := []rune{tea.KeyTab, tea.KeyEsc, tea.KeyEnter, tea.KeyBackspace}
	for code := tea.KeyUp; code <= tea.KeyIsoLevel5Shift; code++ {
		codes = append(codes, code)
	}
	for i, code := range codes {
		if i%50 == 0 {
			r.attach()
		}
		local := tea.KeyPressMsg{Code: code}
		kind, p := remoteEventKind(local)
		require.NotEmpty(t, p.Key)
		got := r.nativeInput(remote.Input{Kind: kind, Payload: *p})
		require.Equal(t, local, got, "key %q", p.Key)
	}
}

func TestRemoteKeyboardParity(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	for _, tc := range []struct {
		wire  remote.Controls
		local tea.KeyPressMsg
	}{
		{remote.Controls{Key: "a", Shift: true}, tea.KeyPressMsg{Code: 'a', Mod: tea.ModShift, Text: "A"}},
		{remote.Controls{Key: "a", NoText: true}, tea.KeyPressMsg{Code: 'a'}},
		{remote.Controls{Key: "a", CapsLock: true}, tea.KeyPressMsg{Code: 'a', Mod: tea.ModCapsLock, Text: "A"}},
		{remote.Controls{Key: "1", Shift: true, ShiftedCode: '!'}, tea.KeyPressMsg{Code: '1', ShiftedCode: '!', Mod: tea.ModShift, Text: "!"}},
		{remote.Controls{Key: "2", Shift: true, Text: "@"}, tea.KeyPressMsg{Code: '2', Mod: tea.ModShift, Text: "@"}},
		{remote.Controls{Key: "q", Ctrl: true, Alt: true, Text: "@"}, tea.KeyPressMsg{Code: 'q', Mod: tea.ModCtrl | tea.ModAlt, Text: "@"}},
		{remote.Controls{Key: "ф", BaseCode: 'a', Ctrl: true}, tea.KeyPressMsg{Code: 'ф', BaseCode: 'a', Mod: tea.ModCtrl}},
		{remote.Controls{Key: "extended", Text: "e\u0301中文"}, tea.KeyPressMsg{Code: tea.KeyExtended, Text: "e\u0301中文"}},
		{remote.Controls{Key: "kp7", NumLock: true, Text: "7"}, tea.KeyPressMsg{Code: tea.KeyKp7, Mod: tea.ModNumLock, Text: "7"}},
		{remote.Controls{Key: "f63", Super: true, Meta: true, Hyper: true, ScrollLock: true, Repeat: true}, tea.KeyPressMsg{Code: tea.KeyF63, Mod: tea.ModSuper | tea.ModMeta | tea.ModHyper | tea.ModScrollLock, IsRepeat: true}},
	} {
		got := r.nativeInput(remote.Input{Kind: "key", Payload: tc.wire})
		require.Equal(t, r.filter.Filter(m, tc.local), got)
	}
	up := remote.Input{Kind: "key_release", Payload: remote.Controls{Key: "v", Super: true}}
	require.Equal(t, tea.KeyReleaseMsg{Code: 'v', Mod: tea.ModSuper}, r.nativeInput(up))
}

func TestRemoteMouseParity(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	filter, now := newTestFilter(t)
	r.filter = filter
	check := func(kind, button string, local tea.Msg) {
		t.Helper()
		*now = now.Add(inputFilterInterval)
		p := remote.Controls{X: 4, Y: 3, Shift: true, Meta: true, Button: button}
		want := filter.Filter(m, local)
		got := r.nativeInput(remote.Input{Kind: kind, Payload: p})
		require.Equal(t, want, got)
		outKind, out := remoteEventKind(got)
		require.Equal(t, kind, outKind)
		require.Equal(t, &p, out)
	}
	mouse := tea.Mouse{X: 4, Y: 3, Mod: tea.ModShift | tea.ModMeta}
	for b := tea.MouseNone; b <= ansi.MouseButton11; b++ {
		mouse.Button = b
		if b >= tea.MouseWheelUp && b <= tea.MouseWheelRight {
			check("wheel", strings.TrimPrefix(b.String(), "wheel"), tea.MouseWheelMsg(mouse))
			continue
		}
		name := ""
		if b != tea.MouseNone {
			name = b.String()
			check("click", name, tea.MouseClickMsg(mouse))
		}
		check("motion", name, tea.MouseMotionMsg(mouse))
		check("release", name, tea.MouseReleaseMsg(mouse))
	}
}

func TestRemoteEditorParity(t *testing.T) {
	t.Parallel()
	local, _ := remoteUI(t)
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	for _, tc := range []struct {
		in    remote.Input
		local tea.Msg
	}{
		{remote.Input{Kind: "key", Payload: remote.Controls{Key: "extended", Text: "输入法"}}, tea.KeyPressMsg{Code: tea.KeyExtended, Text: "输入法"}},
		{remote.Input{Kind: "key", Payload: remote.Controls{Key: "/", Shift: true, Text: "?"}}, tea.KeyPressMsg{Code: '/', Mod: tea.ModShift, Text: "?"}},
		{remote.Input{Kind: "key", Payload: remote.Controls{Key: "left"}}, tea.KeyPressMsg{Code: tea.KeyLeft}},
		{remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter", Shift: true}}, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}},
		{remote.Input{Kind: "paste", Payload: remote.Controls{Text: "one\r\ntwo"}}, tea.PasteMsg{Content: "one\r\ntwo"}},
	} {
		local.Update(tc.local)
		r.apply(tc.in)
		delta := r.receive(tc.in.Kind)
		require.Equal(t, &remote.Editor{Draft: local.textarea.Value(), Line: local.textarea.Line(), Column: local.textarea.Column()}, delta.Editor)
	}
	require.Equal(t, "输入法\none\ntwo?", m.textarea.Value())
}

func remoteBashRequest() permission.PermissionRequest {
	return permission.PermissionRequest{
		ID: "review", ToolName: "Bash", Action: "execute", Path: "/work",
		Params: tools.BashPermissionsParams{Command: "pwd"},
	}
}

func TestRemotePermissionRejectsUnboundKeys(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	enter := remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}}
	queued := r.filter.Filter(m, r.queue(enter))
	require.NotNil(t, queued)

	// NOTE: Simulate delivery after the grace period expires.
	req := remoteBashRequest()
	m.dialog.OpenDialog(dialog.NewPermissions(m.com, ws, req))
	m.Update(queued)
	require.True(t, m.dialog.ContainsDialog(dialog.PermissionsID))
	for _, p := range []remote.Controls{
		{Key: "enter"},
		{Key: "kpenter"},
		{Key: "y", Ctrl: true},
		{Key: "a"},
		{Key: "s", Ctrl: true},
		{Key: "enter", RequestID: req.ID},
		{Key: "enter", RequestID: "previous", OptionID: "allow"},
	} {
		require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: p})), "%+v", p)
	}
	click := remote.Input{Kind: "click", Payload: remote.Controls{Button: "left"}}
	require.Nil(t, r.filter.Filter(m, r.queue(click)))
	require.NotNil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key_release", Payload: enter.Payload})))
	ws.EXPECT().PermissionGrant(req).Return(true)
	r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "y", Ctrl: true, RequestID: req.ID, OptionID: "allow"}})
	require.Equal(t, "y", r.receive("key").Input.Key)
	require.False(t, m.dialog.HasDialogs())
}

func TestRemotePermissionSelectionGuard(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	r := startControl(t, m)
	req := remoteBashRequest()
	m.openPermissionsDialog(req)
	panel := r.attach().Panel
	require.Equal(t, "allow", panel.Options[panel.Selected].ID)
	move := remote.Input{Kind: "key", Payload: remote.Controls{Key: "right", RequestID: req.ID, OptionID: "allow"}}
	r.apply(move)
	require.Nil(t, r.receive("key").Panel)
	deny := remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter", RequestID: req.ID, OptionID: "deny"}}
	require.Nil(t, r.filter.Filter(m, r.queue(deny)))

	m.dialog.CloseFrontDialog()
	m.dialog.OpenDialog(dialog.NewPermissions(m.com, ws, req))
	for _, option := range panel.Options {
		if option.ID == "deny" {
			break
		}
		move.Payload.OptionID = option.ID
		r.apply(move)
		r.receive("key")
	}
	require.Nil(t, r.filter.Filter(m, r.queue(move)))
	stale := r.filter.Filter(m, r.queue(deny))
	require.NotNil(t, stale)
	m.dialog.CloseFrontDialog()
	req.ID = "next"
	m.dialog.OpenDialog(dialog.NewPermissions(m.com, ws, req))
	m.Update(stale)
	require.True(t, m.dialog.HasDialogs())
	require.Nil(t, r.filter.Filter(m, r.queue(deny)))
	ws.EXPECT().PermissionGrant(req).Return(true)
	r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter", RequestID: req.ID, OptionID: "allow"}})
	require.Empty(t, r.receive("key").Panel.ID)
}

func TestRemoteEditorShellMode(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.promptHistory.messages = []editorText{{text: "pwd", shell: true}}
	m.historyReset()
	r := startControl(t, m)
	require.False(t, r.attach().Editor.ShellMode)
	require.True(t, r.key("!").Editor.ShellMode)
	require.False(t, r.key("backspace").Editor.ShellMode)
	recalled := r.key("up").Editor
	require.Equal(t, "pwd", recalled.Draft)
	require.True(t, recalled.ShellMode)
	require.Equal(t, recalled, r.attach().Editor)
	require.False(t, r.key("esc").Editor.ShellMode)
}

func TestCommittedTextStaysLiteral(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"local", "remote"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			m, ws := remoteUI(t)
			attachment := message.Attachment{FileName: "note.txt"}
			m.attachments.SetList([]message.Attachment{attachment})
			r := startControl(t, m)
			r.attach()
			var draft string
			for _, k := range []tea.KeyPressMsg{
				{Code: tea.KeyExtended, Text: "!"},
				{Code: tea.KeyExtended, Text: "  !pwd"},
				{Code: 'e', Text: "enter"},
				{Code: tea.KeyExtended, Text: "ctrl+c"},
				{Code: tea.KeyExtended, Text: "ctrl+v"},
				{Code: tea.KeyExtended, Text: strings.Repeat("a", pasteColsThreshold+1)},
			} {
				if source == "local" {
					m.Update(k)
				} else {
					r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: remoteKeyName(k.Code), Text: k.Text}})
				}
				draft += k.Text
				event := r.receive("key")
				require.Equal(t, &remote.Controls{Key: remoteKeyName(k.Code)}, event.Input)
				require.NotNil(t, event.Editor)
				require.Equal(t, draft, event.Editor.Draft)
				require.False(t, event.Editor.ShellMode)
				require.Equal(t, editorText{text: draft}, m.promptHistory.draft)
				require.Equal(t, []message.Attachment{attachment}, m.attachments.List())
				require.Empty(t, m.pendingSessionInputs)
				require.False(t, m.dialog.HasDialogs())
			}
			ws.EXPECT().AgentReadyErr().Return(nil)
			m.vscode = editorcontext.Snapshot{Connected: true, ActiveFile: "local.go"}
			r.key("enter")
			want := message.QueuedPrompt{Prompt: strings.TrimSpace(draft), Attachments: []message.Attachment{attachment}}
			require.Equal(t, []sessionInput{{prompt: want}}, m.pendingSessionInputs)
		})
	}
}

func TestRemoteCommittedTextIsNotAKeyBinding(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	r.key("!")
	draft := r.key("a").Editor.Draft
	m.Update(tea.KeyPressMsg{Code: tea.KeyExtended, Text: "enter"})
	draft += "enter"
	require.Empty(t, m.pendingSessionInputs)
	require.Equal(t, draft, r.receive("key").Editor.Draft)
	for _, p := range []remote.Controls{
		{Key: "extended", Text: "enter"},
		{Key: "extended", Text: "ctrl+v"},
		{Key: "extended", Text: "ctrl+c"},
		{Key: "e", Text: "enter"},
		{Key: "extended", Text: strings.Repeat("x", pasteColsThreshold+1)},
	} {
		r.apply(remote.Input{Kind: "key", Payload: p})
		draft += p.Text
		event := r.receive("key")
		require.Empty(t, event.Input.Text)
		require.NotNil(t, event.Editor)
		require.Equal(t, draft, event.Editor.Draft)
		require.True(t, event.Editor.ShellMode)
		require.Empty(t, m.pendingSessionInputs)
		require.False(t, m.dialog.HasDialogs())
	}
	r.key("enter")
	require.Equal(t, []sessionInput{{command: draft}}, m.pendingSessionInputs)
}

func TestRemoteCommittedTextInPanel(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	r.key("/")
	commit := remote.Input{Kind: "key", Payload: remote.Controls{Key: "extended", Text: "enter"}}
	r.apply(commit)
	require.Equal(t, "enter", r.receive("key").Panel.Input)
	r.key("esc")
	m.Update(pubsub.Event[question.Request]{Payload: question.Request{ID: "b1", Questions: []question.Question{{ID: "q", Type: question.TypeFreeText, Text: "Ready?"}}}})
	require.Equal(t, "Ready?", r.receive("application").Panel.Text)
	r.apply(commit)
	require.Equal(t, "enter", r.receive("key").Panel.Input)
	require.Empty(t, m.textarea.Value())
}

func TestRemotePasteUsesClientClipboard(t *testing.T) {
	pinTTLs(t)
	m, _ := remoteUI(t)
	m.agentActive.CatwalkCfg.SupportsImages = true
	r := startControl(t, m)
	require.True(t, r.attach().Screen.SupportsImages)
	for _, p := range []remote.Controls{
		{Key: "v", Ctrl: true},
		{Key: "v", Super: true},
		{Key: "insert", Shift: true},
		{Key: "м", BaseCode: 'v', Ctrl: true},
	} {
		require.Nil(t, r.apply(remote.Input{Kind: "key", Payload: p}), "must not schedule a host clipboard read")
		require.Empty(t, r.receive("key").Input.Text)
	}
	require.Empty(t, m.textarea.Value())
	for _, in := range []remote.Input{
		{Kind: "paste", Payload: remote.Controls{Text: "  "}},
		{Kind: "key", Payload: remote.Controls{Key: "v", Ctrl: true, Text: "abc"}},
		{Kind: "key", Payload: remote.Controls{Key: "v", Super: true, Text: "def"}},
		{Kind: "key", Payload: remote.Controls{Key: "insert", Shift: true, Text: "ghi"}},
	} {
		r.apply(in)
		require.Nil(t, r.receive("paste").Input)
	}
	require.Equal(t, "  abcdefghi", m.textarea.Value())
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	imagePaste := remote.Input{Kind: "paste", Payload: remote.Controls{PNG: buf.Bytes()}}
	r.apply(imagePaste)
	added := r.receive("paste")
	require.Nil(t, added.Input)
	require.Equal(t, []string{"paste_1.png"}, added.Editor.Attachments)
	require.Equal(t, 1, added.Editor.AttachmentCount)
	require.Equal(t, added.Editor, r.attach().Editor)
	require.Equal(t, []message.Attachment{{FileName: "paste_1.png", FilePath: "paste_1.png", MimeType: "image/png", Content: buf.Bytes()}}, m.attachments.List())
	m.agentActive.CatwalkCfg.SupportsImages = false
	r.apply(imagePaste)
	rejected := r.receive("paste")
	require.False(t, rejected.Screen.SupportsImages)
	require.Nil(t, rejected.Editor)
	require.Len(t, m.attachments.List(), 1)
	m.agentActive.CatwalkCfg.SupportsImages = true
	m.setEditorText(editorText{text: "pwd", shell: true})
	r.apply(imagePaste)
	require.True(t, r.receive("paste").Editor.ShellMode)
	require.Len(t, m.attachments.List(), 1, "a late PNG cannot attach to a shell draft")
}

func TestRemoteLargePaste(t *testing.T) {
	pinTTLs(t)
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	text := strings.Repeat("x", int(common.MaxAttachmentSize))
	cmd := r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: text}})
	require.Nil(t, r.receive("paste").Input)
	require.NotNil(t, cmd)
	attachment := cmd().(message.Attachment)
	require.Equal(t, m.handlePasteMsg(tea.PasteMsg{Content: text})(), attachment)
	m.Update(attachment)
	require.Equal(t, []string{"paste_1.txt"}, r.receive("result").Editor.Attachments)
	m.Update(message.Attachment{FileName: `C:\local\note.txt`, Content: []byte("not shared")})
	draft := r.receive("result").Editor
	require.Equal(t, []string{"paste_1.txt", "note.txt"}, draft.Attachments)
	require.Equal(t, 2, draft.AttachmentCount)
	m.attachments.Reset()
	cleared := r.key("a").Editor
	require.Empty(t, cleared.Attachments)
	require.Zero(t, cleared.AttachmentCount)
}
