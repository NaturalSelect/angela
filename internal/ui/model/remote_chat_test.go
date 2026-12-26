package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	agenttools "github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestRemoteChatViewport(t *testing.T) {
	t.Parallel()

	var c remoteChatCache
	m := NewChat(nil, "")
	m.SetSize(80, 4)
	require.Empty(t, c.viewport(nil, true))
	require.Equal(t, remote.Viewport{Follow: true}, c.viewport(m, true))

	var renders int
	row := func(id string) chat.MessageItem {
		return renderTrackingItem{id: id, lines: 2, renders: &renders}
	}
	m.SetMessages(row("a"), row("b"), row("c"), row("d"))
	m.list.SetSelected(3)
	before := renders
	first := c.viewport(m, true)
	require.Equal(t, []string{"c", "d"}, first.IDs)
	require.Equal(t, 1, first.Offset)
	require.Equal(t, "d", first.Selected)
	require.True(t, first.Follow)
	require.Len(t, first.Items, 2)
	require.Equal(t, before, renders)

	m.ScrollBy(-1)
	v := c.viewport(m, false)
	require.Equal(t, first.IDs, v.IDs)
	require.Zero(t, v.Offset)
	require.False(t, v.Follow)
	require.Empty(t, v.Items)

	m.ScrollToIndex(1)
	v = c.viewport(m, false)
	require.Equal(t, []string{"b", "c"}, v.IDs)
	require.Len(t, v.Items, 1)
	require.Equal(t, "b", v.Items[0].ID)
	m.ScrollToBottom()
	v = c.viewport(m, false)
	require.Len(t, v.Items, 1)
	require.Equal(t, "d", v.Items[0].ID)
	require.Len(t, c.viewport(m, true).Items, 2)
	require.Empty(t, c.viewport(nil, false))
	require.Len(t, c.viewport(m, false).Items, 2)
}

func TestRemoteChatChanges(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	m := NewChat(nil, "")
	m.SetSize(80, 40)
	tool := chat.NewToolMessageItem(&sty, "a", message.ToolCall{ID: "call", Name: "Read"}, nil, false, "")
	m.SetMessages(tool)
	m.SetQueued(chat.NewQueuedMessageItem(&sty, "one", nil, 0))
	var c remoteChatCache
	first := c.viewport(m, false)
	require.Equal(t, []string{"call", "queued-0"}, first.IDs)
	require.Len(t, first.Items, 2)
	require.Empty(t, c.viewport(m, false).Items)
	tool.(chat.Animatable).AdvanceFrame()
	c.advanceFrame()
	require.Empty(t, c.viewport(m, false).Items)
	tool.SetResult(&message.ToolResult{Content: "done"})
	v := c.viewport(m, false)
	require.Len(t, v.Items, 1)
	require.Empty(t, v.Items[0].Text)
	require.Equal(t, "success", v.Items[0].Status)
	require.Equal(t, tool.Version(), v.Items[0].Version)
	require.Empty(t, first.Items[0].Text)

	m.SetQueued(chat.NewQueuedMessageItem(&sty, "two", nil, 0))
	v = c.viewport(m, false)
	require.Equal(t, first.IDs, v.IDs)
	require.Len(t, v.Items, 1)
	require.Equal(t, "two", v.Items[0].Text)
	require.Equal(t, "one", first.Items[1].Text)
}

func TestRemoteChatDoesNotRender(t *testing.T) {
	t.Parallel()

	var c remoteChatCache
	var renders int
	m := NewChat(nil, "")
	m.SetSize(80, 10)
	m.ClearMessages()
	m.AppendMessages(renderTrackingItem{id: "cold", lines: 20, renders: &renders})
	m.list.RegisterRenderCallback(func(_, _ int, item list.Item) list.Item {
		t.Fatal("projection ran a render callback")
		return item
	})
	require.Equal(t, []string{"cold"}, c.viewport(m, true).IDs)
	require.Zero(t, renders)
}

func TestRemoteChatViewportBudget(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	m := NewChat(nil, "")
	m.SetSize(80, 150)
	items := make([]chat.MessageItem, 16)
	msgs := make([]message.Message, len(items))
	for i := range items {
		msgs[i] = message.Message{ID: string(rune('a' + i)), Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "short"}}}
		items[i] = chat.NewUserMessageItem(&sty, &msgs[i], nil)
	}
	m.SetMessages(items...)
	for i := range msgs {
		msgs[i].Parts[0] = message.TextContent{Text: strings.Repeat("large", 4500)}
	}
	var c remoteChatCache
	v := c.viewport(m, true)
	require.Equal(t, len(items), len(v.Items))
	var total int
	for _, item := range v.Items {
		require.NotEmpty(t, item.Text)
		total += len(item.Text)
	}
	require.Equal(t, 256<<10, total)
	require.Empty(t, c.viewport(m, false).Items)
}

func TestRemoteHistoryPrivacy(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	m := NewChat(nil, "")
	m.list.RegisterRenderCallback(func(_, _ int, item list.Item) list.Item {
		t.Fatal("history rendered a terminal item")
		return item
	})
	user := &message.Message{ID: "u", Role: message.User, Parts: []message.ContentPart{
		message.TextContent{Text: "hello\x1b[0m" + reminder.Wrap("secret")},
		message.BinaryContent{Path: "/secret/photo.png", Data: []byte("secret")},
	}}
	hidden := &message.Message{ID: "secret-reminder", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: reminder.Wrap("secret")}}}
	assistant := &message.Message{ID: "a", Role: message.Assistant, Parts: []message.ContentPart{
		message.ReasoningContent{
			Thinking: "checking files", StartedAt: 10, FinishedAt: 13,
			Signature: "secret", ThoughtSignature: "secret", ToolID: "secret",
			ResponsesItems: []message.ResponsesReasoningItem{{
				ItemID: "secret", EncryptedContent: new("secret"), Summary: []string{"secret"}, Finalized: true,
			}},
		},
		message.TextContent{Text: "answer"},
		message.Finish{Message: "secret", Details: "secret"},
	}}
	tool := chat.NewToolMessageItem(&sty, "a", message.ToolCall{
		ID: "call", Name: "Write", Input: `{"file_path":"/secret/main.go","content":"secret"}`,
	}, nil, false, "")
	tool.SetResult(&message.ToolResult{Content: "secret", Metadata: "secret", Data: "secret"})
	shell := chat.NewShellItem(&sty, "pwd", "secret-result", 0)
	bash := chat.NewToolMessageItem(&sty, "a", message.ToolCall{
		ID: "bash", Name: "Bash", Input: `{"command":"git status","description":"secret"}`, Finished: true,
	}, &message.ToolResult{Content: "secret"}, false, "")
	m.AppendMessages(chat.NewUserMessageItem(&sty, user, nil), chat.NewUserMessageItem(&sty, hidden, nil),
		chat.NewPairingItem(&sty, "secret-link", "secret-qr", remote.Local), chat.NewAssistantMessageItem(&sty, assistant), tool, shell, bash,
		testMessageItem{id: "\x00secret"})
	p := m.remotePage(m.Len(), remoteChatCache{}, nil)
	require.Equal(t, []string{"u", "a", "call", chat.RemoteID(shell), "bash"}, p.IDs)
	require.Len(t, p.Items, 5)
	require.Equal(t, "hello", p.Items[0].Text)
	require.Equal(t, []string{"photo.png"}, p.Items[0].Attachments)
	require.Equal(t, "answer", p.Items[1].Text)
	require.Equal(t, "checking files", p.Items[1].Thinking)
	require.Equal(t, int64(3), p.Items[1].ThinkingSeconds)
	require.Equal(t, "success", p.Items[2].Status)
	require.Equal(t, "main.go", p.Items[2].Target)
	require.Empty(t, p.Items[2].Text)
	require.Equal(t, "shell", p.Items[3].Tool)
	require.Equal(t, "pwd", p.Items[3].Text)
	require.Equal(t, "git status", p.Items[4].Text)
	data, err := json.Marshal(p.History)
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret")
}

func TestRemoteHistoryThinkingStream(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, true)
	reasoning := message.ReasoningContent{Thinking: "checking", StartedAt: 10}
	msg := message.Message{ID: "a", SessionID: m.session.ID, Role: message.Assistant, Parts: []message.ContentPart{reasoning}}
	m.chat.SetMessages(chat.NewAssistantMessageItem(m.com.Styles, &msg))
	m.updateLayoutAndSize()
	r := startControl(t, m)
	snap := r.attach()
	tail := r.history(snap.Screen.HistoryCursor)
	require.Len(t, tail.Items, 1)
	require.Equal(t, "checking", tail.Items[0].Thinking)
	require.Zero(t, tail.Items[0].ThinkingSeconds)
	require.NotNil(t, snap.Viewport)
	require.Equal(t, tail.Items, snap.Viewport.Items)

	update := func(seconds int64) {
		t.Helper()
		next := msg
		next.Parts = []message.ContentPart{reasoning}
		m.Update(pubsub.Event[message.Message]{Type: pubsub.UpdatedEvent, Payload: next})
		delta := r.receive("message")
		require.Nil(t, delta.Screen)
		require.Nil(t, delta.Activity)
		require.NotNil(t, delta.History)
		require.Equal(t, tail.Cursor, delta.History.Cursor)
		require.Equal(t, tail.IDs, delta.History.IDs)
		require.Len(t, delta.History.Items, 1)
		require.Equal(t, reasoning.Thinking, delta.History.Items[0].Thinking)
		require.Equal(t, seconds, delta.History.Items[0].ThinkingSeconds)
		require.NotNil(t, delta.Viewport)
		require.Equal(t, delta.History.Items, delta.Viewport.Items)
	}
	reasoning.Thinking += " files"
	update(0)
	reasoning.FinishedAt = 15
	update(5)
}

func TestRemoteHistoryBudgetAndCache(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	m := NewChat(nil, "")
	msgs := userMessages("large", 16)
	for i := range msgs {
		msgs[i].Parts[0] = message.TextContent{Text: strings.Repeat("界", 12000)}
		m.AppendMessages(chat.NewUserMessageItem(&sty, &msgs[i], nil))
	}
	end := m.Len()
	for end > 0 {
		page := m.remotePage(end, remoteChatCache{}, nil)
		require.NotEmpty(t, page.Items)
		require.Less(t, len(page.Items), len(msgs))
		start := end - len(page.Items)
		require.Equal(t, start > 0, page.more)
		require.Equal(t, start, m.remoteIndex(page.first))
		var size int
		for i, item := range page.Items {
			require.Equal(t, msgs[start+i].ID, item.ID)
			require.Equal(t, item.ID, page.IDs[i])
			require.InDelta(t, 32<<10, len(item.Text), 2)
			size += item.HistoryEntryWeight()
		}
		require.LessOrEqual(t, size, 256<<10)
		delta := m.remotePage(end, page.cache, nil)
		require.Equal(t, page.IDs, delta.IDs)
		require.Empty(t, delta.Items)
		end = start
	}
}

func historyRequest(cursor string) remote.Input {
	return remote.Input{Kind: "history", Payload: remote.Controls{HistoryCursor: cursor}}
}

func (r *testControl) history(cursor string) *remote.History {
	r.t.Helper()
	r.apply(historyRequest(cursor))
	page := r.receive("result").History
	require.NotNil(r.t, page)
	require.Equal(r.t, cursor, page.Cursor)
	return page
}

func TestRemoteHistoryPagesAndLiveTail(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.transcript = transcriptWindow{sessionID: "s1"}
	m.chat.SetMessages(testItems("m", 99)...)
	tool := chat.NewToolMessageItem(m.com.Styles, "a", message.ToolCall{ID: "call", Name: "Read"}, nil, false, "")
	m.chat.AppendMessages(tool)
	m.updateLayoutAndSize()
	m.chat.ScrollToIndex(10)
	m.chat.list.SetSelected(12)
	r := startControl(t, m)
	snap := r.attach()
	cursor := snap.Screen.HistoryCursor
	require.NotEmpty(t, cursor)
	require.Nil(t, snap.History)
	require.Nil(t, r.key("x").History)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest("unknown"))))
	tail := r.history(cursor)
	require.Equal(t, "tail", tail.Mode)
	require.Len(t, tail.Items, 40)
	require.Equal(t, "m-60", tail.IDs[0])
	require.Equal(t, "call", tail.IDs[39])
	require.NotEmpty(t, tail.NextCursor)
	require.NotEqual(t, cursor, tail.NextCursor)
	require.Equal(t, tail, r.history(cursor))
	require.Nil(t, r.key("y").History)
	tool.SetResult(&message.ToolResult{Content: "private"})
	m.Update(plainMsg{})
	change := r.receive("result")
	require.Nil(t, change.Screen)
	require.Nil(t, change.Viewport)
	require.Equal(t, cursor, change.History.Cursor)
	require.Equal(t, tail.IDs, change.History.IDs)
	require.Empty(t, change.History.NextCursor)
	require.Len(t, change.History.Items, 1)
	require.Equal(t, "success", change.History.Items[0].Status)
	m.chat.AppendMessages(testItems("new", 1)...)
	m.Update(plainMsg{})
	delta := r.receive("result").History
	require.Equal(t, cursor, delta.Cursor)
	require.Equal(t, "m-61", delta.IDs[0])
	require.Equal(t, "new-0", delta.IDs[39])
	require.Len(t, delta.Items, 1)
	require.Empty(t, delta.NextCursor)

	older := r.history(tail.NextCursor)
	require.Equal(t, "older", older.Mode)
	require.Len(t, older.Items, 40)
	require.Equal(t, "m-20", older.IDs[0])
	require.Equal(t, "m-59", older.IDs[39])
	require.Equal(t, older, r.history(tail.NextCursor))
	last := r.history(older.NextCursor)
	require.Len(t, last.Items, 20)
	require.Equal(t, "m-0", last.IDs[0])
	require.Equal(t, "m-19", last.IDs[19])
	require.Empty(t, last.NextCursor)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(tail.NextCursor))))
	require.Equal(t, 10, m.chat.FirstVisibleIndex())
	require.Equal(t, "m-12", m.chat.SelectedItem().ID())
	require.False(t, m.chat.Follow())

	m.chat.AppendMessages(testItems("burst", 41)...)
	m.Update(plainMsg{})
	reset := r.receive("result")
	require.Nil(t, reset.History)
	require.NotEmpty(t, reset.Screen.HistoryCursor)
	require.NotEqual(t, cursor, reset.Screen.HistoryCursor)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(older.NextCursor))))
	require.Equal(t, "burst-1", r.history(reset.Screen.HistoryCursor).IDs[0])
	for _, text := range []string{"prompt", "replacement"} {
		m.chat.SetQueued(chat.NewQueuedMessageItem(m.com.Styles, text, nil, 0))
		m.Update(plainMsg{})
		update := r.receive("result").History
		require.Equal(t, reset.Screen.HistoryCursor, update.Cursor)
		require.Len(t, update.Items, 1)
		require.Equal(t, text, update.Items[0].Text)
	}
}

func TestRemoteHistoryUpdatesSharedItemsOutsideTail(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	agent := backgroundAgentItem(t, m, "launch", "call", bgAgentID)
	question := chat.NewPendingSideQuestionItem(m.com.Styles, "question")
	m.chat.SetMessages(question, agent)
	m.chat.AppendMessages(testItems("m", remoteHistoryLimit-1)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	require.Equal(t, agent.ID(), tail.IDs[0])
	require.Equal(t, "running", tail.Items[0].Status)
	require.NotContains(t, tail.IDs, question.ID())
	m.chat.AppendMessages(testItems("new", 1)...)
	m.Update(plainMsg{})
	shifted := r.receive("result").History
	require.NotContains(t, shifted.IDs, agent.ID())

	m.Update(pubsub.Event[message.Message]{
		Type:    pubsub.CreatedEvent,
		Payload: noticeMessage("notice", endedNotice(bgAgentID, agenttools.BackgroundAgentCompleted)),
	})
	change := r.receive("message")
	require.NotNil(t, change.History)
	require.Equal(t, tail.Cursor, change.History.Cursor)
	require.Equal(t, "tail", change.History.Mode)
	require.Equal(t, shifted.IDs, change.History.IDs)
	require.Empty(t, change.History.NextCursor)
	require.Len(t, change.History.Items, 1)
	require.Equal(t, agent.ID(), change.History.Items[0].ID)
	require.Equal(t, "success", change.History.Items[0].Status)
	require.Nil(t, r.key("b").History)

	older := r.history(tail.NextCursor)
	require.Equal(t, []string{question.ID()}, older.IDs)
	require.Equal(t, "running", older.Items[0].Status)
	m.Update(sideQuestionAnsweredMsg{sessionID: "s1", pendingID: question.ID(), exchange: message.SideExchange{Question: message.BilingualText{Working: "question"}, Answer: message.BilingualText{Working: "resolved"}}})
	answer := r.receive("result").History
	require.NotNil(t, answer)
	require.Equal(t, tail.Cursor, answer.Cursor)
	require.Equal(t, shifted.IDs, answer.IDs)
	require.Len(t, answer.Items, 1)
	require.Equal(t, question.ID(), answer.Items[0].ID)
	require.Equal(t, "question\nresolved", answer.Items[0].Text)
	require.Nil(t, r.key("c").History)
}

func TestRemoteHistoryTranslationPolicy(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	reply := endOfTurnReply("reply", 2, 3)
	m.chat.SetMessages(chat.NewAssistantMessageItem(m.com.Styles, &reply))
	m.chat.AppendMessages(testItems("m", remoteHistoryLimit)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	require.Equal(t, "done", r.history(tail.NextCursor).Items[0].Text)
	m.Update(translationEvent(reply.ID, "完成"))
	require.Nil(t, r.key("a").History, "hidden translation must not reset the subscription")

	for _, enabled := range []bool{true, false} {
		ws.EXPECT().TranslationPolicy().Return(config.TranslationPolicy{Enabled: enabled}).Times(2)
		m.Update(translationToggledMsg{})
		change := r.receive("result")
		require.NotNil(t, change.Screen)
		require.NotEqual(t, tail.Cursor, change.Screen.HistoryCursor)
		require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(tail.NextCursor))))
		tail = r.history(change.Screen.HistoryCursor)
		want := "done"
		if enabled {
			want = "完成"
		}
		require.Equal(t, want, r.history(tail.NextCursor).Items[0].Text)
		m.Update(translationToggledMsg{})
		require.Nil(t, r.key("b").History, "an unchanged policy must not reset the subscription")
	}
}

func TestRemoteHistoryTranslationPolicyWithLiveTail(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	reply := endOfTurnReply("reply", 2, 3)
	reply.Translation = "完成"
	m.chat.SetMessages(chat.NewAssistantMessageItem(m.com.Styles, &reply))
	m.chat.AppendMessages(testItems("m", remoteHistoryLimit-1)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	require.Empty(t, tail.NextCursor)
	ws.EXPECT().TranslationPolicy().Return(config.TranslationPolicy{Enabled: true})
	m.Update(translationToggledMsg{})
	change := r.receive("result")
	require.Nil(t, change.Screen)
	require.Equal(t, tail.Cursor, change.History.Cursor)
	require.Equal(t, "完成", change.History.Items[0].Text)

	// NOTE: The browser keeps displaced items without a page request.
	m.chat.AppendMessages(testItems("new", 1)...)
	m.Update(plainMsg{})
	require.NotContains(t, r.receive("result").History.IDs, reply.ID)
	ws.EXPECT().TranslationPolicy().Return(config.TranslationPolicy{})
	m.Update(translationToggledMsg{})
	reset := r.receive("result")
	require.NotEqual(t, tail.Cursor, reset.Screen.HistoryCursor)
	fresh := r.history(reset.Screen.HistoryCursor)
	require.Equal(t, "done", r.history(fresh.NextCursor).Items[0].Text)
}

func TestRemoteHistoryLateTranslation(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.chat.SetShowTranslation(true)
	old, recent := endOfTurnReply("old", 2, 3), endOfTurnReply("recent", 4, 5)
	m.chat.SetMessages(chat.NewAssistantMessageItem(m.com.Styles, &old), chat.NewAssistantMessageItem(m.com.Styles, &recent))
	m.chat.AppendMessages(testItems("m", remoteHistoryLimit-1)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	require.Equal(t, recent.ID, tail.IDs[0])
	m.Update(translationEvent(old.ID, "not shared yet"))
	older := r.history(tail.NextCursor)
	require.Equal(t, "not shared yet", older.Items[0].Text)

	check := func(id, text string) {
		t.Helper()
		m.Update(translationEvent(id, text))
		change := r.receive("message")
		require.Nil(t, change.Screen)
		require.NotNil(t, change.History)
		require.Equal(t, tail.Cursor, change.History.Cursor)
		require.Equal(t, "tail", change.History.Mode)
		require.Equal(t, tail.IDs, change.History.IDs)
		require.Len(t, change.History.Items, 1)
		require.Equal(t, id, change.History.Items[0].ID)
		require.Equal(t, text, change.History.Items[0].Text)
	}
	check(recent.ID, "仍在尾页")
	m.chat.AppendMessages(testItems("new", 1)...)
	m.Update(plainMsg{})
	tail = r.receive("result").History
	require.NotContains(t, tail.IDs, recent.ID)
	check(recent.ID, "移出尾页")
	check(old.ID, "历史页")
	m.Update(translationEvent(old.ID, "历史页"))
	m.Update(translationEvent("missing", "not loaded"))
	require.Nil(t, r.key("x").History)
}

func TestRemoteHistorySubscriptionRetryPreservesBoundary(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.chat.SetMessages(testItems("m", remoteHistoryLimit+1)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	cursor := r.attach().Screen.HistoryCursor
	r.apply(historyRequest(cursor))
	m.chat.AppendMessages(testItems("new", 1)...)
	m.Update(plainMsg{})
	r.apply(historyRequest(cursor))
	first := r.receive("result").History
	delta := r.receive("result").History
	retry := r.receive("result").History
	require.NotEmpty(t, first.NextCursor)
	require.NotEqual(t, first.IDs, delta.IDs)
	require.Equal(t, delta.IDs, retry.IDs)
	require.Equal(t, first.NextCursor, retry.NextCursor)
	require.Equal(t, []string{"m-0"}, r.history(first.NextCursor).IDs)
}

func TestRemoteHistorySubscriptionRetryAfterLocalPreload(t *testing.T) {
	m, _ := remoteWindow(t)
	m.chat.SetMessages(testItems("m", 2)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	first := r.history(r.attach().Screen.HistoryCursor)
	m.chat.PrependMessages(testItems("old", 1)...)
	m.transcript.hasOlder = false
	require.Equal(t, first, r.history(first.Cursor))
	require.Equal(t, []string{"old-0"}, r.history(first.NextCursor).IDs)
}

func TestRemoteHistoryScope(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	require.Empty(t, r.attach().Screen.HistoryCursor)
	install := func(id string) string {
		t.Helper()
		m.Update(loadSessionMsg{session: &session.Session{ID: id}})
		loading := r.receive("session")
		require.Empty(t, loading.Screen.HistoryCursor)
		require.Nil(t, loading.History)
		m.Update(sessionMessagesMsg{transcriptRead: m.loadingTranscript, items: testItems(id, 45)})
		installed := r.receive("result")
		require.NotEmpty(t, installed.Screen.HistoryCursor)
		require.Nil(t, installed.History)
		return installed.Screen.HistoryCursor
	}
	cursor := install("s1")
	first := r.history(cursor)
	queued := r.filter.Filter(m, r.queue(historyRequest(first.NextCursor)))
	require.NotNil(t, queued)
	reloaded := install("s1")
	require.NotEqual(t, cursor, reloaded)
	m.Update(queued)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(first.NextCursor))))
	other := install("s2")
	require.NotEqual(t, reloaded, other)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(reloaded))))
	require.Equal(t, "s2-5", r.history(other).IDs[0])
	m.Update(undoResultMsg{sessionID: "s2"})
	undo := r.receive("result")
	require.Nil(t, undo.History)
	require.NotEqual(t, other, undo.Screen.HistoryCursor)
	fresh := r.history(undo.Screen.HistoryCursor)
	m.chat.RemoveMessage(fresh.IDs[0])
	m.Update(plainMsg{})
	reset := r.receive("result")
	require.Nil(t, reset.History)
	require.NotEqual(t, undo.Screen.HistoryCursor, reset.Screen.HistoryCursor)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(fresh.NextCursor))))
	pending := r.filter.Filter(m, r.queue(historyRequest(reset.Screen.HistoryCursor)))
	require.NotNil(t, pending)
	m.openDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	m.dialog.CloseDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	resume := r.receive("snapshot")
	require.Nil(t, resume.History)
	require.NotEqual(t, reset.Screen.HistoryCursor, resume.Screen.HistoryCursor)
	m.Update(pending)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(reset.Screen.HistoryCursor))))
	r.history(resume.Screen.HistoryCursor)
	reconnected := r.attach()
	require.Nil(t, reconnected.History)
	require.NotEqual(t, resume.Screen.HistoryCursor, reconnected.Screen.HistoryCursor)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(resume.Screen.HistoryCursor))))
}

func remoteWindow(t *testing.T) (*UI, *MockWorkspace) {
	t.Helper()
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.transcript = transcriptWindow{sessionID: "s1", oldestID: "m-0", hasOlder: true}
	m.chat.SetMessages(testItems("m", 40)...)
	m.updateLayoutAndSize()
	warmCaches(m, false)
	return m, ws
}

func TestRemoteHistoryWalksStoredSession(t *testing.T) {
	pinTTLs(t)
	dir := t.TempDir()
	conn, err := db.Connect(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dir)) })
	q := db.New(conn)
	sess, err := session.NewService(q, conn).Create(t.Context(), "History")
	require.NoError(t, err)
	messages := message.NewService(q)
	var want []string
	for _, msg := range userMessages("stored", transcriptPageSize+remoteHistoryLimit+1) {
		created, err := messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: msg.Role, Parts: msg.Parts})
		require.NoError(t, err)
		want = append(want, created.ID)
	}
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &sess
	ws.EXPECT().ListMessagePage(gomock.Any(), sess.ID, gomock.Any(), transcriptPageSize).DoAndReturn(messages.ListPage).Times(2)
	m.Update(m.loadSessionMessagesCmd(sess.ID)())
	require.Equal(t, transcriptPageSize, m.chat.Len())
	m.chat.ScrollToIndex(100)
	m.chat.list.SetSelected(101)
	first := m.chat.list.ItemAt(m.chat.FirstVisibleIndex())
	selected, focus := m.chat.SelectedItem(), m.focus
	r := startControl(t, m)
	var got []string
	for cursor := r.attach().Screen.HistoryCursor; cursor != ""; {
		if cmd := r.apply(historyRequest(cursor)); cmd != nil {
			page, ok := olderMessagesIn(runCmds(m, cmd))
			require.True(t, ok)
			m.Update(page)
		}
		page := r.receive("result").History
		require.NotNil(t, page)
		require.NotEmpty(t, page.IDs)
		got = append(page.IDs, got...)
		cursor = page.NextCursor
	}
	require.Equal(t, want, got)
	require.Same(t, first, m.chat.list.ItemAt(m.chat.FirstVisibleIndex()))
	require.Same(t, selected, m.chat.SelectedItem())
	require.Equal(t, focus, m.focus)
	require.False(t, m.chat.Follow())
}

func TestRemoteHistoryDatabaseBoundary(t *testing.T) {
	m, ws := remoteWindow(t)
	m.transcript.oldestID = "private-boundary"
	m.chat.ScrollToIndex(10)
	m.chat.list.SetSelected(12)
	r := startControl(t, m)
	cursor := r.attach().Screen.HistoryCursor
	tail := r.history(cursor)
	require.NotEmpty(t, tail.NextCursor)
	require.NotContains(t, tail.NextCursor, "private")
	require.Nil(t, m.maybeLoadOlderMessages())
	hidden := userMessages("private", 1)
	hidden[0].Parts = []message.ContentPart{message.TextContent{Text: reminder.Wrap("private")}}
	gomock.InOrder(
		ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "private-boundary", transcriptPageSize).Return(message.Page{Messages: hidden, HasOlder: true}, nil),
		ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "private-0", transcriptPageSize).Return(message.Page{}, errors.New("private database details")),
		ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "private-0", transcriptPageSize).Return(message.Page{Messages: userMessages("old", 41)}, nil),
	)
	land := func(cmd tea.Cmd) tea.Cmd {
		t.Helper()
		page, ok := olderMessagesIn(runCmds(m, cmd))
		require.True(t, ok)
		_, next := m.Update(page)
		return next
	}
	request := historyRequest(tail.NextCursor)
	cmd := r.apply(request)
	require.True(t, m.transcript.loading)
	require.Nil(t, r.filter.Filter(m, r.queue(request)))
	cmd = land(cmd)
	require.True(t, m.transcript.loading, "skip a reminder-only page")
	land(cmd)
	failure := r.receive("result").History
	require.Equal(t, &remote.History{Mode: "error", Cursor: tail.NextCursor}, failure)
	require.False(t, m.transcript.loading)
	land(r.apply(request))
	response := r.receive("result")
	require.Nil(t, response.Viewport)
	older := response.History
	require.Equal(t, tail.NextCursor, older.Cursor)
	require.Equal(t, "older", older.Mode)
	require.Len(t, older.Items, 40)
	require.Equal(t, "old-1", older.Items[0].Text)
	require.Equal(t, "old-40", older.Items[39].Text)
	require.Equal(t, []string{"old-0"}, r.history(older.NextCursor).IDs)
	require.Equal(t, "m-10", m.chat.list.ItemAt(m.chat.FirstVisibleIndex()).(chat.MessageItem).ID())
	require.Equal(t, "m-12", m.chat.SelectedItem().ID())
	require.False(t, m.chat.Follow())
	require.Equal(t, cursor, m.control.screen.HistoryCursor)
}

func TestRemoteHistoryLiveTailDuringOlderRead(t *testing.T) {
	m, ws := remoteWindow(t)
	m.chat.SetMessages(testItems("m", 2)...)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "m-0", transcriptPageSize).Return(message.Page{Messages: userMessages("old", 2)}, nil)
	cmd := r.apply(historyRequest(tail.NextCursor))
	require.True(t, m.transcript.loading)

	appendLive := func(prefix string) *remote.History {
		t.Helper()
		m.chat.AppendMessages(testItems(prefix, 1)...)
		m.Update(plainMsg{})
		delta := r.receive("result").History
		require.NotNil(t, delta)
		require.Equal(t, "tail", delta.Mode)
		require.Equal(t, tail.Cursor, delta.Cursor)
		require.Empty(t, delta.NextCursor)
		return delta
	}
	require.Equal(t, []string{"m-0", "m-1", "a-0"}, appendLive("a").IDs)
	page, ok := olderMessagesIn(runCmds(m, cmd))
	require.True(t, ok)
	m.Update(page)
	older := r.receive("result").History
	require.NotNil(t, older)
	require.Equal(t, tail.NextCursor, older.Cursor)
	require.Equal(t, []string{"old-0", "old-1"}, older.IDs)
	require.Empty(t, older.NextCursor)
	require.Equal(t, []string{"m-0", "m-1", "a-0", "b-0"}, appendLive("b").IDs)
	require.Equal(t, older, r.history(tail.NextCursor))
}

func TestRemoteHistoryTranslationDuringOlderRead(t *testing.T) {
	m, ws := remoteWindow(t)
	m.chat.SetShowTranslation(true)
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	reply := endOfTurnReply("old", 2, 3)
	reply.Parts[1] = message.Finish{Reason: message.FinishReasonToolUse}
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "m-0", transcriptPageSize).
		Return(message.Page{Messages: []message.Message{reply}}, nil)
	page, ok := olderMessagesIn(runCmds(m, r.apply(historyRequest(tail.NextCursor))))
	require.True(t, ok)
	m.Update(translationEvent(reply.ID, "较早的答复"))
	stale := page
	stale.seq--
	stale.items = nil
	m.Update(stale)
	require.Nil(t, m.chat.MessageItem(reply.ID))
	m.Update(page)
	older := r.receive("result").History
	require.Equal(t, tail.NextCursor, older.Cursor)
	require.Equal(t, "较早的答复", older.Items[0].Text)
	require.Contains(t, renderedItem(m.chat.MessageItem(reply.ID)), "较早的答复")
}

func TestRemoteHistoryJoinsLocalRead(t *testing.T) {
	m, ws := remoteWindow(t)
	m.chat.ScrollToTop()
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "m-0", transcriptPageSize).Return(message.Page{Messages: userMessages("old", 3)}, nil)
	cmd := m.maybeLoadOlderMessages()
	require.NotNil(t, cmd)
	require.Nil(t, r.apply(historyRequest(tail.NextCursor)))
	page, ok := olderMessagesIn(runCmds(m, cmd))
	require.True(t, ok)
	m.Update(page)
	response := r.receive("result")
	require.Equal(t, []string{"old-0", "old-1", "old-2"}, response.History.IDs)
	require.Empty(t, response.History.NextCursor)
	require.Equal(t, 3, m.chat.FirstVisibleIndex())
}

func TestRemoteHistoryReadDoesNotFollowReconnect(t *testing.T) {
	m, ws := remoteWindow(t)
	m.chat.list.SetSelected(39)
	r := startControl(t, m)
	tail := r.history(r.attach().Screen.HistoryCursor)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "m-0", transcriptPageSize).Return(message.Page{Messages: userMessages("old", 3), HasOlder: true}, nil)
	cmd := r.apply(historyRequest(tail.NextCursor))
	page, ok := olderMessagesIn(runCmds(m, cmd))
	require.True(t, ok)
	reconnected := r.attach()
	require.Nil(t, reconnected.History)
	m.Update(page)
	require.Equal(t, 43, m.chat.Len())
	require.True(t, m.chat.Follow())
	require.Equal(t, "m-39", m.chat.SelectedItem().ID())
	require.Nil(t, r.key("a").History)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(tail.NextCursor))))
	fresh := r.history(reconnected.Screen.HistoryCursor)
	older := r.history(fresh.NextCursor)
	require.Equal(t, []string{"old-0", "old-1", "old-2"}, older.IDs)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "old-0", transcriptPageSize).Return(message.Page{}, message.ErrCursorNotFound)
	missing, ok := olderMessagesIn(runCmds(m, r.apply(historyRequest(older.NextCursor))))
	require.True(t, ok)
	m.Update(missing)
	reset := r.receive("result")
	require.Nil(t, reset.History)
	require.NotEmpty(t, reset.Screen.HistoryCursor)
	require.NotEqual(t, fresh.Cursor, reset.Screen.HistoryCursor)
	require.Nil(t, r.filter.Filter(m, r.queue(historyRequest(older.NextCursor))))
}
