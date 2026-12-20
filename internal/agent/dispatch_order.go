package agent

import (
	"context"
	"sync"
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
}

func (o *DispatchOrder) Reserve(sessionID string) DispatchSlot {
	done := make(chan struct{})
	prev, _ := o.tails.Swap(sessionID, done)
	previous, _ := prev.(chan struct{})
	return DispatchSlot{
		sessionID: sessionID,
		previous:  previous,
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
	return context.WithValue(ctx, dispatchKey(s.sessionID), s.release)
}

// NOTE: Defer Release to cover failures before registration.
func (s DispatchSlot) Release() {
	s.release()
}

func signalDispatched(ctx context.Context, sessionID string) {
	if release, ok := ctx.Value(dispatchKey(sessionID)).(func()); ok {
		release()
	}
}
