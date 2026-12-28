package agent

import (
	"context"
	"sync/atomic"

	"github.com/NaturalSelect/angela/internal/csync"
)

// branchOutcome is the one thing a branch hands back: either a summary the
// parent's tool call resolves to, or the reason it was abandoned.
type branchOutcome struct {
	Merged  bool
	Payload string
}

// branchWaiter is a single active branch rendezvous. suspendedSessionID is
// the session whose tool call is blocked on this branch; empty for a
// background branch, which blocks nobody.
type branchWaiter struct {
	suspendedSessionID string
	out                chan branchOutcome
	ready              atomic.Bool
	cancelSetup        context.CancelFunc
}

// branchController is the rendezvous between a parent dispatch and the branch
// session that will resolve it.
//
// It is deliberately in-memory only. A suspended tool call cannot survive a
// restart either, and preparePrompt already synthesizes a result for the
// orphaned call on the way back up, so there is nothing for a persisted
// waiter to reconnect to.
type branchController struct {
	waiters *csync.Map[string, *branchWaiter]
}

func newBranchController() *branchController {
	return &branchController{waiters: csync.NewMap[string, *branchWaiter]()}
}

// NOTE: A branch can be abandoned before it can accept user turns.
func (b *branchController) register(branchSessionID, suspendedSessionID string, cancelSetup context.CancelFunc) *branchWaiter {
	w := &branchWaiter{
		suspendedSessionID: suspendedSessionID,
		cancelSetup:        cancelSetup,
		// NOTE: Abort and first-turn merges can precede the receiver.
		out: make(chan branchOutcome, 1),
	}
	b.waiters.Set(branchSessionID, w)
	return w
}

// Forget drops the rendezvous. Safe to defer even after Signal already fired.
func (b *branchController) Forget(branchSessionID string) {
	b.waiters.Del(branchSessionID)
}

// Signal resolves a branch, reporting whether this call was the one that did
// it. Delivery happens at most once: Take removes the waiter under the map's
// lock, so of a merge and a user abort racing to resolve the same branch,
// exactly one wins and the other is a no-op.
//
// It returns false for a session that is not a branch, which is what lets
// AbandonBranch call it unconditionally on any session ID without checking
// first whether it names a branch at all.
func (b *branchController) Signal(branchSessionID string, out branchOutcome) bool {
	w, ok := b.waiters.Take(branchSessionID)
	if !ok {
		return false
	}
	w.out <- out
	w.cancelSetup()
	return true
}

// Waiting reports whether a session is an active branch waiting to be
// resolved.
func (b *branchController) Waiting(branchSessionID string) bool {
	w, ok := b.waiters.Get(branchSessionID)
	return ok && w.ready.Load()
}

// branchesOf lists the branch session IDs still suspending the given parent.
// Background branches register an empty suspendedSessionID, so they are never
// returned here. It only reads the rendezvous; what a cancel reaching through
// this list goes on to do with each one is interruptBranchTree's decision, not
// this lookup's.
func (b *branchController) branchesOf(parentSessionID string) []string {
	if parentSessionID == "" {
		return nil
	}
	var ids []string
	for branchSessionID, w := range b.waiters.Seq2() {
		if w.suspendedSessionID == parentSessionID {
			ids = append(ids, branchSessionID)
		}
	}
	return ids
}
