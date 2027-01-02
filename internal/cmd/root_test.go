package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestShouldEnableMetrics(t *testing.T) {
	tests := []struct {
		name           string
		disableMetrics string
		doNotTrack     string
		cfgDisabled    bool
		want           bool
	}{
		{"enabled by default", "", "", false, true},
		{"ANGELA_DISABLE_METRICS wins", "true", "", false, false},
		{"DO_NOT_TRACK wins", "", "true", false, false},
		{"config option wins", "", "", true, false},
		{"false-ish env vars do not disable", "false", "0", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ANGELA_DISABLE_METRICS", tt.disableMetrics)
			t.Setenv("DO_NOT_TRACK", tt.doNotTrack)

			cfg := &config.Config{Options: &config.Options{DisableMetrics: tt.cfgDisabled}}
			require.Equal(t, tt.want, shouldEnableMetrics(cfg))
		})
	}
}

func TestResolveCwd_DefaultsToGetwd(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.Flags().String("cwd", "", "")

	wantCwd, err := os.Getwd()
	require.NoError(t, err)

	got, err := ResolveCwd(cmd)
	require.NoError(t, err)
	require.Equal(t, wantCwd, got)
}

func TestResolveCwd_ChangesDirectoryWhenFlagSet(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "project")
	// NOTE: Reapplying the flag would reach the nested project.
	require.NoError(t, os.MkdirAll(filepath.Join(target, "project"), 0o755))
	resolvedTarget, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)

	for _, tc := range []struct{ name, flag string }{
		{"absolute", target},
		{"relative", "project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(root)
			cmd := &cobra.Command{}
			cmd.Flags().String("cwd", tc.flag, "")

			got, err := ResolveCwd(cmd)
			require.NoError(t, err)
			afterCwd, err := os.Getwd()
			require.NoError(t, err)
			require.Equal(t, afterCwd, got)
			resolvedAfter, err := filepath.EvalSymlinks(afterCwd)
			require.NoError(t, err)
			require.Equal(t, resolvedTarget, resolvedAfter)
		})
	}
}

// TestResolveCwd_GetwdErrorPropagates covers the os.Getwd error branch
// taken when no --cwd flag is set and the process's actual working
// directory has been removed out from under it. Not parallel: it
// mutates the process-wide working directory, like
// TestResolveCwd_ChangesDirectoryWhenFlagSet above.
func TestResolveCwd_GetwdErrorPropagates(t *testing.T) {
	switch runtime.GOOS {
	case "darwin":
		// On macOS, os.Getwd (and the underlying getcwd(3)) can keep
		// resolving "." successfully for a short while after its
		// directory has been rmdir'd out from under the process,
		// unlike Linux. The removed-cwd trick below isn't reliable
		// there.
		t.Skip("os.Getwd does not reliably error after its cwd is removed on macOS")
	case "windows":
		// On Windows, making a directory the process's current
		// directory holds a handle on it without FILE_SHARE_DELETE,
		// so os.Remove below fails outright with a sharing violation
		// instead of succeeding and later making Getwd fail. The
		// removed-cwd trick can't even get started there.
		t.Skip("a process's own current directory cannot be removed on Windows")
	}

	removed := t.TempDir()
	t.Chdir(removed)
	require.NoError(t, os.Remove(removed))

	cmd := &cobra.Command{}
	cmd.Flags().String("cwd", "", "")

	_, err := ResolveCwd(cmd)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get current working directory")
}

func TestOpenLocalWorkspace_StartupDefaults(t *testing.T) {
	const both = `{"yolo":true,"sandbox":true}`
	for _, tt := range []struct {
		name, settings string
		args           []string
		wantMode       permission.PermissionMode
		wantSandbox    bool
	}{
		{"defaults", `{}`, nil, permission.ModeManual, true},
		{"configured off", `{"sandbox":false}`, nil, permission.ModeManual, false},
		{"yolo only", `{"yolo":true}`, nil, permission.ModeYolo, true},
		{"sandbox only", `{"sandbox":true}`, nil, permission.ModeManual, true},
		{"both", both, nil, permission.ModeYolo, true},
		{"enable both", `{"yolo":false,"sandbox":false}`, []string{"--yolo", "--sandbox"}, permission.ModeYolo, true},
		{"disable yolo", both, []string{"--yolo=false"}, permission.ModeManual, true},
		{"disable sandbox", both, []string{"--sandbox=false"}, permission.ModeYolo, false},
		{"disable both", both, []string{"--yolo=false", "--sandbox=false"}, permission.ModeManual, false},
		{"edits only", `{}`, []string{"--auto-accept-edits"}, permission.ModeAutoAcceptEdits, true},
		{"edits override yolo", both, []string{"--auto-accept-edits"}, permission.ModeAutoAcceptEdits, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolateSessionEnv(t)
			cmd := newSetupWorkspaceTestCmd(t, t.TempDir())
			cmd.Flags().Bool("auto-accept-edits", false, "")
			require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(tt.settings), 0o600))
			require.NoError(t, cmd.ParseFlags(tt.args))
			opts := localWorkspaceOptionsFromFlags(cmd, t.TempDir())

			// NOTE: Resolve the real profile without confining the test process.
			resolve := opts.Sandbox
			var gotSandbox bool
			opts.Sandbox = func(cwd, dataDir string, startup config.SandboxStartup, grants sandbox.ContainerGrants) (sandbox.Config, bool, error) {
				_, got, err := resolve(cwd, dataDir, startup, grants)
				gotSandbox = got
				return sandbox.Config{}, false, err
			}
			ws, cleanup, err := openLocalWorkspace(t.Context(), opts)
			require.NoError(t, err)
			t.Cleanup(cleanup)
			require.Equal(t, tt.wantMode, ws.PermissionMode())
			require.Equal(t, tt.wantSandbox, gotSandbox)
			data, err := os.ReadFile(config.GlobalConfig())
			require.NoError(t, err)
			require.JSONEq(t, tt.settings, string(data))
		})
	}
}

// newSetupWorkspaceTestCmd builds a standalone command carrying the
// flags setupLocalWorkspace reads, reusing newSandboxTestCmd (see
// sandbox_test.go) for the --sandbox-* flags.
func newSetupWorkspaceTestCmd(t *testing.T, dataDir string) *cobra.Command {
	t.Helper()
	t.Cleanup(home.SetDirForTest(t.TempDir()))
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("ANGELA_DISABLE_METRICS", "true")
	return newWorkspaceCmdWithTestFlags(t, dataDir)
}

func newWorkspaceCmdWithTestFlags(t *testing.T, dataDir string) *cobra.Command {
	t.Helper()
	cmd := newSandboxTestCmd(t)
	cmd.Flags().Bool("debug", false, "")
	cmd.Flags().Bool("yolo", false, "")
	cmd.Flags().StringSlice("channels", nil, "")
	cmd.Flags().String("data-dir", dataDir, "")
	cmd.Flags().String("cwd", "", "")
	return cmd
}

// NOTE: In-process sandbox entry would confine the rest of the test binary.
func newUnsandboxedWorkspaceTestCmd(t *testing.T, dataDir string) *cobra.Command {
	t.Helper()
	cmd := newSetupWorkspaceTestCmd(t, dataDir)
	require.NoError(t, cmd.Flags().Set("sandbox", "false"))
	return cmd
}

func TestSetupLocalWorkspace_SubagentLimits(t *testing.T) {
	for _, command := range []string{"angela", "run", "acp"} {
		t.Run(command, func(t *testing.T) {
			isolateSessionEnv(t)
			cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
			cmd.Use = command
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.Flags().Set("cwd", t.TempDir()))
			ws, cleanup, err := setupLocalWorkspace(cmd)
			require.NoError(t, err)
			t.Cleanup(cleanup)
			limits := ws.Store().SubagentLimits()
			require.Equal(t, 2, limits.Depth)
			if command == "angela" {
				require.True(t, limits.AllowsAnother(7))
				require.False(t, limits.AllowsAnother(8))
			} else {
				require.True(t, limits.AllowsAnother(8))
			}
		})
	}
}

func TestSetupLocalWorkspace_StartupWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		blocked, fail bool
	}{
		{"run repairs protection", "run", false, false},
		{"run warns without blocking", "run", true, false},
		{"TUI handles its own warnings", "angela", true, false},
		{"failed TUI falls back to stderr", "angela", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateSessionEnv(t)
			t.Setenv("HOME", t.TempDir())
			cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
			cmd.Use = tc.command
			cmd.SetContext(t.Context())
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			require.NoError(t, os.WriteFile(config.GlobalPrivateConfig(), []byte(legacyMCPConfig), 0o600))
			ignore := filepath.Join(filepath.Dir(config.GlobalConfig()), ".gitignore")
			if tc.blocked {
				require.NoError(t, os.WriteFile(ignore, []byte("!/.oauth.json\n"), 0o600))
			}
			if tc.fail {
				require.NoError(t, cmd.Flags().Set("sandbox-ro", "/extra"))
			}

			ws, cleanup, err := setupLocalWorkspace(cmd)
			if cleanup != nil {
				t.Cleanup(cleanup)
			}
			if tc.fail {
				require.ErrorContains(t, err, "--sandbox-ro")
			} else {
				require.NoError(t, err)
				if !tc.blocked {
					require.NoError(t, ws.Store().CheckOAuthProtection())
				}
			}
			require.Empty(t, stdout.String())
			got := stderr.String()
			if tc.command == "angela" && !tc.fail {
				require.Empty(t, got)
				got = strings.Join(ws.StartupWarnings(), "\n")
			}
			require.Equal(t, 1, strings.Count(got, "log in again"))
			require.Equal(t, tc.blocked, strings.Contains(got, ".gitignore"))
			require.NotContains(t, got, "fixture-credential")
		})
	}
}

func TestSetupLocalWorkspace_SandboxFlagErrorPropagates(t *testing.T) {
	t.Chdir(t.TempDir())
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	require.NoError(t, cmd.Flags().Set("sandbox-ro", "/extra"))

	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.Nil(t, ws)
	require.Nil(t, cleanup)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--sandbox-ro")
}

func TestSetupLocalWorkspace_SandboxEnabled_EntersWithoutError(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("in-place sandbox entry requires Linux or macOS")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// NOTE: The sandboxed child cannot remove the temp tree containing
	// its global config. Let the parent own all fixture directories.
	const dataDirEnv = "ANGELA_TEST_IN_PLACE_SANDBOX_DATA_DIR"
	dataDir := os.Getenv(dataDirEnv)
	if dataDir == "" {
		isolateSessionEnv(t)
		exe, err := os.Executable()
		require.NoError(t, err)
		dataDir = t.TempDir()
		child := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$")
		child.Env = append(os.Environ(), dataDirEnv+"="+dataDir, "HOME="+t.TempDir())
		if testing.CoverMode() != "" {
			// NOTE: Go writes both temporary and runtime coverage files after entry.
			child.Env = append(child.Env, "TMPDIR="+dataDir, "GOCOVERDIR="+dataDir)
		}
		out, err := child.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}

	cmd := newWorkspaceCmdWithTestFlags(t, dataDir)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))
	cmd.SetContext(ctx)

	_, cleanup, err := setupLocalWorkspace(cmd)
	if cleanup != nil {
		cleanup()
	}
	if err != nil {
		require.NotContains(t, err.Error(), "failed to enter sandbox")
	}
}

// TestSetupLocalWorkspace_EnableImageToolsFlagSetsOverride pins that
// --enable-image-tools reaches the runtime override as a tri-state
// value, so the built-in image tools can be forced on for a single run
// without touching angela.json.
func TestSetupLocalWorkspace_EnableImageToolsFlagSetsOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Flags().Bool("enable-image-tools", false, "")
	require.NoError(t, cmd.Flags().Set("enable-image-tools", "true"))

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd.SetContext(ctx)

	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	got := ws.Store().Overrides().EnableImageTools
	require.NotNil(t, got)
	require.True(t, *got)
}

// TestSetupLocalWorkspace_CommitDiffRunesFlagSetsOverride pins that
// --max-diff-runes reaches the runtime override, so a single
// `angela commit` can raise or lower the diff budget without touching
// angela.json.
func TestSetupLocalWorkspace_CommitDiffRunesFlagSetsOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.Flags().Int("max-diff-runes", 0, "")
	require.NoError(t, cmd.Flags().Set("max-diff-runes", "777"))

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd.SetContext(ctx)

	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	got := ws.Store().Overrides().CommitDiffRunes
	require.NotNil(t, got)
	require.Equal(t, 777, *got)
	require.Equal(t, 777, ws.Store().CommitDiffRunes())
}

// TestRandomExitMessage pins the two invariants callers rely on: every
// message is short enough for a single status line, and the choice is
// actually randomized rather than a hardcoded string.
func TestRandomExitMessage(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}
	for range 200 {
		msg := randomExitMessage()
		require.LessOrEqual(t, len(msg), 40, "exit message must fit a single status line: %q", msg)
		seen[msg] = true
	}
	require.Greater(t, len(seen), 1, "randomExitMessage should not always return the same message")
}

func TestMaybePrependStdin_PipedInputIsPrepended(t *testing.T) {
	swapStdinPipe(t, "piped context")

	got, err := MaybePrependStdin("the prompt")
	require.NoError(t, err)
	require.Equal(t, "piped context\n\nthe prompt", got)
}

func TestMaybePrependStdin_RegularFileIsPrepended(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdin.txt")
	require.NoError(t, os.WriteFile(path, []byte("file context"), 0o644))

	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	orig := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = orig }()

	got, err := MaybePrependStdin("the prompt")
	require.NoError(t, err)
	require.Equal(t, "file context\n\nthe prompt", got)
}

// swapStdinPipe replaces os.Stdin with the read end of an OS pipe carrying
// content, restoring the original via t.Cleanup. The pipe's read end
// reports as a named pipe under os.Stat, matching how a shell-piped
// `cmd | angela run` invocation looks to MaybePrependStdin.
func swapStdinPipe(t *testing.T, content string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)

	_, err = io.WriteString(w, content)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = orig })
}

type fakeSessionListWorkspace struct {
	sessions map[string]session.Session
	listErr  error
}

func (f *fakeSessionListWorkspace) GetSession(_ context.Context, id string) (session.Session, error) {
	if s, ok := f.sessions[id]; ok {
		return s, nil
	}
	return session.Session{}, errors.New("not found")
}

func (f *fakeSessionListWorkspace) ListSessions(context.Context) ([]session.Session, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]session.Session, 0, len(f.sessions))
	for _, s := range f.sessions {
		out = append(out, s)
	}
	return out, nil
}

func TestResolveWorkspaceSessionID_DirectMatch(t *testing.T) {
	t.Parallel()

	want := session.Session{ID: "session-uuid-1", Title: "Direct"}
	ws := &fakeSessionListWorkspace{sessions: map[string]session.Session{want.ID: want}}

	got, err := resolveWorkspaceSessionID(t.Context(), ws, want.ID)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestResolveWorkspaceSessionID_HashPrefixMatch(t *testing.T) {
	t.Parallel()

	target := session.Session{ID: "session-uuid-3", Title: "Prefix match"}
	ws := &fakeSessionListWorkspace{sessions: map[string]session.Session{target.ID: target}}

	hash := session.HashID(target.ID)
	got, err := resolveWorkspaceSessionID(t.Context(), ws, hash[:6])
	require.NoError(t, err)
	require.Equal(t, target, got)
}

func TestResolveWorkspaceSessionID_AmbiguousMatch(t *testing.T) {
	t.Parallel()

	sessions := map[string]session.Session{
		"session-uuid-4": {ID: "session-uuid-4", Title: "First"},
		"session-uuid-5": {ID: "session-uuid-5", Title: "Second"},
	}
	ws := &fakeSessionListWorkspace{sessions: sessions}

	// Every hash has "" as a prefix, so an empty query matches all sessions
	// and forces the ambiguous branch without needing a real hash collision.
	_, err := resolveWorkspaceSessionID(t.Context(), ws, "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "is ambiguous")
}

func TestResolveWorkspaceSessionID_NotFound(t *testing.T) {
	t.Parallel()

	ws := &fakeSessionListWorkspace{sessions: map[string]session.Session{}}

	_, err := resolveWorkspaceSessionID(t.Context(), ws, "missing")
	require.Error(t, err)
	require.Contains(t, err.Error(), "session not found: missing")
}

func TestResolveWorkspaceSessionID_ListSessionsErrorPropagates(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("db exploded")
	ws := &fakeSessionListWorkspace{listErr: wantErr}

	_, err := resolveWorkspaceSessionID(t.Context(), ws, "missing")
	require.ErrorIs(t, err, wantErr)
}

func TestCreateDotAngelaDir_CreatesDirAndGitignore(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), ".angela")
	require.NoError(t, createDotAngelaDir(dir))

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())

	content, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	require.NoError(t, err)
	require.Equal(t, defaultGitIgnore, string(content))
}

func TestCreateDotAngelaDir_UpgradesOldGitignore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gitIgnorePath := filepath.Join(dir, ".gitignore")
	require.NoError(t, os.WriteFile(gitIgnorePath, []byte(oldGitIgnore), 0o644))

	require.NoError(t, createDotAngelaDir(dir))

	content, err := os.ReadFile(gitIgnorePath)
	require.NoError(t, err)
	require.Equal(t, defaultGitIgnore, string(content))
}

func TestCreateDotAngelaDir_PreservesCustomGitignore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gitIgnorePath := filepath.Join(dir, ".gitignore")
	require.NoError(t, os.WriteFile(gitIgnorePath, []byte("custom\n"), 0o644))

	require.NoError(t, createDotAngelaDir(dir))

	content, err := os.ReadFile(gitIgnorePath)
	require.NoError(t, err)
	require.Equal(t, "custom\n", string(content))
}

func TestCreateDotAngelaDir_MkdirFailurePropagates(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	err := createDotAngelaDir(filepath.Join(blocker, "sub"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to create data directory")
}

// TestCreateDotAngelaDir_WriteGitignoreFailurePropagates covers the
// error branch when the directory already exists but is not writable,
// so writing a fresh .gitignore into it fails. POSIX-only: Windows
// doesn't enforce the same directory-mode write check and root bypasses
// file mode permission checks entirely.
func TestCreateDotAngelaDir_WriteGitignoreFailurePropagates(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission model")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode permission checks")
	}

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	err := createDotAngelaDir(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to create .gitignore file")
}

// TestSupportsProgressBar_NotATerminalIsFalse pins the short-circuit: when
// stderr isn't a terminal, env vars that would otherwise enable progress
// bars (TERM_PROGRAM, WT_SESSION) must not matter.
func TestSupportsProgressBar_NotATerminalIsFalse(t *testing.T) {
	getOutput := swapStderrPipe(t)
	t.Cleanup(func() { getOutput() })

	t.Setenv("TERM_PROGRAM", "iterm2")
	t.Setenv("WT_SESSION", "some-session")

	require.False(t, supportsProgressBar())
}

// TestResolveCwd_ChdirErrorPropagates covers the failure path: a
// --cwd pointing at a directory that doesn't exist must fail instead
// of silently falling back to the current directory. os.Chdir never
// succeeds here, so the process's real working directory is never
// touched and this is safe to run in parallel with other tests.
func TestResolveCwd_ChdirErrorPropagates(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{}
	cmd.Flags().String("cwd", filepath.Join(t.TempDir(), "does-not-exist"), "")

	_, err := ResolveCwd(cmd)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to change directory")
}

// TestMaybePrependStdin_NonPipeNonRegularStdinLeavesPromptUnchanged
// covers stdin that is neither a named pipe nor a regular file (e.g. a
// character device like os.DevNull): the prompt must pass through
// untouched rather than trying to read from it.
func TestMaybePrependStdin_NonPipeNonRegularStdinLeavesPromptUnchanged(t *testing.T) {
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer f.Close()

	orig := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = orig }()

	got, err := MaybePrependStdin("the prompt")
	require.NoError(t, err)
	require.Equal(t, "the prompt", got)
}

// TestMaybePrependStdin_ReadErrorPropagates covers the io.ReadAll error
// branch: stdin reports as a regular file (so MaybePrependStdin commits
// to reading it) but the underlying descriptor is write-only, so the
// read itself fails and the error must propagate rather than being
// swallowed.
func TestMaybePrependStdin_ReadErrorPropagates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdin.txt")
	require.NoError(t, os.WriteFile(path, []byte("unreadable"), 0o644))

	f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
	require.NoError(t, err)
	defer f.Close()

	orig := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = orig }()

	got, err := MaybePrependStdin("the prompt")
	require.Error(t, err)
	require.Equal(t, "the prompt", got, "the original prompt must be returned unchanged alongside the error")
}

// TestLocalSkillsDiscoveryConfig_PropagatesOptionsAndResolver pins the
// field-by-field mapping from the loaded config to skills.DiscoveryConfig:
// each field must come from the actual store rather than a zero value.
func TestLocalSkillsDiscoveryConfig_PropagatesOptionsAndResolver(t *testing.T) {
	isolateSessionEnv(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "angela.json"), []byte(`{
		"options": {"skills_paths": ["./my-skills"], "disabled_skills": ["foo"]}
	}`), 0o644))

	store, err := config.Init(cwd, t.TempDir(), false)
	require.NoError(t, err)

	dc := localSkillsDiscoveryConfig(store)
	require.Contains(t, dc.SkillsPaths, "./my-skills", "the configured path must survive alongside any default discovery paths")
	require.Equal(t, []string{"foo"}, dc.DisabledSkills)
	require.Equal(t, store.WorkingDir(), dc.WorkingDir)
}

func kittyPlaceholdersPtrBool(b bool) *bool {
	return &b
}

// TestEnableImageToolsFlag pins the tri-state behavior of
// --enable-image-tools: unset must defer to config/auto-detection
// (nil), while an explicit true or false always wins.
func TestEnableImageToolsFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		set  bool
		val  string
		want *bool
	}{
		{"not set", false, "", nil},
		{"set to true", true, "true", kittyPlaceholdersPtrBool(true)},
		{"set to false", true, "false", kittyPlaceholdersPtrBool(false)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := &cobra.Command{}
			cmd.Flags().Bool("enable-image-tools", false, "")
			if tt.set {
				require.NoError(t, cmd.Flags().Set("enable-image-tools", tt.val))
			}
			got := optionalBoolFlag(cmd, "enable-image-tools")
			if tt.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, *tt.want, *got)
		})
	}
}

func TestTranslateFlag(t *testing.T) {
	t.Parallel()
	for _, cmd := range []*cobra.Command{rootCmd, runCmd} {
		flag := cmd.Flags().Lookup("translate")
		require.NotNil(t, flag, cmd.Name())
		require.Equal(t, "bool", flag.Value.Type())
	}
	require.Nil(t, acpCmd.Flags().Lookup("translate"))
	for _, tc := range []struct {
		args []string
		want *bool
	}{
		{nil, nil},
		{[]string{"--translate"}, new(true)},
		{[]string{"--translate=false"}, new(false)},
	} {
		cmd := &cobra.Command{}
		addTranslationFlag(cmd)
		require.NoError(t, cmd.ParseFlags(tc.args))
		require.Equal(t, tc.want, localWorkspaceOptionsFromFlags(cmd, "").Translate)
	}
}

func TestSetupLocalWorkspace_TranslateFlag(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured bool
		args       []string
		want       bool
	}{
		{"inherit", true, nil, true},
		{"enable", false, []string{"--translate"}, true},
		{"disable", true, []string{"--translate=false"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateSessionEnv(t)
			body := `{"options":{"translation":{"enabled":` + strconv.FormatBool(tc.configured) + `,"communication_language":"French"}}}`
			require.NoError(t, os.WriteFile("angela.json", []byte(body), 0o600))
			cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
			cmd.SetContext(t.Context())
			addTranslationFlag(cmd)
			require.NoError(t, cmd.ParseFlags(tc.args))
			ws, cleanup, err := setupLocalWorkspace(cmd)
			require.NoError(t, err)
			t.Cleanup(cleanup)
			require.Equal(t, tc.want, ws.TranslationPolicy().Enabled)
			require.Equal(t, tc.configured, ws.Config().Options.Translation.Enabled)
			data, err := os.ReadFile("angela.json")
			require.NoError(t, err)
			require.JSONEq(t, body, string(data))
		})
	}
}

func TestSetupLocalWorkspace_TranslateNeedsLanguages(t *testing.T) {
	isolateSessionEnv(t)
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.SetContext(t.Context())
	addTranslationFlag(cmd)
	require.NoError(t, cmd.ParseFlags([]string{"--translate"}))
	_, cleanup, err := setupLocalWorkspace(cmd)
	if cleanup != nil {
		cleanup()
	}
	require.ErrorContains(t, err, "options.translation.communication_language")
}

func TestSetupLocalWorkspace_IncompleteTranslationConfigWarns(t *testing.T) {
	isolateSessionEnv(t)
	require.NoError(t, os.WriteFile("angela.json", []byte(`{"options":{"translation":{"enabled":true}}}`), 0o600))
	cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
	cmd.SetContext(t.Context())
	addTranslationFlag(cmd)
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	require.False(t, ws.TranslationPolicy().Enabled)
	require.Contains(t, ws.TranslationPolicy().Warning, "options.translation.communication_language")
}

func TestDataMaskingFlag(t *testing.T) {
	t.Parallel()
	require.NotNil(t, rootCmd.PersistentFlags().Lookup("data-masking"))
	for _, tc := range []struct {
		args []string
		want *bool
	}{
		{nil, nil}, {[]string{"--data-masking"}, new(true)}, {[]string{"--data-masking=false"}, new(false)},
	} {
		root, child := &cobra.Command{Use: "angela"}, &cobra.Command{Use: "run"}
		root.PersistentFlags().Bool("data-masking", false, "")
		root.AddCommand(child)
		require.NoError(t, child.ParseFlags(tc.args))
		require.Equal(t, tc.want, localWorkspaceOptionsFromFlags(child, "").DataMasking)
	}
}

// TestVSCodeContextFromFlags pins that the editor context is an opt-in of
// the command that defines --no-vscode-context: a command without the flag
// must never ask for the long-lived VS Code connection.
func TestVSCodeContextFromFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		defined bool
		val     string
		want    bool
	}{
		{"command without the flag", false, "", false},
		{"flag defined and not passed", true, "", true},
		{"flag passed", true, "true", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := &cobra.Command{}
			if tt.defined {
				cmd.Flags().Bool("no-vscode-context", false, "")
			}
			if tt.val != "" {
				require.NoError(t, cmd.Flags().Set("no-vscode-context", tt.val))
			}
			require.Equal(t, tt.want, vscodeContextFromFlags(cmd))
		})
	}
}

// TestKittyPlaceholdersFlag pins the tri-state behavior of
// --kitty-placeholders: unset must defer to config/auto-detection
// (nil), while an explicit true or false always wins, including an
// explicit false which is otherwise indistinguishable from the
// flag's zero-value default.
func TestKittyPlaceholdersFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		set  bool
		val  string
		want *bool
	}{
		{"not set", false, "", nil},
		{"set to true", true, "true", kittyPlaceholdersPtrBool(true)},
		{"set to false", true, "false", kittyPlaceholdersPtrBool(false)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := &cobra.Command{}
			cmd.Flags().Bool("kitty-placeholders", false, "")
			if tt.set {
				require.NoError(t, cmd.Flags().Set("kitty-placeholders", tt.val))
			}
			got := kittyPlaceholdersFlag(cmd)
			if tt.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, *tt.want, *got)
		})
	}
}

// TestShowSummaryFlag pins the tri-state behavior of --show-summary: unset
// must defer to options.tui.show_summary (nil), while an explicit true or
// false always wins.
func TestShowSummaryFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		set  bool
		val  string
		want *bool
	}{
		{"not set", false, "", nil},
		{"set to true", true, "true", kittyPlaceholdersPtrBool(true)},
		{"set to false", true, "false", kittyPlaceholdersPtrBool(false)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := &cobra.Command{}
			cmd.Flags().Bool("show-summary", false, "")
			if tt.set {
				require.NoError(t, cmd.Flags().Set("show-summary", tt.val))
			}
			got := showSummaryFlag(cmd)
			if tt.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, *tt.want, *got)
		})
	}
}

// TestSetupLocalWorkspace_AllowDockerSocketFlagSetsOverride pins that
// --sandbox-allow-docker-socket reaches the runtime override the /sandbox
// dialog reads, and that it stays off when the flag is omitted.
func TestSetupLocalWorkspace_AllowDockerSocketFlagSetsOverride(t *testing.T) {
	for _, set := range []bool{false, true} {
		t.Run(strconv.FormatBool(set), func(t *testing.T) {
			t.Chdir(t.TempDir())
			cmd := newUnsandboxedWorkspaceTestCmd(t, t.TempDir())
			if set {
				require.NoError(t, cmd.Flags().Set("sandbox-allow-docker-socket", "true"))
			}

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd.SetContext(ctx)

			ws, cleanup, err := setupLocalWorkspace(cmd)
			require.NoError(t, err)
			t.Cleanup(cleanup)

			require.Equal(t, set, ws.Store().Overrides().SandboxAllowDockerSocket)
		})
	}
}
