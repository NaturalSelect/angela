package acp

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
)

const maxSessionDepth = 8

// pump turns workspace events into editor notifications for the whole life
// of the connection. Titles, for one, arrive after a turn has ended.
//
// NOTE: Permission and question round trips run outside the pump.
type pump struct {
	ws         Workspace
	client     protocol.Client
	reg        *registry
	catalog    *commandCatalog
	cwd        string
	elicitForm bool
	compaction bool

	rootOf    map[string]string
	questions questionGuard
}

// startPump returns a channel that closes once the event stream has ended.
func (a *Agent) startPump(elicitForm bool) <-chan struct{} {
	p := &pump{
		ws:         a.ws,
		client:     a.client,
		reg:        a.reg,
		catalog:    a.catalog,
		cwd:        a.cwd,
		elicitForm: elicitForm,
		compaction: a.compaction.Load(),
		rootOf:     make(map[string]string),
	}
	ctx, cancel := context.WithCancel(a.ctx)
	events := p.ws.Events(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var commands sync.WaitGroup
		commands.Go(func() { p.catalog.advertiseChanges(ctx, p.client, p.reg) })
		defer commands.Wait()
		defer cancel()
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					return
				}
				p.handle(ctx, ev.Payload)
			case end := <-a.completions:
				p.onRunComplete(ctx, end)
			case <-ctx.Done():
				return
			}
		}
	}()
	return done
}

// NOTE: Each service event arrives wrapped twice: the outer event is always
// an update, and the payload is the service's own event with the real type.
func (p *pump) handle(ctx context.Context, payload any) {
	switch e := payload.(type) {
	case pubsub.Event[message.Message]:
		p.onMessage(ctx, e)
	case pubsub.Event[session.Session]:
		p.onSession(ctx, e)
	case pubsub.Event[permission.PermissionRequest]:
		p.onPermission(ctx, e.Payload)
	case pubsub.Event[question.Request]:
		p.onQuestion(ctx, e.Payload)
	case pubsub.Event[question.Notification]:
		p.questions.dismissed(e.Payload.BatchID)
	case pubsub.Event[notify.RunComplete]:
		p.onChildComplete(ctx, e.Payload)
	case pubsub.Event[notify.Notification]:
		p.onNotice(ctx, e.Payload)
	case pubsub.Event[mcp.Event]:
		p.onMCP(e.Payload)
	case pubsub.Event[skills.Event]:
		p.reg.invalidateAgents()
		p.catalog.invalidateLocal()
	}
}

// onMCP re-sends the command list when a server connects, drops, or changes
// its prompts. A server that connects does not announce its prompts as a
// separate event, so the state change covers that too.
//
// NOTE: Tool and resource changes do not affect the list.
func (p *pump) onMCP(e mcp.Event) {
	if e.Type != mcp.EventStateChanged && e.Type != mcp.EventPromptsListChanged {
		return
	}
	p.catalog.invalidatePrompts()
}

func (p *pump) send(ctx context.Context, sessionID string, u protocol.SessionUpdate) {
	err := p.client.SessionUpdate(ctx, protocol.SessionNotification{SessionID: sessionID, Update: u})
	if err != nil {
		slog.Warn("Failed to send session update", "session_id", sessionID, "error", err)
	}
}

// NOTE: User messages are skipped: the editor already shows the prompt it
// sent, and a deleted message cannot be taken back from the editor. The one
// deletion that matters is a summary the user cancelled, which the editor
// has been told is in progress.
func (p *pump) onMessage(ctx context.Context, e pubsub.Event[message.Message]) {
	m := e.Payload
	if e.Type == pubsub.DeletedEvent {
		p.onSummaryDeleted(ctx, m)
		return
	}
	if m.Role == message.User {
		return
	}
	s, ok := p.route(ctx, m.SessionID)
	if !ok {
		return
	}
	if m.SessionID != s.id {
		if _, seen := s.history(m.SessionID).sent[m.ID]; !seen {
			s.pendingChildren[m.SessionID] = struct{}{}
		}
	}
	p.emit(ctx, s, m)
}

func (p *pump) onSummaryDeleted(ctx context.Context, m message.Message) {
	if !p.compaction || !m.IsSummaryMessage {
		return
	}
	s, ok := p.route(ctx, m.SessionID)
	if !ok || s.id != m.SessionID {
		return
	}
	h := s.history(m.SessionID)
	prev := h.sent[m.ID]
	if prev == nil || prev.IsFinished() {
		return
	}
	delete(h.sent, m.ID)
	p.send(ctx, s.id, protocol.CompactionUpdate{ID: m.ID, Status: protocol.CompactionCancelled})
}

// emit is the only place that sends message updates, which keeps them in
// the order they were produced.
//
// NOTE: A sub-agent's tool calls reach the editor under prefixed IDs, so a
// permission request from the sub-agent points at a call the editor has
// seen. Its text and reasoning are dropped to keep them out of the answer.
func (p *pump) emit(ctx context.Context, s *liveSession, m message.Message) {
	child := m.SessionID != s.id
	dc := DiffContext{Cwd: p.cwd, Compaction: p.compaction}
	for _, u := range s.history(m.SessionID).updates(m, dc) {
		if child {
			var ok bool
			if u, ok = prefixToolCall(u, m.SessionID); !ok {
				continue
			}
		}
		p.send(ctx, s.id, u)
	}
}

func childToolCallID(childSessionID, toolCallID string) string {
	return childSessionID + "/" + toolCallID
}

func prefixToolCall(u protocol.SessionUpdate, childSessionID string) (protocol.SessionUpdate, bool) {
	switch u := u.(type) {
	case protocol.ToolCallStart:
		u.ID = childToolCallID(childSessionID, u.ID)
		return u, true
	case protocol.ToolCallUpdate:
		u.ID = childToolCallID(childSessionID, u.ID)
		return u, true
	default:
		return nil, false
	}
}

func (p *pump) reconcile(ctx context.Context, s *liveSession, sessionID string) bool {
	h := s.history(sessionID)
	stable := true
	err := h.walk(ctx, p.ws, func(m message.Message) error {
		if m.Role != message.User {
			p.emit(ctx, s, m)
		}
		// NOTE: A permission request can race the assistant's final write.
		if m.ID != h.since && m.Role == message.Assistant && !m.IsFinished() {
			stable = false
		}
		if stable {
			h.advance(m.ID)
		}
		return nil
	})
	if err != nil {
		slog.Warn("Failed to list messages for reconcile", "session_id", sessionID, "error", err)
	}
	return err == nil && stable
}

// onRunComplete sends whatever the editor missed and only then wakes the
// waiting prompt, so every update precedes its prompt response.
func (p *pump) onRunComplete(ctx context.Context, end turnEnd) {
	s, ok := p.reg.get(end.rc.SessionID)
	if !ok {
		return
	}
	t, ok := s.waiter(end.rc.RunID)
	if !ok {
		return
	}
	p.reconcile(ctx, s, s.id)
	for child := range s.pendingChildren {
		// NOTE: A child that finishes during this read still owes a final scan.
		busy := p.ws.AgentIsSessionBusy(child)
		if p.reconcile(ctx, s, child) && !busy {
			delete(s.pendingChildren, child)
		}
	}
	t.deliver(end)
}

// NOTE: Background children can finish after the parent prompt returns.
func (p *pump) onChildComplete(ctx context.Context, end notify.RunComplete) {
	id := end.SessionID
	s, ok := p.route(ctx, id)
	if !ok || s.id == id {
		return
	}
	if _, pending := s.pendingChildren[id]; !pending {
		if _, seen := s.history(id).sent[end.MessageID]; seen || end.MessageID == "" {
			return
		}
	}
	if p.reconcile(ctx, s, id) {
		delete(s.pendingChildren, id)
	} else {
		s.pendingChildren[id] = struct{}{}
	}
}

// route finds the registered session an event belongs to, walking up from
// a sub-agent session to its root. Events for other sessions are dropped.
func (p *pump) route(ctx context.Context, sessionID string) (*liveSession, bool) {
	if s, ok := p.reg.get(sessionID); ok {
		return s, true
	}
	root, cached := p.rootOf[sessionID]
	if !cached {
		root = p.findRoot(ctx, sessionID)
		if root == "" || root == sessionID {
			return nil, false
		}
	}
	s, ok := p.reg.get(root)
	if !ok {
		return nil, false
	}
	if s.histories[sessionID] == nil {
		// NOTE: Do not replay a previous registration's child on a late event.
		if cached && !p.ws.AgentIsSessionBusy(sessionID) {
			return nil, false
		}
		p.rootOf[sessionID] = root
		s.history(sessionID)
		s.pendingChildren[sessionID] = struct{}{}
	}
	return s, true
}

// findRoot returns "" when the chain cannot be followed. Failures are not
// cached, because a session can appear after its first event.
func (p *pump) findRoot(ctx context.Context, sessionID string) string {
	id := sessionID
	for range maxSessionDepth {
		sess, err := p.ws.GetSession(ctx, id)
		if err != nil {
			return ""
		}
		if sess.ParentSessionID == "" {
			return sess.ID
		}
		id = sess.ParentSessionID
		if _, ok := p.reg.get(id); ok {
			return id
		}
	}
	return ""
}

// NOTE: Only root sessions report state. A sub-agent's cost is already
// added to its parent, and every step publishes a session update, so
// repeats are filtered out.
func (p *pump) onSession(ctx context.Context, e pubsub.Event[session.Session]) {
	if e.Type == pubsub.DeletedEvent {
		id := e.Payload.ID
		if s, ok := p.reg.get(p.rootOf[id]); ok {
			delete(s.pendingChildren, id)
			delete(s.histories, id)
		}
		delete(p.rootOf, id)
		return
	}
	s, ok := p.reg.get(e.Payload.ID)
	if !ok {
		return
	}
	s.observeSelection(e.Payload.ActiveAgent)
	for _, u := range sessionStateUpdates(e.Payload, s.activeAgent(ctx, p.ws)) {
		if s.alreadySent(u) {
			continue
		}
		p.send(ctx, s.id, u)
		s.remember(u)
	}
}

// NOTE: These notices carry no session, so they go to every session with a
// running turn. The editor is told to restart, because a login finished in
// another terminal cannot wake this process.
func (p *pump) onNotice(ctx context.Context, n notify.Notification) {
	var text string
	switch n.Type {
	case notify.TypeReAuthenticate:
		text = fmt.Sprintf("Your %s login has expired. Run `angela login` in a terminal, then restart the agent in your editor.", cmp.Or(n.ProviderID, "provider"))
	case notify.TypeAWSSSOAuth:
		text = "Refreshing AWS SSO login."
		if n.AWSSOURL != "" {
			text += " Complete it in your browser: " + n.AWSSOURL
		}
	default:
		return
	}
	for _, s := range p.reg.all() {
		if s.hasTurns() {
			p.send(ctx, s.id, protocol.AgentMessageChunk{Content: protocol.TextBlock{Text: text}})
		}
	}
}
