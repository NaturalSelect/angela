package model

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/remote/remotetest"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/completions"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/undo"
)

type testControl struct {
	t        *testing.T
	ctx      context.Context
	m        *UI
	client   *remotetest.Client
	filter   *Filter
	messages chan any
	link     string
	seq      uint64
}

func remoteUI(t *testing.T) (*UI, *MockWorkspace) {
	t.Helper()
	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().WorkingDir().Return("/work").AnyTimes()
	ws.EXPECT().Config().Return(&config.Config{Options: &config.Options{TUI: &config.TUIOptions{}}}).AnyTimes()
	ws.EXPECT().CanEnterSandbox().Return(true).AnyTimes()
	ws.EXPECT().PermissionYoloSkipMerge().Return(true).AnyTimes()
	ws.EXPECT().DataMaskingPolicy().Return(config.DataMaskingPolicy{}).AnyTimes()
	m := newBusyUIWithWorkspace(ws)
	m.state, m.session = uiLanding, nil
	m.textarea.SetVirtualCursor(false)
	m.textarea.Focus()
	warmCaches(m, false)
	return m, ws
}

func newTestControl(t *testing.T, m *UI) *testControl {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	r := &testControl{t: t, ctx: ctx, m: m, filter: NewFilter(), messages: make(chan any, 16)}
	m.com.Remote = remote.New(func(v any) { r.messages <- v }, nil)
	t.Cleanup(m.com.Remote.Close)
	return r
}

func startControl(t *testing.T, m *UI) *testControl {
	t.Helper()
	r := newTestControl(t, m)
	link, err := m.com.Remote.Start(context.Background(), remote.Connection{Mode: remote.Local})
	require.NoError(t, err)
	r.link = link
	return r
}

func dialControl(t *testing.T, ctx context.Context, link string) *remotetest.Client {
	t.Helper()
	addr, token, _ := strings.Cut(link, "#")
	key, err := base64.RawURLEncoding.DecodeString(token)
	require.NoError(t, err)
	conn, err := remotetest.Dial(ctx, addr, nil)
	require.NoError(t, err)
	t.Cleanup(func() { conn.CloseNow() })
	client, err := remotetest.Handshake(ctx, conn, key)
	require.NoError(t, err)
	return client
}

func (r *testControl) next() tea.Msg {
	r.t.Helper()
	select {
	case v := <-r.messages:
		return v
	case <-r.ctx.Done():
		r.t.Fatal("missing controller message")
	}
	return nil
}

func (r *testControl) attach() remote.Changes {
	r.t.Helper()
	r.client = dialControl(r.t, r.ctx, r.link)
	a := r.next()
	require.IsType(r.t, remote.Attach{}, a)
	r.m.Update(a)
	var e remote.Event
	require.NoError(r.t, json.Unmarshal(r.client.Receive(r.t, r.ctx), &e))
	require.Equal(r.t, "snapshot", e.Kind)
	require.Equal(r.t, r.seq, e.Seq)
	return e.Payload
}

func (r *testControl) receive(kind string) remote.Changes {
	r.t.Helper()
	var e remote.Event
	require.NoError(r.t, json.Unmarshal(r.client.Receive(r.t, r.ctx), &e))
	r.seq++
	require.Equal(r.t, r.seq, e.Seq)
	require.Equal(r.t, kind, e.Kind)
	return e.Payload
}

func (r *testControl) queue(in remote.Input) remote.Delivery {
	r.t.Helper()
	data, err := json.Marshal(in)
	require.NoError(r.t, err)
	r.client.SendInput(r.t, r.ctx, data)
	return r.next().(remote.Delivery)
}

func (r *testControl) apply(in remote.Input) tea.Cmd {
	r.t.Helper()
	msg := r.filter.Filter(r.m, r.queue(in))
	require.NotNil(r.t, msg)
	_, cmd := r.m.Update(msg)
	return cmd
}

func (r *testControl) key(name string) remote.Changes {
	r.t.Helper()
	r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: name}})
	return r.receive("key")
}

func panelKey(panel *remote.Panel, key string) remote.Input {
	p := remote.Controls{Key: key, RequestID: panel.RequestID}
	if panel.Selected >= 0 {
		p.OptionID = panel.Options[panel.Selected].ID
	}
	return remote.Input{Kind: "key", Payload: p}
}

func (r *testControl) command(name string) *remote.Panel {
	r.t.Helper()
	r.key("/")
	var p *remote.Panel
	for _, ch := range name {
		p = r.key(string(ch)).Panel
	}
	require.NotNil(r.t, p)
	require.Equal(r.t, name, p.Options[p.Selected].ID)
	return p
}

func TestRemoteProgram(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	ws.EXPECT().StartupWarnings().Return(nil)
	ws.EXPECT().ListAllUserMessages(gomock.Any()).Return(nil, nil).AnyTimes()
	ws.EXPECT().ListCustomCommands(gomock.Any()).Return(nil, nil).AnyTimes()
	ws.EXPECT().ListSkills(gomock.Any()).Return(nil, nil).AnyTimes()
	ws.EXPECT().LSPGetStates().Return(nil).AnyTimes()
	ws.EXPECT().AgentIsReady().Return(false).AnyTimes()
	ws.EXPECT().PermissionMode().Return(permission.ModeManual).AnyTimes()
	ws.EXPECT().MCPWaitForInit(gomock.Any()).Return(context.Canceled).AnyTimes()
	m.status = NewStatus(m.com, m)
	m.updateLayoutAndSize()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	program := tea.NewProgram(
		m,
		tea.WithContext(ctx), tea.WithInput(nil), tea.WithOutput(io.Discard),
		tea.WithoutRenderer(), tea.WithoutSignalHandler(),
		tea.WithWindowSize(m.width, m.height), tea.WithFilter(NewFilter().Filter),
	)
	m.com.Remote = remote.New(func(msg any) { program.Send(msg) }, nil)
	t.Cleanup(m.com.Remote.Close)
	link, err := m.com.Remote.Start(context.Background(), remote.Connection{Mode: remote.Local})
	require.NoError(t, err)
	finished := make(chan error, 1)
	go func() { _, err := program.Run(); finished <- err }()
	program.Send(tea.KeyPressMsg{Code: 'a', Text: "a"})
	client := dialControl(t, ctx, link)
	read := func() remote.Event {
		var e remote.Event
		require.NoError(t, json.Unmarshal(client.Receive(t, ctx), &e))
		return e
	}
	snapshot := read()
	require.Equal(t, "snapshot", snapshot.Kind)
	require.Equal(t, "a", snapshot.Payload.Editor.Draft)
	client.SendInput(t, ctx, []byte(`{"kind":"key","payload":{"key":"b"}}`))
	update := read()
	require.Equal(t, snapshot.Seq+1, update.Seq)
	require.Equal(t, "ab", update.Payload.Editor.Draft)
	program.Quit()
	require.NoError(t, <-finished)
	m.com.Remote.Close()
	require.Equal(t, "ab", m.textarea.Value())
}

func (r *testControl) localKey(code rune) {
	r.t.Helper()
	_, cmd := r.m.Update(tea.KeyPressMsg{Code: code})
	for _, result := range runCmds(r.m, cmd) {
		if change, ok := result.(dialog.RemoteChanged); ok {
			require.NoError(r.t, change.Err)
			r.link = change.Link
			r.m.Update(change)
		}
	}
}

func TestRemoteLocalCommand(t *testing.T) {
	pinTTLs(t)
	m, _ := remoteUI(t)
	m.status = NewStatus(m.com, m)
	m.height = 52
	m.updateLayoutAndSize()
	r := newTestControl(t, m)
	for _, letter := range "/remote" {
		m.Update(tea.KeyPressMsg{Code: letter, Text: string(letter)})
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, m.dialog.ContainsDialog(dialog.RemoteID))
	require.False(t, m.header.sharing)
	for range remote.Modes() {
		r.localKey(tea.KeyTab)
	}
	r.localKey(tea.KeyEnter)
	require.False(t, m.header.sharing)
	require.False(t, m.pairingVisible())
	r.localKey(tea.KeyEnter)
	require.True(t, m.header.sharing)
	require.False(t, m.dialog.HasDialogs())
	require.False(t, m.hasSession())
	require.True(t, m.pairingVisible())
	require.True(t, m.textarea.Focused())
	frame := ansi.Strip(strings.Join(drawFrame(m, uiLanding), "\n"))
	for _, part := range []string{
		"[Sharing]", "ws://127.0.0.1:", "https://naturalselect.github.io/angela/#connect=",
		"Copy 1", "Copy 2", "Copy 3", "▀", "Local only",
	} {
		require.True(t, strings.Contains(frame, part), "missing %s", part)
	}
	row, col := visiblePosition(t, m, "Copy 3")
	_, copyCmd := m.Update(tea.MouseClickMsg{X: m.layout.main.Min.X + col, Y: m.layout.main.Min.Y + row, Button: tea.MouseLeft})
	require.NotNil(t, copyCmd)
	require.True(t, strings.Contains(ansi.Strip(m.chat.list.Render()), "Copied"))
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	require.True(t, m.header.sharing)
	require.False(t, m.pairingVisible())
	require.Equal(t, uiFocusEditor, m.focus)
	require.True(t, m.textarea.Focused())
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.openDialog(dialog.RemoteID)
	r.localKey('q')
	require.True(t, m.pairingVisible())
	rendered := strings.Join(drawFrame(m, uiLanding), "\n")
	require.True(t, strings.Contains(rendered, remote.BrowserLink(r.link)))
	short := ansi.Strip(rendered)
	for _, part := range []string{"Copy 2", "Copy 3", "WebSocket", "Browser"} {
		require.True(t, strings.Contains(short, part), "missing %s in %v", part, m.layout.main)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, uiFocusMain, m.focus)
	m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	require.True(t, strings.Contains(ansi.Strip(m.chat.list.Render()), "Copied"))
	m.Update(common.CoalescedWheelMsg{DeltaY: -40})
	require.True(t, strings.Contains(ansi.Strip(m.chat.list.Render()), "Copy 1"))
	m.openDialog(dialog.RemoteID)
	r.localKey('r')
	r.localKey(tea.KeyEnter)
	require.Equal(t, 1, m.chat.Len())
	require.True(t, m.pairingVisible())
	m.openDialog(dialog.RemoteID)
	r.localKey('s')
	require.False(t, m.header.sharing)
	require.False(t, m.pairingVisible())
	require.False(t, m.dialog.HasDialogs())
}

func TestRemotePairingPrivacy(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.updateLayoutAndSize()
	public := chat.NewAssistantMessageItem(m.com.Styles, codeReplyMessage())
	m.chat.SetMessages(public)
	r := newTestControl(t, m)
	m.openDialog(dialog.RemoteID)
	for range remote.Modes() {
		r.localKey(tea.KeyTab)
	}
	r.localKey(tea.KeyEnter)
	r.localKey(tea.KeyEnter)
	require.True(t, m.pairingVisible())
	_, safe := m.remotePanel()
	require.False(t, safe)

	checkSnapshot := func(snap remote.Changes) {
		t.Helper()
		require.False(t, m.pairingVisible())
		require.Same(t, public, m.chat.MessageItem(public.ID()))
		require.Equal(t, 1, m.chat.Len())
		payload, err := json.Marshal(snap)
		require.NoError(t, err)
		_, token, _ := strings.Cut(r.link, "#")
		for _, secret := range []string{token, "#connect=", chat.PairingItemID, "█", "▀", "▄"} {
			require.False(t, strings.Contains(string(payload), secret))
		}
		require.NotNil(t, snap.Viewport)
		require.Equal(t, []string{public.ID()}, snap.Viewport.IDs)
		require.Len(t, snap.Viewport.Items, 1)
		require.Equal(t, chat.RemoteItem(public, 32768), snap.Viewport.Items[0])
	}
	checkSnapshot(r.attach())
	old := r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: "x"}})
	filtered := r.filter.Filter(m, old)
	require.NotNil(t, filtered)
	m.openDialog(dialog.RemoteID)
	m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	require.False(t, m.dialog.HasDialogs())
	require.True(t, m.pairingVisible())
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	require.Nil(t, r.filter.Filter(m, old))
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	checkSnapshot(r.receive("snapshot"))
	require.Nil(t, r.filter.Filter(m, old))
	m.Update(filtered)
	require.Equal(t, "a", r.key("a").Editor.Draft)
}

func TestRemoteActivityTicks(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, true)
	r := startControl(t, m)
	snap := r.attach()
	require.Equal(t, new("Thinking"), snap.Activity)
	m.Update(spinner.TickMsg{})
	require.Equal(t, r.seq, m.control.seq, "an unchanged tick must not publish")

	m.retryStatus = &retryStatus{
		sessionID: m.session.ID, attempt: 1, maxAttempt: 3, until: time.Now().Add(time.Minute),
		reason: "\x1b[31mRate\x1b[0m\u202e\nlimited",
	}
	m.Update(spinner.TickMsg{})
	retry := r.receive("result")
	require.NotNil(t, retry.Activity)
	require.Contains(t, *retry.Activity, "Retrying 1/3: Rate limited (")
	require.Equal(t, remote.Changes{Activity: retry.Activity}, retry)

	m.retryStatus.until = time.Now().Add(-time.Second)
	m.Update(spinner.TickMsg{})
	require.Equal(t, remote.Changes{Activity: new("Thinking")}, r.receive("result"))
	m.session.ThinkingStartedAt = time.Now().Add(-10 * time.Second).UnixMilli()
	m.Update(spinner.TickMsg{})
	slow := r.receive("result")
	require.NotNil(t, slow.Activity)
	require.Contains(t, *slow.Activity, "Thinking (")
	require.Equal(t, remote.Changes{Activity: slow.Activity}, slow)

	m.chat.AppendMessages(chat.NewToolMessageItem(m.com.Styles, "a", message.ToolCall{
		ID: "call", Name: "Read", Input: `{"file_path":"/private/main.go","description":"private"}`,
	}, nil, false, ""))
	m.Update(plainMsg{})
	delta := r.receive("result")
	require.Equal(t, new("Read main.go"), delta.Activity)
	require.Nil(t, delta.Screen)
	require.Equal(t, delta.Activity, r.attach().Activity)
}

func TestRemoteActivityPauseAndClear(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.backgroundAgentsCache.set(1)
	r := startControl(t, m)
	require.Equal(t, new(""), r.attach().Activity, "no activity on the landing page")
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.Update(plainMsg{})
	delta := r.receive("result")
	require.False(t, delta.Screen.Busy)
	require.Equal(t, new("1 background agent running"), delta.Activity)
	m.session = &session.Session{ID: "s2"}
	m.Update(plainMsg{})
	require.Equal(t, delta.Activity, r.receive("result").Activity)

	m.openDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	m.backgroundAgentsCache.set(2)
	m.Update(spinner.TickMsg{})
	require.Equal(t, r.seq, m.control.seq)
	require.Equal(t, remote.Changes{Paused: true}, r.attach())
	m.dialog.CloseDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	require.Equal(t, new("2 background agents running"), r.receive("snapshot").Activity)

	m.backgroundAgentsCache.set(0)
	m.Update(plainMsg{})
	require.Equal(t, remote.Changes{Activity: new("")}, r.receive("result"))
	m.Update(spinner.TickMsg{})
	require.Equal(t, r.seq, m.control.seq)
}

func TestRemoteEventBoundary(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	m.openDialog(dialog.RemoteID)
	m.textarea.SetValue("draft")
	m.textarea.MoveToEnd()
	snap := r.attach()
	require.False(t, m.dialog.HasDialogs())
	require.Empty(t, snap.Screen.SessionID)
	require.Equal(t, "landing", snap.Screen.Page)
	require.Equal(t, "draft", snap.Editor.Draft)
	require.Equal(t, 5, snap.Editor.Column)
	m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 34})
	delta := r.receive("key")
	require.Equal(t, "drafta", delta.Editor.Draft)
	require.Nil(t, delta.Screen)
	require.Nil(t, delta.Viewport)
	require.Equal(t, 110, r.receive("resize").Screen.Width)
	require.Equal(t, "drafta界", r.key("界").Editor.Draft)
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "more"}})
	require.Equal(t, "drafta界more", r.receive("paste").Editor.Draft)
	m.Update(openEditorMsg{Text: "async"})
	require.Equal(t, "async", r.receive("result").Editor.Draft)
	m.Update(loadSessionMsg{session: &session.Session{ID: "next"}})
	require.Equal(t, "next", r.receive("session").Screen.SessionID)
	m.Update(sessionMessagesMsg{transcriptRead: &transcriptRead{sessionID: "other"}, items: []chat.MessageItem{chat.NewQueuedMessageItem(m.com.Styles, "wrong", nil, 0)}})
	m.Update(sessionMessagesMsg{transcriptRead: m.loadingTranscript, items: []chat.MessageItem{chat.NewQueuedMessageItem(m.com.Styles, "right", nil, 0)}})
	v := r.receive("result").Viewport
	require.Equal(t, "right", v.Items[0].Text)
	m.Update(pubsub.Event[message.Message]{Type: pubsub.CreatedEvent, Payload: message.Message{ID: "added", SessionID: "next", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "added"}}}})
	require.Contains(t, r.receive("message").Viewport.IDs, "added")
	m.Update(loadSessionMsg{session: &session.Session{ID: "other"}})
	delta = r.receive("session")
	require.Equal(t, "other", delta.Screen.SessionID)
	require.Empty(t, delta.Viewport.IDs)
	require.Equal(t, delta.Screen, r.attach().Screen)
}

func completionInsert(panel *remote.Panel) remote.Input {
	option := panel.Options[panel.Selected]
	return remote.Input{Kind: "key", Payload: remote.Controls{
		Key: "enter", RequestID: panel.RequestID, OptionID: option.ID,
	}}
}

func TestRemoteCompletionInsertIsSingleUse(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"message", "shell"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			m, _ := remoteUI(t)
			m.bangMode = mode == "shell"
			r := startControl(t, m)
			r.attach()
			r.key("#")
			m.Update(completions.CompletionItemsLoadedMsg{Generation: 1, Files: []completions.FileCompletionValue{
				{Path: "a.go"}, {Path: "b.go"},
			}})
			initial := completionInsert(r.receive("result").Panel)
			stale := r.filter.Filter(m, r.queue(initial))
			require.NotNil(t, stale)
			current := completionInsert(r.key("b").Panel)
			require.Equal(t, initial.Payload.RequestID, current.Payload.RequestID)
			require.NotEqual(t, initial.Payload.OptionID, current.Payload.OptionID)
			m.Update(stale)
			require.True(t, m.completionsOpen)
			for _, p := range []remote.Controls{{Key: "enter"}, {Key: "kpenter"}, {Key: "tab"}, {Key: "y", Ctrl: true}} {
				require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: p})), "%+v", p)
			}
			literal := remote.Input{Kind: "key", Payload: remote.Controls{Key: "extended", Text: "enter"}}
			require.NotNil(t, r.filter.Filter(m, r.queue(literal)))

			first := r.filter.Filter(m, r.queue(current))
			second := r.filter.Filter(m, r.queue(current))
			require.NotNil(t, first)
			require.NotNil(t, second)
			m.Update(first)
			require.Empty(t, r.receive("key").Panel.ID)
			m.Update(second)
			require.Nil(t, r.filter.Filter(m, r.queue(current)))
			require.Equal(t, "b.go ", m.textarea.Value())
			require.Equal(t, mode == "shell", m.bangMode)
			require.Empty(t, m.pendingSessionInputs)

			r.key("#")
			m.Update(completions.CompletionItemsLoadedMsg{Generation: 2, Files: []completions.FileCompletionValue{{Path: "b.go"}}})
			reopened := completionInsert(r.receive("result").Panel)
			require.NotEqual(t, current.Payload.RequestID, reopened.Payload.RequestID)
			m.Update(second)
			require.True(t, m.completionsOpen)
			require.Equal(t, "b.go #", m.textarea.Value())
		})
	}
}

func TestRemoteCompletions(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.com.Config().Agents = mentionConfig().Agents
	m.skillEntries = []skills.CatalogEntry{{Name: "jq", Description: "private"}, {Name: "setup"}}
	m.textarea.SetValue("ask ")
	m.textarea.MoveToEnd()
	r := startControl(t, m)
	r.attach()

	opened := r.key("@")
	require.Equal(t, "dialog", opened.Screen.Focus)
	require.Equal(t, "ask @", opened.Editor.Draft)
	require.Equal(t, 5, opened.Editor.Column)
	require.Equal(t, "completions", opened.Panel.ID)
	require.Equal(t, "deep-research", opened.Panel.Options[opened.Panel.Selected].Label)
	m.Update(completions.CompletionItemsLoadedMsg{Files: []completions.FileCompletionValue{{Path: "late.go"}}})
	moved := r.key("up")
	require.Nil(t, moved.Editor)
	require.Equal(t, opened.Panel.Selected-1, moved.Panel.Selected)
	require.Equal(t, "explore", moved.Panel.Options[moved.Panel.Selected].Label)
	require.Nil(t, r.filter.Filter(m, r.queue(completionInsert(opened.Panel))))
	r.apply(completionInsert(moved.Panel))
	accepted := r.receive("key")
	require.Empty(t, accepted.Panel.ID)
	require.Equal(t, "editor", accepted.Screen.Focus)
	require.Equal(t, "ask @explore ", accepted.Editor.Draft)

	require.Equal(t, "completions", r.key("&").Panel.ID)
	require.Empty(t, r.key("z").Panel.Options)
	require.Len(t, r.key("backspace").Panel.Options, 2)
	filtered := r.key("j").Panel
	require.Len(t, filtered.Options, 1)
	require.Equal(t, "jq", filtered.Options[filtered.Selected].Label)
	require.Empty(t, filtered.Options[0].Description)
	empty := r.key("z").Panel
	require.Equal(t, "completions", empty.ID)
	require.Equal(t, -1, empty.Selected)
	require.Empty(t, empty.Options)
	require.Contains(t, empty.Text, "Esc")
	require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}})))
	require.True(t, m.completionsOpen)
	closed := r.key("esc")
	require.Empty(t, closed.Panel.ID)
	require.Equal(t, "editor", closed.Screen.Focus)
	require.Equal(t, "ask @explore &jz", m.textarea.Value())
}

func TestRemoteBangCommandUsesUserShellWithSandboxActive(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.sandboxActive = true
	warmCaches(m, false)
	r := startControl(t, m)
	r.attach()
	require.True(t, r.key("!").Editor.ShellMode)
	const command = "git commit -m example"
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: command}})
	require.Equal(t, command, r.receive("paste").Editor.Draft)
	ws.EXPECT().RunUserShellCommand(gomock.Any(), "s1", command, gomock.Any(), gomock.Not(nil), false)
	runInputBatch(r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}}))
}

func TestRemoteShellFileCompletions(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.bangMode = true
	r := startControl(t, m)
	r.attach()
	loading := r.key("#")
	require.Equal(t, "dialog", loading.Screen.Focus)
	require.True(t, loading.Editor.ShellMode)
	require.Equal(t, "completions", loading.Panel.ID)
	require.Empty(t, loading.Panel.Options)
	require.Equal(t, -1, loading.Panel.Selected)
	require.Equal(t, "editor", r.key("esc").Screen.Focus)
	r.key("backspace")
	r.key("#")
	r.key("m")
	m.Update(completions.CompletionItemsLoadedMsg{
		Generation: 2,
		Files:      []completions.FileCompletionValue{{Path: "main.go"}, {Path: "other.go"}},
		Resources:  []completions.ResourceCompletionValue{{MCPName: "docs", Title: "Manual", URI: "private"}},
	})
	p := r.receive("result").Panel
	require.Equal(t, "completions", p.ID)
	require.Len(t, p.Options, 2)
	require.ElementsMatch(t, []string{"main.go", "docs/Manual"}, []string{p.Options[0].Label, p.Options[1].Label})
	require.Equal(t, "editor", r.key("esc").Screen.Focus)
	require.True(t, m.bangMode)
	require.Equal(t, "#m", m.textarea.Value())
}

func TestRemoteCompletionsYieldToOtherFocus(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.completionsOpen = true
	m.completions.SetAgents([]completions.AgentCompletionValue{{ID: "explore"}})
	m.focus = uiFocusMain
	p, safe := m.remotePanel()
	require.True(t, safe)
	require.Empty(t, p.ID)
	require.Equal(t, "chat", m.remoteScreen().Focus)
	m.focus = uiFocusEditor
	m.activeInline = dialog.NewQuestionForm(m.com.Styles, question.Request{
		ID: "b1", Questions: []question.Question{{ID: "q", Type: question.TypeFreeText, Text: "Ready?"}},
	})
	p, safe = m.remotePanel()
	require.True(t, safe)
	require.Equal(t, "question", p.ID)
	require.Equal(t, "question", m.remoteScreen().Focus)
	m.dialog.OpenDialog(dialog.NewQuit(m.com))
	p, safe = m.remotePanel()
	require.True(t, safe)
	require.Equal(t, dialog.QuitID, p.ID)
	require.Equal(t, "dialog", m.remoteScreen().Focus)
}

func TestRemotePrivateAndRevocation(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	panel := r.command("remote")
	require.Equal(t, "Private setup — use the host", panel.Options[panel.Selected].UnavailableReason)
	require.Nil(t, r.filter.Filter(m, r.queue(panelKey(panel, "enter"))))
	require.False(t, m.dialog.ContainsDialog(dialog.RemoteID))
	input := remote.Input{Kind: "key", Payload: remote.Controls{Key: "x"}}
	old := r.queue(input)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, m.dialog.ContainsDialog(dialog.RemoteID))
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	require.Nil(t, r.filter.Filter(m, old))
	m.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	m.Update(tea.PasteMsg{Content: "local-only"})
	require.Equal(t, remote.Changes{Paused: true}, r.attach())
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Empty(t, r.receive("snapshot").Editor.Draft)
	r.receive("key")
	require.Nil(t, r.filter.Filter(m, old))
	old = r.queue(input)
	filtered := r.filter.Filter(m, old)
	r.attach()
	m.Update(filtered)
	require.Empty(t, m.textarea.Value())
	old = r.queue(input)
	filtered = r.filter.Filter(m, old)
	m.com.Remote.Stop()
	require.Nil(t, r.filter.Filter(m, old))
	m.Update(filtered)
	require.Empty(t, m.textarea.Value())
}

func TestRemoteCommandShortcuts(t *testing.T) {
	pinTTLs(t)
	t.Setenv("EDITOR", "test-editor")
	m, _ := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.agentActive.CatwalkCfg.SupportsImages = true
	warmCaches(m, false)
	r := startControl(t, m)
	r.attach()
	for _, key := range []string{"f", "o"} {
		require.Nil(t, r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Ctrl: true, Key: key}}))
		require.Nil(t, r.receive("key").Panel)
		require.False(t, m.dialog.HasDialogs())
	}

	// NOTE: Neither shortcut targets the available New Session row.
	menu := r.key("/").Panel
	require.Equal(t, "new_session", menu.Options[menu.Selected].ID)
	require.Contains(t, menu.Options, remote.Option{
		ID: "file_picker", Label: "Add Attachment", Description: "ctrl+f", UnavailableReason: "Not available in the browser",
	})
	require.Contains(t, menu.Options, remote.Option{
		ID: "open_external_editor", Label: "Open External Editor", Description: "ctrl+o", UnavailableReason: "Not available in the browser",
	})
	for _, key := range []string{"f", "o"} {
		shortcut := panelKey(menu, key)
		shortcut.Payload.Ctrl = true
		require.Nil(t, r.apply(shortcut))
		require.Nil(t, r.receive("key").Panel)
		require.Equal(t, dialog.CommandsID, m.dialog.DialogLast().ID())
	}
	r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Ctrl: true, Key: "d"}})
	require.Empty(t, r.receive("key").Panel.ID)
	require.True(t, m.detailsOpen)
}

func TestRemotePrivateArguments(t *testing.T) {
	t.Parallel()
	m, _ := remoteUI(t)
	m.customCommands = []commands.CustomCommand{
		{ID: "private/invalid", Name: "Invalid", Arguments: []commands.Argument{{ID: "INPUT", Title: "unsafe\u202e"}}},
		{ID: "private/path", Name: "Ask Side Question", Arguments: []commands.Argument{{ID: "QUESTION", Required: true}}},
	}
	r := startControl(t, m)
	r.attach()
	r.key("/")
	menu := r.key("tab").Panel
	require.NotEmpty(t, menu.Options[menu.Selected].UnavailableReason)
	require.Nil(t, r.filter.Filter(m, r.queue(panelKey(menu, "enter"))))
	confirm := panelKey(menu, "y")
	confirm.Payload.Ctrl = true
	require.Nil(t, r.filter.Filter(m, r.queue(confirm)))
	menu = r.key("down").Panel
	row := menu.Options[menu.Selected]
	require.Empty(t, row.UnavailableReason)
	require.False(t, row.Disabled)

	escape := r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: "esc"}})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Equal(t, dialog.ArgumentsID, m.dialog.DialogLast().ID())
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	m.Update(tea.PasteMsg{Content: "local-only"})
	require.Nil(t, r.filter.Filter(m, escape))
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	snap := r.receive("snapshot")
	require.Empty(t, snap.Panel.ID)
	require.Empty(t, snap.Editor.Draft)
	require.Equal(t, "x", r.key("x").Editor.Draft)
}

func (r *testControl) openSetting(label string) *remote.Panel {
	r.t.Helper()
	r.key("/")
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: label}})
	menu := r.receive("paste").Panel
	row := menu.Options[menu.Selected]
	require.Contains(r.t, row.Label, label)
	require.Empty(r.t, row.UnavailableReason)
	r.apply(panelKey(menu, "enter"))
	return r.receive("key").Panel
}

func TestRemoteSettingsPickers(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	for _, tc := range []struct{ label, id, current, choice string }{
		{"Notification Style", dialog.NotificationsID, "Auto", "Bell"},
		{"Data Masking", dialog.DataMaskingID, "Inherit", "Force on"},
	} {
		p := r.openSetting(tc.label)
		require.Equal(t, tc.id, p.ID)
		require.Equal(t, tc.current, p.Options[p.Selected].Label)
		require.True(t, p.Options[p.Selected].Selected)
		stale := panelKey(p, "enter")
		moved := r.key("down").Panel
		require.True(t, moved.Options[p.Selected].Selected)
		require.False(t, moved.Options[moved.Selected].Selected)
		require.Nil(t, r.filter.Filter(m, r.queue(stale)))
		r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: tc.choice}})
		filtered := r.receive("paste").Panel
		require.Equal(t, tc.choice, filtered.Input)
		require.Equal(t, tc.choice, filtered.Options[filtered.Selected].Label)
		require.Empty(t, filtered.Options[filtered.Selected].UnavailableReason)
		r.key("esc")
		p = r.openSetting(tc.label)
		require.NotEqual(t, stale.Payload.RequestID, p.RequestID)
		require.Nil(t, r.filter.Filter(m, r.queue(stale)))
		r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: tc.choice}})
		p = r.receive("paste").Panel
		if tc.id == dialog.NotificationsID {
			ws.EXPECT().SetConfigField(config.ScopeGlobal, "options.notifications", "bell").Return(nil)
		} else {
			ws.EXPECT().SetDataMaskingMode(config.MaskingOn)
		}
		cmd := r.apply(panelKey(p, "enter"))
		result := r.receive("key")
		require.Empty(t, result.Panel.ID)
		if tc.id == dialog.NotificationsID {
			require.True(t, result.Notice.Pending)
			m.Update(workMsg(t, cmd))
			result = r.receive("result")
		}
		require.Equal(t, "success", result.Notice.Level)
	}
}

func TestRemoteNotificationSaveFailure(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	save := func() tea.Cmd {
		p := r.openSetting("Notification Style")
		ws.EXPECT().SetConfigField(config.ScopeGlobal, "options.notifications", "auto").Return(io.ErrUnexpectedEOF)
		cmd := r.apply(panelKey(p, "enter"))
		require.True(t, r.receive("key").Notice.Pending)
		return cmd
	}
	m.Update(workMsg(t, save()))
	n := r.receive("result").Notice
	require.Equal(t, "error", n.Level)
	require.NotContains(t, n.Text, io.ErrUnexpectedEOF.Error())
	require.Contains(t, m.status.msg.Msg, io.ErrUnexpectedEOF.Error())

	cmd := save()
	m.startRemoteNotice("Another action")
	m.Update(plainMsg{})
	require.Equal(t, "Another action", r.receive("result").Notice.Text)
	m.Update(workMsg(t, cmd))
	require.Equal(t, r.seq, m.control.seq, "the late failure must not replace a newer notice")
}

func TestRemoteSubagentLimits(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	ws.EXPECT().SubagentLimits().Return(config.SubagentLimits{Depth: 2, MaxConcurrent: 8})
	r := startControl(t, m)
	r.attach()
	p := r.openSetting("Subagent Limits")
	require.Equal(t, dialog.ArgumentsID, p.ID)
	require.Equal(t, "2", p.Input)
	require.Equal(t, "8", p.Fields[1].Value)
	r.key("backspace")
	r.key("x")
	r.apply(panelKey(p, "enter"))
	second := r.receive("key").Panel
	require.NotEqual(t, p.RequestID, second.RequestID)
	require.Nil(t, r.filter.Filter(m, r.queue(panelKey(p, "enter"))))
	r.apply(panelKey(second, "enter"))
	invalid := r.receive("key").Panel
	require.Contains(t, invalid.Text, "whole number")
	require.True(t, invalid.Fields[0].Focused)
	r.key("backspace")
	r.key("0")
	r.apply(panelKey(invalid, "enter"))
	second = r.receive("key").Panel
	r.key("backspace")
	r.key("0")
	ws.EXPECT().SetSubagentLimits(config.SubagentLimits{}).Return(io.ErrUnexpectedEOF)
	r.apply(panelKey(second, "enter"))
	warning := r.receive("key").Notice
	require.Equal(t, "warning", warning.Level)
	require.NotContains(t, warning.Text, io.ErrUnexpectedEOF.Error())
	r.key("backspace")
	r.key("4")
	ws.EXPECT().SetSubagentLimits(config.SubagentLimits{Depth: 0, MaxConcurrent: 4}).Return(nil)
	r.apply(panelKey(second, "enter"))
	result := r.receive("key")
	require.Empty(t, result.Panel.ID)
	require.Equal(t, "success", result.Notice.Level)
}

func TestRemoteCommandArguments(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"Custom Command", "MCP Prompt"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			m, ws := remoteUI(t)
			args := []commands.Argument{
				{ID: "TOPIC", Title: "Topic", Required: true, Description: "private"},
				{ID: "STYLE", Title: "Style", Required: kind == "Custom Command"},
			}
			if kind == "Custom Command" {
				m.customCommands = []commands.CustomCommand{{ID: "private", Name: "Review", Content: "private $TOPIC $STYLE", Arguments: args}}
			} else {
				m.mcpPrompts = []commands.MCPPrompt{{ID: "private", ClientID: "private", PromptID: "Review", Title: "private", Description: "private", Arguments: args}}
			}
			r := startControl(t, m)
			r.attach()
			r.key("/")
			menu := r.key("tab").Panel
			require.Empty(t, menu.Options[menu.Selected].UnavailableReason)
			r.apply(panelKey(menu, "enter"))
			p := r.receive("key").Panel
			require.Equal(t, kind+" Arguments", p.Title)
			require.Equal(t, "Topic (required)", p.Fields[0].Label)
			data, err := json.Marshal(p)
			require.NoError(t, err)
			require.NotContains(t, string(data), "private")
			r.apply(panelKey(p, "enter"))
			second := r.receive("key").Panel
			require.Nil(t, r.filter.Filter(m, r.queue(panelKey(p, "enter"))))
			r.apply(panelKey(second, "enter"))
			p = r.receive("key").Panel
			require.Contains(t, p.Text, "required")
			require.True(t, p.Fields[0].Focused)
			r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "测试"}})
			p = r.receive("paste").Panel
			require.Equal(t, "测试", p.Input)
			r.apply(panelKey(p, "enter"))
			second = r.receive("key").Panel
			require.Equal(t, "测试", second.Fields[0].Value)
			if kind == "Custom Command" {
				r.key("a")
				ws.EXPECT().AgentReadyErr().Return(nil)
				r.apply(panelKey(second, "enter"))
				require.Empty(t, r.receive("key").Panel.ID)
				require.Len(t, m.pendingSessionInputs, 1)
				require.Equal(t, "private 测试 a", m.pendingSessionInputs[0].prompt.Prompt)
				return
			}
			require.Equal(t, "Style (optional)", second.Fields[1].Label)
			ws.EXPECT().GetMCPPrompt("private", "Review", map[string]string{"TOPIC": "测试", "STYLE": ""}).Return("Ready", nil)
			cmd := r.apply(panelKey(second, "enter"))
			loading := r.receive("key").Panel
			require.True(t, loading.Loading)
			require.Empty(t, loading.RequestID)
			require.Empty(t, loading.Fields)
			require.Empty(t, loading.Input)
			require.Nil(t, r.filter.Filter(m, r.queue(panelKey(second, "enter"))))
			require.Nil(t, r.filter.Filter(m, r.queue(panelKey(loading, "enter"))))
			ws.EXPECT().AgentReadyErr().Return(nil)
			for _, result := range runCmds(m, cmd) {
				m.Update(result)
			}
			require.False(t, m.dialog.HasDialogs())
			require.Len(t, m.pendingSessionInputs, 1)
			require.Equal(t, "Ready", m.pendingSessionInputs[0].prompt.Prompt)
		})
	}
}

func TestRemoteArgumentSubmission(t *testing.T) {
	pinTTLs(t)
	for _, tc := range []struct{ title, input string }{
		{"Ask Side Question", "为什么?"},
		{"Generate Session Title", "  迁移  "},
		{"Generate Session Title", ""},
	} {
		t.Run(tc.title+"/"+tc.input, func(t *testing.T) {
			m, ws := remoteUI(t)
			m.state, m.session = uiChat, &session.Session{ID: "s1"}
			m.textarea.SetValue("unsent")
			warmCaches(m, false)
			r := startControl(t, m)
			r.attach()
			open := func() *remote.Panel {
				t.Helper()
				r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Ctrl: true, Key: "p"}})
				r.receive("key")
				r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: tc.title}})
				menu := r.receive("paste").Panel
				require.Empty(t, menu.Options[menu.Selected].UnavailableReason)
				r.apply(panelKey(menu, "enter"))
				p := r.receive("key").Panel
				require.Equal(t, dialog.ArgumentsID, p.ID)
				require.Equal(t, tc.title, p.Title)
				require.NotEmpty(t, p.RequestID)
				require.Equal(t, -1, p.Selected)
				return p
			}
			first := panelKey(open(), "enter")
			stale := r.filter.Filter(m, r.queue(first))
			require.NotNil(t, stale)
			r.key("esc")
			p := open()
			require.NotEqual(t, first.Payload.RequestID, p.RequestID)
			for _, forged := range []remote.Controls{
				first.Payload, {Key: "enter"}, {Key: "enter", RequestID: p.RequestID, OptionID: "forged"},
			} {
				require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: forged})))
			}
			_, cmd := m.Update(stale)
			require.Nil(t, cmd)
			require.Equal(t, dialog.ArgumentsID, m.dialog.DialogLast().ID())

			if tc.title == "Ask Side Question" {
				r.apply(panelKey(p, "enter"))
				require.Equal(t, "Question is required", r.receive("key").Panel.Text)
				ws.EXPECT().AgentAskSideQuestion(gomock.Any(), "s1", tc.input, message.PromptContext(""))
			} else {
				ws.EXPECT().AgentRegenerateTitle(gomock.Any(), "s1", strings.TrimSpace(tc.input))
			}
			if tc.input != "" {
				r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: tc.input}})
				edited := r.receive("paste").Panel
				require.Equal(t, tc.input, edited.Input)
				require.Equal(t, p.Text, edited.Text)
				require.Equal(t, p.RequestID, edited.RequestID)
			}
			submit := panelKey(p, "enter")
			runInputBatch(r.apply(submit))
			require.Empty(t, r.receive("key").Panel.ID)
			require.Equal(t, "unsent", m.textarea.Value())
			require.Nil(t, r.filter.Filter(m, r.queue(submit)))
		})
	}
}

func TestRemotePermission(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	p := permission.PermissionRequest{ID: "approve", ToolName: "Edit", ToolCallID: "t", Params: "private"}
	m.dialog.OpenDialog(dialog.NewPermissions(m.com, ws, p))
	r := startControl(t, m)
	first := r.attach()
	require.Equal(t, "approve", first.Panel.RequestID)
	require.NotContains(t, first.Panel.Text, "private")
	permissionKey := func(key, option string) remote.Changes {
		t.Helper()
		r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: key, RequestID: p.ID, OptionID: option}})
		return r.receive("key")
	}
	require.Equal(t, 1, permissionKey("tab", "allow").Panel.Selected)
	require.Equal(t, -1, permissionKey("r", "allow_session").Panel.Selected)
	require.Equal(t, "n", permissionKey("n", "").Panel.Input)
	require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter", RequestID: p.ID, OptionID: "allow_session"}})))
	p.DenyReason = "n"
	ws.EXPECT().PermissionDeny(p).Return(true)
	require.Empty(t, permissionKey("enter", "").Panel.ID)
	ws.EXPECT().PermissionMode().Return(permission.ModeManual)
	ws.EXPECT().PermissionSetMode(permission.ModeManual.Next())
	r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "tab", Shift: true}})
	require.Equal(t, permission.ModeManual.Next().String(), r.receive("key").Screen.PermissionMode)
}

func TestRemoteSandboxWaitsForPairedSubmission(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	r.key("a")
	ws.EXPECT().AgentReadyErr().Return(nil)
	ws.EXPECT().CreateSession(gomock.Any(), "New Session").Return(session.Session{}, context.Canceled)
	create := r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}})
	r.receive("key")
	require.Contains(t, infoText(t, m.openSandboxDialog()()), "pending prompts")
	require.False(t, m.dialog.HasDialogs())
	m.Update(create())
	require.Equal(t, "a", r.receive("result").Editor.Draft)
	require.Empty(t, m.sandboxChangeBlocker())
}

func TestRemoteSandboxIsHostOnly(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	// Even an Enter already accepted in the editor cannot approve a local
	// confirmation that opens before the delivery reaches Update.
	queued := r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}}))
	require.NotNil(t, queued)
	menu := r.command("sandbox")
	require.Equal(t, "Private setup — use the host", menu.Options[menu.Selected].UnavailableReason)
	for _, key := range []string{"enter", "kpenter"} {
		require.Nil(t, r.filter.Filter(m, r.queue(panelKey(menu, key))))
	}
	require.False(t, m.dialog.ContainsDialog(dialog.SandboxID))

	ws.EXPECT().SandboxState().Return(shim.State{
		Generation: 5, Phase: shim.Ready, Switchable: true,
		Defaults: sandbox.Config{ReadWrite: []string{"/secret"}},
	})
	ws.EXPECT().SandboxContainerGrants().Return(sandbox.ContainerGrants{})
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	_, load := m.Update(enter)
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	m.Update(workMsg(t, load))
	require.True(t, m.dialog.ContainsDialog(dialog.SandboxID))
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m.Update(enter)
	buf := uv.NewScreenBuffer(100, 30)
	m.dialog.Draw(&buf, buf.Bounds())
	require.Contains(t, ansi.Strip(buf.Render()), "/secret")
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	_, cmd := m.Update(queued)
	require.Nil(t, cmd)
	require.Equal(t, remote.Changes{Paused: true}, r.attach())
	require.True(t, m.dialog.ContainsDialog(dialog.SandboxID))
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Empty(t, r.receive("snapshot").Panel.ID)
}

func TestRemoteHostPathsStayText(t *testing.T) {
	pinTTLs(t)
	m, _ := remoteUI(t)
	r := startControl(t, m)
	r.attach()
	path := "/host/private.png"
	require.Nil(t, r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: path}}))
	require.Equal(t, path, r.receive("paste").Editor.Draft)
	require.Empty(t, m.attachmentLoads)
	m.textarea.Reset()
	r.key("#")
	m.Update(completions.CompletionItemsLoadedMsg{Generation: 1, Files: []completions.FileCompletionValue{{Path: path}}})
	cmd := r.apply(completionInsert(r.receive("result").Panel))
	require.Nil(t, cmd, "remote file completion must not schedule a host read")
	require.Equal(t, path+" ", r.receive("key").Editor.Draft)
	require.Empty(t, m.attachmentLoads)
}

func TestRemoteUndoConfirmation(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	r := startControl(t, m)
	r.attach()
	unbound := remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}}
	editorEnter := r.filter.Filter(m, r.queue(unbound))
	require.NotNil(t, editorEnter)
	preview := undoPreviewMsg{sessionID: "s1", preview: undo.Preview{CutMessageID: "cut", MessageCount: 2}}
	m.Update(preview)
	panel := r.receive("result").Panel
	require.NotEmpty(t, panel.RequestID)
	cancel := panelKey(panel, "enter")
	require.Equal(t, "no", cancel.Payload.OptionID)
	stale := r.filter.Filter(m, r.queue(cancel))
	require.NotNil(t, stale)
	panel = r.key("left").Panel
	confirm := panelKey(panel, "enter")
	require.Equal(t, "yes", confirm.Payload.OptionID)
	for _, msg := range []tea.Msg{editorEnter, stale} {
		_, cmd := m.Update(msg)
		require.Nil(t, cmd)
		require.True(t, m.dialog.ContainsDialog(dialog.UndoID))
	}
	for _, key := range []string{"enter", "kpenter", "space", " "} {
		require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: key}})))
	}
	require.Nil(t, r.filter.Filter(m, r.queue(cancel)))
	stale = r.filter.Filter(m, r.queue(confirm))
	require.NotNil(t, stale)
	r.key("esc")
	m.Update(preview)
	r.receive("result")
	panel = r.key("left").Panel
	require.NotEqual(t, confirm.Payload.RequestID, panel.RequestID)
	require.Nil(t, r.filter.Filter(m, r.queue(confirm)))
	_, cmd := m.Update(stale)
	require.Nil(t, cmd)
	require.True(t, m.dialog.ContainsDialog(dialog.UndoID))
	ws.EXPECT().AgentIsSessionBusy("s1").Return(false)
	ws.EXPECT().Undo(gomock.Any(), "s1", "cut").Return(undo.Result{}, nil)
	runInputBatch(r.apply(panelKey(panel, "enter")))
	require.Empty(t, r.receive("key").Panel.ID)
}

func TestRemoteQuestionSubmissionPreservesDraft(t *testing.T) {
	t.Parallel()
	for _, closeBy := range []string{"submit", "dismiss", "cancel"} {
		t.Run(closeBy, func(t *testing.T) {
			t.Parallel()
			m, ws := remoteUI(t)
			m.state, m.session = uiChat, &session.Session{ID: "s1"}
			m.textarea.SetValue("unsent draft")
			r := startControl(t, m)
			r.attach()
			unbound := remote.Input{Kind: "key", Payload: remote.Controls{Key: "enter"}}
			editorEnter := r.filter.Filter(m, r.queue(unbound))
			require.NotNil(t, editorEnter)
			m.Update(pubsub.Event[question.Request]{Payload: question.Request{ID: "b1", Questions: []question.Question{{ID: "q", Type: question.TypeFreeText, Text: "Ready?"}}}})
			r.receive("application")
			r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "yes"}})
			panel := r.receive("paste").Panel
			require.Equal(t, "yes", panel.Input)
			m.Update(editorEnter)
			require.NotNil(t, m.activeInline)
			require.Nil(t, r.filter.Filter(m, r.queue(unbound)))
			enter := panelKey(panel, "enter")
			require.NotEmpty(t, enter.Payload.RequestID)
			require.Empty(t, enter.Payload.OptionID)
			late := r.filter.Filter(m, r.queue(enter))
			require.NotNil(t, late)
			switch closeBy {
			case "submit":
				ws.EXPECT().QuestionAnswer("b1", []question.Answer{{QuestionID: "q", FillInText: "yes"}}).Return(true)
				r.apply(enter)
			case "dismiss":
				m.Update(pubsub.Event[question.Notification]{Payload: question.Notification{BatchID: "b1"}})
			case "cancel":
				ws.EXPECT().QuestionCancel("b1").Return(true)
				r.apply(panelKey(panel, "esc"))
			}
			require.Nil(t, m.activeInline)
			require.Nil(t, r.filter.Filter(m, r.queue(enter)))
			_, cmd := m.Update(late)
			require.Nil(t, cmd)
			require.Equal(t, "unsent draft", m.textarea.Value())
			require.NotNil(t, r.filter.Filter(m, r.queue(unbound)))
		})
	}
}

func TestRemoteQuestionPageBinding(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	m.openBatchFormDialog(question.Request{ID: "batch", Questions: []question.Question{
		{ID: "q1", Type: question.TypeYesNo, Text: "Proceed?"},
		{ID: "q2", Type: question.TypeYesNo, Text: "Proceed?"},
	}})
	r := startControl(t, m)
	first := r.attach().Panel
	for _, key := range []string{"enter", "kpenter", "y", "Y", "n", "N"} {
		require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: key}})))
	}
	enter := panelKey(first, "enter")
	late := r.filter.Filter(m, r.queue(enter))
	require.NotNil(t, late)
	r.apply(panelKey(first, "y"))
	second := r.receive("key").Panel
	require.NotEqual(t, first.RequestID, second.RequestID)
	require.Equal(t, first.Options, second.Options)
	m.Update(late)
	require.Nil(t, r.filter.Filter(m, r.queue(enter)))
	require.Nil(t, r.filter.Filter(m, r.queue(panelKey(first, "y"))))
	require.Equal(t, "chat", r.key("tab").Screen.Focus)
	require.Nil(t, r.filter.Filter(m, r.queue(panelKey(second, "enter"))))
	back := r.key("tab")
	require.Equal(t, "question", back.Screen.Focus)
	require.Contains(t, back.Panel.Title, "2/2")
	second = r.key("left").Panel
	enter = panelKey(second, "enter")
	require.Equal(t, "yes", enter.Payload.OptionID)
	late = r.filter.Filter(m, r.queue(enter))
	require.NotNil(t, late)
	r.apply(enter)
	confirm := r.receive("key").Panel
	require.NotEqual(t, second.RequestID, confirm.RequestID)
	require.Equal(t, "yes", confirm.Options[confirm.Selected].ID)
	m.Update(late)
	require.Nil(t, r.filter.Filter(m, r.queue(enter)))
	require.NotNil(t, m.activeInline)
	ws.EXPECT().QuestionAnswer("batch", []question.Answer{{QuestionID: "q1", Yes: new(true)}, {QuestionID: "q2", Yes: new(true)}}).Return(true)
	r.apply(panelKey(confirm, "kpenter"))
	require.Nil(t, m.activeInline)
}

func TestRemoteQuestionCustomAnswer(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.openBatchFormDialog(question.Request{ID: "batch", Questions: []question.Question{{
		ID: "pick", Type: question.TypeMultiChoice, Text: "Pick",
		Choices: []question.Choice{{ID: "a", Label: "Alpha"}, {ID: "b", Label: "Beta"}},
	}}})
	r := startControl(t, m)
	panel := r.attach().Panel
	space := panelKey(panel, "space")
	require.Nil(t, r.filter.Filter(m, r.queue(remote.Input{Kind: "key", Payload: remote.Controls{Key: "space"}})))
	r.apply(space)
	require.True(t, r.receive("key").Panel.Options[0].Selected)
	panel = r.key("up").Panel
	require.Nil(t, r.filter.Filter(m, r.queue(space)))
	require.True(t, panel.Fields[0].Focused)
	require.NotEmpty(t, panel.Options[panel.Selected].ID)
	r.key("y")
	r.key("space")
	panel = r.key("1").Panel
	require.Equal(t, "y 1", panel.Input)
	ws.EXPECT().QuestionAnswer("batch", []question.Answer{{QuestionID: "pick", SelectedIDs: []string{"a"}, FillInText: "y 1"}}).Return(true)
	r.apply(panelKey(panel, "enter"))
	require.Nil(t, m.activeInline)
}

func TestRemoteQuestionAndMouse(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	r := startControl(t, m)
	r.attach()
	m.Update(pubsub.Event[question.Request]{Payload: question.Request{ID: "b1", Questions: []question.Question{{ID: "q", Type: question.TypeFreeText, Text: "Ready?"}}}})
	require.Equal(t, "Ready?", r.receive("application").Panel.Text)
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "yes"}})
	require.Equal(t, "yes", r.receive("paste").Panel.Input)
	m.openDialog(dialog.RemoteID)
	m.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	require.True(t, r.receive("pause").Paused)
	m.Update(tea.PasteMsg{Content: "private"})
	ws.EXPECT().QuestionCancel("b1").Return(true)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Equal(t, "yes", r.receive("snapshot").Panel.Input)
	r.receive("key")
	for _, kind := range []string{"click", "motion", "release", "wheel"} {
		in := remote.Input{Kind: kind, Payload: remote.Controls{X: 1, Y: 3, Button: "left"}}
		if kind == "wheel" {
			in.Payload.Button = "down"
		}
		msg := r.filter.Filter(m, r.queue(in)).(remoteInputMsg)
		if kind == "wheel" {
			require.Equal(t, 1.0, msg.msg.(common.CoalescedWheelMsg).DeltaY)
		}
		m.Update(msg)
		require.Equal(t, 1, r.receive(kind).Input.X)
	}
	outside := r.queue(remote.Input{Kind: "click", Payload: remote.Controls{X: m.width, Button: "left"}})
	require.Nil(t, r.filter.Filter(m, outside))
}
