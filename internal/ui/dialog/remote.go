package dialog

import (
	"fmt"
	"strconv"
	"strings"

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

type Remote struct {
	com                                 *common.Common
	proxy                               remote.Proxy
	address                             textinput.Model
	editing, pending, showQR, resetting bool
	link, qr, notice                    string
}

type RemoteChanged struct {
	link, qr string
	err      error
}

func NewRemote(com *common.Common) *Remote {
	input := textinput.New()
	input.Prompt = ""
	input.Placeholder = "Public host and local port"
	input.CharLimit = 260
	return &Remote{com: com, address: input}
}

func (*Remote) ID() string { return RemoteID }

func (d *Remote) Apply(change RemoteChanged) bool {
	d.pending, d.showQR, d.resetting = false, false, false
	d.link, d.qr, d.notice = change.link, change.qr, ""
	if change.err != nil {
		d.notice = change.err.Error()
	}
	return d.link != ""
}

func (d *Remote) change(start bool) Action {
	d.pending = true
	controller, proxy, stop := d.com.Remote, d.proxy, d.link != ""
	return ActionCmd{Cmd: func() tea.Msg {
		if stop {
			controller.Stop()
		}
		if !start {
			return RemoteChanged{}
		}
		link, err := controller.Start(proxy)
		result := RemoteChanged{link: link, err: err}
		if err == nil && proxy.Host != "" {
			if code, err := qrcode.New(link, qrcode.Medium); err == nil {
				result.qr = strings.TrimSuffix(code.ToSmallString(false), "\n")
			}
		}
		return result
	}}
}

func (d *Remote) HandleMsg(msg tea.Msg) Action {
	if d.pending {
		return nil
	}
	key, pressed := msg.(tea.KeyPressMsg)
	if d.editing {
		switch key.String() {
		case "esc":
			d.editing = false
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
			d.editing = false
		default:
			var cmd tea.Cmd
			d.address, cmd = d.address.Update(msg)
			return ActionCmd{Cmd: cmd}
		}
		d.notice = ""
		d.address.Blur()
		return nil
	}
	if !pressed {
		return nil
	}
	k := key.String()
	if d.resetting {
		d.resetting = false
		if k == "enter" {
			return d.change(true)
		}
		return nil
	}
	if k == "esc" {
		d.showQR = false
		return ActionClose{}
	}
	if d.link == "" {
		switch k {
		case "enter":
			return d.change(true)
		case "p":
			d.editing = true
			d.address.Reset()
			if d.proxy.Host != "" {
				d.address.SetValue(fmt.Sprintf("%s %d", d.proxy.Host, d.proxy.Port))
			}
			return ActionCmd{Cmd: d.address.Focus()}
		}
		return nil
	}
	switch k {
	case "enter", "c":
		return ActionCmd{Cmd: common.CopyToClipboard(d.link, "Remote link copied")}
	case "q":
		d.showQR = d.qr != "" && !d.showQR
	case "r":
		d.resetting, d.showQR = true, false
	case "s":
		return d.change(false)
	}
	return nil
}

func (d *Remote) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := d.com.Styles
	frame := NewFrame(t, FrameSpec{Title: "Remote Control", MaxWidth: 84, HeightRatio: 1, Gap: 1})
	m := frame.Measure(area)
	width := max(m.ContentWidth, 1)
	var body, hint string
	switch {
	case d.pending:
		body = "Updating sharing…"
	case d.editing:
		d.address.SetWidth(width)
		body = "Trusted WSS proxy: public host and local port\n" + d.address.View() + "\nLeave blank for loopback only."
		hint = "enter save   esc cancel"
	case d.link == "":
		body = "Anyone with this link can control the entire TUI across sessions, run commands, approve edits and change permissions.\n\n"
		if d.proxy.Host != "" {
			body += fmt.Sprintf("WSS via %s on local port %d", d.proxy.Host, d.proxy.Port)
		} else {
			body += "Local connections only"
		}
		hint = "enter start sharing   p proxy   esc cancel"
	case d.resetting:
		body = "Disconnect the controller and replace the link?"
		hint = "enter replace   esc cancel"
	default:
		body = "Sharing this process. Keep this reusable link private.\n" + d.link
		hint = "c copy   r replace   s stop   esc keep sharing"
		if d.qr != "" {
			hint = "q QR   " + hint
		}
		if d.showQR {
			if lipgloss.Width(d.qr) <= width && lipgloss.Height(d.qr)+4 <= m.ContentHeight {
				body = lipgloss.NewStyle().Foreground(lipgloss.Color("#ffffff")).Background(lipgloss.Color("#000000")).Render(d.qr)
			} else {
				body = "Enlarge the terminal to see the QR code or press c to copy."
			}
		}
	}
	if d.notice != "" {
		body += "\n" + d.notice
	}
	view := frame.Render(m, []string{ansi.Hardwrap(body, width, true)}, t.Dialog.Quit.Hint.Render(ansi.Wrap(hint, width, "")))
	return frame.Draw(scr, area, view, nil)
}
