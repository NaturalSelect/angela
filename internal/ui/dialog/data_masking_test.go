package dialog

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestDataMaskingCurrentMode(t *testing.T) {
	t.Parallel()
	s := styles.CharmtonePantera()
	for _, mode := range []config.DataMaskingMode{config.MaskingInherit, config.MaskingOn, config.MaskingOff} {
		d := NewDataMasking(&common.Common{Styles: &s}, mode)
		require.Equal(t, ActionSelectDataMasking{Mode: mode}, d.HandleMsg(keyEnter))
		d.HandleMsg(keyDown)
		scr := uv.NewScreenBuffer(60, 16)
		d.Draw(scr, scr.Bounds())
		content := ansi.Strip(scr.Render())
		require.Contains(t, content, "Select Data Masking Mode")
		require.Contains(t, content, "Inherit")
		require.Contains(t, content, "Force on")
		require.Contains(t, content, "Force off")
		require.Equal(t, 1, strings.Count(content, "current"))
		require.Regexp(t, mode.String()+`[^\n]*current`, content)
	}
}

func TestDataMaskingSelection(t *testing.T) {
	t.Parallel()
	s := styles.CharmtonePantera()
	d := NewDataMasking(&common.Common{Styles: &s}, config.MaskingInherit)
	d.HandleMsg(keyUp)
	require.Equal(t, ActionSelectDataMasking{Mode: config.MaskingOff}, d.HandleMsg(keyEnter))
	d.HandleMsg(keyDown)
	require.Equal(t, ActionSelectDataMasking{Mode: config.MaskingInherit}, d.HandleMsg(keyEnter))
	for _, r := range "off" {
		d.HandleMsg(keyMsg(r))
	}
	require.Equal(t, ActionSelectDataMasking{Mode: config.MaskingOff}, d.HandleMsg(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}))
	d.HandleMsg(keyMsg('z'))
	require.Nil(t, d.HandleMsg(keyEnter))
	require.Equal(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

func TestDataMaskingSmallTerminal(t *testing.T) {
	t.Parallel()
	s := styles.CharmtonePantera()
	d := NewDataMasking(&common.Common{Styles: &s}, config.MaskingOff)
	scr := uv.NewScreenBuffer(34, 8)
	d.Draw(scr, scr.Bounds())
	require.Contains(t, ansi.Strip(scr.Render()), "Force off")
}
