package dialog

import (
	"fmt"
	"image"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

// SandboxID is the identifier for the sandbox configuration dialog.
const SandboxID = "sandbox"

const (
	enterSandboxLabel = "Enter sandbox"
	leaveSandboxLabel = "Leave sandbox"
)

type sandboxStage int

const (
	sandboxStageLoading sandboxStage = iota
	sandboxStageForm
	sandboxStageConfirm
	sandboxStageSwitching
)

// sandboxFocusArea is which part of the form currently has focus.
type sandboxFocusArea int

const (
	sandboxFocusRow sandboxFocusArea = iota
	sandboxFocusAdd
	sandboxFocusNetwork
	sandboxFocusSocket
	sandboxFocusContinue
	sandboxFocusExit
)

// sandboxCol is which column of a focused row is active: the path
// input, the access selector, or the remove button.
type sandboxCol int

const (
	sandboxColInput sandboxCol = iota
	sandboxColToggle
	sandboxColRemove
)

// sandboxColCount is how many focus stops each row contributes to the
// flat focus-index sequence (see focusTarget).
const sandboxColCount = 3

// sandboxHeightRatio is the share of the screen height the form may
// take before the path rows start to scroll.
const sandboxHeightRatio = 0.8

// sandboxConfirmHeightRatio is the share of the screen height the
// confirm stage may take before its path list starts to scroll. The
// stage's fixed lines leave little room for the list on a short
// terminal, so it may use the whole screen.
const sandboxConfirmHeightRatio = 1.0

// A file grant must never become a grant to its parent directory on edit.
type sandboxAccess int

const (
	sandboxDirRW sandboxAccess = iota
	sandboxDirRO
	sandboxDeny
	sandboxFileRW
	sandboxFileRO
)

var sandboxAccessLabels = [...]string{"Dir RW", "Dir RO", "Deny", "File RW", "File RO"}

type sandboxPathRow struct {
	input  textinput.Model
	access sandboxAccess
	// Preserve names containing characters the single-line editor replaces.
	originalPath string
}

func (r *sandboxPathRow) cycleAccess() {
	r.access = (r.access + 1) % sandboxAccess(len(sandboxAccessLabels))
}

// sandboxSocket is one detected daemon socket that is offered as an
// opt-in choice and whether the sandbox will let commands use it.
type sandboxSocket struct {
	path    string
	allowed bool
}

// sandboxHitTarget records a clickable region in absolute screen
// coordinates, rebuilt on every Draw since the dialog is centered and
// its position isn't known until the frame is sized.
type sandboxHitTarget struct {
	rect image.Rectangle
	area sandboxFocusArea
	row  int        // valid when area == sandboxFocusRow; the socket index for sandboxFocusSocket
	col  sandboxCol // valid when area == sandboxFocusRow
}

// Sandbox edits a worker policy. Only the local review step can submit it.
type Sandbox struct {
	com     *common.Common
	stage   sandboxStage
	state   shim.State
	grants  sandbox.ContainerGrants
	review  ActionChangeSandbox
	problem string

	rows          []sandboxPathRow
	sockets       []sandboxSocket // one focus stop each, between the network toggle and continue
	focused       int             // flat index into the focus-stop sequence; see focusTarget
	allowNetwork  bool
	hasRuleGrants bool

	// Scroll state of the rows block (the path rows plus the add
	// button, one line each). rowsHeight is the viewport height the
	// last Draw resolved.
	rowsOffset int
	rowsHeight int
	// NOTE: Only focus changes and typing scroll the focused line into
	// view; the mouse wheel must be able to scroll it away.
	followFocus bool

	selectedNo bool // confirm stage: true selects "Cancel"

	// Scroll state of the confirm stage's path lists. confirmHeight is
	// the viewport height the last Draw resolved.
	confirmOffset int
	confirmHeight int

	// Mouse state for button hover/click. Both hitTargets (form stage)
	// and buttonHit (confirm stage) are rebuilt on every Draw at their
	// actual screen position, since the dialog is centered and that
	// position isn't known until the frame is sized.
	hoverX, hoverY int
	hitTargets     []sandboxHitTarget
	buttonHit      *lipgloss.Compositor

	frame        *Frame
	confirmFrame *Frame
	metrics      FrameMetrics
	help         help.Model

	keyMap struct {
		Next       key.Binding
		Previous   key.Binding
		Toggle     key.Binding
		LeftRight  key.Binding
		EnterSpace key.Binding
		Close      key.Binding
		ScrollUp   key.Binding
		ScrollDown key.Binding
		PageUp     key.Binding
		PageDown   key.Binding
	}
}

var _ Dialog = (*Sandbox)(nil)

// NewSandbox starts closed to input while the workspace snapshot loads.
func NewSandbox(com *common.Common) *Sandbox {
	t := com.Styles
	m := &Sandbox{com: com}
	m.frame = NewFrame(t, FrameSpec{MaxWidth: 64, HeightRatio: sandboxHeightRatio})
	m.confirmFrame = NewFrame(t, FrameSpec{MaxWidth: 64, HeightRatio: sandboxConfirmHeightRatio})

	m.help = help.New()
	m.help.Styles = t.DialogHelpStyles()

	m.keyMap.Next = key.NewBinding(key.WithKeys("down", "tab"), key.WithHelp("↓/tab", "next"))
	m.keyMap.Previous = key.NewBinding(key.WithKeys("up", "shift+tab"), key.WithHelp("↑/shift+tab", "previous"))
	m.keyMap.Toggle = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "select"))
	m.keyMap.LeftRight = key.NewBinding(key.WithKeys("left", "right", "tab", "shift+tab"), key.WithHelp("←/→", "choose"))
	m.keyMap.EnterSpace = key.NewBinding(key.WithKeys("enter", " "), key.WithHelp("enter/space", "confirm"))
	m.keyMap.Close = CloseKey
	m.keyMap.Close.SetHelp("esc", "cancel")
	m.keyMap.ScrollUp = key.NewBinding(key.WithKeys("up"), key.WithHelp("↑/↓", "scroll"))
	m.keyMap.ScrollDown = key.NewBinding(key.WithKeys("down"))
	m.keyMap.PageUp = key.NewBinding(key.WithKeys("pgup"))
	m.keyMap.PageDown = key.NewBinding(key.WithKeys("pgdown"))

	return m
}

// newSandboxRow builds the text input backing one filesystem-access row.
func newSandboxRow(t *styles.Styles, path string, access sandboxAccess) sandboxPathRow {
	input := textinput.New()
	input.SetVirtualCursor(false)
	input.SetStyles(t.TextInput)
	input.Prompt = "> "
	input.SetValue(path)
	row := sandboxPathRow{input: input, access: access}
	if input.Value() != path {
		row.originalPath = path
		row.input.SetValue(strconv.Quote(path))
	}
	return row
}

// NOTE: The loaded workspace can suggest paths for local review on entry.
// Never merge them into an active policy or reapply them after edits.
func (m *Sandbox) SetState(state shim.State, grants sandbox.ContainerGrants) {
	m.state, m.grants = state, grants
	m.stage, m.problem = sandboxStageForm, state.Failure
	m.hasRuleGrants = false
	cfg := state.Policy.Config
	if !state.Policy.Enabled {
		cfg = m.entryDefaults(state.Defaults).WithContainerGrants(grants)
	}
	m.rows = nil
	add := func(paths []string, access sandboxAccess) {
		for _, p := range paths {
			m.rows = append(m.rows, newSandboxRow(m.com.Styles, p, access))
		}
	}
	add(cfg.ReadWrite, sandboxDirRW)
	add(cfg.ReadOnly, sandboxDirRO)
	add(cfg.ReadWriteFiles, sandboxFileRW)
	add(cfg.ReadOnlyFiles, sandboxFileRO)
	add(cfg.Deny, sandboxDeny)
	m.allowNetwork = cfg.AllowNetwork
	m.sockets = nil
	// Offer removed sockets again, but never reselect one on re-edit.
	paths := slices.Concat(cfg.UnixSockets, state.Defaults.UnixSockets, grants.UnixSockets, grants.OptionalSockets)
	for _, p := range sandbox.DedupePaths(paths) {
		allowed := slices.Contains(cfg.UnixSockets, p)
		if !state.Policy.Enabled {
			allowed = len(cfg.Deny) == 0 && (allowed || slices.Contains(grants.PreselectedSockets, p))
		}
		m.sockets = append(m.sockets, sandboxSocket{path: p, allowed: allowed})
	}
	m.hitTargets, m.buttonHit = nil, nil
	m.setFocus(0)
}

func (m *Sandbox) entryDefaults(cfg sandbox.Config) sandbox.Config {
	loaded := m.com.Config()
	if loaded == nil {
		return cfg
	}
	if loaded.Options != nil && loaded.Options.DataDirectory != "" {
		cfg.ReadWrite = sandbox.DedupePaths(slices.Concat(cfg.ReadWrite, []string{loaded.Options.DataDirectory}))
	}
	if loaded.Permissions != nil {
		m.hasRuleGrants = loaded.Permissions.AddSandboxGrants(&cfg, m.com.Workspace.WorkingDir())
	}
	cfg.Deny = sandbox.DedupePaths(slices.Concat(cfg.Deny, loaded.SandboxDeny))
	return cfg
}

// NOTE: Keep edits, but never reuse a previous confirmation.
func (m *Sandbox) ChangeBlocked(reason string) {
	m.stage, m.problem = sandboxStageForm, reason
}

// ChangeFailed keeps correctable edits, but never moves a draft to a
// different generation or retries a failed switch without another review.
func (m *Sandbox) ChangeFailed(state shim.State, err error) {
	if state.Generation != m.state.Generation || state.Phase != m.state.Phase {
		m.SetState(state, m.grants)
	}
	m.state, m.stage = state, sandboxStageForm
	m.problem = err.Error()
	if state.Failure != "" && !strings.Contains(m.problem, state.Failure) {
		m.problem = state.Failure + ": " + m.problem
	}
}

// ID implements [Dialog].
func (m *Sandbox) ID() string {
	return SandboxID
}

// focusTarget maps a flat focus index to the logical control it
// refers to. Each row contributes sandboxColCount stops (input,
// toggle, remove); the add button and the network toggle are one stop
// each, followed by one stop per socket, then apply and optionally exit.
// col is only meaningful when area == sandboxFocusRow, and row
// doubles as the socket index when area == sandboxFocusSocket; for the
// other areas both are 0 or -1, so callers must check area before
// comparing them.
func (m *Sandbox) focusTarget(i int) (area sandboxFocusArea, row int, col sandboxCol) {
	n := len(m.rows) * sandboxColCount
	switch {
	case i < n:
		return sandboxFocusRow, i / sandboxColCount, sandboxCol(i % sandboxColCount)
	case i == n:
		return sandboxFocusAdd, -1, 0
	case i == n+1:
		return sandboxFocusNetwork, -1, 0
	case i < n+2+len(m.sockets):
		return sandboxFocusSocket, i - n - 2, 0
	case i == n+2+len(m.sockets):
		return sandboxFocusContinue, -1, 0
	default:
		return sandboxFocusExit, -1, 0
	}
}

// stopCount is the number of focus stops the form currently has.
func (m *Sandbox) stopCount() int {
	n := len(m.rows)*sandboxColCount + 3 + len(m.sockets)
	if m.canExit() {
		n++
	}
	return n
}

func (m *Sandbox) canExit() bool {
	return m.state.Policy.Enabled || m.state.Phase == shim.Unavailable
}

// socketStop is the flat focus index of the idx-th socket choice.
func (m *Sandbox) socketStop(idx int) int {
	return len(m.rows)*sandboxColCount + 2 + idx
}

// isFocused reports whether the given control currently has focus. For
// sandboxFocusSocket, row is the socket index.
func (m *Sandbox) isFocused(area sandboxFocusArea, row int, col sandboxCol) bool {
	curArea, curRow, curCol := m.focusTarget(m.focused)
	if curArea != area {
		return false
	}
	switch area {
	case sandboxFocusRow:
		return curRow == row && curCol == col
	case sandboxFocusSocket:
		return curRow == row
	}
	return true
}

// setFocus moves focus to a flat stop index and resyncs input focus.
func (m *Sandbox) setFocus(newIndex int) {
	m.focused = newIndex
	m.syncFocus()
}

// syncFocus blurs every row input, clamps m.focused to the current
// stop count (which shrinks or grows as rows are added or removed),
// and focuses the input it now points at, if any. It also asks the
// next Draw to scroll the focused line into view.
func (m *Sandbox) syncFocus() {
	m.followFocus = true
	// NOTE: A blurred row shows the head of its path; the focused one
	// puts the cursor at the end, so editing starts where typing lands.
	for i := range m.rows {
		m.rows[i].input.Blur()
		m.rows[i].input.CursorStart()
	}
	n := m.stopCount()
	m.focused = ((m.focused % n) + n) % n
	if area, row, col := m.focusTarget(m.focused); area == sandboxFocusRow && col == sandboxColInput {
		m.rows[row].input.Focus()
		m.rows[row].input.CursorEnd()
	}
}

// addRow appends a blank, read-write row and focuses its input.
func (m *Sandbox) addRow() {
	m.rows = append(m.rows, newSandboxRow(m.com.Styles, "", sandboxDirRW))
	m.setFocus((len(m.rows) - 1) * sandboxColCount)
}

// removeRow deletes the row at idx and resyncs focus.
func (m *Sandbox) removeRow(idx int) {
	if idx < 0 || idx >= len(m.rows) {
		return
	}
	m.rows = slices.Delete(m.rows, idx, idx+1)
	m.syncFocus()
}

// activateFocused performs whatever action the currently focused
// control represents: changing a row's access,
// removing a row, adding one, flipping the network toggle, or
// submitting the form.
func (m *Sandbox) activateFocused() {
	area, row, col := m.focusTarget(m.focused)
	switch area {
	case sandboxFocusRow:
		switch col {
		case sandboxColToggle:
			m.rows[row].cycleAccess()
		case sandboxColRemove:
			m.removeRow(row)
		}
	case sandboxFocusAdd:
		m.addRow()
	case sandboxFocusNetwork:
		m.allowNetwork = !m.allowNetwork
	case sandboxFocusSocket:
		m.sockets[row].allowed = !m.sockets[row].allowed
	case sandboxFocusContinue:
		m.submit()
	case sandboxFocusExit:
		m.reviewPolicy(sandbox.Policy{})
	}
}

func (m *Sandbox) submit() {
	m.reviewPolicy(sandbox.Policy{Enabled: true, Config: m.config()})
}

// Freeze the request before displaying it. Repeated Enter must not approve.
func (m *Sandbox) reviewPolicy(policy sandbox.Policy) {
	m.review = ActionChangeSandbox{ExpectedGeneration: m.state.Generation, Policy: policy}
	m.stage = sandboxStageConfirm
	m.selectedNo = true
	m.confirmOffset, m.confirmHeight = 0, 0
	m.buttonHit = nil
}

func (m *Sandbox) confirm() Action {
	if m.selectedNo {
		return ActionClose{}
	}
	if m.confirmHeight == 0 {
		return nil // No review was visible.
	}
	m.stage = sandboxStageSwitching
	return m.review
}

// rowsLineCount is the number of lines in the scrollable rows block:
// one per path row, plus the add button.
func (m *Sandbox) rowsLineCount() int {
	return len(m.rows) + 1
}

// focusedRowsLine is the line of the rows block the focus sits on, or
// -1 when focus is on a control outside the block.
func (m *Sandbox) focusedRowsLine() int {
	switch area, row, _ := m.focusTarget(m.focused); area {
	case sandboxFocusRow:
		return row
	case sandboxFocusAdd:
		return len(m.rows)
	}
	return -1
}

// lineVisible reports whether a line of the rows block is inside the
// scrolled viewport.
func (m *Sandbox) lineVisible(line int) bool {
	return line >= m.rowsOffset && line < m.rowsOffset+m.rowsHeight
}

// layoutRowsViewport records the viewport height for the rows block,
// scrolls the focused line into view if focus asked for it, and clamps
// the offset to the content.
func (m *Sandbox) layoutRowsViewport(height int) {
	m.rowsHeight = height
	if m.followFocus {
		m.followFocus = false
		if line := m.focusedRowsLine(); line >= 0 {
			if line < m.rowsOffset {
				m.rowsOffset = line
			} else if line >= m.rowsOffset+height {
				m.rowsOffset = line - height + 1
			}
		}
	}
	m.rowsOffset = min(max(0, m.rowsOffset), max(0, m.rowsLineCount()-height))
}

// hitTest returns the index into m.hitTargets whose rect contains
// (x, y), or -1 if none does.
func (m *Sandbox) hitTest(x, y int) int {
	pt := image.Pt(x, y)
	for i, tgt := range m.hitTargets {
		if pt.In(tgt.rect) {
			return i
		}
	}
	return -1
}

// handleFormClick dispatches a left-click at absolute screen
// coordinates (x, y) to whatever control it landed on.
func (m *Sandbox) handleFormClick(x, y int) {
	idx := m.hitTest(x, y)
	if idx < 0 {
		return
	}
	tgt := m.hitTargets[idx]
	switch tgt.area {
	case sandboxFocusRow:
		m.setFocus(tgt.row*sandboxColCount + int(tgt.col))
	case sandboxFocusAdd:
		m.setFocus(len(m.rows) * sandboxColCount)
	case sandboxFocusNetwork:
		m.setFocus(len(m.rows)*sandboxColCount + 1)
	case sandboxFocusSocket:
		m.setFocus(m.socketStop(tgt.row))
	case sandboxFocusContinue:
		m.setFocus(len(m.rows)*sandboxColCount + 2 + len(m.sockets))
	case sandboxFocusExit:
		m.setFocus(m.stopCount() - 1)
	}
	m.activateFocused()
}

// config parses the form fields into a [sandbox.Config].
func (m *Sandbox) config() sandbox.Config {
	cfg := sandbox.Config{AllowNetwork: m.allowNetwork}
	for _, s := range m.sockets {
		if s.allowed {
			cfg.UnixSockets = append(cfg.UnixSockets, s.path)
		}
	}
	for _, row := range m.rows {
		p := row.input.Value()
		if row.originalPath != "" && p == strconv.Quote(row.originalPath) {
			p = row.originalPath
		}
		if strings.TrimSpace(p) == "" {
			continue
		}
		switch row.access {
		case sandboxDirRW:
			cfg.ReadWrite = append(cfg.ReadWrite, p)
		case sandboxDirRO:
			cfg.ReadOnly = append(cfg.ReadOnly, p)
		case sandboxFileRW:
			cfg.ReadWriteFiles = append(cfg.ReadWriteFiles, p)
		case sandboxFileRO:
			cfg.ReadOnlyFiles = append(cfg.ReadOnlyFiles, p)
		case sandboxDeny:
			cfg.Deny = append(cfg.Deny, p)
		}
	}
	return cfg
}

// HandleMsg implements [Dialog].
func (m *Sandbox) HandleMsg(msg tea.Msg) Action {
	if m.stage == sandboxStageSwitching {
		return nil
	}
	if m.stage == sandboxStageLoading || !m.state.Switchable || m.state.Phase == shim.Switching {
		if k, ok := msg.(tea.KeyPressMsg); ok && key.Matches(k, m.keyMap.Close) {
			return ActionClose{}
		}
		return nil
	}
	switch m.stage {
	case sandboxStageConfirm:
		return m.handleConfirmMsg(msg)
	default:
		return m.handleFormMsg(msg)
	}
}

func (m *Sandbox) handleFormMsg(msg tea.Msg) Action {
	area, row, col := m.focusTarget(m.focused)
	onInput := area == sandboxFocusRow && col == sandboxColInput

	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		m.followFocus = true
		switch {
		case key.Matches(msg, m.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, m.keyMap.Next):
			m.setFocus(m.focused + 1)
		case key.Matches(msg, m.keyMap.Previous):
			m.setFocus(m.focused - 1)
		case !onInput && key.Matches(msg, m.keyMap.Toggle):
			m.activateFocused()
		default:
			if onInput {
				var cmd tea.Cmd
				m.rows[row].input, cmd = m.rows[row].input.Update(msg)
				if cmd != nil {
					return ActionCmd{cmd}
				}
			}
		}
	case tea.PasteMsg:
		m.followFocus = true
		if onInput {
			var cmd tea.Cmd
			m.rows[row].input, cmd = m.rows[row].input.Update(msg)
			if cmd != nil {
				return ActionCmd{cmd}
			}
		}
	case tea.MouseClickMsg:
		if msg.Button == uv.MouseLeft {
			m.handleFormClick(msg.X, msg.Y)
		}
	case tea.MouseMotionMsg:
		m.hoverX, m.hoverY = msg.X, msg.Y
	case common.CoalescedWheelMsg:
		m.rowsOffset += int(msg.DeltaY)
	}
	return nil
}

func (m *Sandbox) handleConfirmMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, m.keyMap.Close):
			return ActionClose{}
		case !msg.IsRepeat && key.Matches(msg, m.keyMap.LeftRight):
			m.selectedNo = !m.selectedNo
		case !msg.IsRepeat && key.Matches(msg, m.keyMap.EnterSpace):
			return m.confirm()
		case key.Matches(msg, m.keyMap.ScrollUp):
			m.confirmOffset--
		case key.Matches(msg, m.keyMap.ScrollDown):
			m.confirmOffset++
		case key.Matches(msg, m.keyMap.PageUp):
			m.confirmOffset -= max(1, m.confirmHeight)
		case key.Matches(msg, m.keyMap.PageDown):
			m.confirmOffset += max(1, m.confirmHeight)
		}
	case tea.MouseClickMsg:
		if msg.Button == uv.MouseLeft {
			if idx := common.HitButtonIndex(m.buttonHit, msg.X, msg.Y); idx >= 0 {
				m.selectedNo = idx == 1
				return m.confirm()
			}
		}
	case tea.MouseMotionMsg:
		m.hoverX, m.hoverY = msg.X, msg.Y
	case common.CoalescedWheelMsg:
		m.confirmOffset += int(msg.DeltaY)
	}
	return nil
}

// Draw implements [Dialog].
func (m *Sandbox) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	switch {
	case m.stage == sandboxStageLoading:
		return m.drawNotice(scr, area, "Loading sandbox policy…")
	case m.stage == sandboxStageSwitching:
		return m.drawNotice(scr, area, "Changing sandbox policy…")
	case m.state.Phase == shim.Switching:
		return m.drawNotice(scr, area, "Worker is switching. Close and retry shortly.")
	case !m.state.Switchable:
		return m.drawNotice(scr, area, "Sandbox changes are unavailable. "+ansi.Strip(m.problem))
	case m.stage == sandboxStageConfirm:
		return m.drawConfirm(scr, area)
	default:
		return m.drawForm(scr, area)
	}
}

func (m *Sandbox) drawNotice(scr uv.Screen, area uv.Rectangle, text string) *tea.Cursor {
	metrics := m.frame.Measure(area)
	m.frame.SetTitle("Sandbox", "")
	return m.frame.Draw(scr, area, m.frame.Render(metrics, []string{text}, ""), nil)
}

func (m *Sandbox) policyTitle() string {
	mode := "off"
	if m.state.Policy.Enabled {
		mode = "on"
	}
	if m.state.Phase == shim.Unavailable {
		mode += " · worker unavailable"
	} else if backend := m.state.Status.Backend; backend != "" {
		mode += " · " + backend
	}
	return "Sandbox policy: " + mode
}

func (m *Sandbox) drawForm(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	m.metrics = m.frame.Measure(area)
	t := m.com.Styles
	m.frame.SetTitle(m.policyTitle(), m.generationInfo(m.state.Generation))
	innerWidth := max(1, m.metrics.ContentWidth-2)

	rowLeftPad := t.Dialog.InputPrompt.GetMarginLeft()
	dialogStyle := t.Dialog.View.Width(m.metrics.Width)
	helpView := m.frame.RenderHelp(&m.help, m, m.metrics.ContentWidth)

	sectionWidth := innerWidth
	section := func(title string, info ...string) string {
		return strings.Repeat(" ", rowLeftPad) + common.Section(t, title, sectionWidth, info...)
	}

	// NOTE: The tail is everything between the rows block and the
	// continue button. Its targets are relative to its first line, and
	// hover is an index into them: 0 is the network toggle, the rest are
	// the sockets. Each toggle sits on its section's heading line, since
	// the path rows get whatever height is left and a short terminal
	// cannot afford a heading plus a line per setting.
	buildTail := func(hover int) (string, []sandboxHitTarget) {
		networkLine, networkTarget := m.networkView(rowLeftPad, sectionWidth, hover == 0)
		lines := []string{networkLine}
		targets := []sandboxHitTarget{networkTarget}
		if len(m.sockets) > 0 {
			lines = append(lines, section("Container access"))
			socketLines, socketTargets := m.socketsView(rowLeftPad, sectionWidth, hover-1)
			for _, tgt := range socketTargets {
				tgt.rect = tgt.rect.Add(image.Pt(0, len(lines)))
				targets = append(targets, tgt)
			}
			lines = append(lines, socketLines)
		}
		return strings.Join(lines, "\n"), targets
	}
	tail, tailTargets := buildTail(-1)
	continueBlock, actionTargets := m.actionsView(rowLeftPad, -1)

	head := section("Filesystem", "Access")
	if m.problem != "" {
		problem := strings.Join(strings.Fields(ansi.Strip(m.problem)), " ")
		warning := t.Dialog.WarningText.PaddingLeft(rowLeftPad).Width(m.metrics.ContentWidth)
		head = warning.Render(ansi.Truncate(problem, 2*innerWidth, "…")) + "\n" + head
	}
	linesBeforeRows := titleContentHeight + t.Dialog.Title.GetVerticalFrameSize() + lipgloss.Height(head)

	// Everything except the rows block is fixed height; the rows block
	// gets whatever the frame has left and scrolls past that.
	chromeHeight := linesBeforeRows + lipgloss.Height(tail) + 1 + // +1 for the blank line above continue
		lipgloss.Height(continueBlock) + lipgloss.Height(helpView)
	m.layoutRowsViewport(min(m.rowsLineCount(), max(1, m.metrics.ContentHeight-chromeHeight)))

	toggleWidth := lipgloss.Width(common.Button(t, common.ButtonOpts{Text: "File RW", Padding: 1, UnderlineIndex: -1}))
	removeWidth := lipgloss.Width(common.Button(t, common.ButtonOpts{Text: "-", Padding: 1, UnderlineIndex: -1}))
	const rowGaps = 2   // one space between input/toggle and toggle/remove
	const cursorPad = 1 // room for the cursor past the last character
	scrollbarWidth := 0
	if m.rowsLineCount() > m.rowsHeight {
		scrollbarWidth = 1
	}
	inputWidth := max(0, innerWidth-rowLeftPad-toggleWidth-removeWidth-rowGaps-cursorPad-scrollbarWidth)
	for i := range m.rows {
		setInputWidth(&m.rows[i].input, inputWidth)
	}

	assemble := func(rowsBlock, tail, continueBlock string) string {
		return m.frame.Render(m.metrics, []string{head, rowsBlock, tail, "\n" + continueBlock}, helpView)
	}

	rowsBlock, rowTargets := m.rowsView(rowLeftPad, -1)
	view := assemble(rowsBlock, tail, continueBlock)
	vw, vh := lipgloss.Size(view)
	center := common.CenterRect(area, min(vw, area.Dx()), min(vh, area.Dy()))
	originX := center.Min.X + dialogStyle.GetBorderLeftSize() + dialogStyle.GetPaddingLeft() + dialogStyle.GetMarginLeft()
	originY := center.Min.Y + dialogStyle.GetBorderTopSize() + dialogStyle.GetPaddingTop() + dialogStyle.GetMarginTop()
	linesBeforeTail := linesBeforeRows + lipgloss.Height(rowsBlock)
	linesBeforeContinue := linesBeforeTail + lipgloss.Height(tail) + 1 // +1 for the blank line above continue

	m.hitTargets = m.hitTargets[:0]
	for _, tgt := range rowTargets {
		tgt.rect = tgt.rect.Add(image.Pt(originX, originY+linesBeforeRows))
		m.hitTargets = append(m.hitTargets, tgt)
	}
	for _, tgt := range tailTargets {
		tgt.rect = tgt.rect.Add(image.Pt(originX, originY+linesBeforeTail))
		m.hitTargets = append(m.hitTargets, tgt)
	}
	for _, tgt := range actionTargets {
		tgt.rect = tgt.rect.Add(image.Pt(originX, originY+linesBeforeContinue))
		m.hitTargets = append(m.hitTargets, tgt)
	}

	// Re-render with hover styling if the mouse sits over a row, a
	// toggle, or the continue button. Hover never changes a target's
	// size, so the geometry above still holds after this second pass.
	switch hovered := m.hitTest(m.hoverX, m.hoverY); {
	case hovered >= 0 && hovered < len(rowTargets):
		hoveredRows, _ := m.rowsView(rowLeftPad, hovered)
		view = assemble(hoveredRows, tail, continueBlock)
	case hovered >= len(rowTargets) && hovered < len(rowTargets)+len(tailTargets):
		hoveredTail, _ := buildTail(hovered - len(rowTargets))
		view = assemble(rowsBlock, hoveredTail, continueBlock)
	case hovered >= 0:
		hoveredContinue, _ := m.actionsView(rowLeftPad, hovered-len(rowTargets)-len(tailTargets))
		view = assemble(rowsBlock, tail, hoveredContinue)
	}

	var cur *tea.Cursor
	if focusArea, row, col := m.focusTarget(m.focused); focusArea == sandboxFocusRow && col == sandboxColInput && m.lineVisible(row) {
		cur = m.rows[row].input.Cursor()
		if cur != nil {
			// textinput.Cursor() offsets X by rune count, not display width;
			// correct for double-width runes (CJK).
			value := []rune(m.rows[row].input.Value())
			n := m.rows[row].input.Position()
			cur.X += lipgloss.Width(string(value[:n])) - n

			cur.X += rowLeftPad + dialogStyle.GetBorderLeftSize() + dialogStyle.GetPaddingLeft() + dialogStyle.GetMarginLeft()
			cur.Y += dialogStyle.GetBorderTopSize() + dialogStyle.GetPaddingTop() + dialogStyle.GetMarginTop()
			cur.Y += linesBeforeRows + row - m.rowsOffset
		}
	}

	return m.frame.Draw(scr, area, view, cur)
}

// rowsView renders the visible window of the filesystem-access rows
// and the add-row button, with a scrollbar beside it when the block
// overflows. It returns the block as a string plus the clickable
// regions within it, relative to the block's own top-left corner: X in
// columns from the block's left edge (already including the left inset
// shared with the section labels), Y in lines from the block's first
// visible line. Lines scrolled out of view have no targets. hoverIdx
// is the index (into the returned targets, in the same order they are
// appended here) of the target to render hovered, or -1.
func (m *Sandbox) rowsView(rowLeftPad, hoverIdx int) (string, []sandboxHitTarget) {
	t := m.com.Styles
	lines := make([]string, 0, len(m.rows)+1)
	targets := make([]sandboxHitTarget, 0, len(m.rows)*sandboxColCount+1)
	pad := strings.Repeat(" ", rowLeftPad)

	for i, row := range m.rows {
		if !m.lineVisible(i) {
			continue
		}
		y := i - m.rowsOffset
		inputView := row.input.View()

		toggleText := lipgloss.PlaceHorizontal(len("File RW"), lipgloss.Center, sandboxAccessLabels[row.access])
		base := len(targets)
		toggle := common.Button(t, common.ButtonOpts{
			Text:           toggleText,
			Padding:        1,
			UnderlineIndex: -1,
			Selected:       m.isFocused(sandboxFocusRow, i, sandboxColToggle),
			Hovered:        hoverIdx == base+1,
		})
		remove := common.Button(t, common.ButtonOpts{
			Text:           "-",
			Padding:        1,
			UnderlineIndex: -1,
			Negative:       true,
			Selected:       m.isFocused(sandboxFocusRow, i, sandboxColRemove),
			Hovered:        hoverIdx == base+2,
		})

		inputX := rowLeftPad
		toggleX := inputX + lipgloss.Width(inputView) + 1
		removeX := toggleX + lipgloss.Width(toggle) + 1

		targets = append(
			targets,
			sandboxHitTarget{
				rect: image.Rect(inputX, y, inputX+lipgloss.Width(inputView), y+1),
				area: sandboxFocusRow, row: i, col: sandboxColInput,
			},
			sandboxHitTarget{
				rect: image.Rect(toggleX, y, toggleX+lipgloss.Width(toggle), y+1),
				area: sandboxFocusRow, row: i, col: sandboxColToggle,
			},
			sandboxHitTarget{
				rect: image.Rect(removeX, y, removeX+lipgloss.Width(remove), y+1),
				area: sandboxFocusRow, row: i, col: sandboxColRemove,
			},
		)

		lines = append(lines, pad+inputView+" "+toggle+" "+remove)
	}

	addIdx := len(targets)
	if m.lineVisible(len(m.rows)) {
		addBtn := common.Button(t, common.ButtonOpts{
			Text:           "+ Add Path",
			UnderlineIndex: -1,
			Selected:       m.isFocused(sandboxFocusAdd, -1, 0),
			Hovered:        hoverIdx == addIdx,
		})
		y := len(m.rows) - m.rowsOffset
		targets = append(targets, sandboxHitTarget{
			rect: image.Rect(rowLeftPad, y, rowLeftPad+lipgloss.Width(addBtn), y+1),
			area: sandboxFocusAdd,
		})
		lines = append(lines, pad+addBtn)
	}

	block := strings.Join(lines, "\n")
	if m.rowsLineCount() > m.rowsHeight {
		// NOTE: Lines vary in width, so pad them to a common width or the
		// scrollbar would hug the widest line instead of the dialog edge.
		blockWidth := m.metrics.ContentWidth - 1
		for i, line := range lines {
			lines[i] = line + strings.Repeat(" ", max(0, blockWidth-lipgloss.Width(line)))
		}
		block = joinScrollbar(t, strings.Join(lines, "\n"), len(lines), m.rowsLineCount(), m.rowsHeight, m.rowsOffset)
	}
	return block, targets
}

// headingRow renders a section heading, a rule, and a control or note
// flush right. width is the space after the left inset. When the right
// side would crowd the rule below a few cells it is truncated instead.
func (m *Sandbox) headingRow(rowLeftPad, width int, title, right string) string {
	return headingRow(m.com.Styles, rowLeftPad, width, title, right)
}

// toggleRow renders one setting as a label on the left and a toggle
// button flush right. width is the space after the left inset. The returned
// target spans the whole line and is relative to it.
func (m *Sandbox) toggleRow(rowLeftPad, width int, label string, labelStyle lipgloss.Style, btn common.ButtonOpts) (string, sandboxHitTarget) {
	line, rect := toggleRow(m.com.Styles, rowLeftPad, width, label, labelStyle, btn)
	return line, sandboxHitTarget{rect: rect}
}

// networkView renders the network toggle on its own section heading, as
// one clickable line.
func (m *Sandbox) networkView(rowLeftPad, width int, hovered bool) (string, sandboxHitTarget) {
	status := "Blocked"
	if m.allowNetwork {
		status = "Allowed"
	}
	button := common.Button(m.com.Styles, common.ButtonOpts{
		Text:           status,
		Padding:        1,
		UnderlineIndex: -1,
		Selected:       m.isFocused(sandboxFocusNetwork, -1, 0),
		Hovered:        hovered,
	})
	line := m.headingRow(rowLeftPad, width, "Network", button)
	return line, sandboxHitTarget{
		rect: image.Rect(rowLeftPad, 0, lipgloss.Width(line), 1),
		area: sandboxFocusNetwork,
	}
}

// socketsView renders one toggle line per detected container daemon
// socket. A socket that is let through is drawn in the warning color so
// it stands out from the blocked ones. The targets are relative to the
// block's first line, and their row field is the socket index. hoverIdx
// is the socket drawn hovered, or -1.
func (m *Sandbox) socketsView(rowLeftPad, width, hoverIdx int) (string, []sandboxHitTarget) {
	t := m.com.Styles
	lines := make([]string, 0, len(m.sockets))
	targets := make([]sandboxHitTarget, 0, len(m.sockets))

	for i, s := range m.sockets {
		labelStyle, status := t.Dialog.SecondaryText.UnsetPadding(), "Blocked"
		if s.allowed {
			labelStyle, status = t.Dialog.WarningText, "Allowed"
		}
		line, target := m.toggleRow(rowLeftPad, width, strconv.Quote(s.path), labelStyle, common.ButtonOpts{
			Text:     status,
			Selected: m.isFocused(sandboxFocusSocket, i, 0),
			Hovered:  hoverIdx == i,
		})
		target.area = sandboxFocusSocket
		target.row = i
		target.rect = target.rect.Add(image.Pt(0, i))
		targets = append(targets, target)
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), targets
}

func (m *Sandbox) actionLabel(enabled bool) string {
	if !enabled {
		if !m.state.Policy.Enabled {
			return "Start without sandbox"
		}
		return leaveSandboxLabel
	}
	if m.state.Policy.Enabled {
		return "Apply changes"
	}
	return enterSandboxLabel
}

func (m *Sandbox) actionsView(rowLeftPad, hovered int) (string, []sandboxHitTarget) {
	line := strings.Repeat(" ", rowLeftPad)
	var targets []sandboxHitTarget
	add := func(area sandboxFocusArea) {
		btn := common.Button(m.com.Styles, common.ButtonOpts{
			Text:           m.actionLabel(area == sandboxFocusContinue),
			UnderlineIndex: -1,
			Selected:       m.isFocused(area, -1, 0),
			Hovered:        hovered == len(targets),
			Negative:       area == sandboxFocusExit,
		})
		x := lipgloss.Width(line)
		targets = append(targets, sandboxHitTarget{area: area, rect: image.Rect(x, 0, x+lipgloss.Width(btn), 1)})
		line += btn
	}
	add(sandboxFocusContinue)
	if m.canExit() {
		line += " "
		add(sandboxFocusExit)
	}
	return line, targets
}

func (m *Sandbox) generationInfo(generation uint64) string {
	return m.com.Styles.Dialog.SecondaryText.UnsetPadding().Render(fmt.Sprintf("generation %d", generation))
}

func (m *Sandbox) drawConfirm(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	metrics := m.confirmFrame.Measure(area)
	t := m.com.Styles
	policy := m.review.Policy
	label := m.actionLabel(policy.Enabled)
	buttonOpts := []common.ButtonOpts{
		{Text: label, Selected: !m.selectedNo, Negative: !policy.Enabled, UnderlineIndex: -1},
		{Text: "Cancel", Selected: m.selectedNo, UnderlineIndex: -1},
	}
	if hovered := common.HitButtonIndex(m.buttonHit, m.hoverX, m.hoverY); hovered >= 0 {
		buttonOpts[hovered].Hovered = true
	}
	buttons := common.ButtonGroup(t, buttonOpts, " ")

	width := metrics.ContentWidth
	m.confirmFrame.SetTitle(label+"?", m.generationInfo(m.review.ExpectedGeneration))
	header := t.Dialog.SecondaryText.Width(width).Render("The worker and its MCP and LSP servers will restart.")
	warning := t.Dialog.WarningText.Padding(0, 1).Width(width)
	if !policy.Enabled {
		header += "\n" + warning.Render("The new worker will run without sandbox restrictions.")
	} else if m.hasRuleGrants {
		header += "\n" + warning.Render("Check the paths added by workspace permission rules.")
	}
	if runtime.GOOS == "darwin" {
		header += "\n" + warning.Render("Detached services may retain privileges on macOS.")
	}
	titleHeight := titleContentHeight + t.Dialog.Title.GetVerticalFrameSize()
	footerHeight := 1 + t.Dialog.HelpView.GetVerticalFrameSize()
	fixedHeight := titleHeight + lipgloss.Height(header) + lipgloss.Height(buttons) + footerHeight
	if width < lipgloss.Width(buttons) || metrics.ContentHeight <= fixedHeight {
		m.buttonHit, m.confirmHeight = nil, 0
		return m.drawNotice(scr, area, "Enlarge the terminal to review this change, or press Esc to cancel.")
	}

	var sections []string
	if policy.Enabled {
		sections = append(sections, m.policyView("New policy", policy.Config, width-2))
	}
	if m.state.Policy.Enabled {
		sections = append(sections, m.policyView("Current policy", m.state.Policy.Config, width-2))
	}
	lines := strings.Split(strings.Join(sections, "\n\n"), "\n")
	available := metrics.ContentHeight - fixedHeight
	if available >= len(lines)+2 {
		header += "\n"
		buttons = "\n" + buttons
		available -= 2
	}
	m.confirmHeight = min(len(lines), available)
	m.confirmOffset = min(max(0, m.confirmOffset), len(lines)-m.confirmHeight)
	visible := lines[m.confirmOffset : m.confirmOffset+m.confirmHeight]
	paths := lipgloss.NewStyle().Width(width - 1).Render(strings.Join(visible, "\n"))
	paths = m.confirmFrame.JoinScrollbar(paths, m.confirmHeight, len(lines), m.confirmHeight, m.confirmOffset)
	parts := []string{header, paths, lipgloss.PlaceHorizontal(width, lipgloss.Center, buttons)}
	m.keyMap.ScrollUp.SetEnabled(len(lines) > m.confirmHeight)
	footer := m.confirmFrame.RenderHelp(&m.help, m, width)
	view := m.confirmFrame.Render(metrics, parts, footer)

	vw, vh := lipgloss.Size(view)
	center := common.CenterRect(area, vw, vh)
	x := center.Min.X + t.Dialog.View.GetBorderLeftSize() + t.Dialog.View.GetPaddingLeft() + (width-lipgloss.Width(buttons))/2
	y := center.Max.Y - t.Dialog.View.GetBorderBottomSize() - t.Dialog.View.GetPaddingBottom() - footerHeight - 1
	m.buttonHit = common.ButtonHitCompositor(t, buttonOpts, " ", x, y)
	return m.confirmFrame.Draw(scr, area, view, nil)
}

func (m *Sandbox) policyView(title string, cfg sandbox.Config, width int) string {
	t := m.com.Styles
	network := "blocked"
	if cfg.AllowNetwork {
		network = "allowed"
	}
	note := "Network: " + network + " for shell commands"
	heading := " " + common.Section(t, title, width, note)
	if lipgloss.Width(title)+lipgloss.Width(note)+3 > width {
		heading = " " + common.Section(t, title, width) + "\n" + t.Dialog.PrimaryText.Bold(false).Width(width+1).Render(note)
	}
	lines := []string{heading}
	warning := t.Dialog.WarningText.PaddingLeft(1).Width(width + 1)
	if runtime.GOOS != "windows" && !cfg.HasGrants() {
		lines = append(lines, warning.Render("No allowlist: paths outside Deny keep their existing access."))
	}
	add := func(label string, paths []string, style lipgloss.Style) {
		if len(paths) == 0 {
			return
		}
		count := t.Dialog.SecondaryText.UnsetPadding().Render(fmt.Sprintf(" (%d)", len(paths)))
		lines = append(lines, " "+ansi.Hardwrap(style.Render(label)+count, width, true))
		for _, path := range paths {
			// NOTE: Keep escapes and boundary spaces unambiguous during review.
			if quoted := strconv.Quote(path); quoted != `"`+path+`"` || strings.TrimSpace(path) != path {
				path = quoted
			}
			wrapped := ansi.Hardwrap(path, width-3, true)
			lines = append(lines, lipgloss.NewStyle().PaddingLeft(4).Render(wrapped))
		}
	}
	add("Read-write directories", cfg.ReadWrite, t.Dialog.TitleText)
	add("Read-only directories", cfg.ReadOnly, t.Dialog.TitleText)
	add("Read-write files", cfg.ReadWriteFiles, t.Dialog.TitleText)
	add("Read-only files", cfg.ReadOnlyFiles, t.Dialog.TitleText)
	add("Deny", cfg.Deny, t.Dialog.TitleError)
	add("Unix sockets", cfg.UnixSockets, t.Dialog.TitleText)
	if len(cfg.UnixSockets) > 0 {
		lines = append(lines, warning.Render("Container sockets can grant access to the entire host."))
	}
	return strings.Join(lines, "\n")
}

// ShortHelp implements [help.KeyMap].
func (m *Sandbox) ShortHelp() []key.Binding {
	if m.stage == sandboxStageConfirm {
		return []key.Binding{m.keyMap.LeftRight, m.keyMap.EnterSpace, m.keyMap.ScrollUp, m.keyMap.Close}
	}
	return []key.Binding{m.keyMap.Next, m.keyMap.Toggle, m.keyMap.Close}
}

// FullHelp implements [help.KeyMap].
func (m *Sandbox) FullHelp() [][]key.Binding {
	return [][]key.Binding{m.ShortHelp()}
}
