package dialog

import (
	"fmt"
	"image"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
)

const RemoteID = "remote"

type remoteStage int

const (
	remoteMenu remoteStage = iota
	remoteProxy
	remoteConfirm
	remotePending
)

type Remote struct {
	com     *common.Common
	frame   *Frame
	help    help.Model
	proxy   remote.Proxy
	address textinput.Model
	stage   remoteStage
	current RemoteChanged
	notice  string
	focused int
	hover   image.Point
	targets []image.Rectangle
}

type RemoteChanged struct {
	Link, QR string
	Err      error
}

func NewRemote(com *common.Common) *Remote {
	t := com.Styles
	input := textinput.New()
	input.SetStyles(t.TextInput)
	input.SetVirtualCursor(false)
	input.Prompt = "> "
	input.Placeholder = "Public host and local port"
	input.CharLimit = 260
	h := help.New()
	h.Styles = t.DialogHelpStyles()
	return &Remote{
		com: com, address: input, help: h,
		frame: NewFrame(t, FrameSpec{Title: "Remote Control", MaxWidth: 64, HeightRatio: 1}),
	}
}

func (*Remote) ID() string { return RemoteID }

func (d *Remote) setStage(stage remoteStage) {
	d.stage, d.focused, d.notice = stage, 0, ""
	d.targets = nil
	d.address.Blur()
}

func (d *Remote) Apply(change RemoteChanged) {
	d.setStage(remoteMenu)
	d.current = change
	if change.Err != nil {
		d.notice = change.Err.Error()
	}
}

func (d *Remote) change(start bool) Action {
	d.setStage(remotePending)
	controller, proxy, stop := d.com.Remote, d.proxy, d.current.Link != ""
	return ActionCmd{Cmd: func() tea.Msg {
		if stop {
			controller.Stop()
		}
		if !start {
			return RemoteChanged{}
		}
		link, err := controller.Start(proxy)
		if err != nil {
			return RemoteChanged{Err: err}
		}
		code, err := qrcode.New(remote.BrowserLink(link), qrcode.Medium)
		if err != nil {
			controller.Stop()
			return RemoteChanged{Err: err}
		}
		return RemoteChanged{Link: link, QR: strings.TrimSuffix(code.ToSmallString(false), "\n")}
	}}
}

func (d *Remote) editProxy(msg tea.Msg) Action {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc", "alt+esc":
			d.setStage(remoteMenu)
			return nil
		case "enter":
			parts := strings.Fields(d.address.Value())
			if len(parts) == 0 {
				d.proxy = remote.Proxy{}
			} else {
				port, err := strconv.ParseUint(parts[len(parts)-1], 10, 16)
				if len(parts) != 2 || err != nil || port == 0 || !remotePlainLine(parts[0]) {
					d.notice = "Enter a host, a space and a local port."
					return nil
				}
				d.proxy = remote.Proxy{Host: parts[0], Port: uint16(port)}
			}
			d.setStage(remoteMenu)
			return nil
		}
	}
	var cmd tea.Cmd
	d.address, cmd = d.address.Update(msg)
	return ActionCmd{Cmd: cmd}
}

type remoteButton struct {
	label, shortcut string
	negative        bool
}

func (d *Remote) buttons() []remoteButton {
	if d.stage == remoteConfirm {
		if d.current.Link != "" {
			return []remoteButton{{"Replace links", "", true}, {"Cancel", "esc", false}}
		}
		return []remoteButton{{"Start sharing", "", false}, {"Cancel", "esc", false}}
	}
	if d.current.Link != "" {
		return []remoteButton{
			{"Show QR & links", "q", false},
			{"Copy WS", "c", false},
			{"Copy web", "w", false},
			{"Replace", "r", true},
			{"Stop", "s", true},
		}
	}
	return []remoteButton{{"Continue", "", false}, {"Proxy", "p", false}, {"Cancel", "esc", false}}
}

func (d *Remote) activate(b remoteButton) Action {
	switch b.shortcut {
	case "p":
		d.setStage(remoteProxy)
		d.address.Reset()
		if d.proxy.Host != "" {
			d.address.SetValue(fmt.Sprintf("%s %d", d.proxy.Host, d.proxy.Port))
		}
		return ActionCmd{Cmd: d.address.Focus()}
	case "q":
		return d.current
	case "c":
		return ActionCmd{Cmd: common.CopyToClipboard(d.current.Link, "WebSocket link copied")}
	case "w":
		return ActionCmd{Cmd: common.CopyToClipboard(remote.BrowserLink(d.current.Link), "Browser link copied")}
	case "s":
		return d.change(false)
	case "esc":
		return d.cancel()
	case "r", "":
		if d.stage == remoteConfirm {
			return d.change(true)
		}
		d.setStage(remoteConfirm)
	}
	return nil
}

func (d *Remote) cancel() Action {
	confirming := d.stage == remoteConfirm
	d.setStage(remoteMenu)
	if confirming {
		return nil
	}
	return ActionClose{}
}

func (d *Remote) HandleMsg(msg tea.Msg) Action {
	switch d.stage {
	case remotePending:
		return nil
	case remoteProxy:
		return d.editProxy(msg)
	}
	buttons := d.buttons()
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch k := msg.String(); k {
		case "esc", "alt+esc":
			return d.cancel()
		case "tab", "right", "down":
			d.focused = (d.focused + 1) % len(buttons)
		case "shift+tab", "left", "up":
			d.focused = (d.focused + len(buttons) - 1) % len(buttons)
		case "enter", "space":
			return d.activate(buttons[d.focused])
		default:
			for _, b := range buttons {
				if b.shortcut != "" && b.shortcut == k {
					return d.activate(b)
				}
			}
		}
	case tea.MouseMotionMsg:
		d.hover = image.Pt(msg.X, msg.Y)
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			for i, target := range d.targets {
				if image.Pt(msg.X, msg.Y).In(target) {
					d.focused = i
					return d.activate(buttons[i])
				}
			}
		}
	}
	return nil
}

func (d *Remote) ShortHelp() []key.Binding {
	if d.stage == remoteProxy {
		return []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")), CloseKey}
	}
	return []key.Binding{
		key.NewBinding(key.WithKeys("tab", "left", "right"), key.WithHelp("←/→/tab", "select")),
		key.NewBinding(key.WithKeys("enter", "space"), key.WithHelp("enter", "confirm")), CloseKey,
	}
}

func (d *Remote) FullHelp() [][]key.Binding { return [][]key.Binding{d.ShortHelp()} }

func (d *Remote) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	m := d.frame.Measure(area)
	t := d.com.Styles
	width := max(1, m.ContentWidth)
	helpLine := d.frame.RenderHelp(&d.help, d, width)
	if d.stage == remotePending {
		return d.frame.Draw(scr, area, d.frame.Render(m, []string{" Updating sharing…"}, ""), nil)
	}
	warning := t.Dialog.WarningText.Padding(0, 1).Width(width)
	if d.stage == remoteProxy {
		d.frame.SetTitle("Trusted WSS proxy", "")
		setInputWidth(&d.address, max(1, d.frame.InputTextWidth(d.address, width)))
		parts := []string{
			t.Dialog.InputPrompt.Render(d.address.View()),
			t.Dialog.SecondaryText.Width(width).Render("Enter a public host and a local port separated by a space. Leave blank for local connections only."),
		}
		if d.notice != "" {
			parts = append(parts, warning.Render(d.notice))
		}
		view := d.frame.Render(m, parts, helpLine)
		return d.frame.Draw(scr, area, view, InputCursor(t, d.address.Cursor()))
	}

	connection := "Local only · 127.0.0.1"
	if d.proxy.Host != "" {
		connection = fmt.Sprintf("WSS via %s · local port %d", d.proxy.Host, d.proxy.Port)
	}
	status := "Off"
	if d.current.Link != "" {
		status = t.Header.Sharing.Render("Sharing")
	}
	d.frame.SetTitle("Remote Control", status)
	parts := []string{
		" " + common.Section(t, "Connection", max(1, width-2)),
		" " + ansi.Truncate(connection, max(1, width-2), "…"),
		"",
	}
	switch {
	case d.stage == remoteConfirm && d.current.Link != "":
		parts = append(parts, warning.Render("Replace both links? The old links and QR code will stop working and the current controller will disconnect."))
	case d.stage == remoteConfirm:
		parts = append(parts, warning.Render("Anyone with either link can read chats, run commands, approve edits and change permissions across sessions."))
	case d.current.Link != "":
		parts = append(parts, t.Dialog.SecondaryText.Width(width).Render("Open the web link or scan the QR code to connect. Keep both links private."))
	default:
		parts = append(parts, t.Dialog.SecondaryText.Width(width).Render("Share this Angela process across all sessions. The QR code and both links will appear in this chat."))
	}
	if d.notice != "" {
		parts = append(parts, warning.Render(d.notice))
	}
	parts = append(parts, "")
	buttons := d.buttonView(width)
	view := d.frame.Render(m, []string{strings.Join(parts, "\n"), buttons}, helpLine)
	vw, vh := lipgloss.Size(view)
	center := common.CenterRect(area, min(vw, area.Dx()), min(vh, area.Dy()))
	origin := center.Min.Add(image.Pt(
		t.Dialog.View.GetBorderLeftSize(),
		vh-t.Dialog.View.GetBorderBottomSize()-lipgloss.Height(helpLine)-lipgloss.Height(buttons),
	))
	for i := range d.targets {
		d.targets[i] = d.targets[i].Add(origin)
	}
	return d.frame.Draw(scr, area, view, nil)
}

func (d *Remote) buttonView(width int) string {
	var rows []string
	var row string
	previous := d.targets
	d.targets = d.targets[:0]
	for i, b := range d.buttons() {
		underline := -1
		if len(b.shortcut) == 1 {
			underline = strings.Index(strings.ToLower(b.label), b.shortcut)
		}
		label := common.Button(d.com.Styles, common.ButtonOpts{
			Text: ansi.Truncate(b.label, max(1, width-2), "…"), UnderlineIndex: underline,
			Selected: d.focused == i, Negative: b.negative, Padding: 1,
			Hovered: i < len(previous) && d.hover.In(previous[i]),
		})
		w := lipgloss.Width(label)
		if row != "" && lipgloss.Width(row)+1+w > width {
			rows = append(rows, row)
			row = ""
		}
		if row != "" {
			row += " "
		}
		x := lipgloss.Width(row)
		d.targets = append(d.targets, image.Rect(x, len(rows), x+w, len(rows)+1))
		row += label
	}
	return strings.Join(append(rows, row), "\n")
}
