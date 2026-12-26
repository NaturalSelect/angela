package message

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// slowUpdateQuerier wraps a [db.Querier] and forces UpdateMessage to
// hang on a release channel. Used to simulate an in-flight SQL write.
type slowUpdateQuerier struct {
	db.Querier
	release   chan struct{}
	started   chan struct{}
	startOnce sync.Once
}

func (s *slowUpdateQuerier) UpdateMessage(ctx context.Context, arg db.UpdateMessageParams) (sql.NullString, error) {
	s.startOnce.Do(func() { close(s.started) })
	select {
	case <-s.release:
	case <-ctx.Done():
		return sql.NullString{}, ctx.Err()
	}
	return s.Querier.UpdateMessage(ctx, arg)
}

// newTestService spins up a fresh in-memory message.Service backed by a
// temporary on-disk SQLite database. Returns the service plus a session
// ID to attach messages to.
func newTestService(t *testing.T, opts ...ServiceOption) (Service, string) {
	t.Helper()
	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	q := db.New(conn)
	sess := newTestSession(t, q)

	svc := NewService(q, opts...)
	return svc, sess.ID
}

// newTestSession inserts a bare session row and returns it. Messages
// are foreign-keyed to a session, but nothing here needs the session
// service, and importing it would pull in config — which imports shell,
// which imports this package's tests back.
func newTestSession(t *testing.T, q *db.Queries) db.Session {
	t.Helper()
	sess, err := q.CreateSession(t.Context(), db.CreateSessionParams{
		ID:    uuid.New().String(),
		Title: "test",
	})
	require.NoError(t, err)
	return sess
}

// eventCollector consumes broker events into a slice in a goroutine
// and exposes thread-safe Snapshot / Reset helpers for assertions.
type eventCollector struct {
	mu     sync.Mutex
	events []pubsub.Event[Message]
}

func collect(ctx context.Context, sub <-chan pubsub.Event[Message]) *eventCollector {
	c := &eventCollector{}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sub:
				if !ok {
					return
				}
				c.mu.Lock()
				c.events = append(c.events, ev)
				c.mu.Unlock()
			}
		}
	}()
	return c
}

func (c *eventCollector) snapshot() []pubsub.Event[Message] {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]pubsub.Event[Message], len(c.events))
	copy(out, c.events)
	return out
}

func (c *eventCollector) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = nil
}

// A turn's assistant reply and its tool results land in the same
// strftime('%s') second, and a forked history lands there wholesale. Ordering
// by that clock leaves them in no defined order — and a clock that steps
// backwards would reverse them outright.
func TestListOrdersByInsertionNotByTheClock(t *testing.T) {
	t.Parallel()

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	q := db.New(conn)
	sess := newTestSession(t, q)
	svc := NewService(q)

	const count = 10
	want := make([]string, count)
	for i := range want {
		want[i] = fmt.Sprintf("msg-%02d", i)
		_, err := svc.Create(t.Context(), sess.ID, CreateMessageParams{
			Role:  User,
			Parts: []ContentPart{TextContent{Text: want[i]}},
		})
		require.NoError(t, err)
	}

	// Hand the rows a clock running backwards: created_at now descends as the
	// conversation advances.
	_, err = conn.ExecContext(t.Context(),
		`UPDATE messages SET created_at = 1000000 - rowid WHERE session_id = ?`, sess.ID)
	require.NoError(t, err)

	listed, err := svc.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, listed, count)

	got := make([]string, len(listed))
	for i, m := range listed {
		got[i] = m.Content().Text
	}
	require.Equal(t, want, got)
}

func TestCreate_PersistsAgentAttribution(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t)

	created, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
		Role:     Assistant,
		Parts:    []ContentPart{TextContent{Text: "hi"}},
		Model:    "some-model",
		Provider: "some-provider",
		Agent:    "coder",
	})
	require.NoError(t, err)
	require.Equal(t, "coder", created.Agent)

	listed, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "coder", listed[0].Agent)

	fetched, err := svc.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, "coder", fetched.Agent)
}

func TestCreate_EmptyAgentStaysEmpty(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t)

	created, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
		Role:  User,
		Parts: []ContentPart{TextContent{Text: "hi"}},
	})
	require.NoError(t, err)

	fetched, err := svc.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Empty(t, fetched.Agent)
}

func TestListRunTextProjectsOnlyRequestedInterval(t *testing.T) {
	t.Parallel()
	store, sessionID := newTestService(t)
	ctx := t.Context()
	add := func(role MessageRole, parts ...ContentPart) Message {
		msg, err := store.Create(ctx, sessionID, CreateMessageParams{Role: role, Parts: parts})
		require.NoError(t, err)
		return msg
	}
	cursor := add(Tool, ToolResult{Content: "previous"})
	prompt := add(User, TextContent{Text: "prompt", Generated: true}, BinaryContent{Data: []byte("payload")})
	add(Tool, ToolResult{Content: "output"})
	reply := add(Assistant, TextContent{Text: "reply"}, ToolCall{ID: "call"})
	require.NoError(t, store.SetTranslation(ctx, reply.ID, "回答"))
	future := add(Assistant, TextContent{Text: "later"})
	rows, err := store.ListRunText(ctx, sessionID, cursor.ID, reply.ID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, prompt.ID, rows[0].ID)
	require.Equal(t, []ContentPart{prompt.Content()}, rows[0].Parts)
	require.Equal(t, []ContentPart{reply.Content()}, rows[1].Parts)
	require.Equal(t, "回答", rows[1].Translation)
	rows, err = store.ListRunText(ctx, sessionID, reply.ID, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, future.ID, rows[0].ID)
	rows, err = store.ListRunText(ctx, sessionID, reply.ID, cursor.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = store.ListRunText(ctx, sessionID, "deleted", reply.ID)
	require.ErrorIs(t, err, ErrCursorNotFound)
}

func TestTranslationRoundTripAndFork(t *testing.T) {
	t.Parallel()

	svc, src, dst := forkFixture(t)
	ctx := t.Context()
	prompt, err := svc.Create(ctx, src, CreateMessageParams{
		Role: User, Parts: []ContentPart{TextContent{Text: "Hello"}}, Translation: "你好",
	})
	require.NoError(t, err)
	require.Equal(t, "你好", prompt.TypedText())
	reply, err := svc.CreateUnpublished(ctx, src, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	require.Empty(t, reply.Translation)
	reply.AppendContent("Welcome")
	reply.Translation = "欢迎"
	reply.AddFinish(FinishReasonEndTurn, "", "")
	require.NoError(t, svc.Update(ctx, reply))
	stored, err := svc.Get(ctx, reply.ID)
	require.NoError(t, err)
	require.Equal(t, reply.Translation, stored.Translation)

	cut, err := svc.Create(ctx, src, CreateMessageParams{Role: User})
	require.NoError(t, err)
	_, err = svc.ForkSession(ctx, src, dst, "", cut.ID)
	require.NoError(t, err)
	forked, err := svc.List(ctx, dst)
	require.NoError(t, err)
	require.Len(t, forked, 2)
	require.Equal(t, []string{"Hello", "Welcome"}, texts(forked))
	require.Equal(t, prompt.Translation, forked[0].Translation)
	require.Equal(t, reply.Translation, forked[1].Translation)
}

func requireReleasedMessage(t *testing.T, svc Service, id string) {
	t.Helper()
	s := svc.(*service)
	s.mu.Lock()
	_, retained := s.pending[id]
	s.mu.Unlock()
	require.False(t, retained, "finished message %s still pending", id)
}

func TestSetTranslationReleasesFinishedForkCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	svc, src, dst := forkFixture(t)
	reply, err := svc.Create(ctx, src, CreateMessageParams{
		Role: Assistant,
		Parts: []ContentPart{
			TextContent{Text: "Checking"},
			ToolCall{ID: "call", Name: "read", Finished: true},
			Finish{Reason: FinishReasonToolUse},
		},
	})
	require.NoError(t, err)
	cut, err := svc.Create(ctx, src, CreateMessageParams{Role: User})
	require.NoError(t, err)
	copies, err := svc.ForkSession(ctx, src, dst, "", cut.ID)
	require.NoError(t, err)
	id := copies[reply.ID]
	require.NoError(t, svc.SetTranslation(ctx, id, "检查中"))
	stored, err := svc.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, reply.Parts, stored.Parts)
	require.Equal(t, "检查中", stored.Translation)
	requireReleasedMessage(t, svc, id)
}

func TestSetTranslationSurvivesLateStreamAndToolUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	svc, id := newTestService(t, WithDebounce(time.Hour))
	stream, err := svc.Create(ctx, id, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	stream.AppendContent("Checking")
	finished := stream.Clone()
	finished.AddToolCall(ToolCall{ID: "call", Name: "read", Finished: true})
	finished.AddFinish(FinishReasonToolUse, "", "")
	require.NoError(t, svc.Update(ctx, finished))
	require.NoError(t, svc.SetTranslation(ctx, finished.ID, "旧译文"))
	stale, err := svc.Get(ctx, finished.ID)
	require.NoError(t, err)
	sub := svc.Subscribe(ctx)
	require.NoError(t, svc.SetTranslation(ctx, finished.ID, "检查中"))
	require.NoError(t, svc.Update(ctx, stream))
	require.NoError(t, svc.Flush(ctx, stream.ID))
	stale.AddToolResult(ToolResult{ToolCallID: "call", Content: "done"})
	require.NoError(t, svc.Update(ctx, stale))
	stored, err := svc.Get(ctx, finished.ID)
	require.NoError(t, err)
	require.Equal(t, stale.Parts, stored.Parts)
	require.Equal(t, "检查中", stored.Translation)
	types := []pubsub.EventType{TranslationEvent, pubsub.UpdatedEvent, pubsub.UpdatedEvent}
	for i, want := range []Message{finished, stream, stale} {
		select {
		case ev := <-sub:
			require.Equal(t, types[i], ev.Type)
			require.Equal(t, want.Parts, ev.Payload.Parts)
			require.Equal(t, "检查中", ev.Payload.Translation)
		case <-time.After(time.Second):
			t.Fatalf("missing update %d", i)
		}
	}
	requireReleasedMessage(t, svc, finished.ID)
}

func TestSetTranslationDrainsPendingContentAndPublishes(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	svc, sessionID := newTestService(t, WithDebounce(time.Hour))
	msg, err := svc.Create(ctx, sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("Hello")
	require.NoError(t, svc.Update(ctx, msg))
	sub := svc.Subscribe(ctx)
	require.NoError(t, svc.SetTranslation(ctx, msg.ID, "你好"))
	stored, err := svc.Get(ctx, msg.ID)
	require.NoError(t, err)
	require.Equal(t, msg.Parts, stored.Parts)
	require.Equal(t, "你好", stored.Translation)

	// The stream still holds its own copy without the translation.
	msg.AddFinish(FinishReasonEndTurn, "", "")
	require.NoError(t, svc.Update(ctx, msg))
	stored, err = svc.Get(ctx, msg.ID)
	require.NoError(t, err)
	require.Equal(t, msg.Parts, stored.Parts)
	require.Equal(t, "你好", stored.Translation)
	types := []pubsub.EventType{pubsub.UpdatedEvent, TranslationEvent, pubsub.UpdatedEvent}
	for i, want := range []string{"", "你好", "你好"} {
		select {
		case event := <-sub:
			require.Equal(t, types[i], event.Type)
			require.Equal(t, msg.ID, event.Payload.ID)
			require.Equal(t, "Hello", event.Payload.Content().Text)
			require.Equal(t, want, event.Payload.Translation)
			require.Equal(t, i == 2, event.Payload.IsFinished())
		case <-time.After(time.Second):
			t.Fatalf("missing update %d", i)
		}
	}

	require.NoError(t, svc.SetTranslation(ctx, msg.ID, ""))
	cleared, err := svc.Get(ctx, msg.ID)
	require.NoError(t, err)
	require.Empty(t, cleared.Translation)
	require.Equal(t, stored.Parts, cleared.Parts)
	require.ErrorIs(t, svc.SetTranslation(ctx, "missing", "你好"), sql.ErrNoRows)
}

func TestTranslatedPromptReleasesAttachments(t *testing.T) {
	t.Parallel()
	svc, id := newTestService(t)
	s := svc.(*service)
	attachment := BinaryContent{MIMEType: "image/png", Data: make([]byte, 1<<20)}
	prompt, err := s.Create(t.Context(), id, CreateMessageParams{
		Role: User, Parts: []ContentPart{TextContent{Text: "Bonjour"}, attachment},
	})
	require.NoError(t, err)
	prompt.SetContent("Hello")
	prompt.Translation = "Bonjour"
	require.NoError(t, s.Update(t.Context(), prompt))
	stored, err := s.Get(t.Context(), prompt.ID)
	require.NoError(t, err)
	require.Equal(t, prompt.Parts, stored.Parts)
	require.Equal(t, prompt.Translation, stored.Translation)
	requireReleasedMessage(t, s, prompt.ID)
}

func TestFailedTranslationDoesNotLeakIntoRetriedPrompt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	q := &erroringQuerier{updateMessageErr: errQuerierBoom}
	svc, sessionID := newTestService(t, func(s *service) {
		q.Querier = s.q
		s.q = q
	})
	original, err := svc.Create(ctx, sessionID, CreateMessageParams{
		Role: User, Parts: []ContentPart{TextContent{Text: "你好"}},
	})
	require.NoError(t, err)
	translated := original.Clone()
	translated.SetContent("Hello")
	translated.Translation = original.Content().Text
	require.ErrorIs(t, svc.Update(ctx, translated), errQuerierBoom)

	q.updateMessageErr = nil
	require.NoError(t, svc.Update(ctx, original))
	stored, err := svc.Get(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, original.Parts, stored.Parts)
	require.Empty(t, stored.Translation)
}

type slowTranslationQuerier struct {
	db.Querier
	started chan struct{}
	release chan struct{}
}

func (s *slowTranslationQuerier) SetMessageTranslation(ctx context.Context, arg db.SetMessageTranslationParams) (db.Message, error) {
	close(s.started)
	select {
	case <-s.release:
	case <-ctx.Done():
		return db.Message{}, ctx.Err()
	}
	return s.Querier.SetMessageTranslation(ctx, arg)
}

func TestSetTranslationKeepsConcurrentDeltaOnFinishedMessage(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	q := &slowTranslationQuerier{started: make(chan struct{}), release: make(chan struct{})}
	svc, id := newTestService(t, WithDebounce(time.Hour), func(s *service) {
		q.Querier = s.q
		s.q = q
	})
	reply, err := svc.Create(ctx, id, CreateMessageParams{
		Role: Assistant, Parts: []ContentPart{TextContent{Text: "Hello"}, Finish{Reason: FinishReasonEndTurn}},
	})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- svc.SetTranslation(ctx, reply.ID, "你好") }()
	select {
	case <-q.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	delta := reply.Clone()
	delta.Parts = []ContentPart{TextContent{Text: "Hello!"}}
	require.NoError(t, svc.Update(ctx, delta))
	close(q.release)
	require.NoError(t, <-done)
	require.NoError(t, svc.Flush(ctx, reply.ID))
	stored, err := svc.Get(ctx, reply.ID)
	require.NoError(t, err)
	require.Equal(t, delta.Parts, stored.Parts)
	require.Equal(t, "你好", stored.Translation)
}

func TestSetTranslationSerializesWithFlushAndUpdate(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	write := &slowUpdateQuerier{started: make(chan struct{}), release: make(chan struct{})}
	translation := &slowTranslationQuerier{Querier: write, started: make(chan struct{}), release: make(chan struct{})}
	svc, sessionID := newTestService(t, WithDebounce(time.Hour), func(s *service) {
		write.Querier = s.q
		s.q = translation
	})
	msg, err := svc.Create(ctx, sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("Hello")
	require.NoError(t, svc.Update(ctx, msg))
	flushed := make(chan error, 1)
	go func() { flushed <- svc.Flush(ctx, msg.ID) }()
	select {
	case <-write.started:
	case <-time.After(time.Second):
		t.Fatal("flush did not start")
	}

	translated := make(chan error, 1)
	go func() { translated <- svc.SetTranslation(ctx, msg.ID, "你好") }()
	select {
	case <-translation.started:
		t.Fatal("translation overtook an in-flight flush")
	case <-time.After(50 * time.Millisecond):
	}
	close(write.release)
	require.NoError(t, <-flushed)
	select {
	case <-translation.started:
	case <-time.After(time.Second):
		t.Fatal("translation did not start")
	}

	// A new delta must be accepted while the translation write is blocked.
	msg.AppendContent("!")
	require.NoError(t, svc.Update(ctx, msg))
	go func() { flushed <- svc.FlushAll(ctx) }()
	select {
	case err := <-flushed:
		t.Fatalf("FlushAll returned %v before the translation landed", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(translation.release)
	require.NoError(t, <-translated)
	require.NoError(t, <-flushed)
	stored, err := svc.Get(ctx, msg.ID)
	require.NoError(t, err)
	require.Equal(t, "Hello!", stored.Content().Text)
	require.Equal(t, "你好", stored.Translation)
}

func TestTimerFlushReschedulesUpdatesDuringWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	write := &slowUpdateQuerier{started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(write.release) })
	defer release()
	svc, id := newTestService(t, WithDebounce(5*time.Millisecond), func(s *service) {
		write.Querier = s.q
		s.q = write
	})
	msg, err := svc.Create(ctx, id, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	events := svc.Subscribe(ctx)
	msg.AppendContent("first")
	require.NoError(t, svc.Update(ctx, msg))
	select {
	case <-write.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timer did not start the write")
	}
	msg.AppendContent(" second")
	require.NoError(t, svc.Update(ctx, msg))
	release()
	for _, want := range []string{"first", "first second"} {
		select {
		case event := <-events:
			require.Equal(t, want, event.Payload.Content().Text)
		case <-time.After(2 * time.Second):
			t.Fatalf("timer did not publish %q", want)
		}
	}
	stored, err := svc.Get(ctx, msg.ID)
	require.NoError(t, err)
	require.Equal(t, "first second", stored.Content().Text)
}

func TestUpdate_DebouncesTextDeltas(t *testing.T) {
	t.Parallel()

	// Long-enough debounce that we can verify nothing flushes prematurely.
	svc, sessionID := newTestService(t, WithDebounce(50*time.Millisecond))

	subCtx, cancelSub := context.WithCancel(t.Context())
	defer cancelSub()
	sub := svc.Subscribe(subCtx)
	collector := collect(subCtx, sub)

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
		Role: Assistant,
	})
	require.NoError(t, err)
	// Drop the CreatedEvent emitted by Create.
	time.Sleep(5 * time.Millisecond)
	collector.reset()

	// Push 5 deltas inside a single debounce window.
	for i := 0; i < 5; i++ {
		msg.AppendContent("a")
		require.NoError(t, svc.Update(t.Context(), msg))
	}

	// Before the debounce expires no UpdatedEvent should have landed.
	time.Sleep(10 * time.Millisecond)
	require.Empty(t, collector.snapshot(), "no events should land before debounce window expires")

	// Wait for the debounce timer to fire.
	require.Eventually(t, func() bool {
		return len(collector.snapshot()) >= 1
	}, time.Second, 5*time.Millisecond)
	events := collector.snapshot()
	require.Len(t, events, 1, "5 deltas should coalesce into 1 UpdatedEvent")
	require.Equal(t, pubsub.UpdatedEvent, events[0].Type)
	require.Equal(t, "aaaaa", events[0].Payload.Content().Text)

	// Final state must be persisted.
	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Equal(t, "aaaaa", got.Content().Text)
}

func TestUpdate_TerminalUpdatesFlushSynchronously(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))

	subCtx, cancelSub := context.WithCancel(t.Context())
	defer cancelSub()
	sub := svc.Subscribe(subCtx)
	collector := collect(subCtx, sub)

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
	collector.reset()

	// AddFinish makes the message terminal; Update must flush
	// synchronously even with a 1-hour debounce.
	msg.AppendContent("done")
	msg.AddFinish(FinishReasonEndTurn, "", "")
	require.NoError(t, svc.Update(t.Context(), msg))

	require.Eventually(t, func() bool {
		return len(collector.snapshot()) >= 1
	}, time.Second, 5*time.Millisecond,
		"terminal update must publish without waiting for debounce")
	events := collector.snapshot()
	require.Len(t, events, 1)
	require.True(t, events[0].Payload.IsFinished())

	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.True(t, got.IsFinished())
}

func TestUpdate_ToolCallStructuralChangeFlushes(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)

	// Adding a new tool call is a structural change → sync flush.
	msg.AddToolCall(ToolCall{ID: "tc1", Name: "read", Finished: false})
	require.NoError(t, svc.Update(t.Context(), msg))

	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Len(t, got.ToolCalls(), 1)
	require.Equal(t, "tc1", got.ToolCalls()[0].ID)

	// Marking the tool call finished is also a structural change.
	msg.AddToolCall(ToolCall{ID: "tc1", Name: "read", Input: "{}", Finished: true})
	require.NoError(t, svc.Update(t.Context(), msg))

	got, err = svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.True(t, got.ToolCalls()[0].Finished)
}

func TestToolCallSnapshotsPrecedeOrderedResultsUnderBackpressure(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour), func(s *service) {
		s.Broker = pubsub.NewBrokerWithOptions[Message](1)
		s.SetMustDeliverTimeout(time.Millisecond)
	})
	sub := svc.Subscribe(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	msg, err := svc.Create(ctx, sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err) // Fills the subscriber's only slot.
	msg.AppendContent("checking")
	require.NoError(t, svc.Update(ctx, msg))

	ids := []string{"first", "second"}
	for _, id := range ids {
		msg.AddToolCall(ToolCall{ID: id, Name: "read", Finished: true})
		require.NoError(t, svc.Update(ctx, msg))
	}
	stored, err := svc.Get(ctx, msg.ID)
	require.NoError(t, err)
	require.Equal(t, msg.ToolCalls(), stored.ToolCalls(), "calls must be persisted before results")
	for _, id := range ids {
		_, err := svc.Create(ctx, sessionID, CreateMessageParams{Role: Tool, Parts: []ContentPart{ToolResult{ToolCallID: id}}})
		require.NoError(t, err)
	}
	// Committed events outlive the run that produced them.
	cancel()

	require.Equal(t, pubsub.CreatedEvent, (<-sub).Type)
	next := func() pubsub.Event[Message] {
		t.Helper()
		select {
		case ev := <-sub:
			return ev
		case <-time.After(time.Second):
			t.Fatal("lost a persisted tool event while the subscriber was busy")
			return pubsub.Event[Message]{}
		}
	}
	for i, id := range ids {
		ev := next()
		require.Equal(t, pubsub.UpdatedEvent, ev.Type)
		calls := ev.Payload.ToolCalls()
		require.Len(t, calls, i+1)
		require.Equal(t, id, calls[i].ID)
	}
	for _, id := range ids {
		ev := next()
		require.Equal(t, pubsub.CreatedEvent, ev.Type)
		require.Equal(t, id, ev.Payload.ToolResults()[0].ToolCallID)
	}
}

func TestUpdate_ReasoningEndFlushes(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)

	// Reasoning deltas alone debounce.
	msg.AppendReasoningContent("hmm")
	require.NoError(t, svc.Update(t.Context(), msg))
	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Empty(t, got.ReasoningContent().Thinking, "reasoning delta should still be in the debounce buffer")

	// FinishThinking sets FinishedAt → terminal flush.
	msg.FinishThinking()
	require.NoError(t, svc.Update(t.Context(), msg))

	got, err = svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Equal(t, "hmm", got.ReasoningContent().Thinking)
	require.NotZero(t, got.ReasoningContent().FinishedAt)
}

func TestFlush_DrainsPendingDebouncedUpdates(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("buffered")
	require.NoError(t, svc.Update(t.Context(), msg))

	// Without a flush the SQL row is unchanged from Create.
	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Empty(t, got.Content().Text)

	require.NoError(t, svc.Flush(t.Context(), msg.ID))

	got, err = svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Equal(t, "buffered", got.Content().Text)

	// Subsequent Flush is a no-op.
	require.NoError(t, svc.Flush(t.Context(), msg.ID))
}

func TestFlushAll_DrainsAllPending(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))

	const n = 5
	msgs := make([]Message, n)
	for i := range msgs {
		m, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
		require.NoError(t, err)
		m.AppendContent("hi")
		require.NoError(t, svc.Update(t.Context(), m))
		msgs[i] = m
	}

	require.NoError(t, svc.FlushAll(t.Context()))

	for _, m := range msgs {
		got, err := svc.Get(t.Context(), m.ID)
		require.NoError(t, err)
		require.Equal(t, "hi", got.Content().Text, "FlushAll should drain every pending message")
	}
}

func TestUpdate_OrderingMatchesNonCoalesced(t *testing.T) {
	t.Parallel()

	// Compare the final state after coalesced vs zero-debounce updates.
	// A sequence of interleaved text/reasoning/tool-call updates must
	// converge to the same final DB row either way.
	build := func(svc Service, sessionID string) Message {
		msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
		require.NoError(t, err)
		msg.AppendReasoningContent("thinking 1 ")
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.AppendReasoningContent("thinking 2")
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.FinishThinking()
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.AppendContent("hello ")
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.AppendContent("world")
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.AddToolCall(ToolCall{ID: "tc", Name: "x", Finished: false})
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.AddToolCall(ToolCall{ID: "tc", Name: "x", Input: "{}", Finished: true})
		require.NoError(t, svc.Update(t.Context(), msg))
		msg.AddFinish(FinishReasonEndTurn, "", "")
		require.NoError(t, svc.Update(t.Context(), msg))
		return msg
	}

	coalesced, sid1 := newTestService(t, WithDebounce(20*time.Millisecond))
	a := build(coalesced, sid1)
	require.NoError(t, coalesced.FlushAll(t.Context()))
	gotA, err := coalesced.Get(t.Context(), a.ID)
	require.NoError(t, err)

	immediate, sid2 := newTestService(t, WithDebounce(0))
	b := build(immediate, sid2)
	gotB, err := immediate.Get(t.Context(), b.ID)
	require.NoError(t, err)

	require.Equal(t, gotA.Content().Text, gotB.Content().Text)
	require.Equal(t, gotA.ReasoningContent().Thinking, gotB.ReasoningContent().Thinking)
	require.Equal(t, len(gotA.ToolCalls()), len(gotB.ToolCalls()))
	require.Equal(t, gotA.IsFinished(), gotB.IsFinished())
}

func TestDelete_DropsPendingState(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))
	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("dropped")
	require.NoError(t, svc.Update(t.Context(), msg))

	require.NoError(t, svc.Delete(t.Context(), msg.ID))

	// FlushAll after Delete must not write to the deleted row.
	require.NoError(t, svc.FlushAll(t.Context()))

	_, err = svc.Get(t.Context(), msg.ID)
	require.Error(t, err, "deleted message must remain deleted")
}

func TestBroker_PublishLossyDropCounter(t *testing.T) {
	t.Parallel()

	// Tiny channel buffer so we can saturate from a single sender.
	b := pubsub.NewBrokerWithOptions[int](1)
	defer b.Shutdown()

	subCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sub := b.Subscribe(subCtx)
	require.NotNil(t, sub)

	// Don't read from sub. Saturate the buffer.
	for range 100 {
		b.Publish(pubsub.UpdatedEvent, 1)
	}

	require.GreaterOrEqual(t, b.DropCount(), uint64(1),
		"lossy Publish must increment the drop counter under contention")
}

func TestBroker_PublishMustDeliverHonorsTimeout(t *testing.T) {
	t.Parallel()

	b := pubsub.NewBrokerWithOptions[int](1)
	b.SetMustDeliverTimeout(20 * time.Millisecond)
	defer b.Shutdown()

	subCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sub := b.Subscribe(subCtx)
	require.NotNil(t, sub)

	// Saturate: one event sits in the buffer, the second must wait.
	b.Publish(pubsub.UpdatedEvent, 1)

	// PublishMustDeliver should block up to 20ms then drop.
	start := time.Now()
	b.PublishMustDeliver(t.Context(), pubsub.UpdatedEvent, 2)
	elapsed := time.Since(start)

	require.GreaterOrEqual(t, elapsed, 20*time.Millisecond,
		"PublishMustDeliver should block at least the timeout under contention")
	require.Less(t, elapsed, 200*time.Millisecond,
		"PublishMustDeliver must not block indefinitely")
	require.GreaterOrEqual(t, b.MustDeliverDropCount(), uint64(1),
		"timeout must increment the must-deliver drop counter")
}

func TestBroker_PublishMustDeliverWithReader(t *testing.T) {
	t.Parallel()

	b := pubsub.NewBrokerWithOptions[int](1)
	b.SetMustDeliverTimeout(50 * time.Millisecond)
	defer b.Shutdown()

	subCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sub := b.Subscribe(subCtx)

	var received atomic.Uint64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-subCtx.Done():
				return
			case _, ok := <-sub:
				if !ok {
					return
				}
				received.Add(1)
			}
		}
	}()

	for i := range 10 {
		b.PublishMustDeliver(t.Context(), pubsub.UpdatedEvent, i)
	}

	// All 10 should land within the must-deliver timeout window.
	require.Eventually(t, func() bool { return received.Load() == 10 },
		time.Second, 5*time.Millisecond,
		"all must-deliver events should reach an active subscriber")
	require.Zero(t, b.MustDeliverDropCount(),
		"no drops expected when subscriber drains promptly")
}

func TestUpdate_TerminalEventUsesMustDeliver(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour))

	subCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sub := svc.Subscribe(subCtx)

	var seenFinish atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-subCtx.Done():
				return
			case ev, ok := <-sub:
				if !ok {
					return
				}
				if ev.Type == pubsub.UpdatedEvent && ev.Payload.IsFinished() {
					seenFinish.Store(true)
				}
			}
		}
	}()

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("final")
	msg.AddFinish(FinishReasonEndTurn, "", "")
	require.NoError(t, svc.Update(t.Context(), msg))

	require.Eventually(t, func() bool { return seenFinish.Load() },
		time.Second, 10*time.Millisecond,
		"terminal update must reach subscribers via the must-deliver path")
}

func TestUpdate_ZeroDebounceFlushesEveryUpdate(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(0))

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		msg.AppendContent("x")
		require.NoError(t, svc.Update(t.Context(), msg))
		got, err := svc.Get(t.Context(), msg.ID)
		require.NoError(t, err)
		require.Len(t, got.Content().Text, i+1, "every update must land synchronously when debounce is 0")
	}
}

// TestFlush_WaitsForInFlightWrite reproduces the failure where Flush
// or FlushAll could return before a concurrent in-flight SQL write
// completed. We block UpdateMessage on a release channel, fire the
// debounce timer, then call Flush and assert it does not return until
// the in-flight write actually lands.
func TestFlush_WaitsForInFlightWrite(t *testing.T) {
	t.Parallel()

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	q := db.New(conn)
	sess := newTestSession(t, q)

	slow := &slowUpdateQuerier{
		Querier: q,
		release: make(chan struct{}),
		started: make(chan struct{}),
	}
	// Short debounce so the timer fires quickly.
	svc := NewService(slow, WithDebounce(10*time.Millisecond))

	msg, err := svc.Create(t.Context(), sess.ID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("payload")
	require.NoError(t, svc.Update(t.Context(), msg))

	// Wait for the timer-fired flush to enter UpdateMessage.
	select {
	case <-slow.started:
	case <-time.After(time.Second):
		t.Fatal("timer-fired flush never reached UpdateMessage")
	}

	// At this point the buffer is dirty=false but flushing=true. A
	// naive Flush would early-return on !dirty. Spawn Flush in a
	// goroutine and assert it has not returned while the write is
	// still blocked.
	flushDone := make(chan error, 1)
	go func() { flushDone <- svc.Flush(t.Context(), msg.ID) }()

	select {
	case err := <-flushDone:
		t.Fatalf("Flush returned %v while in-flight write was still blocked", err)
	case <-time.After(50 * time.Millisecond):
		// Expected: Flush is correctly waiting.
	}

	// Release the slow write; Flush must now return cleanly.
	close(slow.release)
	select {
	case err := <-flushDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Flush did not return after in-flight write completed")
	}

	// The SQL row should now reflect the buffered payload.
	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Equal(t, "payload", got.Content().Text)
}

// TestFlushAll_WaitsForInFlightWrite asserts FlushAll picks up IDs
// whose buffer is currently flushing (dirty=false) so shutdown and
// session-switch callers don't return while an SQL write is mid-flight.
func TestFlushAll_WaitsForInFlightWrite(t *testing.T) {
	t.Parallel()

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	q := db.New(conn)
	sess := newTestSession(t, q)

	slow := &slowUpdateQuerier{
		Querier: q,
		release: make(chan struct{}),
		started: make(chan struct{}),
	}
	svc := NewService(slow, WithDebounce(10*time.Millisecond))

	msg, err := svc.Create(t.Context(), sess.ID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)
	msg.AppendContent("payload")
	require.NoError(t, svc.Update(t.Context(), msg))

	select {
	case <-slow.started:
	case <-time.After(time.Second):
		t.Fatal("timer-fired flush never reached UpdateMessage")
	}

	flushDone := make(chan error, 1)
	go func() { flushDone <- svc.FlushAll(t.Context()) }()

	select {
	case err := <-flushDone:
		t.Fatalf("FlushAll returned %v while in-flight write was still blocked", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(slow.release)
	select {
	case err := <-flushDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("FlushAll did not return after in-flight write completed")
	}

	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Equal(t, "payload", got.Content().Text)
}

func TestUpdate_ReasoningEndUsesBoundedDelivery(t *testing.T) {
	t.Parallel()

	svc, sessionID := newTestService(t, WithDebounce(time.Hour), func(s *service) {
		s.Broker = pubsub.NewBrokerWithOptions[Message](1)
		s.SetMustDeliverTimeout(time.Millisecond)
	})
	_ = svc.Subscribe(t.Context())
	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: Assistant})
	require.NoError(t, err)

	msg.AppendReasoningContent("hmm")
	msg.FinishThinking()
	require.NoError(t, svc.Update(t.Context(), msg))
	require.EqualValues(t, 1, svc.(*service).MustDeliverDropCount())
	require.Zero(t, svc.(*service).DropCount())
}
