package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/message"
)

// concurrencyProbeModel records the maximum number of Stream iterators in
// flight at once. Each stream blocks on release, so a second dispatch that
// wrongly started a concurrent run for the same session is observable as an
// in-flight count above one.
type concurrencyProbeModel struct {
	inFlight atomic.Int32
	maxSeen  atomic.Int32
	entered  chan struct{}
	release  chan struct{}
}

func (m *concurrencyProbeModel) Provider() string { return "fake" }
func (m *concurrencyProbeModel) Model() string    { return "fake-model" }

func (m *concurrencyProbeModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return &fantasy.Response{
		Content:      fantasy.ResponseContent{fantasy.TextContent{Text: "done"}},
		FinishReason: fantasy.FinishReasonStop,
	}, nil
}

func (m *concurrencyProbeModel) Stream(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
	return func(yield func(fantasy.StreamPart) bool) {
		cur := m.inFlight.Add(1)
		for {
			mx := m.maxSeen.Load()
			if cur <= mx || m.maxSeen.CompareAndSwap(mx, cur) {
				break
			}
		}
		// Signal that a stream is in flight (non-blocking), then hold here
		// so a racing second dispatch would be caught by maxSeen.
		select {
		case m.entered <- struct{}{}:
		default:
		}
		<-m.release
		m.inFlight.Add(-1)

		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "1"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: "done"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "1"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func (m *concurrencyProbeModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}

func (m *concurrencyProbeModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}

// fastModel is a non-blocking model used as the small model in concurrency
// tests. GenerateTitle runs on the small model; if it shares the probe model,
// its Stream call races into inFlight/maxSeen and produces spurious failures.
type fastModel struct{}

func (fastModel) Provider() string { return "fake" }
func (fastModel) Model() string    { return "fake-model" }

func (fastModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return &fantasy.Response{
		Content:      fantasy.ResponseContent{fantasy.TextContent{Text: "title"}},
		FinishReason: fantasy.FinishReasonStop,
	}, nil
}

func (fastModel) Stream(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
	return func(yield func(fantasy.StreamPart) bool) {
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "1"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: "title"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "1"})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func (fastModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}

func (fastModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}

func TestDispatchOrderIsPerSession(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var order DispatchOrder
		first := order.Reserve("a")
		second := order.Reserve("a")
		other := order.Reserve("b")
		var started bool
		go func() {
			second.Wait(t.Context())
			defer second.Release()
			started = true
		}()
		other.Wait(t.Context())
		other.Release()
		synctest.Wait()
		require.False(t, started)
		first.Release()
		synctest.Wait()
		require.True(t, started)
	})
}

func TestDispatchOrderQueuesBeforeTurnFinishes(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	model := &concurrencyProbeModel{entered: make(chan struct{}, 1), release: make(chan struct{})}
	sa, resolved := testSessionAgent(env, model, fastModel{}, "system")
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	var order DispatchOrder
	first := order.Reserve(sess.ID)
	second := order.Reserve(sess.ID)
	third := order.Reserve(sess.ID)
	run := func(slot DispatchSlot, prompt string) <-chan error {
		done := make(chan error, 1)
		go func() {
			ctx := slot.Wait(t.Context())
			defer slot.Release()
			_, err := sa.Run(ctx, SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: prompt})
			done <- err
		}()
		return done
	}
	release := sync.OnceFunc(func() { close(model.release) })
	defer release()
	firstDone := run(first, "first")
	select {
	case <-model.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn never reached the model")
	}
	thirdDone := run(third, "third")
	secondDone := run(second, "second")
	for _, done := range []<-chan error{secondDone, thirdDone} {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("follow-up waited for the active turn to finish")
		}
	}
	queued := sa.TakeQueuedPrompts(sess.ID)
	require.Len(t, queued, 2)
	require.Equal(t, "second", queued[0].Prompt)
	require.Equal(t, "third", queued[1].Prompt)
	require.True(t, sa.IsSessionBusy(sess.ID))
	_, pending := order.tails.Load(sess.ID)
	require.False(t, pending)
	release()
	require.NoError(t, <-firstDone)
}

func TestDispatchOrderHandoffDuringResolve(t *testing.T) {
	t.Parallel()
	for _, take := range []bool{false, true} {
		name := "run"
		if take {
			name = "take and cancel"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := testEnv(t)
			model := newStagedStreamModel(1)
			sa, resolved := testSessionAgent(env, model, fastModel{}, "system")
			sess, err := env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			var order DispatchOrder
			run := func(slot DispatchSlot, call SessionAgentCall) error {
				call.Agent, call.SessionID = resolved, sess.ID
				defer slot.Release()
				_, err := sa.Run(slot.Wait(t.Context()), call)
				return err
			}
			first := order.Reserve(sess.ID)
			done := make(chan error, 1)
			go func() { done <- run(first, SessionAgentCall{Prompt: "A"}) }()
			select {
			case <-model.entered[0]:
			case <-time.After(5 * time.Second):
				t.Fatal("A never started")
			}
			require.True(t, first.Registered())
			resolving, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			att := message.Attachment{FileName: "b.txt", MimeType: "text/plain", Content: []byte("bytes")}
			second := order.Reserve(sess.ID)
			require.NoError(t, run(second, SessionAgentCall{
				Prompt: "B", Attachments: []message.Attachment{att},
				Resolve: func(_ context.Context, call SessionAgentCall) (SessionAgentCall, error) {
					close(resolving)
					<-resume
					return call, nil
				},
			}))
			require.True(t, second.Registered())
			close(model.gates[0])
			select {
			case <-resolving:
			case <-time.After(5 * time.Second):
				t.Fatal("B never reached Resolve")
			}
			require.True(t, sa.IsSessionBusy(sess.ID))
			if take {
				require.Equal(t, []message.QueuedPrompt{{Prompt: "B", Attachments: []message.Attachment{att}}}, sa.TakeQueuedPrompts(sess.ID))
				sa.Cancel(sess.ID)
			}
			third := order.Reserve(sess.ID)
			require.NoError(t, run(third, SessionAgentCall{Prompt: "C"}))
			require.True(t, third.Registered())
			queued := sa.QueuedPromptsList(sess.ID)
			require.NotEmpty(t, queued)
			require.Equal(t, "C", queued[len(queued)-1].Prompt)
			release()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("handoff stalled")
			}
			want := []string{"A", "B", "C"}
			if take {
				want = []string{"A", "C"}
			}
			require.Equal(t, want, storedUserPrompts(t, env, sess.ID))
			require.False(t, sa.IsSessionBusy(sess.ID))
			require.Empty(t, sa.TakeQueuedPrompts(sess.ID))
		})
	}
}

func storedUserPrompts(t *testing.T, env fakeEnv, sessionID string) []string {
	t.Helper()
	msgs, err := env.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	var prompts []string
	for _, msg := range msgs {
		if msg.Role == message.User && !msg.IsReminder() {
			prompts = append(prompts, msg.Content().Text)
		}
	}
	return prompts
}

// TestRun_ConcurrentInProcessDispatchStartsOneRun fires a burst of concurrent
// in-process Run calls (the path channel events use) at an idle session. Only
// one may become the active run; the rest must queue behind it. Before the
// dispatch decision was serialized under the per-session mutex, two callers
// could both pass the busy check and start two runs on the same session — this
// test catches that regression (maxSeen would exceed one).
//
// fastModel is used as the small model so GenerateTitle (which runs on the
// small model) does not race into the probe's inFlight/maxSeen counters. The
// queue count is not asserted because PrepareStep drains queued prompts into
// the active step before the model's Stream is called — by the time "entered"
// fires the queue is already empty by design.
func TestRun_ConcurrentInProcessDispatchStartsOneRun(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	model := &concurrencyProbeModel{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	saAgent, resolved := testSessionAgent(env, model, fastModel{}, "system")
	sa := saAgent.(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	const n = 8
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = sa.Run(t.Context(), SessionAgentCall{
				Agent:     resolved,
				SessionID: sess.ID,
				Prompt:    "event",
			})
		}()
	}

	// Wait until the active run's Stream is in flight (blocked on release).
	select {
	case <-model.entered:
	case <-time.After(5 * time.Second):
		close(model.release)
		wg.Wait()
		t.Fatal("no run became active")
	}

	// Every other dispatch must have either queued (and been folded into the
	// active step by PrepareStep) or never started its own Stream. Either way,
	// at most one Stream may be in flight and the high-water mark must be one.
	require.Equal(t, int32(1), model.inFlight.Load(), "exactly one run may be active")
	require.Equal(t, int32(1), model.maxSeen.Load(), "no two runs may stream concurrently for one session")

	close(model.release)
	wg.Wait()
}
