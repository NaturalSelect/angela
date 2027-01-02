package dialog

import (
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
)

const DataMaskingID = "data-masking"

type DataMasking struct {
	*filterPicker[*CommandItem]
	current *CommandItem
}

func NewDataMasking(com *common.Common, current config.DataMaskingMode) *DataMasking {
	d := &DataMasking{filterPicker: newFilterPicker(com.Styles, "Select Data Masking Mode", (*CommandItem).Action)}
	modes := []config.DataMaskingMode{config.MaskingInherit, config.MaskingOn, config.MaskingOff}
	items := make([]*CommandItem, len(modes))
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
	d.current = items[selected]
	d.setItems(items, selected)
	return d
}

func (d *DataMasking) ID() string {
	return DataMaskingID
}
