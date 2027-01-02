package model

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/completions"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
)

type remoteInputMsg struct {
	delivery remote.Delivery
	msg      tea.Msg
}

var completionSelect = completions.DefaultKeyMap().Select

func (m *UI) acceptRemote(d remote.Delivery) bool {
	if m.control.generation != d.Generation || m.control.paused || m.com.Remote == nil || !m.com.Remote.Accepts(d) {
		return false
	}
	panel, safe := m.remotePanel()
	if !safe {
		return false
	}
	if d.Input.Kind == "history" {
		h := &m.control.history
		return m.historyAvailable() && h.sessionID == m.currentSessionID() && h.accepts(d.Input.Payload.HistoryCursor)
	}
	if panel.Loading {
		return false
	}
	if panel.ID == dialog.ViewerID {
		// NOTE: The viewer's copy shortcut writes to the host clipboard.
		k, ok := m.remoteInput(d.Input).(tea.KeyPressMsg)
		return ok && key.Matches(k, dialog.CloseKey) && matchesPanel(panel, d.Input.Payload)
	}
	if d.Input.Kind != "key" {
		// NOTE: Clicks cannot carry a binding for a button or choice.
		buttons := m.dialog.HasDialogs() || panel.ID == "question" && len(panel.Options) > 0
		return d.Input.Kind != "click" || !buttons
	}
	p := d.Input.Payload
	// NOTE: A parked question does not own the chat's keyboard.
	if panel.ID == "" || panel.ID == "question" && m.focus != uiFocusEditor {
		return p.RequestID == ""
	}
	switch panel.ID {
	case dialog.PermissionsID:
		// NOTE: Even a single letter can grant permission.
		return !strings.HasPrefix(p.RequestID, "completions:") && !strings.HasPrefix(p.RequestID, "panel:") && matchesPanel(panel, p)
	case "completions":
		k, ok := m.remoteInput(d.Input).(tea.KeyPressMsg)
		if ok && !isCommittedText(k) && key.Matches(k, completionSelect) {
			return panel.Selected >= 0 && matchesPanel(panel, p)
		}
		return p.RequestID == ""
	default:
		if p.RequestID != "" {
			return matchesPanel(panel, p)
		}
		k, ok := m.remoteInput(d.Input).(tea.KeyPressMsg)
		return !ok || isCommittedText(k) || !panelConfirmation(panel, k)
	}
}

func matchesPanel(panel remote.Panel, p remote.Controls) bool {
	if p.RequestID == "" || p.RequestID != panel.RequestID {
		return false
	}
	if panel.Selected < 0 {
		return p.OptionID == ""
	}
	if panel.Selected >= len(panel.Options) || p.OptionID == "" {
		return false
	}
	option := panel.Options[panel.Selected]
	return !option.Disabled && option.UnavailableReason == "" && option.ID == p.OptionID
}

func panelConfirmation(panel remote.Panel, k tea.KeyPressMsg) bool {
	stroke := k.String()
	if stroke == "enter" || stroke == "ctrl+y" {
		return true
	}
	space := stroke == "space" || stroke == " "
	yesNo := stroke == "y" || stroke == "Y" || stroke == "n" || stroke == "N"
	switch panel.ID {
	case dialog.UndoID:
		return space
	case dialog.StackVariantsID, dialog.AgentModelStackVariantsID:
		return space || stroke == "shift+up" || stroke == "shift+down"
	case dialog.QuitID:
		return space || yesNo || stroke == "ctrl+c"
	case dialog.SessionsID:
		return yesNo || stroke == "tab" || stroke == "ctrl+r" || stroke == "ctrl+x"
	case dialog.SubSessionsID:
		return stroke == "ctrl+x"
	case dialog.ModelsID, dialog.AgentModelModelsID:
		return stroke == "ctrl+e"
	case "question":
		switch stroke {
		case "esc", "alt+esc", "[", "]", "ctrl+left", "ctrl+right":
			return true
		}
		for _, field := range panel.Fields {
			if field.Focused {
				return false
			}
		}
		number := len(k.Text) == 1 && k.Text[0] >= '1' && k.Text[0] <= '9'
		return space || number || yesNo && len(panel.Options) == 2
	}
	return false
}

func remoteKeyName(code rune) string {
	if code == tea.KeyExtended {
		return "extended"
	}
	name := tea.Key{Code: code}.Keystroke()
	// NOTE: Tea gives keypad keys the same names as their regular counterparts.
	if code >= tea.KeyKpEnter && code <= tea.KeyKpBegin {
		return "kp" + name
	}
	return name
}

var remoteKeys = func() map[string]rune {
	keys := make(map[string]rune)
	for _, code := range []rune{tea.KeyTab, tea.KeyEnter, tea.KeyEsc, tea.KeyBackspace, tea.KeySpace, tea.KeyExtended} {
		keys[remoteKeyName(code)] = code
	}
	for code := tea.KeyUp; code <= tea.KeyIsoLevel5Shift; code++ {
		keys[remoteKeyName(code)] = code
	}
	return keys
}()

var remoteButtons = func() map[string]tea.MouseButton {
	buttons := make(map[string]tea.MouseButton)
	for b := tea.MouseLeft; b <= ansi.MouseButton11; b++ {
		buttons[b.String()] = b
	}
	return buttons
}()

func remoteModifiers(p remote.Controls) tea.KeyMod {
	var mods tea.KeyMod
	if p.Ctrl {
		mods |= tea.ModCtrl
	}
	if p.Alt {
		mods |= tea.ModAlt
	}
	if p.Shift {
		mods |= tea.ModShift
	}
	if p.Meta {
		mods |= tea.ModMeta
	}
	if p.Hyper {
		mods |= tea.ModHyper
	}
	if p.Super {
		mods |= tea.ModSuper
	}
	if p.CapsLock {
		mods |= tea.ModCapsLock
	}
	if p.NumLock {
		mods |= tea.ModNumLock
	}
	if p.ScrollLock {
		mods |= tea.ModScrollLock
	}
	return mods
}

func modifierControls(mod tea.KeyMod) remote.Controls {
	return remote.Controls{
		Ctrl: mod.Contains(tea.ModCtrl), Shift: mod.Contains(tea.ModShift), Alt: mod.Contains(tea.ModAlt),
		Meta: mod.Contains(tea.ModMeta), Hyper: mod.Contains(tea.ModHyper), Super: mod.Contains(tea.ModSuper),
		CapsLock: mod.Contains(tea.ModCapsLock), NumLock: mod.Contains(tea.ModNumLock), ScrollLock: mod.Contains(tea.ModScrollLock),
	}
}

func keyControls(k tea.Key) *remote.Controls {
	p := modifierControls(k.Mod)
	p.Key, p.BaseCode, p.ShiftedCode, p.Repeat = remoteKeyName(k.Code), k.BaseCode, k.ShiftedCode, k.IsRepeat
	return &p
}

func mouseControls(mouse tea.Mouse) *remote.Controls {
	p := modifierControls(mouse.Mod)
	p.X, p.Y = mouse.X, mouse.Y
	if mouse.Button != tea.MouseNone {
		p.Button = strings.TrimPrefix(mouse.Button.String(), "wheel")
	}
	return &p
}

// NOTE: Key bindings compare the entire text to names like "enter".
func isCommittedText(k tea.KeyPressMsg) bool {
	return k.Text != "" && (k.Code == tea.KeyExtended || utf8.RuneCountInString(k.Text) > 1)
}

func (m *UI) handleCommittedText(text string) tea.Cmd {
	msg := tea.PasteMsg{Content: text}
	if m.dialog.HasDialogs() {
		return m.handleDialogMsg(msg)
	}
	if m.focus != uiFocusEditor {
		return nil
	}
	if m.activeInline != nil {
		if editor, ok := m.activeInline.(dialog.PasteableEditor); ok {
			return editor.HandlePaste(msg)
		}
		return nil
	}
	return m.editDraft(msg, m.textarea.Value(), false)
}

func (m *UI) remotePasteKey(k tea.KeyPressMsg) bool {
	return key.Matches(k, m.keyMap.Editor.PasteImage, m.textarea.KeyMap.Paste) || k.String() == "shift+insert"
}

func (m *UI) remoteInput(in remote.Input) tea.Msg {
	p := in.Payload
	switch in.Kind {
	case "paste":
		return tea.PasteMsg{Content: p.Text}
	case "key", "key_release":
		code, named := remoteKeys[p.Key]
		if !named {
			r, n := utf8.DecodeRuneInString(p.Key)
			if n == 0 || n != len(p.Key) {
				return nil
			}
			code = r
		}
		k := tea.Key{Code: code, Mod: remoteModifiers(p), BaseCode: p.BaseCode, ShiftedCode: p.ShiftedCode, IsRepeat: p.Repeat}
		if in.Kind == "key_release" {
			k.Text = p.Text
			return tea.KeyReleaseMsg(k)
		}
		if p.Text != "" && m.remotePasteKey(tea.KeyPressMsg(k)) {
			return tea.PasteMsg{Content: p.Text}
		}
		k.Text = p.Text
		if k.Text == "" && !p.NoText && !p.Ctrl && !p.Alt && !p.Meta && !p.Hyper && !p.Super && unicode.IsPrint(code) {
			if p.Shift && k.ShiftedCode != 0 {
				k.Text = string(k.ShiftedCode)
			} else if p.Shift != p.CapsLock {
				k.Text = string(unicode.ToUpper(code))
			} else {
				k.Text = string(code)
			}
		}
		return tea.KeyPressMsg(k)
	}
	if p.X >= m.width || p.Y >= m.height {
		return nil
	}
	button := p.Button
	if in.Kind == "wheel" {
		button = "wheel" + button
	}
	mouse := tea.Mouse{X: p.X, Y: p.Y, Mod: remoteModifiers(p), Button: remoteButtons[button]}
	switch in.Kind {
	case "click":
		return tea.MouseClickMsg(mouse)
	case "release":
		return tea.MouseReleaseMsg(mouse)
	case "motion":
		return tea.MouseMotionMsg(mouse)
	case "wheel":
		return tea.MouseWheelMsg(mouse)
	}
	return nil
}
