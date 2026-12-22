package acp

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// liveSession is a session this connection created or loaded.
//
// NOTE: Only the pump writes history and lastState after registration.
type liveSession struct {
	id string

	histories       map[string]*messageHistory
	pendingChildren map[string]struct{}
	lastState       []protocol.SessionUpdate
	lastSelection   config.ActiveAgentState

	activeMu     sync.Mutex
	activeDirty  atomic.Bool
	activeConfig *config.Config
	active       *workspace.ActiveAgent

	// cancels counts session/cancel requests, so a built-in command can tell
	// that one arrived before it registered as a turn.
	mu      sync.Mutex
	turns   map[string]*turn
	cancels int

	// cmdOpen and commands are guarded by cmdMu. commands is the last list
	// the editor was sent.
	cmdMu    sync.Mutex
	cmdOpen  bool
	commands []protocol.AvailableCommand
}

func newLiveSession(id string) *liveSession {
	return &liveSession{
		id:              id,
		histories:       make(map[string]*messageHistory),
		pendingChildren: make(map[string]struct{}),
		turns:           make(map[string]*turn),
	}
}

func (s *liveSession) history(sessionID string) *messageHistory {
	h := s.histories[sessionID]
	if h == nil {
		h = &messageHistory{
			sessionID: sessionID,
			sent:      make(map[string]*message.Message),
			calls:     make(map[string]message.ToolCall),
		}
		s.histories[sessionID] = h
	}
	return h
}

func (s *liveSession) activeAgent(ctx context.Context, ws Workspace) workspace.ActiveAgent {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	cfg := ws.Config()
	if !s.activeDirty.Swap(false) && s.active != nil && s.activeConfig == cfg {
		return *s.active
	}
	active, err := ws.AgentActive(ctx, s.id)
	if err != nil {
		s.active = nil
		return workspace.ActiveAgent{}
	}
	s.active, s.activeConfig = &active, cfg
	return active
}

// NOTE: Serialize edits with cache misses, independently of cancellation.
func (s *liveSession) editActive(ctx context.Context, ws Workspace, edit config.ActiveAgentEdit) error {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	cfg := ws.Config()
	active, err := ws.AgentEditActive(ctx, s.id, edit)
	if err != nil {
		s.active = nil
		return err
	}
	s.active, s.activeConfig = &active, cfg
	return nil
}

func (s *liveSession) observeSelection(selection config.ActiveAgentState) {
	if !reflect.DeepEqual(s.lastSelection, selection) {
		s.lastSelection = selection
		s.activeDirty.Store(true)
	}
}

func (s *liveSession) alreadySent(u protocol.SessionUpdate) bool {
	for _, prev := range s.lastState {
		if reflect.TypeOf(prev) == reflect.TypeOf(u) {
			return reflect.DeepEqual(prev, u)
		}
	}
	return false
}

func (s *liveSession) remember(u protocol.SessionUpdate) {
	for i, prev := range s.lastState {
		if reflect.TypeOf(prev) == reflect.TypeOf(u) {
			s.lastState[i] = u
			return
		}
	}
	s.lastState = append(s.lastState, u)
}

// turn is one session/prompt waiting for its run to finish.
type turn struct {
	done       chan turnEnd
	cancelled  chan struct{}
	cancelOnce sync.Once
}

type turnEnd struct {
	rc     notify.RunComplete
	finish message.FinishReason
}

func newTurn() *turn {
	return &turn{done: make(chan turnEnd, 1), cancelled: make(chan struct{})}
}

// NOTE: deliver never blocks, and a second delivery for one turn is dropped.
func (t *turn) deliver(end turnEnd) {
	select {
	case t.done <- end:
	default:
	}
}

func (t *turn) signalCancelled() {
	t.cancelOnce.Do(func() { close(t.cancelled) })
}

func (s *liveSession) expect(runID string) *turn {
	t := newTurn()
	s.mu.Lock()
	s.turns[runID] = t
	s.mu.Unlock()
	return t
}

func (s *liveSession) forget(runID string) {
	s.mu.Lock()
	delete(s.turns, runID)
	s.mu.Unlock()
}

func (s *liveSession) waiter(runID string) (*turn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.turns[runID]
	return t, ok
}

func (s *liveSession) hasTurns() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.turns) > 0
}

func (s *liveSession) cancelCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancels
}

func (s *liveSession) signalCancelled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels++
	for _, t := range s.turns {
		t.signalCancelled()
	}
}

// abandonTurns ends every waiting turn as cancelled without waiting for the
// run's own completion event.
func (s *liveSession) abandonTurns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.turns {
		t.deliver(turnEnd{rc: notify.RunComplete{Cancelled: true}})
	}
}

// registry holds the sessions this connection created or loaded and has not
// deleted. Only the Agent writes it; the event pump reads it.
type registry struct {
	mu       sync.Mutex
	sessions map[string]*liveSession
}

func newRegistry() *registry {
	return &registry{sessions: make(map[string]*liveSession)}
}

func (r *registry) add(id string) *liveSession {
	return r.put(newLiveSession(id))
}

func (r *registry) put(s *liveSession) *liveSession {
	r.mu.Lock()
	r.sessions[s.id] = s
	r.mu.Unlock()
	return s
}

func (r *registry) remove(id string) {
	r.mu.Lock()
	delete(r.sessions, id)
	r.mu.Unlock()
}

func (r *registry) get(id string) (*liveSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	return s, ok
}

func (r *registry) invalidateAgents() {
	for _, s := range r.all() {
		s.activeDirty.Store(true)
	}
}

func (r *registry) ids() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.sessions))
	for id := range r.sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (r *registry) all() []*liveSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*liveSession, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s)
	}
	return out
}
