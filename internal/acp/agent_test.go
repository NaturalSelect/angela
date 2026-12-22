package acp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/workspace"
)

type harness struct {
	ws     *fakeWorkspace
	client *fakeClient
	agent  *Agent
	opened []ClientCaps
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{ws: newFakeWorkspace(), client: &fakeClient{}}
	h.agent = NewAgent(t.Context(), h.client, func(_ context.Context, _ string, caps ClientCaps) (Workspace, error) {
		h.opened = append(h.opened, caps)
		return h.ws, nil
	})
	t.Cleanup(h.agent.Close)
	return h
}

func (h *harness) newSession(t *testing.T) string {
	t.Helper()
	resp, err := h.agent.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd})
	require.NoError(t, err)
	return resp.SessionID
}

func (h *harness) publishMessage(m message.Message) {
	h.ws.publish(pubsub.Event[message.Message]{Type: pubsub.UpdatedEvent, Payload: m})
}

func (h *harness) submissions() <-chan submittedRun {
	runs := make(chan submittedRun, 2)
	h.ws.submit = func(r submittedRun) error {
		runs <- r
		return nil
	}
	return runs
}

type runFunc = func(ctx context.Context, sessionID, prompt string, atts []message.Attachment) error

func (h *harness) completeWith(rc notify.RunComplete) {
	h.ws.submit = func(r submittedRun) error {
		r.finish(rc)
		return nil
	}
}

func (h *harness) answerWith(text string) runFunc {
	return func(ctx context.Context, sessionID, _ string, _ []message.Attachment) error {
		m := assistantMsg("a1", message.TextContent{Text: text}, message.Finish{Reason: message.FinishReasonEndTurn})
		m.SessionID = sessionID
		h.ws.setMessages(sessionID, m)
		h.publishMessage(m)
		return nil
	}
}

type promptResult struct {
	resp protocol.PromptResponse
	err  error
}

func (h *harness) promptAsync(t *testing.T, sessionID string) <-chan promptResult {
	t.Helper()
	ch := make(chan promptResult, 1)
	go func() {
		resp, err := h.agent.Prompt(t.Context(), textPrompt(sessionID, "go"))
		ch <- promptResult{resp: resp, err: err}
	}()
	return ch
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for response")
		var zero T
		return zero
	}
}

func textPrompt(sessionID, text string) protocol.PromptRequest {
	return protocol.PromptRequest{SessionID: sessionID, Prompt: []protocol.ContentBlock{protocol.TextBlock{Text: text}}}
}

func requireCode(t *testing.T, err error, code protocol.ErrorCode) {
	t.Helper()
	var perr protocol.Error
	require.ErrorAs(t, err, &perr)
	require.Equal(t, code, perr.Code, perr.Message)
}

// agentWithoutProvider returns an agent whose first failures workspace opens
// fail the way the real one does when no provider is configured, and which
// then succeeds. The counter is the number of opens so far.
func agentWithoutProvider(t *testing.T, failures int64) (*Agent, *atomic.Int64) {
	t.Helper()
	var opens atomic.Int64
	ws := newFakeWorkspace()
	a := NewAgent(t.Context(), &fakeClient{}, func(context.Context, string, ClientCaps) (Workspace, error) {
		if opens.Add(1) <= failures {
			return nil, fmt.Errorf("open: %w", workspace.ErrAgentNotInitialized)
		}
		return ws, nil
	})
	t.Cleanup(a.Close)
	return a, &opens
}

func TestInitialize(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	resp, err := h.agent.Initialize(t.Context(), protocol.InitializeRequest{ProtocolVersion: 1, ElicitationForm: true})
	require.NoError(t, err)
	require.Equal(t, 1, resp.ProtocolVersion)
	require.Equal(t, "angela", resp.AgentName)
	require.True(t, resp.LoadSession)
	require.True(t, resp.ResumeSession)
	require.True(t, resp.ListSessions)
	require.True(t, resp.DeleteSessions)
	require.True(t, resp.CloseSession)
	require.True(t, resp.PromptImage)
	require.True(t, resp.PromptEmbeddedContext)
	require.True(t, resp.MCPHTTP)
	require.True(t, resp.MCPSSE)

	h.newSession(t)
	require.Equal(t, []ClientCaps{{Elicitation: true}}, h.opened)
}

func TestNewSession(t *testing.T) {
	t.Parallel()

	t.Run("builds the workspace once and registers the session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)

		first, err := h.agent.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd})
		require.NoError(t, err)
		require.NotEmpty(t, first.SessionID)
		require.NotEmpty(t, first.ConfigOptions)

		second, err := h.agent.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd + "/"})
		require.NoError(t, err)
		require.NotEqual(t, first.SessionID, second.SessionID)

		require.Len(t, h.opened, 1)
		require.Equal(t, []string{first.SessionID, second.SessionID}, h.agent.reg.ids())
	})

	t.Run("relative cwd", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		_, err := h.agent.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: "proj"})
		requireCode(t, err, protocol.CodeInvalidParams)
		require.Empty(t, h.opened)
	})

	t.Run("a second project is refused", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.newSession(t)
		_, err := h.agent.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: filepath.Join(filepath.Dir(testCwd), "other")})
		requireCode(t, err, protocol.CodeInvalidParams)
	})

	t.Run("no provider configured", func(t *testing.T) {
		t.Parallel()
		a, _ := agentWithoutProvider(t, 1)
		_, err := a.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd})
		requireCode(t, err, protocol.CodeInternal)
		require.ErrorContains(t, err, "no LLM provider is configured")
		require.Empty(t, a.reg.ids())
	})

	t.Run("a provider set up later is picked up without a restart", func(t *testing.T) {
		t.Parallel()
		a, opens := agentWithoutProvider(t, 1)
		_, err := a.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd})
		requireCode(t, err, protocol.CodeInternal)
		ws, cwd := a.current()
		require.Nil(t, ws, "a failed open must not be remembered")
		require.Empty(t, cwd)

		resp, err := a.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd})
		require.NoError(t, err)
		require.NotEmpty(t, resp.SessionID)
		require.EqualValues(t, 2, opens.Load(), "the second request opens the workspace again")
	})

	t.Run("load and resume are refused too", func(t *testing.T) {
		t.Parallel()
		a, _ := agentWithoutProvider(t, 2)
		_, err := a.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: "old", Cwd: testCwd})
		requireCode(t, err, protocol.CodeInternal)
		require.ErrorContains(t, err, "no LLM provider is configured")
		_, err = a.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "old", Cwd: testCwd})
		requireCode(t, err, protocol.CodeInternal)
		require.ErrorContains(t, err, "no LLM provider is configured")
		ws, _ := a.current()
		require.Nil(t, ws)
	})

	t.Run("workspace cannot be opened", func(t *testing.T) {
		t.Parallel()
		a := NewAgent(t.Context(), &fakeClient{}, func(context.Context, string, ClientCaps) (Workspace, error) {
			return nil, errors.New("database locked")
		})
		t.Cleanup(a.Close)
		_, err := a.NewSession(t.Context(), protocol.NewSessionRequest{Cwd: testCwd})
		requireCode(t, err, protocol.CodeInternal)
	})
}

func TestLoadSession(t *testing.T) {
	t.Parallel()

	t.Run("replays history, then continues from where it stopped", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		user := message.Message{ID: "u1", SessionID: "old", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "fix it"}}}
		reply := assistantMsg("a1", message.TextContent{Text: "done"}, message.Finish{Reason: message.FinishReasonEndTurn})
		reply.SessionID = "old"
		h.ws.addSession(session.Session{ID: "old", Title: "Fix bug"})
		h.ws.setMessages("old", user, reply)

		resp, err := h.agent.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: "old", Cwd: testCwd})
		require.NoError(t, err)
		require.NotEmpty(t, resp.ConfigOptions)

		replay := []protocol.SessionUpdate{
			userChunk("u1", protocol.TextBlock{Text: "fix it"}),
			answer("a1", "done"),
			protocol.SessionInfoUpdate{Title: new("Fix bug")},
			protocol.Plan{Entries: []protocol.PlanEntry{}},
			protocol.AvailableCommandsUpdate{Commands: builtinAdverts},
		}
		require.Equal(t, replay, h.client.updates("old"))

		extended := assistantMsg("a1", message.TextContent{Text: "done!"}, message.Finish{Reason: message.FinishReasonEndTurn})
		extended.SessionID = "old"
		h.publishMessage(extended)
		eventually(t, func() bool { return len(h.client.updates("old")) == len(replay)+1 })
		require.Equal(t, answer("a1", "!"), h.client.updates("old")[len(replay)])
	})

	t.Run("unknown session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		_, err := h.agent.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: "nope", Cwd: testCwd})
		requireCode(t, err, protocol.CodeNotFound)
	})

	t.Run("sub-agent session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.addSession(session.Session{ID: "child", ParentSessionID: "root"})
		_, err := h.agent.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: "child", Cwd: testCwd})
		requireCode(t, err, protocol.CodeInvalidParams)
	})

	t.Run("running session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.addSession(session.Session{ID: "busy"})
		h.ws.busy["busy"] = true
		_, err := h.agent.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: "busy", Cwd: testCwd})
		requireCode(t, err, protocol.CodeInvalidParams)
	})
}

func TestResumeSession(t *testing.T) {
	t.Parallel()

	t.Run("sends the session state but not the history", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		user := message.Message{ID: "u1", SessionID: "old", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "fix it"}}}
		reply := assistantMsg("a1", message.TextContent{Text: "done"}, message.Finish{Reason: message.FinishReasonEndTurn})
		reply.SessionID = "old"
		h.ws.addSession(session.Session{ID: "old", Title: "Fix bug"})
		h.ws.setMessages("old", user, reply)

		resp, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "old", Cwd: testCwd})
		require.NoError(t, err)
		require.NotEmpty(t, resp.ConfigOptions)

		require.Equal(t, []protocol.SessionUpdate{
			protocol.SessionInfoUpdate{Title: new("Fix bug")},
			protocol.Plan{Entries: []protocol.PlanEntry{}},
			protocol.AvailableCommandsUpdate{Commands: builtinAdverts},
		}, h.client.updates("old"))
	})

	t.Run("later changes to an old message are sent as new text only", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		reply := assistantMsg("a1", message.TextContent{Text: "done"}, message.Finish{Reason: message.FinishReasonEndTurn})
		reply.SessionID = "old"
		h.ws.addSession(session.Session{ID: "old", Title: "Fix bug"})
		h.ws.setMessages("old", reply)

		_, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "old", Cwd: testCwd})
		require.NoError(t, err)
		before := len(h.client.updates("old"))

		// NOTE: The pump must treat the resumed message as already sent. If
		// it did not, it would resend "done" in full and the editor would
		// show the answer twice.
		extended := assistantMsg("a1", message.TextContent{Text: "done!"}, message.Finish{Reason: message.FinishReasonEndTurn})
		extended.SessionID = "old"
		h.publishMessage(extended)
		eventually(t, func() bool { return len(h.client.updates("old")) == before+1 })
		require.Equal(t, answer("a1", "!"), h.client.updates("old")[before])
	})

	t.Run("the session accepts a prompt afterwards", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.addSession(session.Session{ID: "old", Title: "Fix bug"})
		h.completeWith(notify.RunComplete{})

		_, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "old", Cwd: testCwd})
		require.NoError(t, err)

		got, err := h.agent.Prompt(t.Context(), textPrompt("old", "go on"))
		require.NoError(t, err)
		require.Equal(t, protocol.StopReasonEndTurn, got.StopReason)
	})

	t.Run("unknown session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		_, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "nope", Cwd: testCwd})
		requireCode(t, err, protocol.CodeNotFound)
	})

	t.Run("sub-agent session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.addSession(session.Session{ID: "child", ParentSessionID: "root"})
		_, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "child", Cwd: testCwd})
		requireCode(t, err, protocol.CodeInvalidParams)
	})

	t.Run("running session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.addSession(session.Session{ID: "busy"})
		h.ws.busy["busy"] = true
		_, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: "busy", Cwd: testCwd})
		requireCode(t, err, protocol.CodeInvalidParams)
	})
}

func TestListSessions(t *testing.T) {
	t.Parallel()

	t.Run("nothing before a project is open", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		resp, err := h.agent.ListSessions(t.Context(), protocol.ListSessionsRequest{})
		require.NoError(t, err)
		require.Empty(t, resp.Sessions)
		require.Empty(t, h.opened)
	})

	t.Run("opens the project named by the request", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.listSessionSummaryPage = func(_ context.Context, after session.PageCursor, limit int) (session.SummaryPage, error) {
			require.Zero(t, after)
			require.Equal(t, 50, limit)
			return session.SummaryPage{Sessions: []session.Summary{{ID: "x", Title: "Existing", UpdatedAt: 1700000000}}}, nil
		}
		resp, err := h.agent.ListSessions(t.Context(), protocol.ListSessionsRequest{Cwd: testCwd})
		require.NoError(t, err)
		require.Equal(t, []protocol.SessionInfo{{
			SessionID: "x", Cwd: testCwd, Title: "Existing", UpdatedAt: time.Unix(1700000000, 0),
		}}, resp.Sessions)
	})

	t.Run("pages chain through the cursor", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		dir := t.TempDir()
		conn, err := db.Connect(t.Context(), dir)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Release(dir)) })
		ws := workspace.NewAppWorkspace(&app.App{Sessions: session.NewService(db.New(conn), conn)}, nil)
		h.ws.listSessionSummaryPage = ws.ListSessionSummaryPage

		// NOTE: Both page boundaries fall inside a single second.
		for i := 119; i >= 0; i-- {
			_, err := conn.ExecContext(t.Context(), `INSERT INTO sessions (id, title, updated_at, created_at)
				VALUES (?, 'Existing', 10, 10)`, fmt.Sprintf("s-%03d", i))
			require.NoError(t, err)
		}

		req := protocol.ListSessionsRequest{Cwd: testCwd}
		for page, size := range []int{50, 50, 20} {
			resp, err := h.agent.ListSessions(t.Context(), req)
			require.NoError(t, err)
			require.Len(t, resp.Sessions, size)
			for i, s := range resp.Sessions {
				require.Equal(t, fmt.Sprintf("s-%03d", page*50+i), s.SessionID)
			}
			if page < 2 {
				last := resp.Sessions[size-1].SessionID
				require.Equal(t, encodeCursor(10, last), resp.NextCursor)
				require.NoError(t, ws.DeleteSession(t.Context(), last))
			}
			req = protocol.ListSessionsRequest{Cursor: resp.NextCursor}
		}
		require.Empty(t, req.Cursor)
	})

	t.Run("query error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.ws.listSessionSummaryPage = func(context.Context, session.PageCursor, int) (session.SummaryPage, error) {
			return session.SummaryPage{}, errors.New("query failed")
		}
		_, err := h.agent.ListSessions(t.Context(), protocol.ListSessionsRequest{Cwd: testCwd})
		requireCode(t, err, protocol.CodeInternal)
		require.ErrorContains(t, err, "list sessions: query failed")
	})
}

func TestDeleteSession(t *testing.T) {
	t.Parallel()

	t.Run("removes the session and forgets it", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		require.NoError(t, h.agent.DeleteSession(t.Context(), protocol.DeleteSessionRequest{SessionID: sid}))
		require.Equal(t, []string{sid}, h.ws.deleted)

		_, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))
		requireCode(t, err, protocol.CodeNotFound)
	})

	t.Run("a session that is already gone is not an error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.newSession(t)
		require.NoError(t, h.agent.DeleteSession(t.Context(), protocol.DeleteSessionRequest{SessionID: "ghost"}))
		require.Empty(t, h.ws.deleted)
	})

	t.Run("running session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		h.ws.busy[sid] = true
		err := h.agent.DeleteSession(t.Context(), protocol.DeleteSessionRequest{SessionID: sid})
		requireCode(t, err, protocol.CodeInvalidParams)
		require.Empty(t, h.ws.deleted)
	})

	t.Run("before a project is open", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		err := h.agent.DeleteSession(t.Context(), protocol.DeleteSessionRequest{SessionID: "x"})
		requireCode(t, err, protocol.CodeInvalidParams)
	})
}

func TestCloseSession(t *testing.T) {
	t.Parallel()

	t.Run("ends the running turn at once and forgets the session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		h.ws.run = func(context.Context, string, string, []message.Attachment) error {
			close(started)
			<-release
			return nil
		}

		result := h.promptAsync(t, sid)
		<-started
		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: sid}))

		// NOTE: The default grace period is far longer than await waits, so
		// this passes only if close ends the turn itself.
		got := await(t, result)
		require.NoError(t, got.err)
		require.Equal(t, protocol.StopReasonCancelled, got.resp.StopReason)

		h.ws.snapshot(func() {
			require.Equal(t, []string{sid}, h.ws.cancelled)
			require.Equal(t, []string{sid}, h.ws.queueCleared)
		})
		require.Empty(t, h.agent.reg.ids())

		_, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))
		requireCode(t, err, protocol.CodeNotFound)
	})

	t.Run("keeps the stored session so it can be resumed", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: sid}))
		h.ws.snapshot(func() { require.Empty(t, h.ws.deleted) })

		_, err := h.ws.GetSession(t.Context(), sid)
		require.NoError(t, err)
		_, err = h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: sid, Cwd: testCwd})
		require.NoError(t, err)
		require.Equal(t, []string{sid}, h.agent.reg.ids())
	})

	t.Run("leaves other sessions alone", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		first := h.newSession(t)
		second := h.newSession(t)

		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: first}))
		require.Equal(t, []string{second}, h.agent.reg.ids())
		h.ws.snapshot(func() { require.Equal(t, []string{first}, h.ws.cancelled) })
	})

	t.Run("a session that is already closed is not an error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: sid}))
		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: sid}))
		h.ws.snapshot(func() { require.Equal(t, []string{sid}, h.ws.cancelled) })
	})

	t.Run("unknown session is not an error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: "ghost"}))
		require.Equal(t, []string{sid}, h.agent.reg.ids())
		h.ws.snapshot(func() {
			require.Empty(t, h.ws.cancelled)
			require.Empty(t, h.ws.queueCleared)
		})
	})

	t.Run("before a project is open", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		require.NoError(t, h.agent.CloseSession(t.Context(), protocol.CloseSessionRequest{SessionID: "x"}))
	})
}

func TestActiveAgentReusedUntilSelectionOrConfigChanges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	var lookups atomic.Int32
	h.ws.onActive = func() { lookups.Add(1) }
	h.ws.cfg = twoProviders()
	h.ws.active = activeOn("openai", "gpt-5", providerModel("gpt-5", "GPT-5"))
	h.ws.active.CatwalkCfg.ContextWindow = 1000
	sess := session.Session{ID: "old", Title: "Old"}
	h.ws.addSession(sess)
	_, err := h.agent.ResumeSession(ctx, protocol.ResumeSessionRequest{SessionID: sess.ID, Cwd: testCwd})
	require.NoError(t, err)
	publish := func() { h.ws.publish(pubsub.Event[session.Session]{Type: pubsub.UpdatedEvent, Payload: sess}) }
	for range 32 {
		publish()
	}
	_, err = h.agent.Prompt(ctx, textPrompt(sess.ID, "hi"))
	require.NoError(t, err)
	require.EqualValues(t, 1, lookups.Load())

	h.ws.snapshot(func() {
		h.ws.active = activeOn("anthropic", "sonnet", providerModel("sonnet", "Sonnet"))
		h.ws.active.CatwalkCfg.ContextWindow = 2000
	})
	resp, err := h.agent.SetConfigOption(ctx, protocol.SetConfigOptionRequest{SessionID: sess.ID, ConfigID: optModel, Value: modelValue("anthropic", "sonnet")})
	require.NoError(t, err)
	require.Equal(t, modelValue("anthropic", "sonnet"), requireOption(t, resp.ConfigOptions, optModel).CurrentValue)
	checkWindow := func(size int64) {
		publish()
		eventually(t, func() bool {
			for _, u := range h.client.updates(sess.ID) {
				if usage, ok := u.(protocol.UsageUpdate); ok && usage.Size == size {
					return true
				}
			}
			return false
		})
	}
	checkWindow(2000)
	require.EqualValues(t, 1, lookups.Load())
	h.ws.snapshot(func() { h.ws.active.CatwalkCfg.ContextWindow = 3000 })
	h.ws.publish(pubsub.Event[skills.Event]{})
	checkWindow(3000)
	h.ws.snapshot(func() { h.ws.active.CatwalkCfg.ContextWindow = 4000 })
	sess.ActiveAgent.Agent = "different"
	checkWindow(4000)
	require.EqualValues(t, 3, lookups.Load())
}

func TestActiveAgentRetriesFailedResolution(t *testing.T) {
	t.Parallel()
	ws := newFakeWorkspace()
	s := newLiveSession("session")
	ws.activeErr = errors.New("model unavailable")
	require.Zero(t, s.activeAgent(t.Context(), ws))
	ws.activeErr = nil
	ws.active.CatwalkCfg.SupportsImages = true
	require.True(t, s.activeAgent(t.Context(), ws).CatwalkCfg.SupportsImages)
}

func TestActiveAgentInvalidationDuringResolution(t *testing.T) {
	t.Parallel()
	ws := newFakeWorkspace()
	reg := newRegistry()
	s := reg.add("session")
	ws.active.AgentID = "old"
	ws.onActive = func() {
		ws.onActive = nil
		ws.active.AgentID = "new"
		reg.invalidateAgents()
	}
	s.activeAgent(t.Context(), ws)
	require.Equal(t, "new", s.activeAgent(t.Context(), ws).AgentID)
	ws.cfg = twoProviders()
	ws.active.AgentID = "reloaded"
	require.Equal(t, "reloaded", s.activeAgent(t.Context(), ws).AgentID)
}

func TestSetConfigOption(t *testing.T) {
	t.Parallel()

	newConfigured := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(t)
		h.ws.cfg = twoProviders()
		h.ws.active = activeOn("openai", "gpt-5", providerModel("gpt-5", "GPT-5"))
		return h
	}

	t.Run("unknown session", func(t *testing.T) {
		t.Parallel()
		h := newConfigured(t)
		h.newSession(t)
		_, err := h.agent.SetConfigOption(t.Context(), protocol.SetConfigOptionRequest{SessionID: "nope", ConfigID: optMode, Value: "yolo"})
		requireCode(t, err, protocol.CodeNotFound)
	})

	t.Run("mode change reaches the other sessions", func(t *testing.T) {
		t.Parallel()
		h := newConfigured(t)
		first, second := h.newSession(t), h.newSession(t)

		resp, err := h.agent.SetConfigOption(t.Context(), protocol.SetConfigOptionRequest{
			SessionID: first, ConfigID: optMode, Value: permission.ModeYolo.String(),
		})
		require.NoError(t, err)
		require.Equal(t, permission.ModeYolo, h.ws.PermissionMode())
		require.Equal(t, permission.ModeYolo.String(), requireOption(t, resp.ConfigOptions, optMode).CurrentValue)

		require.Empty(t, h.client.updates(first), "the requester learns from the response")
		updates := h.client.updates(second)
		require.Len(t, updates, 1)
		pushed, ok := updates[0].(protocol.ConfigOptionUpdate)
		require.True(t, ok)
		require.Equal(t, permission.ModeYolo.String(), requireOption(t, pushed.ConfigOptions, optMode).CurrentValue)
	})

	t.Run("invalid mode leaves the mode alone", func(t *testing.T) {
		t.Parallel()
		h := newConfigured(t)
		sid := h.newSession(t)
		_, err := h.agent.SetConfigOption(t.Context(), protocol.SetConfigOptionRequest{SessionID: sid, ConfigID: optMode, Value: "reckless"})
		requireCode(t, err, protocol.CodeInvalidParams)
		require.Equal(t, permission.ModeManual, h.ws.PermissionMode())
	})

	t.Run("model change edits the active agent", func(t *testing.T) {
		t.Parallel()
		h := newConfigured(t)
		sid := h.newSession(t)
		_, err := h.agent.SetConfigOption(t.Context(), protocol.SetConfigOptionRequest{
			SessionID: sid, ConfigID: optModel, Value: modelValue("anthropic", "sonnet"),
		})
		require.NoError(t, err)
		require.Equal(t, []config.ActiveAgentEdit{
			{Model: &config.SelectedModel{Provider: "anthropic", Model: "sonnet"}},
		}, h.ws.edits)
	})

	t.Run("an unavailable choice is the caller's mistake", func(t *testing.T) {
		t.Parallel()
		h := newConfigured(t)
		sid := h.newSession(t)
		h.ws.editErr = fmt.Errorf("switch: %w", agent.ErrVariantNotAvailable)
		_, err := h.agent.SetConfigOption(t.Context(), protocol.SetConfigOptionRequest{
			SessionID: sid, ConfigID: optModel, Value: modelValue("anthropic", "sonnet"),
		})
		requireCode(t, err, protocol.CodeInvalidParams)
	})

	t.Run("other failures are internal", func(t *testing.T) {
		t.Parallel()
		h := newConfigured(t)
		sid := h.newSession(t)
		h.ws.editErr = errors.New("disk full")
		_, err := h.agent.SetConfigOption(t.Context(), protocol.SetConfigOptionRequest{
			SessionID: sid, ConfigID: optModel, Value: modelValue("anthropic", "sonnet"),
		})
		requireCode(t, err, protocol.CodeInternal)
	})
}

func TestQueuedPromptCompletesWithoutBroadcast(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	sid := h.newSession(t)
	runs := h.submissions()
	first := h.promptAsync(t, sid)
	running := await(t, runs)
	second := h.promptAsync(t, sid)
	queued := await(t, runs)
	require.NotEmpty(t, running.runID)
	require.NotEqual(t, running.runID, queued.runID)

	running.finish(notify.RunComplete{Truncated: true})
	r := await(t, first)
	require.NoError(t, r.err)
	require.Equal(t, protocol.StopReasonMaxTokens, r.resp.StopReason)

	m := assistantMsg("queued-answer", message.TextContent{Text: "filtered"}, message.Finish{Reason: message.FinishReasonContentFilter})
	m.SessionID = sid
	h.ws.setMessages(sid, m)
	queued.result <- agent.RunResult{
		RunComplete:  notify.RunComplete{SessionID: sid, RunID: queued.runID, MessageID: m.ID},
		FinishReason: m.FinishReason(),
	}
	close(queued.result)
	r = await(t, second)
	require.NoError(t, r.err)
	require.Equal(t, protocol.StopReasonRefusal, r.resp.StopReason)
	require.Equal(t, []protocol.SessionUpdate{answer("queued-answer", "filtered")}, h.client.updates(sid))
}

func TestPrompt(t *testing.T) {
	t.Parallel()

	t.Run("updates arrive before the response", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		h.ws.run = h.answerWith("hello")

		resp, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))
		require.NoError(t, err)
		require.Equal(t, protocol.StopReasonEndTurn, resp.StopReason)
		require.Equal(t, []protocol.SessionUpdate{answer("a1", "hello")}, h.client.updates(sid))
	})

	t.Run("a message event that was lost is recovered from the database", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		h.ws.run = func(ctx context.Context, sessionID, _ string, _ []message.Attachment) error {
			m := assistantMsg("a1", message.TextContent{Text: "recovered"}, message.Finish{Reason: message.FinishReasonEndTurn})
			m.SessionID = sessionID
			h.ws.setMessages(sessionID, m)
			return nil
		}

		resp, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))
		require.NoError(t, err)
		require.Equal(t, protocol.StopReasonEndTurn, resp.StopReason)
		require.Equal(t, []protocol.SessionUpdate{answer("a1", "recovered")}, h.client.updates(sid))

		for _, text := range []string{"rec", "recov"} {
			late := assistantMsg("a1", message.TextContent{Text: text})
			late.SessionID = sid
			h.publishMessage(late)
		}
		barrier := assistantMsg("a2", message.TextContent{Text: "next"})
		barrier.SessionID = sid
		h.publishMessage(barrier)
		eventually(t, func() bool {
			return slices.Contains(h.client.updates(sid), answer("a2", "next"))
		})
		require.Equal(t, []protocol.SessionUpdate{answer("a1", "recovered"), answer("a2", "next")}, h.client.updates(sid))
	})

	t.Run("a completion broadcast cannot end the submitting prompt", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		runs := h.submissions()
		response := h.promptAsync(t, sid)
		r := await(t, runs)
		h.ws.publish(pubsub.Event[notify.RunComplete]{Payload: notify.RunComplete{SessionID: sid, RunID: r.runID, Cancelled: true}})
		m := assistantMsg("barrier", message.TextContent{Text: "received"})
		m.SessionID = sid
		h.publishMessage(m)
		eventually(t, func() bool { return len(h.client.updates(sid)) == 1 })
		r.finish(notify.RunComplete{})
		got := await(t, response)
		require.NoError(t, got.err)
		require.Equal(t, protocol.StopReasonEndTurn, got.resp.StopReason)
	})

	t.Run("run outcomes map to stop reasons", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			rc     notify.RunComplete
			want   protocol.StopReason
			failed bool
		}{
			{name: "cancelled", rc: notify.RunComplete{Cancelled: true}, want: protocol.StopReasonCancelled},
			{name: "truncated", rc: notify.RunComplete{Truncated: true}, want: protocol.StopReasonMaxTokens},
			{name: "error", rc: notify.RunComplete{Error: "provider exploded"}, failed: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				sid := h.newSession(t)
				h.completeWith(tt.rc)
				resp, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))

				// NOTE: Only a failed run leaves its queue behind. A cancel
				// already cleared it inside the agent.
				var wantCleared []string
				if tt.failed {
					wantCleared = []string{sid}
				}
				h.ws.snapshot(func() { require.Equal(t, wantCleared, h.ws.queueCleared) })

				if tt.failed {
					requireCode(t, err, protocol.CodeInternal)
					require.ErrorContains(t, err, tt.rc.Error)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tt.want, resp.StopReason)
			})
		}
	})

	t.Run("a prompt queued behind a run that fails is ended, not left waiting", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		runs := h.submissions()
		first := h.promptAsync(t, sid)
		running := await(t, runs)
		second := h.promptAsync(t, sid)
		pending := await(t, runs)
		h.ws.onClearQueue = func(string) { pending.finish(notify.RunComplete{Cancelled: true}) }
		running.finish(notify.RunComplete{Error: "provider exploded"})

		failed := await(t, first)
		requireCode(t, failed.err, protocol.CodeInternal)
		require.ErrorContains(t, failed.err, "provider exploded")

		queued := await(t, second)
		require.NoError(t, queued.err)
		require.Equal(t, protocol.StopReasonCancelled, queued.resp.StopReason)
		h.ws.snapshot(func() { require.Equal(t, []string{sid}, h.ws.queueCleared) })
	})

	t.Run("a run that fails before it can report returns its error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		h.ws.run = func(context.Context, string, string, []message.Attachment) error { return errors.New("no model") }
		_, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))
		requireCode(t, err, protocol.CodeInternal)
		require.ErrorContains(t, err, "no model")
		h.ws.snapshot(func() { require.Empty(t, h.ws.queueCleared) })
	})

	t.Run("a blocked editor cannot hold a completed turn past the grace period", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.agent.completionGrace = 20 * time.Millisecond
		sid := h.newSession(t)
		m := assistantMsg("a1", message.TextContent{Text: "partial"})
		m.SessionID = sid
		h.ws.setMessages(sid, m)
		h.completeWith(notify.RunComplete{MessageID: m.ID, Truncated: true})
		h.client.mu.Lock()
		defer h.client.mu.Unlock()
		got := await(t, h.promptAsync(t, sid))
		require.NoError(t, got.err)
		require.Equal(t, protocol.StopReasonMaxTokens, got.resp.StopReason)
	})

	t.Run("a rejected submission leaves the queue untouched", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		h.ws.submit = func(submittedRun) error { return errors.New("not accepted") }
		_, err := h.agent.Prompt(t.Context(), textPrompt(sid, "hi"))
		requireCode(t, err, protocol.CodeInternal)
		require.ErrorContains(t, err, "not accepted")
		h.ws.snapshot(func() { require.Empty(t, h.ws.queueCleared) })
	})

	t.Run("unknown session", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.newSession(t)
		_, err := h.agent.Prompt(t.Context(), textPrompt("nope", "hi"))
		requireCode(t, err, protocol.CodeNotFound)
	})

	t.Run("empty prompt never starts a run", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)
		started := false
		h.ws.run = func(context.Context, string, string, []message.Attachment) error {
			started = true
			return nil
		}
		_, err := h.agent.Prompt(t.Context(), textPrompt(sid, "  "))
		requireCode(t, err, protocol.CodeInvalidParams)
		require.False(t, started)
	})
}

func TestCancel(t *testing.T) {
	t.Parallel()

	t.Run("ends the turn as cancelled when the run does not report back", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.agent.completionGrace = 20 * time.Millisecond
		sid := h.newSession(t)

		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		h.ws.run = func(context.Context, string, string, []message.Attachment) error {
			close(started)
			<-release
			return nil
		}

		result := h.promptAsync(t, sid)
		<-started
		require.NoError(t, h.agent.Cancel(t.Context(), protocol.CancelRequest{SessionID: sid}))

		got := await(t, result)
		require.NoError(t, got.err)
		require.Equal(t, protocol.StopReasonCancelled, got.resp.StopReason)
		h.ws.snapshot(func() { require.Equal(t, []string{sid}, h.ws.cancelled) })
	})

	t.Run("the real completion wins over the grace period", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		runs := h.submissions()
		result := h.promptAsync(t, sid)
		r := await(t, runs)
		require.NoError(t, h.agent.Cancel(t.Context(), protocol.CancelRequest{SessionID: sid}))
		r.finish(notify.RunComplete{Truncated: true})

		got := await(t, result)
		require.NoError(t, got.err)
		require.Equal(t, protocol.StopReasonMaxTokens, got.resp.StopReason)
	})

	t.Run("unknown session is not an error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.newSession(t)
		require.NoError(t, h.agent.Cancel(t.Context(), protocol.CancelRequest{SessionID: "nope"}))
		h.ws.snapshot(func() { require.Empty(t, h.ws.cancelled) })
	})

	t.Run("a cancel is only recorded once the run holds its reservation", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.agent.completionGrace = 20 * time.Millisecond
		sid := h.newSession(t)

		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		h.ws.run = func(context.Context, string, string, []message.Attachment) error {
			close(started)
			<-release
			return nil
		}

		result := h.promptAsync(t, sid)
		<-started
		require.NoError(t, h.agent.Cancel(t.Context(), protocol.CancelRequest{SessionID: sid}))
		await(t, result)

		h.ws.snapshot(func() {
			require.Equal(t, []string{"begin", "run", "cancel"}, h.ws.trace,
				"the reservation must exist before the run starts, or an early cancel is dropped")
		})
	})

	t.Run("a cancel while the prompt is still being set up finds the reservation", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		sid := h.newSession(t)

		h.agent.reg.invalidateAgents()
		inSetup := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		h.ws.snapshot(func() {
			h.ws.onActive = func() {
				once.Do(func() {
					close(inSetup)
					<-release
				})
			}
		})
		h.completeWith(notify.RunComplete{Cancelled: true})

		result := h.promptAsync(t, sid)
		<-inSetup
		require.NoError(t, h.agent.Cancel(t.Context(), protocol.CancelRequest{SessionID: sid}))
		close(release)

		got := await(t, result)
		require.NoError(t, got.err)
		require.Equal(t, protocol.StopReasonCancelled, got.resp.StopReason)
		h.ws.snapshot(func() {
			require.Equal(t, []string{"begin", "cancel", "run"}, h.ws.trace,
				"a cancel during setup must land on a held reservation, or the run starts as if it never came")
		})
	})
}

func TestClose(t *testing.T) {
	t.Parallel()

	t.Run("shuts the workspace down", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.newSession(t)
		h.agent.Close()
		h.ws.snapshot(func() { require.Equal(t, 1, h.ws.shutdowns) })
	})

	t.Run("without a workspace", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		require.NotPanics(t, h.agent.Close)
	})
}
