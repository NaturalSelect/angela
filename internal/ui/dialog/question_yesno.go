package dialog

import (
	"image"
	"maps"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// YesNo is an inline yes/no confirmation component. For open-ended
// responses, use FreeText instead. Notes can be added via alt+n.
type YesNo struct {
	questionEditor
	Request    question.Question
	selectedNo bool
	focused    bool
	compositor *lipgloss.Compositor
	hoverX     int
	hoverY     int

	keyLeftRight key.Binding
	keyEnter     key.Binding
	keyYes       key.Binding
	keyNo        key.Binding
	keyClose     key.Binding
	keyUp        key.Binding
	keyDown      key.Binding

	lastResponse question.Answer
	lastWidth    int

	scrollOffset int  // description rows scrolled past the top of its window
	canScroll    bool // the description did not fit its window on the last draw
}

// NewYesNo creates a new inline yes/no question component.
func NewYesNo(sty *styles.Styles, req question.Question) *YesNo {
	return &YesNo{
		questionEditor: newQuestionEditor(sty),
		Request:        req,
		selectedNo:     true, // Default to "No" for safety.
		keyLeftRight:   key.NewBinding(key.WithKeys("left", "right", "h", "l"), key.WithHelp("←/→", "switch")),
		keyEnter:       key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "confirm")),
		keyYes:         key.NewBinding(key.WithKeys("y", "Y"), key.WithHelp("y", "yes")),
		keyNo:          key.NewBinding(key.WithKeys("n", "N"), key.WithHelp("n", "no")),
		keyClose:       CloseKey,
		keyUp:          key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/↓", "scroll")),
		keyDown:        key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↑/↓", "scroll")),
	}
}

// HandleKey processes a key press. Returns true when the user has
// made a choice or dismissed the question.
func (d *YesNo) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	// Note editor takes priority when active.
	if d.activeNoteKey != "" && d.noteEditor.Focused() {
		cmd, handled := d.handleNoteKey(msg, d.keyClose, func() { d.closeNote("_question") })
		if handled {
			return false, cmd
		}
	}

	switch {
	case key.Matches(msg, CloseKey):
		d.answer(question.Answer{QuestionID: d.Request.ID})
		return true, nil
	case key.Matches(msg, d.keyUp):
		d.scrollOffset = max(0, d.scrollOffset-1)
		return false, nil
	case key.Matches(msg, d.keyDown):
		d.scrollOffset++
		return false, nil
	case key.Matches(msg, d.keyLeftRight):
		d.selectedNo = !d.selectedNo
		return false, nil
	case key.Matches(msg, d.keyEnter):
		d.answer(d.respond(!d.selectedNo))
		return true, nil
	case key.Matches(msg, d.keyYes):
		d.selectedNo = false
		d.answer(d.respond(true))
		return true, nil
	case key.Matches(msg, d.keyNo):
		d.selectedNo = true
		d.answer(d.respond(false))
		return true, nil
	case key.Matches(msg, d.keyNote):
		return false, d.openNote("_question")
	}
	return false, nil
}

func (d *YesNo) answer(resp question.Answer) {
	d.lastResponse = resp
}

// Response returns the last response. Used by QuestionForm to
// collect answers from child components.
// Response returns the current answer, reflecting live selection
// state so that tabbing away preserves the choice.
func (d *YesNo) Response() question.Answer { return d.respond(!d.selectedNo) }

// GetRequest returns the underlying question request.
func (d *YesNo) GetRequest() question.Question { return d.Request }

// ShortHelp returns key bindings for the status bar help display.
func (d *YesNo) ShortHelp() []key.Binding {
	if d.activeNoteKey != "" && d.noteEditor.Focused() {
		return []key.Binding{d.keyClose, key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save note"))}
	}
	help := []key.Binding{d.keyLeftRight, d.keyEnter, d.keyYes, d.keyNo, d.keyNote}
	if d.canScroll {
		help = append([]key.Binding{d.keyUp}, help...)
	}
	return help
}

func (d *YesNo) respond(yes bool) question.Answer {
	resp := question.Answer{
		QuestionID: d.Request.ID,
		Yes:        &yes,
	}
	if len(d.notes) > 0 {
		resp.Notes = make(map[string]string, len(d.notes))
		maps.Copy(resp.Notes, d.notes)
	}
	return resp
}

// Height returns the visual height at the default max width.
// Pure function — no render-time state.
func (d *YesNo) Height(width int) int {
	w := width
	if w <= 0 {
		w = d.lastWidth
	}
	if w <= 0 {
		w = choiceListMaxWidth
	}
	iconPrompt := questionIconPrompt(d.Styles, d.focused)
	h := sectionHeight(d.Request.Text, w-lipgloss.Width(iconPrompt)) // question
	h++                                                              // blank
	if d.Request.Description != "" {
		h += len(d.descriptionLines(w))
		h++ // blank
	}
	h++ // buttons
	h += d.noteRows()
	h++ // trailing blank for bottom padding
	return h
}

// noteRows is the height of the note area under the buttons, including
// the blank separator above it.
func (d *YesNo) noteRows() int {
	switch {
	case d.activeNoteKey != "" && d.noteEditor.Focused():
		return 1 + d.noteEditor.Height()
	case len(d.notes) > 0:
		return 2 // blank separator and the saved note's single line
	}
	return 0
}

// descriptionLines renders the description at width, one element per row.
func (d *YesNo) descriptionLines(width int) []string {
	r := common.MarkdownRenderer(d.Styles, width)
	mu := common.LockMarkdownRenderer(r)
	mu.Lock()
	out, err := r.Render(d.Request.Description)
	mu.Unlock()
	if err != nil {
		out = ansi.Wrap(d.Request.Description, width, "")
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

// Draw renders the yes/no question directly to screen.
// Returns the cursor position when the note editor is active, or nil.
func (d *YesNo) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	d.lastWidth = area.Dx()
	y := area.Min.Y

	// Draw question header.
	iconPrompt := questionIconPrompt(d.Styles, d.focused)
	qText := iconPrompt + d.Styles.Editor.QuestionUnselected.Render(
		ansi.Wrap(d.Request.Text, area.Dx()-lipgloss.Width(iconPrompt), ""),
	)
	y += drawStyledText(scr, image.Rect(area.Min.X, y, area.Max.X, area.Max.Y), qText)
	y++ // blank

	// Draw optional description.
	if d.Request.Description != "" {
		y += d.drawDescription(scr, area, y)
		y++ // blank
	}

	// Draw buttons. Build compositor first so hover uses current geometry.
	buttonOptsList := []common.ButtonOpts{
		{Text: "Yes", Selected: !d.selectedNo, Padding: 3, UnderlineIndex: 0},
		{Text: "No", Selected: d.selectedNo, Padding: 3, UnderlineIndex: 0},
	}
	d.compositor = common.ButtonHitCompositor(d.Styles, buttonOptsList, " ", area.Min.X, y)
	hoveredBtn := common.HitButtonIndex(d.compositor, d.hoverX, d.hoverY)
	buttonOptsList[0].Hovered = hoveredBtn == 0
	buttonOptsList[1].Hovered = hoveredBtn == 1
	buttons := common.ButtonGroup(d.Styles, buttonOptsList, " ")
	y += drawStyledText(scr, image.Rect(area.Min.X, y, area.Max.X, area.Max.Y), buttons)

	// Draw note editor or saved note.
	cur, _ := d.drawStandaloneNote(scr, area, y, "_question")
	return cur
}

// drawDescription draws the description at row top and returns the rows it
// used. NOTE: Only the description scrolls, so the buttons and note below it
// stay on screen however long it is.
func (d *YesNo) drawDescription(scr uv.Screen, area uv.Rectangle, top int) int {
	const rowsBelow = 3 // blank after the description, buttons, trailing blank
	viewport := max(1, area.Max.Y-top-rowsBelow-d.noteRows())

	width := area.Dx()
	lines := d.descriptionLines(width)
	d.canScroll = len(lines) > viewport
	if d.canScroll {
		// NOTE: Rendering narrower only adds rows, so the overflow still holds.
		width--
		lines = d.descriptionLines(width)
	}
	d.scrollOffset = min(max(0, d.scrollOffset), len(lines)-min(len(lines), viewport))
	visible := lines[d.scrollOffset:min(len(lines), d.scrollOffset+viewport)]

	bottom := min(top+len(visible), area.Max.Y)
	drawStyledText(scr, image.Rect(area.Min.X, top, area.Min.X+width, bottom), strings.Join(visible, "\n"))
	if d.canScroll {
		sb := common.Scrollbar(d.Styles, viewport, len(lines), viewport, d.scrollOffset)
		x := area.Max.X - 1
		uv.NewStyledString(sb).Draw(scr, image.Rect(x, top, x+1, bottom))
	}
	return len(visible)
}

// HandleWheel scrolls the description.
func (d *YesNo) HandleWheel(_, deltaY float64) {
	d.scrollOffset += int(deltaY)
}

// HeightChanged always returns false — Height is now pure.
func (d *YesNo) HeightChanged() bool { return false }

// SetFocused updates the icon style based on whether the editor
// area is focused.
func (d *YesNo) SetFocused(focused bool) { d.focused = focused }

// SetHover updates the hover position for button highlighting.
func (d *YesNo) SetHover(x, y int) { d.hoverX = x; d.hoverY = y }

// HandlePaste forwards paste events to the note editor textarea.
func (d *YesNo) HandlePaste(msg tea.PasteMsg) tea.Cmd { return d.handlePaste(msg) }

// HandleMouseClick checks if the click landed on a button and
// triggers the corresponding answer.
func (d *YesNo) HandleMouseClick(x, y int) (bool, bool) {
	switch common.HitButtonIndex(d.compositor, x, y) {
	case 0: // Yes
		d.selectedNo = false
		d.answer(d.respond(true))
		return true, true
	case 1: // No
		d.selectedNo = true
		d.answer(d.respond(false))
		return true, true
	}
	return false, false
}
