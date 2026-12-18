package dialog

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// newTestVariants opens the picker on the model of stackingTestModel, whose
// rows are Baseline, low, high, deep, fast, mcp and the stacking entry.
func newTestVariants(t *testing.T, current ...string) *Variants {
	t.Helper()
	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	v, err := NewVariants(com, stackingTestModel(), config.VariantStack(current))
	require.NoError(t, err)
	return v
}

func pickerRows(v *Variants) []string {
	var ids []string
	for _, item := range v.list.FilteredItems() {
		ids = append(ids, item.(*VariantItem).ID())
	}
	return ids
}

func focusedRow(t *testing.T, v *Variants) *VariantItem {
	t.Helper()
	item, ok := v.list.SelectedItem().(*VariantItem)
	require.True(t, ok)
	return item
}

// focusPickerRow moves the cursor down to the row with the given ID.
func focusPickerRow(t *testing.T, v *Variants, id string) {
	t.Helper()
	for range v.list.FilteredItems() {
		if focusedRow(t, v).ID() == id {
			return
		}
		v.HandleMsg(keyDown)
	}
	require.FailNow(t, "row not found", id)
}

func TestNewVariants_RequiresAtLeastOneVariant(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	_, err := NewVariants(com, config.ProviderModel{}, nil)
	require.ErrorContains(t, err, "this model offers no variants")
}

func TestNewVariants_EndsWithTheStackingEntry(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)
	require.Equal(t,
		[]string{baselineVariantTitle, "low", "high", "deep", "fast", "mcp", stackVariantsTitle},
		pickerRows(v))
}

func TestNewVariants_FocusesWhatIsInEffect(t *testing.T) {
	t.Parallel()

	t.Run("a named variant", func(t *testing.T) {
		t.Parallel()
		item := focusedRow(t, newTestVariants(t, "high"))
		require.Equal(t, "high", item.variant)
		require.True(t, item.isCurrent)
	})

	t.Run("the baseline", func(t *testing.T) {
		t.Parallel()
		item := focusedRow(t, newTestVariants(t))
		require.Equal(t, "", item.variant)
		require.False(t, item.stack)
		require.True(t, item.isCurrent)
	})

	t.Run("a stack of several variants focuses the stacking entry and names it", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "high", "deep")
		item := focusedRow(t, v)
		require.True(t, item.stack)
		require.Equal(t, "high + deep", item.info)

		for _, row := range v.list.FilteredItems() {
			require.False(t, row.(*VariantItem).isCurrent, "no single row is the stack")
		}
	})

	t.Run("names the model does not offer are ignored", func(t *testing.T) {
		t.Parallel()
		item := focusedRow(t, newTestVariants(t, "ghost"))
		require.Equal(t, "", item.variant)
		require.True(t, item.isCurrent)
	})
}

func TestVariants_ID(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)
	require.Equal(t, VariantsID, v.ID())
}

func TestVariants_HandleMsg_Close(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)
	require.Equal(t, ActionClose{}, v.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

func TestVariants_HandleMsg_NavigationWrapsThroughTheStackingEntry(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)
	require.Equal(t, baselineVariantTitle, focusedRow(t, v).ID(), "the baseline leads the list")

	v.HandleMsg(keyUp)
	require.True(t, focusedRow(t, v).stack, "up from the baseline wraps to the last row")

	v.HandleMsg(keyDown)
	require.Equal(t, baselineVariantTitle, focusedRow(t, v).ID())
}

func TestVariants_HandleMsg_Select(t *testing.T) {
	t.Parallel()

	t.Run("no matching row produces no action", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t)
		for _, r := range "no-match" {
			v.HandleMsg(keyMsg(r))
		}
		require.Empty(t, pickerRows(v))
		require.Nil(t, v.HandleMsg(keyEnter))
	})

	t.Run("a named variant is a stack of one", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t)
		focusPickerRow(t, v, "low")

		action := v.HandleMsg(keyEnter)
		require.Equal(t, ActionSelectVariants{Variants: config.VariantStack{"low"}}, action)
	})

	t.Run("a pick replaces the whole stack in effect", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "high", "deep")
		focusPickerRow(t, v, "mcp")

		action := v.HandleMsg(keyEnter)
		require.Equal(t, ActionSelectVariants{Variants: config.VariantStack{"mcp"}}, action)
	})

	t.Run("the baseline is the empty stack", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "low")
		focusPickerRow(t, v, baselineVariantTitle)
		require.Equal(t, "", focusedRow(t, v).variant)

		action, ok := v.HandleMsg(keyEnter).(ActionSelectVariants)
		require.True(t, ok)
		require.Empty(t, action.Variants)
	})
}

func TestVariants_StackingEntry_OpensTheStackingDialogOnTheStackInEffect(t *testing.T) {
	t.Parallel()

	t.Run("several variants", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "high", "deep")
		action, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
		require.True(t, ok)

		stack := action.Dialog
		require.NotNil(t, stack)
		require.Equal(t, StackVariantsID, stack.ID())
		require.Equal(t, config.VariantStack{"high", "deep"}, stack.staged)
		require.Equal(t, "GPT-5", stack.model.Name)
	})

	t.Run("a single variant", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "high")
		focusPickerRow(t, v, stackVariantsTitle)

		action, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
		require.True(t, ok)
		require.Equal(t, config.VariantStack{"high"}, action.Dialog.staged)
	})

	t.Run("no variant", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t)
		focusPickerRow(t, v, stackVariantsTitle)

		action, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
		require.True(t, ok)
		require.Empty(t, action.Dialog.staged)
	})
}

func TestVariants_StackingEntry_EachVisitStartsFromTheStackInEffect(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t, "high", "deep")
	first, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
	require.True(t, ok)
	first.Dialog.HandleMsg(keySpace)

	second, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
	require.True(t, ok)
	require.NotSame(t, first.Dialog, second.Dialog)
	require.Equal(t, config.VariantStack{"high", "deep"}, second.Dialog.staged,
		"edits abandoned with esc must not leak into the next visit")
}

func TestVariants_ForAgentModel(t *testing.T) {
	t.Parallel()

	model := config.SelectedModel{Provider: "acme", Model: "big"}

	t.Run("the id changes", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t)
		require.Equal(t, VariantsID, v.ID())
		v.ForAgentModel("reviewer", model)
		require.Equal(t, AgentModelVariantsID, v.ID())
	})

	t.Run("a pick reports the agent model", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t)
		v.ForAgentModel("reviewer", model)
		focusPickerRow(t, v, "low")

		action, ok := v.HandleMsg(keyEnter).(ActionSelectAgentModelVariant)
		require.True(t, ok)
		require.Equal(t, ActionSelectAgentModelVariant{
			AgentID: "reviewer", Model: model, Variants: config.VariantStack{"low"},
		}, action)
	})

	t.Run("the stacking dialog keeps the target", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "high", "deep")
		v.ForAgentModel("reviewer", model)

		action, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
		require.True(t, ok)
		stack := action.Dialog
		require.Equal(t, AgentModelStackVariantsID, stack.ID())

		focusRow(t, stack, "mcp")
		stack.HandleMsg(keySpace)
		applied, ok := stack.HandleMsg(keyEnter).(ActionSelectAgentModelVariant)
		require.True(t, ok)
		require.Equal(t, ActionSelectAgentModelVariant{
			AgentID: "reviewer", Model: model, Variants: config.VariantStack{"high", "deep", "mcp"},
		}, applied)
	})
}

func TestVariants_HandleMsg_TypingFilters(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)
	for _, r := range "fast" {
		action := v.HandleMsg(keyMsg(r))
		_, ok := action.(ActionCmd)
		require.True(t, ok)
	}

	require.Equal(t, []string{"fast"}, pickerRows(v))
	require.Equal(t, "fast", focusedRow(t, v).variant)
}

func TestVariants_HandleMsg_FilterFindsTheStackingEntry(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)
	for _, r := range "stack" {
		v.HandleMsg(keyMsg(r))
	}

	require.Equal(t, []string{stackVariantsTitle}, pickerRows(v))
	_, ok := v.HandleMsg(keyEnter).(ActionOpenStackVariants)
	require.True(t, ok)
}

func TestVariants_Draw(t *testing.T) {
	t.Parallel()

	t.Run("lists every row and marks the current one", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "low")
		scr := uv.NewScreenBuffer(60, 16)
		v.Draw(scr, uv.Rect(0, 0, 60, 16))

		content := ansi.Strip(scr.Render())
		require.Contains(t, content, "Select Variant")
		require.Contains(t, content, baselineVariantTitle)
		require.Contains(t, content, "low")
		require.Contains(t, content, "high")
		require.Contains(t, content, stackVariantsTitle)
		require.Contains(t, content, "current")
	})

	t.Run("a stack is named on the stacking entry", func(t *testing.T) {
		t.Parallel()
		v := newTestVariants(t, "high", "deep")
		scr := uv.NewScreenBuffer(60, 16)
		v.Draw(scr, uv.Rect(0, 0, 60, 16))

		content := ansi.Strip(scr.Render())
		require.Contains(t, content, stackVariantsTitle)
		require.Contains(t, content, "high + deep")
		require.NotContains(t, content, "current")
	})
}

func TestVariants_Help(t *testing.T) {
	t.Parallel()

	v := newTestVariants(t)

	require.Len(t, v.ShortHelp(), 3)

	var flat []string
	for _, row := range v.FullHelp() {
		for _, b := range row {
			flat = append(flat, b.Help().Key)
		}
	}
	require.Contains(t, flat, v.keyMap.Select.Help().Key)
	require.Contains(t, flat, v.keyMap.Close.Help().Key)
}

func TestVariantItem_ID(t *testing.T) {
	t.Parallel()

	require.Equal(t, baselineVariantTitle, (&VariantItem{variant: ""}).ID())
	require.Equal(t, "medium", (&VariantItem{variant: "medium"}).ID())
	require.Equal(t, stackVariantsTitle, (&VariantItem{stack: true}).ID())
}

func TestVariantItem_Render(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()
	current := &VariantItem{title: "Medium", info: "GPT-5", isCurrent: true, t: &s}
	require.Contains(t, ansi.Strip(current.Render(40)), "current")
	require.NotContains(t, ansi.Strip(current.Render(40)), "GPT-5")

	other := &VariantItem{title: "High", info: "GPT-5", t: &s}
	require.Contains(t, ansi.Strip(other.Render(40)), "GPT-5")
}

func TestVariantItem_Finished(t *testing.T) {
	t.Parallel()

	item := &VariantItem{variant: "medium"}
	require.True(t, item.Finished())
}

func TestVariants_CursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	vASCII := newTestVariants(t)
	for _, r := range "abc" {
		vASCII.HandleMsg(keyMsg(r))
	}
	curASCII := vASCII.Cursor()
	require.NotNil(t, curASCII)

	vCJK := newTestVariants(t)
	for _, r := range "不好呀" {
		vCJK.HandleMsg(keyMsg(r))
	}
	curCJK := vCJK.Cursor()
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}
