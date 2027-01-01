package shim

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type frameCounter struct {
	bytes, frames atomic.Uint64
}

type measuredPipe struct {
	*os.File
	counter *frameCounter
}

func (w measuredPipe) Write(frame []byte) (int, error) {
	w.counter.frames.Add(1)
	w.counter.bytes.Add(uint64(len(frame)))
	return w.File.Write(frame)
}

func BenchmarkShimInvoke(b *testing.B) {
	// Keep the handler identical and the pipes warm. The mixed workload
	// interleaves short control calls with multi-frame binary round trips.
	echo := func(_ context.Context, _ string, body []byte) ([]byte, error) { return body, nil }
	control := []byte(`{"operation":"stat","path":"example.go"}`)
	mixed := [][]byte{control, control, make([]byte, 4096), control, make([]byte, 256<<10), control, control}
	for _, workload := range []struct {
		name   string
		bodies [][]byte
	}{
		{"control", [][]byte{control}},
		{"mixed", mixed},
	} {
		for _, workers := range []int{1, 5, 16} {
			b.Run(fmt.Sprintf("%s/direct/%d", workload.name, workers), func(b *testing.B) {
				benchmarkInvocations(b, echo, workers, workload.bodies, &frameCounter{})
			})
			b.Run(fmt.Sprintf("%s/pipes/%d", workload.name, workers), func(b *testing.B) {
				counter := &frameCounter{}
				r1, w1 := peerPipe(b)
				r2, w2 := peerPipe(b)
				client := NewPeer(r1, measuredPipe{w2, counter}, nil)
				server := NewPeer(r2, measuredPipe{w1, counter}, echo)
				b.Cleanup(func() { client.Close(); server.Close() })
				benchmarkInvocations(b, client.Call, workers, workload.bodies, counter)
			})
		}
	}
}

func benchmarkInvocations(b *testing.B, invoke Handler, workers int, bodies [][]byte, counter *frameCounter) {
	ctx := b.Context()
	if _, err := invoke(ctx, "invoke", bodies[0]); err != nil {
		b.Fatal(err)
	}
	latency := make([]time.Duration, min(b.N, 65536))
	counter.bytes.Store(0)
	counter.frames.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < b.N; i += workers {
				body := bodies[i%len(bodies)]
				start := time.Now()
				got, err := invoke(ctx, "invoke", body)
				if i < len(latency) {
					latency[i] = time.Since(start)
				}
				if err != nil || len(got) != len(body) {
					b.Errorf("unexpected reply: %d bytes, err=%v", len(got), err)
					return
				}
			}
		})
	}
	wg.Wait()
	b.StopTimer()
	slices.Sort(latency)
	b.ReportMetric(float64(latency[(len(latency)-1)/2]), "p50-ns")
	b.ReportMetric(float64(latency[(95*len(latency)-1)/100]), "p95-ns")
	b.ReportMetric(float64(counter.bytes.Load())/float64(b.N), "wire-B/op")
	b.ReportMetric(float64(counter.frames.Load())/float64(b.N), "frames/op")
}
