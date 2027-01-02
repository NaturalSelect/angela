package dialog

import (
	"context"
	"errors"
	"fmt"
	"image"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/pkg/browser"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

const RemoteID = "remote"

type remoteStage int

const (
	remoteStageForm remoteStage = iota
	remoteStageConfirm
	remoteStageWaiting
	remoteStageSharing
)

type remoteController interface {
	Start(context.Context, remote.Connection) (string, error)
	Stop()
}

type Remote struct {
	com         *common.Common
	controller  remoteController
	frame       *Frame
	help        help.Model
	spinner     spinner.Model
	modes       []remote.ConnectionMode
	mode        remote.ConnectionMode
	proxy       remote.Proxy
	proxyHost   textinput.Model
	proxyPort   textinput.Model
	stage       remoteStage
	current     RemoteChanged
	progress    remote.Progress
	startCancel context.CancelFunc
	cancelWait  int
	notice      string
	focused     int
	hover       image.Point
	targets     []image.Rectangle
}

type RemoteChanged struct {
	Link, QR string
	Mode     remote.ConnectionMode
	Err      error
}

func NewRemote(com *common.Common) *Remote {
	t := com.Styles
	newInput := func(placeholder string, limit int) textinput.Model {
		input := textinput.New()
		input.SetStyles(t.TextInput)
		input.SetVirtualCursor(false)
		input.Prompt = "> "
		input.Placeholder = placeholder
		input.CharLimit = limit
		return input
	}
	h := help.New()
	h.Styles = t.DialogHelpStyles()
	return &Remote{
		com: com, controller: com.Remote, help: h,
		modes: remote.Modes(), mode: remote.Local,
		proxyHost: newInput("Public WSS host", 260),
		proxyPort: newInput("Local port", 5),
		frame:     NewFrame(t, FrameSpec{Title: "Remote Control", MaxWidth: 64, HeightRatio: 1}),
		spinner:   spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(t.Dialog.OAuth.Spinner)),
	}
}

func (*Remote) ID() string { return RemoteID }

func (d *Remote) setStage(stage remoteStage) {
	d.stage, d.focused, d.notice = stage, 0, ""
	d.targets = nil
	d.proxyHost.Blur()
	d.proxyPort.Blur()
}

func (d *Remote) Apply(change RemoteChanged) RemoteChanged {
	if d.cancelWait > 0 {
		// NOTE: Start and Stop may finish in either order.
		d.cancelWait--
		if d.cancelWait > 0 {
			return RemoteChanged{Err: context.Canceled}
		}
		change = RemoteChanged{}
	}
	d.progress = remote.Progress{}
	d.startCancel = nil
	d.current = change
	if change.Link != "" {
		d.mode = change.Mode
		d.setStage(remoteStageSharing)
	} else {
		d.setStage(remoteStageForm)
	}
	if change.Err != nil {
		d.notice = change.Err.Error()
	}
	return change
}

func (d *Remote) ShowProgress(progress remote.Progress) {
	if d.stage == remoteStageWaiting && d.startCancel != nil {
		d.progress = progress
	}
}

func (d *Remote) prepareConnection() error {
	if d.mode != remote.ProxyMode {
		d.proxy = remote.Proxy{}
		return nil
	}
	port, err := strconv.ParseUint(strings.TrimSpace(d.proxyPort.Value()), 10, 16)
	if err != nil {
		return errors.New("invalid local port")
	}
	proxy := remote.Proxy{Host: strings.TrimSpace(d.proxyHost.Value()), Port: uint16(port)}
	if err := proxy.Validate(); err != nil {
		return err
	}
	d.proxy = proxy
	return nil
}

func (d *Remote) change(start bool) Action {
	connection := remote.Connection{Mode: d.mode, Proxy: d.proxy}
	if start && d.mode == remote.Funnel {
		connection.AuthKey = d.com.Config().Options.Remote.ResolvedTailscaleAuthKey()
	}
	d.setStage(remoteStageWaiting)
	d.progress = remote.Progress{}
	ctx := context.Background()
	if start {
		ctx, d.startCancel = context.WithCancel(ctx)
	} else {
		d.progress.Text = "Stopping sharing…"
	}
	controller, stop := d.controller, d.current.Link != ""
	return ActionCmd{Cmd: tea.Batch(
		d.spinner.Tick,
		func() tea.Msg {
			if stop {
				controller.Stop()
			}
			if !start {
				return RemoteChanged{}
			}
			link, err := controller.Start(ctx, connection)
			if errors.Is(err, context.Canceled) {
				return RemoteChanged{}
			}
			if err != nil {
				return RemoteChanged{Err: err}
			}
			code, err := qrcode.New(remote.BrowserLink(link), qrcode.Medium)
			if err != nil {
				controller.Stop()
				return RemoteChanged{Err: err}
			}
			return RemoteChanged{Link: link, QR: strings.TrimSuffix(code.ToSmallString(false), "\n"), Mode: connection.Mode}
		},
	)}
}

type remoteButton struct {
	label, shortcut string
	negative        bool
}

func (d *Remote) buttons() []remoteButton {
	if d.stage == remoteStageConfirm {
		if d.current.Link != "" {
			return []remoteButton{{"Replace links", "", true}, {"Cancel", "esc", false}}
		}
		return []remoteButton{{"Start sharing", "", false}, {"Cancel", "esc", false}}
	}
	return []remoteButton{
		{"Show QR & links", "q", false},
		{"Copy WS", "c", false},
		{"Copy web", "w", false},
		{"Replace", "r", true},
		{"Stop", "s", true},
	}
}

func (d *Remote) formFocusCount() int {
	count := len(d.modes) + 2
	if d.mode == remote.ProxyMode {
		count += 2
	}
	return count
}

func (d *Remote) formContinueIndex() int { return d.formFocusCount() - 2 }
func (d *Remote) formCancelIndex() int   { return d.formFocusCount() - 1 }

func (d *Remote) focusForm(index int) tea.Cmd {
	d.focused = index
	d.proxyHost.Blur()
	d.proxyPort.Blur()
	switch {
	case d.mode == remote.ProxyMode && index == len(d.modes):
		return d.proxyHost.Focus()
	case d.mode == remote.ProxyMode && index == len(d.modes)+1:
		return d.proxyPort.Focus()
	}
	return nil
}

func (d *Remote) activateForm(index int) Action {
	switch {
	case index < len(d.modes):
		d.focusForm(index)
		d.notice = ""
		d.mode = d.modes[index]
		return nil
	case index < d.formContinueIndex():
		return ActionCmd{Cmd: d.focusForm(index)}
	case index == d.formContinueIndex():
		if err := d.prepareConnection(); err != nil {
			d.notice = err.Error()
			return nil
		}
		d.setStage(remoteStageConfirm)
	case index == d.formCancelIndex():
		return ActionClose{}
	}
	return nil
}

func (d *Remote) handleForm(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.MouseMotionMsg:
		d.hover = image.Pt(msg.X, msg.Y)
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			for i, target := range d.targets {
				if image.Pt(msg.X, msg.Y).In(target) {
					d.focused = i
					return d.activateForm(i)
				}
			}
		}
	}
	if k, ok := msg.(tea.KeyPressMsg); ok {
		editing := d.focused >= len(d.modes) && d.focused < d.formContinueIndex()
		switch key := k.String(); {
		case key == "esc" || key == "alt+esc":
			return ActionClose{}
		case key == "tab" || key == "down" || key == "right" && !editing:
			return ActionCmd{Cmd: d.focusForm((d.focused + 1) % d.formFocusCount())}
		case key == "shift+tab" || key == "up" || key == "left" && !editing:
			return ActionCmd{Cmd: d.focusForm((d.focused + d.formFocusCount() - 1) % d.formFocusCount())}
		case key == "enter" || key == "space" || key == " ":
			if editing {
				return ActionCmd{Cmd: d.focusForm((d.focused + 1) % d.formFocusCount())}
			}
			return d.activateForm(d.focused)
		}
	}
	if d.mode == remote.ProxyMode && d.focused == len(d.modes) {
		var cmd tea.Cmd
		d.proxyHost, cmd = d.proxyHost.Update(msg)
		return ActionCmd{Cmd: cmd}
	}
	if d.mode == remote.ProxyMode && d.focused == len(d.modes)+1 {
		var cmd tea.Cmd
		d.proxyPort, cmd = d.proxyPort.Update(msg)
		return ActionCmd{Cmd: cmd}
	}
	return nil
}

func (d *Remote) activate(b remoteButton) Action {
	switch b.shortcut {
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
	case "r":
		d.setStage(remoteStageConfirm)
	case "":
		if d.stage == remoteStageConfirm {
			return d.change(true)
		}
	}
	return nil
}

func (d *Remote) cancel() Action {
	switch d.stage {
	case remoteStageWaiting:
		if d.startCancel != nil {
			d.startCancel()
			d.startCancel = nil
			d.progress = remote.Progress{}
			// NOTE: Esc may precede delivery of a successful Start.
			d.cancelWait = 2
			controller := d.controller
			return ActionCmd{Cmd: func() tea.Msg {
				controller.Stop()
				return RemoteChanged{}
			}}
		}
		return nil
	case remoteStageConfirm:
		if d.current.Link != "" {
			d.setStage(remoteStageSharing)
		} else {
			d.setStage(remoteStageForm)
		}
		return nil
	default:
		return ActionClose{}
	}
}

func openRemoteLoginURL(link string, open func(string) error) tea.Cmd {
	return func() tea.Msg {
		if err := open(link); err != nil {
			return util.NewErrorMsg(errors.New("failed to open browser; press c to copy the login URL"))
		}
		return nil
	}
}

func (d *Remote) HandleMsg(msg tea.Msg) Action {
	if d.stage == remoteStageWaiting {
		if tick, ok := msg.(spinner.TickMsg); ok {
			var cmd tea.Cmd
			d.spinner, cmd = d.spinner.Update(tick)
			return ActionCmd{Cmd: cmd}
		}
		k, ok := msg.(tea.KeyPressMsg)
		if !ok || d.startCancel == nil {
			return nil
		}
		if key.Matches(k, CloseKey) {
			return d.cancel()
		}
		if link := d.progress.URL; link != "" {
			switch k.String() {
			case "enter":
				return ActionCmd{Cmd: openRemoteLoginURL(link, browser.OpenURL)}
			case "c":
				return ActionCmd{Cmd: common.CopyToClipboard(link, "URL copied")}
			}
		}
		return nil
	}
	if d.stage == remoteStageForm {
		return d.handleForm(msg)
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
	switch d.stage {
	case remoteStageWaiting:
		if d.startCancel == nil {
			return nil
		}
		cancel := CloseKey
		cancel.SetHelp("esc", "cancel")
		if d.progress.URL == "" {
			return []key.Binding{cancel}
		}
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open url")),
			key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "copy url")),
			cancel,
		}
	default:
		return []key.Binding{
			key.NewBinding(key.WithKeys("tab", "left", "right"), key.WithHelp("←/→/tab", "select")),
			key.NewBinding(key.WithKeys("enter", "space"), key.WithHelp("enter", "confirm")), CloseKey,
		}
	}
}

func (d *Remote) FullHelp() [][]key.Binding { return [][]key.Binding{d.ShortHelp()} }

func (d *Remote) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	m := d.frame.Measure(area)
	t := d.com.Styles
	width := max(1, m.ContentWidth)
	status := "Off"
	if d.current.Link != "" {
		status = t.Header.Sharing.Render("Sharing")
	}
	d.frame.SetTitle("Remote Control", status)
	helpLine := d.frame.RenderHelp(&d.help, d, width)
	warning := t.Dialog.WarningText.Padding(0, 1).Width(width)

	if d.stage == remoteStageWaiting {
		text := d.progress.Text
		if text == "" {
			text = "Starting sharing…"
		}
		if d.cancelWait > 0 {
			text = "Cancelling…"
		}
		body := t.Dialog.SecondaryText.Width(width).Render(d.spinner.View() + " " + text)
		if d.progress.URL != "" {
			body += "\n" + ansi.Truncate(d.progress.URL, width, "…")
		}
		view := d.frame.Render(m, []string{body}, helpLine)
		return d.frame.Draw(scr, area, view, nil)
	}

	if d.stage == remoteStageForm {
		return d.drawForm(scr, area, m, width, helpLine, warning)
	}

	connection := d.connectionLabel()
	parts := []string{
		" " + common.Section(t, "Connection", max(1, width-2)),
		" " + ansi.Truncate(connection, max(1, width-2), "…"),
		"",
	}
	switch {
	case d.stage == remoteStageConfirm && d.current.Link != "":
		parts = append(parts, warning.Render("Replace both links? The old links and QR code will stop working and the current controller will disconnect."))
	case d.stage == remoteStageConfirm:
		parts = append(parts, warning.Render("Anyone with either link can run ! commands on the host outside the sandbox. They can change permissions, approve edits and commit with your Git signing settings. They can read chats, model thinking, tool targets and command history across sessions. Shared text may contain secrets."))
	case d.current.Link != "":
		parts = append(parts, t.Dialog.SecondaryText.Width(width).Render("Open the web link or scan the QR code to connect. Keep both links private."))
	}
	if d.notice != "" {
		parts = append(parts, warning.Render(d.notice))
	}
	parts = append(parts, "")
	buttons := d.buttonView(width)
	view := d.frame.Render(m, []string{strings.Join(parts, "\n"), buttons}, helpLine)
	d.positionTargets(view, buttons, area)
	return d.frame.Draw(scr, area, view, nil)
}

func (d *Remote) connectionLabel() string {
	switch d.mode {
	case remote.Funnel:
		return "Public internet via Tailscale Funnel"
	case remote.ProxyMode:
		return fmt.Sprintf("WSS via %s · local port %d", d.proxy.Host, d.proxy.Port)
	default:
		return "Local only · 127.0.0.1"
	}
}

func (d *Remote) drawForm(scr uv.Screen, area uv.Rectangle, m FrameMetrics, width int, helpLine string, warning lipgloss.Style) *tea.Cursor {
	t := d.com.Styles
	lines := []string{" " + common.Section(t, "Connection", max(1, width-2))}
	var relative []image.Rectangle
	for i, mode := range d.modes {
		status := "Use"
		if mode == d.mode {
			status = "Used"
		}
		line, target := toggleRow(t, 0, width, mode.String(), t.Dialog.SecondaryText, common.ButtonOpts{
			Text: status, Selected: i == d.focused, Hovered: i < len(d.targets) && d.hover.In(d.targets[i]),
		})
		lines = append(lines, line)
		relative = append(relative, target.Add(image.Pt(0, len(lines)-1)))
	}
	cursorOffset := -1
	if d.mode == remote.ProxyMode {
		setInputWidth(&d.proxyHost, max(1, d.frame.InputTextWidth(d.proxyHost, width)))
		setInputWidth(&d.proxyPort, max(1, d.frame.InputTextWidth(d.proxyPort, width)))
		lines = append(lines, t.Dialog.InputPrompt.Render(d.proxyHost.View()))
		relative = append(relative, image.Rect(0, len(lines)-1, width, len(lines)))
		if d.focused == len(d.modes) {
			cursorOffset = len(lines) - 1
		}
		lines = append(lines, t.Dialog.InputPrompt.Render(d.proxyPort.View()))
		relative = append(relative, image.Rect(0, len(lines)-1, width, len(lines)))
		if d.focused == len(d.modes)+1 {
			cursorOffset = len(lines) - 1
		}
	}
	lines = append(lines, "")
	continueLine := common.Button(t, common.ButtonOpts{Text: "Continue", Selected: d.focused == d.formContinueIndex()})
	lines = append(lines, continueLine)
	relative = append(relative, image.Rect(0, len(lines)-1, lipgloss.Width(continueLine), len(lines)))
	cancelLine := common.Button(t, common.ButtonOpts{Text: "Cancel", Selected: d.focused == d.formCancelIndex()})
	lines = append(lines, cancelLine)
	relative = append(relative, image.Rect(0, len(lines)-1, lipgloss.Width(cancelLine), len(lines)))
	if d.notice != "" {
		lines = append(lines, warning.Render(d.notice))
	}
	body := strings.Join(lines, "\n")
	view := d.frame.Render(m, []string{body}, helpLine)
	d.targets = relative
	d.positionTargets(view, body, area)
	var cur *tea.Cursor
	if cursorOffset >= 0 {
		if d.focused == len(d.modes) {
			cur = InputCursor(t, d.proxyHost.Cursor())
		} else {
			cur = InputCursor(t, d.proxyPort.Cursor())
		}
		cur.Y += cursorOffset
	}
	return d.frame.Draw(scr, area, view, cur)
}

func (d *Remote) positionTargets(view, block string, area uv.Rectangle) {
	if len(d.targets) == 0 {
		return
	}
	viewLines := strings.Split(ansi.Strip(view), "\n")
	blockLines := strings.Split(ansi.Strip(block), "\n")
	startY, startX := -1, -1
	for y := 0; y+len(blockLines) <= len(viewLines); y++ {
		if strings.Contains(viewLines[y], blockLines[0]) {
			startY = y
			prefix, _, _ := strings.Cut(viewLines[y], blockLines[0])
			startX = ansi.StringWidth(prefix)
			break
		}
	}
	if startY < 0 {
		d.targets = nil
		return
	}
	vw, vh := lipgloss.Size(view)
	center := common.CenterRect(area, min(vw, area.Dx()), min(vh, area.Dy()))
	for i := range d.targets {
		d.targets[i] = d.targets[i].Add(center.Min).Add(image.Pt(startX, startY))
	}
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
