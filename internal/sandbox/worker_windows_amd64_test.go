package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestWindowsWorkerCapturedTools(t *testing.T) {
	if _, local := localPSECTest(t); !local {
		return
	}
	cwd, local, later := t.TempDir(), t.TempDir(), t.TempDir()
	bin := filepath.Join(t.TempDir(), "bin")
	writable := filepath.Join(cwd, "tools")
	installed := filepath.Join(local, "Programs", "editor")
	for _, dir := range []string{bin, writable, installed} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	t.Setenv("PATH", bin+";"+bin+";"+writable+";"+os.TempDir())
	t.Setenv("LOCALAPPDATA", local)
	hostTemp := os.TempDir()
	launcher := CaptureWindowsWorkerLaunch()
	cfg := Config{ReadWrite: []string{cwd}, AllowNetwork: true}
	_, _, err := launcher.preparePolicy(cwd, Config{ReadOnly: []string{cwd}, AllowNetwork: true})
	require.ErrorContains(t, err, "read-write directory grant")
	before, wire, err := launcher.preparePolicy(cwd, cfg)
	require.NoError(t, err)
	require.Equal(t, []string{bin, installed}, before.ReadOnly)

	// Neither new installations nor project environment changes can add grants.
	require.NoError(t, os.Mkdir(filepath.Join(local, "Programs", "extra"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(later, "Programs", "other"), 0o700))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LOCALAPPDATA", later)
	t.Setenv("TEMP", later)
	t.Setenv("TMP", later)
	after, nextWire, err := launcher.preparePolicy(cwd, cfg)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, wire, nextWire)
	require.Equal(t, hostTemp, launcher.hostTemp)

	cfg.Deny = []string{filepath.Dir(bin), installed}
	denied, _, err := launcher.preparePolicy(cwd, cfg)
	require.NoError(t, err)
	require.Empty(t, denied.ReadOnly)
	require.Equal(t, cfg.Deny, denied.Deny)
}

func TestWindowsWorkerRejectsChangedToolDirectory(t *testing.T) {
	if _, local := localPSECTest(t); !local {
		return
	}
	root, cwd := t.TempDir(), t.TempDir()
	bin := filepath.Join(root, "tools", "bin")
	require.NoError(t, os.MkdirAll(bin, 0o700))
	t.Setenv("PATH", bin)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	launcher := CaptureWindowsWorkerLaunch()
	cfg := Config{ReadWrite: []string{cwd}, AllowNetwork: true}
	grants, _, err := launcher.preparePolicy(cwd, cfg)
	require.NoError(t, err)
	require.Equal(t, []string{bin}, grants.ReadOnly)

	t.Setenv("PATH", "")
	require.NoError(t, os.Rename(filepath.Dir(bin), filepath.Join(root, "original")))
	_, _, err = launcher.preparePolicy(cwd, cfg)
	require.Error(t, err)
	require.NoError(t, os.MkdirAll(bin, 0o700))
	_, _, err = launcher.preparePolicy(cwd, cfg)
	require.ErrorContains(t, err, "tool directory changed")

	// Even a junction back to the original identity is not a safe ancestor.
	require.NoError(t, os.Remove(bin))
	require.NoError(t, os.Remove(filepath.Dir(bin)))
	system, err := windows.GetSystemDirectory()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), filepath.Join(system, "cmd.exe"), "/d", "/c", "mklink", "/J", "tools", "original")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	_, _, err = launcher.preparePolicy(cwd, cfg)
	require.ErrorContains(t, err, "revalidate PSEC tool directory")
}

func TestWindowsWorkerEmptyBootstrap(t *testing.T) {
	t.Parallel()
	block, err := psecEnvironmentBlock(nil, false)
	require.NoError(t, err)
	require.Equal(t, []uint16{0, 0}, block)
	_, err = psecEnvironmentBlock(nil, true)
	require.ErrorContains(t, err, "PSEC requires")
}

const workerTestRun = "-test.run=^TestWindowsWorker$"

func TestWindowsWorker(t *testing.T) {
	switch flag.Arg(0) {
	case "descendant":
		time.Sleep(time.Minute)
		return
	case "worker":
		confined, err := AcceptWorkerStartup()
		require.NoError(t, err)
		require.Empty(t, os.Getenv(startupPipeEnv))
		require.Equal(t, "worker value", os.Getenv("ANGELA_TEST_WORKER_ENV"))
		fmt.Fprintln(os.Stdout, os.Getpid(), confined)
		var cfg Config
		require.NoError(t, json.NewDecoder(os.Stdin).Decode(&cfg))
		if confined {
			require.NoError(t, EnterWorker(cfg))
			require.True(t, Enforced())
			require.Equal(t, cfg.Deny, CurrentStatus(true).Deny)
			probeWorkerPrograms(t, true)
			_, err := os.ReadFile("denied.exe")
			require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
			cfg.Deny = nil
			require.ErrorContains(t, EnterWorker(cfg), "does not match")
		} else {
			require.ErrorIs(t, EnterWorker(cfg), ErrNotSupported)
			require.False(t, Enforced())
		}
		child := exec.Command(os.Args[0], workerTestRun, "--", "descendant")
		child.Stdout = os.Stdout
		require.NoError(t, child.Start())
		fmt.Fprintln(os.Stdout, child.Process.Pid)
		// Keep the worker alive until the test driver has a descendant handle.
		_, err = io.Copy(io.Discard, os.Stdin)
		require.NoError(t, err)
		return
	}
	exe, local := localPSECTest(t)
	if !local {
		return
	}
	launcher := CaptureWindowsWorkerLaunch()
	for _, mode := range []string{"off", "kill", "cancel", "confined"} {
		t.Run(mode, func(t *testing.T) {
			cwd := t.TempDir()
			var policy Policy
			if mode == "confined" {
				policy.Enabled = true
				policy.Config = Config{
					ReadWrite:    []string{cwd},
					Deny:         []string{filepath.Join(cwd, "denied.exe"), filepath.Join(cwd, "private")},
					AllowNetwork: true,
				}
				_, err := psecForLaunch(policy.Config)
				if errors.Is(err, ErrNotSupported) && os.Getenv("ANGELA_TEST_PSEC") != "1" {
					t.Skip(err)
				}
				require.NoError(t, err)
				installWorkerPrograms(t, cwd, exe)
			}
			stdin, input, err := os.Pipe()
			require.NoError(t, err)
			defer stdin.Close()
			defer input.Close()
			output, stdout, err := os.Pipe()
			require.NoError(t, err)
			defer output.Close()
			defer stdout.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			env := append(os.Environ(), "angela_psec_startup=bogus", "ANGELA_TEST_WORKER_ENV=worker value")
			streams := [3]*os.File{stdin, stdout, os.Stderr}
			pid, wait, kill, err := launcher.Start(ctx, exe, []string{workerTestRun, "--", "worker"}, cwd, env, streams, policy)
			require.NoError(t, err)
			defer kill()
			require.NoError(t, stdin.Close())
			require.NoError(t, stdout.Close())
			var hello int
			var confined bool
			_, err = fmt.Fscanln(output, &hello, &confined)
			require.NoError(t, err)
			require.Equal(t, pid, hello)
			require.Equal(t, policy.Enabled, confined)
			require.NoError(t, json.NewEncoder(input).Encode(policy.Config))
			var descendant uint32
			_, err = fmt.Fscanln(output, &descendant)
			require.NoError(t, err)
			process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, descendant)
			require.NoError(t, err)
			defer windows.CloseHandle(process)
			switch mode {
			case "kill":
				require.NoError(t, kill())
				require.Error(t, wait())
			case "cancel":
				cancel()
				require.Error(t, wait())
			default:
				require.NoError(t, input.Close())
				// The descendant holds stdout open. Reaping must not require wait.
				_, err := io.Copy(io.Discard, output)
				require.NoError(t, err)
				require.NoError(t, wait())
			}
			require.NoError(t, kill())
			status, err := windows.WaitForSingleObject(process, 0)
			require.NoError(t, err)
			require.EqualValues(t, windows.WAIT_OBJECT_0, status)
		})
	}
}
