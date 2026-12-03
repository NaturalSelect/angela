package agent

import "github.com/NaturalSelect/angela/internal/csync"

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

// Register opens the rendezvous for a branch session and returns the channel
// its dispatch should wait on. suspendedSessionID is the session whose tool
// call is blocked on this branch; empty for a background branch, which blocks
// nobody. The buffer of one is what makes Signal non-blocking, which in turn
// lets the branch's very first turn merge before anyone is reading.
func (b *branchController) Register(branchSessionID, suspendedSessionID string) <-chan branchOutcome {
	w := &branchWaiter{
		suspendedSessionID: suspendedSessionID,
		out:                make(chan branchOutcome, 1),
	}
	b.waiters.Set(branchSessionID, w)
	return w.out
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
	return true
}

// Waiting reports whether a session is an active branch waiting to be
// resolved.
func (b *branchController) Waiting(branchSessionID string) bool {
	_, ok := b.waiters.Get(branchSessionID)
	return ok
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
