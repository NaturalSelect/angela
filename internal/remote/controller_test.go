package remote

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/remote/remotetest"
)

func startShare(t *testing.T) (*Controller, *url.URL, []byte, <-chan any) {
	t.Helper()
	messages := make(chan any, 16)
	c := New(func(msg any) { messages <- msg }, nil)
	t.Cleanup(c.Close)
	link, err := c.Start(context.Background(), Connection{Mode: Local})
	require.NoError(t, err)
	u, err := url.Parse(link)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", u.Hostname())
	key, err := base64.RawURLEncoding.DecodeString(u.Fragment)
	require.NoError(t, err)
	require.Len(t, key, 32)
	u.Fragment = ""
	return c, u, key, messages
}

func next[T any](t *testing.T, ch <-chan any) T {
	t.Helper()
	select {
	case msg := <-ch:
		require.IsType(t, *new(T), msg)
		return msg.(T)
	case <-time.After(ioTimeout):
		t.Fatal("timed out waiting for TUI message")
	}
	return *new(T)
}

func dial(t *testing.T, ctx context.Context, addr string) *websocket.Conn {
	t.Helper()
	conn, err := remotetest.Dial(ctx, addr, nil)
	require.NoError(t, err)
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func TestBrowserLink(t *testing.T) {
	for _, link := range []string{"ws://127.0.0.1:4567/ws#local-only", "wss://share.invalid:443/ws#proxy-only"} {
		u, err := url.Parse(BrowserLink(link))
		require.NoError(t, err)
		require.Equal(t, "connect="+link, u.Fragment)
		u.Fragment = ""
		require.Equal(t, "https://naturalselect.github.io/angela/", u.String())
	}

	t.Cleanup(func() { webOrigin = pagesOrigin })
	webOrigin = "http://127.0.0.1:5173"
	require.True(t, strings.HasPrefix(BrowserLink("ws://127.0.0.1:4567/ws#local-only"), webOrigin+"/#connect="))
}

func TestShareLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, u, key, messages := startShare(t)
	addr := u.String()
	first, err := remotetest.Handshake(ctx, dial(t, ctx, addr), key)
	require.NoError(t, err)
	a := next[Attach](t, messages)
	require.True(t, a.First)
	require.False(t, c.Accepts(Delivery{Generation: a.Generation, Epoch: 1}))
	publish := func(seq uint64, kind string, paused bool) {
		e := Event{Seq: seq, Kind: kind, Payload: Changes{Paused: paused}}
		require.True(t, c.Publish(a.Generation, e))
		var got Event
		require.NoError(t, json.Unmarshal(first.Receive(t, ctx), &got))
		require.Equal(t, e, got)
	}
	publish(9, "snapshot", false)
	publish(10, "key", false)
	send := func(client *remotetest.Client) Delivery {
		wire, err := client.Send.Encrypt(nil, nil, []byte(`{"kind":"paste","payload":{"text":"draft"}}`))
		require.NoError(t, err)
		require.NoError(t, client.Write(ctx, websocket.MessageBinary, wire))
		d := next[Delivery](t, messages)
		require.Equal(t, "draft", d.Input.Payload.Text)
		require.True(t, c.Accepts(d))
		return d
	}
	old := send(first)
	publish(11, "pause", true)
	require.False(t, c.Accepts(old))
	publish(12, "snapshot", false)
	require.False(t, c.Accepts(old))
	old = send(first)
	bad := append([]byte(nil), key...)
	bad[0] ^= 1
	_, err = remotetest.Handshake(ctx, dial(t, ctx, addr), bad)
	require.Error(t, err)
	require.True(t, c.Accepts(old))
	replayed := dial(t, ctx, addr)
	require.NoError(t, replayed.Write(ctx, websocket.MessageBinary, first.First))
	_, _, err = replayed.Read(ctx)
	require.NoError(t, err)
	require.NoError(t, replayed.Write(ctx, websocket.MessageBinary, first.Last))
	_, _, err = replayed.Read(ctx)
	require.Error(t, err)
	require.True(t, c.Accepts(old))
	second, err := remotetest.Handshake(ctx, dial(t, ctx, addr), key)
	require.NoError(t, err)
	b := next[Attach](t, messages)
	require.False(t, b.First)
	require.NotEqual(t, a.Generation, b.Generation)
	require.False(t, c.Accepts(old))
	require.False(t, c.Publish(a.Generation, Event{}))
	_, _, err = first.Read(ctx)
	require.Error(t, err)
	require.True(t, c.Publish(b.Generation, Event{Kind: "snapshot"}))
	second.Receive(t, ctx)
	current := send(second)
	pending := dial(t, ctx, addr)
	c.Stop()
	require.False(t, c.Accepts(current))
	for _, conn := range []*websocket.Conn{second.Conn, pending} {
		_, _, err := conn.Read(ctx)
		require.Error(t, err)
		require.NoError(t, ctx.Err())
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp4", u.Host)
	require.NoError(t, err)
	listener.Close()
	link, err := c.Start(context.Background(), Connection{Mode: Local})
	require.NoError(t, err)
	newAddr, newToken, _ := strings.Cut(link, "#")
	require.False(t, newToken == base64.RawURLEncoding.EncodeToString(key))
	_, err = remotetest.Handshake(ctx, dial(t, ctx, newAddr), key)
	require.Error(t, err)
	c.Close()
	_, err = c.Start(context.Background(), Connection{Mode: Local})
	require.Error(t, err)
}

func TestCancelShareReleasesListener(t *testing.T) {
	t.Parallel()
	c := New(nil, nil)
	t.Cleanup(c.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	link, err := c.Start(ctx, Connection{Mode: Local})
	require.NoError(t, err)
	u, err := url.Parse(link)
	require.NoError(t, err)
	cancel()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.sharing == nil
	}, time.Second, time.Millisecond)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp4", u.Host)
	require.NoError(t, err)
	require.NoError(t, ln.Close())
	_, err = c.Start(ctx, Connection{Mode: Local})
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Start(t.Context(), Connection{Mode: Local})
	require.NoError(t, err)
}

func TestStopWaitsForCancelledEndpointRelease(t *testing.T) {
	t.Parallel()
	c := New(nil, nil)
	t.Cleanup(c.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := c.Start(ctx, Connection{Mode: Local})
	require.NoError(t, err)

	releasing, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	release := c.sharing.endpoint.release
	c.sharing.endpoint.release = func() {
		close(releasing)
		<-resume
		release()
	}
	cancel()
	select {
	case <-releasing:
	case <-time.After(ioTimeout):
		t.Fatal("cancellation did not release the endpoint")
	}
	_, err = c.Start(t.Context(), Connection{Mode: Local})
	require.ErrorContains(t, err, "not available")

	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while the endpoint was still being released")
	case <-time.After(25 * time.Millisecond):
	}
	unblock()
	select {
	case <-stopped:
	case <-time.After(ioTimeout):
		t.Fatal("Stop did not finish after endpoint release")
	}
	_, err = c.Start(t.Context(), Connection{Mode: Local})
	require.NoError(t, err)
}

func TestConnectionModes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "android" || runtime.GOOS == "netbsd" {
		require.Equal(t, []ConnectionMode{Local, ProxyMode}, Modes())
		_, err := openFunnel(t.Context(), "", "", nil)
		require.ErrorContains(t, err, "not supported on this platform")
		return
	}
	require.Equal(t, []ConnectionMode{Local, Funnel, ProxyMode}, Modes())
}

func TestProxyPublicHost(t *testing.T) {
	t.Parallel()
	require.Error(t, (Proxy{Host: "remote.invalid"}).Validate())
	for raw, want := range map[string]string{
		"Remote.INVALID:443":     "remote.invalid",
		"Remote.INVALID:08443":   "remote.invalid:8443",
		"bücher.invalid":         "xn--bcher-kva.invalid",
		"192.0.2.1:443":          "192.0.2.1",
		"[2001:DB8:0:0:0:0:0:1]": "[2001:db8::1]",
		"[2001:db8::1]:443":      "[2001:db8::1]",
		"[2001:db8::1]:8443":     "[2001:db8::1]:8443",
	} {
		proxy := Proxy{Host: raw, Port: 8080}
		require.NoError(t, proxy.Validate(), raw)
		got, err := proxy.publicHost()
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
}

func TestProxyNumericHosts(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"127.1", "127.0.1:8443", "2130706433", "0177.0.0.1", "127.0.0.01", "127.0.0.1.",
		"0x7f000001", "0X7F.1", "256.0.0.1", "remote.123", "remote.09.", "remote.0x",
		"remote.0XfF:443", "remote.0x123456789abcdef0123", "remote.１２３", "127。1", "１２７.0.0.1",
	} {
		require.Error(t, (Proxy{Host: raw, Port: 8080}).Validate(), raw)
	}
	for raw, want := range map[string]string{
		"127.0.0.1:443":   "127.0.0.1",
		"127.0.0.1:08443": "127.0.0.1:8443",
		"123.example":     "123.example",
		"remote.0xg":      "remote.0xg",
		"bücher.example1": "xn--bcher-kva.example1",
	} {
		got, err := (Proxy{Host: raw, Port: 8080}).publicHost()
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
}

func TestTrustedProxy(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), ioTimeout)
	defer cancel()
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	local := listener.Addr().(*net.TCPAddr)
	listener.Close()
	c := New(func(any) {}, nil)
	defer c.Close()
	const host = "remote.invalid"
	for _, bad := range []string{
		"", "user@host", "host/path", "host?param", "host#fragment", "wss://host", `host\path`,
		"host:", ":443", "host:0", "host:65536", "host:443:8443", "host::443", "host:abc:443",
		"host..invalid", "host%2einvalid", "host\u202e.invalid", "host\u2066.invalid", "host\u200f.invalid",
		"2001:db8::1", "[host]", "[127.0.0.1]", "[::1", "[::1]:443:8443", "[fe80::1%25eth0]",
	} {
		proxy := Proxy{Host: bad, Port: uint16(local.Port)}
		require.Error(t, proxy.Validate(), "host %q", bad)
		_, err := c.Start(ctx, Connection{Mode: ProxyMode, Proxy: proxy})
		require.Error(t, err, "host %q", bad)
	}
	proxy := Proxy{Host: "Remote.INVALID:443", Port: uint16(local.Port)}
	link, err := c.Start(ctx, Connection{Mode: ProxyMode, Proxy: proxy})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(link, "wss://"+host+"/ws#"))
	addr := "ws://" + local.String() + "/ws"
	for _, opts := range []*websocket.DialOptions{
		{HTTPHeader: http.Header{"X-Forwarded-Host": {host}}},
		{Host: host + ".other:443", HTTPHeader: http.Header{"Origin": {webOrigin}}},
		{Host: host + ":8443", HTTPHeader: http.Header{"Origin": {"https://" + host}}},
		{Host: host + ":443:443"},
		{Host: host, HTTPHeader: http.Header{"Origin": {"https://other.invalid:443"}}},
		{Host: host, HTTPHeader: http.Header{"Origin": {"https://" + host + ":8443"}}},
		{Host: host, HTTPHeader: http.Header{"Origin": {"https://" + host + ":443/"}}},
		{Host: host, HTTPHeader: http.Header{"Origin": {"http://" + host}}},
		{Host: host, HTTPHeader: http.Header{"Origin": {"https://" + host, "https://other.invalid"}}},
	} {
		_, err := remotetest.Dial(ctx, addr, opts)
		require.Error(t, err)
	}
	for _, opts := range []*websocket.DialOptions{
		{Host: host, HTTPHeader: http.Header{"Origin": {"https://" + host}}},
		{Host: proxy.Host, HTTPHeader: http.Header{"Origin": {"https://" + host}}},
		{Host: host, HTTPHeader: http.Header{"Origin": {"https://" + proxy.Host}}},
	} {
		conn, err := remotetest.Dial(ctx, addr, opts)
		require.NoError(t, err)
		conn.CloseNow()
	}
}

func TestBrowserOrigin(t *testing.T) {
	t.Parallel()
	_, u, key, messages := startShare(t)
	ctx, cancel := context.WithTimeout(t.Context(), ioTimeout)
	defer cancel()
	for _, origin := range []string{"http://naturalselect.github.io", "https://other.github.io", webOrigin + ".invalid", webOrigin + "/angela", "null"} {
		_, err := remotetest.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		require.Error(t, err)
	}
	conn, err := remotetest.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {webOrigin}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	require.Empty(t, messages)
	_, err = remotetest.Handshake(ctx, conn, key)
	require.NoError(t, err)
	require.True(t, next[Attach](t, messages).First)
}

func TestUpgradeOnly(t *testing.T) {
	t.Parallel()
	_, u, _, messages := startShare(t)
	ctx, cancel := context.WithTimeout(t.Context(), ioTimeout)
	defer cancel()
	for _, path := range []string{"/", "/ws", "/state", "/health", "/pair"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+u.Host+path, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		require.Empty(t, body)
	}
	for _, path := range []string{"/", "/ws?key=bad", "/%77s"} {
		_, err := remotetest.Dial(ctx, "ws://"+u.Host+path, nil)
		require.Error(t, err)
	}
	for _, opts := range []*websocket.DialOptions{{Host: "other.invalid"}, {HTTPHeader: http.Header{"Origin": {"https://" + u.Host}}}} {
		_, err := remotetest.Dial(ctx, u.String(), opts)
		require.Error(t, err)
	}
	conn := dial(t, ctx, u.String())
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("not a handshake")))
	_, _, err := conn.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	require.Empty(t, messages)
}

func TestSlowPeerRevoked(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{"bytes", "count"} {
		ctx, cancel := context.WithCancel(t.Context())
		p := &peer{generation: 1, cancel: cancel, queue: make(chan Event, queueLimit)}
		c := New(nil, nil)
		c.active.Store(p)
		e := Event{Kind: "snapshot"}
		if limit == "bytes" {
			e.Payload.Editor = &Editor{Draft: strings.Repeat("x", 1<<20)}
		}
		for c.Publish(1, e) {
		}
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.False(t, c.Connected(1))
		if limit == "bytes" {
			require.Less(t, len(p.queue), queueLimit)
		} else {
			require.Len(t, p.queue, queueLimit)
		}
		cancel()
	}
}

func TestHistoryInput(t *testing.T) {
	t.Parallel()
	in, err := decodeInput([]byte(`{"kind":"history","payload":{"history_cursor":"a-0_Z"}}`))
	require.NoError(t, err)
	require.Equal(t, Input{Kind: "history", Payload: Controls{HistoryCursor: "a-0_Z"}}, in)
	for _, raw := range []string{
		`{"kind":"history"}`, `{"kind":"history","payload":{}}`,
		`{"kind":"history","payload":{"history_cursor":""}}`,
		`{"kind":"history","payload":{"history_cursor":"a\u0000b"}}`,
		`{"kind":"history","payload":{"history_cursor":"` + strings.Repeat("x", 129) + `"}}`,
		`{"kind":"history","payload":{"history_cursor":"a","key":"enter"}}`,
		`{"kind":"history","payload":{"history_cursor":"a","x":0}}`,
		`{"kind":"history","payload":{"history_cursor":"a","ctrl":false}}`,
		`{"kind":"history","payload":{"history_cursor":"a","text":"draft"}}`,
		`{"kind":"history","payload":{"history_cursor":"a","png":null}}`,
		`{"kind":"history","payload":{"history_cursor":"a","request_id":"p"}}`,
		`{"kind":"history","payload":{"history_cursor":"a","option_id":"o"}}`,
		`{"kind":"key","payload":{"key":"x","history_cursor":"a"}}`,
		`{"kind":"paste","payload":{"text":"x","history_cursor":""}}`,
		`{"kind":"motion","payload":{"history_cursor":null}}`,
	} {
		_, err := decodeInput([]byte(raw))
		require.Errorf(t, err, "unexpectedly accepted %s", raw)
	}
}

func TestHistoryWireAndQueueWeight(t *testing.T) {
	t.Parallel()
	index := 0
	opt := Option{Label: "value", Control: "field", FieldIndex: &index}
	data, err := json.Marshal(opt)
	require.NoError(t, err)
	require.JSONEq(t, `{"label":"value","control":"field","field_index":0}`, string(data))
	e := Event{Kind: "result", Payload: Changes{History: &History{Mode: "error", Cursor: "c"}}}
	data, err = json.Marshal(e.Payload)
	require.NoError(t, err)
	require.JSONEq(t, `{"history":{"mode":"error","cursor":"c","ids":null}}`, string(data))
	base := e.weight()
	field := strings.Repeat("x", 1024)
	e.Payload.Screen = &Screen{HistoryCursor: field}
	e.Payload.Input = &Controls{HistoryCursor: field, RequestID: field, OptionID: field}
	e.Payload.Panel = &Panel{Options: []Option{{Control: field}}}
	e.Payload.History = &History{Mode: "older", Cursor: field, NextCursor: field, IDs: []string{field}, Items: []ChatItem{{ID: field, Role: field, Text: field, Tool: field, Status: field, Attachments: []string{field}}}}
	require.GreaterOrEqual(t, e.weight()-base, 14*len(field))
	before := e.weight()
	e.Payload.Panel.Options[0].FieldIndex = &index
	require.Greater(t, e.weight(), before)
	before = e.weight()
	e.Payload.Activity = &field
	item := &e.Payload.History.Items[0]
	item.Thinking, item.Target = field, field
	require.GreaterOrEqual(t, e.weight()-before, 3*len(field))
	before = e.weight()
	item.ThinkingSeconds = 5
	require.Greater(t, e.weight(), before)
}

func TestModelWireAndQueueWeight(t *testing.T) {
	t.Parallel()
	e := Event{Payload: Changes{Screen: &Screen{}, Panel: &Panel{Options: []Option{{}}}}}
	base := e.weight()
	data, err := json.Marshal(e)
	require.NoError(t, err)
	for _, field := range []string{"agent_name", "model_name", "model_provider", "model_variant", "model_locked", "model_notice", "unavailable_reason"} {
		require.NotContains(t, string(data), field)
	}
	field := strings.Repeat("x", 256)
	e.Payload.Screen = &Screen{AgentName: field, ModelName: field, ModelProvider: field, ModelVariant: field, ModelLocked: true, ModelNotice: field}
	e.Payload.Panel.Options[0].UnavailableReason = field
	require.Equal(t, 6*len(field), e.weight()-base)
	data, err = json.Marshal(e)
	require.NoError(t, err)
	var got Event
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, e, got)
}

func TestRemoteStatusWireAndQueueWeight(t *testing.T) {
	t.Parallel()
	e := Event{Kind: "result"}
	data, err := json.Marshal(e.Payload)
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(data))
	e.Payload = Changes{SessionTitle: new(""), Turn: &TurnStatus{}, Details: &SessionDetails{}, Notice: &Notice{}}
	data, err = json.Marshal(e.Payload)
	require.NoError(t, err)
	require.JSONEq(t, `{"session_title":"","turn":{},"details":{"open":false},"notice":{}}`, string(data))
	base := e.weight()
	label := strings.Repeat("会", 100)
	e.Payload.SessionTitle = &label
	e.Payload.Turn = &TurnStatus{Usage: label, Cost: label, Elapsed: label, Escape: label, Queued: 5, TodosDone: 1, TodosTotal: 2}
	e.Payload.Notice = &Notice{Text: label, Level: label, Pending: true}
	d := e.Payload.Details
	d.Open, d.Project, d.Version = true, label, label
	require.Equal(t, 9*len(label), e.weight()-base)
	for range 2 {
		before := e.weight()
		d.Todos = append(d.Todos, Todo{Text: label, Status: label})
		d.Files = append(d.Files, ChangedFile{Path: label})
		d.LSP = append(d.LSP, LanguageServer{Name: label, State: label})
		d.MCP = append(d.MCP, MCPServer{Name: label, State: label})
		d.Skills = append(d.Skills, Skill{Name: label, State: label})
		require.Greater(t, e.weight()-before, 9*len(label))
	}
	data, err = json.Marshal(e)
	require.NoError(t, err)
	var got Event
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, e, got)
}

func TestActivityAndThinkingWire(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Changes{Activity: new("")})
	require.NoError(t, err)
	require.JSONEq(t, `{"activity":""}`, string(data))
	items := []ChatItem{
		{ID: "a", Role: "assistant", Thinking: "checking"},
		{ID: "b", Role: "assistant", Thinking: "done", ThinkingSeconds: 3},
		{ID: "c", Role: "tool", Tool: "Read", Target: "main.go"},
	}
	data, err = json.Marshal(items)
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"id":"a","version":0,"role":"assistant","thinking":"checking"},
		{"id":"b","version":0,"role":"assistant","thinking":"done","thinking_seconds":3},
		{"id":"c","version":0,"role":"tool","tool":"Read","target":"main.go"}
	]`, string(data))
}

func TestHistoryEntryWeight(t *testing.T) {
	t.Parallel()
	item := ChatItem{ID: "msg-1", Role: "user", Text: "hello", Attachments: []string{"photo.png"}}
	history := &History{Mode: "tail", Cursor: "cursor"}
	event := Event{Kind: "result", Payload: Changes{History: history}}
	base := event.weight()
	history.IDs = []string{item.ID}
	delta := event.weight()
	require.Equal(t, stringsWeight(history.IDs), delta-base)
	history.Items = []ChatItem{item}
	require.Equal(t, item.Weight(), event.weight()-delta)
	require.Equal(t, item.HistoryEntryWeight(), event.weight()-base)
}

func TestInputWhitelist(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"kind":"resize"}`, `{"kind":"quit"}`, `{"kind":"snapshot"}`, `{"kind":"key"}`, `{"kind":"env"}`, `{"kind":"focus"}`,
		`{"kind":"key","payload":{"key":"enter","option_id":"deny"}}`,
		`{"kind":"paste","payload":{"text":"x","request_id":"test"}}`,
		`{"kind":"key","payload":{"key":"quit"}}`, `{"kind":"key","payload":{"key":"f64"}}`, `{"kind":"key_release","payload":{"key":"f01"}}`,
		`{"kind":"key","payload":{"key":"extended"}}`, `{"kind":"key","payload":{"key":"extended","text":"\u001b[A"}}`,
		`{"kind":"key","payload":{"key":"a","text":"x","no_text":true}}`, `{"kind":"key","payload":{"key":"x","base_code":-1}}`,
		`{"kind":"key","payload":{"key":"a","shifted_code":1114112}}`, `{"kind":"key","payload":{"key":"enter","text":"x"}}`,
		`{"kind":"key","payload":{"key":"a","button":"left"}}`, `{"kind":"key","payload":{"key":"v","ctrl":true,"png":"YQ=="}}`,
		`{"kind":"key","payload":{"key":"extended","text":"` + strings.Repeat("x", 1025) + `"}}`,
		`{"kind":"click","payload":{"button":"button12"}}`, `{"kind":"wheel","payload":{"button":"up","repeat":true}}`,
		`{"kind":"paste","payload":{"text":""}}`, `{"kind":"paste","payload":{"text":"\u0000"}}`, `{"kind":"paste","payload":{"png":"YQ=="}}`,
		`{"kind":"paste","payload":{"text":"x","super":true}}`, `{"kind":"paste","payload":{"text":"x","png":"YQ=="}}`,
		`{"kind":"click","payload":{"x":-1,"button":"left"}}`, `{"kind":"motion","payload":{"y":100000}}`,
		`{"kind":"paste","payload":{"text":"abc","msg":true}}`, `{"kind":"key","payload":{"key":"a"}}{}`,
		`{"kind":"paste","payload":{"text":"` + strings.Repeat("x", maxPasteBytes+1) + `"}}`,
	} {
		_, err := decodeInput([]byte(raw))
		require.Errorf(t, err, "unexpectedly accepted %.120s", raw)
	}
}
