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
)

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
		wantErr   string
	}{
		{name: "discover existing parent state"},
		{name: "ignore state above worktree", above: true},
		{name: "project cannot select parent state", override: "../.angela", wantErr: "outside authorized roots"},
		{name: "project cannot select sibling", override: "../other", wantErr: "outside authorized roots"},
		{name: "check discovered state files", link: true, wantErr: "angela.db"},
		{name: "sandbox still needs explicit grant", sandboxed: true, wantErr: "outside authorized roots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sandboxed && sandbox.CurrentStatus(true).LandlockABI == 0 {
				t.Skip("requires Landlock")
			}
			isolateSessionEnv(t)
			parent := t.TempDir()
			repo := filepath.Join(parent, "repo")
			require.NoError(t, exec.Command("git", "init", "-q", repo).Run())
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
			t.Chdir(cwd)
			require.NoError(t, cmd.Flags().Set("sandbox", strconv.FormatBool(tc.sandboxed)))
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
			require.NotContains(t, ws.SandboxState().Defaults.ReadWrite, data)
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
		{"default off", `{}`, nil, false},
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
	listener, err := net.Listen("unix", "engine.sock")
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
