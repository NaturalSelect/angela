package dialog

import (
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

type filterPicker[T list.FilterableItem] struct {
	styles  *styles.Styles
	confirm func(T) Action
	help    help.Model
	list    *list.FilterableList
	input   textinput.Model
	frame   *Frame

	keyMap struct {
		Select   key.Binding
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Close    key.Binding
	}
}

func newFilterPicker[T list.FilterableItem](t *styles.Styles, title string, confirm func(T) Action) *filterPicker[T] {
	p := &filterPicker[T]{
		styles:  t,
		confirm: confirm,
		help:    help.New(),
		list:    list.NewFilterableList(),
		input:   textinput.New(),
	}
	p.frame = NewFrame(t, FrameSpec{
		Title:     title,
		MaxWidth:  50,
		MinHeight: 8,
		MaxHeight: 16,
	})
	p.help.Styles = t.DialogHelpStyles()
	p.list.Focus()
	p.input.SetVirtualCursor(false)
	p.input.Placeholder = "Type to filter"
	p.input.SetStyles(t.TextInput)
	p.input.Focus()

	p.keyMap.Select = key.NewBinding(key.WithKeys("enter", "ctrl+y"), key.WithHelp("enter", "confirm"))
	p.keyMap.Next = key.NewBinding(key.WithKeys("down", "ctrl+n"), key.WithHelp("↓", "next item"))
	p.keyMap.Previous = key.NewBinding(key.WithKeys("up", "ctrl+p"), key.WithHelp("↑", "previous item"))
	p.keyMap.UpDown = key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "choose"))
	p.keyMap.Close = CloseKey
	return p
}

func (p *filterPicker[T]) setItems(items []T, selected int) {
	rows := make([]list.FilterableItem, len(items))
	for i, item := range items {
		rows[i] = item
	}
	p.list.SetItems(rows...)
	p.list.SetSelected(selected)
	p.list.ScrollToSelected()
}

func updatePickerFilter(input *textinput.Model, rows *list.FilterableList, msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	*input, cmd = input.Update(msg)
	rows.SetFilter(input.Value())
	rows.ScrollToTop()
	rows.SetSelected(0)
	return cmd
}

func (p *filterPicker[T]) HandleMsg(msg tea.Msg) Action {
	if _, ok := msg.(tea.PasteMsg); ok {
		return ActionCmd{updatePickerFilter(&p.input, p.list, msg)}
	}
	press, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	switch {
	case key.Matches(press, p.keyMap.Close):
		return ActionClose{}
	case key.Matches(press, p.keyMap.Previous):
		if p.list.IsSelectedFirst() {
			p.list.SelectLast()
			p.list.ScrollToBottom()
		} else {
			p.list.SelectPrev()
			p.list.ScrollToSelected()
		}
	case key.Matches(press, p.keyMap.Next):
		if p.list.IsSelectedLast() {
			p.list.SelectFirst()
			p.list.ScrollToTop()
		} else {
			p.list.SelectNext()
			p.list.ScrollToSelected()
		}
	case key.Matches(press, p.keyMap.Select):
		if item, ok := p.list.SelectedItem().(T); ok {
			return p.confirm(item)
		}
	default:
		return ActionCmd{updatePickerFilter(&p.input, p.list, press)}
	}
	return nil
}

func (p *filterPicker[T]) Cursor() *tea.Cursor {
	cur := p.input.Cursor()
	if cur != nil {
		// NOTE: The input counts runes, not display cells, for wide text.
		value := []rune(p.input.Value())
		n := p.input.Position()
		cur.X += lipgloss.Width(string(value[:n])) - n
	}
	return InputCursor(p.styles, cur)
}

func (p *filterPicker[T]) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	offset := p.frame.ListHeightOffset()
	metrics := p.frame.FitHeight(area, offset+p.list.TotalHeight())
	p.input.SetWidth(p.frame.InputTextWidth(p.input, metrics.ContentWidth))
	t := p.styles
	if metrics.Height <= offset {
		// NOTE: Drop the gaps and help before losing the selected row.
		p.list.SetSize(metrics.ContentWidth, max(1, metrics.ContentHeight-titleContentHeight-inputContentHeight))
		p.list.ScrollToSelected()
		input := t.Dialog.InputPrompt.MarginTop(0).MarginBottom(0).Render(p.input.View())
		view := p.frame.Render(metrics, []string{input, p.list.Render()}, "")
		cur := p.Cursor()
		if cur != nil {
			cur.Y -= t.Dialog.InputPrompt.GetMarginTop()
		}
		return p.frame.Draw(scr, area, view, cur)
	}
	listHeight, listTotalHeight, _ := p.frame.SizeList(p.list, metrics)
	if p.list.Height() >= len(p.list.FilteredItems()) {
		p.list.ScrollToTop()
	} else {
		p.list.ScrollToSelected()
	}

	listView := t.Dialog.List.Height(p.list.Height()).Render(p.list.Render())
	listView = p.frame.JoinScrollbar(listView, listHeight, listTotalHeight, listHeight, p.list.Offset())
	view := p.frame.Render(
		metrics,
		[]string{t.Dialog.InputPrompt.Render(p.input.View()), listView},
		p.frame.RenderHelp(&p.help, p, metrics.ContentWidth),
	)
	return p.frame.Draw(scr, area, view, p.Cursor())
}

func (p *filterPicker[T]) ShortHelp() []key.Binding {
	return []key.Binding{p.keyMap.UpDown, p.keyMap.Select, p.keyMap.Close}
}

func (p *filterPicker[T]) FullHelp() [][]key.Binding {
	return [][]key.Binding{{p.keyMap.Select, p.keyMap.Next, p.keyMap.Previous, p.keyMap.Close}}
}
