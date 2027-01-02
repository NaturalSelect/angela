//go:build unix

package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRunOutputFIFOWithoutReader(t *testing.T) {
	isolateSessionEnv(t)
	t.Setenv("ANGELA_TEST_RUN_ATTACH", "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	fifo := filepath.Join(t.TempDir(), "answer")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRunAttach$", "--", "run", "--output", fifo)
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err())
	require.Error(t, err)
	require.Contains(t, string(out), "No prompt provided")
}
