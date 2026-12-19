package dialog

import (
	"net"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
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
		return d.Apply(a.Cmd().(RemoteChanged))
	}
	paint := func() {
		for _, width := range []int{16, 60, 110} {
			scr := uv.NewScreenBuffer(width, 40)
			d.Draw(scr, scr.Bounds())
		}
	}
	paint()
	require.True(t, run(tea.KeyEnter))
	link := d.link
	require.True(t, strings.HasPrefix(link, "ws://127.0.0.1:"))
	require.Empty(t, d.qr)
	paint()
	require.IsType(t, ActionCmd{}, key('c'))
	require.IsType(t, ActionClose{}, key(tea.KeyEsc))
	require.True(t, link == d.link)
	require.Nil(t, key('r'))
	require.Nil(t, key(tea.KeyEsc))
	require.True(t, link == d.link)
	key('r')
	require.True(t, run(tea.KeyEnter))
	require.False(t, link == d.link)
	p, ok := NewOverlay(d, NewQuit(com)).RemotePanel()
	require.False(t, ok)
	require.Empty(t, p)
	require.False(t, run('s'))
	require.Empty(t, d.link)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	key('p')
	d.HandleMsg(tea.PasteMsg{Content: "share.invalid " + strconv.Itoa(port)})
	paint()
	key(tea.KeyEnter)
	require.True(t, run(tea.KeyEnter))
	require.True(t, strings.HasPrefix(d.link, "wss://share.invalid/ws#"))
	key('q')
	require.True(t, d.showQR)
	paint()
	require.False(t, run('s'))
	require.Empty(t, d.qr)
}
