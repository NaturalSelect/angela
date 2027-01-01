package shim

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Pause the first write after staging but before touching the real pipe.
type gatedWriter struct {
	io.WriteCloser
	frames  chan frameHeader
	release chan struct{}
}

func (w *gatedWriter) Write(data []byte) (int, error) {
	h, err := decodeHeader(data)
	if err != nil {
		return 0, err
	}
	if len(data) != headerSize+h.methodLen+min(chunkSize, h.size-h.offset) {
		return 0, io.ErrShortWrite
	}
	w.frames <- h
	<-w.release
	return w.WriteCloser.Write(data)
}

func gatedPeers(t *testing.T, handler Handler) (*Peer, *Peer, <-chan frameHeader, func()) {
	t.Helper()
	r1, w1 := peerPipe(t)
	r2, w2 := peerPipe(t)
	w := &gatedWriter{w2, make(chan frameHeader, 16), make(chan struct{})}
	release := sync.OnceFunc(func() { close(w.release) })
	a, b := NewPeer(r1, w, handler), NewPeer(r2, w1, handler)
	t.Cleanup(func() {
		release()
		a.Close()
		b.Close()
	})
	return a, b, w.frames, release
}

func TestPeerFairStreaming(t *testing.T) {
	t.Parallel()
	a, b, frames, release := gatedPeers(t, func(_ context.Context, method string, _ []byte) ([]byte, error) {
		return []byte(method), nil
	})
	bulk := asyncCall(t.Context(), a, "bulk", make([]byte, 6*chunkSize))
	first := awaitPeer(t, frames)
	control := asyncCall(t.Context(), a, "control", []byte("ping"))
	reverse := asyncCall(t.Context(), b, "reverse", nil)
	require.Eventually(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.queue.Len() == 3
	}, 5*time.Second, time.Millisecond)
	release()

	// At most one more bulk chunk before both short frames get a turn.
	second := awaitPeer(t, frames)
	require.Equal(t, first.id, second.id)
	require.Equal(t, chunkSize, second.offset)
	third, fourth := awaitPeer(t, frames), awaitPeer(t, frames)
	require.ElementsMatch(t, []frameKind{requestFrame, replyFrame}, []frameKind{third.kind, fourth.kind})
	require.Zero(t, third.offset)
	require.Zero(t, fourth.offset)
	for method, call := range map[string]<-chan result{"control": control, "reverse": reverse, "bulk": bulk} {
		r := awaitPeer(t, call)
		require.NoError(t, r.err)
		require.Equal(t, method, string(r.body))
	}
}

func TestPeerCancelsPartialMessage(t *testing.T) {
	t.Parallel()
	a, _, frames, release := gatedPeers(t, func(_ context.Context, method string, _ []byte) ([]byte, error) {
		if method == "bulk" {
			t.Error("dispatched a withdrawn request")
		}
		return nil, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bulk := asyncCall(ctx, a, "bulk", make([]byte, 4*chunkSize))
	awaitPeer(t, frames)
	cancel()
	require.Eventually(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.queuedBytes == 0
	}, 5*time.Second, time.Millisecond)
	release()
	require.Equal(t, cancelFrame, awaitPeer(t, frames).kind)
	require.ErrorIs(t, awaitPeer(t, bulk).err, context.Canceled)
	require.NoError(t, awaitPeer(t, asyncCall(t.Context(), a, "ping", nil)).err)
}

func TestPeerEOFWithBlockedWriter(t *testing.T) {
	t.Parallel()
	a, b, frames, _ := gatedPeers(t, nil)
	call := asyncCall(t.Context(), a, "bulk", make([]byte, 2*chunkSize))
	awaitPeer(t, frames)
	require.NoError(t, b.w.Close())
	awaitPeer(t, a.Done())
	require.ErrorIs(t, awaitPeer(t, call).err, io.EOF)
}

func TestPeerMessageLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("sends a 64 MiB message")
	}
	p, _ := peerPair(t, nil, func(_ context.Context, _ string, body []byte) ([]byte, error) {
		if len(body) != maxMessage {
			return nil, io.ErrUnexpectedEOF
		}
		return []byte{body[len(body)-1]}, nil
	})
	body := make([]byte, maxMessage+1)
	body[maxMessage-1] = 0xff
	_, err := p.Call(t.Context(), "large", body)
	require.ErrorIs(t, err, errMessageSize)
	got, err := p.Call(t.Context(), "large", body[:maxMessage])
	require.NoError(t, err)
	require.Equal(t, []byte{0xff}, got)
}

func TestPeerAggregateLimit(t *testing.T) {
	t.Parallel()
	p := &Peer{incoming: make(map[uint64]context.CancelCauseFunc)}
	h := frameHeader{kind: requestFrame, size: maxMessage}
	for range maxBuffered / maxMessage {
		h.id++
		require.NoError(t, p.reserve(h))
	}
	h.id++
	h.size = 1
	require.ErrorIs(t, p.reserve(h), errCapacity)
}

func TestPeerProtocolErrors(t *testing.T) {
	t.Parallel()
	encode := func(h frameHeader, payload ...byte) []byte {
		buf := make([]byte, headerSize)
		h.encode(buf)
		return append(buf, payload...)
	}
	empty := encode(frameHeader{kind: requestFrame, id: 1, methodLen: 1}, 'm')
	partial := encode(frameHeader{kind: requestFrame, id: 1, methodLen: 1, size: chunkSize + 1}, make([]byte, chunkSize+1)...)
	badOffset := encode(frameHeader{kind: requestFrame, id: 1, size: chunkSize + 1, offset: 1})
	for name, input := range map[string][]byte{
		"magic":        make([]byte, headerSize),
		"kind":         encode(frameHeader{kind: 255, id: 1}),
		"ID":           encode(frameHeader{kind: requestFrame, methodLen: 1}),
		"method":       encode(frameHeader{kind: requestFrame, id: 1, methodLen: maxMethod + 1}),
		"size":         encode(frameHeader{kind: requestFrame, id: 1, methodLen: 1, size: maxMessage + 1}),
		"reply":        encode(frameHeader{kind: replyFrame, id: 1}),
		"status":       encode(frameHeader{kind: replyFrame, id: 1, code: 99}),
		"cancel":       encode(frameHeader{kind: cancelFrame, id: 1, code: statusCanceled}),
		"replay":       append(empty, empty...),
		"continuation": append(partial, badOffset...),
		"truncated":    encode(frameHeader{kind: requestFrame, id: 1, methodLen: 1, size: 2}, 'm', 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, sender := peerPipe(t)
			_, w := peerPipe(t)
			p := NewPeer(r, w, nil)
			defer p.Close()
			_, err := sender.Write(input)
			require.NoError(t, err)
			require.NoError(t, sender.Close())
			awaitPeer(t, p.Done())
			require.ErrorContains(t, p.Err(), "shim:")
		})
	}
}
