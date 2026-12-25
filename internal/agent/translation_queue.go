package agent

import (
	"context"
	"slices"
	"sync"
)

type replyTranslation struct {
	messageID string
	done      chan struct{}
	text      string
}

// NOTE: Serialize replies within a session, not across sessions.
type replyTranslations struct {
	mu      sync.Mutex
	pending map[string][]*replyTranslation
}

func (r *replyTranslations) enqueue(sessionID, messageID string, job func() string) {
	reply := &replyTranslation{messageID: messageID, done: make(chan struct{})}
	r.mu.Lock()
	if r.pending == nil {
		r.pending = make(map[string][]*replyTranslation)
	}
	queue := r.pending[sessionID]
	var previous chan struct{}
	if len(queue) > 0 {
		previous = queue[len(queue)-1].done
	}
	r.pending[sessionID] = append(queue, reply)
	r.mu.Unlock()

	go func() {
		if previous != nil {
			<-previous
		}
		reply.text = job()
		r.mu.Lock()
		queue := r.pending[sessionID]
		if len(queue) == 1 {
			delete(r.pending, sessionID)
		} else {
			queue[0] = nil
			r.pending[sessionID] = queue[1:]
		}
		close(reply.done)
		r.mu.Unlock()
	}()
}

func (r *replyTranslations) snapshot(sessionID string) []*replyTranslation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pending[sessionID])
}

func (r *replyTranslations) wait(ctx context.Context, sessionID string) error {
	queue := r.snapshot(sessionID)
	if len(queue) == 0 {
		return nil
	}
	select {
	case <-queue[len(queue)-1].done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
