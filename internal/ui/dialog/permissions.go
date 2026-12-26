package dialog

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

// PermissionsID is the identifier for the permissions dialog.
const PermissionsID = "permissions"

type ProposalTranslatedMsg struct {
	RequestID   string
	Translation string
	Err         error
}

type proposalView string

const (
	proposalTranslating       proposalView = "translating…"
	proposalTranslated        proposalView = "translated"
	proposalOriginal          proposalView = "original"
	proposalTranslationFailed proposalView = "translation failed, showing original"
)

// PermissionAction represents the user's response to a permission request.
type PermissionAction string

const (
	PermissionAllow           PermissionAction = "allow"
	PermissionAllowForSession PermissionAction = "allow_session"
	PermissionDeny            PermissionAction = "deny"
	// PermissionDenyWithReason is a dialog-local action: selecting it
	// switches the dialog into text-entry mode instead of resolving the
	// request. The response it eventually sends still carries
	// PermissionDeny, with the typed text riding on DenyReason.
	PermissionDenyWithReason PermissionAction = "deny_with_reason"
)

// Permissions dialog sizing constants.
const (
	// diffMaxWidth is the maximum width for diff views.
	diffMaxWidth = 180
	// diffSizeRatio is the size ratio for diff views relative to window.
	diffSizeRatio = 0.8
	// simpleMaxWidth is the maximum width for simple content dialogs.
	simpleMaxWidth = 100
	// simpleSizeRatio is the size ratio for simple content dialogs.
	simpleSizeRatio = 0.6
	// simpleHeightRatio is the height ratio for simple content dialogs.
	simpleHeightRatio = 0.5
	// splitModeMinWidth is the minimum width to enable split diff mode.
	splitModeMinWidth = 140
	// layoutSpacingLines is the number of empty lines used for layout spacing.
	layoutSpacingLines = 4
	// minWindowWidth is the minimum window width before forcing fullscreen.
	minWindowWidth = 77
	// minWindowHeight is the minimum window height before forcing fullscreen.
	minWindowHeight = 20
)

// Permissions represents a dialog for permission requests.
type Permissions struct {
	com          *common.Common
	workingDir   WorkingDirSource
	windowWidth  int // Terminal window dimensions.
	windowHeight int
	fullscreen   bool // true when dialog is fullscreen

	permission     permission.PermissionRequest
	selectedOption int // index into options()

	viewport      viewport.Model
	viewportDirty bool // true when viewport content needs to be re-rendered
	viewportWidth int

	proposalView proposalView
	translation  string

	// Diff view state.
	diffSplitMode        *bool // nil means use default based on width
	defaultDiffSplitMode bool  // default split mode based on width
	diffXOffset          int   // horizontal scroll offset for diff view
	unifiedDiffContent   string
	splitDiffContent     string

	// Mouse state for button hover/click. buttonHit is rebuilt on every
	// Draw at the buttons' actual screen position, since the dialog is
	// centered and that position isn't known until the frame is sized.
	hoverX, hoverY int
	buttonHit      *lipgloss.Compositor

	help   help.Model
	keyMap permissionsKeyMap

	// Deny-with-reason state. Selecting that option switches the
	// buttons row into a text input instead of resolving immediately.
	denyReasonMode  bool
	denyReasonInput textinput.Model
}

type permissionsKeyMap struct {
	Left             key.Binding
	Right            key.Binding
	Tab              key.Binding
	Select           key.Binding
	Allow            key.Binding
	AllowSession     key.Binding
	Deny             key.Binding
	DenyWithReason   key.Binding
	Close            key.Binding
	ToggleDiffMode   key.Binding
	ToggleLanguage   key.Binding
	ToggleFullscreen key.Binding
	ScrollUp         key.Binding
	ScrollDown       key.Binding
	ScrollLeft       key.Binding
	ScrollRight      key.Binding
	Choose           key.Binding
	Scroll           key.Binding
}

func defaultPermissionsKeyMap() permissionsKeyMap {
	return permissionsKeyMap{
		Left: key.NewBinding(
			key.WithKeys("left", "h"),
			key.WithHelp("←", "previous"),
		),
		Right: key.NewBinding(
			key.WithKeys("right", "l"),
			key.WithHelp("→", "next"),
		),
		Tab: key.NewBinding(
			key.WithKeys("tab"),
			key.WithHelp("tab", "next option"),
		),
		Select: key.NewBinding(
			key.WithKeys("enter", "ctrl+y"),
			key.WithHelp("enter", "confirm"),
		),
		Allow: key.NewBinding(
			key.WithKeys("a", "A", "ctrl+a"),
			key.WithHelp("a", "allow"),
		),
		AllowSession: key.NewBinding(
			key.WithKeys("s", "S", "ctrl+s"),
			key.WithHelp("s", "allow session"),
		),
		Deny: key.NewBinding(
			key.WithKeys("d", "D"),
			key.WithHelp("d", "deny"),
		),
		DenyWithReason: key.NewBinding(
			key.WithKeys("r", "R"),
			key.WithHelp("r", "deny with reason"),
		),
		Close: CloseKey,
		ToggleDiffMode: key.NewBinding(
			key.WithKeys("t"),
			key.WithHelp("t", "toggle diff view"),
		),
		ToggleLanguage: key.NewBinding(
			key.WithKeys("o"),
			key.WithHelp("o", "show original"),
		),
		ToggleFullscreen: key.NewBinding(
			key.WithKeys("f"),
			key.WithHelp("f", "toggle fullscreen"),
		),
		ScrollUp: key.NewBinding(
			key.WithKeys("shift+up", "K"),
			key.WithHelp("shift+↑", "scroll up"),
		),
		ScrollDown: key.NewBinding(
			key.WithKeys("shift+down", "J"),
			key.WithHelp("shift+↓", "scroll down"),
		),
		ScrollLeft: key.NewBinding(
			key.WithKeys("shift+left", "H"),
			key.WithHelp("shift+←", "scroll left"),
		),
		ScrollRight: key.NewBinding(
			key.WithKeys("shift+right", "L"),
			key.WithHelp("shift+→", "scroll right"),
		),
		Choose: key.NewBinding(
			key.WithKeys("left", "right"),
			key.WithHelp("←/→", "choose"),
		),
		Scroll: key.NewBinding(
			key.WithKeys("shift+left", "shift+down", "shift+up", "shift+right"),
			key.WithHelp("shift+←↓↑→", "scroll"),
		),
	}
}

var _ Dialog = (*Permissions)(nil)

// PermissionsOption configures the permissions dialog.
type PermissionsOption func(*Permissions)

// WithDiffMode sets the initial diff mode (split or unified).
func WithDiffMode(split bool) PermissionsOption {
	return func(p *Permissions) {
		p.diffSplitMode = &split
	}
}

// NewPermissions creates a new permissions dialog.
func NewPermissions(com *common.Common, workingDir WorkingDirSource, perm permission.PermissionRequest, opts ...PermissionsOption) *Permissions {
	h := help.New()
	h.Styles = com.Styles.DialogHelpStyles()

	km := defaultPermissionsKeyMap()

	// Configure viewport with matching keybindings.
	vp := viewport.New()
	vp.KeyMap = viewport.KeyMap{
		Up:    km.ScrollUp,
		Down:  km.ScrollDown,
		Left:  km.ScrollLeft,
		Right: km.ScrollRight,
		// Disable other viewport keys to avoid conflicts with dialog shortcuts.
		PageUp:       key.NewBinding(key.WithDisabled()),
		PageDown:     key.NewBinding(key.WithDisabled()),
		HalfPageUp:   key.NewBinding(key.WithDisabled()),
		HalfPageDown: key.NewBinding(key.WithDisabled()),
	}

	reasonInput := textinput.New()
	reasonInput.SetVirtualCursor(false)
	reasonInput.Prompt = "Reason: "
	reasonInput.Placeholder = "optional, press enter to submit"
	reasonInput.SetStyles(com.Styles.TextInput)

	p := &Permissions{
		com:             com,
		workingDir:      workingDir,
		permission:      perm,
		selectedOption:  0,
		viewport:        vp,
		hoverX:          -1,
		hoverY:          -1,
		help:            h,
		keyMap:          km,
		denyReasonInput: reasonInput,
	}
	// Diff-producing tools (Edit, Merge, etc.) default to fullscreen so the
	// user can review the whole change without an extra keypress.
	p.fullscreen = p.wantsRoomyFrame()

	for _, opt := range opts {
		opt(p)
	}

	return p
}

// Calculate usable content width (dialog border + horizontal padding).
func (p *Permissions) calculateContentWidth(width int) int {
	t := p.com.Styles
	const dialogHorizontalPadding = 2
	return width - t.Dialog.View.GetHorizontalFrameSize() - dialogHorizontalPadding
}

// ID implements [Dialog].
func (*Permissions) ID() string {
	return PermissionsID
}

// ToolCallID returns the tool call ID associated with this dialog's
// permission request.
func (p *Permissions) ToolCallID() string {
	return p.permission.ToolCallID
}

func (p *Permissions) RequestID() string {
	return p.permission.ID
}

func (p *Permissions) InitialCmd() tea.Cmd {
	id, translate := p.RequestID(), p.permission.Translation
	if translate == nil {
		return nil
	}
	p.proposalView = proposalTranslating
	return func() tea.Msg {
		text, err := translate()
		return ProposalTranslatedMsg{RequestID: id, Translation: text, Err: err}
	}
}

func (p *Permissions) SetTranslation(msg ProposalTranslatedMsg) {
	if msg.RequestID != p.RequestID() {
		return
	}
	p.viewportDirty = true
	if msg.Err != nil || msg.Translation == "" {
		p.proposalView = proposalTranslationFailed
		return
	}
	p.translation = msg.Translation
	p.proposalView = proposalTranslated
}

func (p *Permissions) canToggleLanguage() bool {
	return p.proposalView == proposalTranslated || p.proposalView == proposalOriginal
}

// HandleMsg implements [Dialog].
func (p *Permissions) HandleMsg(msg tea.Msg) Action {
	if p.denyReasonMode {
		return p.handleDenyReasonMsg(msg)
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, p.keyMap.Close):
			// Escape denies the permission request.
			return p.respond(PermissionDeny)
		case key.Matches(msg, p.keyMap.Right), key.Matches(msg, p.keyMap.Tab):
			n := len(p.options())
			p.selectedOption = (p.selectedOption + 1) % n
		case key.Matches(msg, p.keyMap.Left):
			// Add n-1 instead of subtracting 1 to avoid negative modulo.
			n := len(p.options())
			p.selectedOption = (p.selectedOption + n - 1) % n
		case key.Matches(msg, p.keyMap.Select):
			return p.selectCurrentOption()
		case key.Matches(msg, p.keyMap.Allow):
			return p.respond(PermissionAllow)
		case key.Matches(msg, p.keyMap.AllowSession):
			if p.allowForSessionOffered() {
				return p.respond(PermissionAllowForSession)
			}
		case key.Matches(msg, p.keyMap.Deny):
			return p.respond(PermissionDeny)
		case key.Matches(msg, p.keyMap.DenyWithReason):
			p.enterDenyReasonMode()
		case key.Matches(msg, p.keyMap.ToggleDiffMode):
			if p.hasDiffView() {
				newMode := !p.isSplitMode()
				p.diffSplitMode = &newMode
				p.viewportDirty = true
			}
		case key.Matches(msg, p.keyMap.ToggleLanguage) && p.canToggleLanguage():
			if p.proposalView == proposalTranslated {
				p.proposalView = proposalOriginal
			} else {
				p.proposalView = proposalTranslated
			}
			p.viewportDirty = true
		case key.Matches(msg, p.keyMap.ToggleFullscreen):
			if p.wantsRoomyFrame() {
				p.fullscreen = !p.fullscreen
			}
		case key.Matches(msg, p.keyMap.ScrollDown):
			p.viewport, _ = p.viewport.Update(msg)
		case key.Matches(msg, p.keyMap.ScrollUp):
			p.viewport, _ = p.viewport.Update(msg)
		case key.Matches(msg, p.keyMap.ScrollLeft):
			if p.hasDiffView() {
				p.scrollLeft()
			} else {
				p.viewport, _ = p.viewport.Update(msg)
			}
		case key.Matches(msg, p.keyMap.ScrollRight):
			if p.hasDiffView() {
				p.scrollRight()
			} else {
				p.viewport, _ = p.viewport.Update(msg)
			}
		}
	case tea.MouseClickMsg:
		if msg.Button == uv.MouseLeft {
			if idx := common.HitButtonIndex(p.buttonHit, msg.X, msg.Y); idx >= 0 {
				p.selectedOption = idx
				return p.selectOption(p.options()[idx].action)
			}
		}
	case tea.MouseMotionMsg:
		p.hoverX, p.hoverY = msg.X, msg.Y
	case common.CoalescedWheelMsg:
		if p.hasDiffView() {
			if msg.DeltaX < 0 {
				p.scrollLeft()
			} else if msg.DeltaX > 0 {
				p.scrollRight()
			} else {
				p.viewport, _ = p.viewport.Update(tea.MouseWheelMsg(msg.Mouse))
			}
		} else {
			p.viewport, _ = p.viewport.Update(tea.MouseWheelMsg(msg.Mouse))
		}
	default:
		// Pass unhandled keys to viewport for non-diff content scrolling.
		if !p.hasDiffView() {
			p.viewport, _ = p.viewport.Update(msg)
			p.viewportDirty = true
		}
	}

	return nil
}

func (p *Permissions) selectCurrentOption() tea.Msg {
	return p.selectOption(p.options()[p.selectedOption].action)
}

// selectOption resolves the request for every action except
// PermissionDenyWithReason, which instead switches the dialog into
// text-entry mode so the user can explain the denial before it sends.
func (p *Permissions) selectOption(action PermissionAction) tea.Msg {
	if action == PermissionDenyWithReason {
		p.enterDenyReasonMode()
		return nil
	}
	return p.respond(action)
}

// enterDenyReasonMode switches the buttons row into a single-line text
// input so the user can explain why they're denying the request.
func (p *Permissions) enterDenyReasonMode() {
	p.denyReasonMode = true
	p.denyReasonInput.Reset()
	p.denyReasonInput.Focus()
}

// handleDenyReasonMsg handles input while the reason text box is open.
// Escape backs out to the normal button row without resolving the
// request; Enter submits the (possibly empty) reason as a denial.
// tea.PasteMsg needs its own case alongside tea.KeyPressMsg: a type
// switch on tea.KeyPressMsg alone would silently drop clipboard pastes
// (bracketed paste arrives as a distinct message type), same as every
// other textinput-backed dialog in this package handles it.
func (p *Permissions) handleDenyReasonMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, p.keyMap.Close):
			p.denyReasonMode = false
			return nil
		case key.Matches(msg, p.keyMap.Select):
			reason := strings.TrimSpace(p.denyReasonInput.Value())
			return p.respondWithReason(reason)
		default:
			var cmd tea.Cmd
			p.denyReasonInput, cmd = p.denyReasonInput.Update(msg)
			return ActionCmd{cmd}
		}
	case tea.PasteMsg:
		var cmd tea.Cmd
		p.denyReasonInput, cmd = p.denyReasonInput.Update(msg)
		return ActionCmd{cmd}
	}
	return nil
}

// permissionOption pairs a displayed button with the action it sends.
type permissionOption struct {
	action         PermissionAction
	label          string
	underlineIndex int
}

// allowForSessionOffered reports whether "Allow for Session" makes sense
// for this request. Merging ends the branch the instant it is approved
// (mergeTool.apply sets StopTurn), so a session-wide grant for it could
// never be consulted again — offering the button would only suggest it
// does something distinct from Allow. A forced request is asked every time
// and the gate never stores a grant for it, so the button would promise a
// skip that never happens.
func (p *Permissions) allowForSessionOffered() bool {
	return !p.permission.Forced && p.permission.ToolName != toolnames.Merge
}

// options returns the buttons offered for this request, in display and
// cycling order.
func (p *Permissions) options() []permissionOption {
	opts := []permissionOption{{PermissionAllow, "Allow", 0}}
	if p.allowForSessionOffered() {
		opts = append(opts, permissionOption{PermissionAllowForSession, "Allow for Session", 10})
	}
	opts = append(opts, permissionOption{PermissionDeny, "Deny", 0})
	// "Reason" rather than a fuller label: the button row must still
	// fit on one line alongside Allow/Allow for Session/Deny in the
	// default dialog width, or mouse hit-testing falls back to a
	// stacked layout it doesn't support. The key hint below spells
	// out "deny with reason" in full.
	return append(opts, permissionOption{PermissionDenyWithReason, "Reason", 0})
}

// buttonOpts renders options() into button widgets, marking the
// currently selected one.
func (p *Permissions) buttonOpts() []common.ButtonOpts {
	opts := p.options()
	buttons := make([]common.ButtonOpts, len(opts))
	for i, o := range opts {
		buttons[i] = common.ButtonOpts{
			Text:           o.label,
			UnderlineIndex: o.underlineIndex,
			Selected:       p.selectedOption == i,
		}
	}
	return buttons
}

func (p *Permissions) respond(action PermissionAction) tea.Msg {
	return ActionPermissionResponse{
		Permission: p.permission,
		Action:     action,
	}
}

// respondWithReason denies the request carrying the user's explanation
// on PermissionRequest.DenyReason, so it rides through the workspace
// and permission service unchanged and reaches the model as part of
// the tool's error response.
func (p *Permissions) respondWithReason(reason string) tea.Msg {
	perm := p.permission
	perm.DenyReason = reason
	return ActionPermissionResponse{
		Permission: perm,
		Action:     PermissionDeny,
	}
}

// hasDiffView reports whether this request has an old side to compare
// the new content against. Write and Merge can carry no old content at
// all — a write that creates rather than overwrites a file, or a merge
// proposal, which is always a fresh document — and rendering that as a
// diff would mark every line as an addition for no reason, so those
// fall back to a plain, syntax-highlighted content view instead.
func (p *Permissions) hasDiffView() bool {
	switch p.permission.ToolName {
	case toolnames.Edit, toolnames.MultiEdit, toolnames.LSPReplaceSymbol:
		return true
	case toolnames.Write:
		params, ok := p.permission.Params.(tools.WritePermissionsParams)
		return ok && params.OldContent != ""
	case toolnames.Merge:
		params, ok := p.permission.Params.(tools.MergePermissionsParams)
		return ok && params.OldContent != ""
	}
	return false
}

// wantsRoomyFrame reports whether this request's content can run long
// enough to deserve the larger diff-sized frame and default-fullscreen
// treatment. A real diff always qualifies. A merge proposal does too,
// even though hasDiffView is false for it: mergeTool always hands back
// a whole document with no old side, so it renders as plain content,
// but that content is exactly the kind of long-form review a small box
// would cramp.
func (p *Permissions) wantsRoomyFrame() bool {
	return p.hasDiffView() || p.permission.ToolName == toolnames.Merge
}

func (p *Permissions) isSplitMode() bool {
	if p.diffSplitMode != nil {
		return *p.diffSplitMode
	}
	return p.defaultDiffSplitMode
}

const horizontalScrollStep = 5

func (p *Permissions) scrollLeft() {
	p.diffXOffset = max(0, p.diffXOffset-horizontalScrollStep)
	p.viewportDirty = true
}

func (p *Permissions) scrollRight() {
	p.diffXOffset += horizontalScrollStep
	p.viewportDirty = true
}

// Draw implements [Dialog].
// frameSpec states how much room this prompt wants. The three modes are the
// point: a side-by-side diff needs width a fixed cap would waste, a command or
// URL prompt does not, and a terminal too small for either gets the whole
// screen rather than a box that overflows it.
func (p *Permissions) frameSpec(area uv.Rectangle) (FrameSpec, bool) {
	forceFullscreen := area.Dx() <= minWindowWidth || area.Dy() <= minWindowHeight
	switch {
	case forceFullscreen || (p.fullscreen && p.wantsRoomyFrame()):
		return FrameSpec{Fullscreen: true}, forceFullscreen
	case p.wantsRoomyFrame():
		return FrameSpec{
			WidthRatio:  diffSizeRatio,
			MaxWidth:    diffMaxWidth,
			HeightRatio: diffSizeRatio,
		}, forceFullscreen
	default:
		return FrameSpec{
			WidthRatio:  simpleSizeRatio,
			MaxWidth:    simpleMaxWidth,
			HeightRatio: simpleHeightRatio,
		}, forceFullscreen
	}
}

// contentViewportHeight returns the height for the scrollable content
// viewport given the height taken by the fixed chrome (fixedHeight) and
// the content's natural height. Simple prompts shrink to fit their
// content; diff and fullscreen views always take all remaining height.
func (p *Permissions) contentViewportHeight(forceFullscreen bool, maxHeight, fixedHeight, contentHeight int) int {
	if p.wantsRoomyFrame() || forceFullscreen {
		return maxHeight - fixedHeight
	}
	if fixedHeight+contentHeight < maxHeight {
		return max(contentHeight, 3)
	}
	return max(maxHeight-fixedHeight, 3)
}

func (p *Permissions) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := p.com.Styles
	spec, forceFullscreen := p.frameSpec(area)
	frame := NewFrame(t, spec)
	metrics := frame.Measure(area)
	width, maxHeight := metrics.Width, metrics.Height
	dialogStyle := t.Dialog.View.Width(width).Padding(0, 1)
	// The dialog fills the screen when forced small or when a diff is
	// expanded; center the buttons then instead of hugging the far edge.
	fullscreen := forceFullscreen || (p.fullscreen && p.wantsRoomyFrame())

	contentWidth := p.calculateContentWidth(width)
	header := p.renderHeader(contentWidth)
	buttonOpts := p.buttonOpts()
	var buttons string
	var buttonsOffsetX int
	var buttonsStacked bool
	if p.denyReasonMode {
		// The reason input replaces the button row outright rather than
		// sitting beside it, so mouse hit-testing for buttons is skipped
		// (buttonsStacked forces p.buttonHit to nil below).
		buttons = p.renderDenyReasonInput(contentWidth)
		buttonsStacked = true
	} else {
		buttons, buttonsOffsetX, buttonsStacked = p.renderButtons(buttonOpts, contentWidth, fullscreen)
	}
	// Pack the hints to the content width so they truncate cleanly instead
	// of overflowing. The dialog frame supplies the padding, so this renders
	// the hint line without the extra help view inset that renderDialogHelp
	// applies for RenderContext dialogs.
	helpView := shortHelpLine(&p.help, p.ShortHelp(), contentWidth)

	p.defaultDiffSplitMode = width >= splitModeMinWidth

	// Pre-render content to measure its actual height, then fit the
	// scrollable viewport into whatever height the fixed chrome leaves.
	renderedContent := p.renderContent(contentWidth)
	contentHeight := lipgloss.Height(renderedContent)
	fixedHeight := lipgloss.Height(header) + lipgloss.Height(buttons) +
		lipgloss.Height(helpView) + dialogStyle.GetVerticalFrameSize() + layoutSpacingLines
	availableHeight := p.contentViewportHeight(forceFullscreen, maxHeight, fixedHeight, contentHeight)

	// Determine if scrollbar is needed.
	needsScrollbar := p.hasDiffView() || contentHeight > availableHeight
	viewportWidth := contentWidth
	if needsScrollbar {
		viewportWidth = contentWidth - 1 // Reserve space for scrollbar.
	}

	if p.viewport.Width() != viewportWidth {
		// Mark content as dirty if width has changed.
		p.viewportDirty = true
		renderedContent = p.renderContent(viewportWidth)
	}

	var content string
	p.viewport.SetWidth(viewportWidth)
	p.viewport.SetHeight(availableHeight)
	if p.viewportDirty {
		p.viewport.SetContent(renderedContent)
		p.viewportWidth = p.viewport.Width()
		p.viewportDirty = false
	}
	content = p.viewport.View()
	if needsScrollbar {
		content = joinScrollbar(t, content, availableHeight, p.viewport.TotalLineCount(), availableHeight, p.viewport.YOffset())
	}

	// buttonsRow is where the buttons line lands within the assembled
	// content (0-based), needed below to find its screen position for
	// mouse hit-testing. Hover styling never changes a button's width,
	// so this geometry holds regardless of hover state.
	buttonsRow := lipgloss.Height(header)
	if content != "" {
		buttonsRow += 1 + lipgloss.Height(content)
	}
	buttonsRow++ // blank line separating content from buttons

	buildView := func(btns string) string {
		parts := []string{header}
		if content != "" {
			parts = append(parts, "", content)
		}
		parts = append(parts, "", btns, "", helpView)
		return dialogStyle.Render(lipgloss.JoinVertical(lipgloss.Left, parts...))
	}

	view := buildView(buttons)

	// Locate the buttons' absolute screen position for mouse hit-testing.
	// The dialog is centered within area, so its origin isn't known
	// until the view is fully sized.
	vw, vh := lipgloss.Size(view)
	center := common.CenterRect(area, min(vw, area.Dx()), min(vh, area.Dy()))
	if buttonsStacked {
		// Buttons wrapped to one per line; the horizontal layout
		// ButtonHitCompositor assumes no longer applies.
		p.buttonHit = nil
	} else {
		originX := center.Min.X + dialogStyle.GetBorderLeftSize() + dialogStyle.GetPaddingLeft() +
			dialogStyle.GetMarginLeft() + buttonsOffsetX
		originY := center.Min.Y + dialogStyle.GetBorderTopSize() + dialogStyle.GetPaddingTop() +
			dialogStyle.GetMarginTop() + buttonsRow
		p.buttonHit = common.ButtonHitCompositor(t, buttonOpts, "  ", originX, originY)
	}

	if hovered := common.HitButtonIndex(p.buttonHit, p.hoverX, p.hoverY); hovered >= 0 {
		buttonOpts[hovered].Hovered = true
		hoveredButtons, _, _ := p.renderButtons(buttonOpts, contentWidth, fullscreen)
		view = buildView(hoveredButtons)
	}

	// The reason input's cursor is computed in view-local coordinates,
	// the same way buttonsRow locates the buttons row above: it starts
	// at that row, then adds the InputPrompt style's own frame to reach
	// the text baseline inside it. DrawCenterCursor translates this to
	// an absolute screen position using the same center rect it uses
	// to place view, so the two never drift apart.
	var cur *tea.Cursor
	if p.denyReasonMode {
		cur = p.denyReasonInput.Cursor()
		if cur != nil {
			// textinput.Model.Cursor() offsets X by rune count
			// (Position()), not display width, so it drifts left of
			// the real column whenever the value contains
			// double-width runes such as CJK text — unlike textarea
			// (used for the main editor), which gets this right via
			// uniseg. Correct the delta ourselves.
			value := []rune(p.denyReasonInput.Value())
			n := p.denyReasonInput.Position()
			cur.X += lipgloss.Width(string(value[:n])) - n

			inputStyle := t.Dialog.InputPrompt
			cur.X += dialogStyle.GetBorderLeftSize() + dialogStyle.GetPaddingLeft() + dialogStyle.GetMarginLeft() +
				inputStyle.GetBorderLeftSize() + inputStyle.GetPaddingLeft() + inputStyle.GetMarginLeft()
			cur.Y += buttonsRow + dialogStyle.GetBorderTopSize() + dialogStyle.GetPaddingTop() + dialogStyle.GetMarginTop() +
				inputStyle.GetBorderTopSize() + inputStyle.GetPaddingTop() + inputStyle.GetMarginTop()
		}
	}

	DrawCenterCursor(scr, area, view, cur)
	return cur
}

// renderDenyReasonInput renders the text box that replaces the button
// row while the user is explaining a denial.
func (p *Permissions) renderDenyReasonInput(contentWidth int) string {
	t := p.com.Styles
	p.denyReasonInput.SetWidth(dialogInputTextWidth(t, p.denyReasonInput, contentWidth))
	return t.Dialog.InputPrompt.Render(p.denyReasonInput.View())
}

func (p *Permissions) renderHeader(contentWidth int) string {
	t := p.com.Styles

	title := common.DialogTitle(t, "Permission Required", contentWidth-t.Dialog.Title.GetHorizontalFrameSize(), t.Dialog.TitleGradFromColor, t.Dialog.TitleGradToColor)
	title = t.Dialog.Title.Render(title)

	// Tool info.
	toolLine := p.renderToolName(contentWidth)

	lines := []string{title, "", toolLine}

	// Show generic Path only for tools that don't render their own file/path line.
	switch p.permission.ToolName {
	case toolnames.Edit, toolnames.Write, toolnames.MultiEdit,
		toolnames.Read, toolnames.LSPReplaceSymbol,
		toolnames.Download, toolnames.LS,
		toolnames.Merge:
		// These tools show their own File/Directory line below.
	default:
		lines = append(lines, p.renderKeyValue("Path", fsext.PrettyPath(p.permission.Path), contentWidth))
	}

	// Add tool-specific header info.
	switch p.permission.ToolName {
	case toolnames.Bash:
		if params, ok := p.permission.Params.(tools.BashPermissionsParams); ok {
			lines = append(lines, p.renderKeyValue("Desc", params.Description, contentWidth))
		}
	case toolnames.Download:
		if params, ok := p.permission.Params.(tools.DownloadPermissionsParams); ok {
			lines = append(lines, p.renderKeyValue("URL", params.URL, contentWidth))
			lines = append(lines, p.renderKeyValue("File", fsext.PrettyPath(params.FilePath), contentWidth))
		}
	case toolnames.Edit, toolnames.Write, toolnames.MultiEdit, toolnames.Read, toolnames.LSPReplaceSymbol:
		var filePath string
		switch params := p.permission.Params.(type) {
		case tools.EditPermissionsParams:
			filePath = params.FilePath
		case tools.WritePermissionsParams:
			filePath = params.FilePath
		case tools.MultiEditPermissionsParams:
			filePath = params.FilePath
		case tools.ReadPermissionsParams:
			filePath = params.FilePath
		case tools.ReplaceSymbolPermissionsParams:
			filePath = params.FilePath
		}
		if filePath != "" {
			lines = append(lines, p.renderKeyValue("File", fsext.PrettyPath(filePath), contentWidth))
		}
	case toolnames.LS:
		if params, ok := p.permission.Params.(tools.LSPermissionsParams); ok {
			lines = append(lines, p.renderKeyValue("Directory", fsext.PrettyPath(params.Path), contentWidth))
		}
	case toolnames.Merge:
		// Named, not path-shortened: the proposal is held in memory and
		// has no file behind it.
		if params, ok := p.permission.Params.(tools.MergePermissionsParams); ok {
			name := params.Name
			if p.proposalView != "" {
				name += " (" + string(p.proposalView) + ")"
			}
			lines = append(lines, p.renderKeyValue("Document", name, contentWidth))
		}
	}

	return lipgloss.JoinVertical(lipgloss.Left, lines...)
}

func (p *Permissions) renderKeyValue(key, value string, width int) string {
	t := p.com.Styles
	keyStyle := t.Dialog.Permissions.KeyText
	valueStyle := t.Dialog.Permissions.ValueText

	keyStr := keyStyle.Render(key)
	valueStr := valueStyle.Width(width - lipgloss.Width(keyStr) - 1).Render(" " + value)

	return lipgloss.JoinHorizontal(lipgloss.Left, keyStr, valueStr)
}

func (p *Permissions) renderToolName(width int) string {
	toolName := p.permission.ToolName

	if strings.HasPrefix(toolName, toolnames.MCPPrefix) && p.permission.MCPServer != "" && p.permission.MCPTool != "" {
		toolName = fmt.Sprintf("%s %s %s", p.permission.MCPServer, styles.ArrowRightIcon, p.permission.MCPTool)
	}

	return p.renderKeyValue("Tool", toolName, width)
}

func (p *Permissions) renderContent(width int) string {
	switch p.permission.ToolName {
	case toolnames.Bash:
		return p.renderBashContent(width)
	case toolnames.Edit:
		return p.renderEditContent(width)
	case toolnames.Write:
		return p.renderWriteContent(width)
	case toolnames.MultiEdit:
		return p.renderMultiEditContent(width)
	case toolnames.LSPReplaceSymbol:
		return p.renderReplaceSymbolContent(width)
	case toolnames.Merge:
		return p.renderMergeContent(width)
	case toolnames.LSPRename:
		return p.renderRenameContent(width)
	case toolnames.Download:
		return p.renderDownloadContent(width)
	case toolnames.Fetch:
		return p.renderFetchContent(width)
	case toolnames.WebFetch:
		return p.renderWebFetchContent(width)
	case toolnames.WebSearch:
		return p.renderWebSearchContent(width)
	case toolnames.MultiSearch:
		return p.renderMultiSearchContent(width)
	case toolnames.Read:
		return p.renderReadContent(width)
	case toolnames.LS:
		return p.renderLSContent(width)
	default:
		return p.renderDefaultContent(width)
	}
}

func (p *Permissions) renderBashContent(width int) string {
	params, ok := p.permission.Params.(tools.BashPermissionsParams)
	if !ok {
		return ""
	}

	dir := filepathext.SmartJoin(p.workingDir.WorkingDir(), cmp.Or(params.WorkingDir, p.permission.Path))
	cmd := common.StripBashDisplayPrefix(params.Command, dir)
	// Chroma resets the style after every token; without an explicit
	// background each reset also clears renderContentPanel's fill, so the
	// panel's own background must be threaded through here too (as
	// renderDefaultContent already does for generic JSON params).
	command, err := common.SyntaxHighlightLexerName(p.com.Styles, cmd, "bash", p.com.Styles.Dialog.Permissions.ParamsBg)
	if err != nil {
		command = cmd
	}
	return p.renderContentPanel(command, width)
}

func (p *Permissions) renderEditContent(contentWidth int) string {
	params, ok := p.permission.Params.(tools.EditPermissionsParams)
	if !ok {
		return ""
	}
	return p.renderDiff(params.FilePath, params.OldContent, params.NewContent, contentWidth)
}

func (p *Permissions) renderWriteContent(contentWidth int) string {
	params, ok := p.permission.Params.(tools.WritePermissionsParams)
	if !ok {
		return ""
	}
	if params.OldContent == "" {
		return p.renderCodeContent(params.FilePath, params.NewContent, contentWidth)
	}
	return p.renderDiff(params.FilePath, params.OldContent, params.NewContent, contentWidth)
}

func (p *Permissions) renderMultiEditContent(contentWidth int) string {
	params, ok := p.permission.Params.(tools.MultiEditPermissionsParams)
	if !ok {
		return ""
	}
	return p.renderDiff(params.FilePath, params.OldContent, params.NewContent, contentWidth)
}

func (p *Permissions) renderReplaceSymbolContent(contentWidth int) string {
	params, ok := p.permission.Params.(tools.ReplaceSymbolPermissionsParams)
	if !ok {
		return ""
	}
	return p.renderDiff(params.FilePath, params.OldContent, params.NewContent, contentWidth)
}

func (p *Permissions) renderMergeContent(contentWidth int) string {
	params, ok := p.permission.Params.(tools.MergePermissionsParams)
	if !ok {
		return ""
	}
	if params.OldContent == "" {
		text := message.BilingualText{Working: params.NewContent, Communication: p.translation}
		return p.renderCodeContent(params.Name, text.Shown(p.proposalView == proposalTranslated), contentWidth)
	}
	return p.renderDiff(params.Name, params.OldContent, params.NewContent, contentWidth)
}

func (p *Permissions) renderDiff(filePath, oldContent, newContent string, contentWidth int) string {
	if !p.viewportDirty {
		if p.isSplitMode() {
			return p.splitDiffContent
		}
		return p.unifiedDiffContent
	}

	isSplitMode := p.isSplitMode()
	formatter := common.DiffFormatter(p.com.Styles).
		Before(fsext.PrettyPath(filePath), oldContent).
		After(fsext.PrettyPath(filePath), newContent).
		XOffset(p.diffXOffset).
		Width(contentWidth)

	var result string
	if isSplitMode {
		formatter = formatter.Split()
		p.splitDiffContent = formatter.String()
		result = p.splitDiffContent
	} else {
		formatter = formatter.Unified()
		p.unifiedDiffContent = formatter.String()
		result = p.unifiedDiffContent
	}

	return result
}

// renderCodeContent renders content with no old side to compare
// against as syntax-highlighted code instead of a diff, since every
// line would otherwise show as an addition.
func (p *Permissions) renderCodeContent(fileName, content string, width int) string {
	highlighted, err := common.SyntaxHighlight(p.com.Styles, content, fileName, p.com.Styles.Dialog.Permissions.ParamsBg)
	if err != nil {
		highlighted = content
	}
	return p.renderContentPanel(highlighted, width)
}

func (p *Permissions) renderDownloadContent(width int) string {
	params, ok := p.permission.Params.(tools.DownloadPermissionsParams)
	if !ok {
		return ""
	}

	content := fmt.Sprintf("URL: %s\nFile: %s", params.URL, fsext.PrettyPath(params.FilePath))
	if params.Timeout > 0 {
		content += fmt.Sprintf("\nTimeout: %ds", params.Timeout)
	}

	return p.renderContentPanel(content, width)
}

func (p *Permissions) renderFetchContent(width int) string {
	params, ok := p.permission.Params.(tools.FetchPermissionsParams)
	if !ok {
		return ""
	}

	return p.renderContentPanel(params.URL, width)
}

func (p *Permissions) renderWebFetchContent(width int) string {
	params, ok := p.permission.Params.(tools.WebFetchPermissionsParams)
	if !ok {
		return ""
	}

	content := params.URL
	if params.ViaOrigin != "" {
		content = fmt.Sprintf("DeepSeek Fetch via %s\n%s\nTarget: %s", params.ViaOrigin, params.Notice, params.URL)
	}
	return p.renderContentPanel(content, width)
}

func (p *Permissions) renderWebSearchContent(width int) string {
	params, ok := p.permission.Params.(tools.WebSearchPermissionsParams)
	if !ok {
		return ""
	}

	return p.renderContentPanel(params.Query, width)
}

func (p *Permissions) renderMultiSearchContent(width int) string {
	params, ok := p.permission.Params.(tools.MultiSearchPermissionsParams)
	if !ok {
		return ""
	}

	return p.renderContentPanel(params.Query, width)
}

func (p *Permissions) renderReadContent(width int) string {
	params, ok := p.permission.Params.(tools.ReadPermissionsParams)
	if !ok {
		return ""
	}

	content := fmt.Sprintf("File: %s", fsext.PrettyPath(params.FilePath))
	if params.Offset > 0 {
		content += fmt.Sprintf("\nStarting from line: %d", params.Offset+1)
	}
	if params.Limit > 0 && params.Limit != 2000 {
		content += fmt.Sprintf("\nLines to read: %d", params.Limit)
	}

	return p.renderContentPanel(content, width)
}

// renderRenameContent shows the symbol change itself. A rename spans
// every file that references the symbol, so naming the two symbols says
// more about what is being approved than any single file's diff would.
func (p *Permissions) renderRenameContent(width int) string {
	params, ok := p.permission.Params.(tools.RenamePermissionsParams)
	if !ok {
		return ""
	}

	content := fmt.Sprintf("Symbol: %s %s %s",
		params.Symbol, styles.ArrowRightIcon, params.NewName)

	return p.renderContentPanel(content, width)
}

func (p *Permissions) renderLSContent(width int) string {
	params, ok := p.permission.Params.(tools.LSPermissionsParams)
	if !ok {
		return ""
	}

	content := fmt.Sprintf("Directory: %s", fsext.PrettyPath(params.Path))
	if len(params.Ignore) > 0 {
		content += fmt.Sprintf("\nIgnore patterns: %s", strings.Join(params.Ignore, ", "))
	}

	return p.renderContentPanel(content, width)
}

func (p *Permissions) renderDefaultContent(width int) string {
	t := p.com.Styles
	var content string
	// do not add the description for mcp tools
	if !strings.HasPrefix(p.permission.ToolName, toolnames.MCPPrefix) {
		content = p.permission.Description
	}

	// Pretty-print JSON params if available.
	if p.permission.Params != nil {
		var paramStr string
		if str, ok := p.permission.Params.(string); ok {
			paramStr = str
		} else {
			paramStr = fmt.Sprintf("%v", p.permission.Params)
		}

		var parsed any
		if err := json.Unmarshal([]byte(paramStr), &parsed); err == nil {
			if b, err := json.MarshalIndent(parsed, "", "  "); err == nil {
				jsonContent := string(b)
				highlighted, err := common.SyntaxHighlight(t, jsonContent, "params.json", t.Dialog.Permissions.ParamsBg)
				if err == nil {
					jsonContent = highlighted
				}
				if content != "" {
					content += "\n\n"
				}
				content += jsonContent
			}
		} else if paramStr != "" {
			if content != "" {
				content += "\n\n"
			}
			content += paramStr
		}
	}

	if content == "" {
		return ""
	}

	return p.renderContentPanel(strings.TrimSpace(content), width)
}

// renderContentPanel renders content in a panel with the full width.
func (p *Permissions) renderContentPanel(content string, width int) string {
	panelStyle := p.com.Styles.Dialog.ContentPanel
	return panelStyle.Width(width).Render(content)
}

// renderButtons renders the button row: right-aligned normally, and
// centered when the dialog is fullscreen or the buttons don't fit on one
// line. offsetX is where the row starts from the left edge of
// contentWidth (meaningless when stacked), and stacked reports the
// wrapped one-button-per-line layout. Draw uses both to locate buttons
// on screen for mouse hit-testing.
func (p *Permissions) renderButtons(opts []common.ButtonOpts, contentWidth int, fullscreen bool) (rendered string, offsetX int, stacked bool) {
	row := common.ButtonGroup(p.com.Styles, opts, "  ")

	// Center when stacked or when the dialog fills the screen; otherwise
	// hug the right edge next to the content. Right-aligning across a
	// full-screen width leaves the buttons stranded in the corner.
	align := lipgloss.Right
	if fullscreen {
		align = lipgloss.Center
	}
	if lipgloss.Width(row) > contentWidth {
		stacked = true
		align = lipgloss.Center
		rendered = lipgloss.NewStyle().Width(contentWidth).Align(align).
			Render(common.ButtonGroup(p.com.Styles, opts, "\n"))
		return rendered, 0, stacked
	}

	if align == lipgloss.Center {
		offsetX = (contentWidth - lipgloss.Width(row)) / 2
	} else {
		offsetX = contentWidth - lipgloss.Width(row)
	}
	rendered = lipgloss.NewStyle().Width(contentWidth).Align(align).Render(row)
	return rendered, offsetX, stacked
}

func (p *Permissions) canScroll() bool {
	if p.hasDiffView() {
		// Diff views can always scroll.
		return true
	}
	// For non-diff content, check if viewport has scrollable content.
	return !p.viewport.AtTop() || !p.viewport.AtBottom()
}

// ShortHelp implements [help.KeyMap].
func (p *Permissions) ShortHelp() []key.Binding {
	if p.denyReasonMode {
		return []key.Binding{p.keyMap.Select, p.keyMap.Close}
	}

	bindings := []key.Binding{
		p.keyMap.Choose,
		p.keyMap.Select,
		p.keyMap.Close,
	}

	if p.canToggleLanguage() {
		toggle := p.keyMap.ToggleLanguage
		if p.proposalView == proposalOriginal {
			toggle.SetHelp("o", "show translation")
		}
		bindings = append(bindings, toggle)
	}
	if p.canScroll() {
		bindings = append(bindings, p.keyMap.Scroll)
	}

	if p.hasDiffView() {
		bindings = append(bindings, p.keyMap.ToggleDiffMode)
	}
	if p.wantsRoomyFrame() {
		bindings = append(bindings, p.keyMap.ToggleFullscreen)
	}

	return bindings
}

// FullHelp implements [help.KeyMap].
func (p *Permissions) FullHelp() [][]key.Binding {
	return [][]key.Binding{p.ShortHelp()}
}
