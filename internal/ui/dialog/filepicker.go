package dialog

import (
	"fmt"
	"image"
	_ "image/jpeg" // register JPEG format
	_ "image/png"  // register PNG format
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/common"
	fimage "github.com/NaturalSelect/angela/internal/ui/image"
	uv "github.com/charmbracelet/ultraviolet"
)

// FilePickerID is the identifier for the FilePicker dialog.
const FilePickerID = "filepicker"

// WorkingDirSource supplies the working directory used by dialogs.
type WorkingDirSource interface {
	WorkingDir() string
}

// FilePicker is a dialog that allows users to select files or directories.
type FilePicker struct {
	com        *common.Common
	workingDir WorkingDirSource

	imgEnc                      fimage.Encoding
	imgPrevWidth, imgPrevHeight int
	cellSizeW, cellSizeH        int

	frame   *Frame
	fp      filepicker.Model
	help    help.Model
	preview imagePreviewKey
	isTmux  bool

	km struct {
		Select,
		Down,
		Up,
		Forward,
		Backward,
		Navigate,
		Close key.Binding
	}
}

type imagePreviewKey struct {
	path          string
	width, height int
}

// CellSize returns the cell size used for image rendering.
func (f *FilePicker) CellSize() fimage.CellSize {
	return fimage.CellSize{
		Width:  f.cellSizeW,
		Height: f.cellSizeH,
	}
}

var _ Dialog = (*FilePicker)(nil)

// NOTE: Bubbles treats an empty extension list as allowing every file.
func NewFilePicker(com *common.Common, workingDir WorkingDirSource, extensions []string) (*FilePicker, tea.Cmd) {
	if len(extensions) == 0 {
		return nil, nil
	}
	f := new(FilePicker)
	f.com = com
	f.workingDir = workingDir

	f.frame = NewFrame(com.Styles, FrameSpec{
		Title:     "Add Attachment",
		MaxWidth:  filePickerMinWidth,
		MaxHeight: filePickerMaxHeight,
		Gap:       1,
	})

	help := help.New()
	help.Styles = com.Styles.DialogHelpStyles()

	f.help = help

	f.km.Select = key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "accept"),
	)
	f.km.Down = key.NewBinding(
		key.WithKeys("down", "j"),
		key.WithHelp("down/j", "move down"),
	)
	f.km.Up = key.NewBinding(
		key.WithKeys("up", "k"),
		key.WithHelp("up/k", "move up"),
	)
	f.km.Forward = key.NewBinding(
		key.WithKeys("right", "l"),
		key.WithHelp("right/l", "move forward"),
	)
	f.km.Backward = key.NewBinding(
		key.WithKeys("left", "h"),
		key.WithHelp("left/h", "move backward"),
	)
	f.km.Navigate = key.NewBinding(
		key.WithKeys("right", "l", "left", "h", "up", "k", "down", "j"),
		key.WithHelp("↑↓←→", "navigate"),
	)
	f.km.Close = key.NewBinding(
		key.WithKeys("esc", "alt+esc"),
		key.WithHelp("esc", "close/exit"),
	)

	fp := filepicker.New()
	fp.AllowedTypes = extensions
	fp.ShowPermissions = false
	fp.ShowSize = false
	fp.AutoHeight = false
	fp.Styles = com.Styles.FilePicker
	fp.Cursor = ""
	fp.CurrentDirectory = f.WorkingDir()

	f.fp = fp

	return f, f.fp.Init()
}

// SetImageCapabilities sets the image capabilities for the [FilePicker].
func (f *FilePicker) SetImageCapabilities(caps *common.Capabilities) {
	if caps != nil {
		if caps.SupportsKittyPlaceholders() {
			f.imgEnc = fimage.EncodingKitty
		}
		f.cellSizeW, f.cellSizeH = caps.CellSize()
		_, f.isTmux = caps.Env.LookupEnv("TMUX")
	}
}

// WorkingDir returns the current working directory of the [FilePicker].
func (f *FilePicker) WorkingDir() string {
	wd := f.workingDir.WorkingDir()
	if len(wd) > 0 {
		return wd
	}

	cwd, err := os.Getwd()
	if err != nil {
		return home.Dir()
	}

	return cwd
}

// ShortHelp returns the short help key bindings for the [FilePicker] dialog.
func (f *FilePicker) ShortHelp() []key.Binding {
	return []key.Binding{
		f.km.Navigate,
		f.km.Select,
		f.km.Close,
	}
}

// FullHelp returns the full help key bindings for the [FilePicker] dialog.
func (f *FilePicker) FullHelp() [][]key.Binding {
	return [][]key.Binding{
		{
			f.km.Select,
			f.km.Down,
			f.km.Up,
			f.km.Forward,
		},
		{
			f.km.Backward,
			f.km.Close,
		},
	}
}

// ID returns the identifier of the [FilePicker] dialog.
func (f *FilePicker) ID() string {
	return FilePickerID
}

// HandleMsg updates the [FilePicker] dialog based on the given message.
func (f *FilePicker) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, f.km.Close):
			return ActionClose{}
		}
	}

	var cmd tea.Cmd
	f.fp, cmd = f.fp.Update(msg)
	if didSelect, path := f.fp.DidSelectFile(msg); didSelect {
		return ActionFilePickerSelected{Path: path}
	}
	if disabled, path := f.fp.DidSelectDisabledFile(msg); disabled {
		// NOTE: Bubbles checks suffixes case-sensitively.
		ext := strings.ToLower(filepath.Ext(path))
		if slices.Contains(f.fp.AllowedTypes, ext) {
			return ActionFilePickerSelected{Path: path}
		}
		if message.IsPDFOrRecordingPath(path) {
			return ActionFilePickerDisabled{Path: path}
		}
	}

	path := f.fp.HighlightedPath()
	ext := strings.ToLower(filepath.Ext(path))
	if !slices.Contains(common.AllowedImageTypes, ext) || !slices.Contains(f.fp.AllowedTypes, ext) {
		f.preview = imagePreviewKey{}
		return ActionCmd{cmd}
	}
	// NOTE: Spinner ticks must not restart a pending or failed decode.
	preview := imagePreviewKey{path, f.imgPrevWidth, f.imgPrevHeight}
	if preview == f.preview {
		return ActionCmd{cmd}
	}
	f.preview = preview
	if fimage.HasTransmitted(path, f.imgPrevWidth, f.imgPrevHeight) {
		return ActionCmd{cmd}
	}
	return ActionCmd{tea.Batch(cmd, f.previewImage(path))}
}

func (f *FilePicker) previewImage(path string) tea.Cmd {
	enc, cell, tmux := f.imgEnc, f.CellSize(), f.isTmux
	width, height := f.imgPrevWidth, f.imgPrevHeight
	return func() tea.Msg {
		img, err := loadImage(path)
		if err != nil {
			return nil
		}
		if transmit := enc.Transmit(path, img, cell, width, height, tmux); transmit != nil {
			return transmit()
		}
		return nil
	}
}

const (
	filePickerMinWidth = 70
	// filePickerMaxHeight allows room for an image preview above the
	// file list. The dialog frame, title, gap, and help consume some of
	// this; Draw splits the remainder between preview and list.
	filePickerMaxHeight = 30
	// filePickerMinFileRows is the minimum file list height kept visible
	// even when a preview is shown.
	filePickerMinFileRows = 3
)

// Draw renders the [FilePicker] dialog as a string.
func (f *FilePicker) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := f.com.Styles
	m := f.frame.Measure(area)
	innerWidth := m.ContentWidth

	// The content height is what remains after the view chrome
	// (border + padding). The title, gap, and help lines are rendered
	// by the frame itself; ContentHeight already accounts for those
	// when the frame's Context/Render pipeline is used, but the
	// filepicker uses its own title/help so we subtract them here.
	titleCost := t.Dialog.Title.GetVerticalFrameSize() + titleContentHeight
	helpCost := t.Dialog.HelpView.GetVerticalFrameSize()
	gapCost := f.frame.Spec().Gap
	bodyHeight := max(0, m.ContentHeight-titleCost-helpCost-gapCost)

	// Split bodyHeight between image preview and file list.
	imgPrevHeight := 0
	fileListHeight := bodyHeight
	if bodyHeight > filePickerMinFileRows+2 {
		// Give half the body to the preview, but never starve the list.
		imgPrevHeight = max(0, bodyHeight/2-t.Dialog.ImagePreview.GetVerticalFrameSize())
		fileListHeight = bodyHeight - imgPrevHeight - t.Dialog.ImagePreview.GetVerticalFrameSize()
	}
	imgPrevWidth := innerWidth - t.Dialog.ImagePreview.GetHorizontalFrameSize()
	f.imgPrevWidth = imgPrevWidth
	f.imgPrevHeight = imgPrevHeight
	f.fp.SetHeight(max(1, fileListHeight))

	styles := t.FilePicker
	styles.File = styles.File.Width(innerWidth)
	styles.Directory = styles.Directory.Width(innerWidth)
	styles.Selected = styles.Selected.PaddingLeft(1).Width(innerWidth)
	styles.DisabledSelected = styles.DisabledSelected.PaddingLeft(1).Width(innerWidth)
	f.fp.Styles = styles

	rc := f.frame.Context(m)
	rc.Help = f.frame.RenderHelp(&f.help, f, innerWidth)

	if imgPrevHeight > 0 {
		imgPreview := t.Dialog.ImagePreview.Align(lipgloss.Center).Width(innerWidth).Render(f.imagePreview(imgPrevWidth, imgPrevHeight))
		rc.AddPart(imgPreview)
	}

	files := strings.TrimSpace(f.fp.View())
	rc.AddPart(files)

	return f.frame.Draw(scr, area, rc.Render(), nil)
}

var (
	imagePreviewCache = map[string]string{}
	imagePreviewMutex sync.RWMutex
)

// imagePreview returns the image preview section of the [FilePicker] dialog.
func (f *FilePicker) imagePreview(imgPrevWidth, imgPrevHeight int) string {
	if f.preview.path == "" || !fimage.HasTransmitted(f.preview.path, imgPrevWidth, imgPrevHeight) {
		key := fmt.Sprintf("%dx%d", imgPrevWidth, imgPrevHeight)
		imagePreviewMutex.RLock()
		cached, ok := imagePreviewCache[key]
		imagePreviewMutex.RUnlock()
		if ok {
			return cached
		}

		var sb strings.Builder
		for y := range imgPrevHeight {
			for range imgPrevWidth {
				sb.WriteRune('█')
			}
			if y < imgPrevHeight-1 {
				sb.WriteRune('\n')
			}
		}

		imagePreviewMutex.Lock()
		imagePreviewCache[key] = sb.String()
		imagePreviewMutex.Unlock()

		return sb.String()
	}

	return f.imgEnc.Render(f.preview.path, imgPrevWidth, imgPrevHeight)
}

func loadImage(path string) (img image.Image, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	img, _, err = image.Decode(file)
	if err != nil {
		return nil, err
	}

	return img, nil
}
