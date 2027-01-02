package shim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func peerPipe(t testing.TB) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		r.Close()
		w.Close()
	})
	return r, w
}

func peerPair(t testing.TB, left, right Handler) (*Peer, *Peer) {
	t.Helper()
	r1, w1 := peerPipe(t)
	r2, w2 := peerPipe(t)
	a, b := NewPeer(r1, w2, left), NewPeer(r2, w1, right)
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	return a, b
}

func awaitPeer[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer")
		var zero T
		return zero
	}
}

func asyncCall(ctx context.Context, p *Peer, method string, body []byte) <-chan result {
	done := make(chan result, 1)
	go func() {
		data, err := p.Call(ctx, method, body)
		done <- result{body: data, err: err}
	}()
	return done
}

func TestPeerConcurrentDuplex(t *testing.T) {
	t.Parallel()
	echo := func(_ context.Context, method string, body []byte) ([]byte, error) {
		return append([]byte(method), body...), nil
	}
	a, b := peerPair(t, echo, echo)
	var calls []<-chan result
	var want [][]byte
	for i, size := range []int{0, 1, 4096, chunkSize - 1, chunkSize, chunkSize + 1, 1 << 20} {
		for side, p := range []*Peer{a, b} {
			method := fmt.Sprintf("echo/%d/%d", i, side)
			body := bytes.Repeat([]byte{byte(i + side*128)}, size)
			calls = append(calls, asyncCall(t.Context(), p, method, body))
			want = append(want, append([]byte(method), body...))
		}
	}
	for i, call := range calls {
		r := awaitPeer(t, call)
		require.NoError(t, r.err)
		require.True(t, bytes.Equal(want[i], r.body))
	}
}

func TestPeerBlockedCallback(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	worker := make(chan *Peer, 1)
	a, b := peerPair(t, func(ctx context.Context, method string, _ []byte) ([]byte, error) {
		if method == "callback" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []byte(method), nil
	}, func(ctx context.Context, method string, _ []byte) ([]byte, error) {
		if method == "invoke" {
			return (<-worker).Call(ctx, "callback", nil)
		}
		return []byte(method), nil
	})
	worker <- b
	outer := asyncCall(t.Context(), a, "invoke", nil)
	awaitPeer(t, entered)
	for _, p := range []*Peer{a, b} {
		r := awaitPeer(t, asyncCall(t.Context(), p, "ping", nil))
		require.NoError(t, r.err)
		require.Equal(t, "ping", string(r.body))
	}
	close(release)
	r := awaitPeer(t, outer)
	require.NoError(t, r.err)
	require.Equal(t, "callback", string(r.body))
}

func TestPeerCancelWaitsForCommittedResult(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	p, _ := peerPair(t, nil, func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return []byte("committed"), nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	call := asyncCall(ctx, p, "commit", nil)
	awaitPeer(t, entered)
	cancel()
	awaitPeer(t, canceled)
	select {
	case <-call:
		t.Fatal("call returned before handler finished")
	default:
	}
	release <- struct{}{}
	r := awaitPeer(t, call)
	require.NoError(t, r.err)
	require.Equal(t, "committed", string(r.body))
}

func TestPeerCancellationErrors(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	p, _ := peerPair(t, nil, func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	call := asyncCall(ctx, p, "wait", nil)
	awaitPeer(t, entered)
	cancel()
	require.ErrorIs(t, awaitPeer(t, call).err, context.Canceled)
	_, err := p.Call(ctx, "already-canceled", nil)
	require.ErrorIs(t, err, context.Canceled)

	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	call = asyncCall(ctx, p, "wait", nil)
	awaitPeer(t, entered)
	require.ErrorIs(t, awaitPeer(t, call).err, context.DeadlineExceeded)
}

func TestPeerControl(t *testing.T) {
	t.Parallel()
	type input struct {
		N int `json:"n"`
	}
	double := Handle(func(_ context.Context, v input) (int, error) {
		return 2 * v.N, nil
	})
	p, other := peerPair(t, nil, func(ctx context.Context, _ string, body []byte) ([]byte, error) {
		return double(ctx, body)
	})
	var out int
	require.NoError(t, p.Request(t.Context(), "double", input{21}, &out))
	require.Equal(t, 42, out)
	require.NoError(t, p.Request(t.Context(), "double", nil, nil))
	require.Error(t, p.Request(t.Context(), "double", make(chan int), nil))
	require.Error(t, p.Request(t.Context(), "double", 1, nil))
	require.Error(t, p.Request(t.Context(), "double", input{}, new(string)))
	require.ErrorContains(t, other.Request(t.Context(), "unknown", nil, nil), "unknown")
	require.NoError(t, p.Err())
}

func TestPeerRemoteErrors(t *testing.T) {
	t.Parallel()
	_, missing := os.Stat(t.TempDir() + "/missing")
	failures := map[string]error{
		"missing":    missing,
		"permission": fmt.Errorf("open: %w", os.ErrPermission),
		"timeout":    fmt.Errorf("wait: %w", context.DeadlineExceeded),
		"cancel":     fmt.Errorf("stopped: %w", context.Canceled),
		"generic":    errors.New("plain error message"),
	}
	p, _ := peerPair(t, nil, func(_ context.Context, method string, _ []byte) ([]byte, error) {
		return nil, failures[method]
	})
	_, err := p.Call(t.Context(), "missing", nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.True(t, os.IsNotExist(err))
	require.ErrorContains(t, err, "missing")
	_, err = p.Call(t.Context(), "permission", nil)
	require.ErrorIs(t, err, os.ErrPermission)
	require.True(t, os.IsPermission(err))
	_, err = p.Call(t.Context(), "timeout", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = p.Call(t.Context(), "cancel", nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = p.Call(t.Context(), "generic", nil)
	require.EqualError(t, err, "plain error message")
}

func TestPeerDeath(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)
	wait := func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		entered <- struct{}{}
		<-ctx.Done()
		stopped <- struct{}{}
		return nil, ctx.Err()
	}
	a, b := peerPair(t, wait, wait)
	fromA := asyncCall(t.Context(), a, "wait", nil)
	fromB := asyncCall(t.Context(), b, "wait", nil)
	awaitPeer(t, entered)
	awaitPeer(t, entered)
	require.NoError(t, b.Close())
	awaitPeer(t, a.Done())
	awaitPeer(t, b.Done())
	awaitPeer(t, stopped)
	awaitPeer(t, stopped)
	require.ErrorIs(t, a.Err(), io.EOF)
	require.ErrorIs(t, awaitPeer(t, fromA).err, io.EOF)
	require.ErrorIs(t, awaitPeer(t, fromB).err, io.ErrClosedPipe)
	_, err := a.Call(t.Context(), "retry", nil)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, a.Close())
	require.NoError(t, b.Close())
}
