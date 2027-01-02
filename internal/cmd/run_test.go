package cmd

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
				"run", "--sandbox=false", "--cwd", workspace, "--continue", "--output", "answer",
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

func TestRunOutputPathPreservesTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. before traversing symlinks")
	}
	caller := t.TempDir()
	t.Chdir(caller)
	require.NoError(t, os.MkdirAll("target/subdir", 0o700))
	require.NoError(t, os.Symlink("target/subdir", "link"))
	require.NoError(t, os.WriteFile("answer", []byte("unrelated"), 0o600))
	require.NoError(t, os.WriteFile("target/answer", []byte("old answer"), 0o600))

	path, err := runOutputPath("link/../answer")
	require.NoError(t, err)
	absolute, err := runOutputPath(path)
	require.NoError(t, err)
	require.Equal(t, path, absolute)
	t.Chdir(t.TempDir())
	f := openOutputFile(t, path)
	require.NoError(t, saveRunResult(f, "final", nil, &bytes.Buffer{}))
	require.NoError(t, f.Close())

	got, err := os.ReadFile(filepath.Join(caller, "target/answer"))
	require.NoError(t, err)
	require.Equal(t, "final\n", string(got))
	untouched, err := os.ReadFile(filepath.Join(caller, "answer"))
	require.NoError(t, err)
	require.Equal(t, "unrelated", string(untouched))
}

func TestWorkerRunOutputDestination(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a Unix execution worker")
	}
	isolateSessionEnv(t)
	ctx := t.Context()
	project := t.TempDir()
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(ctx)
	require.NoError(t, cmd.Flags().Set("cwd", project))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NotNil(t, ws.App().Worker)

	file, inWorker, err := openRunOutput(ctx, ws.App(), "/dev/stdout")
	require.NoError(t, err)
	require.Same(t, os.Stdout, file)
	require.False(t, inWorker)

	path, err := runOutputPath(filepath.Join(project, "report-\xff"))
	require.NoError(t, err)
	other := filepath.Join(project, "report-\ufffd")
	err = os.WriteFile(path, []byte("original"), 0o600)
	if err != nil && runtime.GOOS == "darwin" {
		t.Skipf("filesystem does not support non-UTF-8 filenames: %v", err)
	}
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(other, []byte("unrelated"), 0o600))
	file, inWorker, err = openRunOutput(ctx, ws.App(), path)
	require.NoError(t, err)
	require.Nil(t, file)
	require.True(t, inWorker)
	_, err = ws.App().Worker.Call(ctx, "app.saveOutput", []byte("updated"))
	require.NoError(t, err)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "updated\n", string(got))
	untouched, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, "unrelated", string(untouched))
}

func TestRunOutputRedirectedStdout(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires /dev/stdout")
	}
	isolateSessionEnv(t)
	t.Setenv("ANGELA_TEST_RUN_ATTACH", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"final answer"},"finish_reason":"stop"}]}`)
			fmt.Fprint(w, "\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"fixture"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	project := t.TempDir()
	cfg := fmt.Sprintf(`{
		"options":{"disable_default_providers":true},
		"providers":{"fixture":{"type":"openai","name":"Local","api_key":"test","base_url":%q,"models":[{"id":"local","name":"Local","context_window":128000}]}},
		"slots":{"main":{"provider":"fixture","model":"local"},"chore":{"provider":"fixture","model":"local"}}
	}`, server.URL+"/v1")
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(cfg), 0o600))
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRunAttach$", "--", "run", "--quiet", "--sandbox=false", "--cwd", project, "--output", "/dev/stdout", "test")
	stdout := openOutputFile(t, filepath.Join(t.TempDir(), "redirected"))
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	require.NoError(t, stdout.Close())
	require.NoError(t, err, "%s", stderr.String())
	out, err := os.ReadFile(stdout.Name())
	require.NoError(t, err)
	// NOTE: The conversation and the requested final response share stdout.
	require.Contains(t, string(out), "final answer\nfinal answer\n")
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
