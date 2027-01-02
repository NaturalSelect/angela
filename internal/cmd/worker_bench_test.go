package cmd

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
)

// BenchmarkExecutionWorkerCold re-execs this test binary through TestMain.
// Time launch through app.install, excluding shutdown and process reaping.
// Go allocation counters cover only the parent process.
func BenchmarkExecutionWorkerCold(b *testing.B) {
	home := b.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "ANGELA_GLOBAL_CONFIG"} {
		b.Setenv(key, home)
	}
	ctx := b.Context()
	opts := shim.Options{Directory: b.TempDir(), Home: home, Switchable: true}
	settings := config.ExecutionSettings{Directory: opts.Directory, Options: &config.Options{DataDirectory: b.TempDir()}}
	install := func(ctx context.Context, client shim.Client) error {
		return client.Request(ctx, "app.install", settings, nil)
	}
	latency := make([]time.Duration, b.N)
	b.ReportAllocs()
	b.StopTimer()
	b.ResetTimer()
	for i := range b.N {
		b.StartTimer()
		start := time.Now()
		s, err := shim.Start(ctx, opts, sandbox.Policy{})
		if err != nil {
			b.Fatal(err)
		}
		err = s.Bind(ctx, nil, install)
		latency[i] = time.Since(start)
		b.StopTimer()
		closeErr := s.Close()
		require.NoError(b, err)
		require.NoError(b, closeErr)
	}
	slices.Sort(latency)
	b.ReportMetric(float64(latency[(b.N-1)/2]), "p50-ns")
	b.ReportMetric(float64(latency[(95*b.N-1)/100]), "p95-ns")
}
