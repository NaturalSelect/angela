package dialog

import (
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
)

type filterPicker struct {
	com   *common.Common
	help  help.Model
	list  *list.FilterableList
	input textinput.Model
	frame *Frame

	keyMap struct {
		Select   key.Binding
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Close    key.Binding
	}
}

func newFilterPicker(com *common.Common, title string) *filterPicker {
	p := &filterPicker{
		com:   com,
		help:  help.New(),
		list:  list.NewFilterableList(),
		input: textinput.New(),
	}
	p.frame = NewFrame(com.Styles, FrameSpec{
		Title:     title,
		MaxWidth:  50,
		MinHeight: 8,
		MaxHeight: 16,
	})
	p.help.Styles = com.Styles.DialogHelpStyles()
	p.list.Focus()
	p.input.SetVirtualCursor(false)
	p.input.Placeholder = "Type to filter"
	p.input.SetStyles(com.Styles.TextInput)
	p.input.Focus()

	p.keyMap.Select = key.NewBinding(key.WithKeys("enter", "ctrl+y"), key.WithHelp("enter", "confirm"))
	p.keyMap.Next = key.NewBinding(key.WithKeys("down", "ctrl+n"), key.WithHelp("↓", "next item"))
	p.keyMap.Previous = key.NewBinding(key.WithKeys("up", "ctrl+p"), key.WithHelp("↑", "previous item"))
	p.keyMap.UpDown = key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "choose"))
	p.keyMap.Close = CloseKey
	return p
}

func (p *filterPicker) setItems(items []list.FilterableItem, selected int) {
	p.list.SetItems(items...)
	p.list.SetSelected(selected)
	p.list.ScrollToSelected()
}

func (p *filterPicker) handleMsg(msg tea.Msg, confirm func(list.Item) Action) Action {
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
		if item := p.list.SelectedItem(); item != nil {
			return confirm(item)
		}
	default:
		var cmd tea.Cmd
		p.input, cmd = p.input.Update(press)
		p.list.SetFilter(p.input.Value())
		p.list.ScrollToTop()
		p.list.SetSelected(0)
		return ActionCmd{cmd}
	}
	return nil
}

func (p *filterPicker) Cursor() *tea.Cursor {
	cur := p.input.Cursor()
	if cur != nil {
		// NOTE: The input counts runes, not display cells, for wide text.
		value := []rune(p.input.Value())
		n := p.input.Position()
		cur.X += lipgloss.Width(string(value[:n])) - n
	}
	return InputCursor(p.com.Styles, cur)
}

func (p *filterPicker) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	offset := p.frame.ListHeightOffset()
	metrics := p.frame.FitHeight(area, offset+p.list.TotalHeight())
	p.input.SetWidth(p.frame.InputTextWidth(p.input, metrics.ContentWidth))
	t := p.com.Styles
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
	view := p.frame.Render(metrics,
		[]string{t.Dialog.InputPrompt.Render(p.input.View()), listView},
		p.frame.RenderHelp(&p.help, p, metrics.ContentWidth),
	)
	return p.frame.Draw(scr, area, view, p.Cursor())
}

func (p *filterPicker) ShortHelp() []key.Binding {
	return []key.Binding{p.keyMap.UpDown, p.keyMap.Select, p.keyMap.Close}
}

func (p *filterPicker) FullHelp() [][]key.Binding {
	return [][]key.Binding{{p.keyMap.Select, p.keyMap.Next, p.keyMap.Previous, p.keyMap.Close}}
}
