package cmd

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent"
)

func TestRunAttach(t *testing.T) {
	// NOTE: Execute can exit the process on invalid attachments.
	if os.Getenv("ANGELA_TEST_RUN_ATTACH") == "1" {
		rootCmd.SetArgs(flag.Args())
		Execute()
		return
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	isolateSessionEnv(t)
	t.Setenv("ANGELA_TEST_RUN_ATTACH", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	workspace := t.TempDir()
	writeModelsFixtureConfig(t, workspace)
	options := `{"options":{"max_recording_bytes":24,"disable_default_providers":true}}`
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".angela.json"), []byte(options), 0o600))
	for name, data := range map[string]string{
		"first, clip.wav": "RIFF....WAVE",
		"next clip.mp4":   "....ftypisom",
		"voice.ogg":       "OggS\x00",
		"voice.weba":      "\x1a\x45\xdf\xa3",
		"large.wav":       "RIFF....WAVE!",
		"bad.wav":         "not a WAV",
		"other.txt":       "text",
		"report.PDF":      "%PDF-1.7\n%%EOF",
		"bad.pdf":         "not a PDF",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(workspace, name), []byte(data), 0o600))
	}

	// NOTE: With no sessions, --continue stops before any model request.
	for _, tc := range []struct {
		name, second, wantErr string
	}{
		{"recordings only", "next clip.mp4", "no sessions found to continue"},
		{"Ogg audio", "voice.ogg", "no sessions found to continue"},
		{"WebM audio", "voice.weba", "no sessions found to continue"},
		{"recording and PDF", "report.PDF", "no sessions found to continue"},
		{"invalid PDF", "bad.pdf", "invalid PDF header"},
		{"unsupported extension", "other.txt", "unsupported attachment"},
		{"invalid header", "bad.wav", "invalid audio/wav header"},
		{"combined limit in flag order", "large.wav", `"large.wav" exceeds the recording limit`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile("answer", []byte("previous\n"), 0o600))
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRunAttach$", "--",
				"run", "--cwd", workspace, "--continue", "--output", "answer",
				"--attach", "first, clip.wav", "--attach", tc.second)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", out)
			require.Equal(t, 1, exitErr.ExitCode(), "%s", out)
			require.Contains(t, string(out), tc.wantErr)
			got, err := os.ReadFile("answer")
			require.NoError(t, err)
			require.Equal(t, "previous\n", string(got))
		})
	}
}

func openOutputFile(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	require.NoError(t, err)
	return f
}

// TestSaveRunResult_WritesOnlyFinalText covers the --output path: the
// file holds the final response alone, replacing any earlier content,
// including earlier content longer than the new text.
func TestSaveRunResult_WritesOnlyFinalText(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "out.md")
	require.NoError(t, os.WriteFile(path, []byte("an earlier and much longer result\n"), 0o644))
	f := openOutputFile(t, path)

	var warn bytes.Buffer
	require.NoError(t, saveRunResult(f, "  \nthe verdict\n\n", nil, &warn))
	require.NoError(t, f.Close())

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "the verdict\n", string(got))
	require.Empty(t, warn.String())
}

// TestSaveRunResult_OpeningDoesNotClearTheFile pins that the run can
// still read the file it will replace. `angela run -o notes.md "tighten
// notes.md"` would otherwise start from an empty file.
func TestSaveRunResult_OpeningDoesNotClearTheFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "notes.md")
	require.NoError(t, os.WriteFile(path, []byte("draft\n"), 0o644))

	f := openOutputFile(t, path)
	t.Cleanup(func() { _ = f.Close() })

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "draft\n", string(got))
}

// TestSaveRunResult_FailedRunKeepsThePreviousFile makes sure a failed or
// cancelled run neither destroys the earlier contents nor swallows its
// error. The non-zero exit status is what tells a script not to use it.
func TestSaveRunResult_FailedRunKeepsThePreviousFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "out.md")
	require.NoError(t, os.WriteFile(path, []byte("previous\n"), 0o644))
	f := openOutputFile(t, path)

	var warn bytes.Buffer
	runErr := errors.New("model exploded")
	require.ErrorIs(t, saveRunResult(f, "partial", runErr, &warn), runErr)
	require.NoError(t, f.Close())

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "previous\n", string(got))
	require.Empty(t, warn.String())
}

// TestSaveRunResult_CancelledRunKeepsThePreviousFile pins that a cancelled
// run is a failure for --output: the file keeps its earlier contents, which
// `angela run -o notes.md "tighten notes.md"` would otherwise lose, and the
// exit status says the run did not finish.
func TestSaveRunResult_CancelledRunKeepsThePreviousFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "notes.md")
	require.NoError(t, os.WriteFile(path, []byte("draft\n"), 0o644))
	f := openOutputFile(t, path)

	var warn bytes.Buffer
	require.ErrorIs(t, saveRunResult(f, "", agent.ErrRequestCancelled, &warn), agent.ErrRequestCancelled)
	require.NoError(t, f.Close())

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "draft\n", string(got))
	require.Empty(t, warn.String())
}

// TestSaveRunResult_NoFinalTextClearsFileAndWarns covers a run that
// finished with a blank final response. A script chained with && must not
// carry on with an earlier run's text, and must be told why the file is
// empty.
func TestSaveRunResult_NoFinalTextClearsFileAndWarns(t *testing.T) {
	t.Parallel()

	for name, final := range map[string]string{"empty": "", "blank": " \n\t\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "out.md")
			require.NoError(t, os.WriteFile(path, []byte("previous\n"), 0o644))
			f := openOutputFile(t, path)

			var warn bytes.Buffer
			require.NoError(t, saveRunResult(f, final, nil, &warn))
			require.NoError(t, f.Close())

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Empty(t, got)
			require.Contains(t, warn.String(), "no final response")
			require.Contains(t, warn.String(), path)
		})
	}
}

// TestSaveRunResult_NilFileIsNoop covers the default: without --output
// there is nothing to write and the run's error passes straight through.
func TestSaveRunResult_NilFileIsNoop(t *testing.T) {
	t.Parallel()

	var warn bytes.Buffer
	require.NoError(t, saveRunResult(nil, "final", nil, &warn))
	require.NoError(t, saveRunResult(nil, "", nil, &warn))
	require.Empty(t, warn.String(), "no --output means nothing to warn about")

	runErr := errors.New("boom")
	require.ErrorIs(t, saveRunResult(nil, "final", runErr, &warn), runErr)
}
