package sandbox

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkerRequiresLandlock(t *testing.T) {
	original := landlockABI
	landlockABI = func() int { return 0 }
	wasEntered := entered.Swap(false)
	t.Cleanup(func() {
		landlockABI = original
		entered.Store(wasEntered)
	})
	cfg := Config{ReadOnly: []string{"/"}}
	cmd, err := WorkerCommand(t.Context(), os.Args[0], nil, t.TempDir(), cfg)
	require.Nil(t, cmd)
	require.ErrorIs(t, err, ErrNotSupported)
	require.ErrorIs(t, EnterWorker(cfg), ErrNotSupported)
	require.False(t, entered.Load())

	landlockABI = func() int { return 2 }
	cfg.ProtectedFiles = []string{filepath.Join(t.TempDir(), "angela.json")}
	cmd, err = WorkerCommand(t.Context(), os.Args[0], nil, t.TempDir(), cfg)
	require.Nil(t, cmd)
	require.ErrorIs(t, err, ErrNotSupported)
	require.ErrorContains(t, err, "Landlock ABI 3")
}

func TestWorkerRequiresVerifiedMasks(t *testing.T) {
	wasEntered := entered.Swap(false)
	t.Cleanup(func() { entered.Store(wasEntered) })
	root := t.TempDir()
	file, dir := filepath.Join(root, "key"), filepath.Join(root, "private")
	require.NoError(t, os.WriteFile(file, nil, 0))
	require.NoError(t, os.Mkdir(dir, 0))
	for _, path := range []string{file, dir} {
		cfg := Config{Deny: []string{path}}
		require.ErrorIs(t, LandlockSandbox{}.EnterSandbox(cfg), ErrNotSupported)
		require.ErrorIs(t, DockerSandbox{}.EnterSandbox(cfg), ErrNotSupported)
		require.Error(t, verifyWorkerMask(path))
		require.Error(t, EnterWorker(cfg))
		require.False(t, entered.Load())
	}
}

func TestWorkerNeverSearchesPathForBubblewrap(t *testing.T) {
	cwd := t.TempDir()
	fake := filepath.Join(cwd, "bwrap")
	require.NoError(t, os.WriteFile(fake, nil, 0o755))
	t.Setenv("PATH", cwd)
	cmd, err := WorkerCommand(t.Context(), os.Args[0], nil, cwd, Config{Deny: []string{fake}})
	if landlockABI() == 0 || checkBubblewrap() != nil {
		require.ErrorIs(t, err, ErrNotSupported)
		require.Nil(t, cmd)
		return
	}
	require.NoError(t, err)
	for _, file := range cmd.ExtraFiles {
		require.NoError(t, file.Close())
	}
	require.Equal(t, "/usr/bin/bwrap", cmd.Path)
}

func TestMaskedWorkerCommand(t *testing.T) {
	t.Parallel()

	cwd := t.TempDir()
	dir := filepath.Join(cwd, "private dir")
	a := filepath.Join(cwd, "first key")
	b := filepath.Join(cwd, "second key")
	require.NoError(t, os.Mkdir(dir, 0o700))
	for _, file := range []string{a, b} {
		require.NoError(t, os.WriteFile(file, []byte("secret"), 0o600))
	}
	targets, err := workerDenyTargets(cwd, os.Args[0], Config{Deny: []string{a, dir, b}})
	require.NoError(t, err)
	cmd, err := maskedWorkerCommand(t.Context(), os.Args[0], []string{"--worker"}, cwd, targets)
	require.NoError(t, err)
	for _, file := range cmd.ExtraFiles {
		defer file.Close()
	}
	require.Equal(t, cwd, cmd.Dir)
	require.Equal(t, []string{
		"/usr/bin/bwrap", "--die-with-parent", "--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc",
		"--cap-drop", "ALL", "--bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--chdir", cwd,
		"--perms", "000", "--ro-bind-data", "3", a,
		"--perms", "000", "--tmpfs", dir, "--remount-ro", dir,
		"--perms", "000", "--ro-bind-data", "4", b,
		"--", os.Args[0], "--worker",
	}, cmd.Args)
	require.Len(t, cmd.ExtraFiles, 2)
	for _, file := range cmd.ExtraFiles {
		require.Equal(t, os.DevNull, file.Name())
		data, err := io.ReadAll(file)
		require.NoError(t, err)
		require.Empty(t, data)
	}
}
