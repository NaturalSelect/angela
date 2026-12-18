package dialog

import (
	"errors"
	"slices"

	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/sahilm/fuzzy"
)

const (
	// VariantsID is the identifier for the model variant dialog.
	VariantsID = "variants"
	// AgentModelVariantsID is the identifier for the variant picker in
	// the "Switch Agent Model" flow.
	AgentModelVariantsID = "agent-model-variants"

	// baselineVariantTitle names the entry that clears the stack. The
	// empty stack is a real choice, not the absence of one, so it needs
	// a label a user can read and select.
	baselineVariantTitle = "Baseline"

	// stackVariantsTitle names the entry that opens the stacking dialog,
	// and is that dialog's title.
	stackVariantsTitle = "Stack Variants…"
)

// agentModelVariantTarget names the agent+model a variant pick in the
// "Switch Agent Model" flow applies to, once ForAgentModel sets it.
type agentModelVariantTarget struct {
	agentID string
	model   config.SelectedModel
}

// Variants is a dialog for switching the variants of the model the
// session already runs on. It changes no identity: same agent, same
// model, different request parameters. A pick selects one variant;
// combining several is left to the stacking dialog its last row opens.
type Variants struct {
	*filterPicker

	// model is the catalog entry the variants belong to, and current the
	// stack in effect; the stacking dialog opens on both.
	model   config.ProviderModel
	current config.VariantStack

	// forAgent is set by ForAgentModel to switch the dialog into the
	// "Switch Agent Model" flow: a pick reports
	// ActionSelectAgentModelVariant for this agent+model instead of
	// adjusting the stack of whatever the session already runs.
	forAgent *agentModelVariantTarget
}

// VariantItem represents one row: the baseline, one variant, or the
// entry that opens the stacking dialog.
type VariantItem struct {
	*list.Versioned
	variant   string
	title     string
	info      string
	isCurrent bool
	// stack marks the row that opens the stacking dialog.
	stack   bool
	t       *styles.Styles
	m       fuzzy.Match
	cache   map[int]string
	focused bool
}

// Finished implements list.Item. Variant items are render-stable
// outside of explicit SetFocused / SetMatch.
func (v *VariantItem) Finished() bool {
	return true
}

var (
	_ Dialog   = (*Variants)(nil)
	_ ListItem = (*VariantItem)(nil)
)

// offeredVariants is the stack without the names the model no longer
// offers, since a dialog could neither show nor keep them.
func offeredVariants(model config.ProviderModel, stack config.VariantStack) config.VariantStack {
	known := model.VariantNames()
	return slices.DeleteFunc(stack.Clone().Normalize(), func(name string) bool {
		return !slices.Contains(known, name)
	})
}

// NewVariants creates the variant selection dialog. The caller resolves
// which model it is for and which stack is in effect, because that
// answer comes from the session record rather than config.
func NewVariants(com *common.Common, model config.ProviderModel, current config.VariantStack) (*Variants, error) {
	if len(model.VariantNames()) == 0 {
		return nil, errors.New("this model offers no variants")
	}
	v := &Variants{
		filterPicker: newFilterPicker(com, "Select Variant"),
		model:        model,
		current:      offeredVariants(model, current),
	}
	v.setVariantItems()

	return v, nil
}

// ID implements Dialog.
func (v *Variants) ID() string {
	if v.forAgent != nil {
		return AgentModelVariantsID
	}
	return VariantsID
}

// ForAgentModel switches the dialog into the "Switch Agent Model"
// flow: a pick reports ActionSelectAgentModelVariant for agentID+model
// instead of adjusting the stack of whatever the session already
// runs.
func (v *Variants) ForAgentModel(agentID string, model config.SelectedModel) {
	v.forAgent = &agentModelVariantTarget{agentID: agentID, model: model}
}

// HandleMsg implements [Dialog].
func (v *Variants) HandleMsg(msg tea.Msg) Action {
	return v.handleMsg(msg, func(item list.Item) Action {
		variantItem := item.(*VariantItem)
		if variantItem.stack {
			return v.openStackVariants()
		}
		return v.pick(config.VariantStack{variantItem.variant}.Normalize())
	})
}

// pick reports the stack the user chose.
func (v *Variants) pick(stack config.VariantStack) Action {
	if v.forAgent != nil {
		return ActionSelectAgentModelVariant{
			AgentID:  v.forAgent.agentID,
			Model:    v.forAgent.model,
			Variants: stack,
		}
	}
	return ActionSelectVariants{Variants: stack}
}

// openStackVariants hands over a stacking dialog for the same model,
// opened on the stack in effect and bound to the same target.
func (v *Variants) openStackVariants() Action {
	stack := NewStackVariants(v.com, v.model, v.current)
	if v.forAgent != nil {
		stack.ForAgentModel(v.forAgent.agentID, v.forAgent.model)
	}
	return ActionOpenStackVariants{Dialog: stack}
}

// setVariantItems lists the baseline, every variant and the stacking
// entry, and focuses what is in effect. A stack of several variants
// matches no single row, so it focuses the stacking entry and shows
// its names there.
func (v *Variants) setVariantItems() {
	names := v.model.VariantNames()

	items := make([]list.FilterableItem, 0, len(names)+2)
	items = append(items, &VariantItem{
		Versioned: list.NewVersioned(),
		variant:   "",
		title:     baselineVariantTitle,
		info:      v.model.Name,
		isCurrent: len(v.current) == 0,
		t:         v.com.Styles,
	})
	selectedIndex := 0
	for i, name := range names {
		isCurrent := len(v.current) == 1 && v.current[0] == name
		items = append(items, &VariantItem{
			Versioned: list.NewVersioned(),
			variant:   name,
			title:     name,
			isCurrent: isCurrent,
			t:         v.com.Styles,
		})
		if isCurrent {
			selectedIndex = i + 1
		}
	}

	stackItem := &VariantItem{
		Versioned: list.NewVersioned(),
		title:     stackVariantsTitle,
		stack:     true,
		t:         v.com.Styles,
	}
	if len(v.current) > 1 {
		stackItem.info = v.current.String()
		selectedIndex = len(items)
	}
	items = append(items, stackItem)

	v.setItems(items, selectedIndex)
}

// Filter returns the filter value for the variant item.
func (v *VariantItem) Filter() string {
	return v.title
}

// ID returns the unique identifier for the row. The baseline and the
// stacking entry have no variant name of their own, so they borrow
// their titles to stay distinct in the list.
func (v *VariantItem) ID() string {
	switch {
	case v.stack:
		return stackVariantsTitle
	case v.variant == "":
		return baselineVariantTitle
	}
	return v.variant
}

// SetFocused sets the focus state of the variant item.
func (v *VariantItem) SetFocused(focused bool) {
	if v.focused == focused {
		return
	}
	v.cache = nil
	v.focused = focused
	if v.Versioned != nil {
		v.Bump()
	}
}

// SetMatch sets the fuzzy match for the variant item.
func (v *VariantItem) SetMatch(m fuzzy.Match) {
	if sameFuzzyMatch(v.m, m) {
		return
	}
	v.cache = nil
	v.m = m
	if v.Versioned != nil {
		v.Bump()
	}
}

// Render returns the string representation of the variant item.
func (v *VariantItem) Render(width int) string {
	info := v.info
	if v.isCurrent {
		info = "current"
	}
	itemStyles := ListItemStyles{
		ItemBlurred:     v.t.Dialog.NormalItem,
		ItemFocused:     v.t.Dialog.SelectedItem,
		InfoTextBlurred: v.t.Dialog.ListItem.InfoBlurred,
		InfoTextFocused: v.t.Dialog.ListItem.InfoFocused,
	}
	return renderItem(itemStyles, v.title, info, v.focused, width, v.cache, &v.m)
}
