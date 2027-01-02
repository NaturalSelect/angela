package sandbox

import (
	"context"
	"encoding/json"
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

	"github.com/NaturalSelect/angela/internal/sandbox/internal/psec"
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
	_, err := launcher.preparePolicy(cwd, Config{ReadOnly: []string{cwd}, AllowNetwork: true}, psec.Support{})
	require.ErrorContains(t, err, "read-write directory grant")
	before, err := launcher.preparePolicy(cwd, cfg, psec.Support{})
	require.NoError(t, err)
	require.Equal(t, longTestPath(t, cwd), before.workingDir)
	require.Equal(t, []string{longTestPath(t, bin), longTestPath(t, installed)}, before.grants.ReadOnly)

	// Neither new installations nor project environment changes can add grants.
	require.NoError(t, os.Mkdir(filepath.Join(local, "Programs", "extra"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(later, "Programs", "other"), 0o700))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LOCALAPPDATA", later)
	t.Setenv("TEMP", later)
	t.Setenv("TMP", later)
	after, err := launcher.preparePolicy(cwd, cfg, psec.Support{})
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, hostTemp, launcher.hostTemp)

	cfg.Deny = []string{filepath.Dir(bin), installed}
	unsupported, err := launcher.preparePolicy(cwd, cfg, psec.Support{})
	require.ErrorIs(t, err, ErrNotSupported)
	require.Nil(t, unsupported.wire)
	support := psec.Support{Features: psec.FeatureFilesystemDeny}
	baseline, err := launcher.preparePolicy(cwd, cfg, support)
	require.NoError(t, err)
	require.Empty(t, baseline.grants.ReadOnly)
	require.Equal(t, []string{longTestPath(t, filepath.Dir(bin)), longTestPath(t, installed)}, baseline.grants.Deny)
	support.Minor = 1
	support.Features |= psec.FeatureNetworkIngress
	current, err := launcher.preparePolicy(cwd, cfg, support)
	require.NoError(t, err)
	require.Equal(t, baseline.grants, current.grants)
	require.NotEqual(t, baseline.wire, current.wire)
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
	policy, err := launcher.preparePolicy(cwd, cfg, psec.Support{})
	require.NoError(t, err)
	require.Equal(t, []string{longTestPath(t, bin)}, policy.grants.ReadOnly)

	t.Setenv("PATH", "")
	require.NoError(t, os.Rename(filepath.Dir(bin), filepath.Join(root, "original")))
	_, err = launcher.preparePolicy(cwd, cfg, psec.Support{})
	require.Error(t, err)
	require.NoError(t, os.MkdirAll(bin, 0o700))
	_, err = launcher.preparePolicy(cwd, cfg, psec.Support{})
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
	_, err = launcher.preparePolicy(cwd, cfg, psec.Support{})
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
			status := CurrentStatus(true)
			require.True(t, status.Active)
			require.Equal(t, BackendPSEC, status.Backend)
			require.Equal(t, cfg.Deny, status.Deny)
			require.NoError(t, os.WriteFile("inside", []byte("worker"), 0o600))
			require.ErrorIs(t, os.WriteFile("../outside", nil, 0o600), windows.ERROR_ACCESS_DENIED)
			probeWorkerPrograms(t, len(cfg.Deny) > 0)
			if len(cfg.Deny) > 0 {
				_, err := os.ReadFile("denied.exe")
				require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
			}
			cfg.Deny = []string{filepath.Join(cfg.ReadWrite[0], "allowed.exe")}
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
	for _, mode := range []string{"off", "kill", "cancel", "grants", "confined"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			cwd := filepath.Join(root, "workspace")
			require.NoError(t, os.Mkdir(cwd, 0o700))
			outside := filepath.Join(root, "outside")
			var policy Policy
			if mode == "grants" || mode == "confined" {
				api := requirePSECHost(t, mode == "confined")
				installWorkerPrograms(t, cwd, exe)
				require.NoError(t, os.WriteFile(outside, []byte("host"), 0o600))
				cfg := Config{ReadWrite: []string{cwd}, AllowNetwork: true}
				denied := filepath.Join(cwd, "denied.exe")
				if mode == "confined" {
					cfg.Deny = []string{denied, filepath.Join(cwd, "private")}
				} else if !api.support.SupportsFilesystemDeny() {
					unsupported := cfg
					unsupported.Deny = []string{denied}
					require.ErrorIs(t, launcher.Preflight(cwd, unsupported), ErrNotSupported)
				}
				var err error
				policy, err = PreparePolicy(cwd, "", Policy{Enabled: true, Config: cfg})
				require.NoError(t, err)
				require.NoError(t, launcher.Preflight(cwd, policy.Config))
				prepared, err := launcher.preparePolicy(cwd, policy.Config, api.support)
				require.NoError(t, err)
				logPSECPolicy(t, prepared.wire)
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
			// NOTE: Job accounting can reach zero before the process handle signals.
			status, err := windows.WaitForSingleObject(process, 5000)
			require.NoError(t, err)
			require.EqualValues(t, windows.WAIT_OBJECT_0, status)
			if policy.Enabled {
				data, err := os.ReadFile(filepath.Join(cwd, "inside"))
				require.NoError(t, err)
				require.Equal(t, "worker", string(data))
				data, err = os.ReadFile(outside)
				require.NoError(t, err)
				require.Equal(t, "host", string(data))
			}
		})
	}
}
