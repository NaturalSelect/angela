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
	remoteHistoryItemBudget = 32 << 10
	remoteHistoryLimit      = 40
	remoteHistoryBudget     = 256 << 10
)

// NOTE: Cursors belong to one peer, not to the shared transcript window.
type remoteHistory struct {
	sessionID       string
	cursor          string
	tail            remoteChatCache
	watched         remoteChatCache
	ids             []string
	length          int
	showTranslation bool

	// NOTE: The initial floor keeps local preloads out of live updates.
	floor   chat.MessageItem
	before  chat.MessageItem
	next    string
	pending string
	reply   *remote.History
	last    *remote.History
}

func (h *remoteHistory) restart(sessionID string) {
	*h = remoteHistory{sessionID: sessionID, cursor: rand.Text()}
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

func (h *remoteHistory) beginRequest(cursor string) {
	if h.last != nil && h.last.Mode == "older" && cursor == h.last.Cursor {
		h.reply = h.last
		return
	}
	h.pending = cursor
}

func (h *remoteHistory) requestingTail() bool {
	return h.pending == h.cursor
}

func (h *remoteHistory) pendingRequest(sessionID string) (before chat.MessageItem, ok bool) {
	if h.pending == "" || h.sessionID != sessionID {
		return nil, false
	}
	if h.requestingTail() {
		return nil, true
	}
	return h.before, true
}

func (h *remoteHistory) finishRequest(reply remote.History) {
	reply.Cursor = h.pending
	if !h.requestingTail() {
		h.last = &reply
	}
	h.pending, h.reply = "", &reply
}

func (h *remoteHistory) failRequest() {
	h.finishRequest(remote.History{Mode: "error"})
}

func (h *remoteHistory) completePage(page remoteHistoryPage, end int, hasOlder bool) {
	// NOTE: A subscription retry refreshes the tail, not its paging boundary.
	if !h.requestingTail() || h.tail.visible == nil {
		if page.more || hasOlder {
			h.before, h.next = page.first, rand.Text()
		} else {
			h.before, h.next = nil, ""
		}
	}
	// NOTE: Keep private chat references out of the reply queue.
	reply := page.History
	reply.NextCursor = h.next
	if h.requestingTail() {
		reply.Mode = "tail"
		h.tail, h.ids, h.length = page.cache, page.IDs, end
		h.floor = h.before
	} else {
		reply.Mode = "older"
	}
	h.trackUnfinished(page.cache)
	h.finishRequest(reply)
}

func (h *remoteHistory) trackUnfinished(page remoteChatCache) {
	for item, stamp := range page.visible {
		if item.Finished() {
			delete(h.watched.visible, item)
			continue
		}
		h.watch(item, stamp)
	}
}

// NOTE: A translation can push its own reply out of the live tail.
func (h *remoteHistory) watchTranslation(m *Chat, item *chat.AssistantMessageItem) {
	if len(h.ids) == 0 || h.before != nil && m.remoteIndex(item) < m.remoteIndex(h.before) {
		return
	}
	if id := chat.RemoteID(item); id != "" {
		h.watch(item, remoteChatStamp{id: id, version: item.Version()})
	}
}

func (h *remoteHistory) watch(item chat.MessageItem, stamp remoteChatStamp) {
	if h.watched.visible == nil {
		h.watched.visible = make(map[chat.MessageItem]remoteChatStamp)
	}
	h.watched.visible[item] = stamp
}

func (h *remoteHistory) advanceFrame() {
	h.tail.advanceFrame()
	h.watched.advanceFrame()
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
			update = chat.RemoteItem(item, remoteHistoryItemBudget)
			if update.ID == "" {
				continue
			}
			stamp = remoteChatStamp{id: update.ID, version: update.Version, weight: update.HistoryEntryWeight()}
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
	sessionID := m.currentSessionID()
	before, pending := h.pendingRequest(sessionID)
	if !pending || !m.historyAvailable() || !m.com.Remote.Connected(m.control.generation) {
		return nil
	}
	if err != nil {
		h.failRequest()
		return nil
	}
	end := m.chat.Len()
	if before != nil {
		end = m.chat.remoteIndex(before)
		if end < 0 {
			h.restart(sessionID)
			return nil
		}
	}
	page := m.chat.remotePage(end, remoteChatCache{}, h.floor)
	older := m.transcript.hasOlder && !m.transcript.stale
	if len(page.IDs) == 0 && older {
		return m.readOlderMessages()
	}
	h.completePage(page, end, older)
	return nil
}

// NOTE: Draft edits should never walk the full transcript.
func (h *remoteHistory) needsTailUpdate(m *Chat) bool {
	if h.reply != nil || h.tail.visible == nil {
		return false
	}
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

func (h *remoteHistory) updateTail(page remoteHistoryPage, end int) {
	if (len(h.ids) > 0 || page.more) && !slices.ContainsFunc(page.IDs, func(id string) bool { return slices.Contains(h.ids, id) }) {
		// NOTE: A delta cannot bridge disjoint tails.
		h.restart(h.sessionID)
		return
	}
	old := h.ids
	h.trackUnfinished(page.cache)
	h.tail, h.ids, h.length = page.cache, page.IDs, end
	if len(page.Items) == 0 && slices.Equal(old, page.IDs) {
		return
	}
	delta := page.History
	delta.Mode, delta.Cursor = "tail", h.cursor
	h.reply = &delta
}

func (m *UI) projectRemoteHistory(screen *remote.Screen) *remote.History {
	h := &m.control.history
	if !m.historyAvailable() {
		*h = remoteHistory{}
		return nil
	}
	if h.sessionID != screen.SessionID || h.before != nil && m.chat.remoteIndex(h.before) < 0 ||
		h.floor != nil && h.floor != h.before && m.chat.remoteIndex(h.floor) < 0 {
		h.restart(screen.SessionID)
	}
	toggled := h.showTranslation != m.chat.ShowTranslation() && len(h.ids) > 0 && h.reply == nil
	if toggled || h.needsTailUpdate(m.chat) {
		end := m.chat.Len()
		page := m.chat.remotePage(end, h.tail, h.floor)
		// NOTE: A tail update cannot replace older pages in the browser.
		if toggled && (h.before != h.floor || page.more) {
			h.restart(screen.SessionID)
		} else {
			h.updateTail(page, end)
		}
	}
	h.showTranslation = m.chat.ShowTranslation()
	screen.HistoryCursor = h.cursor
	return h.takeReply()
}

func (h *remoteHistory) takeReply() *remote.History {
	reply := h.reply
	h.reply = nil
	if reply != nil && reply.Mode != "tail" {
		return reply
	}
	// NOTE: IDs describe the live suffix, but items can also patch its prefix.
	for item, stamp := range h.watched.visible {
		if item.Version() == stamp.version {
			continue
		}
		update := chat.RemoteItem(item, remoteHistoryItemBudget)
		if update.ID != stamp.id {
			delete(h.watched.visible, item)
			continue
		}
		if item.Finished() {
			delete(h.watched.visible, item)
		} else {
			stamp.version = update.Version
			h.watched.visible[item] = stamp
		}
		if reply == nil {
			reply = &remote.History{Mode: "tail", Cursor: h.cursor, IDs: h.ids}
		}
		reply.Items = append(reply.Items, update)
	}
	return reply
}
