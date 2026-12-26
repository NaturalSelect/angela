package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/charmbracelet/colorprofile"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// swapStdoutPipe redirects os.Stdout to an OS pipe for the duration of the
// test and returns a function that closes the write end and returns
// everything written to it. Restoration of the original os.Stdout is
// registered via t.Cleanup.
//
// lipgloss.Println caches its target writer in lipgloss.Writer at package
// init time, so reassigning os.Stdout alone never reaches it; this also
// repoints lipgloss.Writer at the same pipe so output from either style
// of printing is captured.
//
// The pipe is drained by a background goroutine as soon as it's created:
// OS pipe buffers are small (notably on Windows), and commands under test
// can write more than that buffer holds before anyone calls the returned
// function, which would otherwise deadlock the writer.
func swapStdoutPipe(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&buf, r)
	}()

	origStdout := os.Stdout
	origLipglossWriter := lipgloss.Writer
	os.Stdout = w
	lipgloss.Writer = colorprofile.NewWriter(w, os.Environ())
	closed := false
	t.Cleanup(func() {
		if !closed {
			w.Close()
			<-done
		}
		os.Stdout = origStdout
		lipgloss.Writer = origLipglossWriter
	})

	return func() string {
		w.Close()
		closed = true
		<-done
		return buf.String()
	}
}

func newDirsTestCmd(t *testing.T) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.Flags().String("cwd", "", "")
	return cmd
}

func TestCollectDirs_GlobalAndSystemOnly(t *testing.T) {
	global := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", global)
	t.Chdir(t.TempDir())

	dirs := collectDirs(newDirsTestCmd(t))
	require.NotContains(t, dirs, "")
	shared := filepath.Join(global, "angela.json")
	private := filepath.Join(global, ".angela.json")
	index := slices.Index(dirs, shared)
	require.GreaterOrEqual(t, index, 0)
	require.Equal(t, []string{shared, private}, dirs[index:])
}

// TestCollectDirs_IncludesProjectConfig covers the case that motivates the
// command: a project-local angela.json must show up in the listing.
func TestCollectDirs_IncludesProjectConfig(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", "")
	xdgConfig := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)

	t.Chdir(t.TempDir())
	projectDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "angela.json"), []byte("{}"), 0o644))

	dirs := collectDirs(newDirsTestCmd(t))

	require.Contains(t, dirs, filepath.Join(projectDir, "angela.json"))
	require.Equal(t, config.GlobalPrivateConfig(), dirs[len(dirs)-2])
}

func TestPrintDirs_LabelsEachEntry(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	cmd := newDirsTestCmd(t)
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	printDirs(cmd, []string{"/system/config", config.GlobalConfig(), config.GlobalPrivateConfig(), "/project/angela.json"})

	out := buf.String()
	require.Contains(t, out, "System:")
	require.Contains(t, out, "Global (shared):")
	require.Contains(t, out, config.GlobalConfig())
	require.Contains(t, out, "Global (private):")
	require.Contains(t, out, config.GlobalPrivateConfig())
	require.Contains(t, out, "Project:")
	require.Contains(t, out, "/project/angela.json")
	require.Contains(t, out, "Configs merge from top to bottom")
}

// TestPrintDirs_EmptyDirs covers the degenerate case: no entries still
// prints the trailing hint without panicking on an empty label width.
func TestPrintDirs_EmptyDirs(t *testing.T) {
	getOutput := swapStdoutPipe(t)

	require.NotPanics(t, func() { printDirs(newDirsTestCmd(t), nil) })

	require.Contains(t, getOutput(), "Configs merge from top to bottom")
}
