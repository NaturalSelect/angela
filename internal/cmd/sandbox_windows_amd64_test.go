package cmd

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

func TestPSECCommand(t *testing.T) {
	if flag.Arg(0) == "execute" || flag.Arg(0) == "inspect" {
		if flag.Arg(0) == "inspect" {
			rootCmd.RunE = inspectPSECWorkspace
		}
		rootCmd.SetArgs(flag.Args()[1:])
		Execute()
		os.Exit(0)
	}

	isolateSessionEnv(t)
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
	require.NoError(t, os.Mkdir(project, 0o700))
	writeModelsFixtureConfig(t, project)
	write := func(path, text string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	}
	require.NoError(t, os.MkdirAll(config.GlobalWorkspaceDir(), 0o700))
	write(config.GlobalConfig(), `{"sandbox":false,"permissions":{"rules":[{"action":"allow","tool":"edit","pattern":"../allowed.txt"}]}}`)
	write(config.GlobalPrivateConfig(), `{"sandbox":true}`)
	write("allowed.txt", "before")
	write("outside.pdf", "%PDF-1.7\n%%EOF")
	write(filepath.Join(project, ".env"), "ANGELA_PSEC_STARTUP=stdin\nANGELA_GLOBAL_CONFIG=wrong\nANGELA_TEST_PROJECT=loaded\n")
	projectConfig := filepath.Join(project, ".angela.json")
	write(projectConfig, `{"sandbox":false,"permissions":{"rules":[{"action":"allow","tool":"edit","pattern":"../**"}]},"options":{"disable_default_providers":true}}`)

	run := func(t *testing.T, exit int, args ...string) (string, string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestPSECCommand$", "--"}, args...)...)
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
	t.Run("root", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("ANGELA_CACHE_DIR", "")
		write(config.GlobalPrivateConfig(), `{"sandbox":true,"permissions":{"rules":[{"action":"allow","tool":"edit","pattern":"$(echo entry >> startup-count; echo -n ../denied.txt)"}]}}`)
		t.Cleanup(func() { write(config.GlobalPrivateConfig(), `{"sandbox":true}`) })
		require.NoError(t, os.Mkdir(filepath.Join(project, "nested"), 0o700))
		stdout, _ := run(t, 0, "inspect", "--cwd", project, "--sandbox-ro", "nested")
		require.Equal(t, "workspace ready\n", stdout)
		require.NoFileExists(t, "startup-count")
		count, err := os.ReadFile(filepath.Join(project, "startup-count"))
		require.NoError(t, err)
		require.Equal(t, []string{"entry"}, strings.Fields(string(count)))
		_, stderr := run(t, 1, "execute", "--cwd", project, "--session", "nonexistent")
		require.Contains(t, strings.ToLower(stderr), "session not found")
	})
	t.Run("run", func(t *testing.T) {
		_, stderr := run(t, 1, "execute", "run", "--cwd", project, "--continue", "--output", "forbidden")
		require.Contains(t, strings.ToLower(stderr), "failed to open output file")
		require.NoFileExists(t, "forbidden")
		require.NoFileExists(t, filepath.Join(project, "forbidden"))
		_, stderr = run(t, 1, "execute", "run", "--sandbox", "--cwd", project, "--continue", "--attach", "../outside.pdf", "--output", filepath.Join(project, "answer"))
		require.Equal(t, 1, strings.Count(stderr, "no sessions found to continue"), stderr)
		require.FileExists(t, filepath.Join(project, "answer"))
	})
	t.Run("external data", func(t *testing.T) {
		write(projectConfig, `{"options":{"data_directory":"../outside","disable_default_providers":true}}`)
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
		write(projectConfig, `{"options":{"disable_default_providers":true}}`)
		write(filepath.Join(project, "angela.json"), fmt.Sprintf(`{"providers":{"fixture":{"type":"openai","name":"Local","api_key":"test","base_url":%q,"models":[{"id":"local","name":"Local","context_window":128000}]}},"slots":{"main":{"provider":"fixture","model":"local"},"small":{"provider":"fixture","model":"local"}}}`, server.URL+"/v1"))
		stdout, _ := run(t, 0, "execute", "agent", "create", "--sandbox", "--cwd", project, `review "quoted" text`)
		require.Contains(t, stdout, `Created agent "local-review"`)
		require.FileExists(t, filepath.Join(config.GlobalWorkspaceDir(), ".gitignore"))
		require.FileExists(t, filepath.Join(config.GeneratedAgentDir(project), "local-review.md"))
		answer := filepath.Join(project, "response")
		run(t, 0, "execute", "run", "--quiet", "--cwd", project, "--output", answer)
		data, err := os.ReadFile(answer)
		require.NoError(t, err)
		require.Equal(t, "sandbox response", strings.TrimSpace(string(data)))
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
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	status := sandbox.CurrentStatus(false)
	if status.Backend != sandbox.BackendPSEC || !status.Active || !status.FilesystemRestricted || status.BlocksChildNetwork || len(status.UnixSockets) != 0 ||
		!status.AllowsWriteDirectory(cwd) || !status.AllowsWriteDirectory(os.TempDir()) || status.AllowsWriteDirectory(os.Getenv("ANGELA_TEST_HOST_TEMP")) || status.AllowsWriteDirectory(filepath.Dir(cwd)) {
		return fmt.Errorf("unexpected PSEC status: %+v", status)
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
