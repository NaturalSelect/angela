package model

import (
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/chat"
)

// NOTE: Replaced prompts may reuse both ID and version.
type remoteChatCache struct {
	visible map[chat.MessageItem]remoteChatStamp
	budget  int
}

type remoteChatStamp struct {
	id      string
	version uint64
}

func (c *remoteChatCache) advanceFrame() {
	// NOTE: Spinner frames bump render versions, not public message content.
	for item, stamp := range c.visible {
		if stamp.version != item.Version() {
			stamp.version = item.Version()
			c.visible[item] = stamp
		}
	}
}

func (c *remoteChatCache) viewport(m *Chat, full bool) remote.Viewport {
	previous := c.visible
	c.visible = nil
	if m == nil || m.list == nil {
		return remote.Viewport{}
	}
	start, end, offset := m.list.CachedVisibleItemIndices()
	v := remote.Viewport{Follow: m.Follow(), Selected: chat.RemoteID(m.SelectedItem()), Offset: offset}
	count := end - start + 1
	if count <= 0 {
		return v
	}
	budget := min(32<<10, (256<<10)/count)
	if budget != c.budget {
		full = true
		c.budget = budget
	}
	c.visible = make(map[chat.MessageItem]remoteChatStamp, count)
	v.IDs = make([]string, 0, count)
	for i := start; i <= end; i++ {
		item, ok := m.list.ItemAt(i).(chat.MessageItem)
		if !ok {
			continue
		}
		stamp, seen := previous[item]
		if full || !seen || stamp.version != item.Version() {
			update := chat.RemoteItem(item, budget)
			if update.ID == "" {
				continue
			}
			stamp = remoteChatStamp{id: update.ID, version: update.Version}
			v.Items = append(v.Items, update)
		}
		c.visible[item] = stamp
		v.IDs = append(v.IDs, stamp.id)
	}
	return v
}
