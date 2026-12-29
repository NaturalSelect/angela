package dialog

import (
	"image"
	"strings"
	"testing"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/profiling"
	"github.com/NaturalSelect/angela/internal/ui/common"
)

func testArgumentList(specs ...commands.Argument) []commands.Argument {
	return specs
}

func newTestArguments(t *testing.T, args []commands.Argument, resultAction Action) *Arguments {
	t.Helper()
	com := &common.Common{Styles: testStyles()}
	return NewArguments(com, "My Command", "does a thing", args, resultAction)
}

func TestSubagentLimitsForm(t *testing.T) {
	t.Parallel()
	com := &common.Common{Styles: testStyles()}
	form := NewSubagentLimits(com, config.SubagentLimits{Depth: 3, MaxConcurrent: 14})
	scr := uv.NewScreenBuffer(80, 24)
	form.Draw(scr, scr.Bounds())
	view := ansi.Strip(scr.Render())
	require.Contains(t, view, "Subagent Depth")
	require.Contains(t, view, "Maximum Concurrent Subagents")
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	require.Nil(t, form.HandleMsg(enter))
	require.Equal(t, ActionSetSubagentLimits{Depth: 3, Max: 14}, form.HandleMsg(enter))

	for _, tc := range []struct{ depth, max string }{
		{"", "1"}, {"2", " "}, {"0.5", "2"}, {"2", "many"}, {"2", strings.Repeat("9", 30)},
	} {
		form.SetValue("DEPTH", tc.depth)
		form.SetValue("MAX", tc.max)
		form.focusInput(1)
		require.IsType(t, ActionCmd{}, form.HandleMsg(enter))
	}
	form.SetValue("DEPTH", " 0 ")
	form.SetValue("MAX", " 1 ")
	require.Equal(t, ActionSetSubagentLimits{Depth: 0, Max: 1}, form.HandleMsg(enter))
}

func TestArguments_ID(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "x", Title: "X"}), nil)
	require.Equal(t, ArgumentsID, a.ID())
}

// TestArguments_OnlyTheFirstInputStartsFocused verifies construction
// focuses exactly the first field.
func TestArguments_OnlyTheFirstInputStartsFocused(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "a", Title: "A"},
		commands.Argument{ID: "b", Title: "B"},
		commands.Argument{ID: "c", Title: "C"},
	), nil)

	require.True(t, a.inputs[0].Focused())
	require.False(t, a.inputs[1].Focused())
	require.False(t, a.inputs[2].Focused())
	require.Equal(t, 0, a.focused)
}

// TestArguments_NextAndPreviousWrapAcrossFields verifies focus
// navigation via HandleMsg wraps around in both directions and
// blurs/focuses the right inputs.
func TestArguments_NextAndPreviousWrapAcrossFields(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "a", Title: "A"},
		commands.Argument{ID: "b", Title: "B"},
	), nil)

	require.Nil(t, a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown}))
	require.Equal(t, 1, a.focused)
	require.False(t, a.inputs[0].Focused())
	require.True(t, a.inputs[1].Focused())

	require.Nil(t, a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown}))
	require.Equal(t, 0, a.focused, "next from the last field must wrap to the first")

	require.Nil(t, a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp}))
	require.Equal(t, 1, a.focused, "previous from the first field must wrap to the last")
}

func TestArguments_CloseKeyClosesTheDialog(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.Equal(t, ActionClose{}, action)
}

// TestArguments_ConfirmOnNonLastFieldJustAdvancesFocus verifies that
// pressing enter before the last field moves focus instead of
// submitting.
func TestArguments_ConfirmOnNonLastFieldJustAdvancesFocus(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "a", Title: "A"},
		commands.Argument{ID: "b", Title: "B"},
	), ActionRunCustomCommand{})

	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, action)
	require.Equal(t, 1, a.focused)
}

// TestArguments_ConfirmOnLastFieldSubmitsCustomCommandArgs verifies the
// happy path: every value typed into an input is collected under its
// argument ID and attached to the result action.
func TestArguments_ConfirmOnLastFieldSubmitsCustomCommandArgs(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "name", Title: "Name", Required: true},
	), ActionRunCustomCommand{Content: "echo {{name}}"})

	a.inputs[0].SetValue("world")
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	got, ok := action.(ActionRunCustomCommand)
	require.True(t, ok)
	require.Equal(t, "echo {{name}}", got.Content)
	require.Equal(t, map[string]string{"name": "world"}, got.Args)
}

// TestArguments_ConfirmOnLastFieldSubmitsMCPPromptArgs mirrors the
// custom-command case for the MCP prompt result action.
func TestArguments_ConfirmOnLastFieldSubmitsMCPPromptArgs(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "topic", Title: "Topic"},
	), ActionRunMCPPrompt{PromptID: "p1"})

	a.inputs[0].SetValue("go")
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	got, ok := action.(ActionRunMCPPrompt)
	require.True(t, ok)
	require.Equal(t, "p1", got.PromptID)
	require.Equal(t, map[string]string{"topic": "go"}, got.Args)
}

// TestArguments_MissingRequiredFieldWarnsInsteadOfSubmitting verifies
// that a blank required argument blocks submission with a warning
// command rather than returning the result action.
func TestArguments_MissingRequiredFieldWarnsInsteadOfSubmitting(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "name", Title: "Name", Required: true},
	), ActionRunCustomCommand{})

	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	cmdAction, ok := action.(ActionCmd)
	require.True(t, ok, "a missing required field must report a warning instead of submitting")
	require.NotNil(t, cmdAction.Cmd)
}

// TestArguments_ConfirmWithUnrecognizedResultActionJustWrapsFocus
// documents the fallback path: when resultAction is neither
// ActionRunCustomCommand nor ActionRunMCPPrompt, confirming on the
// last field falls through to focusInput instead of submitting.
func TestArguments_ConfirmWithUnrecognizedResultActionJustWrapsFocus(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), ActionClose{})

	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, action)
	require.Equal(t, 0, a.focused, "single field wraps back to itself")
}

// TestArguments_SetValue verifies that SetValue pre-fills the named
// input, that confirming submits the pre-filled value even if the
// user never types anything, and that an unknown argument ID is
// silently ignored.
func TestArguments_SetValue(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "OUTPUT", Title: "Output"},
	), ActionRunCustomCommand{Content: "x"})

	a.SetValue("OUTPUT", "/tmp/out.png")
	require.Equal(t, "/tmp/out.png", a.inputs[0].Value())

	a.SetValue("does-not-exist", "ignored")
	require.Equal(t, "/tmp/out.png", a.inputs[0].Value(), "unknown argument ID must not touch any input")

	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	got, ok := action.(ActionRunCustomCommand)
	require.True(t, ok)
	require.Equal(t, map[string]string{"OUTPUT": "/tmp/out.png"}, got.Args)
	require.Equal(t, "/tmp/out.png", a.Value("OUTPUT"))
	require.Equal(t, "", a.Value("does-not-exist"))
}

// TestArguments_ExportImageSubmitPreservesPreSetImageID verifies that
// when only an OUTPUT field is present (the picker-driven step 2 of
// the "Export Image" flow), confirming does not wipe out the ImageID
// the picker already set on the result action.
func TestArguments_ExportImageSubmitPreservesPreSetImageID(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "OUTPUT", Title: "Output Path"},
	), ActionExportImage{ImageID: "img_1a2b3c4d5e6f"})

	a.SetValue("OUTPUT", "/tmp/img_1a2b3c4d5e6f.png")
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	got, ok := action.(ActionExportImage)
	require.True(t, ok)
	require.Equal(t, "img_1a2b3c4d5e6f", got.ImageID, "ImageID must survive a step with no IMAGE_ID field")
	require.Equal(t, "/tmp/img_1a2b3c4d5e6f.png", got.Output)
}

// TestArguments_ExportReportSubmitPreservesPickedReport verifies that
// confirming the OUTPUT-only step of the "Export Report" flow keeps the
// report the picker already put on the result action.
func TestArguments_ExportReportSubmitPreservesPickedReport(t *testing.T) {
	t.Parallel()

	picked := tools.Report{ID: "rpt_1a2b3c4d", AgentType: "explore", Task: "find it", Content: "body"}
	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "OUTPUT", Title: "Output Path"},
	), ActionExportReport{Report: picked})

	a.SetValue("OUTPUT", "/tmp/rpt_1a2b3c4d.md")
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	got, ok := action.(ActionExportReport)
	require.True(t, ok)
	require.Equal(t, picked, got.Report, "the report must survive a step with no report field")
	require.Equal(t, "/tmp/rpt_1a2b3c4d.md", got.Output)
}

// TestArguments_ImportReportSubmitCarriesThePath verifies that confirming
// the "Import Report" step hands the typed file path back on the action.
func TestArguments_ImportReportSubmitCarriesThePath(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "PATH", Title: "Report File", Required: true},
	), ActionImportReport{})

	a.SetValue("PATH", "/tmp/rpt_1a2b3c4d.md")
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	got, ok := action.(ActionImportReport)
	require.True(t, ok, "expected ActionImportReport, got %T", action)
	require.Equal(t, "/tmp/rpt_1a2b3c4d.md", got.Path)
}

// TestArguments_ImportReportSubmitRejectsAnEmptyPath verifies that the
// required PATH field blocks the import instead of submitting an action
// whose empty path would reopen this very dialog.
func TestArguments_ImportReportSubmitRejectsAnEmptyPath(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "PATH", Title: "Report File", Required: true},
	), ActionImportReport{})

	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.IsType(t, ActionCmd{}, action, "an empty required field must warn, not submit")
}

// TestArguments_GenerateTitleSubmitCarriesTheTrimmedGuidance verifies that
// confirming the "Generate Session Title" step hands the typed guidance
// back on the action and marks the user as asked.
func TestArguments_GenerateTitleSubmitCarriesTheTrimmedGuidance(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "PROMPT", Title: "Prompt"},
	), ActionGenerateTitle{SessionID: "s1"})

	a.SetValue("PROMPT", "  the database migration ")
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	require.Equal(t, ActionGenerateTitle{SessionID: "s1", Guidance: "the database migration", Asked: true}, action)
}

// TestArguments_GenerateTitleSubmitAcceptsEmptyGuidance verifies that the
// prompt is optional: confirming it empty still submits, with Asked set so
// the caller does not ask again.
func TestArguments_GenerateTitleSubmitAcceptsEmptyGuidance(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "PROMPT", Title: "Prompt"},
	), ActionGenerateTitle{SessionID: "s1"})

	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	require.Equal(t, ActionGenerateTitle{SessionID: "s1", Asked: true}, action)
}

// TestArguments_DefaultKeyForwardsToFocusedInput verifies that
// unmatched keys (ordinary typing) are forwarded to the focused
// textinput.
func TestArguments_DefaultKeyForwardsToFocusedInput(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)
	action := a.HandleMsg(tea.KeyPressMsg{Code: 'x', Text: "x"})
	require.IsType(t, ActionCmd{}, action)
	require.Equal(t, "x", a.inputs[0].Value())
}

// TestArguments_PasteForwardsToFocusedInput verifies paste events reach
// the focused textinput.
func TestArguments_PasteForwardsToFocusedInput(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)
	action := a.HandleMsg(tea.PasteMsg{Content: "pasted"})
	require.IsType(t, ActionCmd{}, action)
	require.Equal(t, "pasted", a.inputs[0].Value())
}

func TestArguments_WidthIsIndependentOfResultAction(t *testing.T) {
	t.Parallel()

	com := &common.Common{Styles: testStyles()}
	action := ActionAskSideQuestion{}
	question := NewSideQuestion(com, action)
	standard := NewArguments(com, question.title, question.description, question.arguments, action)
	scr := uv.NewScreenBuffer(160, 24)
	standard.Draw(scr, scr.Bounds())
	question.Draw(scr, scr.Bounds())
	require.Equal(t, defaultInputWidth, standard.inputs[0].Width())
	require.Equal(t, maxInputWidth, question.inputs[0].Width())
}

func TestArguments_ResizeKeepsFocusedInputVisible(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "first", Title: "First"},
		commands.Argument{ID: "second", Title: "Second"},
	), nil)
	a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	a.HandleMsg(tea.PasteMsg{Content: "第二项"})
	a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyLeft})

	for _, height := range []int{24, 9, 5, 24} {
		scr := uv.NewScreenBuffer(60, height)
		cur := a.Draw(scr, scr.Bounds())
		require.NotNil(t, cur)
		require.Equal(t, "项", scr.CellAt(cur.X, cur.Y).Content)
		if height == 24 {
			view := ansi.Strip(scr.Render())
			require.Contains(t, view, "does a thing")
			require.Contains(t, view, "First")
		}
	}
}

// TestArguments_LongInputKeepsTheCursorInsideTheDialog verifies that text
// wider than the field, double-width runes included, scrolls under a cursor
// that stays on the rune being edited.
func TestArguments_LongInputKeepsTheCursorInsideTheDialog(t *testing.T) {
	t.Parallel()

	for _, width := range []int{100, 30} {
		a := newTestArguments(t, testArgumentList(commands.Argument{ID: "q", Title: "Question"}), nil)
		requireCursorOnRune := func() {
			t.Helper()
			scr := uv.NewScreenBuffer(width, 20)
			cur := a.Draw(scr, scr.Bounds())

			want := " "
			if value := []rune(a.inputs[0].Value()); a.inputs[0].Position() < len(value) {
				want = string(value[a.inputs[0].Position()])
			}
			require.Equal(t, want, scr.CellAt(cur.X, cur.Y).Content)
			require.Contains(t, ansi.Strip(scr.Render()), "╮", "the right border must stay on screen")
		}
		press := func(code rune, times int) {
			for range times {
				a.HandleMsg(tea.KeyPressMsg{Code: code})
				requireCursorOnRune()
			}
		}

		a.HandleMsg(tea.PasteMsg{Content: strings.Repeat("abc这是一个很长的问题", 8) + "end"})
		requireCursorOnRune()

		press(tea.KeyLeft, 40)
		a.HandleMsg(tea.PasteMsg{Content: "插入中文"})
		requireCursorOnRune()
		press(tea.KeyHome, 1)
		press(tea.KeyRight, 40)
		press(tea.KeyEnd, 1)
		press(tea.KeyBackspace, 40)
	}
}

// TestArguments_StartLoadingIsIdempotentUntilStopped verifies the
// LoadingDialog contract: the first StartLoading call arms the spinner,
// subsequent calls while already loading are no-ops, and StopLoading
// resets the flag.
func TestArguments_StartLoadingIsIdempotentUntilStopped(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)

	cmd := a.StartLoading()
	require.NotNil(t, cmd)
	require.True(t, a.loading)

	require.Nil(t, a.StartLoading(), "starting again while already loading is a no-op")

	a.StopLoading()
	require.False(t, a.loading)
}

// TestArguments_SpinnerTickOnlyAnimatesWhileLoading verifies the
// spinner.TickMsg branch is gated on the loading flag.
func TestArguments_SpinnerTickOnlyAnimatesWhileLoading(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)

	require.Nil(t, a.HandleMsg(spinner.TickMsg{}), "ticks are ignored while not loading")

	a.StartLoading()
	action := a.HandleMsg(spinner.TickMsg{ID: a.spinner.ID()})
	require.IsType(t, ActionCmd{}, action)
}

// TestArguments_ScrollingKeepsTheFocusedFieldVisible drives focus
// through many fields inside a short viewport and asserts the
// invariant ensureFieldVisible exists to guarantee: whichever field is
// focused must be scrolled into view.
func TestArguments_ScrollingKeepsTheFocusedFieldVisible(t *testing.T) {
	t.Parallel()

	specs := make([]commands.Argument, 12)
	for i := range specs {
		specs[i] = commands.Argument{ID: string(rune('a' + i)), Title: string(rune('a' + i))}
	}
	a := newTestArguments(t, specs, nil)

	const w, h = 60, 14
	scr := uv.NewScreenBuffer(w, h)
	a.Draw(scr, image.Rect(0, 0, w, h))
	require.Less(t, a.viewport.Height(), len(specs)*argumentsFieldHeight, "the viewport must be shorter than the full field list to exercise scrolling")

	for range specs {
		a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
		require.True(t, a.isFieldVisible(a.focused), "the focused field must always be scrolled into view")
	}
	require.Equal(t, 0, a.focused, "cycling through every field returns focus to the first")
}

// TestArguments_WheelScrollRefocusesWhenFocusedFieldLeavesView verifies
// that scrolling the mouse wheel away from the focused field re-anchors
// focus onto whichever field becomes visible.
func TestArguments_WheelScrollRefocusesWhenFocusedFieldLeavesView(t *testing.T) {
	t.Parallel()

	specs := make([]commands.Argument, 12)
	for i := range specs {
		specs[i] = commands.Argument{ID: string(rune('a' + i)), Title: string(rune('a' + i))}
	}
	a := newTestArguments(t, specs, nil)

	const w, h = 60, 14
	scr := uv.NewScreenBuffer(w, h)
	a.Draw(scr, image.Rect(0, 0, w, h))
	require.True(t, a.isFieldVisible(0))
	require.Equal(t, 0, a.focused)

	action := a.HandleMsg(common.CoalescedWheelMsg{
		Mouse:  tea.Mouse{Button: tea.MouseWheelDown},
		DeltaY: 1,
	})
	require.Nil(t, action)
	require.False(t, a.isFieldVisible(0), "the wheel scroll must have moved field 0 out of view")
	require.True(t, a.isFieldVisible(a.focused), "wheel scrolling must keep focus on a visible field")
	require.NotEqual(t, 0, a.focused, "the focus must move off the now-hidden first field")
}

// TestArguments_WheelScrollUpRefocusesUsingBottomEdge is the
// symmetric case: scrolling up while focused on the last field
// pushes it below the (now higher) viewport, so
// findVisibleFieldByOffset must anchor from the viewport's bottom
// edge (fromTop=false) rather than its top.
func TestArguments_WheelScrollUpRefocusesUsingBottomEdge(t *testing.T) {
	t.Parallel()

	specs := make([]commands.Argument, 12)
	for i := range specs {
		specs[i] = commands.Argument{ID: string(rune('a' + i)), Title: string(rune('a' + i))}
	}
	a := newTestArguments(t, specs, nil)

	const w, h = 60, 14
	scr := uv.NewScreenBuffer(w, h)
	a.Draw(scr, image.Rect(0, 0, w, h))

	for range len(specs) - 1 {
		a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	require.Equal(t, len(specs)-1, a.focused)
	require.True(t, a.isFieldVisible(a.focused))

	action := a.HandleMsg(common.CoalescedWheelMsg{
		Mouse:  tea.Mouse{Button: tea.MouseWheelUp},
		DeltaY: -1,
	})
	require.Nil(t, action)
	require.True(t, a.isFieldVisible(a.focused), "wheel scrolling must keep focus on a visible field")
}

// TestArguments_Draw verifies the title, description, field labels, and
// required marker all render.
func TestArguments_Draw(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "name", Title: "user_name", Description: "who to greet", Required: true},
	), nil)

	const w, h = 80, 24
	scr := uv.NewScreenBuffer(w, h)
	cur := a.Draw(scr, image.Rect(0, 0, w, h))
	require.NotNil(t, cur, "the focused input should report a cursor position")

	view := ansi.Strip(scr.Render())
	require.Contains(t, view, "My Command")
	require.Contains(t, view, "does a thing")
	require.Contains(t, view, "User Name")
	require.Contains(t, view, "who to greet")
}

// TestArguments_CursorAccountsForWideRunes verifies that the focused
// field's screen cursor lands past double-width runes (CJK text) by
// their real display width, not by rune count.
func TestArguments_CursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	const w, h = 80, 24

	aASCII := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)
	for _, r := range "abc" {
		aASCII.HandleMsg(keyMsg(r))
	}
	scrASCII := uv.NewScreenBuffer(w, h)
	curASCII := aASCII.Draw(scrASCII, image.Rect(0, 0, w, h))
	require.NotNil(t, curASCII)

	aCJK := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)
	aCJK.HandleMsg(tea.PasteMsg{Content: "不好呀"})
	scrCJK := uv.NewScreenBuffer(w, h)
	curCJK := aCJK.Draw(scrCJK, image.Rect(0, 0, w, h))
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}

func TestArguments_ShortAndFullHelp(t *testing.T) {
	t.Parallel()

	a := newTestArguments(t, testArgumentList(commands.Argument{ID: "a", Title: "A"}), nil)
	require.Len(t, a.ShortHelp(), 3)

	full := a.FullHelp()
	require.Len(t, full, 2)
	require.Len(t, full[0], 3)
	require.Len(t, full[1], 1)
}

// TestArguments_ExportProfileSubmitKeepsPickedProfileAndParsesSeconds
// verifies the "Export Profile" step keeps the profile the picker chose and
// turns the SECONDS field into a number.
func TestArguments_ExportProfileSubmitKeepsPickedProfileAndParsesSeconds(t *testing.T) {
	t.Parallel()

	picked := profiling.Profile{Name: "cpu", Timed: true}
	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "OUTPUT", Title: "Output Path"},
		commands.Argument{ID: "SECONDS", Title: "Seconds"},
	), ActionExportProfile{Profile: picked})

	a.SetValue("OUTPUT", "/tmp/cpu.pb.gz")
	a.SetValue("SECONDS", " 12 ")
	a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	got, ok := action.(ActionExportProfile)
	require.True(t, ok, "got %T", action)
	require.Equal(t, picked, got.Profile)
	require.Equal(t, "/tmp/cpu.pb.gz", got.Output)
	require.Equal(t, 12, got.Seconds)
}

// TestArguments_ExportProfileSnapshotHasNoSeconds verifies a snapshot
// profile, whose step has only an OUTPUT field, submits with no duration.
func TestArguments_ExportProfileSnapshotHasNoSeconds(t *testing.T) {
	t.Parallel()

	picked := profiling.Profile{Name: "heap"}
	a := newTestArguments(t, testArgumentList(
		commands.Argument{ID: "OUTPUT", Title: "Output Path"},
	), ActionExportProfile{Profile: picked})

	a.SetValue("OUTPUT", "/tmp/heap.pb.gz")
	got, ok := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionExportProfile)
	require.True(t, ok)
	require.Equal(t, picked, got.Profile)
	require.Zero(t, got.Seconds)
}

// TestArguments_ExportProfileRejectsBadSeconds verifies a duration that is
// not a positive whole number keeps the dialog open with a warning instead
// of starting a recording.
func TestArguments_ExportProfileRejectsBadSeconds(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"abc", "0", "-5", "1.5", ""} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()
			a := newTestArguments(t, testArgumentList(
				commands.Argument{ID: "OUTPUT", Title: "Output Path"},
				commands.Argument{ID: "SECONDS", Title: "Seconds"},
			), ActionExportProfile{Profile: profiling.Profile{Name: "cpu", Timed: true}})

			a.SetValue("OUTPUT", "/tmp/cpu.pb.gz")
			a.SetValue("SECONDS", bad)
			a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
			action := a.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

			require.IsType(t, ActionCmd{}, action, "a bad duration must not produce an export action")
		})
	}
}
