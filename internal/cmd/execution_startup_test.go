package cmd

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/scratch"
)

func TestHeadlessLiteralDataDirectory(t *testing.T) {
	isolateSessionEnv(t)
	cmd := newUnsandboxedWorkspaceTestCmd(t, "")
	cmd.Use = "run"
	cmd.SetContext(t.Context())
	cwd := t.TempDir()
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(`{"sandbox":true,"options":{"data_directory":".angela$archive"}}`), 0o600))
	ws, cleanup, err := setupLocalWorkspace(cmd)
	require.NoError(t, err)
	defer cleanup()
	require.Nil(t, ws.App().Worker)
	require.FileExists(t, filepath.Join(cwd, ".angela$archive", "angela.db"))

	cmd.Use = rootCommandName
	opts := localWorkspaceOptionsFromFlags(cmd, cwd)
	_, err = opts.startExecution(t.Context())
	require.ErrorContains(t, err, "requires a static data directory")

	cmd.Use = "run"
	require.NoError(t, cmd.Flags().Set("sandbox-no-network", "true"))
	opts = localWorkspaceOptionsFromFlags(cmd, cwd)
	_, err = opts.startExecution(t.Context())
	require.ErrorContains(t, err, "--sandbox-no-network requires --sandbox")
}

func TestExecutionWorktreeDataDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("requires git")
	}
	for _, tc := range []struct {
		name      string
		above     bool
		override  string
		link      bool
		sandboxed bool
		grant     bool
		absolute  bool
		wantErr   string
	}{
		{name: "discover existing parent state"},
		{name: "ignore state above worktree", above: true},
		{name: "project cannot select parent state", override: "../.angela", wantErr: "outside authorized roots"},
		{name: "project cannot select sibling", override: "../other", wantErr: "outside authorized roots"},
		{name: "check discovered state files", link: true, wantErr: "angela.db"},
		{name: "sandbox still needs explicit grant", sandboxed: true, wantErr: "outside authorized roots"},
		{name: "relative grant from workspace", sandboxed: true, grant: true},
		{name: "absolute grant", sandboxed: true, grant: true, absolute: true},
		{name: "grant does not authorize siblings", sandboxed: true, grant: true, override: "../other", wantErr: "outside authorized roots"},
		{name: "grant does not bypass state checks", sandboxed: true, grant: true, link: true, wantErr: "angela.db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sandboxed && sandbox.CurrentStatus(true).LandlockABI == 0 {
				t.Skip("requires Landlock")
			}
			isolateSessionEnv(t)
			parent, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			repo := filepath.Join(parent, "repo")
			require.NoError(t, exec.CommandContext(t.Context(), "git", "init", "-q", repo).Run())
			cwd := filepath.Join(repo, "src")
			require.NoError(t, os.Mkdir(cwd, 0o700))
			data := filepath.Join(repo, ".angela")
			if tc.above {
				data = filepath.Join(parent, ".angela")
			}
			require.NoError(t, os.Mkdir(data, 0o700))
			if tc.link {
				if err := os.Symlink(filepath.Join(parent, "outside.db"), filepath.Join(data, "angela.db")); err != nil {
					t.Skipf("requires symlinks: %v", err)
				}
			}
			if tc.override != "" {
				body := `{"options":{"data_directory":"` + tc.override + `"}}`
				require.NoError(t, os.WriteFile(filepath.Join(cwd, "angela.json"), []byte(body), 0o600))
			}
			cmd := newSetupWorkspaceTestCmd(t, "")
			cmd.Use = rootCommandName
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.Flags().Set("cwd", cwd))
			require.NoError(t, cmd.Flags().Set("sandbox", strconv.FormatBool(tc.sandboxed)))
			if tc.grant {
				// NOTE: The default temp grant must not cover the ancestor.
				t.Setenv("TMPDIR", t.TempDir())
				grant := "../.angela"
				if tc.absolute {
					grant = data
				}
				require.NoError(t, cmd.Flags().Set("sandbox-rw", grant))
			}
			ws, cleanup, err := setupLocalWorkspace(cmd)
			if cleanup != nil {
				defer cleanup()
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.NoDirExists(t, filepath.Join(repo, "other"))
				require.NoFileExists(t, filepath.Join(parent, "outside.db"))
				return
			}
			require.NoError(t, err)
			want := data
			if tc.above {
				want = filepath.Join(cwd, ".angela")
			}
			require.Equal(t, want, ws.Config().Options.DataDirectory)
			require.FileExists(t, filepath.Join(want, "angela.db"))
			state := ws.SandboxState()
			require.NotContains(t, state.Defaults.ReadWrite, data)
			if tc.sandboxed {
				require.Contains(t, state.Policy.Config.ReadWrite, data)
				require.True(t, state.Status.AllowsWriteDirectory(data))
				require.NoError(t, ws.MarkProjectInitialized())
			}
		})
	}
}

func TestExecutionSwitchRequiresWritableState(t *testing.T) {
	if sandbox.CurrentStatus(true).LandlockABI == 0 {
		t.Skip("requires Landlock")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("requires git")
	}
	for _, tc := range []struct {
		name, dataDir string
	}{
		{"discovered", ""},
		{"explicit", "../custom-state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateSessionEnv(t)
			repo := t.TempDir()
			require.NoError(t, exec.CommandContext(t.Context(), "git", "init", "-q", repo).Run())
			cwd := filepath.Join(repo, "src")
			require.NoError(t, os.Mkdir(cwd, 0o700))
			data := filepath.Join(repo, ".angela")
			if tc.dataDir == "" {
				require.NoError(t, os.Mkdir(data, 0o700))
			} else {
				data = filepath.Join(cwd, tc.dataDir)
			}
			t.Setenv("TMPDIR", t.TempDir())
			cmd := newUnsandboxedWorkspaceTestCmd(t, tc.dataDir)
			cmd.Use = rootCommandName
			ctx := t.Context()
			cmd.SetContext(ctx)
			require.NoError(t, cmd.Flags().Set("cwd", cwd))
			ws, cleanup, err := setupLocalWorkspace(cmd)
			require.NoError(t, err)
			defer cleanup()
			require.NoError(t, ws.MCPWaitForInit(ctx))
			require.Equal(t, data, ws.Config().Options.DataDirectory)
			before := ws.SandboxState()
			policy := sandbox.Policy{Enabled: true, Config: before.Defaults}
			if tc.dataDir != "" {
				policy.Config.ReadWrite = []string{cwd}
				policy.Config.ReadWriteFiles = []string{filepath.Join(data, "angela.db")}
			}
			require.NotContains(t, policy.Config.ReadWrite, data)
			_, err = ws.ChangeSandbox(ctx, before.Generation, policy)
			require.ErrorContains(t, err, data)
			require.ErrorContains(t, err, "--sandbox-rw")
			require.Equal(t, before, ws.SandboxState())
			require.NoError(t, ws.MarkProjectInitialized())

			// NOTE: A deny-only policy must leave worker state writable.
			for _, subpath := range []string{config.InitFlagFilename, scratch.ToolOutputDir, "locks"} {
				denied := filepath.Join(data, subpath)
				if subpath != config.InitFlagFilename {
					require.NoError(t, os.MkdirAll(denied, 0o700))
				}
				excluded := sandbox.Config{AllowNetwork: true, Deny: []string{denied}}
				_, err = ws.ChangeSandbox(ctx, before.Generation, sandbox.Policy{Enabled: true, Config: excluded})
				require.ErrorContains(t, err, "required path")
				require.Equal(t, before, ws.SandboxState())
			}

			policy.Config.ReadWrite = append(policy.Config.ReadWrite, filepath.Join("..", filepath.Base(data)))
			after, err := ws.ChangeSandbox(ctx, before.Generation, policy)
			require.NoError(t, err)
			require.NoError(t, ws.MCPWaitForInit(ctx))
			require.True(t, after.Status.AllowsWriteDirectory(data))
			require.NoError(t, ws.MarkProjectInitialized())
			var path string
			require.NoError(t, ws.App().Worker.Request(ctx, "tool.spill", map[string]any{
				"generation": after.Generation, "session_id": "s1", "content": "output",
			}, &path))
			require.FileExists(t, path)
		})
	}
}

func TestExecutionWithoutWorkerBackend(t *testing.T) {
	if sandbox.CurrentStatus(true).Backend != sandbox.BackendNone {
		t.Skip("requires a platform without worker support")
	}
	for _, tc := range []struct {
		name     string
		settings string
		flags    []string
		wantErr  bool
	}{
		{"default on", `{}`, nil, true},
		{"configured off", `{"sandbox":false}`, nil, false},
		{"explicitly off", `{"sandbox":true}`, []string{"--sandbox=false"}, false},
		{"configured on", `{"sandbox":true}`, nil, true},
		{"explicitly on", `{}`, []string{"--sandbox"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateSessionEnv(t)
			cmd := newSetupWorkspaceTestCmd(t, "")
			cmd.Use = rootCommandName
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.ParseFlags(tc.flags))
			require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(tc.settings), 0o600))
			ws, cleanup, err := setupLocalWorkspace(cmd)
			if cleanup != nil {
				defer cleanup()
			}
			if tc.wantErr {
				require.ErrorIs(t, err, sandbox.ErrNotSupported)
				require.NoDirExists(t, ".angela")
				return
			}
			require.NoError(t, err)
			require.Nil(t, ws.App().Worker)
			require.FileExists(t, filepath.Join(".angela", "angela.db"))
		})
	}
}

func TestExecutionContainerSocketWithoutCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows sandbox rejects socket grants")
	}
	isolateSessionEnv(t)
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "unix", "engine.sock")
	require.NoError(t, err)
	defer listener.Close()
	socket, err := filepath.Abs("engine.sock")
	require.NoError(t, err)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("CONTAINER_HOST", "")
	require.NoError(t, os.WriteFile("angela.json", []byte(`{"mcp":{"fixture":{"type":"container","image":"fixture"}}}`), 0o600))
	// NOTE: Preflight must not read even a malformed project layer.
	require.NoError(t, os.WriteFile(".angela.json", []byte(`{`), 0o600))
	for _, host := range []string{"DOCKER_HOST", "CONTAINER_HOST"} {
		t.Run(host, func(t *testing.T) {
			t.Setenv(host, "unix://"+socket)
			for _, allow := range []bool{false, true} {
				cmd := newSetupWorkspaceTestCmd(t, "")
				cmd.Use = "run"
				require.NoError(t, cmd.Flags().Set("sandbox", "true"))
				if allow {
					require.NoError(t, cmd.Flags().Set("sandbox-allow-docker-socket", "true"))
				}
				opts := localWorkspaceOptionsFromFlags(cmd, filepath.Dir(socket))
				// NOTE: Entering the sandbox would confine the test process.
				resolve := opts.Sandbox
				var cfg sandbox.Config
				opts.Sandbox = func(cwd, data string, enabled bool, permissions *config.Permissions, grants sandbox.ContainerGrants) (sandbox.Config, bool, error) {
					var err error
					cfg, _, err = resolve(cwd, data, enabled, permissions, grants)
					return sandbox.Config{}, false, err
				}
				_, err := opts.startExecution(t.Context())
				require.NoError(t, err)
				if allow {
					require.Equal(t, []string{socket}, cfg.UnixSockets)
				} else {
					require.Empty(t, cfg.UnixSockets)
				}
			}
		})
	}
}
