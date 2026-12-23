package agent

import (
	"context"
	"sync"
)

// NOTE: Translation jobs serialize per session while different sessions run concurrently.
type replyTranslations struct {
	mu    sync.Mutex
	tails map[string]chan struct{}
}

func (r *replyTranslations) enqueue(sessionID string, job func()) {
	done := make(chan struct{})

	r.mu.Lock()
	if r.tails == nil {
		r.tails = make(map[string]chan struct{})
	}
	previous := r.tails[sessionID]
	r.tails[sessionID] = done
	r.mu.Unlock()

	go func() {
		if previous != nil {
			<-previous
		}
		job()
		close(done)

		r.mu.Lock()
		if r.tails[sessionID] == done {
			delete(r.tails, sessionID)
		}
		r.mu.Unlock()
	}()
}

func (r *replyTranslations) wait(ctx context.Context, sessionID string) error {
	r.mu.Lock()
	tail := r.tails[sessionID]
	r.mu.Unlock()
	if tail == nil {
		return nil
	}
	select {
	case <-tail:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
