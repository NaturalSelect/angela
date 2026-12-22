package acp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func historyReplies(sid string, n int) []message.Message {
	msgs := make([]message.Message, n)
	for i := range msgs {
		id := fmt.Sprintf("reply-%d", i)
		msgs[i] = assistantMsg(id, message.TextContent{Text: id}, message.Finish{Reason: message.FinishReasonEndTurn})
		msgs[i].SessionID = sid
	}
	return msgs
}

func TestLoadSessionPagesInOrderAcrossToolResult(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const sid = "old"
	h.ws.addSession(session.Session{ID: sid, Title: "Old session"})
	msgs := historyReplies(sid, 2*messagePageSize+1)
	call := message.ToolCall{ID: "call", Name: toolnames.Edit, Input: `{"file_path":"a.go"}`, Finished: true}
	msgs[messagePageSize-1] = assistantMsg("edit", call, message.Finish{Reason: message.FinishReasonToolUse})
	msgs[messagePageSize-1].SessionID = sid
	msgs[messagePageSize] = toolMsg("result", message.ToolResult{
		ToolCallID: call.ID, Name: call.Name,
		Metadata: mustJSON(t, tools.EditResponseMetadata{OldContent: "a", NewContent: "b"}),
	})
	msgs[messagePageSize].SessionID = sid
	h.ws.setMessages(sid, msgs...)

	_, err := h.agent.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: sid, Cwd: testCwd})
	require.NoError(t, err)
	require.Equal(t, []messageRead{
		{sessionID: sid, limit: messagePageSize},
		{sessionID: sid, since: "result", limit: messagePageSize},
		{sessionID: sid, since: msgs[2*messagePageSize].ID, limit: messagePageSize},
	}, h.ws.reads)
	updates := h.client.updates(sid)
	require.Greater(t, len(updates), len(msgs))
	for i, m := range msgs {
		switch i {
		case messagePageSize - 1:
			require.Equal(t, call.ID, updates[i].(protocol.ToolCallStart).ID)
		case messagePageSize:
			result := updates[i].(protocol.ToolCallUpdate)
			require.Equal(t, call.ID, result.ID)
			require.Equal(t, []protocol.ToolCallContent{protocol.ToolDiff{
				Path: filepath.Join(testCwd, "a.go"), OldText: new("a"), NewText: "b",
			}}, result.Content)
		default:
			require.Equal(t, answer(m.ID, m.ID), updates[i])
		}
	}
	require.IsType(t, protocol.SessionInfoUpdate{}, updates[len(msgs)])
	s, ok := h.agent.reg.get(sid)
	require.True(t, ok)
	history := s.histories[sid]
	require.Empty(t, history.calls)
	for id, snapshot := range history.sent {
		if id != history.since {
			require.Nil(t, snapshot, "retained body of %s", id)
		}
	}
}

func TestResumeAndReconcileReadOnlyTheTail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const sid = "old"
	h.ws.addSession(session.Session{ID: sid, Title: "Old session"})
	msgs := historyReplies(sid, 10_000)
	h.ws.setMessages(sid, msgs...)
	_, err := h.agent.ResumeSession(t.Context(), protocol.ResumeSessionRequest{SessionID: sid, Cwd: testCwd})
	require.NoError(t, err)
	before := len(h.client.updates(sid))
	require.Len(t, h.ws.reads, 1)
	require.Equal(t, messageRead{sessionID: sid, tail: true, limit: messagePageSize}, h.ws.reads[0])

	last := msgs[len(msgs)-1]
	next := assistantMsg("new", message.TextContent{Text: "next answer"}, message.Finish{Reason: message.FinishReasonEndTurn})
	next.SessionID = sid
	h.ws.setMessages(sid, append(msgs, next)...)
	h.completeWith(notify.RunComplete{})
	for range 2 {
		_, err := h.agent.Prompt(t.Context(), textPrompt(sid, "continue"))
		require.NoError(t, err)
	}
	require.Equal(t, []messageRead{
		{sessionID: sid, since: last.ID, limit: messagePageSize},
		{sessionID: sid, since: next.ID, limit: messagePageSize},
	}, h.ws.reads[1:])
	require.Equal(t, []protocol.SessionUpdate{answer(next.ID, next.Content().Text)}, h.client.updates(sid)[before:])

	replacement := assistantMsg("replacement", message.TextContent{Text: "after deletion"}, message.Finish{Reason: message.FinishReasonEndTurn})
	replacement.SessionID = sid
	h.ws.setMessages(sid, append(msgs, replacement)...)
	_, err = h.agent.Prompt(t.Context(), textPrompt(sid, "after deletion"))
	require.NoError(t, err)
	require.Equal(t, []protocol.SessionUpdate{answer("replacement", "after deletion")}, h.client.updates(sid)[before+1:])
}

func TestReconcileKeepsUnfinishedMessagesAndMissedEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ws := newFakeWorkspace()
	client := &fakeClient{}
	p := pump{ws: ws, client: client}
	s := newLiveSession("root")
	msgs := historyReplies(s.id, messagePageSize+2)
	ws.setMessages(s.id, msgs[:1]...)
	p.reconcile(ctx, s, s.id)
	partial := assistantMsg(msgs[1].ID, message.TextContent{Text: "reply-"})
	partial.SessionID = s.id
	ws.setMessages(s.id, msgs[0], partial, msgs[2])
	p.reconcile(ctx, s, s.id)
	require.Equal(t, msgs[0].ID, s.history(s.id).since)

	last := msgs[len(msgs)-1]
	p.emit(ctx, s, last)
	ws.setMessages(s.id, msgs...)
	p.reconcile(ctx, s, s.id)
	p.emit(ctx, s, partial)
	p.emit(ctx, s, msgs[1])
	p.reconcile(ctx, s, s.id)
	require.Equal(t, last.ID, s.history(s.id).since)
	updates := client.updates(s.id)
	want := []protocol.SessionUpdate{
		answer(msgs[0].ID, msgs[0].ID), answer(msgs[1].ID, "reply-"),
		answer(msgs[2].ID, msgs[2].ID), answer(last.ID, last.ID), answer(msgs[1].ID, "1"),
	}
	for _, m := range msgs[3 : len(msgs)-1] {
		want = append(want, answer(m.ID, m.ID))
	}
	require.Equal(t, want, updates)
}

func TestReconcileSeparatesChildCursorsAndCalls(t *testing.T) {
	t.Parallel()
	ws := newFakeWorkspace()
	client := &fakeClient{}
	p := pump{ws: ws, client: client}
	s := newLiveSession("root")
	for _, id := range []string{s.id, "child"} {
		m := assistantMsg(id, message.ToolCall{ID: "call", Name: toolnames.Edit, Input: id, Finished: true}, message.Finish{Reason: message.FinishReasonToolUse})
		m.SessionID = id
		ws.setMessages(id, m)
		p.reconcile(t.Context(), s, id)
	}
	for _, id := range []string{s.id, "child"} {
		call, ok := s.history(id).lookupCall("call")
		require.True(t, ok)
		require.Equal(t, id, call.Input)
		p.reconcile(t.Context(), s, id)
		require.Equal(t, id, ws.reads[len(ws.reads)-1].since)
	}
	updates := client.updates(s.id)
	require.Len(t, updates, 2)
	require.Equal(t, "call", updates[0].(protocol.ToolCallStart).ID)
	require.Equal(t, "child/call", updates[1].(protocol.ToolCallStart).ID)
}

type failingPageWorkspace struct{ Workspace }

func (w failingPageWorkspace) ListMessagePageSince(ctx context.Context, id, since string, limit int) ([]message.Message, string, error) {
	if since != "" {
		return nil, "", errors.New("page unavailable")
	}
	return w.Workspace.ListMessagePageSince(ctx, id, since, limit)
}

func TestReplayStopsOnPageError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.ws.addSession(session.Session{ID: "old"})
	h.ws.setMessages("old", historyReplies("old", messagePageSize+1)...)
	h.agent.open = func(context.Context, string, ClientCaps) (Workspace, error) {
		return failingPageWorkspace{h.ws}, nil
	}
	_, err := h.agent.LoadSession(t.Context(), protocol.LoadSessionRequest{SessionID: "old", Cwd: testCwd})
	requireCode(t, err, protocol.CodeInternal)
	require.ErrorContains(t, err, "page unavailable")
	require.Len(t, h.client.updates("old"), messagePageSize)
	_, registered := h.agent.reg.get("old")
	require.False(t, registered)
}
