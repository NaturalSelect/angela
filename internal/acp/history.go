package acp

import (
	"context"
	"errors"
	"fmt"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/message"
)

const messagePageSize = 200

// NOTE: Each child has its own insertion order and tool call IDs.
type messageHistory struct {
	sessionID string
	since     string
	// NOTE: A resumed editor already has the prefix we never read.
	floor string
	// NOTE: A nil snapshot keeps a late event from replaying a retired row.
	sent  map[string]*message.Message
	calls map[string]message.ToolCall
}

func (h *messageHistory) lookupCall(id string) (message.ToolCall, bool) {
	call, ok := h.calls[id]
	return call, ok
}

func (h *messageHistory) record(m message.Message) {
	switch m.Role {
	case message.Assistant:
		for _, call := range m.ToolCalls() {
			h.calls[call.ID] = call
		}
	case message.Tool:
		for _, result := range m.ToolResults() {
			delete(h.calls, result.ToolCallID)
		}
	default:
		return
	}
	h.sent[m.ID] = &m
}

func (h *messageHistory) updates(m message.Message, dc DiffContext) []protocol.SessionUpdate {
	var prev message.Message
	if snapshot, seen := h.sent[m.ID]; seen {
		if snapshot == nil || snapshot.IsFinished() && !m.IsFinished() {
			return nil
		}
		prev = *snapshot
	}
	dc.ToolCall = h.lookupCall
	updates := Diff(prev, m, dc)
	h.record(m)
	return updates
}

// NOTE: Only ordered database reads prove that no earlier event was missed.
func (h *messageHistory) advance(id string) {
	if h.since != id && h.sent[h.since] != nil {
		h.sent[h.since] = nil
	}
	h.since = id
}

func (h *messageHistory) walk(ctx context.Context, ws Workspace, visit func(message.Message) error) error {
	cursor := h.since
	for {
		msgs, next, err := ws.ListMessagePageSince(ctx, h.sessionID, cursor, messagePageSize)
		if errors.Is(err, message.ErrCursorNotFound) && cursor == h.since && cursor != h.floor {
			h.advance(h.floor)
			cursor = h.since
			continue
		}
		if err != nil {
			return fmt.Errorf("list messages: %w", err)
		}
		for _, m := range msgs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(m); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		cursor = next
	}
}

func (h *messageHistory) resume(ctx context.Context, ws Workspace) error {
	page, err := ws.ListMessageTail(ctx, h.sessionID, messagePageSize)
	if err != nil {
		return fmt.Errorf("list messages: %w", err)
	}
	if page.HasOlder {
		h.floor = page.Messages[0].ID
	}
	for _, m := range page.Messages {
		h.record(m)
		h.advance(m.ID)
	}
	return nil
}

func (a *Agent) replay(ctx context.Context, ws Workspace, s *liveSession) error {
	h := s.history(s.id)
	dc := DiffContext{Cwd: ws.WorkingDir(), Compaction: a.compaction.Load()}
	return h.walk(ctx, ws, func(m message.Message) error {
		for _, u := range h.updates(m, dc) {
			if err := a.client.SessionUpdate(ctx, protocol.SessionNotification{SessionID: s.id, Update: u}); err != nil {
				return fmt.Errorf("replay history: %w", err)
			}
		}
		h.advance(m.ID)
		return nil
	})
}
