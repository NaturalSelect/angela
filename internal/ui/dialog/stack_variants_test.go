package dialog

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"
	"github.com/stretchr/testify/require"
)

var (
	keySpace     = tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	keyEnter     = tea.KeyPressMsg{Code: tea.KeyEnter}
	keyUp        = tea.KeyPressMsg{Code: tea.KeyUp}
	keyDown      = tea.KeyPressMsg{Code: tea.KeyDown}
	keyShiftUp   = tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift}
	keyShiftDown = tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift}
)

// stackingTestModel offers two reasoning levels and three custom variants.
// The list order is low, high, deep, fast, mcp.
func stackingTestModel() config.ProviderModel {
	return config.ProviderModel{
		Model: catwalk.Model{
			Name:            "GPT-5",
			ReasoningLevels: []string{"low", "high"},
		},
		Variants: map[string]config.SelectedModelOverride{
			"deep": {Think: new(true), MaxTokens: new(int64(32000))},
			"fast": {Think: new(false), Temperature: new(0.0)},
			"mcp":  {AnthropicBeta: &config.AnthropicBeta{Enable: []string{"mcp-client"}}},
		},
	}
}

func newTestStackVariants(t *testing.T, current ...string) *StackVariants {
	t.Helper()
	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	return NewStackVariants(com, stackingTestModel(), config.VariantStack(current))
}

// variantRows lists the visible rows top to bottom, the baseline as "".
func variantRows(v *StackVariants) []string {
	var names []string
	for _, item := range v.list.FilteredItems() {
		names = append(names, item.(*StackVariantItem).variant)
	}
	return names
}

func focusedName(t *testing.T, v *StackVariants) string {
	t.Helper()
	item := v.selectedVariant()
	require.NotNil(t, item)
	return item.variant
}

// focusRow walks the cursor down to the named row.
func focusRow(t *testing.T, v *StackVariants, name string) {
	t.Helper()
	for range v.list.FilteredItems() {
		if focusedName(t, v) == name {
			return
		}
		v.HandleMsg(keyDown)
	}
	require.FailNow(t, "row not found", name)
}

func applied(t *testing.T, v *StackVariants) config.VariantStack {
	t.Helper()
	action, ok := v.HandleMsg(keyEnter).(ActionSelectVariants)
	require.True(t, ok)
	return action.Variants
}

func drawStackVariants(v *StackVariants, w, h int) (uv.ScreenBuffer, string) {
	scr := uv.NewScreenBuffer(w, h)
	v.Draw(scr, uv.Rect(0, 0, w, h))
	return scr, ansi.Strip(scr.Render())
}

func TestNewStackVariants_PinsTheCurrentStackAtTheTop(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "fast", "high")

	require.Equal(t, []string{"", "fast", "high", "low", "deep", "mcp"}, variantRows(v))
	require.Equal(t, "fast", focusedName(t, v), "the cursor opens on the first staged row")
}

func TestNewStackVariants_OpensOnTheBaselineWithoutAStack(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)

	require.Equal(t, []string{"", "low", "high", "deep", "fast", "mcp"}, variantRows(v))
	require.Equal(t, "", focusedName(t, v))
}

func TestNewStackVariants_DropsNamesTheModelDoesNotOffer(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "ghost", "deep", "deep")

	require.Equal(t, config.VariantStack{"deep"}, applied(t, v))
}

func TestStackVariants_ID(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	require.Equal(t, StackVariantsID, v.ID())
}

func TestStackVariants_HandleMsg_Close(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	require.Equal(t, ActionClose{}, v.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

func TestStackVariants_HandleMsg_NavigationWraps(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	require.Equal(t, "", focusedName(t, v))

	v.HandleMsg(keyUp)
	require.Equal(t, "mcp", focusedName(t, v))

	v.HandleMsg(keyDown)
	require.Equal(t, "", focusedName(t, v))
}

func TestStackVariants_Space_AddsToTheEndOfTheStack(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	focusRow(t, v, "high")
	v.HandleMsg(keySpace)

	require.Equal(t, []string{"", "high", "low", "deep", "fast", "mcp"}, variantRows(v))
	require.Equal(t, "high", focusedName(t, v), "the cursor follows the row to its new place")

	focusRow(t, v, "deep")
	v.HandleMsg(keySpace)
	require.Equal(t, []string{"", "high", "deep", "low", "fast", "mcp"}, variantRows(v))
	require.Equal(t, config.VariantStack{"high", "deep"}, applied(t, v))
}

func TestStackVariants_Space_RemovesAStagedVariant(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high", "deep")
	require.Equal(t, "high", focusedName(t, v))
	v.HandleMsg(keySpace)

	require.Equal(t, []string{"", "deep", "low", "high", "fast", "mcp"}, variantRows(v))
	require.Equal(t, "high", focusedName(t, v))
	require.Equal(t, config.VariantStack{"deep"}, applied(t, v))
}

func TestStackVariants_Space_OnTheBaselineEmptiesTheStack(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high", "deep")
	v.HandleMsg(keyUp)
	require.Equal(t, "", focusedName(t, v))
	v.HandleMsg(keySpace)

	require.Equal(t, []string{"", "low", "high", "deep", "fast", "mcp"}, variantRows(v))
	require.Equal(t, "", focusedName(t, v))
	require.Empty(t, applied(t, v))
}

func TestStackVariants_Space_OnTheBaselineOfAnEmptyStackChangesNothing(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	v.HandleMsg(keySpace)

	require.Equal(t, []string{"", "low", "high", "deep", "fast", "mcp"}, variantRows(v))
	require.Empty(t, applied(t, v))
}

func TestStackVariants_ShiftArrows_ReorderTheFocusedVariant(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "low", "high", "deep")
	focusRow(t, v, "deep")

	v.HandleMsg(keyShiftUp)
	require.Equal(t, []string{"", "low", "deep", "high", "fast", "mcp"}, variantRows(v))
	require.Equal(t, "deep", focusedName(t, v))

	v.HandleMsg(keyShiftUp)
	v.HandleMsg(keyShiftUp)
	require.Equal(t, []string{"", "deep", "low", "high", "fast", "mcp"}, variantRows(v), "the top is a stop, not a wrap")

	v.HandleMsg(keyShiftDown)
	require.Equal(t, config.VariantStack{"low", "deep", "high"}, applied(t, v))
}

func TestStackVariants_ShiftArrows_LeaveOtherRowsAlone(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "low", "high")
	v.HandleMsg(keyUp)
	v.HandleMsg(keyShiftDown)
	require.Equal(t, "", focusedName(t, v), "the baseline does not move")

	focusRow(t, v, "mcp")
	v.HandleMsg(keyShiftUp)
	require.Equal(t, []string{"", "low", "high", "deep", "fast", "mcp"}, variantRows(v), "an unstaged row does not move")

	focusRow(t, v, "high")
	v.HandleMsg(keyShiftDown)
	require.Equal(t, config.VariantStack{"low", "high"}, applied(t, v), "the bottom is a stop")
}

func TestStackVariants_Enter_AppliesTheWholeStackOnce(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high")
	focusRow(t, v, "fast")
	v.HandleMsg(keySpace)

	got := applied(t, v)
	require.Equal(t, config.VariantStack{"high", "fast"}, got)

	action := v.HandleMsg(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl})
	require.Equal(t, ActionSelectVariants{Variants: got}, action, "ctrl+y applies as enter does")
}

func TestStackVariants_Escape_AppliesNothing(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high")
	v.HandleMsg(keyUp)
	v.HandleMsg(keySpace)

	require.Equal(t, ActionClose{}, v.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

func TestStackVariants_ForAgentModel(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high")
	require.Equal(t, StackVariantsID, v.ID())

	model := config.SelectedModel{Provider: "acme", Model: "big"}
	v.ForAgentModel("reviewer", model)
	require.Equal(t, AgentModelStackVariantsID, v.ID())

	focusRow(t, v, "deep")
	v.HandleMsg(keySpace)
	action, ok := v.HandleMsg(keyEnter).(ActionSelectAgentModelVariant)
	require.True(t, ok)
	require.Equal(t, "reviewer", action.AgentID)
	require.Equal(t, model, action.Model)
	require.Equal(t, config.VariantStack{"high", "deep"}, action.Variants)
}

func TestStackVariants_TypingFilters(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	for _, r := range "fas" {
		action := v.HandleMsg(keyMsg(r))
		_, ok := action.(ActionCmd)
		require.True(t, ok)
	}

	require.Equal(t, []string{"fast"}, variantRows(v))
	require.Equal(t, "fast", focusedName(t, v))
}

func TestStackVariants_Space_TogglesAFilteredRowAndClearsTheFilter(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	for _, r := range "fas" {
		v.HandleMsg(keyMsg(r))
	}
	v.HandleMsg(keySpace)

	require.Empty(t, v.input.Value())
	require.Equal(t, []string{"", "fast", "low", "high", "deep", "mcp"}, variantRows(v))
	require.Equal(t, "fast", focusedName(t, v))
	require.Equal(t, config.VariantStack{"fast"}, applied(t, v))
}

func TestStackVariants_Draw_ShowsTheStackWithItsResult(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high", "deep", "fast")
	_, content := drawStackVariants(v, 80, 24)

	require.Contains(t, content, "Stack Variants…")
	require.Contains(t, content, "GPT-5")
	require.Contains(t, content, "○ Baseline")
	require.Contains(t, content, "1 high")
	require.Contains(t, content, "2 deep")
	require.Contains(t, content, "3 fast")
	require.Contains(t, content, "· low")
	require.Contains(t, content, "· mcp")
	require.Contains(t, content, "think off · temp 0")
	require.Contains(t, content, "beta +mcp-client")
	require.Contains(t, content, "= effort high · max 32k · think off · temp 0",
		"deep's think is overridden, so the result leaves it out")
}

func TestStackVariants_Draw_AnEmptyStackReadsAsBaseline(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	_, content := drawStackVariants(v, 80, 24)

	require.Contains(t, content, "◉ Baseline")
	require.Contains(t, content, "= baseline")
}

func TestStackVariants_Draw_AStackThatSetsNothingSaysSo(t *testing.T) {
	t.Parallel()

	model := stackingTestModel()
	model.Variants["plain"] = config.SelectedModelOverride{}
	s := styles.CharmtonePantera()
	v := NewStackVariants(&common.Common{Styles: &s}, model, config.VariantStack{"plain"})

	_, content := drawStackVariants(v, 80, 24)
	require.Contains(t, content, "= no changes")
}

func TestStackVariants_Draw_StrikesThroughASettingALaterVariantOverrides(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "deep", "fast")
	scr, content := drawStackVariants(v, 80, 24)

	attrsAt := func(line, text string) uint8 {
		t.Helper()
		for y, l := range strings.Split(content, "\n") {
			if strings.Contains(l, line) {
				x := len([]rune(l[:strings.Index(l, text)]))
				return scr.CellAt(x, y).Style.Attrs
			}
		}
		require.FailNow(t, "line not found", line)
		return 0
	}

	require.NotZero(t, attrsAt("1 deep", "think on")&uv.AttrStrikethrough, "think is overridden by fast")
	require.Zero(t, attrsAt("1 deep", "max 32k")&uv.AttrStrikethrough)
	require.Zero(t, attrsAt("2 fast", "think off")&uv.AttrStrikethrough)
}

// A focused row must keep its background across every piece, because a
// nested style would reset it for the rest of the line.
func TestStackVariants_Draw_TheFocusedRowKeepsItsBackground(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high", "deep", "fast")
	scr, content := drawStackVariants(v, 80, 24)

	selected := styles.CharmtonePantera().Dialog.SelectedItem.GetBackground()
	wantR, wantG, wantB, _ := selected.RGBA()

	for y, line := range strings.Split(content, "\n") {
		if !strings.Contains(line, "1 high") {
			continue
		}
		runes := []rune(line)
		first := slices.Index(runes, '│') + 1
		last := slices.Index(runes, '│')
		for i := len(runes) - 1; i >= 0; i-- {
			if runes[i] == '│' {
				last = i
				break
			}
		}
		require.Greater(t, last-first, 40)
		for x := first; x < last; x++ {
			r, g, b, _ := scr.CellAt(x, y).Style.Bg.RGBA()
			require.Equal(t, [3]uint32{wantR, wantG, wantB}, [3]uint32{r, g, b}, "column %d", x)
		}
		return
	}
	require.FailNow(t, "focused row not drawn")
}

func TestStackVariants_Draw_KeepsResultAndHelpInsideASmallScreen(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t, "high", "deep")
	_, content := drawStackVariants(v, 60, 12)
	lines := strings.Split(content, "\n")

	index := func(substr string) int {
		for i, l := range lines {
			if strings.Contains(l, substr) {
				return i
			}
		}
		return -1
	}
	result, helpLine, border := index("= effort"), index("esc"), index("╰")
	require.NotEqual(t, -1, result)
	require.NotEqual(t, -1, helpLine)
	require.NotEqual(t, -1, border)
	require.Less(t, result, helpLine)
	require.Less(t, helpLine, border)
}

func TestStackVariants_Help(t *testing.T) {
	t.Parallel()

	v := newTestStackVariants(t)
	_, content := drawStackVariants(v, 80, 24)
	for _, hint := range []string{"space toggle", "shift+↑↓ reorder", "enter apply", "esc"} {
		require.Contains(t, content, hint)
	}

	var flat []string
	for _, row := range v.FullHelp() {
		for _, b := range row {
			flat = append(flat, b.Help().Key)
		}
	}
	require.Contains(t, flat, "enter")
	require.Contains(t, flat, "space")
	require.Contains(t, flat, "shift+↑")
	require.Contains(t, flat, "shift+↓")
}

func TestStackVariantItem_ID(t *testing.T) {
	t.Parallel()

	require.Equal(t, baselineVariantTitle, (&StackVariantItem{}).ID())
	require.Equal(t, "medium", (&StackVariantItem{variant: "medium"}).ID())
}

func TestStackVariantItem_Render_FillsExactlyTheWidth(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	item := &StackVariantItem{
		variant:    "deep",
		ordinal:    1,
		badgeWidth: 1,
		nameWidth:  8,
		t:          &s,
		effects:    []variantEffect{{text: "think on"}, {text: "max 32k"}},
	}
	for _, focused := range []bool{false, true} {
		item.SetFocused(focused)
		for _, width := range []int{12, 30, 60} {
			row := item.Render(width)
			require.Equal(t, width, ansi.StringWidth(row), "focused=%v width=%d", focused, width)
		}
	}
}

func TestStackVariantItem_Render_UnderlinesTheMatchedRunes(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	item := &StackVariantItem{variant: "deep", badgeWidth: 1, nameWidth: 8, t: &s}
	plain := item.Render(30)

	item.SetMatch(fuzzy.Match{Str: "deep", MatchedIndexes: []int{0, 1}})
	matched := item.Render(30)

	require.NotEqual(t, plain, matched)
	require.Equal(t, ansi.Strip(plain), ansi.Strip(matched))
}

func TestStackVariants_CursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	vASCII := newTestStackVariants(t)
	for _, r := range "abc" {
		vASCII.HandleMsg(keyMsg(r))
	}
	curASCII := vASCII.Cursor()
	require.NotNil(t, curASCII)

	vCJK := newTestStackVariants(t)
	for _, r := range "不好呀" {
		vCJK.HandleMsg(keyMsg(r))
	}
	curCJK := vCJK.Cursor()
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}
