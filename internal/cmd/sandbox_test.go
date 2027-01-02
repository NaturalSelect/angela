package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// newSandboxTestCmd builds a standalone command carrying only the
// flags sandboxConfigFromFlags reads.
func newSandboxTestCmd(t *testing.T) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{}
	addSandboxFlags(cmd)
	return cmd
}

func TestApplySandboxFlagsPreservesBaseProfile(t *testing.T) {
	t.Parallel()
	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.ParseFlags([]string{"--sandbox", "--sandbox-rw=extra,extra", "--sandbox-ro=shared", "--sandbox-no-network"}))
	cwd := t.TempDir()
	base := sandbox.Config{ReadWrite: []string{cwd}, AllowNetwork: true}
	permissions := &config.Permissions{Rules: []permission.Rule{
		{Action: permission.RuleAllow, Tool: "write", Pattern: "output/**"},
		{Action: permission.RuleAllow, Tool: "Read", Pattern: "input/file"},
	}}
	got := applySandboxFlags(base, cmd, cwd, permissions)
	require.Equal(t, []string{cwd, "extra", filepath.Join(cwd, "output")}, got.ReadWrite)
	require.Equal(t, []string{"shared"}, got.ReadOnly)
	require.Equal(t, []string{filepath.Join(cwd, "input/file")}, got.ReadOnlyFiles)
	require.False(t, got.AllowNetwork)
}

func TestSandboxDefaultExclusions(t *testing.T) {
	cwd := t.TempDir()
	cmd := newSetupWorkspaceTestCmd(t, "")
	cmd.Use = rootCommandName
	ssh := filepath.Join(home.Dir(), ".ssh")
	gpg := filepath.Join(home.Dir(), ".gnupg")
	for _, path := range []string{ssh, gpg, filepath.Join(cwd, "private")} {
		require.NoError(t, os.Mkdir(path, 0o700))
	}
	const settings = `{"permissions":{"rules":[
		{"action":"deny","mode":"path","pattern":"private/**"},
		{"action":"deny","mode":"path","pattern":"~/.ssh/**"}
	]}}`
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(settings), 0o600))
	startup, err := config.ReadSandboxStartup()
	require.NoError(t, err)
	defaults := workspaceDefaults(cwd, "", startup)
	require.Equal(t, []string{ssh, gpg, "private"}, defaults.Deny)

	require.NoError(t, cmd.ParseFlags([]string{"--sandbox-deny=missing"}))
	opts := localWorkspaceOptionsFromFlags(cmd, cwd)
	cfg, enabled, err := opts.Sandbox(cwd, "", startup, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.ElementsMatch(t, []string{ssh, gpg, "private", "missing"}, cfg.Deny)
	_, err = sandbox.PreparePolicy(cwd, home.Dir(), sandbox.Policy{Enabled: enabled, Config: cfg})
	require.ErrorContains(t, err, "missing")
}

func TestSandboxDenyFlags(t *testing.T) {
	t.Cleanup(home.SetDirForTest(t.TempDir()))
	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.ParseFlags([]string{"--sandbox-deny=literal,comma", "--sandbox-deny", "~/private", "--sandbox-deny="}))
	cfg, enabled, err := sandboxConfigFromFlags(cmd, t.TempDir(), "", config.SandboxStartup{Enabled: true}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.Equal(t, []string{"literal,comma", "~/private", ""}, cfg.Deny)

	base := sandbox.Config{Deny: []string{"base"}}
	got := applySandboxFlags(base, cmd, "", nil)
	require.Equal(t, []string{"base", "literal,comma", "~/private", ""}, got.Deny)

	require.NoError(t, cmd.ParseFlags([]string{"--sandbox=false"}))
	_, _, err = sandboxConfigFromFlags(cmd, "", "", config.SandboxStartup{Enabled: true}, sandbox.ContainerGrants{})
	require.ErrorContains(t, err, "--sandbox-deny requires --sandbox")

	empty := newSandboxTestCmd(t)
	require.NoError(t, empty.ParseFlags([]string{"--sandbox", "--sandbox-deny="}))
	require.Equal(t, []string{""}, applySandboxFlags(sandbox.Config{}, empty, "", nil).Deny)
}

func TestSandboxConfigFromFlags_Disabled(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.False(t, enabled)
	require.Zero(t, cfg)
}

func TestSandboxConfigFromFlags_ConfiguredDefault(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.ParseFlags([]string{"--sandbox-rw", "/extra"}))
	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{Enabled: true}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.Contains(t, cfg.ReadWrite, "/extra")

	require.NoError(t, cmd.ParseFlags([]string{"--sandbox=false"}))
	_, _, err = sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{Enabled: true}, sandbox.ContainerGrants{})
	require.ErrorContains(t, err, "--sandbox-rw requires --sandbox")
}

func TestSandboxConfigFromFlags_UnsupportedCommand(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{}
	_, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{Enabled: true}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.False(t, enabled)
}

func TestSandboxConfigFromFlags_DefaultsOnly(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.Contains(t, cfg.ReadWrite, "/work")
	require.Contains(t, cfg.ReadWrite, "/data")
	require.Equal(t, []string{"/"}, cfg.ReadOnly)
	require.True(t, cfg.AllowNetwork)
}

// TestSandboxConfigFromFlags_AppendsExtraPaths covers the additive
// semantics: --sandbox-rw/--sandbox-ro add to the default set rather
// than replacing it, so Angela's own data directory always stays
// writable.
func TestSandboxConfigFromFlags_AppendsExtraPaths(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))
	require.NoError(t, cmd.Flags().Set("sandbox-rw", "/extra-rw"))
	require.NoError(t, cmd.Flags().Set("sandbox-ro", "/extra-ro"))

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.Contains(t, cfg.ReadWrite, "/work")
	require.Contains(t, cfg.ReadWrite, "/data")
	require.Contains(t, cfg.ReadWrite, "/extra-rw")
	require.Contains(t, cfg.ReadOnly, "/")
	require.Contains(t, cfg.ReadOnly, "/extra-ro")
}

func TestSandboxConfigFromFlags_NoNetwork(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))
	require.NoError(t, cmd.Flags().Set("sandbox-no-network", "true"))

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.False(t, cfg.AllowNetwork)
}

// TestSandboxConfigFromFlags_NoDockerSandboxDoesNotRequireSandbox
// covers a case --no-docker-sandbox is deliberately exempt from:
// unlike the --sandbox-* refinement flags, it also governs the
// standalone App.Sandbox behind IsInSandbox() (e.g. the /sandbox TUI
// command's visibility), which applies whether or not --sandbox was
// passed at startup. So, unlike sandboxFlagNames entries, it must
// stay usable on its own instead of being rejected.
func TestSandboxConfigFromFlags_NoDockerSandboxDoesNotRequireSandbox(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("no-docker-sandbox", "true"))

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.False(t, enabled)
	require.Zero(t, cfg)
}

// TestSandboxConfigFromFlags_RequiresSandboxFlag covers every
// refinement flag: setting it without --sandbox is rejected rather
// than silently ignored.
func TestSandboxConfigFromFlags_RequiresSandboxFlag(t *testing.T) {
	t.Parallel()

	for _, name := range sandboxFlagNames {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cmd := newSandboxTestCmd(t)
			value := "true"
			if name != "sandbox-no-network" {
				value = "/extra"
			}
			require.NoError(t, cmd.Flags().Set(name, value))

			cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
			require.Error(t, err)
			require.Contains(t, err.Error(), "--sandbox")
			require.False(t, enabled)
			require.Zero(t, cfg)
		})
	}
}

// TestSandboxConfigFromFlags_PermissionRulesAddPaths covers the
// permission-rule overlay: an unconditional allow rule for a
// filesystem category widens the sandbox to match it, so a path the
// permission policy already approves without a prompt doesn't also
// need an OS-level grant added by hand. A rule for a non-filesystem
// category (execute) contributes nothing, since its pattern isn't a
// path.
func TestSandboxConfigFromFlags_PermissionRulesAddPaths(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))

	permissions := &config.Permissions{
		Rules: []permission.Rule{
			{Action: permission.RuleAllow, Tool: "edit", Pattern: "external/**"},
			{Action: permission.RuleAllow, Tool: "read", Pattern: "/etc/angela/**"},
			{Action: permission.RuleAllow, Tool: "execute", Pattern: "ls *"},
		},
	}

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{Permissions: permissions}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.Contains(t, cfg.ReadWrite, filepath.Join("/work", "external"))
	require.Contains(t, cfg.ReadOnly, filepath.Clean("/etc/angela"))
}

// TestSandboxConfigFromFlags_LiteralFilePermissionRuleGrantsExactFile
// is the regression test for the vulnerability where a permission
// rule approving edits to a single literal file ended up widening the
// OS-level sandbox to cover its whole parent directory instead: the
// rule must land in ReadWriteFiles/ReadOnlyFiles, naming the exact
// file, and must not also appear in ReadWrite/ReadOnly.
func TestSandboxConfigFromFlags_LiteralFilePermissionRuleGrantsExactFile(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))

	permissions := &config.Permissions{
		Rules: []permission.Rule{
			{Action: permission.RuleAllow, Tool: "edit", Pattern: "secrets/key.txt"},
		},
	}

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{Permissions: permissions}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.True(t, enabled)
	require.Contains(t, cfg.ReadWriteFiles, filepath.Join("/work", "secrets", "key.txt"))
	require.NotContains(t, cfg.ReadWrite, filepath.Join("/work", "secrets"),
		"a literal file rule must not widen its whole parent directory")
}

// TestSandboxConfigFromFlags_ContainerGrantsAreAdded covers the detected
// container tooling access: its sockets land in the config, and the zero
// value leaves the defaults untouched.
func TestSandboxConfigFromFlags_ContainerGrantsAreAdded(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))
	require.NoError(t, cmd.Flags().Set("sandbox-rw", "/extra-rw"))

	grants := sandbox.ContainerGrants{UnixSockets: []string{"/var/run/docker.sock"}}
	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, grants)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Contains(t, cfg.ReadWrite, "/extra-rw")
	require.Equal(t, []string{"/var/run/docker.sock"}, cfg.UnixSockets)

	plain := newSandboxTestCmd(t)
	require.NoError(t, plain.Flags().Set("sandbox", "true"))
	cfg, _, err = sandboxConfigFromFlags(plain, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.Empty(t, cfg.UnixSockets)
}

// TestSandboxConfigFromFlags_AllowDockerSocketDoesNotRequireSandbox covers
// a flag that, like --no-docker-sandbox, also governs the /sandbox TUI
// command and so must stay usable without --sandbox.
func TestSandboxConfigFromFlags_AllowDockerSocketDoesNotRequireSandbox(t *testing.T) {
	t.Parallel()

	require.NotContains(t, sandboxFlagNames, "sandbox-allow-docker-socket")

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox-allow-docker-socket", "true"))

	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, sandbox.ContainerGrants{})
	require.NoError(t, err)
	require.False(t, enabled)
	require.Zero(t, cfg)
}

// TestSandboxConfigFromFlags_OptionalSocketsAreNotGranted covers the
// default: a detected daemon socket that was not opted into stays out of
// the sandbox config.
func TestSandboxConfigFromFlags_OptionalSocketsAreNotGranted(t *testing.T) {
	t.Parallel()

	cmd := newSandboxTestCmd(t)
	require.NoError(t, cmd.Flags().Set("sandbox", "true"))

	grants := sandbox.ContainerGrants{OptionalSockets: []string{"/var/run/docker.sock"}}
	cfg, enabled, err := sandboxConfigFromFlags(cmd, "/work", "/data", config.SandboxStartup{}, grants)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Empty(t, cfg.UnixSockets)
}
