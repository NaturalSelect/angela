package model

import (
	"crypto/rand"
	"slices"

	tea "charm.land/bubbletea/v2"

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
	index   int
	weight  int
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

const (
	remoteHistoryLimit  = 40
	remoteHistoryBudget = 256 << 10
)

// NOTE: Cursors belong to one peer, not to the shared transcript window.
type remoteHistory struct {
	sessionID string
	cursor    string
	tail      remoteChatCache
	ids       []string
	length    int

	// NOTE: The initial floor keeps local preloads out of live updates.
	floor   chat.MessageItem
	before  chat.MessageItem
	next    string
	pending string
	reply   *remote.History
	last    *remote.History
}

func (h *remoteHistory) accepts(cursor string) bool {
	if cursor == "" || h.pending != "" {
		return false
	}
	if h.last != nil {
		return cursor == h.next || cursor == h.last.Cursor
	}
	return cursor == h.next || cursor == h.cursor
}

func (m *UI) historyAvailable() bool {
	id := m.currentSessionID()
	w := &m.transcript
	return m.state == uiChat && id != "" && m.chat != nil && m.loadingTranscript == nil &&
		!w.unavailable && (w.sessionID == "" || w.sessionID == id)
}

// NOTE: Shell IDs are redacted and queued prompts can reuse an ID.
func (m *Chat) remoteIndex(item chat.MessageItem) int {
	if i, ok := m.idInxMap[item.ID()]; ok && m.list.ItemAt(i) == item {
		return i
	}
	if i := slices.Index(m.queued, item); i >= 0 {
		return m.Len() - len(m.queued) + i
	}
	return -1
}

type remoteHistoryPage struct {
	remote.History
	cache remoteChatCache
	first chat.MessageItem
	more  bool
}

// NOTE: Unchanged items still cost their full weight in the live window.
func (m *Chat) remotePage(end int, previous remoteChatCache, floor chat.MessageItem) remoteHistoryPage {
	var page remoteHistoryPage
	page.cache.visible = make(map[chat.MessageItem]remoteChatStamp, remoteHistoryLimit)
	budget := remoteHistoryBudget
	for i := end - 1; i >= 0; i-- {
		item, ok := m.list.ItemAt(i).(chat.MessageItem)
		if !ok {
			continue
		}
		if len(page.IDs) == remoteHistoryLimit {
			if chat.RemoteID(item) == "" {
				continue
			}
			page.more = true
			break
		}
		stamp, seen := previous.visible[item]
		var update remote.ChatItem
		if !seen || stamp.version != item.Version() {
			update = chat.RemoteItem(item, 32<<10)
			if update.ID == "" {
				continue
			}
			stamp = remoteChatStamp{id: update.ID, version: update.Version, weight: update.Weight() + 16 + len(update.ID)}
		}
		if stamp.weight > budget {
			page.more = true
			break
		}
		budget -= stamp.weight
		stamp.index = i
		page.cache.visible[item] = stamp
		page.first = item
		page.IDs = append(page.IDs, stamp.id)
		if update.ID != "" {
			page.Items = append(page.Items, update)
		}
		if item == floor {
			break
		}
	}
	slices.Reverse(page.IDs)
	slices.Reverse(page.Items)
	return page
}

// NOTE: A request can span several pages if none contain public items.
func (m *UI) fulfillRemoteHistory(err error) tea.Cmd {
	h := &m.control.history
	cursor := h.pending
	if cursor == "" || !m.historyAvailable() || h.sessionID != m.currentSessionID() ||
		!m.com.Remote.Connected(m.control.generation) {
		return nil
	}
	if err != nil {
		h.reply = &remote.History{Mode: "error", Cursor: cursor}
		if cursor != h.cursor {
			h.last = h.reply
		}
		h.pending = ""
		return nil
	}
	if h.last != nil && h.last.Mode == "older" && cursor == h.last.Cursor {
		h.reply, h.pending = h.last, ""
		return nil
	}
	end := m.chat.Len()
	if cursor != h.cursor {
		end = m.chat.remoteIndex(h.before)
		if end < 0 {
			*h = remoteHistory{}
			return nil
		}
	}
	page := m.chat.remotePage(end, remoteChatCache{}, nil)
	older := m.transcript.hasOlder && !m.transcript.stale
	if len(page.IDs) == 0 && older {
		return m.readOlderMessages()
	}
	if page.more || older {
		if h.before != page.first || h.next == "" {
			h.next = rand.Text()
		}
		h.before = page.first
		page.NextCursor = h.next
	} else {
		h.before, h.next = nil, ""
	}
	// NOTE: Keep private chat references out of the reply queue.
	reply := page.History
	reply.Cursor = cursor
	if cursor == h.cursor {
		reply.Mode = "tail"
		h.tail, h.ids, h.length = page.cache, page.IDs, end
		h.floor = h.before
	} else {
		reply.Mode = "older"
		h.last = &reply
	}
	h.pending, h.reply = "", &reply
	return nil
}

// NOTE: Draft edits should never walk the full transcript.
func (h *remoteHistory) changed(m *Chat) bool {
	if m.Len() != h.length {
		return true
	}
	for item, stamp := range h.tail.visible {
		if m.list.ItemAt(stamp.index) != item || stamp.version != item.Version() {
			return true
		}
	}
	return false
}

func (m *UI) projectRemoteHistory(screen *remote.Screen) *remote.History {
	h := &m.control.history
	if !m.historyAvailable() {
		*h = remoteHistory{}
		return nil
	}
	if h.sessionID != screen.SessionID || h.before != nil && m.chat.remoteIndex(h.before) < 0 ||
		h.floor != nil && h.floor != h.before && m.chat.remoteIndex(h.floor) < 0 {
		*h = remoteHistory{sessionID: screen.SessionID, cursor: rand.Text()}
	}
	screen.HistoryCursor = h.cursor
	if reply := h.reply; reply != nil {
		h.reply = nil
		return reply
	}
	if h.tail.visible == nil || !h.changed(m.chat) {
		return nil
	}
	page := m.chat.remotePage(m.chat.Len(), h.tail, h.floor)
	if (len(h.ids) > 0 || page.more) && !slices.ContainsFunc(page.IDs, func(id string) bool { return slices.Contains(h.ids, id) }) {
		// NOTE: A delta cannot bridge disjoint tails.
		*h = remoteHistory{sessionID: screen.SessionID, cursor: rand.Text()}
		screen.HistoryCursor = h.cursor
		return nil
	}
	old := h.ids
	h.tail, h.ids, h.length = page.cache, page.IDs, m.chat.Len()
	if len(page.Items) == 0 && slices.Equal(old, page.IDs) {
		return nil
	}
	delta := page.History
	delta.Mode, delta.Cursor = "tail", h.cursor
	return &delta
}
