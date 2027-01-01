package shim

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

func TestWorkerSessionCrash(t *testing.T) {
	t.Parallel()
	// Isolate subreaping and the unrelated group from the test runner.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	image, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, image, "-test.run=^TestWorkerSessionHelper$", "--", "driver")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestWorkerSessionHelper(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		t.Skip("subprocess helper")
	}
	const run = "-test.run=^TestWorkerSessionHelper$"
	image, err := os.Executable()
	require.NoError(t, err)
	job := exec.CommandContext(t.Context(), image, run, "--", "job")
	job.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	switch os.Args[len(os.Args)-1] {
	case "job":
		// Only the driver owns the write end, even after the worker crashes.
		_, err := io.Copy(io.Discard, os.Stdin)
		require.NoError(t, err)
		return
	case "worker":
		job.Stdin = os.Stdin
		require.NoError(t, job.Start())
		pid := job.Process.Pid
		sid, err := unix.Getsid(pid)
		require.NoError(t, err)
		group, err := unix.Getpgid(pid)
		require.NoError(t, err)
		require.Equal(t, os.Getpid(), sid)
		require.Equal(t, pid, group)
		require.NotEqual(t, sid, group)
		fmt.Fprintln(os.Stdout, pid)
		os.Exit(31)
	case "driver":
		// Keep the orphan as a zombie until the supervisor finishes cleanup,
		// then collect it ourselves rather than depending on PID 1.
		sid, err := unix.Getsid(0)
		require.NoError(t, err)
		require.Equal(t, os.Getpid(), sid)
		require.ErrorContains(t, drainSession(sid), "invalid worker session")
		require.NoError(t, unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	default:
		t.Skip("subprocess helper")
	}

	// The unrelated job must exit normally on EOF, not from a signal.
	input, err := job.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, job.Start())
	defer func() {
		_ = input.Close()
		require.NoError(t, job.Wait())
	}()

	in, hold, err := os.Pipe()
	require.NoError(t, err)
	defer hold.Close()
	out, report, err := os.Pipe()
	require.NoError(t, err)
	defer out.Close()
	s := Supervisor{image: image}
	p, err := s.spawn([]string{run, "--", "worker"}, [3]*os.File{in, report, os.Stderr}, sandbox.Policy{})
	_ = in.Close()
	_ = report.Close()
	require.NoError(t, err)
	var pid int
	_, err = fmt.Fscan(out, &pid)
	require.NoError(t, err)
	require.Greater(t, pid, 1)
	select {
	case <-p.done:
		require.NoError(t, p.waitErr)
	case <-time.After(4 * time.Second):
		t.Fatal("worker session cleanup did not finish")
	}
	var status unix.WaitStatus
	got, err := unix.Wait4(pid, &status, unix.WNOHANG, nil)
	require.NoError(t, err)
	require.Equal(t, pid, got, "worker left a live job behind")
	require.Equal(t, unix.SIGKILL, status.Signal())
	require.NoError(t, p.kill(), "late termination must be harmless")
}

func TestWorkerSessionProcStat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state   string
		threads int
		live    bool
	}{
		{"S", 1, true},
		{"T", 1, true},
		{"Z", 1, false},
		{"Z", 2, true},
		{"X", 1, false},
	} {
		stat := fmt.Sprintf("42 (job) Z\n) %s 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 %d", tc.state, tc.threads)
		live, err := procStatLive([]byte(stat))
		require.NoError(t, err)
		require.Equal(t, tc.live, live)
	}
	_, err := procStatLive([]byte("42 (truncated) Z"))
	require.Error(t, err)
}
