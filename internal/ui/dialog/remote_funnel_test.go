//go:build !android && !netbsd

package dialog

import (
	"context"
	"fmt"
	"os"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/workspace"
)

type recordingRemoteController struct {
	last remote.Connection
}

func (c *recordingRemoteController) Start(_ context.Context, conn remote.Connection) (string, error) {
	c.last = conn
	return "wss://share.invalid/ws#test", nil
}

func (*recordingRemoteController) Stop() {}

func TestRemoteFunnelAuthKeyAfterReload(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "1")
	t.Setenv("FUNNEL_TEST_FIRST", "synthetic-first")
	t.Setenv("FUNNEL_TEST_SECOND", "synthetic-second")
	writeConfig := func(ref string) {
		t.Helper()
		body := fmt.Sprintf(`{
			"options":{"remote":{"tailscale_auth_key":%q}},
			"providers":{"offline":{
				"base_url":"http://offline.invalid", "api_key":"unused",
				"discover_models":false, "models":[{"id":"test"}]
			}}
		}`, ref)
		require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(body), 0o600))
	}
	writeConfig("$FUNNEL_TEST_FIRST")
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	d := NewRemote(common.DefaultCommon(workspace.NewAppWorkspace(nil, store)))
	controller := &recordingRemoteController{}
	d.controller = controller
	press := func(code rune) Action { return d.HandleMsg(tea.KeyPressMsg{Code: code}) }
	confirm := func(want string) {
		t.Helper()
		require.Equal(t, remoteStageConfirm, d.stage)
		change := d.Apply(runRemoteChange(t, press(tea.KeyEnter)))
		require.NoError(t, change.Err)
		require.Equal(t, remoteStageSharing, d.stage)
		require.Equal(t, remote.Funnel, controller.last.Mode)
		require.True(t, controller.last.AuthKey == want, "Start did not receive the resolved auth key")
	}

	for _, mode := range d.modes {
		if mode == remote.Funnel {
			press(tea.KeyEnter)
		}
		press(tea.KeyTab)
	}
	require.Equal(t, remote.Funnel, d.mode)
	press(tea.KeyEnter)
	confirm("synthetic-first")

	writeConfig("$FUNNEL_TEST_SECOND")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	press('r')
	confirm("synthetic-second")
}
