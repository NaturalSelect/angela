package dialog

import (
	"errors"
	"slices"
	"strconv"
	"strings"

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
	"github.com/charmbracelet/x/ansi"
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

	// variantNameMaxWidth caps the name column so a long variant name
	// truncates instead of squeezing out what the variant sets.
	variantNameMaxWidth = 20

	variantEffectSeparator = " · "
	variantMarkerOff       = "·"
)

// agentModelVariantTarget names the agent+model a variant pick in the
// "Switch Agent Model" flow applies to, once ForAgentModel sets it.
type agentModelVariantTarget struct {
	agentID string
	model   config.SelectedModel
}

// Variants is a dialog for composing the variant stack of the model the
// session already runs on. It changes no identity: same agent, same
// model, different request parameters. Toggling and reordering only
// edit a staged copy of the stack; nothing leaves the dialog until the
// user applies it.
type Variants struct {
	com   *common.Common
	help  help.Model
	list  *list.FilterableList
	input textinput.Model

	frame   *Frame
	metrics FrameMetrics

	// forAgent is set by ForAgentModel to switch the dialog into the
	// "Switch Agent Model" flow: applying reports
	// ActionSelectAgentModelVariant for this agent+model instead of
	// adjusting the stack of whatever the session already runs.
	forAgent *agentModelVariantTarget

	// model is the catalog entry the variants belong to, before any
	// variant was folded into it.
	model config.ProviderModel
	// staged is the stack as the screen shows it; the row order is the
	// order the variants apply in.
	staged config.VariantStack

	keyMap struct {
		Select      key.Binding
		Toggle      key.Binding
		Reorder     key.Binding
		ReorderUp   key.Binding
		ReorderDown key.Binding
		Next        key.Binding
		Previous    key.Binding
		UpDown      key.Binding
		Close       key.Binding
	}
}

// variantEffect is one setting a row shows, already formatted.
type variantEffect struct {
	text       string
	overridden bool
}

// VariantItem represents one row: the baseline, a staged variant or a
// variant that is not in the stack.
type VariantItem struct {
	*list.Versioned
	// variant is empty for the baseline row.
	variant string
	// ordinal is the 1-based place in the stack, or 0 when not staged.
	ordinal int
	// stackEmpty marks the baseline row as the active choice.
	stackEmpty bool
	effects    []variantEffect
	// badgeWidth and nameWidth keep the columns of all rows aligned.
	badgeWidth int
	nameWidth  int
	t          *styles.Styles
	m          fuzzy.Match
	cache      map[int]string
	focused    bool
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

// NewVariants creates the variant dialog for a model. current is the
// stack the session runs with; names the model no longer offers are
// dropped, since the dialog could neither show nor keep them.
func NewVariants(com *common.Common, model config.ProviderModel, current config.VariantStack) (*Variants, error) {
	known := model.VariantNames()
	if len(known) == 0 {
		return nil, errors.New("this model offers no variants")
	}

	v := &Variants{com: com, model: model}
	v.staged = slices.DeleteFunc(current.Clone().Normalize(), func(name string) bool {
		return !slices.Contains(known, name)
	})

	v.frame = NewFrame(com.Styles, FrameSpec{
		Title:      "Variants",
		TitleInfo:  model.Name,
		MaxWidth:   72,
		MinHeight:  8,
		MaxHeight:  16,
		FooterRows: 1,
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
		key.WithHelp("enter", "apply"),
	)
	v.keyMap.Toggle = key.NewBinding(
		key.WithKeys("space"),
		key.WithHelp("space", "toggle"),
	)
	v.keyMap.ReorderUp = key.NewBinding(
		key.WithKeys("shift+up"),
		key.WithHelp("shift+↑", "move up"),
	)
	v.keyMap.ReorderDown = key.NewBinding(
		key.WithKeys("shift+down"),
		key.WithHelp("shift+↓", "move down"),
	)
	v.keyMap.Reorder = key.NewBinding(
		key.WithKeys("shift+up", "shift+down"),
		key.WithHelp("shift+↑↓", "reorder"),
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
		key.WithHelp("↑↓", "move"),
	)
	v.keyMap.Close = CloseKey

	focus := ""
	if len(v.staged) > 0 {
		focus = v.staged[0]
	}
	v.rebuild(focus)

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
// flow: applying reports ActionSelectAgentModelVariant for
// agentID+model instead of adjusting the stack of whatever the session
// already runs.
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
		case key.Matches(msg, v.keyMap.Toggle):
			v.toggleSelected()
		case key.Matches(msg, v.keyMap.ReorderUp):
			v.moveSelected(-1)
		case key.Matches(msg, v.keyMap.ReorderDown):
			v.moveSelected(1)
		case key.Matches(msg, v.keyMap.Select):
			return v.apply()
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

// apply reports the staged stack as the one to run with.
func (v *Variants) apply() Action {
	stack := v.staged.Clone()
	if v.forAgent != nil {
		return ActionSelectAgentModelVariant{
			AgentID:  v.forAgent.agentID,
			Model:    v.forAgent.model,
			Variants: stack,
		}
	}
	return ActionSelectVariants{Variants: stack}
}

// selectedVariant returns the focused row, or nil when the filter
// matches nothing.
func (v *Variants) selectedVariant() *VariantItem {
	item, _ := v.list.SelectedItem().(*VariantItem)
	return item
}

// toggleSelected adds the focused variant to the end of the stack, or
// removes it when it is already there. On the baseline row it empties
// the stack.
func (v *Variants) toggleSelected() {
	item := v.selectedVariant()
	if item == nil {
		return
	}
	switch {
	case item.variant == "":
		v.staged = nil
	case slices.Contains(v.staged, item.variant):
		v.staged = slices.DeleteFunc(slices.Clone(v.staged), func(name string) bool {
			return name == item.variant
		})
	default:
		v.staged = append(slices.Clone(v.staged), item.variant)
	}
	v.rebuild(item.variant)
}

// moveSelected shifts the focused staged variant by delta places in the
// stack. A row that is not staged, or already at the end, stays put.
func (v *Variants) moveSelected(delta int) {
	item := v.selectedVariant()
	if item == nil || item.ordinal == 0 {
		return
	}
	from := item.ordinal - 1
	to := from + delta
	if to < 0 || to >= len(v.staged) {
		return
	}
	staged := slices.Clone(v.staged)
	staged[from], staged[to] = staged[to], staged[from]
	v.staged = staged
	v.rebuild(item.variant)
}

// rebuild lays the rows out again from the staged stack and focuses
// the row of the named variant, or the baseline when name is empty.
// Any filter is dropped: a row that moved or changed state could
// otherwise vanish from under the cursor.
func (v *Variants) rebuild(focus string) {
	v.input.SetValue("")
	v.list.SetFilter("")

	layers := v.model.ExplainVariants(v.staged)
	badgeWidth := max(1, len(strconv.Itoa(len(layers))))

	nameWidth := lipgloss.Width(baselineVariantTitle)
	for _, name := range v.model.VariantNames() {
		nameWidth = max(nameWidth, lipgloss.Width(name))
	}
	nameWidth = min(nameWidth, variantNameMaxWidth)

	newItem := func(variant string) *VariantItem {
		return &VariantItem{
			Versioned:  list.NewVersioned(),
			variant:    variant,
			badgeWidth: badgeWidth,
			nameWidth:  nameWidth,
			t:          v.com.Styles,
		}
	}

	items := make([]list.FilterableItem, 0, len(v.model.VariantNames())+1)
	baseline := newItem("")
	baseline.stackEmpty = len(layers) == 0
	items = append(items, baseline)

	for i, layer := range layers {
		item := newItem(layer.Name)
		item.ordinal = i + 1
		for _, setting := range layer.Settings {
			item.effects = append(item.effects, variantEffect{
				text:       common.FormatVariantSetting(setting),
				overridden: setting.OverriddenBy != "",
			})
		}
		items = append(items, item)
	}
	for _, name := range v.model.VariantNames() {
		if slices.Contains(v.staged, name) {
			continue
		}
		item := newItem(name)
		for _, setting := range v.model.DescribeVariant(name) {
			item.effects = append(item.effects, variantEffect{text: common.FormatVariantSetting(setting)})
		}
		items = append(items, item)
	}

	v.list.SetItems(items...)
	for i, item := range items {
		if item.(*VariantItem).variant == focus {
			v.list.SetSelected(i)
			break
		}
	}
	v.list.ScrollToSelected()
}

// resultLine says what the staged stack comes to once overrides are
// settled.
func (v *Variants) resultLine() string {
	if len(v.staged) == 0 {
		return "= baseline"
	}
	var effective []string
	for _, layer := range v.model.ExplainVariants(v.staged) {
		for _, setting := range layer.Settings {
			if setting.OverriddenBy == "" {
				effective = append(effective, common.FormatVariantSetting(setting))
			}
		}
	}
	if len(effective) == 0 {
		return "= no changes"
	}
	return "= " + strings.Join(effective, variantEffectSeparator)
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

	resultStyle := t.Dialog.Variants.Result
	result := resultStyle.Width(v.metrics.ContentWidth).Render(
		ansi.Truncate(v.resultLine(), max(0, v.metrics.ContentWidth-resultStyle.GetHorizontalFrameSize()), "…"),
	)

	view := v.frame.Render(
		v.metrics,
		[]string{t.Dialog.InputPrompt.Render(v.input.View()), listView, result},
		v.frame.RenderHelp(&v.help, v, v.metrics.ContentWidth),
	)

	cur := v.Cursor()
	return v.frame.Draw(scr, area, view, cur)
}

// ShortHelp implements [help.KeyMap].
func (v *Variants) ShortHelp() []key.Binding {
	return []key.Binding{
		v.keyMap.UpDown,
		v.keyMap.Toggle,
		v.keyMap.Select,
		v.keyMap.Close,
		v.keyMap.Reorder,
	}
}

// FullHelp implements [help.KeyMap].
func (v *Variants) FullHelp() [][]key.Binding {
	return [][]key.Binding{
		{v.keyMap.Select, v.keyMap.Toggle, v.keyMap.ReorderUp, v.keyMap.ReorderDown},
		{v.keyMap.Next, v.keyMap.Previous, v.keyMap.Close},
	}
}

// Filter returns the filter value for the variant item.
func (v *VariantItem) Filter() string {
	return v.title()
}

// title is the name shown in the row.
func (v *VariantItem) title() string {
	if v.variant == "" {
		return baselineVariantTitle
	}
	return v.variant
}

// ID returns the unique identifier for the variant. The baseline has no
// name of its own, so it borrows its title to stay distinct in the list.
func (v *VariantItem) ID() string {
	return v.title()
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
	if row, ok := v.cache[width]; ok {
		return row
	}
	row := v.renderRow(width)
	if v.cache == nil {
		v.cache = make(map[int]string)
	}
	v.cache[width] = row
	return row
}

// renderRow draws the row piece by piece. Every piece carries the row's
// background itself: a nested styled segment ends with a full reset, which
// would clear the focused row's background for everything after it.
func (v *VariantItem) renderRow(width int) string {
	t := v.t
	surface := t.Dialog.NormalItem
	if v.focused {
		surface = t.Dialog.SelectedItem
	}
	body := surface.UnsetPadding()
	onSurface := func(s lipgloss.Style) lipgloss.Style {
		return s.Background(surface.GetBackground())
	}
	blank := func(n int) string {
		if n <= 0 {
			return ""
		}
		return body.Render(strings.Repeat(" ", n))
	}

	const columnGap = 2
	inner := max(0, width-surface.GetHorizontalFrameSize())
	nameWidth := min(v.nameWidth, max(0, inner-v.badgeWidth-1))
	spare := max(0, inner-v.badgeWidth-1-nameWidth)
	gapWidth := min(columnGap, spare)
	effectWidth := spare - gapWidth

	badge := onSurface(t.Dialog.Variants.BadgeOff)
	badgeText := variantMarkerOff
	switch {
	case v.variant == "" && v.stackEmpty:
		badge, badgeText = onSurface(t.Dialog.Variants.Badge), styles.RadioOn
	case v.variant == "":
		badgeText = styles.RadioOff
	case v.ordinal > 0:
		badge, badgeText = onSurface(t.Dialog.Variants.Badge), strconv.Itoa(v.ordinal)
	}

	name := ansi.Truncate(v.title(), nameWidth, "…")
	effects := v.renderEffects(onSurface)

	var row strings.Builder
	row.WriteString(blank(surface.GetPaddingLeft()))
	row.WriteString(badge.Render(badgeText))
	row.WriteString(blank(v.badgeWidth - lipgloss.Width(badgeText) + 1))
	row.WriteString(v.renderName(body, name))
	row.WriteString(blank(nameWidth - lipgloss.Width(name) + gapWidth))
	effects = ansi.Truncate(effects, effectWidth, "…")
	row.WriteString(effects)
	row.WriteString(blank(effectWidth - lipgloss.Width(effects)))
	row.WriteString(blank(surface.GetPaddingRight()))
	return row.String()
}

// renderName underlines the runes the filter matched.
func (v *VariantItem) renderName(body lipgloss.Style, name string) string {
	if len(v.m.MatchedIndexes) == 0 {
		return body.Render(name)
	}
	var out strings.Builder
	for i, r := range name {
		style := body
		if slices.Contains(v.m.MatchedIndexes, i) {
			style = body.Underline(true)
		}
		out.WriteString(style.Render(string(r)))
	}
	return out.String()
}

// renderEffects joins what the variant sets; a setting a later variant
// overrides is struck through.
func (v *VariantItem) renderEffects(onSurface func(lipgloss.Style) lipgloss.Style) string {
	t := v.t
	plain := t.Dialog.Variants.Effect
	if v.focused {
		plain = t.Dialog.ListItem.InfoFocused
	}
	plain = onSurface(plain)

	if v.variant == "" {
		return plain.Render("model defaults")
	}
	if len(v.effects) == 0 {
		return plain.Render("no settings")
	}
	parts := make([]string, len(v.effects))
	for i, effect := range v.effects {
		style := plain
		if effect.overridden {
			style = onSurface(t.Dialog.Variants.Overridden)
		}
		parts[i] = style.Render(effect.text)
	}
	return strings.Join(parts, plain.Render(variantEffectSeparator))
}
