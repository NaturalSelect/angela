package cmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

func TestRunAttach(t *testing.T) {
	// NOTE: Execute can exit the process on invalid attachments.
	if os.Getenv("ANGELA_TEST_RUN_ATTACH") == "1" {
		rootCmd.SetArgs(flag.Args())
		Execute()
		os.Exit(0)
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
	if runtime.GOOS != "darwin" && sandbox.CurrentStatus(true).LandlockABI < 3 {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"configured limit", []string{"--attach", "large.wav"}, `"large.wav" exceeds the recording limit`},
		{"failed run", []string{"--attach", "next clip.mp4"}, "no sessions found to continue"},
		{"invalid output", []string{"--output", "missing/answer"}, "failed to open output file"},
		{"rejected startup", []string{"--sandbox-deny", "missing", "--output", "not-created"}, "sandbox deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile("answer", []byte("previous\n"), 0o600))
			args := []string{"-test.run=^TestRunAttach$", "--", "run", "--sandbox", "--no-docker-sandbox", "--cwd", workspace, "--continue", "--output", "answer", "--attach", "first, clip.wav"}
			out, err := exec.CommandContext(t.Context(), exe, append(args, tc.extra...)...).CombinedOutput()
			require.Error(t, err)
			require.Equal(t, 1, strings.Count(strings.ToLower(string(out)), tc.want), "%s", out)
			require.NoFileExists(t, "not-created")
			got, err := os.ReadFile("answer")
			require.NoError(t, err)
			require.Equal(t, "previous\n", string(got))
		})
	}
}

func TestRunConfinedFiles(t *testing.T) {
	if flag.Arg(0) == "inspect-run-files" {
		runCmd.RunE = inspectRunFiles
		rootCmd.SetArgs(flag.Args()[1:])
		Execute()
		os.Exit(0)
	}
	if runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI == 0 {
		t.Skip("requires Landlock")
	}
	isolateSessionEnv(t)
	exe, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Mkdir("workspace", 0o700))
	require.NoError(t, os.WriteFile("audio,clip.mp3", []byte("ID3\x00\xff"), 0o600))
	require.NoError(t, os.Truncate("audio,clip.mp3", 13<<20))
	require.NoError(t, os.WriteFile("input.pdf", []byte("%PDF-1.7\n\xff\x00"), 0o600))
	for _, tc := range []struct{ mode, want string }{
		{"complete", "answer\n"},
		{"empty response", ""},
		{"truncated response", "previous\n"},
		{"failed after response", "previous\n"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			require.NoError(t, os.WriteFile("output", []byte("previous\n"), 0o600))
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRunConfinedFiles$", "--", "inspect-run-files", "run", "--sandbox", "--cwd", "workspace", "--output", "output", "--attach", "../audio,clip.mp3", "--attach", "../input.pdf", tc.mode)
			out, err := cmd.CombinedOutput()
			switch tc.mode {
			case "complete":
				require.NoError(t, err, "%s", out)
			case "empty response":
				require.NoError(t, err, "%s", out)
				require.Contains(t, string(out), "no final response")
			case "truncated response":
				require.Error(t, err)
				require.Contains(t, string(out), "Transfer run files")
			case "failed after response":
				require.Error(t, err)
				require.Contains(t, string(out), "Failed after response")
			}
			data, err := os.ReadFile("output")
			require.NoError(t, err)
			require.Equal(t, tc.want, string(data))
		})
	}
}

func inspectRunFiles(cmd *cobra.Command, args []string) error {
	files := filesForRun(cmd, runFilesFromFlags(cmd))
	defer files.close()
	cwd, err := ResolveCwd(cmd)
	if err != nil {
		return err
	}
	// NOTE: A narrow read profile tests the actual host boundary without
	// needing Bubblewrap or access to the host's user namespaces.
	if err := sandbox.New(true).EnterSandbox(sandbox.Config{ReadWrite: []string{cwd}, AllowNetwork: true}); err != nil {
		return err
	}
	if _, err := os.ReadFile("../input.pdf"); !os.IsPermission(err) {
		return fmt.Errorf("unexpected outside read: %v", err)
	}
	if err := files.openOutput(); err != nil {
		return err
	}
	media, err := files.attachments(cmd.Context(), 13<<20)
	if err != nil {
		return err
	}
	if len(media) != 2 || media[0].FileName != "audio,clip.mp3" || len(media[0].Content) != 13<<20 ||
		!bytes.HasPrefix(media[0].Content, []byte("ID3\x00\xff")) || string(media[1].Content) != "%PDF-1.7\n\xff\x00" {
		return errors.New("incorrect attachment contents or order")
	}
	switch args[0] {
	case "empty response":
		return files.save("")
	case "truncated response":
		return binary.Write(files.(*runFilePipe).out, binary.LittleEndian, int64(10))
	}
	if err := files.save(" answer "); err != nil {
		return err
	}
	if args[0] == "failed after response" {
		return errors.New("failed after response")
	}
	return nil
}

func TestRunFileSelectionsStayPinned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix symlinks")
	}
	t.Chdir(t.TempDir())
	for _, dir := range []string{"first", "second"} {
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.WriteFile(dir+"/input.mp3", []byte("ID3"+dir), 0o600))
		require.NoError(t, os.WriteFile(dir+"/existing", []byte(dir), 0o600))
	}
	require.NoError(t, os.Symlink("first", "link"))
	flags := runFileFlags{paths: []string{"link/input.mp3"}, output: "link/existing"}
	files := flags.pin(t.Context(), "", io.Discard)
	defer files.close()
	newFile := runFileFlags{output: "link/new"}.pin(t.Context(), "", io.Discard)
	defer newFile.close()
	planted := runFileFlags{output: "link/planted"}.pin(t.Context(), "", io.Discard)
	defer planted.close()
	require.NoError(t, os.Remove("link"))
	require.NoError(t, os.Symlink("second", "link"))
	require.NoError(t, os.Symlink("../second/existing", "first/planted"))
	require.Error(t, planted.openOutput())
	media, err := files.attachments(t.Context(), 100)
	require.NoError(t, err)
	require.Equal(t, "ID3first", string(media[0].Content))
	for _, output := range []*hostRunFiles{files, newFile} {
		require.NoError(t, output.openOutput())
		require.NoError(t, output.save("done"))
	}
	for path, want := range map[string]string{"first/existing": "done\n", "first/new": "done\n", "second/existing": "second"} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	require.NoFileExists(t, "second/new")
}

func TestRunOutputPinsDanglingLinkTarget(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix symlink traversal")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "reports", "today.txt")
	latest := filepath.Join(dir, "latest.txt")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports", "daily"), 0o700))
	require.NoError(t, os.Symlink("reports/daily", filepath.Join(dir, "link")))
	require.NoError(t, os.Symlink("link/../today.txt", filepath.Join(dir, "current")))
	require.NoError(t, os.Symlink(filepath.Join(dir, "current"), latest))

	files := runFileFlags{output: latest}.pin(t.Context(), "", io.Discard)
	defer files.close()
	require.NoFileExists(t, target)
	require.NoError(t, os.Remove(latest))
	require.NoError(t, os.Symlink("other.txt", latest))
	require.NoError(t, files.openOutput())
	require.NoError(t, files.save("done"))
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "done\n", string(got))
	require.NoFileExists(t, filepath.Join(dir, "today.txt"))
	require.NoFileExists(t, filepath.Join(dir, "other.txt"))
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
	newFile := runFileFlags{output: "link/../new"}.pin(t.Context(), "", io.Discard)
	defer newFile.close()
	t.Chdir(t.TempDir())
	require.NoError(t, newFile.openOutput())
	require.FileExists(t, filepath.Join(caller, "target/new"))
	require.NoFileExists(t, filepath.Join(caller, "new"))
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

	path, err := runOutputPath(filepath.Join(project, "report-\xff"))
	require.NoError(t, err)
	other := filepath.Join(project, "report-\ufffd")
	err = os.WriteFile(path, []byte("original"), 0o600)
	if err != nil && runtime.GOOS == "darwin" {
		t.Skipf("filesystem does not support non-UTF-8 filenames: %v", err)
	}
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(other, []byte("unrelated"), 0o600))
	_, err = ws.App().Worker.Call(ctx, "app.openOutput", []byte(path))
	require.NoError(t, err)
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
	if runtime.GOOS == "linux" && sandbox.CurrentStatus(true).LandlockABI < 3 {
		t.Skip("requires Landlock ABI 3")
	}
	isolateSessionEnv(t)
	t.Setenv("ANGELA_TEST_RUN_ATTACH", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	var attempted atomic.Bool
	var toolResult atomic.Value
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			if bytes.Contains(body, []byte("cancel this run")) && bytes.Contains(body, []byte(`"name":"Write"`)) {
				started <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			if bytes.Contains(body, []byte("check sibling write")) && bytes.Contains(body, []byte(`"name":"Write"`)) {
				if !attempted.Swap(true) {
					fmt.Fprintln(w, `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"write-sibling","type":"function","function":{"name":"Write","arguments":"{\"file_path\":\"../sibling\",\"content\":\"not permitted\"}"}}]},"finish_reason":"tool_calls"}]}`)
					fmt.Fprint(w, "\ndata: [DONE]\n\n")
					return
				}
				var request struct {
					Messages []struct{ Role, Content string }
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Error(err)
				}
				for _, msg := range request.Messages {
					if msg.Role == "tool" {
						toolResult.Store(msg.Content)
					}
				}
			}
			fmt.Fprintln(w, `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"final answer"},"finish_reason":"stop"}]}`)
			fmt.Fprint(w, "\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"fixture"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	const project = "project"
	require.NoError(t, os.Mkdir(project, 0o700))
	cfg := fmt.Sprintf(`{
		"options":{"disable_default_providers":true},
		"providers":{"fixture":{"type":"openai","name":"Local","api_key":"test","base_url":%q,"models":[{"id":"local","name":"Local","context_window":128000}]}},
		"slots":{"main":{"provider":"fixture","model":"local"},"chore":{"provider":"fixture","model":"local"}}
	}`, server.URL+"/v1")
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(cfg), 0o600))
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRunAttach$", "--", "run", "--quiet", "--sandbox", "--no-docker-sandbox", "--cwd", project, "--output", "/dev/stdout", "test")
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

	t.Run("only the caller can write outside the workspace", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRunAttach$", "--", "run", "--quiet", "--yolo", "--sandbox", "--no-docker-sandbox", "--cwd", project, "--output", "answer")
		cmd.Stdin = strings.NewReader("check sibling write")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.True(t, attempted.Load(), "%s", out)
		require.NoFileExists(t, "sibling")
		require.Regexp(t, `permission denied|operation not permitted`, toolResult.Load())
		require.NoFileExists(t, filepath.Join(project, "answer"))
		answer, err := os.ReadFile("answer")
		require.NoError(t, err)
		require.Equal(t, "final answer\n", string(answer))
	})
	t.Run("interrupt launcher", func(t *testing.T) {
		defer close(release)
		require.NoError(t, os.WriteFile("cancelled", []byte("previous"), 0o600))
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRunAttach$", "--", "run", "--quiet", "--sandbox", "--no-docker-sandbox", "--cwd", project, "--output", "cancelled", "cancel this run")
		require.NoError(t, cmd.Start())
		select {
		case <-started:
			require.NoError(t, cmd.Process.Signal(os.Interrupt))
		case <-ctx.Done():
			t.Fatal("provider did not receive the request")
		}
		require.Error(t, cmd.Wait())
		require.NoError(t, ctx.Err())
		data, err := os.ReadFile("cancelled")
		require.NoError(t, err)
		require.Equal(t, "previous", string(data))
	})
}

func TestHostRunOutputErrors(t *testing.T) {
	t.Parallel()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	files := hostRunFiles{output: writer, warn: io.Discard}
	require.ErrorContains(t, files.save("answer"), "failed to write output file")
	require.NoError(t, writer.Close())
	require.ErrorIs(t, files.close(), os.ErrClosed)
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
