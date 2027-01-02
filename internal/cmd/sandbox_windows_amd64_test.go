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
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/workspace"
)

func TestWindowsSandboxRelativeGlobalConfig(t *testing.T) {
	isolateSessionEnv(t)
	t.Setenv("ANGELA_GLOBAL_CONFIG", "settings")
	require.NoError(t, os.Mkdir("settings", 0o700))
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(`{"sandbox":true}`), 0o600))
	global, err := filepath.Abs(filepath.Join("project", "settings"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(global, 0o700))
	private := filepath.Join(global, ".angela.json")
	require.NoError(t, os.WriteFile(private, []byte(`{"sandbox":false}`), 0o600))

	cmd := newSandboxTestCmd(t)
	cmd.Flags().String("cwd", "", "")
	require.NoError(t, cmd.ParseFlags([]string{"--cwd", "project", "--sandbox-no-network"}))
	require.ErrorContains(t, routeWindowsSandbox(cmd), "--sandbox-no-network requires --sandbox")
	paths := statePaths("", global)
	require.Contains(t, paths, private)
	require.Contains(t, paths, filepath.Join(global, "angela.json.lock"))
	require.NotContains(t, paths, config.GlobalConfig())
}

func TestPSECCommand(t *testing.T) {
	if flag.Arg(0) == "execute" || flag.Arg(0) == "inspect" {
		if flag.Arg(0) == "inspect" {
			runCmd.RunE = inspectPSECWorkspace
			rootCmd.RunE = inspectPSECWorker
		}
		rootCmd.SetArgs(flag.Args()[1:])
		Execute()
		os.Exit(0)
	}

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ANGELA_TEST_HOST_TEMP", os.TempDir())
	exe, err := os.Executable()
	require.NoError(t, err)
	if strings.HasPrefix(exe, `\\`) {
		local := filepath.Join(t.TempDir(), "angela test.exe")
		image, err := os.ReadFile(exe)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(local, image, 0o700))
		exe = local
	}
	const project = "project space"
	projectConfig := filepath.Join(project, ".angela.json")
	write := func(t *testing.T, path, text string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	}
	setupProject := func(t *testing.T) {
		t.Helper()
		isolateSessionEnv(t)
		require.NoError(t, os.MkdirAll(config.GlobalWorkspaceDir(), 0o700))
		write(t, config.GlobalConfig(), `{"sandbox":false,"permissions":{"rules":[{"action":"allow","tool":"edit","pattern":"../allowed.txt"}]}}`)
		write(t, "allowed.txt", "before")
		require.NoError(t, os.Mkdir(project, 0o700))
		writeModelsFixtureConfig(t, project)
		write(t, filepath.Join(project, ".env"), "ANGELA_PSEC_STARTUP=stdin\nANGELA_GLOBAL_CONFIG=wrong\nANGELA_TEST_PROJECT=loaded\n")
		write(t, projectConfig, `{"sandbox":false,"permissions":{"rules":[{"action":"allow","tool":"edit","pattern":"../**"}]},"options":{"disable_default_providers":true}}`)
	}
	setupProject(t)
	write(t, config.GlobalPrivateConfig(), `{"sandbox":true}`)
	write(t, "outside.pdf", "%PDF-1.7\n%%EOF")

	run := func(t *testing.T, exit int, args ...string) (string, string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestPSECCommand$", "--"}, args...)...)
		// NOTE: Only the handoff and the fixture .env may supply these.
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			switch strings.ToUpper(key) {
			case "ANGELA_PSEC_STARTUP", "ANGELA_GLOBAL_CONFIG", "ANGELA_TEST_PROJECT":
				return true
			}
			return false
		})
		cmd.Stdin = strings.NewReader("piped prompt")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if exit == 0 {
			require.NoError(t, err, "%s %s", &stdout, &stderr)
		} else {
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s %s", &stdout, &stderr)
			require.Equal(t, exit, exitErr.ExitCode(), "%s %s", &stdout, &stderr)
		}
		return stdout.String(), strings.Join(strings.Fields(stderr.String()), " ")
	}
	t.Run("preflight", func(t *testing.T) {
		for _, option := range []string{"--sandbox-no-network", "--sandbox-allow-docker-socket"} {
			stdout, stderr := run(t, 1, "execute", "run", option, "--output", "not-created")
			require.Empty(t, stdout)
			require.Contains(t, stderr, "drop "+option)
			require.NoFileExists(t, "not-created")
		}
		stdout, stderr := run(t, 1, "execute", "acp")
		require.Empty(t, stdout)
		require.Contains(t, stderr, "requires mid-process")
		require.NoDirExists(t, filepath.Join(project, ".angela"))
		stdout, _ = run(t, 0, "execute", "run", "--help")
		require.Contains(t, stdout, "--sandbox")
	})
	t.Run("disabled", func(t *testing.T) {
		_, stderr := run(t, 1, "execute", "run", "--sandbox=false", "--cwd", project, "--continue", "--output", "unconfined")
		require.Contains(t, stderr, "no sessions found to continue")
		require.FileExists(t, "unconfined")
	})
	if os.Getenv("ANGELA_TEST_PSEC") != "1" {
		t.Skip("set ANGELA_TEST_PSEC=1 to require native PSEC command execution")
	}
	inspect := func(t *testing.T, args ...string) {
		t.Helper()
		setupProject(t)
		write(t, "outside.pdf", "%PDF-1.7\n%%EOF")
		write(t, config.GlobalPrivateConfig(), `{"sandbox":true,"permissions":{"rules":[{"action":"allow","tool":"edit","pattern":"$(echo entry >> startup-count; echo -n ../denied.txt)"}]}}`)
		require.NoError(t, os.Mkdir(filepath.Join(project, "nested"), 0o700))
		args = append(args, "--cwd", project, "--sandbox-ro", "nested")
		stdout, _ := run(t, 0, append([]string{"inspect"}, args...)...)
		require.Equal(t, "workspace ready\n", stdout)
		saved, err := os.ReadFile(config.GlobalConfig())
		require.NoError(t, err)
		require.Contains(t, string(saved), `"compact_mode": true`)
		require.NoFileExists(t, "startup-count")
		count, err := os.ReadFile(filepath.Join(project, "startup-count"))
		require.NoError(t, err)
		require.Equal(t, []string{"entry"}, strings.Fields(string(count)))
	}
	t.Run("fixed run", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("ANGELA_CACHE_DIR", "")
		inspect(t, "run", "--sandbox", "--attach", "../outside.pdf")
	})
	t.Run("interactive worker", func(t *testing.T) {
		inspect(t)
	})
	t.Run("root", func(t *testing.T) {
		_, stderr := run(t, 1, "execute", "--cwd", project, "--session", "nonexistent")
		require.Contains(t, strings.ToLower(stderr), "session not found")
	})
	t.Run("run", func(t *testing.T) {
		_, stderr := run(t, 1, "execute", "run", "--cwd", project, "--continue", "--output", "caller-output")
		require.Contains(t, stderr, "no sessions found to continue")
		require.FileExists(t, "caller-output")
		require.NoFileExists(t, filepath.Join(project, "caller-output"))
		_, stderr = run(t, 1, "execute", "run", "--sandbox", "--cwd", project, "--continue", "--attach", "../outside.pdf", "--output", filepath.Join(project, "answer"))
		require.Equal(t, 1, strings.Count(stderr, "no sessions found to continue"), stderr)
		require.FileExists(t, filepath.Join(project, "answer"))
	})
	t.Run("excluded output", func(t *testing.T) {
		private := filepath.Join(project, "private")
		require.NoError(t, os.Mkdir(private, 0o700))
		output := filepath.Join(private, "answer")
		write(t, filepath.Join(private, "report.pdf"), "%PDF-1.7\n%%EOF")
		stdout, stderr := run(t, 1, "execute", "run", "--sandbox", "--cwd", project, "--sandbox-deny", "private", "--continue", "--output", output, "--attach", "private/report.pdf")
		require.Empty(t, stdout)
		if strings.Contains(stderr, "cannot enforce filesystem exclusions") {
			require.NoFileExists(t, output)
			return
		}
		require.Contains(t, stderr, "no sessions found to continue")
		require.FileExists(t, output)
	})
	t.Run("external data", func(t *testing.T) {
		write(t, projectConfig, `{"options":{"data_directory":"../outside","disable_default_providers":true}}`)
		_, stderr := run(t, 1, "execute", "agent", "create", "--cwd", project, "review code")
		require.Contains(t, stderr, "--data-dir or --sandbox-rw")
		require.NoDirExists(t, "outside")
		_, stderr = run(t, 1, "execute", "run", "--cwd", project, "--continue", "--data-dir", "../authorized")
		require.Contains(t, stderr, "no sessions found to continue")
		require.DirExists(t, "authorized")
		require.NoError(t, os.Mkdir("outside", 0o700))
		_, stderr = run(t, 1, "execute", "run", "--cwd", project, "--continue", "--sandbox-rw", "../outside")
		require.Contains(t, stderr, "no sessions found to continue")
		require.FileExists(t, filepath.Join("outside", ".gitignore"))
	})
	t.Run("loopback provider", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("unexpected path %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			if bytes.Contains(body, []byte(`"stream":true`)) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintln(w, `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"sandbox response"},"finish_reason":"stop"}]}`)
				fmt.Fprint(w, "\ndata: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"identifier\":\"local-review\",\"when_to_use\":\"Use when reviewing code\",\"system_prompt\":\"Review code.\"}"},"finish_reason":"stop"}]}`)
		}))
		defer server.Close()
		write(t, projectConfig, `{"options":{"disable_default_providers":true}}`)
		write(t, filepath.Join(project, "angela.json"), fmt.Sprintf(`{"providers":{"fixture":{"type":"openai","name":"Local","api_key":"test","base_url":%q,"models":[{"id":"local","name":"Local","context_window":128000}]}},"slots":{"main":{"provider":"fixture","model":"local"},"small":{"provider":"fixture","model":"local"}}}`, server.URL+"/v1"))
		stdout, _ := run(t, 0, "execute", "agent", "create", "--sandbox", "--cwd", project, `review "quoted" text`)
		require.Contains(t, stdout, `Created agent "local-review"`)
		require.FileExists(t, filepath.Join(config.GlobalWorkspaceDir(), ".gitignore"))
		require.FileExists(t, filepath.Join(config.GeneratedAgentDir(project), "local-review.md"))
		answer := "response"
		run(t, 0, "execute", "run", "--quiet", "--cwd", project, "--output", answer)
		data, err := os.ReadFile(answer)
		require.NoError(t, err)
		require.Equal(t, "sandbox response\n", string(data))
		require.NoFileExists(t, filepath.Join(project, answer))
	})
}

func inspectPSECWorkspace(cmd *cobra.Command, _ []string) error {
	input, err := io.ReadAll(os.Stdin)
	if err != nil || string(input) != "piped prompt" {
		return fmt.Errorf("unexpected input %q: %v", input, err)
	}
	if os.Getenv("ANGELA_PSEC_STARTUP") != "" || os.Getenv("ANGELA_TEST_PROJECT") != "loaded" || os.Getenv("ANGELA_GLOBAL_CONFIG") != "" {
		return fmt.Errorf("unexpected project environment")
	}
	ws, cleanup, err := setupLocalWorkspace(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	if ws.CanEnterSandbox() || ws.PermissionMode() != permission.ModeManual {
		return fmt.Errorf("unexpected interactive entry or permission mode")
	}
	status := sandbox.CurrentStatus(false)
	if err := checkPSECStatus(status, ws.WorkingDir()); err != nil {
		return err
	}
	if err := checkPSECConfigAccess(cmd, ws); err != nil {
		return err
	}
	if slices.ContainsFunc(status.ReadFiles, func(path string) bool { return strings.EqualFold(filepath.Base(path), "outside.pdf") }) {
		return fmt.Errorf("unexpected PSEC attachment grant")
	}
	files := filesForRun(cmd, runFilesFromFlags(cmd))
	defer files.close()
	if err := files.openOutput(); err != nil {
		return err
	}
	media, err := files.attachments(cmd.Context(), ws.Config().RecordingByteLimit())
	if err != nil || len(media) != 1 || string(media[0].Content) != "%PDF-1.7\n%%EOF" {
		return fmt.Errorf("unexpected PSEC attachment: %v", err)
	}
	if !status.AllowsWriteDirectory(os.TempDir()) {
		return fmt.Errorf("private temp not writable: %+v", status)
	}
	if err := config.UpdateProviders("embedded"); err != nil {
		return fmt.Errorf("publish private provider cache: %w", err)
	}
	if _, err := os.Stat(filepath.Join(os.TempDir(), "angela", "providers.json")); err != nil {
		return fmt.Errorf("locate private provider cache: %w", err)
	}
	if err := os.WriteFile("nested/write", nil, 0o600); err != nil {
		return fmt.Errorf("read grant narrowed workspace: %w", err)
	}
	if err := os.WriteFile("../allowed.txt", []byte("after"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile("../denied.txt", nil, 0o600); !os.IsPermission(err) {
		return fmt.Errorf("outside write: %v", err)
	}
	fmt.Println("workspace ready")
	return nil
}

func inspectPSECWorker(cmd *cobra.Command, _ []string) error {
	ws, cleanup, err := setupLocalWorkspace(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	if sandbox.Enforced() || sandbox.CurrentStatus(false).Active {
		return fmt.Errorf("interactive parent is confined")
	}
	// NOTE: Root resolves .env before changing to --cwd.
	if os.Getenv("ANGELA_TEST_PROJECT") != "" {
		return fmt.Errorf("interactive parent loaded the --cwd project .env")
	}
	state := ws.SandboxState()
	if !state.Switchable {
		return fmt.Errorf("interactive worker is not switchable")
	}
	mode := ws.PermissionMode()
	if mode != permission.ModeManual {
		return fmt.Errorf("expected manual approvals, got %v", mode)
	}
	if err := checkPSECStatus(state.Status, ws.WorkingDir()); err != nil {
		return err
	}

	if err := checkPSECConfigAccess(cmd, ws); err != nil {
		return err
	}

	checkWrite := func(path string, wantExit int) error {
		result, err := ws.App().RunShell(cmd.Context(), shell.RunOptions{Command: "printf after > " + path}, nil)
		if err != nil {
			return fmt.Errorf("worker write %s: %w", path, err)
		}
		if result.ExitCode != wantExit {
			return fmt.Errorf("worker write %s: exit %d, want %d: %s", path, result.ExitCode, wantExit, result.Output)
		}
		data, err := os.ReadFile(path)
		if wantExit == 0 && (err != nil || string(data) != "after") {
			return fmt.Errorf("worker write %s: got %q, error %v", path, data, err)
		}
		if wantExit != 0 && !os.IsNotExist(err) {
			return fmt.Errorf("excluded file %s should not exist: %v", path, err)
		}
		return nil
	}
	if err := checkWrite("nested/write", 0); err != nil {
		return err
	}
	if err := checkWrite("../allowed.txt", 0); err != nil {
		return err
	}
	if err := checkWrite("../denied.txt", 1); err != nil {
		return err
	}

	host, err := ws.RunUserShellCommand(cmd.Context(), "", "printf host > ../user-shell.txt", 80, nil, false)
	if err != nil || host.ExitCode != 0 {
		return fmt.Errorf("user shell write: exit %d: %s, error %v", host.ExitCode, host.Output, err)
	}
	if data, err := os.ReadFile("../user-shell.txt"); err != nil || string(data) != "host" {
		return fmt.Errorf("user shell write: got %q, error %v", data, err)
	}

	policy := state.Policy
	policy.Config.Deny = []string{"nested"}
	next, err := ws.ChangeSandbox(cmd.Context(), state.Generation, policy)
	wantExit := 1
	switch {
	case errors.Is(err, sandbox.ErrNotSupported):
		if next.Generation != state.Generation || !next.Status.Active || len(next.Status.Deny) != 0 {
			return fmt.Errorf("unsupported exclusion changed the worker: %+v", next)
		}
		wantExit = 0
	case err != nil:
		return err
	case next.Generation == state.Generation || len(next.Status.Deny) != 1:
		return fmt.Errorf("worker did not apply the exclusion: %+v", next)
	}
	if err := checkWrite("nested/check", wantExit); err != nil {
		return err
	}
	if ws.PermissionMode() != mode {
		return fmt.Errorf("worker commands changed approval mode")
	}
	fmt.Println("workspace ready")
	return nil
}

func checkPSECConfigAccess(cmd *cobra.Command, ws *workspace.AppWorkspace) error {
	global := config.GlobalWorkspaceDir()
	if ws.App().Worker == nil || ws.SandboxState().Status.AllowsWriteDirectory(global) {
		return errors.New("expected a separate worker without global write access")
	}
	path := filepath.Join(global, "test-worker-write")
	result, err := ws.App().RunShell(cmd.Context(), shell.RunOptions{Command: `printf test > "` + filepath.ToSlash(path) + `"`}, nil)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); result.ExitCode == 0 || !os.IsNotExist(err) {
		return errors.New("worker wrote to the global config directory")
	}
	return ws.SetCompactMode(config.ScopeGlobal, true)
}

func checkPSECStatus(status sandbox.Status, cwd string) error {
	if status.Backend != sandbox.BackendPSEC || !status.Active || !status.FilesystemRestricted ||
		status.BlocksChildNetwork || len(status.UnixSockets) != 0 ||
		!status.AllowsWriteDirectory(cwd) || status.AllowsWriteDirectory(filepath.Dir(cwd)) ||
		status.AllowsWriteDirectory(os.Getenv("ANGELA_TEST_HOST_TEMP")) {
		return fmt.Errorf("unexpected PSEC status: %+v", status)
	}
	return nil
}
