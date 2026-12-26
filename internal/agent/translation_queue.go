package agent

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/NaturalSelect/angela/internal/message"
)

const translationWriteTimeout = 5 * time.Second

type replyTranslation struct {
	messageID string
	languages message.TranslationLanguages
	done      chan struct{}
	cancel    context.CancelFunc
	text      string
}

// NOTE: Serialize replies within a session, not across sessions.
type translationJobs struct {
	mu          sync.Mutex
	closed      bool
	pending     map[string][]*replyTranslation
	compactions map[string]*translationCompaction
}

func (r *translationJobs) enqueue(ctx context.Context, sessionID, messageID string, job func(context.Context) string) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	reply := &replyTranslation{
		messageID: messageID,
		languages: message.TranslationLanguagesFromContext(ctx),
		done:      make(chan struct{}),
		cancel:    cancel,
	}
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
		if ctx.Err() == nil {
			reply.text = job(ctx)
		}
		cancel()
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

func (r *translationJobs) shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	var tails []chan struct{}
	for _, task := range r.compactions {
		task.cancel()
		tails = append(tails, task.done)
	}
	for _, queue := range r.pending {
		for _, reply := range queue {
			reply.cancel()
		}
		tails = append(tails, queue[len(queue)-1].done)
	}
	r.mu.Unlock()
	// NOTE: Each tail waits for all earlier writes in its session.
	for _, done := range tails {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *translationJobs) firstPending(sessionID string) *replyTranslation {
	r.mu.Lock()
	defer r.mu.Unlock()
	if queue := r.pending[sessionID]; len(queue) > 0 {
		return queue[0]
	}
	return nil
}

func (r *translationJobs) snapshot(sessionID string) []*replyTranslation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pending[sessionID])
}

func (r *translationJobs) wait(ctx context.Context, sessionID string) error {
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
