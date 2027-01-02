package shim

import (
	"bufio"
	"container/list"
	"errors"
	"fmt"
	"io"
)

// The caller holds p.mu. New requests enter the queue in ID order.
func (p *Peer) enqueue(kind frameKind, id uint64, code status, method string, body []byte) *list.Element {
	m := &packet{
		frameHeader: frameHeader{kind: kind, id: id, code: code, methodLen: len(method), size: len(body)},
		method:      method,
		body:        body,
	}
	p.queuedBytes += m.size
	e := p.queue.PushBack(m)
	p.ready.Signal()
	return e
}

// Stage just one frame per turn, rotating unfinished messages to the back.
// Copy under the lock so even a concurrent shutdown can safely release a
// caller's body while the write is blocked in the kernel.
func (p *Peer) nextFrame(buf []byte) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.queue.Len() == 0 && p.err == nil {
		p.ready.Wait()
	}
	if p.err != nil {
		return 0
	}
	e := p.queue.Front()
	m := e.Value.(*packet)
	n := m.stageFrame(buf)
	if m.offset < m.size {
		p.queue.MoveToBack(e)
		return n
	}
	p.queue.Remove(e)
	p.queuedBytes -= m.size
	switch m.kind {
	case requestFrame:
		p.pending[m.id].sending = nil
	case replyFrame:
		delete(p.incoming, m.id)
	}
	return n
}

func (p *Peer) writeLoop() {
	buf := make([]byte, headerSize+maxMethod+chunkSize)
	for {
		n := p.nextFrame(buf)
		if n == 0 {
			return
		}
		written, err := p.w.Write(buf[:n])
		if err == nil && written != n {
			err = io.ErrShortWrite
		}
		if err != nil {
			p.shutdown(fmt.Errorf("shim: write frame: %w", err))
			return
		}
	}
}

// Reserve the declared size before allocation, including incomplete
// replies and requests retained by running handlers. Empty messages also
// count against the per-direction outstanding request limit.
func (p *Peer) reserve(h frameHeader) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if p.receivedBytes+h.size > maxBuffered {
		return errCapacity
	}
	if h.kind == requestFrame {
		if len(p.incoming) >= maxInFlight {
			return errCapacity
		}
		p.incoming[h.id] = nil
	} else if call := p.pending[h.id]; call == nil || call.sending != nil {
		return fmt.Errorf("shim: unexpected reply %d", h.id)
	}
	p.receivedBytes += h.size
	return nil
}

type packetKey struct {
	kind frameKind
	id   uint64
}

func (p *Peer) readLoop() error {
	r := bufio.NewReaderSize(p.r, maxMethod)
	partial := make(map[packetKey]*packet)
	var lastRequest uint64
	var header [headerSize]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return err
		}
		h, err := decodeHeader(header[:])
		if err != nil {
			return err
		}
		if h.kind == cancelFrame {
			if h.id > lastRequest {
				return errors.New("shim: cancellation for an unknown request")
			}
			p.cancelIncoming(h, partial)
			continue
		}

		key := packetKey{h.kind, h.id}
		m := partial[key]
		if m == nil {
			if h.offset != 0 {
				return errors.New("shim: unexpected continuation")
			}
			if h.kind == requestFrame {
				if h.id <= lastRequest {
					return errors.New("shim: repeated or out-of-order request")
				}
				lastRequest = h.id
			}
			if err := p.reserve(h); err != nil {
				return err
			}
			m = &packet{frameHeader: h, body: make([]byte, h.size)}
		} else if m.frameHeader != h {
			return errors.New("shim: inconsistent continuation header")
		}
		if err := m.readPayload(r); err != nil {
			return err
		}
		if m.offset < m.size {
			partial[key] = m
			continue
		}
		delete(partial, key)
		if m.kind == requestFrame {
			p.serve(m)
		} else {
			p.deliver(m)
		}
	}
}

func (p *Peer) cancelIncoming(h frameHeader, partial map[packetKey]*packet) {
	key := packetKey{requestFrame, h.id}
	cause := h.code.remoteError(nil)
	if m := partial[key]; m != nil {
		delete(partial, key)
		p.respond(m, nil, cause)
		return
	}
	// A late cancellation may cross a reply already on its way out.
	p.mu.Lock()
	cancel := p.incoming[h.id]
	p.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

func (p *Peer) deliver(m *packet) {
	r := result{body: m.body}
	if m.code != statusOK {
		r = result{err: m.code.remoteError(m.body)}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return
	}
	p.receivedBytes -= m.size
	call := p.pending[m.id]
	delete(p.pending, m.id)
	call.result <- r
}
