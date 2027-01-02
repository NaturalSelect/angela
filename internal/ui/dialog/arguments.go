package dialog

import (
	"cmp"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// ArgumentsID is the identifier for the arguments dialog.
const ArgumentsID = "arguments"

// Dialog sizing for arguments.
const (
	maxInputWidth        = 120
	defaultInputWidth    = 30
	maxViewportHeight    = 20
	argumentsFieldHeight = 3 // label + input + spacing per field
)

// Arguments represents a dialog for collecting command arguments.
type Arguments struct {
	com       *common.Common
	title     string
	arguments []commands.Argument
	inputs    []textinput.Model
	offsets   []int // NOTE: First rune shown by each input.
	focused   int
	spinner   spinner.Model
	loading   bool

	description         string
	preferredInputWidth int
	resultAction        Action
	validationMessage   string

	// NOTE: A locally opened command form may contain private arguments.
	ShareCommandArguments bool

	help   help.Model
	keyMap struct {
		Confirm,
		Next,
		Previous,
		ScrollUp,
		ScrollDown,
		Close key.Binding
	}

	viewport viewport.Model
}

var _ Dialog = (*Arguments)(nil)

// NewArguments creates a new arguments dialog.
func NewArguments(com *common.Common, title, description string, arguments []commands.Argument, resultAction Action) *Arguments {
	a := &Arguments{
		com:                 com,
		title:               title,
		description:         description,
		preferredInputWidth: defaultInputWidth,
		arguments:           arguments,
		resultAction:        resultAction,
	}

	a.help = help.New()
	a.help.Styles = com.Styles.DialogHelpStyles()

	a.keyMap.Confirm = key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "confirm"),
	)
	a.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "tab"),
		key.WithHelp("↓/tab", "next"),
	)
	a.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "shift+tab"),
		key.WithHelp("↑/shift+tab", "previous"),
	)
	a.keyMap.Close = CloseKey

	// Create input fields for each argument.
	a.inputs = make([]textinput.Model, len(arguments))
	a.offsets = make([]int, len(arguments))
	for i, arg := range arguments {
		input := textinput.New()
		input.SetVirtualCursor(false)
		input.SetStyles(com.Styles.TextInput)
		input.Prompt = "> "
		// Use description as placeholder if available, otherwise title
		if arg.Description != "" {
			input.Placeholder = arg.Description
		} else {
			input.Placeholder = arg.Title
		}

		if i == 0 {
			input.Focus()
		} else {
			input.Blur()
		}

		a.inputs[i] = input
	}
	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = com.Styles.Dialog.Spinner
	a.spinner = s

	return a
}

func NewSideQuestion(com *common.Common, action ActionAskSideQuestion) *Arguments {
	a := NewArguments(com, "Side Question",
		"Uses the conversation and available editor context. No tools. Not saved in session history.",
		[]commands.Argument{{ID: "QUESTION", Title: "Question", Required: true}}, action)
	a.preferredInputWidth = maxInputWidth
	return a
}

const subagentLimitsDescription = "Depth 0 disables delegation. Each parent counts only its direct children, including branches. Changes apply to this workspace until restart."

func NewSubagentLimits(com *common.Common, limits config.SubagentLimits) *Arguments {
	a := NewArguments(com, "Subagent Limits", subagentLimitsDescription,
		[]commands.Argument{
			{ID: "DEPTH", Title: "Subagent Depth", Description: "Maximum nesting levels, starting at 0", Required: true},
			{ID: "MAX", Title: "Maximum Concurrent Subagents", Description: "Enter a maximum of 1 or more per parent", Required: true},
		}, ActionSetSubagentLimits{})
	a.SetValue("DEPTH", strconv.Itoa(limits.Depth))
	a.SetValue("MAX", strconv.Itoa(limits.MaxConcurrent))
	return a
}

// ID implements Dialog.
func (a *Arguments) ID() string {
	return ArgumentsID
}

// SetValue pre-fills the input for the argument with the given ID, if
// one exists, and places the cursor at the end of the value. Unlike a
// placeholder, this text is part of the value and is submitted as-is
// if the user does not edit it.
func (a *Arguments) SetValue(argID, value string) {
	for i, arg := range a.arguments {
		if arg.ID != argID {
			continue
		}
		a.inputs[i].SetValue(value)
		a.inputs[i].CursorEnd()
		a.validationMessage = ""
		return
	}
}

// Value returns the current value of the input for the argument with
// the given ID, or "" if no such argument exists.
func (a *Arguments) Value(argID string) string {
	for i, arg := range a.arguments {
		if arg.ID == argID {
			return a.inputs[i].Value()
		}
	}
	return ""
}

// focusInput changes focus to a new input by index with wrap-around.
func (a *Arguments) focusInput(newIndex int) {
	a.inputs[a.focused].Blur()

	// Wrap around: Go's modulo can return negative, so add len first.
	n := len(a.inputs)
	a.focused = ((newIndex % n) + n) % n

	a.inputs[a.focused].Focus()

	// Ensure the newly focused field is visible in the viewport
	a.ensureFieldVisible(a.focused)
}

// isFieldVisible checks if a field at the given index is visible in the viewport.
func (a *Arguments) isFieldVisible(fieldIndex int) bool {
	fieldStart := fieldIndex * argumentsFieldHeight
	fieldEnd := fieldStart + argumentsFieldHeight - 1
	viewportTop := a.viewport.YOffset()
	viewportBottom := viewportTop + a.viewport.Height() - 1

	return fieldStart >= viewportTop && fieldEnd <= viewportBottom
}

// ensureFieldVisible scrolls the viewport to make the field visible.
func (a *Arguments) ensureFieldVisible(fieldIndex int) {
	if a.isFieldVisible(fieldIndex) {
		return
	}

	fieldStart := fieldIndex * argumentsFieldHeight
	fieldEnd := fieldStart + argumentsFieldHeight - 1
	viewportTop := a.viewport.YOffset()
	viewportHeight := a.viewport.Height()

	// If field is above viewport, scroll up to show it at top
	if fieldStart < viewportTop {
		a.viewport.SetYOffset(fieldStart)
		return
	}

	// If field is below viewport, scroll down to show it at bottom
	if fieldEnd > viewportTop+viewportHeight-1 {
		a.viewport.SetYOffset(fieldEnd - viewportHeight + 1)
	}
}

// findVisibleFieldByOffset returns the field index closest to the given viewport offset.
func (a *Arguments) findVisibleFieldByOffset(fromTop bool) int {
	offset := a.viewport.YOffset()
	if !fromTop {
		offset += a.viewport.Height() - 1
	}

	fieldIndex := offset / argumentsFieldHeight
	if fieldIndex >= len(a.inputs) {
		return len(a.inputs) - 1
	}
	return fieldIndex
}

// HandleMsg implements Dialog.
func (a *Arguments) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case spinner.TickMsg:
		if a.loading {
			var cmd tea.Cmd
			a.spinner, cmd = a.spinner.Update(msg)
			return ActionCmd{Cmd: cmd}
		}
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, a.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, a.keyMap.Confirm):
			// If we're on the last input or there's only one input, submit.
			if a.focused == len(a.inputs)-1 || len(a.inputs) == 1 {
				args := make(map[string]string)
				for i, arg := range a.arguments {
					args[arg.ID] = a.inputs[i].Value()
					if arg.Required && strings.TrimSpace(args[arg.ID]) == "" {
						a.validationMessage = "Fill in all required fields."
						if a.ShareCommandArguments {
							a.focusInput(i)
						}
						return ActionCmd{Cmd: util.ReportWarn("Required argument '" + arg.Title + "' is missing.")}
					}
				}

				switch action := a.resultAction.(type) {
				case ActionRunCustomCommand:
					action.Args = args
					return action
				case ActionRunMCPPrompt:
					action.Args = args
					return action
				case ActionSetSubagentLimits:
					depth, err := strconv.Atoi(strings.TrimSpace(args["DEPTH"]))
					if err != nil {
						a.focusInput(0)
						a.validationMessage = "Subagent depth must be a whole number."
						return ActionCmd{Cmd: util.ReportWarn(a.validationMessage)}
					}
					count, err := strconv.Atoi(strings.TrimSpace(args["MAX"]))
					if err != nil {
						a.validationMessage = "Maximum concurrent subagents must be a whole number."
						return ActionCmd{Cmd: util.ReportWarn(a.validationMessage)}
					}
					return ActionSetSubagentLimits{Depth: depth, Max: count}
				case ActionAskSideQuestion:
					action.Question = args["QUESTION"]
					return action
				case ActionGenerateTitle:
					action.Guidance = strings.TrimSpace(args["PROMPT"])
					action.Asked = true
					return action
				case ActionExportImage:
					// The picker-driven step 2 only has an OUTPUT
					// field; ImageID was already set by the picker
					// and must survive here rather than being wiped
					// by a missing IMAGE_ID key.
					if imageID, ok := args["IMAGE_ID"]; ok {
						action.ImageID = imageID
					}
					action.Output = args["OUTPUT"]
					return action
				case ActionExportReport:
					// The picker-driven step 2 only has an OUTPUT field;
					// the Report was already set by the picker and must
					// survive here.
					action.Output = args["OUTPUT"]
					return action
				case ActionImportReport:
					action.Path = args["PATH"]
					return action
				case ActionDescribe:
					action.Base = strings.TrimSpace(args["BASE"])
					action.Head = strings.TrimSpace(args["HEAD"])
					return action
				case ActionExportProfile:
					// Like the report step, the Profile was already set by
					// the picker. Only timed profiles have a SECONDS field.
					action.Output = args["OUTPUT"]
					if raw, ok := args["SECONDS"]; ok {
						seconds, err := strconv.Atoi(strings.TrimSpace(raw))
						if err != nil || seconds <= 0 {
							return ActionCmd{Cmd: util.ReportWarn("Seconds must be a positive whole number.")}
						}
						action.Seconds = seconds
					}
					return action
				}
			}
			a.focusInput(a.focused + 1)
		case key.Matches(msg, a.keyMap.Next):
			a.focusInput(a.focused + 1)
		case key.Matches(msg, a.keyMap.Previous):
			a.focusInput(a.focused - 1)
		default:
			return a.updateInput(msg)
		}
	case common.CoalescedWheelMsg:
		a.viewport, _ = a.viewport.Update(tea.MouseWheelMsg(msg.Mouse))
		// If focused field scrolled out of view, focus the visible field
		if !a.isFieldVisible(a.focused) {
			a.focusInput(a.findVisibleFieldByOffset(msg.DeltaY > 0))
		}
	case tea.PasteMsg:
		return a.updateInput(msg)
	}
	return nil
}

func (a *Arguments) updateInput(msg tea.Msg) Action {
	input := &a.inputs[a.focused]
	var before string
	if a.validationMessage != "" {
		before = input.Value()
	}
	var cmd tea.Cmd
	*input, cmd = input.Update(msg)
	if a.validationMessage != "" && input.Value() != before {
		a.validationMessage = ""
	}
	return ActionCmd{Cmd: cmd}
}

// windowInput returns a copy of input i holding only the part of its value
// that fits the field, scrolled so the cursor stays inside.
// NOTE: textinput ignores its own scroll when placing a real cursor and lets
// double-width runes overrun the field, so it must never have to scroll.
func (a *Arguments) windowInput(i int) textinput.Model {
	shown := a.inputs[i]
	value := []rune(shown.Value())
	width, pos := shown.Width(), shown.Position()

	// The rune under the cursor must fit too.
	start := min(a.offsets[i], pos)
	used := lipgloss.Width(string(value[start:min(pos+1, len(value))]))
	for ; start < pos && used > width; start++ {
		used -= lipgloss.Width(string(value[start]))
	}
	// Deleting text must not leave the field half empty.
	for start > 0 && lipgloss.Width(string(value[start-1:])) <= width {
		start--
	}
	a.offsets[i] = start

	shown.SetValue(ansi.Truncate(string(value[start:]), width, ""))
	shown.SetCursor(pos - start)
	return shown
}

func argumentInputCursor(shown textinput.Model) *tea.Cursor {
	cursor := shown.Cursor()
	if cursor != nil {
		// textinput.Cursor() offsets X by rune count, not display width;
		// correct for double-width runes (CJK).
		value := []rune(shown.Value())
		n := shown.Position()
		cursor.X += lipgloss.Width(string(value[:n])) - n
	}
	return cursor
}

func (a *Arguments) renderFields(possibleWidth int) (rendered, focusedInput string, cur *tea.Cursor) {
	s := a.com.Styles
	caser := cases.Title(language.English)
	var fields []string
	for i, arg := range a.arguments {
		isFocused := i == a.focused

		// Try to pretty up the title for the label.
		title := strings.ReplaceAll(arg.Title, "_", " ")
		title = strings.ReplaceAll(title, "-", " ")
		titleParts := strings.Fields(title)
		for i, part := range titleParts {
			titleParts[i] = caser.String(strings.ToLower(part))
		}
		labelText := strings.Join(titleParts, " ")

		markRequiredStyle := s.Dialog.Arguments.InputRequiredMarkBlurred

		labelStyle := s.Dialog.Arguments.InputLabelBlurred
		if isFocused {
			labelStyle = s.Dialog.Arguments.InputLabelFocused
			markRequiredStyle = s.Dialog.Arguments.InputRequiredMarkFocused
		}
		if arg.Required {
			labelText += markRequiredStyle.String()
		}
		label := labelStyle.Render(labelText)

		labelWidth := lipgloss.Width(labelText)
		placeholderWidth := lipgloss.Width(a.inputs[i].Placeholder)

		inputWidth := max(placeholderWidth, labelWidth, a.preferredInputWidth)
		inputWidth = min(inputWidth, maxInputWidth, dialogInputTextWidth(s, a.inputs[i], possibleWidth))
		a.inputs[i].SetWidth(inputWidth)

		shown := a.windowInput(i)
		inputLine := shown.View()
		if isFocused {
			focusedInput = inputLine
			cur = argumentInputCursor(shown)
		}

		field := lipgloss.JoinVertical(lipgloss.Left, label, inputLine, "")
		fields = append(fields, field)
	}

	return lipgloss.JoinVertical(lipgloss.Left, fields...), focusedInput, cur
}

// Draw implements Dialog.
func (a *Arguments) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	s := a.com.Styles
	dialogContentStyle := s.Dialog.Arguments.Content
	possibleWidth := area.Dx() - s.Dialog.View.GetHorizontalFrameSize() - dialogContentStyle.GetHorizontalFrameSize()
	renderedFields, focusedInput, cur := a.renderFields(possibleWidth)
	width, height := lipgloss.Size(renderedFields)

	titleText := cmp.Or(a.title, "Arguments")
	title := common.DialogTitle(s, titleText, width, s.Dialog.TitleGradFromColor, s.Dialog.TitleGradToColor)
	header := s.Dialog.Title.Render(title)

	helpView := renderDialogHelp(s, &a.help, a, width)
	if a.loading {
		helpView = s.Dialog.HelpView.Width(width).Render(a.spinner.View() + " Generating Prompt...")
	}

	availableHeight := area.Dy() - s.Dialog.View.GetVerticalFrameSize() - dialogContentStyle.GetVerticalFrameSize() -
		lipgloss.Height(header) - lipgloss.Height(helpView)
	if availableHeight < argumentsFieldHeight {
		DrawCenterCursor(scr, area, focusedInput, cur)
		return cur
	}

	var contentParts []string
	descriptionHeight := 0
	if a.description != "" {
		description := s.Dialog.Arguments.Description.Width(width).Render(a.description)
		if h := lipgloss.Height(description); h+argumentsFieldHeight <= availableHeight {
			contentParts = append(contentParts, description)
			descriptionHeight = h
		}
	}

	viewportHeight := min(height, maxViewportHeight, availableHeight-descriptionHeight)
	a.viewport.SetWidth(width)
	a.viewport.SetHeight(viewportHeight)
	a.viewport.SetContent(renderedFields)
	a.ensureFieldVisible(a.focused)

	content := joinScrollbar(s, a.viewport.View(), viewportHeight, a.viewport.TotalLineCount(), viewportHeight, a.viewport.YOffset())
	contentParts = append(contentParts, content)

	view := lipgloss.JoinVertical(
		lipgloss.Left,
		header,
		dialogContentStyle.Render(lipgloss.JoinVertical(lipgloss.Left, contentParts...)),
		helpView,
	)

	dialog := s.Dialog.View.Render(view)

	cur = InputCursor(s, cur)
	if cur != nil {
		cur.Y += descriptionHeight + a.focused*argumentsFieldHeight - a.viewport.YOffset() + 1
	}

	DrawCenterCursor(scr, area, dialog, cur)
	return cur
}

// StartLoading implements [LoadingDialog].
func (a *Arguments) StartLoading() tea.Cmd {
	if a.loading {
		return nil
	}
	a.loading = true
	return a.spinner.Tick
}

// StopLoading implements [LoadingDialog].
func (a *Arguments) StopLoading() {
	a.loading = false
}

// ShortHelp implements help.KeyMap.
func (a *Arguments) ShortHelp() []key.Binding {
	return []key.Binding{
		a.keyMap.Confirm,
		a.keyMap.Next,
		a.keyMap.Close,
	}
}

// FullHelp implements help.KeyMap.
func (a *Arguments) FullHelp() [][]key.Binding {
	return [][]key.Binding{
		{a.keyMap.Confirm, a.keyMap.Next, a.keyMap.Previous},
		{a.keyMap.Close},
	}
}
