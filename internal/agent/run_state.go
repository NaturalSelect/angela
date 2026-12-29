package agent

import (
	"context"
	"sync"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
)

// runState is the per-agent execution coordination state: everything
// keyed by session ID that decides whether a prompt runs now, queues
// behind an active turn, or is dropped by a cancel.
//
// It is separated from sessionAgent so the executor holds only its
// dependencies (services, model-free wiring) and this one piece of
// mutable, concurrent state. The locking here is load-bearing and
// documented per field; nothing in this type does DB or LLM I/O.
type runState struct {
	messageQueue   *csync.Map[string, []SessionAgentCall]
	activeRequests *csync.Map[string, *activeCancel]

	// dispatchMu holds a per-session mutex that serializes the
	// accepted -> (cancel-on-entry | queued | active) transition in
	// Run against a concurrent Cancel. The lock is held only during
	// the brief handoff (no DB or LLM I/O under the lock).
	dispatchMu *csync.Map[string, *sync.Mutex]
	// acceptedRuns counts dispatched-but-not-yet-active runs per
	// session. A counter > 0 means a dispatched prompt is in flight
	// and has not yet completed the dispatch handoff in Run. Only
	// BeginAccepted increments it; only AcceptedRun.Close decrements
	// it.
	acceptedRuns *csync.Map[string, int]
	// cancelMark records, per session, a high-water accept sequence: an
	// accepted handle is canceled by it iff the handle's sequence is at
	// or below the mark. Cancel raises the mark to the latest sequence
	// assigned at cancel time, so a single Cancel covers every prompt
	// accepted-but-not-yet-active then, while a prompt accepted later
	// (higher sequence) is never poisoned. Absent or 0 means no pending
	// cancel. It is only raised by Cancel when acceptedRuns > 0, so an
	// idle Escape never records a mark.
	cancelMark *csync.Map[string, uint64]
	// dispatchMuCreate guards lazy creation of per-session entries in
	// dispatchMu so two goroutines can't race to lock different mutex
	// instances for the same session.
	dispatchMuCreate sync.Mutex
	// acceptedMu serializes increments/decrements of acceptedRuns and
	// the assignment of accept sequence numbers from acceptSeqGen. It
	// is separate from dispatchMu so AcceptedRun.Close (which may run
	// while Run holds dispatchMu for the same session) does not
	// deadlock by re-entering the dispatch lock.
	acceptedMu sync.Mutex
	// acceptSeqGen is the monotonic source of accept sequence numbers.
	// Each BeginAccepted increments it under acceptedMu and stamps the
	// returned handle, so sequences strictly increase in accept order
	// across the agent. Cancel uses its current value as the per-session
	// high-water mark.
	acceptSeqGen uint64
}

func newRunState() *runState {
	return &runState{
		messageQueue:   csync.NewMap[string, []SessionAgentCall](),
		activeRequests: csync.NewMap[string, *activeCancel](),
		dispatchMu:     csync.NewMap[string, *sync.Mutex](),
		acceptedRuns:   csync.NewMap[string, int](),
		cancelMark:     csync.NewMap[string, uint64](),
	}
}

// BeginAccepted increments the accept counter for sessionID and returns
// a handle whose Close is the only way to decrement it. It is the only
// entry point that mutates acceptedRuns.
func (s *runState) BeginAccepted(sessionID string) *AcceptedRun {
	s.acceptedMu.Lock()
	defer s.acceptedMu.Unlock()
	count, _ := s.acceptedRuns.Get(sessionID)
	s.acceptedRuns.Set(sessionID, count+1)
	s.acceptSeqGen++
	return &AcceptedRun{state: s, sessionID: sessionID, seq: s.acceptSeqGen}
}

// endAccepted decrements the accept counter for sessionID. It is only
// called via AcceptedRun.Close. It uses a dedicated lock (not the
// per-session dispatch mutex) so it can run while Run holds dispatchMu
// for the same session without deadlocking.
//
// When the count reaches zero the session's cancel mark is dropped: no
// accepted handle remains for it to cover, and any handle accepted later
// gets a strictly higher sequence that the mark would not match anyway.
// Handles canceled on entry never reach RunComplete, so this is the only
// place that clears the mark for an all-canceled batch. Sibling handles
// covered by the same mark are serialized on the per-session dispatch
// mutex and read the mark before they Close, so this never clears it out
// from under a covered handle still waiting to enter Run.
func (s *runState) endAccepted(sessionID string) {
	s.acceptedMu.Lock()
	defer s.acceptedMu.Unlock()
	count, ok := s.acceptedRuns.Get(sessionID)
	if !ok || count <= 1 {
		s.acceptedRuns.Del(sessionID)
		s.cancelMark.Del(sessionID)
		return
	}
	s.acceptedRuns.Set(sessionID, count-1)
}

// sessionMu returns the per-session dispatch mutex, creating it on first
// use. Creation is guarded so concurrent callers always observe the same
// mutex instance for a given session.
func (s *runState) sessionMu(sessionID string) *sync.Mutex {
	if mu, ok := s.dispatchMu.Get(sessionID); ok {
		return mu
	}
	s.dispatchMuCreate.Lock()
	defer s.dispatchMuCreate.Unlock()
	if mu, ok := s.dispatchMu.Get(sessionID); ok {
		return mu
	}
	mu := &sync.Mutex{}
	s.dispatchMu.Set(sessionID, mu)
	return mu
}

// LockSession blocks until it can guarantee sessionID is not about to
// transition to a new active turn, then returns a release func the
// caller must call exactly once. It hands back the very mutex Run
// itself takes for its own busy-check-and-register step (see
// sessionMu), so a caller holding it across a multi-step operation
// makes that operation atomic against a concurrent Run on the same
// session: Run cannot get past its own dispatch decision until the
// caller releases it.
func (s *runState) LockSession(sessionID string) func() {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	return mu.Unlock
}

func (s *runState) enqueueCall(call SessionAgentCall) {
	existing, ok := s.messageQueue.Get(call.SessionID)
	if !ok {
		existing = []SessionAgentCall{}
	}
	queued := call
	if call.Accepted != nil {
		// Preserve the accept sequence after the handle is stripped so
		// the queue-drain paths can tell a follow-up queued before a
		// cancel (covered by the mark) from one queued after it.
		queued.acceptSeq = call.Accepted.seq
	}
	queued.Accepted = nil
	existing = append(existing, queued)
	s.messageQueue.Set(call.SessionID, existing)
}

// enqueueResumeBeforeSummarize re-queues call, with its prompt already
// wrapped by the caller to explain the interruption, ahead of any prompt
// already queued for the same session. It must run before Summarize so
// that Summarize's own end-of-call queue drain (which recurses into Run
// for the queue's head) picks the resume-wrapped call first instead of a
// user follow-up that queued while summarizing was in flight. Appending
// instead of prepending would let that follow-up run before the resumed
// turn ever gets its continuation prompt.
//
// It takes the per-session lock itself: without it, a prompt submitted
// concurrently could read the queue before this Set lands and then
// overwrite it, dropping one of the two.
func (s *runState) enqueueResumeBeforeSummarize(call SessionAgentCall) {
	// This entry is a harness-synthesized continuation, not something
	// the user queued. Mark it internal so QueuedPrompts/
	// QueuedPromptsList/TakeQueuedPrompts hide it: showing it (and
	// letting it be popped like a real queued prompt) would break the
	// expectation that summarize-then-resume is a single atomic,
	// invisible step.
	call.internal = true
	s.prependCall(call)
}

func (s *runState) prependCall(call SessionAgentCall) {
	call.pending = nil
	call.Accepted = nil
	mu := s.sessionMu(call.SessionID)
	mu.Lock()
	defer mu.Unlock()
	existing, _ := s.messageQueue.Get(call.SessionID)
	s.messageQueue.Set(call.SessionID, append([]SessionAgentCall{call}, existing...))
}

// popResumeOnSummarizeFailure undoes enqueueResumeBeforeSummarize after
// Summarize returns an error. A failed Summarize never reaches its own
// queue drain, so the internal resume call prepended before it would
// otherwise sit orphaned in the queue and later fire as a stray turn on
// top of whatever the caller submits next.
//
// It removes the first internal entry rather than assuming the queue
// head, because the head may since have been taken by
// takeUserQueue (e.g. the UI popping a user prompt back to the editor
// while summarize was still running) and reinserted after other
// entries. If no internal entry remains — it was already removed by a
// concurrent Cancel — this is a no-op rather than dropping a real user
// prompt. ClearQueue and TakeQueuedPrompts never remove it.
func (s *runState) popResumeOnSummarizeFailure(sessionID string) {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	existing, ok := s.messageQueue.Get(sessionID)
	if !ok {
		return
	}
	for i, call := range existing {
		if !call.internal {
			continue
		}
		remaining := append(existing[:i:i], existing[i+1:]...)
		if len(remaining) == 0 {
			s.messageQueue.Del(sessionID)
		} else {
			s.messageQueue.Set(sessionID, remaining)
		}
		return
	}
}

// takeUserQueue atomically removes and returns the user-visible
// (non-internal) entries queued for sessionID, leaving any internal
// entry (the resume-after-summarize continuation) in place. Callers
// must hold the session's dispatch mutex (s.sessionMu(sessionID)) so
// this is atomic against a concurrent enqueue or drain.
func (s *runState) takeUserQueue(sessionID string) []SessionAgentCall {
	taken := s.takeQueuedCalls(sessionID, func(call SessionAgentCall) bool { return !call.internal })
	for _, call := range taken {
		if call.pending != nil {
			call.pending.withdraw()
		}
	}
	return taken
}

func (s *runState) takeQueuedCalls(sessionID string, take func(SessionAgentCall) bool) []SessionAgentCall {
	existing, ok := s.messageQueue.Get(sessionID)
	if !ok || len(existing) == 0 {
		return nil
	}
	var taken, kept []SessionAgentCall
	for _, call := range existing {
		if take(call) {
			taken = append(taken, call)
		} else {
			kept = append(kept, call)
		}
	}
	if len(kept) == 0 {
		s.messageQueue.Del(sessionID)
	} else {
		s.messageQueue.Set(sessionID, kept)
	}
	return taken
}

// NOTE: A take waits outside the session lock for a concurrent commit.
type queuedWrite struct {
	withdrawn bool
	cancel    context.CancelFunc
	done      chan struct{}
	stored    bool
}

func (w *queuedWrite) withdraw() {
	w.withdrawn = true
	if w.cancel != nil {
		w.cancel()
	}
}

// NOTE: A withdrawn prompt can be recovered but must never run.
func (call SessionAgentCall) withdrawn() bool {
	return call.pending != nil && call.pending.withdrawn
}

func (s *runState) beginQueuedWrite(ctx context.Context, call SessionAgentCall) (context.Context, bool) {
	unlock := s.LockSession(call.SessionID)
	defer unlock()
	w := call.pending
	if w.withdrawn {
		return ctx, false
	}
	ctx, w.cancel = context.WithCancel(ctx)
	w.done = make(chan struct{})
	return ctx, true
}

func (s *runState) finishQueuedWrite(call SessionAgentCall, stored bool) (withdrawn bool) {
	unlock := s.LockSession(call.SessionID)
	defer unlock()
	w := call.pending
	w.cancel()
	w.cancel = nil
	w.stored = stored
	if stored {
		// NOTE: A RunID-bearing call may precede the first folded prompt.
		queue, _ := s.messageQueue.Get(call.SessionID)
		if len(queue) > 1 && queue[0].pending == w {
			s.messageQueue.Set(call.SessionID, queue[1:])
		} else {
			s.takeQueuedCalls(call.SessionID, func(q SessionAgentCall) bool { return q.pending == w })
		}
	}
	close(w.done)
	return w.withdrawn
}

// drainQueueForStep partitions the session's queued calls for the current
// streaming step under the per-session dispatch mutex so the filtering is
// atomic against a concurrent Cancel: canceledBySeq requires the caller to
// hold that mutex, and evaluating it here (rather than after unlocking)
// prevents a cancel recorded between the drain and the check from being
// observed inconsistently.
//
// Calls covered by a pending cancel are dropped; the dropped ones that
// carry a RunID are returned in canceledWithRunID so the caller can
// publish their terminal cancelled RunComplete (a caller waiting on that
// RunID, e.g. `angela run`, would otherwise hang). Uncanceled calls without
// a RunID are returned in fold to be folded into the active turn,
// preserving the existing follow-up behavior. Uncanceled calls that carry
// a RunID are left in the queue so each runs as its own turn via the
// recursive run path and publishes its own RunComplete, giving every
// RunID-bearing prompt an explicit lifecycle instead of being silently
// absorbed into another turn. fold is processed by the caller without the
// lock held.
func (s *runState) drainQueueForStep(sessionID string, running *resolvedAgent) (fold, canceledWithRunID []SessionAgentCall) {
	dispatchLock := s.sessionMu(sessionID)
	dispatchLock.Lock()
	defer dispatchLock.Unlock()
	queuedCalls, _ := s.messageQueue.Get(sessionID)
	var keep []SessionAgentCall
	canFold := true
	for _, queued := range queuedCalls {
		if queued.internal {
			// The resume-after-summarize continuation belongs to
			// Summarize's own recursion, not to whatever unrelated
			// turn is currently draining its queue for this step.
			// Folding it here would run its wrapped prompt as part
			// of the wrong turn; canceling it here would duplicate
			// the terminal event Summarize's own caller will emit.
			// In normal timing this never happens (the session is
			// marked busy for the whole time the entry is queued),
			// but leave it queued rather than touch it either way.
			keep = append(keep, queued)
			continue
		}
		if queued.withdrawn() {
			keep = append(keep, queued)
			continue
		}
		if s.canceledBySeq(sessionID, queued.acceptSeq) {
			if queued.RunID != "" {
				canceledWithRunID = append(canceledWithRunID, queued)
			}
			continue
		}
		// NOTE: Defer incompatible attachments and everything behind them in order.
		if canFold && running.validateAttachments(queued.Attachments) != nil {
			canFold = false
		}
		if canFold && queued.RunID == "" {
			// NOTE: Keep folded prompts queued until their user messages commit.
			queued.pending = &queuedWrite{}
			fold = append(fold, queued)
		}
		keep = append(keep, queued)
	}
	if len(keep) == 0 {
		s.messageQueue.Del(sessionID)
	} else {
		s.messageQueue.Set(sessionID, keep)
	}
	return fold, canceledWithRunID
}

// clearPendingCancel removes any pending-cancel mark for sessionID. It
// takes the per-session dispatch lock so it is ordered against Cancel
// and the dispatch handoff.
func (s *runState) clearPendingCancel(sessionID string) {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	s.cancelMark.Del(sessionID)
}

// canceledBySeq reports whether an accepted handle or queued call with
// the given accept sequence is covered by a pending cancel for the
// session. Callers must hold the session's dispatch mutex. A tracked
// sequence (seq > 0) is covered only when it is at or below the cancel
// high-water mark, so a prompt accepted after the cancel (higher seq) is
// never poisoned. An untracked sequence (seq == 0, an in-process enqueue
// with no accept reservation) is covered whenever any mark is present,
// preserving the pre-sequence behavior. The mark is not consumed: it
// stays so every sibling handle it covers observes the same cancel, and
// a later handle (higher seq) ignores it regardless.
func (s *runState) canceledBySeq(sessionID string, seq uint64) bool {
	mark, ok := s.cancelMark.Get(sessionID)
	if !ok || mark == 0 {
		return false
	}
	return seq == 0 || seq <= mark
}

func (s *runState) IsBusy() bool {
	var busy bool
	for ac := range s.activeRequests.Seq() {
		if ac != nil {
			busy = true
			break
		}
	}
	return busy
}

// hasAccepted reports whether a dispatched prompt for sessionID has not
// yet reached its dispatch decision in Run.
func (s *runState) hasAccepted(sessionID string) bool {
	count, _ := s.acceptedRuns.Get(sessionID)
	return count > 0
}

func (s *runState) IsSessionBusy(sessionID string) bool {
	_, busy := s.activeRequests.Get(sessionID)
	return busy
}

// QueuedPrompts reports how many user-visible prompts are queued for
// sessionID. Internal entries (see SessionAgentCall.internal), such as
// the resume-after-summarize continuation, are excluded: they are an
// implementation detail of auto-compaction, not something the user
// queued, and must not appear as a queue count the UI shows.
func (s *runState) QueuedPrompts(sessionID string) int {
	l, ok := s.messageQueue.Get(sessionID)
	if !ok {
		return 0
	}
	var n int
	for _, call := range l {
		if !call.internal {
			n++
		}
	}
	return n
}

// QueuedPromptsList previews the user-visible prompts queued for
// sessionID, skipping internal entries for the same reason as
// QueuedPrompts. Returns nil when nothing user-visible is queued, even
// if an internal entry remains.
func (s *runState) QueuedPromptsList(sessionID string) []message.QueuedPrompt {
	l, ok := s.messageQueue.Get(sessionID)
	if !ok {
		return nil
	}
	var prompts []message.QueuedPrompt
	for _, call := range l {
		if call.internal {
			continue
		}
		// Only the metadata needed to preview an attachment travels
		// here; the queue itself (call.Attachments) keeps the bytes
		// for when the turn actually runs.
		var atts []message.Attachment
		if len(call.Attachments) > 0 {
			atts = make([]message.Attachment, len(call.Attachments))
			for j, a := range call.Attachments {
				atts[j] = message.Attachment{FilePath: a.FilePath, FileName: a.FileName, MimeType: a.MimeType}
			}
		}
		prompts = append(prompts, message.QueuedPrompt{Prompt: call.Prompt, Attachments: atts})
	}
	return prompts
}
