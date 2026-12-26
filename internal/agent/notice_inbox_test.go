package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestNoticeInboxKeepsPerSessionOrder(t *testing.T) {
	t.Parallel()

	inbox := newNoticeInbox()
	inbox.Post("s1", "first")
	inbox.Post("s1", "second")
	inbox.Post("s2", "other")

	require.True(t, inbox.Has("s1"))
	require.Equal(t, []string{"first", "second"}, inbox.Take("s1"))
	require.False(t, inbox.Has("s1"), "Take empties the session's inbox")
	require.Empty(t, inbox.Take("s1"))
	require.True(t, inbox.Has("s2"), "another session's notices are untouched")
}

func TestNoticeInboxRequeuePutsNoticesBackInFront(t *testing.T) {
	t.Parallel()

	inbox := newNoticeInbox()
	inbox.Post("s1", "old")
	taken := inbox.Take("s1")
	inbox.Post("s1", "new")
	inbox.Requeue("s1", taken)

	require.Equal(t, []string{"old", "new"}, inbox.Take("s1"))
}

func TestNilNoticeInboxHasNothing(t *testing.T) {
	t.Parallel()

	var inbox *noticeInbox
	require.False(t, inbox.Has("s1"))
	require.Empty(t, inbox.Take("s1"))
	inbox.Requeue("s1", []string{"x"})
	require.NotPanics(t, func() { inbox.Close("s1") })
}

func TestNoticeInboxCloseDropsPendingAndRefusesFurtherNotices(t *testing.T) {
	t.Parallel()

	inbox := newNoticeInbox()
	require.True(t, inbox.Post("s1", "before"))
	require.True(t, inbox.Post("s2", "other"))

	inbox.Close("s1")

	require.False(t, inbox.Has("s1"), "closing drops what was pending")
	require.False(t, inbox.Post("s1", "after"), "a closed session reports nobody to tell")
	require.False(t, inbox.Has("s1"))
	require.Empty(t, inbox.Take("s1"))
	require.True(t, inbox.Has("s2"), "another session is untouched")
	require.True(t, inbox.Post("s2", "still open"))
}

func TestNoticeInboxCloseKeepsRequeuedNoticesOut(t *testing.T) {
	t.Parallel()

	inbox := newNoticeInbox()
	inbox.Post("s1", "one")
	taken := inbox.Take("s1")
	inbox.Close("s1")
	inbox.Requeue("s1", taken)

	require.False(t, inbox.Has("s1"), "a failed delivery must not resurrect a closed session's inbox")
}

func TestWrapNoticesSaysTheNoticesAreNotFromTheUser(t *testing.T) {
	t.Parallel()

	text := wrapNotices([]string{"<agent-notification>one</agent-notification>", "<agent-notification>two</agent-notification>"})

	require.True(t, reminder.IsWrapped(text), "notices still travel as one reminder")
	require.Contains(t, text, "not a message from the user")
	require.Less(t, strings.Index(text, "not a message from the user"), strings.Index(text, "<agent-notification>"),
		"the source is stated before the first notice")
	require.Equal(t, 2, strings.Count(text, "<agent-notification>"))
	require.Equal(t,
		[]tools.BackgroundAgentNotice(nil),
		tools.ParseBackgroundAgentNotices(noticeSourceStatement),
		"the statement must not parse as a notice")
}

// noticeAgentEnv wires a sessionAgent that shares an inbox with the test
// and records every wake request.
type noticeAgentEnv struct {
	sa    *sessionAgent
	env   fakeEnv
	inbox *noticeInbox

	mu    sync.Mutex
	wakes []string
}

func (e *noticeAgentEnv) wakeCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.wakes)
}

func newNoticeAgentEnv(t *testing.T) *noticeAgentEnv {
	t.Helper()

	env := testEnv(t)
	titles := &coordinator{sessions: env.sessions, cfg: config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{},
	})}
	e := &noticeAgentEnv{env: env, inbox: newNoticeInbox()}
	e.sa = NewSessionAgent(SessionAgentOptions{
		IsYolo:        true,
		Sessions:      env.sessions,
		Messages:      env.messages,
		GenerateTitle: titles.generateSessionTitle,
		Notices:       e.inbox,
		WakeForNotices: func(sessionID string) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.wakes = append(e.wakes, sessionID)
		},
	}).(*sessionAgent)
	return e
}

func (e *noticeAgentEnv) userTexts(t *testing.T, sessionID string) []string {
	t.Helper()
	msgs, err := e.env.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	var texts []string
	for _, m := range msgs {
		if m.Role == message.User {
			texts = append(texts, m.Content().Text)
		}
	}
	return texts
}

func TestRun_NoticeWakeOnIdleSessionDeliversNoticesAsAReminder(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	e.inbox.Post(sess.ID, "<agent-notification>one</agent-notification>")
	e.inbox.Post(sess.ID, "<agent-notification>two</agent-notification>")

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"noted"}, fantasy.FinishReasonStop), nil)

	_, err = e.sa.Run(t.Context(), SessionAgentCall{
		Agent:      largeWindowAgent(model),
		SessionID:  sess.ID,
		noticeWake: true,
	})
	require.NoError(t, err)

	msgs, err := e.env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var reminders []message.Message
	for _, m := range msgs {
		if m.IsReminder() {
			reminders = append(reminders, m)
		}
	}
	require.Len(t, reminders, 1, "a burst of notices is one reminder")
	text := reminders[0].Content().Text
	require.Contains(t, text, "one")
	require.Contains(t, text, "two")
	require.False(t, e.inbox.Has(sess.ID))
}

func TestRun_NoticeWakeWithNothingPendingDoesNotRun(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	// A mock with no Stream expectation fails the test if the model runs.
	model := newMockLanguageModel(t)

	res, err := e.sa.Run(t.Context(), SessionAgentCall{
		Agent:      largeWindowAgent(model),
		SessionID:  sess.ID,
		noticeWake: true,
	})
	require.NoError(t, err)
	require.Nil(t, res)
	require.Empty(t, e.userTexts(t, sess.ID))
}

// TestRun_NoticeWakeInterruptedByCompactionStillResumes pins that a wake
// turn cut off mid-tool-use by auto-compaction resumes afterwards. The
// resume is a copy of the wake call; if it still claimed to be a wake it
// would find the inbox already drained and silently end the turn.
func TestRun_NoticeWakeInterruptedByCompactionStillResumes(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	e.inbox.Post(sess.ID, "<agent-notification>one</agent-notification>")

	model := newMockLanguageModel(t)
	gomock.InOrder(
		// NOTE: High usage trips auto-compaction with the tool call still
		// pending, interrupting the wake turn.
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		// NOTE: The resumed turn; a missing call fails the test.
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	_, err = e.sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact: resolvedAgent{
			Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
			SystemPrompt: "summarize",
		},
		SessionID:  sess.ID,
		noticeWake: true,
	})
	require.NoError(t, err)

	var resumed bool
	for _, text := range e.userTexts(t, sess.ID) {
		if strings.Contains(text, "The previous session was interrupted") {
			resumed = true
		}
	}
	require.True(t, resumed, "the interrupted wake turn must resume with a wrapped prompt")
}

func TestRun_NoticeWakeOnBusySessionIsDroppedAndTheTurnWakesAfterwards(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	gated := &gatedStreamModel{text: "done", gate: make(chan struct{}), entered: make(chan struct{})}
	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}
	resolved := resolvedAgent{
		ID:        config.AgentCoder,
		Model:     Model{Model: gated, CatwalkCfg: catwalkCfg},
		MaxTokens: catwalkCfg.DefaultMaxTokens,
	}

	mainDone := make(chan error, 1)
	go func() {
		_, runErr := e.sa.Run(t.Context(), SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: "main"})
		mainDone <- runErr
	}()
	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("main run never entered Stream")
	}

	e.inbox.Post(sess.ID, "<agent-notification>late</agent-notification>")
	res, err := e.sa.Run(t.Context(), SessionAgentCall{Agent: resolved, SessionID: sess.ID, noticeWake: true})
	require.NoError(t, err)
	require.Nil(t, res)
	require.Zero(t, e.sa.QueuedPrompts(sess.ID), "a wake must not queue behind a busy turn")
	require.True(t, e.inbox.Has(sess.ID), "the busy turn still owes the notice")

	close(gated.gate)
	require.NoError(t, <-mainDone)

	require.Equal(t, 1, e.wakeCount(), "a turn that ended normally with notices left wakes the session")
}

func TestManualSummaryWakesPendingNoticesAfterRelease(t *testing.T) {
	t.Parallel()
	e := newNoticeAgentEnv(t)
	id := seedSession(t, e.sa, e.env)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
		require.True(t, e.sa.IsSessionBusy(id))
		e.inbox.Post(id, "<agent-notification>done</agent-notification>")
		return streamOf([]string{"<summary>done</summary>"}, fantasy.FinishReasonStop), nil
	})
	var wakes []string
	e.sa.wakeForNotices = func(sessionID string) {
		require.False(t, e.sa.IsSessionBusy(sessionID))
		wakes = append(wakes, sessionID)
	}
	require.NoError(t, e.sa.Summarize(t.Context(), id, pricedCompactAgent(model), nil, nil))
	require.Equal(t, []string{id}, wakes)
}

func TestRun_CanceledTurnLeavesNoticesAndDoesNotWake(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	gated := &gatedStreamModel{text: "done", gate: make(chan struct{}), entered: make(chan struct{})}
	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}
	resolved := resolvedAgent{
		ID:        config.AgentCoder,
		Model:     Model{Model: gated, CatwalkCfg: catwalkCfg},
		MaxTokens: catwalkCfg.DefaultMaxTokens,
	}

	mainDone := make(chan struct{})
	go func() {
		defer close(mainDone)
		_, _ = e.sa.Run(t.Context(), SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: "main"})
	}()
	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("main run never entered Stream")
	}

	e.inbox.Post(sess.ID, "<agent-notification>pending</agent-notification>")
	e.sa.Cancel(sess.ID)
	e.sa.ClearQueue(sess.ID)
	_ = e.sa.TakeQueuedPrompts(sess.ID)
	<-mainDone

	require.True(t, e.inbox.Has(sess.ID), "cancel, clear and take must not touch the inbox")
	require.Zero(t, e.wakeCount(), "Esc is not answered by a new turn")
}

func TestRun_NoticesPendingAtTurnStartPrecedeThePrompt(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	e.inbox.Post(sess.ID, "<agent-notification>earlier</agent-notification>")

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil)

	_, err = e.sa.Run(t.Context(), SessionAgentCall{
		Agent:     largeWindowAgent(model),
		SessionID: sess.ID,
		Prompt:    "what now",
	})
	require.NoError(t, err)

	texts := e.userTexts(t, sess.ID)
	require.Len(t, texts, 2)
	require.Contains(t, texts[0], "earlier")
	require.Equal(t, "what now", texts[1])
	require.Zero(t, e.wakeCount())
}

func TestRun_NoticeArrivingMidTurnReachesTheNextStep(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	type noParams struct{}
	var posted sync.Once
	arrive := tools.NewTool("some_tool", "posts a notice", func(_ context.Context, _ noParams, _ fantasy.ToolCall) tools.Result {
		posted.Do(func() {
			e.inbox.Post(sess.ID, "<agent-notification>mid-turn</agent-notification>")
		})
		return tools.Ok("tool done")
	})

	var steps []fantasy.Call
	recordStep := func(response fantasy.StreamResponse) func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
		return func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			steps = append(steps, call)
			return response, nil
		}
	}
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(toolCallStream("call-1"))),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(toolCallStream("call-2"))),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(streamOf([]string{"saw it"}, fantasy.FinishReasonStop))),
	)

	agent := largeWindowAgent(model)
	agent.FormalTools = []fantasy.AgentTool{arrive}
	agent.ActualTools = agent.FormalTools
	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "go"})
	require.NoError(t, err)

	require.Len(t, steps, 3)
	require.Equal(t, -1, indexOfPromptText(steps[0], "mid-turn"), "the first step ran before the notice arrived")
	delivered := indexOfPromptText(steps[1], "mid-turn")
	require.NotEqual(t, -1, delivered, "the step after the notice arrived must carry it")
	require.Equal(t, delivered, indexOfPromptText(steps[2], "mid-turn"),
		"a later step must still carry the notice, at the position it was first shown")
	require.False(t, e.inbox.Has(sess.ID))
	require.Zero(t, e.wakeCount(), "a delivered notice needs no wake")
}

// toolCallStream is a step that calls some_tool under the given ID and is
// left for the agent to continue from.
func toolCallStream(id string) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallName: "some_tool", ToolCallInput: "{}"}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}
}

func TestRun_QueuedPromptFoldedIntoATurnStaysVisibleOnLaterSteps(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	e.sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "queued-followup"})

	type noParams struct{}
	step := tools.NewTool("some_tool", "does nothing", func(_ context.Context, _ noParams, _ fantasy.ToolCall) tools.Result {
		return tools.Ok("tool done")
	})

	var steps []fantasy.Call
	recordStep := func(response fantasy.StreamResponse) func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
		return func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			steps = append(steps, call)
			return response, nil
		}
	}
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(toolCallStream("call-1"))),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(toolCallStream("call-2"))),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(streamOf([]string{"done"}, fantasy.FinishReasonStop))),
	)

	agent := largeWindowAgent(model)
	agent.FormalTools = []fantasy.AgentTool{step}
	agent.ActualTools = agent.FormalTools
	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "go"})
	require.NoError(t, err)

	require.Len(t, steps, 3)
	folded := indexOfPromptText(steps[0], "queued-followup")
	require.NotEqual(t, -1, folded, "the queued prompt is folded into the first step")
	for i, call := range steps[1:] {
		require.Equal(t, folded, indexOfPromptText(call, "queued-followup"),
			"step %d must still carry the folded prompt, where the first step put it", i+1)
	}
}

// userTexts lists the text of every user-role message, in order.
func userTexts(msgs []fantasy.Message) []string {
	var texts []string
	for _, m := range msgs {
		if m.Role != fantasy.MessageRoleUser {
			continue
		}
		for _, part := range m.Content {
			if text, ok := part.(fantasy.TextPart); ok {
				texts = append(texts, text.Text)
			}
		}
	}
	return texts
}

func TestRun_QueuedPromptFoldedIntoATurnReplaysIdentically(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	e.sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "queued-followup"})

	var steps []fantasy.Call
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			steps = append(steps, call)
			return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
		})

	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: largeWindowAgent(model), SessionID: sess.ID, Prompt: "go"})
	require.NoError(t, err)
	require.Len(t, steps, 1)

	stored, err := e.env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	history, _ := e.sa.preparePrompt(stored, true)

	sent := userTexts(steps[0].Prompt)
	require.Equal(t, []string{"go", reminder.Wrap(foldedPromptStatement), "queued-followup"}, sent,
		"the statement is its own reminder, ahead of the user's untouched text")
	replayed := userTexts(history)
	require.GreaterOrEqual(t, len(replayed), len(sent))
	require.Equal(t, sent, replayed[:len(sent)],
		"the next turn must replay exactly what this turn sent, or the provider's prompt cache misses from the folded prompt onward")
}

func TestRun_PromptQueuedDuringAToolCallReplaysIdentically(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	type noParams struct{}
	step := tools.NewTool("some_tool", "does nothing", func(_ context.Context, _ noParams, _ fantasy.ToolCall) tools.Result {
		e.sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "mid-followup"})
		return tools.Ok("tool done")
	})

	var steps []fantasy.Call
	recordStep := func(response fantasy.StreamResponse) func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
		return func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			steps = append(steps, call)
			return response, nil
		}
	}
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(toolCallStream("call-1"))),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			DoAndReturn(recordStep(streamOf([]string{"done"}, fantasy.FinishReasonStop))),
	)

	agent := largeWindowAgent(model)
	agent.FormalTools = []fantasy.AgentTool{step}
	agent.ActualTools = agent.FormalTools
	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "go"})
	require.NoError(t, err)
	require.Len(t, steps, 2)

	sent := steps[1].Prompt
	require.Equal(t, []string{"go", reminder.Wrap(foldedPromptStatement), "mid-followup"}, userTexts(sent))

	stored, err := e.env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	history, _ := e.sa.preparePrompt(stored, true)

	roles := func(msgs []fantasy.Message) []fantasy.MessageRole {
		var out []fantasy.MessageRole
		for _, m := range msgs {
			if m.Role != fantasy.MessageRoleSystem {
				out = append(out, m.Role)
			}
		}
		return out
	}
	sentRoles := roles(sent)
	require.Equal(t, sentRoles, roles(history)[:len(sentRoles)],
		"the folded prompt must sit after the tool results in the replay, as it did when sent")
	require.Equal(t, userTexts(sent), userTexts(history)[:len(userTexts(sent))])
}

// indexOfPromptText returns the index of the first prompt message with a
// text part containing needle, or -1.
func indexOfPromptText(call fantasy.Call, needle string) int {
	for i, m := range call.Prompt {
		for _, part := range m.Content {
			if text, ok := part.(fantasy.TextPart); ok && strings.Contains(text.Text, needle) {
				return i
			}
		}
	}
	return -1
}
