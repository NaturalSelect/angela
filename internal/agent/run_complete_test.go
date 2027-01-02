package agent

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestSessionAgentRun_QueuePreservesCompletion(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		Sessions: env.sessions,
		Messages: env.messages,
	}).(*sessionAgent)

	const sessionID = "queued-session"
	// Mark the session as busy so Run takes the queue branch
	// without needing a real model.
	a.activeRequests.Set(sessionID, &activeCancel{cancel: func() {}})

	var called bool
	hook := func(RunResult) { called = true }

	res, err := a.Run(t.Context(), SessionAgentCall{
		SessionID:  sessionID,
		RunID:      "run-xyz",
		Prompt:     "queued prompt",
		onComplete: hook,
	})
	require.NoError(t, err)
	require.Nil(t, res, "queued Run must return (nil, nil)")
	require.False(t, called, "enqueued is not completed")

	queued, ok := a.messageQueue.Get(sessionID)
	require.True(t, ok)
	require.Len(t, queued, 1)
	require.NotNil(t, queued[0].onComplete)
	require.Equal(t, "queued prompt", queued[0].Prompt,
		"all other fields must be preserved on the queued copy")
	require.Equal(t, "run-xyz", queued[0].RunID,
		"RunID must be preserved on the queued copy so the drained turn's "+
			"RunComplete still correlates with the originating SendMessage")
}

// NOTE: A cancel covers untracked calls but not later accept sequences.
func TestDrainQueueForStep_FiltersUnderDispatchLock(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		Sessions: env.sessions,
		Messages: env.messages,
	}).(*sessionAgent)

	const sessionID = "drain-session"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, Prompt: "below", acceptSeq: 1},
		{SessionID: sessionID, Prompt: "at-mark", acceptSeq: 2},
		{SessionID: sessionID, Prompt: "after", acceptSeq: 3},
		{SessionID: sessionID, Prompt: "untracked", acceptSeq: 0},
	})
	// Cancel high-water mark at seq 2: seq <= 2 and seq == 0 are covered.
	a.cancelMark.Set(sessionID, 2)

	fold, canceledWithRunID := a.drainQueueForStep(sessionID, &resolvedAgent{})

	require.Len(t, fold, 1,
		"only the follow-up queued after the cancel (seq > mark) must be folded")
	require.Equal(t, "after", fold[0].Prompt)
	require.Empty(t, canceledWithRunID,
		"no dropped call carried a RunID, so none need a terminal RunComplete")

	kept, _ := a.messageQueue.Get(sessionID)
	require.Equal(t, fold, kept, "unwritten prompts must still be recoverable")
}

// TestDrainQueueForStep_NoMarkFoldsAllNonRunID verifies that with no
// cancel mark recorded, every queued call without a RunID is folded.
func TestDrainQueueForStep_NoMarkFoldsAllNonRunID(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		Sessions: env.sessions,
		Messages: env.messages,
	}).(*sessionAgent)

	const sessionID = "drain-nomark"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, Prompt: "a", acceptSeq: 0},
		{SessionID: sessionID, Prompt: "b", acceptSeq: 5},
	})

	fold, canceledWithRunID := a.drainQueueForStep(sessionID, &resolvedAgent{})
	require.Len(t, fold, 2, "no cancel mark means all non-RunID queued calls are folded")
	require.Empty(t, canceledWithRunID)
}

// TestDrainQueueForStep_KeepsRunIDPromptsQueued is the core of fix 2: a
// queued prompt that carries a RunID must NOT be folded into the active
// turn. Folding it would silently absorb it into another turn and never
// publish a RunComplete for its RunID, hanging a `angela run` caller that
// blocks on that event. Such prompts are left in the queue so the
// recursive run path gives each its own turn and its own RunComplete.
// Non-RunID prompts are still folded.
func TestDrainQueueForStep_KeepsRunIDPromptsQueued(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		Sessions: env.sessions,
		Messages: env.messages,
	}).(*sessionAgent)

	const sessionID = "drain-runid"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, Prompt: "fold-me", acceptSeq: 1},
		{SessionID: sessionID, RunID: "run-a", Prompt: "keep-me", acceptSeq: 2},
		{SessionID: sessionID, RunID: "run-b", Prompt: "keep-me-too", acceptSeq: 3},
	})

	fold, canceledWithRunID := a.drainQueueForStep(sessionID, &resolvedAgent{})

	require.Len(t, fold, 1, "only the non-RunID prompt is folded into the active turn")
	require.Equal(t, "fold-me", fold[0].Prompt)
	require.Empty(t, canceledWithRunID)

	kept, ok := a.messageQueue.Get(sessionID)
	require.True(t, ok, "RunID-bearing prompts must remain queued for the recursive run path")
	require.Len(t, kept, 3)
	require.Equal(t, "fold-me", kept[0].Prompt)
	require.Equal(t, "run-a", kept[1].RunID)
	require.Equal(t, "run-b", kept[2].RunID)
}

// TestDrainQueueForStep_ReportsCanceledRunIDDrops verifies that a queued
// prompt carrying a RunID that is dropped because a cancel covers it is
// reported in canceledWithRunID so the caller can publish its terminal
// cancelled RunComplete. A canceled prompt without a RunID is dropped
// silently as before.
func TestDrainQueueForStep_ReportsCanceledRunIDDrops(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		Sessions: env.sessions,
		Messages: env.messages,
	}).(*sessionAgent)

	const sessionID = "drain-cancel-runid"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, RunID: "run-canceled", Prompt: "canceled", acceptSeq: 1},
		{SessionID: sessionID, Prompt: "canceled-no-runid", acceptSeq: 1},
		{SessionID: sessionID, RunID: "run-survives", Prompt: "survives", acceptSeq: 5},
	})
	a.cancelMark.Set(sessionID, 2)

	fold, canceledWithRunID := a.drainQueueForStep(sessionID, &resolvedAgent{})

	require.Empty(t, fold, "no uncanceled non-RunID prompts to fold")
	require.Len(t, canceledWithRunID, 1,
		"only the dropped RunID-bearing prompt needs a terminal RunComplete")
	require.Equal(t, "run-canceled", canceledWithRunID[0].RunID)

	kept, ok := a.messageQueue.Get(sessionID)
	require.True(t, ok)
	require.Len(t, kept, 1, "the uncanceled RunID prompt stays queued")
	require.Equal(t, "run-survives", kept[0].RunID)
}

type promptWriteProbe struct {
	message.Service
	text  string
	write func(context.Context, string, message.CreateMessageParams) (message.Message, error)
}

func (p promptWriteProbe) Create(ctx context.Context, id string, params message.CreateMessageParams) (message.Message, error) {
	if params.Role == message.User && len(params.Parts) > 0 {
		if content, ok := params.Parts[0].(message.TextContent); ok && content.Text == p.text {
			return p.write(ctx, id, params)
		}
	}
	return p.Service.Create(ctx, id, params)
}

func TestQueuedPromptWriteFailure(t *testing.T) {
	t.Parallel()
	failed := errors.New("write failed")
	contextText := reminder.Wrap("context B")
	const notice = "<agent-notification>background result</agent-notification>"
	for _, tc := range []struct {
		name, text string
		handoff    bool
		err        error
	}{
		{"fold reminder", reminder.Wrap(foldedPromptStatement), false, failed},
		{"fold context", contextText, false, failed},
		{"fold first user", "B", false, failed},
		{"fold second user", "C", false, failed},
		{"fold cancelled", "B", false, context.Canceled},
		{"handoff context", contextText, true, failed},
		{"handoff user", "B", true, failed},
		{"handoff cancelled", "B", true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newNoticeAgentEnv(t)
			sa, env := e.sa, e.env
			model := newMockLanguageModel(t)
			resolved := largeWindowAgent(model)
			sess, err := env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			inputs := []message.QueuedPrompt{
				{Prompt: "B", Attachments: []message.Attachment{{FileName: "b.txt", MimeType: "text/plain", Content: []byte("B bytes")}}},
				{Prompt: "C", Attachments: []message.Attachment{{FileName: "c.txt", MimeType: "text/plain", Content: []byte("C bytes")}}},
			}
			for _, input := range inputs {
				sa.enqueueCall(SessionAgentCall{
					SessionID:     sess.ID,
					Agent:         resolved,
					Prompt:        input.Prompt,
					Attachments:   input.Attachments,
					PromptContext: message.PromptContext("context " + input.Prompt),
				})
			}
			sa.messages = promptWriteProbe{Service: env.messages, text: tc.text, write: func(context.Context, string, message.CreateMessageParams) (message.Message, error) {
				if tc.handoff {
					require.False(t, e.inbox.Has(sess.ID), "the handoff must claim the notice before writing")
				}
				return message.Message{}, tc.err
			}}
			wantStored := []string{"A"}
			call := SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "A"}
			if tc.handoff {
				wantStored = nil
				sa.reminders = []string{"standing reminder"}
				require.True(t, e.inbox.Post(sess.ID, notice))
				owner := sa.registerTurn(t.Context(), sess.ID)
				defer owner.cancel()
				handoff := sa.dequeueNext(t.Context(), call, owner, false)
				require.NotNil(t, handoff)
				_, err = sa.runDequeued(t.Context(), handoff)
			} else {
				_, err = sa.Run(t.Context(), call)
			}
			require.ErrorIs(t, err, tc.err)
			if tc.text == "C" {
				wantStored = append(wantStored, reminder.Wrap(foldedPromptStatement), contextText, "B")
				inputs = inputs[1:]
			}
			require.Equal(t, wantStored, e.userTexts(t, sess.ID))
			taken := sa.TakeQueuedPrompts(sess.ID)
			require.Equal(t, inputs, taken)
			require.Empty(t, sa.TakeQueuedPrompts(sess.ID))
			require.False(t, sa.IsSessionBusy(sess.ID))
			if !tc.handoff {
				return
			}

			require.True(t, e.inbox.Has(sess.ID), "a failed handoff must requeue the notice")
			sa.messages = env.messages
			var sent []string
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
				sent = userTexts(call.Prompt)
				return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
			})
			retry := taken[0]
			_, err = sa.Run(t.Context(), SessionAgentCall{
				SessionID:     sess.ID,
				Agent:         resolved,
				Prompt:        retry.Prompt,
				Attachments:   retry.Attachments,
				PromptContext: "context B",
			})
			require.NoError(t, err)
			require.False(t, e.inbox.Has(sess.ID))
			require.Len(t, sent, 4)
			require.True(t, reminder.IsWrapped(sent[0]))
			require.Contains(t, sent[0], "standing reminder")
			require.Equal(t, []string{
				contextText,
				wrapNotices([]string{notice}),
				message.PromptWithTextAttachments("B", retry.Attachments),
			}, sent[1:])
			history, err := env.messages.List(t.Context(), sess.ID)
			require.NoError(t, err)
			replay, _ := sa.preparePrompt(history, true)
			require.Equal(t, sent, userTexts(replay))
		})
	}
}

func TestQueuedPromptTakeBeforeHandoffWrite(t *testing.T) {
	t.Parallel()
	e := newNoticeAgentEnv(t)
	e.sa.reminders = []string{"standing reminder"}
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	e.sa.enqueueCall(SessionAgentCall{
		SessionID:     sess.ID,
		Agent:         largeWindowAgent(newMockLanguageModel(t)),
		Prompt:        "B",
		PromptContext: "context B",
	})
	owner := e.sa.registerTurn(t.Context(), sess.ID)
	defer owner.cancel()
	handoff := e.sa.dequeueNext(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "A"}, owner, false)
	require.NotNil(t, handoff)
	require.Equal(t, []message.QueuedPrompt{{Prompt: "B"}}, e.sa.TakeQueuedPrompts(sess.ID))

	_, err = e.sa.runDequeued(t.Context(), handoff)
	require.NoError(t, err)
	require.Empty(t, e.userTexts(t, sess.ID))
	require.False(t, e.sa.IsSessionBusy(sess.ID))
}

func TestQueuedPromptCancelDuringFold(t *testing.T) {
	t.Parallel()
	sa, env, resolved := newStreamTestAgent(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	att := message.Attachment{FileName: "b.txt", MimeType: "text/plain", Content: []byte("bytes")}
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "B", Attachments: []message.Attachment{att}})
	sa.messages = promptWriteProbe{Service: env.messages, text: "B", write: func(ctx context.Context, id string, _ message.CreateMessageParams) (message.Message, error) {
		// NOTE: Only C was submitted after cancellation.
		sa.Cancel(id)
		_, err := sa.Run(t.Context(), SessionAgentCall{SessionID: id, Agent: resolved, Prompt: "C"})
		require.NoError(t, err)
		return message.Message{}, ctx.Err()
	}}
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "A"})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"A", "C"}, storedUserPrompts(t, env, sess.ID))
	require.Equal(t, []message.QueuedPrompt{{Prompt: "B", Attachments: []message.Attachment{att}}}, sa.TakeQueuedPrompts(sess.ID))
}

func TestDispatchOrderFailedInitialWrite(t *testing.T) {
	t.Parallel()
	sa, env, resolved := newStreamTestAgent(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	var order DispatchOrder
	first := order.Reserve(sess.ID)
	defer first.Release()
	second := order.Reserve(sess.ID)
	defer second.Release()
	failed := errors.New("write failed")
	sa.messages = promptWriteProbe{Service: env.messages, text: "A", write: func(context.Context, string, message.CreateMessageParams) (message.Message, error) {
		require.True(t, first.Registered())
		_, err := sa.Run(second.Wait(t.Context()), SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "B"})
		require.NoError(t, err)
		return message.Message{}, failed
	}}
	att := message.Attachment{FileName: "a.txt", MimeType: "text/plain", Content: []byte("bytes")}
	_, err = sa.Run(first.Wait(t.Context()), SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "A", Attachments: []message.Attachment{att}})
	require.ErrorIs(t, err, failed)
	require.Empty(t, sa.QueuedPromptsList(sess.ID))
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "later"})
	require.Equal(t, []message.QueuedPrompt{{Prompt: "A", Attachments: []message.Attachment{att}}, {Prompt: "B"}}, first.UnsavedPrompts())
	require.Equal(t, []message.QueuedPrompt{{Prompt: "later"}}, sa.TakeQueuedPrompts(sess.ID))
}

type promptRowBarrier struct {
	*sql.DB
	beforeScan func(context.Context)
}

func (b promptRowBarrier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := b.DB.QueryRowContext(ctx, query, args...)
	b.beforeScan(ctx)
	return row
}

func TestQueuedPromptTakeBeforeRowScan(t *testing.T) {
	t.Parallel()
	sa, env, resolved := newStreamTestAgent(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	// NOTE: Subsequent folds use SQLite autocommit.
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "first"})
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "B"})
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "C"})
	taken := make(chan []message.QueuedPrompt, 1)
	sa.messages = promptWriteProbe{Service: env.messages, text: "B", write: func(ctx context.Context, id string, params message.CreateMessageParams) (message.Message, error) {
		gate := promptRowBarrier{DB: env.conn, beforeScan: func(sqlCtx context.Context) {
			go func() { taken <- sa.TakeQueuedPrompts(id) }()
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("take did not reach the pending write")
			}
			if sqlCtx.Err() != nil {
				// NOTE: Wait for database/sql to close the canceled rows before Scan.
				probe, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				require.NoError(t, env.conn.PingContext(probe))
			}
		}}
		return message.NewService(db.New(gate)).Create(ctx, id, params)
	}}
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "A"})
	require.NoError(t, err)
	require.Equal(t, []string{"A", "first", "B"}, storedUserPrompts(t, env, sess.ID))
	select {
	case prompts := <-taken:
		require.Equal(t, []message.QueuedPrompt{{Prompt: "C"}}, prompts)
	case <-time.After(5 * time.Second):
		t.Fatal("take did not finish after the write")
	}
	require.Empty(t, sa.TakeQueuedPrompts(sess.ID))
}

func TestQueuedPromptTakeDuringWrite(t *testing.T) {
	t.Parallel()
	for _, committed := range []bool{false, true} {
		name := "before commit"
		if committed {
			name = "after commit"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sa, env, resolved := newStreamTestAgent(t)
			sess, err := env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			att := message.Attachment{FileName: "b.txt", MimeType: "text/plain", Content: []byte("bytes")}
			sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "B", Attachments: []message.Attachment{att}, PromptContext: "context B"})
			sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "C"})
			var sent []string
			model := newMockLanguageModel(t)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
				sent = userTexts(call.Prompt)
				return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
			})
			resolved.Model.Model = model
			date := "12/31/2026"
			resolved.readEnvironment = func(context.Context) reminder.TurnEnvironment {
				snapshot := reminder.TurnEnvironment{Date: date}
				date = "1/1/2027"
				return snapshot
			}
			var path string
			require.NoError(t, env.conn.QueryRowContext(t.Context(), "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path))
			reader, err := db.ConnectReadOnly(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			writing := make(chan struct{})
			sa.messages = promptWriteProbe{Service: env.messages, text: "B", write: func(ctx context.Context, id string, params message.CreateMessageParams) (message.Message, error) {
				var msg message.Message
				var err error
				if committed {
					msg, err = env.messages.Create(ctx, id, params)
				}
				close(writing)
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
					return message.Message{}, errors.New("take did not interrupt the write")
				}
				if !committed {
					return message.Message{}, ctx.Err()
				}
				return msg, err
			}}
			done := make(chan error, 1)
			go func() {
				_, err := sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "A", PromptContext: "context A"})
				done <- err
			}()
			select {
			case <-writing:
			case <-time.After(5 * time.Second):
				t.Fatal("never reached B's write")
			}
			require.Equal(t, 2, sa.QueuedPrompts(sess.ID))
			// NOTE: A concurrent reader must not see a reminder without its prompt.
			visible, err := message.NewService(db.New(reader)).List(t.Context(), sess.ID)
			require.NoError(t, err)
			before, _ := sa.preparePrompt(visible, true)
			wantTexts := []string{reminder.Wrap("Today's date: 12/31/2026"), reminder.Wrap("context A"), "A"}
			require.Equal(t, wantTexts, userTexts(before))
			taken := sa.TakeQueuedPrompts(sess.ID)
			require.NoError(t, <-done)
			want := []message.QueuedPrompt{{Prompt: "B", Attachments: []message.Attachment{att}}, {Prompt: "C"}}
			stored := []string{"A"}
			if committed {
				wantTexts = append(wantTexts, reminder.Wrap(foldedPromptStatement),
					reminder.Wrap("Today's date: 1/1/2027"), reminder.Wrap("context B"),
					message.PromptWithTextAttachments("B", want[0].Attachments))
				want = want[1:]
				stored = append(stored, "B")
			}
			require.Equal(t, want, taken)
			require.Equal(t, stored, storedUserPrompts(t, env, sess.ID))
			msgs, err := env.messages.List(t.Context(), sess.ID)
			require.NoError(t, err)
			history, _ := sa.preparePrompt(msgs, true)
			require.Equal(t, wantTexts, userTexts(history))
			require.Equal(t, wantTexts, sent)
			require.Empty(t, sa.TakeQueuedPrompts(sess.ID))
		})
	}
}

// TestRunCompletePublisher_MustDeliverOverTakesPublish exercises the
// pubsub.Publisher interface change end-to-end: a Broker is the only
// concrete Publisher implementation and must satisfy both Publish and
// PublishMustDeliver. The coordinator's final RunComplete emit relies
// on PublishMustDeliver to apply bounded-blocking semantics so a
// momentarily-full subscriber buffer can't silently drop the
// authoritative end-of-run event.
func TestRunCompletePublisher_MustDeliverOverTakesPublish(t *testing.T) {
	t.Parallel()

	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)

	// Subscribe before publishing so the event is delivered.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch := broker.Subscribe(ctx)

	rc := notify.RunComplete{SessionID: "S", MessageID: "m", Text: "ok"}
	var pub pubsub.Publisher[notify.RunComplete] = broker
	pub.PublishMustDeliver(t.Context(), pubsub.UpdatedEvent, rc)

	select {
	case got := <-ch:
		require.Equal(t, rc, got.Payload)
	case <-time.After(time.Second):
		t.Fatal("PublishMustDeliver did not deliver event")
	}
}

// requireSingleCancelledRunComplete reads exactly one RunComplete from ch,
// asserts it is the cancelled terminal event for runID, and verifies no
// second event arrives. This observes the published pubsub event rather
// than internal bookkeeping, which is the contract a `angela run` caller
// blocking on the broker actually relies on.
func requireSingleCancelledRunComplete(t *testing.T, ch <-chan pubsub.Event[notify.RunComplete], sessionID, runID string) {
	t.Helper()
	select {
	case ev := <-ch:
		require.Equal(t, runID, ev.Payload.RunID,
			"the published RunComplete must carry the dropped queued prompt's RunID")
		require.Equal(t, sessionID, ev.Payload.SessionID)
		require.True(t, ev.Payload.Cancelled,
			"a dropped queued prompt must publish a cancelled RunComplete")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the cancelled RunComplete")
	}
	select {
	case extra := <-ch:
		t.Fatalf("expected exactly one RunComplete, got a second: %+v", extra.Payload)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestCancel_QueuedRunIDPromptPublishesCancelledRunComplete proves the
// terminal-event behavior end-to-end: a RunID-bearing prompt sitting in
// the queue that is canceled while queued (via the public Cancel path,
// which routes through clearQueueAndNotify -> publishCanceledQueueDrops)
// must emit exactly one cancelled RunComplete on the broker for its
// RunID. A queued prompt without a RunID is dropped silently. This is the
// coverage the earlier drain test lacked: it asserted the returned
// bookkeeping slice, not the published event a `angela run` caller awaits.
func TestCancel_QueuedRunIDPromptPublishesCancelledRunComplete(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)

	a := NewSessionAgent(SessionAgentOptions{
		Sessions:    env.sessions,
		Messages:    env.messages,
		RunComplete: broker,
	}).(*sessionAgent)

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	ch := broker.Subscribe(subCtx)

	const sessionID = "cancel-queued-runid"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, Prompt: "no-runid", acceptSeq: 1},
		{SessionID: sessionID, RunID: "run-queued", Prompt: "queued", acceptSeq: 2},
	})

	a.Cancel(sessionID)

	requireSingleCancelledRunComplete(t, ch, sessionID, "run-queued")

	_, ok := a.messageQueue.Get(sessionID)
	require.False(t, ok, "Cancel must clear the queue")
}

// TestDrainQueueForStep_DroppedRunIDPublishesCancelledRunComplete drives
// the production drain sequence (drainQueueForStep then
// publishCanceledQueueDrops, mirroring the PrepareStep handoff) and
// asserts the dropped RunID-bearing prompt actually publishes exactly one
// cancelled RunComplete on the broker. The companion bookkeeping test
// covers the returned slice; this one covers the observable terminal
// event.
func TestDrainQueueForStep_DroppedRunIDPublishesCancelledRunComplete(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)

	a := NewSessionAgent(SessionAgentOptions{
		Sessions:    env.sessions,
		Messages:    env.messages,
		RunComplete: broker,
	}).(*sessionAgent)

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	ch := broker.Subscribe(subCtx)

	const sessionID = "drain-drop-runid"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, RunID: "run-dropped", Prompt: "dropped", acceptSeq: 1},
		{SessionID: sessionID, Prompt: "dropped-no-runid", acceptSeq: 1},
	})
	a.cancelMark.Set(sessionID, 2)

	_, canceledWithRunID := a.drainQueueForStep(sessionID, &resolvedAgent{})
	require.Len(t, canceledWithRunID, 1)
	a.publishCanceledQueueDrops(canceledWithRunID)

	requireSingleCancelledRunComplete(t, ch, sessionID, "run-dropped")
}
