package dialog

import (
	"errors"
	"slices"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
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
	com   *common.Common
	help  help.Model
	list  *list.FilterableList
	input textinput.Model

	frame   *Frame
	metrics FrameMetrics

	// model is the catalog entry the variants belong to, and current the
	// stack in effect; the stacking dialog opens on both.
	model   config.ProviderModel
	current config.VariantStack

	// forAgent is set by ForAgentModel to switch the dialog into the
	// "Switch Agent Model" flow: a pick reports
	// ActionSelectAgentModelVariant for this agent+model instead of
	// adjusting the stack of whatever the session already runs.
	forAgent *agentModelVariantTarget

	keyMap struct {
		Select   key.Binding
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Close    key.Binding
	}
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
	v := &Variants{com: com, model: model, current: offeredVariants(model, current)}

	v.frame = NewFrame(com.Styles, FrameSpec{
		Title:     "Select Variant",
		MaxWidth:  50,
		MinHeight: 8,
		MaxHeight: 16,
	})

	h := help.New()
	h.Styles = com.Styles.DialogHelpStyles()
	v.help = h

	v.list = list.NewFilterableList()
	v.list.Focus()

	v.input = textinput.New()
	v.input.SetVirtualCursor(false)
	v.input.Placeholder = "Type to filter"
	v.input.SetStyles(com.Styles.TextInput)
	v.input.Focus()

	v.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "ctrl+y"),
		key.WithHelp("enter", "confirm"),
	)
	v.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "ctrl+n"),
		key.WithHelp("↓", "next item"),
	)
	v.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", "previous item"),
	)
	v.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑/↓", "choose"),
	)
	v.keyMap.Close = CloseKey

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
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, v.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, v.keyMap.Previous):
			v.list.Focus()
			if v.list.IsSelectedFirst() {
				v.list.SelectLast()
				v.list.ScrollToBottom()
				break
			}
			v.list.SelectPrev()
			v.list.ScrollToSelected()
		case key.Matches(msg, v.keyMap.Next):
			v.list.Focus()
			if v.list.IsSelectedLast() {
				v.list.SelectFirst()
				v.list.ScrollToTop()
				break
			}
			v.list.SelectNext()
			v.list.ScrollToSelected()
		case key.Matches(msg, v.keyMap.Select):
			selectedItem := v.list.SelectedItem()
			if selectedItem == nil {
				break
			}
			variantItem, ok := selectedItem.(*VariantItem)
			if !ok {
				break
			}
			if variantItem.stack {
				return v.openStackVariants()
			}
			return v.pick(config.VariantStack{variantItem.variant}.Normalize())
		default:
			var cmd tea.Cmd
			v.input, cmd = v.input.Update(msg)
			v.list.SetFilter(v.input.Value())
			v.list.ScrollToTop()
			v.list.SetSelected(0)
			return ActionCmd{cmd}
		}
	}
	return nil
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

// Cursor returns the cursor position relative to the dialog.
func (v *Variants) Cursor() *tea.Cursor {
	cur := v.input.Cursor()
	if cur != nil {
		// textinput.Cursor() offsets X by rune count, not display width;
		// correct for double-width runes (CJK).
		value := []rune(v.input.Value())
		n := v.input.Position()
		cur.X += lipgloss.Width(string(value[:n])) - n
	}
	return InputCursor(v.com.Styles, cur)
}

// Draw implements [Dialog].
func (v *Variants) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := v.com.Styles
	v.metrics = v.frame.FitHeight(area, v.frame.ListHeightOffset()+v.list.TotalHeight())

	v.input.SetWidth(v.frame.InputTextWidth(v.input, v.metrics.ContentWidth))

	listHeight, listTotalHeight, _ := v.frame.SizeList(v.list, v.metrics)

	if v.list.Height() >= len(v.list.FilteredItems()) {
		v.list.ScrollToTop()
	} else {
		v.list.ScrollToSelected()
	}

	listView := t.Dialog.List.Height(v.list.Height()).Render(v.list.Render())
	listView = v.frame.JoinScrollbar(listView, listHeight, listTotalHeight, listHeight, v.list.Offset())

	view := v.frame.Render(
		v.metrics,
		[]string{t.Dialog.InputPrompt.Render(v.input.View()), listView},
		v.frame.RenderHelp(&v.help, v, v.metrics.ContentWidth),
	)

	cur := v.Cursor()
	return v.frame.Draw(scr, area, view, cur)
}

// ShortHelp implements [help.KeyMap].
func (v *Variants) ShortHelp() []key.Binding {
	return []key.Binding{
		v.keyMap.UpDown,
		v.keyMap.Select,
		v.keyMap.Close,
	}
}

// FullHelp implements [help.KeyMap].
func (v *Variants) FullHelp() [][]key.Binding {
	m := [][]key.Binding{}
	slice := []key.Binding{
		v.keyMap.Select,
		v.keyMap.Next,
		v.keyMap.Previous,
		v.keyMap.Close,
	}
	for i := 0; i < len(slice); i += 4 {
		end := min(i+4, len(slice))
		m = append(m, slice[i:end])
	}
	return m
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

	v.list.SetItems(items...)
	v.list.SetSelected(selectedIndex)
	v.list.ScrollToSelected()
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
