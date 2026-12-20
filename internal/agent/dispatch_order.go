package agent

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/NaturalSelect/angela/internal/message"
)

// NOTE: Reserve in input order, before the commands start concurrently.
type DispatchOrder struct {
	tails sync.Map
}

type dispatchKey string

type DispatchSlot struct {
	sessionID string
	previous  <-chan struct{}
	release   func()
	result    *dispatchResult
}

type dispatchResult struct {
	registered atomic.Bool
	unsaved    []message.QueuedPrompt
}

func (o *DispatchOrder) Reserve(sessionID string) DispatchSlot {
	done := make(chan struct{})
	prev, _ := o.tails.Swap(sessionID, done)
	previous, _ := prev.(chan struct{})
	return DispatchSlot{
		sessionID: sessionID,
		previous:  previous,
		result:    new(dispatchResult),
		release: sync.OnceFunc(func() {
			close(done)
			o.tails.CompareAndDelete(sessionID, done)
		}),
	}
}

// NOTE: Release on registration, not when the model finishes its turn.
func (s DispatchSlot) Wait(ctx context.Context) context.Context {
	if s.previous != nil {
		<-s.previous
	}
	return context.WithValue(ctx, dispatchKey(s.sessionID), s)
}

// NOTE: Preparation errors release a slot without registering a prompt.
func (s DispatchSlot) Registered() bool {
	return s.result.registered.Load()
}

// NOTE: Read only after Run returns, not when the slot is released.
func (s DispatchSlot) UnsavedPrompts() []message.QueuedPrompt {
	return s.result.unsaved
}

// NOTE: Defer Release to cover failures before registration.
func (s DispatchSlot) Release() {
	s.release()
}

func signalDispatched(ctx context.Context, sessionID string) {
	if slot, ok := ctx.Value(dispatchKey(sessionID)).(DispatchSlot); ok {
		slot.result.registered.Store(true)
		slot.Release()
	}
}
