package dialog

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	qrcode "github.com/skip2/go-qrcode"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

func runRemoteChange(t *testing.T, action Action) RemoteChanged {
	t.Helper()
	require.IsType(t, ActionCmd{}, action)
	msg := action.(ActionCmd).Cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, cmd := range batch {
			if change, ok := cmd().(RemoteChanged); ok {
				return change
			}
		}
	}
	require.IsType(t, RemoteChanged{}, msg)
	return msg.(RemoteChanged)
}

func TestRemoteLocalSharing(t *testing.T) {
	t.Parallel()
	com := common.DefaultCommon(nil)
	com.Remote = remote.New(func(any) {}, nil)
	t.Cleanup(com.Remote.Close)
	d := NewRemote(com)
	key := func(code rune) Action { return d.HandleMsg(tea.KeyPressMsg{Code: code}) }
	run := func(code rune) bool {
		t.Helper()
		action := key(code)
		want := "Starting sharing…"
		if code == 's' {
			want = "Stopping sharing…"
			d.ShowProgress(remote.Progress{Text: "Late startup progress"})
		}
		scr := uv.NewScreenBuffer(85, 24)
		d.Draw(scr, scr.Bounds())
		require.Contains(t, ansi.Strip(scr.Render()), want)
		d.Apply(runRemoteChange(t, action))
		if d.current.Link != "" {
			code, err := qrcode.New(remote.BrowserLink(d.current.Link), qrcode.Medium)
			require.NoError(t, err)
			require.Equal(t, d.current.QR, strings.TrimSuffix(code.ToSmallString(false), "\n"))
		}
		return d.current.Link != ""
	}
	continueForm := func() {
		for i := 0; i < d.formContinueIndex(); i++ {
			key(tea.KeyTab)
		}
		require.Nil(t, key(tea.KeyEnter))
		require.Equal(t, remoteStageConfirm, d.stage)
	}
	paint := func() {
		for _, width := range []int{16, 60, 110} {
			scr := uv.NewScreenBuffer(width, 40)
			d.Draw(scr, scr.Bounds())
			require.NotContains(t, ansi.Strip(scr.Render()), "/ws#")
			require.NotContains(t, ansi.Strip(scr.Render()), "#connect=")
		}
	}
	paint()
	continueForm()
	require.True(t, run(tea.KeyEnter))
	link := d.current.Link
	require.True(t, strings.HasPrefix(link, "ws://127.0.0.1:"))
	require.NotEmpty(t, d.current.QR)
	paint()
	require.IsType(t, ActionCmd{}, key('c'))
	require.IsType(t, ActionCmd{}, key('w'))
	require.IsType(t, ActionClose{}, key(tea.KeyEsc))
	require.Equal(t, link, d.current.Link)
	key('r')
	require.Equal(t, remoteStageConfirm, d.stage)
	require.True(t, run(tea.KeyEnter))
	require.NotEqual(t, link, d.current.Link)
	p, ok := NewOverlay(d, NewQuit(com)).RemotePanel()
	require.False(t, ok)
	require.Empty(t, p)
	require.False(t, run('s'))
	require.Empty(t, d.current.Link)
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { listener.Close() })
	for _, mode := range d.modes {
		if mode == remote.ProxyMode {
			break
		}
		key(tea.KeyTab)
	}
	key(tea.KeyEnter)
	key(tea.KeyTab)
	d.HandleMsg(tea.PasteMsg{Content: "share.invalid"})
	key(tea.KeyTab)
	key(tea.KeyTab)
	require.Nil(t, key(tea.KeyEnter))
	require.Equal(t, remoteStageForm, d.stage)
	require.Equal(t, "invalid local port", d.notice)
	key(tea.KeyUp)
	d.HandleMsg(tea.PasteMsg{Content: strconv.Itoa(port)})
	key(tea.KeyTab)
	require.Nil(t, key(tea.KeyEnter))
	require.Equal(t, remoteStageConfirm, d.stage)
	require.Empty(t, d.notice)
	require.Equal(t, uint16(port), d.proxy.Port)
	require.False(t, run(tea.KeyEnter))
	require.NotEmpty(t, d.notice)
	require.Empty(t, d.current.Link)
	require.NoError(t, listener.Close())
	continueForm()
	require.True(t, run(tea.KeyEnter))
	require.True(t, strings.HasPrefix(d.current.Link, "wss://share.invalid/ws#"))
	require.Equal(t, d.current, key('q'))
	paint()
	require.False(t, run('s'))
	require.Empty(t, d.current.QR)
}

func TestRemoteWaitingShortcuts(t *testing.T) {
	t.Parallel()
	d := NewRemote(common.DefaultCommon(nil))
	press := func(code rune) Action { return d.HandleMsg(tea.KeyPressMsg{Code: code}) }
	checkInactive := func() {
		t.Helper()
		require.Empty(t, d.progress.URL)
		require.Empty(t, d.ShortHelp())
		require.Nil(t, press(tea.KeyEnter))
		require.Nil(t, press('c'))
		require.Nil(t, press(tea.KeyEsc))
	}

	d.Apply(RemoteChanged{Link: "local-only", Mode: remote.Local})
	d.change(false)
	checkInactive()
	d.Apply(RemoteChanged{})

	d.change(true)
	require.Equal(t, map[string]string{"esc": "cancel"}, helpDescs(d.ShortHelp()))
	require.Nil(t, press(tea.KeyEnter))
	require.Nil(t, press('c'))

	login := remote.Progress{URL: "https://login.tailscale.com/a/test"}
	d.ShowProgress(login)
	require.Equal(t, map[string]string{
		"enter": "open url", "c": "copy url", "esc": "cancel",
	}, helpDescs(d.ShortHelp()))
	require.IsType(t, ActionCmd{}, press(tea.KeyEnter))
	require.IsType(t, ActionCmd{}, press('c'))
	require.IsType(t, ActionCmd{}, press(tea.KeyEsc))
	d.ShowProgress(login)
	checkInactive()
}

func TestRemoteCancelDiscardsLateStartup(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"start first", "stop first"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			com := common.DefaultCommon(nil)
			com.Remote = remote.New(nil, nil)
			t.Cleanup(com.Remote.Close)
			d := NewRemote(com)
			start := runRemoteChange(t, d.change(true))
			require.NoError(t, start.Err)
			require.NotEmpty(t, start.Link)

			esc := tea.KeyPressMsg{Code: tea.KeyEsc}
			stop := d.HandleMsg(esc)
			require.IsType(t, ActionCmd{}, stop)
			require.Nil(t, d.HandleMsg(esc))
			first := func(msg RemoteChanged) {
				t.Helper()
				change := d.Apply(msg)
				require.ErrorIs(t, change.Err, context.Canceled)
				require.Empty(t, change.Link)
				require.Empty(t, d.current.Link)
				require.Equal(t, remoteStageWaiting, d.stage)
				scr := uv.NewScreenBuffer(85, 24)
				d.Draw(scr, scr.Bounds())
				require.Contains(t, ansi.Strip(scr.Render()), "Cancelling…")
				require.Nil(t, d.HandleMsg(esc))
			}
			if order == "start first" {
				first(start)
				require.Empty(t, d.Apply(runRemoteChange(t, stop)))
			} else {
				first(runRemoteChange(t, stop))
				require.Empty(t, d.Apply(start))
			}
			require.Empty(t, d.current)
			require.Equal(t, remoteStageForm, d.stage)
			retry := d.Apply(runRemoteChange(t, d.change(true)))
			require.NoError(t, retry.Err)
			require.NotEmpty(t, retry.Link)
			require.NotEqual(t, start.Link, retry.Link)
		})
	}
}

func TestRemoteProxyCursorEditing(t *testing.T) {
	t.Parallel()
	d := NewRemote(common.DefaultCommon(nil))
	d.mode = remote.ProxyMode
	d.focusForm(len(d.modes))
	key := func(code rune) { d.HandleMsg(tea.KeyPressMsg{Code: code}) }
	insertBeforeLast := func(value, text string) {
		d.HandleMsg(tea.PasteMsg{Content: value})
		key(tea.KeyLeft)
		key(tea.KeyLeft)
		key(tea.KeyRight)
		d.HandleMsg(tea.PasteMsg{Content: text})
	}
	insertBeforeLast("remote.cm", "o")
	require.True(t, d.proxyHost.Focused())
	require.Equal(t, "remote.com", d.proxyHost.Value())
	key(tea.KeyTab)
	insertBeforeLast("800", "8")
	require.True(t, d.proxyPort.Focused())
	require.Equal(t, "8080", d.proxyPort.Value())
	key(tea.KeyDown)
	key(tea.KeyRight)
	require.Equal(t, d.formCancelIndex(), d.focused)
}

func TestRemoteLoginBrowserFailure(t *testing.T) {
	t.Parallel()
	const link = "https://login.tailscale.com/a/test"
	cmd := openRemoteLoginURL(link, func(got string) error {
		require.Equal(t, link, got)
		return errors.New("no browser available")
	})
	msg := cmd().(util.InfoMsg)
	require.Equal(t, util.InfoTypeError, msg.Type)
	require.Contains(t, msg.Msg, "press c to copy the login URL")
	require.NotContains(t, msg.Msg, link)
}

func TestRemoteFunnelConfirmationWarnsBeforeSharing(t *testing.T) {
	t.Parallel()

	d := NewRemote(common.DefaultCommon(nil))
	d.mode = remote.Funnel
	d.focused = d.formContinueIndex()
	require.Nil(t, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
	require.Equal(t, remoteStageConfirm, d.stage)

	scr := uv.NewScreenBuffer(85, 24)
	d.Draw(scr, scr.Bounds())
	view := ansi.Strip(scr.Render())
	require.Contains(t, view, "Public internet via Tailscale Funnel")
	require.Contains(t, view, "Anyone with either link")
	require.Contains(t, view, "model thinking")
	require.Contains(t, view, "run ! commands on the host")
	require.Contains(t, view, "outside the sandbox")
	require.Contains(t, view, "change permissions")
	require.Contains(t, view, "signing settings")
	require.Contains(t, view, "Start sharing")
}

func TestRemoteDialogNavigation(t *testing.T) {
	t.Parallel()
	d := NewRemote(common.DefaultCommon(nil))
	scr := uv.NewScreenBuffer(85, 24)
	click := func(label string) Action {
		t.Helper()
		scr.Clear()
		d.Draw(scr, scr.Bounds())
		for y, line := range strings.Split(ansi.Strip(scr.Render()), "\n") {
			if i := strings.Index(line, label); i >= 0 {
				return d.HandleMsg(tea.MouseClickMsg{Button: tea.MouseLeft, X: ansi.StringWidth(line[:i]), Y: y})
			}
		}
		t.Fatalf("button %s not found", label)
		return nil
	}
	require.Nil(t, click(d.modes[1].String()))
	require.Equal(t, d.modes[1], d.mode)
	require.Nil(t, click(remote.Local.String()))
	require.Equal(t, remote.Local, d.mode)
	require.Nil(t, click("Continue"))
	require.Equal(t, remoteStageConfirm, d.stage)
	require.Empty(t, d.current.Link)
	require.Nil(t, click("Cancel"))
	require.Equal(t, remoteStageForm, d.stage)
	require.Nil(t, click("Continue"))
	require.IsType(t, ActionCmd{}, click("Start sharing"))
	require.Equal(t, remoteStageWaiting, d.stage)
	d.Apply(RemoteChanged{Link: "local-only", Mode: remote.Local})
	for _, width := range []int{24, 40, 85} {
		scr = uv.NewScreenBuffer(width, 24)
		require.IsType(t, RemoteChanged{}, click("Show QR & links"))
		require.IsType(t, ActionCmd{}, click("Copy WS"))
		require.IsType(t, ActionCmd{}, click("Copy web"))
		click("Replace")
		require.Equal(t, remoteStageConfirm, d.stage)
		click("Cancel")
		require.Equal(t, remoteStageSharing, d.stage)
	}
	require.IsType(t, ActionCmd{}, click("Stop"))
}
