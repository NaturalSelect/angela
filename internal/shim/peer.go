package shim

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Handler serves one request. Calls may run concurrently, including while
// a previous handler waits for a call back to the other peer.
type Handler func(context.Context, string, []byte) ([]byte, error)

const (
	maxInFlight = 1024
	maxBuffered = 256 << 20
)

var errCapacity = errors.New("shim: too many in-flight messages or bytes")

type result struct {
	body []byte
	err  error
}

type pendingCall struct {
	sending *list.Element
	result  chan result
}

// Peer owns a pair of trusted, oppositely directed pipes. It never retries
// a call: losing the connection need not mean the operation failed.
type Peer struct {
	r       io.ReadCloser
	w       io.WriteCloser
	handler Handler
	ctx     context.Context
	stop    context.CancelFunc

	mu            sync.Mutex
	err           error
	nextID        uint64
	pending       map[uint64]*pendingCall
	incoming      map[uint64]context.CancelCauseFunc
	ready         sync.Cond
	queue         list.List
	queuedBytes   int
	receivedBytes int
}

// NewPeer starts serving both directions. A nil handler rejects requests.
func NewPeer(r io.ReadCloser, w io.WriteCloser, handler Handler) *Peer {
	ctx, stop := context.WithCancel(context.Background())
	p := &Peer{
		r: r, w: w, handler: handler,
		ctx: ctx, stop: stop,
		pending:  make(map[uint64]*pendingCall),
		incoming: make(map[uint64]context.CancelCauseFunc),
	}
	p.ready.L = &p.mu
	go p.writeLoop()
	go func() {
		p.shutdown(p.readLoop())
	}()
	return p
}

// Call sends an opaque body. Once dispatched, cancellation asks the handler
// to stop but still waits for its terminal reply. A committed success wins.
func (p *Peer) Call(ctx context.Context, method string, body []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(method) == 0 || len(method) > maxMethod {
		return nil, errors.New("shim: invalid method length")
	}
	if len(body) > maxMessage {
		return nil, errMessageSize
	}

	p.mu.Lock()
	if err := p.err; err != nil {
		p.mu.Unlock()
		return nil, err
	}
	if len(p.pending) >= maxInFlight || p.queuedBytes+len(body) > maxBuffered {
		p.mu.Unlock()
		return nil, errCapacity
	}
	p.nextID++
	id := p.nextID
	call := &pendingCall{result: make(chan result, 1)}
	p.pending[id] = call
	call.sending = p.enqueue(requestFrame, id, statusOK, method, body)
	p.mu.Unlock()

	select {
	case r := <-call.result:
		return r.body, r.err
	case <-ctx.Done():
		p.cancelCall(id, ctx.Err())
		r := <-call.result
		return r.body, r.err
	}
}

func (p *Peer) cancelCall(id uint64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	call := p.pending[id]
	if call == nil {
		return
	}
	if call.sending != nil {
		// Withdraw the unsent tail. If not even the first frame went out,
		// the other side has no state to cancel.
		m := p.queue.Remove(call.sending).(*packet)
		p.queuedBytes -= m.size
		call.sending = nil
		if m.offset == 0 {
			delete(p.pending, id)
			call.result <- result{err: err}
			return
		}
	}
	p.enqueue(cancelFrame, id, errorStatus(err), "", nil)
}

// Request is the JSON control-message counterpart of Call. A nil out
// discards the reply, not the error.
func (p *Peer) Request(ctx context.Context, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	body, err = p.Call(ctx, method, body)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// Handle adapts a typed JSON method for use in a Handler's dispatch table.
func Handle[In, Out any](fn func(context.Context, In) (Out, error)) func(context.Context, []byte) ([]byte, error) {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var in In
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}
}

// Done closes on the first transport failure or explicit Close.
func (p *Peer) Done() <-chan struct{} { return p.ctx.Done() }

// Err reports why the peer stopped, or nil while it is running.
func (p *Peer) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Close stops serving, cancels handlers and releases both pipes.
func (p *Peer) Close() error { return p.shutdown(io.ErrClosedPipe) }

func (p *Peer) shutdown(err error) error {
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		return nil
	}
	p.err = err
	p.stop()
	for _, call := range p.pending {
		call.result <- result{err: err}
	}
	p.pending = nil
	p.incoming = nil
	p.queue.Init()
	p.ready.Signal()
	p.mu.Unlock()
	return errors.Join(p.r.Close(), p.w.Close())
}

func (p *Peer) serve(m *packet) {
	ctx, cancel := context.WithCancelCause(p.ctx)
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		cancel(nil)
		return
	}
	p.incoming[m.id] = cancel
	p.mu.Unlock()

	go func() {
		defer cancel(nil)
		if p.handler == nil {
			p.respond(m, nil, fmt.Errorf("shim: no handler for %q", m.method))
			return
		}
		body, err := p.handler(ctx, m.method, m.body)
		if errors.Is(err, context.Canceled) && context.Cause(ctx) == context.DeadlineExceeded {
			err = context.DeadlineExceeded
		}
		p.respond(m, body, err)
	}()
}

func (p *Peer) respond(m *packet, body []byte, err error) {
	if err == nil && len(body) > maxMessage {
		err = errMessageSize
	}
	code := statusOK
	if err != nil {
		code, body = encodeError(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return
	}
	p.receivedBytes -= m.size
	p.incoming[m.id] = nil
	if p.queuedBytes+len(body) > maxBuffered {
		code, body = statusCapacity, nil
	}
	p.enqueue(replyFrame, m.id, code, "", body)
}
