//go:build linux || darwin || (windows && amd64)

package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

var workerPrograms = []struct {
	name      string
	protected bool
}{
	{name: "allowed.exe"},
	{name: "denied.exe", protected: true},
	{name: "private/nested.exe", protected: true},
}

// NOTE: Identical binaries distinguish path enforcement from an invalid
// executable or a blanket prohibition on launching children.
func installWorkerPrograms(t *testing.T, cwd, exe string) {
	t.Helper()
	image, err := os.ReadFile(exe)
	require.NoError(t, err)
	for _, program := range workerPrograms {
		path := filepath.Join(cwd, program.name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, image, 0o700))
	}
}

func probeWorkerPrograms(t *testing.T, deny bool) {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	for _, program := range workerPrograms {
		path := filepath.Join(cwd, program.name)
		err := exec.CommandContext(t.Context(), path, "-test.run=^$").Run()
		if deny && program.protected {
			require.ErrorIs(t, err, os.ErrPermission, "execute %s", path)
		} else {
			require.NoError(t, err, "execute %s", path)
		}
	}
}
