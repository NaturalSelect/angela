package dialog

import (
	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
)

const DataMaskingID = "data-masking"

type DataMasking struct {
	*filterPicker
}

func NewDataMasking(com *common.Common, current config.DataMaskingMode) *DataMasking {
	d := &DataMasking{newFilterPicker(com, "Select Data Masking Mode")}
	modes := []config.DataMaskingMode{config.MaskingInherit, config.MaskingOn, config.MaskingOff}
	items := make([]list.FilterableItem, len(modes))
	selected := 0
	for i, mode := range modes {
		info := ""
		if mode == current {
			info = "current"
			selected = i
		}
		title := mode.String()
		items[i] = NewCommandItem(com.Styles, title, title, info, ActionSelectDataMasking{Mode: mode})
	}
	d.setItems(items, selected)
	return d
}

func (d *DataMasking) ID() string {
	return DataMaskingID
}

func (d *DataMasking) HandleMsg(msg tea.Msg) Action {
	return d.handleMsg(msg, func(item list.Item) Action {
		return item.(*CommandItem).Action()
	})
}
