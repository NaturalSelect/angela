package dialog

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestActionFilePickerSelected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		types      []string
		preview    bool
		selectable bool
	}{
		{"report.PDF", []string{".pdf"}, false, true},
		{"report.pdf", common.AllowedImageTypes, false, false},
		{"audio.WaV", []string{".wav"}, false, true},
		{"video.webm", []string{".webm", ".png"}, false, true},
		{"audio.M4A", []string{".wav"}, false, false},
		{"video.MP4", common.AllowedImageTypes, false, false},
		{"photo.PNG", []string{".png", ".mp4"}, true, true},
		{"photo.png", []string{".mp3"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// NOTE: Even valid PNG bytes must not trigger a recording preview.
			path := writeTempPNG(t, dir, tc.name)
			sty := styles.CharmtonePantera()
			f, init := NewFilePicker(&common.Common{Styles: &sty}, testWorkingDir(dir), tc.types)
			preview := f.HandleMsg(init()).(ActionCmd)
			require.Equal(t, tc.preview, f.preview.path != "")
			if !tc.preview {
				require.Nil(t, preview.Cmd)
			}
			action := f.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
			if tc.selectable {
				require.Equal(t, ActionFilePickerSelected{Path: path}, action)
				return
			}
			if message.IsPDFOrRecordingPath(path) {
				require.Equal(t, ActionFilePickerDisabled{Path: path}, action)
			} else {
				require.IsType(t, ActionCmd{}, action)
			}
		})
	}
}
