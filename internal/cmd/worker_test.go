package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
)

func TestMain(m *testing.M) {
	if shim.IsWorker(os.Args) {
		if err := shim.Serve(os.Args, app.NewWorker); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestInteractiveWorker(t *testing.T) {
	if runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI < 3 {
		t.Skip("requires Landlock ABI 3")
	}
	isolateSessionEnv(t)
	project := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(outside, []byte("fixture-only"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(project, "AGENTS.md")))
	require.NoError(t, os.Symlink(filepath.Dir(outside), filepath.Join(project, "linked")))
	cmd := newSetupWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("cwd", project))
	require.NoError(t, cmd.Flags().Set("yolo", "true"))
	ws, closeWorkspace, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer closeWorkspace()
	commandDir := filepath.Join(ws.Config().Options.DataDirectory, "commands")
	require.NoError(t, os.MkdirAll(commandDir, 0o700))
	require.NoError(t, os.Symlink(outside, filepath.Join(commandDir, "fixture.md")))
	var progress strings.Builder
	result, err := ws.App().RunShell(t.Context(), shell.RunOptions{Command: `printf '\342'; printf '\202\254'`, TermWidth: 80}, func(chunk string) {
		progress.WriteString(chunk)
	})
	require.NoError(t, err)
	require.Equal(t, "€", result.Output)
	require.Equal(t, result.Output, progress.String())
	mode := ws.PermissionMode()
	state := ws.SandboxState()
	require.True(t, state.Switchable)
	require.True(t, state.Status.Active)
	ctx := t.Context()
	sess, err := ws.CreateSession(ctx, "sandbox continuity")
	require.NoError(t, err)
	check := func(want bool) {
		t.Helper()
		require.NoError(t, ws.App().MCPClients.WaitForInit(ctx))
		var files struct{ Files []struct{ Content string } }
		require.NoError(t, ws.App().Worker.Request(ctx, "prompt.context", map[string]any{"Paths": []string{"AGENTS.md"}, "SkipGit": true}, &files))
		require.Equal(t, want, len(files.Files) > 0)
		commands, err := ws.ListCustomCommands(ctx)
		require.NoError(t, err)
		found := false
		for _, cmd := range commands {
			found = found || cmd.Content == "fixture-only"
		}
		require.Equal(t, want, found)
		paths, err := ws.ListCompletionFiles(ctx, 4, 100)
		require.NoError(t, err)
		require.Contains(t, paths, "AGENTS.md")
		require.Equal(t, want, slices.Contains(paths, filepath.Join("linked", "outside")))
		const command = `read -r line < AGENTS.md; echo "$line"`
		host, err := ws.RunUserShellCommand(ctx, "", command, 80, nil, false)
		require.NoError(t, err)
		require.Equal(t, "fixture-only\n", host.Output)
		require.Equal(t, state, ws.SandboxState())
		out, err := ws.App().RunShell(ctx, shell.RunOptions{Command: command}, nil)
		require.NoError(t, err)
		if want {
			require.Contains(t, out.Output, "fixture-only")
		} else {
			require.NotContains(t, out.Output, "fixture-only")
		}
		require.Equal(t, mode, ws.PermissionMode())
		got, err := ws.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		require.Equal(t, sess.ID, got.ID)
	}
	check(true)
	limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{AllowNetwork: true, ReadWrite: []string{project, ws.Config().Options.DataDirectory}, ReadOnly: []string{config.GlobalWorkspaceDir()}}}
	state = changeSandboxWhenIdle(t, ctx, ws, state.Generation, limited)
	check(false)
	state = changeSandboxWhenIdle(t, ctx, ws, state.Generation, sandbox.Policy{})
	require.False(t, state.Policy.Enabled)
	check(true)
	_, err = ws.ChangeSandbox(ctx, state.Generation-1, limited)
	require.ErrorContains(t, err, "review")
}

func TestSandboxedWorkerCannotWriteTrustedConfig(t *testing.T) {
	if runtime.GOOS != "darwin" && sandbox.CurrentStatus(true).LandlockABI < 3 {
		t.Skip("requires Seatbelt or Landlock ABI 3")
	}
	isolateSessionEnv(t)
	cmd := newSetupWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	project := t.TempDir()
	require.NoError(t, cmd.Flags().Set("cwd", project))
	require.NoError(t, cmd.Flags().Set("yolo", "true"))
	global := config.GlobalWorkspaceDir()
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(`{}`), 0o600))
	require.NoError(t, os.Symlink(global, filepath.Join(project, "settings")))
	ws, closeWorkspace, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer closeWorkspace()
	ctx := t.Context()
	check := func() {
		t.Helper()
		require.NoError(t, ws.MCPWaitForInit(ctx))
		require.False(t, ws.SandboxState().Status.AllowsWriteDirectory(global))
		before, err := os.ReadFile(config.GlobalConfig())
		require.NoError(t, err)
		for _, command := range []string{`printf changed > settings/angela.json`, `printf changed > settings/.angela.json`} {
			result, err := ws.App().RunShell(ctx, shell.RunOptions{Command: command}, nil)
			require.NoError(t, err)
			require.NotZero(t, result.ExitCode)
		}
		after, err := os.ReadFile(config.GlobalConfig())
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.NoFileExists(t, config.GlobalPrivateConfig())
	}
	check()
	require.NoError(t, ws.Store().CheckOAuthProtection())
	require.NoError(t, ws.SetCompactMode(config.ScopeGlobal, true))
	before := ws.SandboxState()
	conflict := before.Policy
	conflict.Config.ProtectedFiles = nil
	conflict.Config.ReadWrite = append(conflict.Config.ReadWrite, global)
	require.Eventually(t, func() bool {
		_, err := ws.ChangeSandbox(ctx, before.Generation, conflict)
		return err != nil && strings.Contains(err.Error(), "trusted configuration")
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, before, ws.SandboxState())
	limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{
		ReadWrite: []string{project, ws.Config().Options.DataDirectory}, ReadOnly: []string{global}, AllowNetwork: true,
	}}
	changeSandboxWhenIdle(t, ctx, ws, before.Generation, limited)
	check()
	contents, err := os.ReadFile(config.GlobalConfig())
	require.NoError(t, err)
	require.JSONEq(t, `{"options":{"tui":{"compact_mode":true}}}`, string(contents))
}

func TestLocalGitWithConfinedWorker(t *testing.T) {
	if runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI < 3 {
		t.Skip("requires Landlock ABI 3")
	}
	for _, name := range []string{"gpg", "gpgconf"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is not installed", name)
		}
	}
	isolateSessionEnv(t)
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("GNUPGHOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	project := newBranchRepo(t)
	stageFileForTest(t, project, "signed.txt", "signed\n")
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "gpgconf", "--homedir", home, "--kill", "gpg-agent").Run()
	})
	key := exec.CommandContext(ctx, "gpg", "--batch", "--pinentry-mode", "loopback", "--passphrase", "",
		"--quick-generate-key", "Test User <test@example.com>", "ed25519", "sign", "1d")
	out, err := key.CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgSign")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")

	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(ctx)
	require.NoError(t, cmd.Flags().Set("cwd", project))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NoError(t, ws.MCPWaitForInit(ctx))
	limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{
		ReadWrite:    []string{project, ws.Config().Options.DataDirectory},
		ReadOnly:     []string{config.GlobalWorkspaceDir()},
		AllowNetwork: true,
	}}
	state := changeSandboxWhenIdle(t, ctx, ws, ws.SandboxState().Generation, limited)
	require.True(t, state.Status.Active)
	blocked, err := ws.App().RunShell(ctx, shell.RunOptions{Command: `echo test > "$GNUPGHOME/worker-lock"`}, nil)
	require.NoError(t, err)
	require.NotZero(t, blocked.ExitCode)
	require.NoFileExists(t, filepath.Join(home, "worker-lock"))

	diff, err := ws.StagedDiff(ctx)
	require.NoError(t, err)
	require.Contains(t, diff, "+signed")
	require.NoError(t, ws.CommitStaged(ctx, "feat: sign staged changes"))
	runGitForTest(t, project, "verify-commit", "HEAD")
	changes, err := ws.BranchChanges(ctx, "base", "HEAD")
	require.NoError(t, err)
	require.Contains(t, changes, "feat: sign staged changes")
	require.Equal(t, state, ws.SandboxState())
}

func TestUserShellEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses executable Unix scripts")
	}
	isolateSessionEnv(t)
	ctx := t.Context()
	project, launchBin, projectBin := t.TempDir(), t.TempDir(), t.TempDir()
	for dir, text := range map[string]string{launchBin: "launch", projectBin: "project", project: "cwd"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture-exec"), []byte("#!/bin/sh\necho "+text+"\n"), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(project, "script"), []byte("#!/usr/bin/env fixture-exec\n"), 0o755))
	t.Setenv("PATH", launchBin)
	t.Setenv("ANGELA_TEST_SHELL", "launch")
	const dotenvKey = "ANGELA_TEST_SHELL_DOTENV"
	for _, name := range []string{dotenvKey, "HOME"} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	require.NoError(t, os.WriteFile(".env", []byte(dotenvKey+"=dotenv\n"), 0o600))
	writeConfig := func(value string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"env": map[string]string{"PATH": projectBin, "ANGELA_TEST_SHELL": value}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), data, 0o600))
	}
	writeConfig("project")
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(ctx)
	require.NoError(t, cmd.Flags().Set("cwd", project))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, "dotenv", os.Getenv(dotenvKey))
	t.Setenv("HOME", "after-launch")
	require.Equal(t, projectBin, os.Getenv("PATH"))
	worker, err := ws.App().RunShell(ctx, shell.RunOptions{Command: `fixture-exec; echo "$ANGELA_TEST_SHELL"`}, nil)
	require.NoError(t, err)
	require.Equal(t, "project\nproject\n", worker.Output)

	check := func(value string) {
		t.Helper()
		const command = `fixture-exec
./script
echo "$HOME:$ANGELA_TEST_SHELL:$ANGELA_TEST_SHELL_DOTENV"
jq -n -r 'env.ANGELA_TEST_SHELL'`
		result, err := ws.RunUserShellCommand(ctx, "", command, 80, nil, false)
		require.NoError(t, err)
		require.Zero(t, result.ExitCode)
		require.Equal(t, "launch\nlaunch\n"+home.Dir()+":"+value+":\n"+value+"\n", result.Output)
	}
	check("launch")
	require.NoError(t, ws.SetEnv("ANGELA_TEST_SHELL", "session"))
	check("session")
	writeConfig("reloaded")
	require.NoError(t, ws.ReloadFromDisk(ctx))
	require.Equal(t, "reloaded", os.Getenv("ANGELA_TEST_SHELL"))
	check("session")
	require.NoError(t, ws.UnsetEnv("ANGELA_TEST_SHELL"))
	check("launch")
}

func TestWorkerShellOutput(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a Unix execution worker and cat")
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
	require.NoError(t, ws.MCPWaitForInit(ctx))

	// NOTE: JSON escaping alone would exceed the message limit, and a
	// text-only response would also corrupt the last byte.
	output := strings.Repeat("<", 11<<20) + "\xff"
	path := filepath.Join(project, "output")
	require.NoError(t, os.WriteFile(path, []byte(output), 0o600))
	const command = "cat output; printf warning >&2; exit 7"
	var progress strings.Builder
	opts := shell.RunOptions{Command: command, TermWidth: 80}
	streamed, err := ws.App().RunShell(ctx, opts, func(chunk string) {
		progress.WriteString(chunk)
	})
	require.NoError(t, err)
	require.Equal(t, 7, streamed.ExitCode)
	require.True(t, streamed.Output == output+"warning")
	require.True(t, progress.String() == streamed.Output)

	captured, err := ws.App().RunShell(ctx, opts, nil)
	require.NoError(t, err)
	require.Equal(t, 7, captured.ExitCode)
	require.True(t, captured.Output == output+"\nwarning")

	host, err := ws.RunUserShellCommand(ctx, "", command, 80, nil, false)
	require.NoError(t, err)
	require.Equal(t, captured.ExitCode, host.ExitCode)
	require.True(t, captured.Output == host.Output)

	// NOTE: Persisted history expects valid UTF-8.
	sess, err := ws.CreateSession(ctx, "shell output")
	require.NoError(t, err)
	output = strings.Repeat("x", 2<<20)
	require.NoError(t, os.WriteFile(path, []byte(output), 0o600))
	_, err = ws.RunUserShellCommand(ctx, sess.ID, command, 80, func(string) {}, false)
	require.NoError(t, err)
	messages, err := ws.ListMessages(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	saved := messages[0].ShellCommands()
	require.Len(t, saved, 1)
	require.Equal(t, 7, saved[0].ExitCode)
	require.True(t, saved[0].Output == output+"warning")

	// NOTE: A single builtin write leaves a large unsent tail on cancellation.
	workerCtx, stopWorkerCommand := context.WithCancel(ctx)
	defer stopWorkerCommand()
	progress.Reset()
	large := shell.RunOptions{Command: `jq -n -r '"x" * 8388608'`}
	workerPartial, err := ws.App().RunShell(workerCtx, large, func(chunk string) {
		progress.WriteString(chunk)
		stopWorkerCommand()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, progress.Len())
	require.True(t, workerPartial.Output == progress.String())

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	progress.Reset()
	partial, err := ws.RunUserShellCommand(cancelCtx, sess.ID, "printf first; printf second", 80, func(chunk string) {
		progress.WriteString(chunk)
		cancel()
	}, false)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, "first", progress.String())
	require.Equal(t, progress.String(), partial.Output)
	messages, err = ws.ListMessages(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
}

func TestInteractiveWorkerDataDirectory(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(fmt.Sprintf("inside-%t", allowed), func(t *testing.T) {
			isolateSessionEnv(t)
			project := t.TempDir()
			data := filepath.Join(t.TempDir(), "outside")
			if allowed {
				data = filepath.Join(project, "custom")
			}
			body, err := json.Marshal(map[string]any{"options": map[string]string{"data_directory": data}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), body, 0o600))
			cmd := newUnsandboxedWorkspaceTestCmd(t, "")
			cmd.Use = rootCommandName
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.Flags().Set("cwd", project))
			ws, cleanup, err := setupLocalWorkspace(cmd)
			if !allowed {
				require.ErrorContains(t, err, "outside authorized roots")
				require.NoDirExists(t, data)
				return
			}
			require.NoError(t, err)
			defer cleanup()
			require.Equal(t, data, ws.Config().Options.DataDirectory)
			require.FileExists(t, filepath.Join(data, "angela.db"))
			require.NotContains(t, ws.SandboxState().Defaults.ReadWrite, data)
			require.NoDirExists(t, filepath.Join(project, ".angela"))
		})
	}
}

func TestInteractiveWorkerImplicitReload(t *testing.T) {
	if sandbox.CurrentStatus(true).Backend == sandbox.BackendNone {
		t.Skip("platform has no execution worker")
	}
	isolateSessionEnv(t)
	ctx := t.Context()
	project := t.TempDir()
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(ctx)
	require.NoError(t, cmd.Flags().Set("cwd", project))
	writeModelsFixtureConfig(t, project)
	exe, err := os.Executable()
	require.NoError(t, err)
	writeServer := func(path string) {
		t.Helper()
		args := []string{"-test.run=^TestWorkerServiceHelper$", "--", "worker-service", "mcp", path}
		settings := map[string]config.MCPs{"mcp": {"fixture": {Type: config.MCPStdio, Command: exe, Args: args}}}
		data, err := json.Marshal(settings)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(config.GlobalConfig(), data, 0o600))
	}
	writeServer(filepath.Join(project, "absent"))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NoError(t, ws.MCPWaitForInit(ctx))
	require.NoError(t, ws.MCPDisable("fixture"))
	marker := filepath.Join(project, "marker")
	require.NoError(t, os.WriteFile(marker, []byte("present"), 0o600))
	writeServer(marker)
	require.NoError(t, ws.SetConfigField(config.ScopeGlobal, "options.tui.transparent", true))
	require.NoError(t, ws.MCPEnable(ctx, "fixture"))
	contents, err := ws.ReadMCPResource(ctx, "fixture", workerFixtureURI)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Contains(t, contents[0].Text, ":true")

	// NOTE: Removing a definition retires its choice even if it is restored
	// before the next service refresh.
	require.NoError(t, ws.MCPDisable("fixture"))
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(`{}`), 0o600))
	require.NoError(t, ws.SetConfigField(config.ScopeGlobal, "options.tui.transparent", false))
	require.NotContains(t, ws.Config().MCP, "fixture")
	writeServer(marker)
	require.NoError(t, ws.SetConfigField(config.ScopeGlobal, "options.tui.transparent", true))
	<-ws.App().MCPClients.Attach(ctx, ws.Store(), []string{"fixture"})
	_, err = ws.ReadMCPResource(ctx, "fixture", workerFixtureURI)
	require.NoError(t, err)
	_, err = ws.ChangeSandbox(ctx, ws.SandboxState().Generation, sandbox.Policy{})
	require.NoError(t, err)
	require.NoError(t, ws.MCPWaitForInit(ctx))
	_, err = ws.ReadMCPResource(ctx, "fixture", workerFixtureURI)
	require.NoError(t, err)
}

func TestInteractiveWorkerRejectsUnconfirmedReload(t *testing.T) {
	isolateSessionEnv(t)
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("cwd", t.TempDir()))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	if ws.App().Worker == nil {
		t.Skip("platform has no execution worker")
	}
	require.NoError(t, ws.MCPWaitForInit(t.Context()))
	require.NoError(t, ws.Store().BindExecutionSettings(t.Context(), func(_ context.Context, settings config.ExecutionSettings) error {
		if len(settings.MCP) != 0 {
			return os.ErrPermission
		}
		return nil
	}))
	err = ws.SetConfigField(config.ScopeGlobal, "mcp.fixture", config.MCPConfig{Type: config.MCPStdio, Command: "fixture", Disabled: true})
	require.ErrorIs(t, err, os.ErrPermission)
	require.Equal(t, shim.Unavailable, ws.SandboxState().Phase)
	_, err = ws.ProjectNeedsInitialization()
	require.ErrorIs(t, err, shim.ErrUnavailable)
	_, err = ws.ListCustomCommands(t.Context())
	require.ErrorIs(t, err, shim.ErrUnavailable)
	_, err = ws.ListCompletionFiles(t.Context(), 1, 10)
	require.ErrorIs(t, err, shim.ErrUnavailable)
	_, err = ws.App().RunShell(t.Context(), shell.RunOptions{Command: "echo worker > replayed"}, nil)
	require.ErrorIs(t, err, shim.ErrUnavailable)
	result, err := ws.RunUserShellCommand(t.Context(), "", "echo host", 80, nil, false)
	require.NoError(t, err)
	require.Equal(t, "host\n", result.Output)
	require.NoFileExists(t, filepath.Join(ws.WorkingDir(), "replayed"))
	require.Equal(t, shim.Unavailable, ws.SandboxState().Phase)
}

func TestInteractiveWorkerProtectsAttachmentsAndReload(t *testing.T) {
	if runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI < 3 {
		t.Skip("requires Landlock ABI 3")
	}
	isolateSessionEnv(t)
	project, outside := t.TempDir(), t.TempDir()
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("cwd", project))
	writeModelsFixtureConfig(t, project)
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	ctx := t.Context()
	require.NoError(t, ws.App().MCPClients.WaitForInit(ctx))
	state := ws.SandboxState()
	sess, err := ws.CreateSession(ctx, "accepted session")
	require.NoError(t, err)
	accepted := ws.App().AgentCoordinator.BeginAccepted(ctx, sess.ID)
	require.NotNil(t, accepted)
	_, err = ws.ChangeSandbox(ctx, state.Generation, sandbox.Policy{})
	require.ErrorContains(t, err, "active")
	accepted.Close()
	accepted.Close()
	pdf := filepath.Join(outside, "document.pdf")
	content := []byte("%PDF-1.7\n\x00\xff\n%%EOF")
	require.NoError(t, os.WriteFile(pdf, content, 0o600))
	files, err := ws.App().ReadAttachments(ctx, []string{pdf, pdf})
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.Equal(t, content, files[1].Content)
	recording := filepath.Join(project, "clip.webm")
	header := []byte{0x1a, 0x45, 0xdf, 0xa3}
	require.NoError(t, os.WriteFile(recording, header, 0o600))
	require.NoError(t, os.Truncate(recording, 9<<20))
	files, err = ws.App().ReadAttachments(ctx, []string{recording})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Len(t, files[0].Content, 9<<20)
	require.Equal(t, header, files[0].Content[:len(header)])
	limited := sandbox.Policy{Enabled: true, Config: sandbox.Config{AllowNetwork: true, ReadWrite: []string{project, ws.Config().Options.DataDirectory}, ReadOnly: []string{config.GlobalWorkspaceDir()}}}
	state, err = ws.ChangeSandbox(ctx, state.Generation, limited)
	require.NoError(t, err)
	_, err = ws.App().ReadAttachments(ctx, []string{pdf})
	require.Error(t, err)
	private := filepath.Join(outside, "config.json")
	require.NoError(t, os.WriteFile(private, []byte(`{"options":{"debug":true}}`), 0o600))
	sidecar := filepath.Join(ws.Config().Options.DataDirectory, "recent_models.json")
	require.NoError(t, os.Symlink(private, sidecar))
	_, err = ws.App().Reload(ctx)
	require.ErrorContains(t, err, "symlink")
	require.Equal(t, state, ws.SandboxState())
	require.NoError(t, os.Remove(sidecar))
	require.NoError(t, os.Symlink(private, filepath.Join(project, ".angela.json")))
	_, err = ws.App().Reload(ctx)
	require.Error(t, err)
	require.Equal(t, state, ws.SandboxState())
	require.False(t, ws.Config().Options.Debug)
}

func TestDenyWithoutBubblewrapKeepsWorker(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	if _, err := os.Stat("/usr/bin/bwrap"); !os.IsNotExist(err) {
		t.Skip("requires absent bubblewrap")
	}
	isolateSessionEnv(t)
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Use = rootCommandName
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("cwd", t.TempDir()))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.NoError(t, ws.App().MCPClients.WaitForInit(t.Context()))
	before := ws.SandboxState()
	policy := sandbox.Policy{Enabled: true, Config: before.Defaults}
	policy.Config.Deny = []string{t.TempDir()}
	require.Eventually(t, func() bool {
		_, err = ws.ChangeSandbox(t.Context(), before.Generation, policy)
		return err != nil && strings.Contains(err.Error(), "bubblewrap")
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, before, ws.SandboxState())
}
