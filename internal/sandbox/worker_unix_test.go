//go:build linux || darwin

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkerRechecksDenyTargets(t *testing.T) {
	t.Parallel()

	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	cwd = filepath.Join(cwd, "release[1]")
	require.NoError(t, os.Mkdir(cwd, 0o700))
	dir := filepath.Join(cwd, "private")
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(path, []byte("secret"), 0o600))
	policy, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: Config{Deny: []string{path}}})
	require.NoError(t, err)

	link := filepath.Join(dir, "link")
	require.NoError(t, os.Link(path, link))
	_, err = workerDenyTargets(cwd, exe, policy.Config)
	require.ErrorContains(t, err, "hard link")
	require.NoError(t, os.Remove(link))
	alias := filepath.Join(cwd, "moved")
	require.NoError(t, os.Rename(dir, alias))
	require.NoError(t, os.Symlink(alias, dir))
	_, err = workerDenyTargets(cwd, exe, policy.Config)
	require.Error(t, err)
	require.NoError(t, os.Remove(dir))
	_, err = workerDenyTargets(cwd, exe, policy.Config)
	require.Error(t, err)
}

func TestProtectedFileAliases(t *testing.T) {
	t.Parallel()
	global, project := t.TempDir(), t.TempDir()
	path := filepath.Join(global, "angela.json")
	cfg := Config{ReadWrite: []string{project}, ProtectedFiles: []string{path}}
	require.NoError(t, cfg.checkProtectedFiles(project))
	alias := filepath.Join(project, "settings")
	require.NoError(t, os.Symlink(global, alias))
	cfg.ReadWrite = []string{alias}
	require.ErrorContains(t, cfg.checkProtectedFiles(project), "trusted configuration")
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	cfg.ReadWrite = []string{project}
	cfg.ReadWriteFiles = []string{filepath.Join(alias, "angela.json")}
	require.ErrorContains(t, cfg.checkProtectedFiles(project), "trusted configuration")
	cfg.ReadWriteFiles = nil
	require.NoError(t, os.Link(path, filepath.Join(project, "copy")))
	require.ErrorContains(t, cfg.checkProtectedFiles(project), "hard links")
}

func TestWorkerCommandCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd, err := WorkerCommand(ctx, os.Args[0], []string{"-test.run=^$"}, t.TempDir(), Config{AllowNetwork: true})
	if runtime.GOOS == "linux" && landlockABI() == 0 {
		require.ErrorIs(t, err, ErrNotSupported)
		return
	}
	require.NoError(t, err)
	require.Equal(t, os.Args[0], cmd.Path)
	require.Empty(t, cmd.ExtraFiles)
	cancel()
	require.ErrorIs(t, cmd.Start(), context.Canceled)
}

const (
	workerConfigEnv = "ANGELA_TEST_WORKER_CONFIG"
	workerRoleEnv   = "ANGELA_TEST_WORKER_ROLE"
	workerTestArg   = "-test.run=^TestWorkerFilesystem$"
)

// Exercise the actual launch path, and then fork a second copy that never
// calls EnterWorker. Both must see the same policy. All files, including
// those we expect the worker to be unable to change, are disposable.
func TestWorkerFilesystem(t *testing.T) {
	if role := os.Getenv(workerRoleEnv); role == "worker" || role == "child" {
		probeWorkerFilesystem(t, role)
		return
	}
	requireNative := os.Getenv("ANGELA_TEST_SANDBOX_DENY") == "1"
	for _, mode := range []string{"grants", "grants-and-deny", "deny-only"} {
		t.Run(mode, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			cwd := filepath.Join(root, "workspace")
			exe, err := os.Executable()
			require.NoError(t, err)
			installWorkerPrograms(t, cwd, exe)

			// NOTE: A concurrent fork can inherit a writable executable
			// descriptor and cause ETXTBSY. Finish all copies before forking.
			t.Parallel()
			for _, name := range []string{"private/inner", "key", "key-sibling"} {
				require.NoError(t, os.WriteFile(filepath.Join(cwd, name), []byte(name), 0o600))
			}
			require.NoError(t, os.Symlink("key", filepath.Join(cwd, "alias")))
			cfg := Config{AllowNetwork: runtime.GOOS == "darwin"}
			if mode != "deny-only" {
				cfg.ReadOnly = []string{"/"}
				cfg.ReadWrite = []string{cwd}
			}
			if mode != "grants" {
				cfg.Deny = []string{"private", "key", "denied.exe"}
			}
			policy, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: cfg}, exe)
			require.NoError(t, err)
			encoded, err := json.Marshal(policy.Config)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd, err := WorkerCommand(ctx, exe, []string{workerTestArg}, cwd, policy.Config)
			if !requireNative && runtime.GOOS == "linux" && errors.Is(err, ErrNotSupported) {
				require.Nil(t, cmd)
				require.True(t, landlockABI() == 0 || mode != "grants")
				t.Skipf("native enforcement unavailable: %v", err)
			}
			require.NoError(t, err)
			cmd.Env = append(os.Environ(), workerConfigEnv+"="+string(encoded), workerRoleEnv+"=worker")
			if testing.CoverMode() != "" {
				// NOTE: Re-executed tests create their own coverage temp directory.
				// Keep it and runtime coverage writes inside the workspace grant.
				cmd.Env = append(cmd.Env, "TMPDIR="+cwd, "GOCOVERDIR="+cwd)
			}
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			err = cmd.Start()
			for _, file := range cmd.ExtraFiles {
				require.NoError(t, file.Close())
			}
			require.NoError(t, err)
			err = cmd.Wait()
			// A pre-existing Landlock domain can block mount setup even on
			// systems that allow user namespaces. Never skip worker failures.
			if !requireNative && err != nil && strings.HasPrefix(out.String(), "bwrap: ") {
				message := out.String()
				if strings.Contains(message, "namespace") || strings.Contains(message, "Operation not permitted") || strings.Contains(message, "Permission denied") {
					require.NoFileExists(t, filepath.Join(cwd, "worker-created"))
					t.Skipf("host cannot set up bubblewrap: %s", message)
				}
			}
			require.NoError(t, err, "%s", out.String())
			for _, name := range []string{"private/inner", "key", "key-sibling"} {
				data, err := os.ReadFile(filepath.Join(cwd, name))
				require.NoError(t, err)
				require.Equal(t, name, string(data))
			}
			require.FileExists(t, filepath.Join(cwd, "worker-created"))
			require.FileExists(t, filepath.Join(cwd, "child-created"))
		})
	}
}

func probeWorkerFilesystem(t *testing.T, role string) {
	t.Helper()
	var cfg Config
	require.NoError(t, json.Unmarshal([]byte(os.Getenv(workerConfigEnv)), &cfg))
	if role == "worker" {
		require.NoError(t, EnterWorker(cfg))
		status := CurrentStatus(true)
		require.True(t, status.Active)
		require.True(t, status.FilesystemRestricted)
		require.Equal(t, cfg.Deny, status.Deny)
		require.Equal(t, !cfg.AllowNetwork, ShouldRestrictChildNetwork())
		child := exec.CommandContext(t.Context(), os.Args[0], workerTestArg)
		child.Env = append(os.Environ(), workerRoleEnv+"=child")
		out, err := child.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	probeWorkerPrograms(t, len(cfg.Deny) > 0)
	data, err := os.ReadFile("key-sibling")
	require.NoError(t, err)
	require.Equal(t, "key-sibling", string(data))
	require.NoError(t, os.WriteFile(role+"-created", data, 0o600))
	err = os.WriteFile(filepath.Join("..", role+"-outside"), data, 0o600)
	if len(cfg.ReadOnly) == 0 {
		require.NoError(t, err)
	} else {
		require.Error(t, err)
	}
	if len(cfg.Deny) == 0 {
		return
	}
	for _, path := range []string{"key", "alias", "private/inner"} {
		_, err := os.ReadFile(path)
		require.Error(t, err, "read %s", path)
		require.Error(t, os.WriteFile(path, data, 0o600), "write %s", path)
	}
	_, err = os.ReadDir("private")
	require.Error(t, err)
	require.Error(t, os.WriteFile("private/new", data, 0o600))
	require.Error(t, os.Link("key", role+"-link"))
	require.Error(t, os.Rename("key", role+"-renamed"))
}
