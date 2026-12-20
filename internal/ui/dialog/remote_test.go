package dialog

import (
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
)

func TestRemoteLocalSharing(t *testing.T) {
	t.Parallel()
	com := common.DefaultCommon(nil)
	com.Remote = remote.New(func(any) {})
	t.Cleanup(com.Remote.Close)
	d := NewRemote(com)
	key := func(code rune) Action { return d.HandleMsg(tea.KeyPressMsg{Code: code}) }
	run := func(code rune) bool {
		a := key(code).(ActionCmd)
		require.Nil(t, key(code))
		d.Apply(a.Cmd().(RemoteChanged))
		require.NoError(t, d.current.Err)
		if d.current.Link != "" {
			code, err := qrcode.New(remote.BrowserLink(d.current.Link), qrcode.Medium)
			require.NoError(t, err)
			require.True(t, d.current.QR == strings.TrimSuffix(code.ToSmallString(false), "\n"))
		}
		return d.current.Link != ""
	}
	paint := func() {
		for _, width := range []int{16, 60, 110} {
			scr := uv.NewScreenBuffer(width, 40)
			d.Draw(scr, scr.Bounds())
			require.False(t, strings.Contains(ansi.Strip(scr.Render()), "/ws#"))
			require.False(t, strings.Contains(ansi.Strip(scr.Render()), "#connect="))
		}
	}
	paint()
	require.Nil(t, key(tea.KeyEnter))
	require.Equal(t, remoteConfirm, d.stage)
	paint()
	require.True(t, run(tea.KeyEnter))
	link := d.current.Link
	require.True(t, strings.HasPrefix(link, "ws://127.0.0.1:"))
	require.NotEmpty(t, d.current.QR)
	paint()
	require.IsType(t, ActionCmd{}, key('c'))
	require.IsType(t, ActionCmd{}, key('w'))
	require.IsType(t, ActionClose{}, key(tea.KeyEsc))
	require.True(t, link == d.current.Link)
	require.Nil(t, key('r'))
	require.Nil(t, key(tea.KeyEsc))
	require.True(t, link == d.current.Link)
	key('r')
	require.True(t, run(tea.KeyEnter))
	require.False(t, link == d.current.Link)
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
	key('p')
	d.HandleMsg(tea.PasteMsg{Content: "share.invalid " + strconv.Itoa(port)})
	paint()
	key(tea.KeyEnter)
	key(tea.KeyEnter)
	d.Apply(key(tea.KeyEnter).(ActionCmd).Cmd().(RemoteChanged))
	require.Equal(t, remoteMenu, d.stage)
	require.NotEmpty(t, d.notice)
	require.Empty(t, d.current.Link)
	require.NoError(t, listener.Close())
	key(tea.KeyEnter)
	require.True(t, run(tea.KeyEnter))
	require.True(t, strings.HasPrefix(d.current.Link, "wss://share.invalid/ws#"))
	require.True(t, key('q') == d.current)
	paint()
	require.False(t, run('s'))
	require.Empty(t, d.current.QR)
}

func TestRemoteDialogNavigation(t *testing.T) {
	t.Parallel()
	d := NewRemote(common.DefaultCommon(nil))
	key := func(code rune) Action { return d.HandleMsg(tea.KeyPressMsg{Code: code}) }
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
	key(tea.KeyTab)
	key(tea.KeyEnter)
	require.Equal(t, remoteProxy, d.stage)
	d.HandleMsg(tea.PasteMsg{Content: "missing-port"})
	key(tea.KeyEnter)
	require.NotEmpty(t, d.notice)
	key(tea.KeyEsc)
	click("Continue")
	require.Equal(t, remoteConfirm, d.stage)
	require.Empty(t, d.current.Link)
	key(tea.KeyRight)
	key(tea.KeyEnter)
	require.Equal(t, remoteMenu, d.stage)
	click("Continue")
	require.IsType(t, ActionCmd{}, click("Start sharing"))
	require.Equal(t, remotePending, d.stage)
	d.Apply(RemoteChanged{Link: "local-only"})
	for _, width := range []int{24, 40, 85} {
		scr = uv.NewScreenBuffer(width, 24)
		require.IsType(t, RemoteChanged{}, click("Show QR & links"))
		require.IsType(t, ActionCmd{}, click("Copy WS"))
		require.IsType(t, ActionCmd{}, click("Copy web"))
		click("Replace")
		require.Equal(t, remoteConfirm, d.stage)
		click("Cancel")
		require.Equal(t, remoteMenu, d.stage)
	}
	require.IsType(t, ActionCmd{}, click("Stop"))
}
