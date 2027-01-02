package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreparePolicyWithoutExclusions(t *testing.T) {
	t.Parallel()
	for _, policy := range []Policy{
		{Config: Config{Deny: []string{"", "missing"}}},
		{Enabled: true, Config: Config{ReadOnly: []string{"missing"}, UnixSockets: []string{"engine.sock"}}},
	} {
		got, err := PreparePolicy("", "", policy)
		require.NoError(t, err)
		require.Equal(t, policy, got)
	}
}

func TestPreparePolicyWorkspaceDirectoryGrants(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cwd, state := filepath.Join(root, "src"), filepath.Join(root, ".angela")
	mkdirs(t, cwd, state)
	policy := Policy{Enabled: true, Config: Config{
		ReadWrite: []string{"../.angela", state},
		ReadOnly:  []string{"./docs"},
	}}
	got, err := PreparePolicy(cwd, "", policy)
	require.NoError(t, err)
	require.Equal(t, []string{state}, got.Config.ReadWrite)
	require.Equal(t, []string{filepath.Join(cwd, "docs")}, got.Config.ReadOnly)
	require.Equal(t, []string{"../.angela", state}, policy.Config.ReadWrite)
	require.True(t, got.Config.AllowsWriteDirectory(filepath.Join(state, "locks")))
	require.False(t, got.Config.AllowsWriteDirectory(state+"-other"))
}

func TestProtectedFilesRequireReadOnlyGrants(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cwd, global := filepath.Join(root, "project"), filepath.Join(root, "global")
	mkdirs(t, cwd, global)
	shared := filepath.Join(global, "angela.json")
	private := filepath.Join(global, ".angela.json")
	require.NoError(t, os.WriteFile(shared, []byte(`{}`), 0o600))
	prepare := func(cfg Config) error {
		cfg.ProtectedFiles = []string{shared, private}
		_, err := PreparePolicy(cwd, root, Policy{Enabled: true, Config: cfg})
		return err
	}
	require.NoError(t, prepare(Config{ReadWrite: []string{cwd}, ReadOnly: []string{global}}))
	for _, cfg := range []Config{
		{},
		{ReadWrite: []string{root}},
		{ReadWrite: []string{"../global"}},
		{ReadWriteFiles: []string{shared}},
		{ReadWriteFiles: []string{private}},
	} {
		require.ErrorContains(t, prepare(cfg), "trusted configuration")
	}
	require.NoFileExists(t, private)
}

func TestPreparePolicyDenyPrecedence(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cwd, home := filepath.Join(root, "work"), filepath.Join(root, "home")
	private := filepath.Join(cwd, "private")
	nested := filepath.Join(private, "nested")
	sibling := private + "-other"
	key := filepath.Join(home, "key, file")
	file := filepath.Join(nested, "file")
	mkdirs(t, home, nested, sibling)
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.NoError(t, os.WriteFile(key, nil, 0o600))

	policy := Policy{Enabled: true, Config: Config{
		Deny:           []string{file, "./private", "~/key, file", private, nested},
		ReadOnly:       []string{root, "private", nested},
		ReadWrite:      []string{private, "private/nested", cwd, sibling},
		ReadOnlyFiles:  []string{file, key, "private/new", "sibling"},
		ReadWriteFiles: []string{key, "private/nested/file"},
		AllowNetwork:   true,
	}}
	got, err := PreparePolicy(cwd, home, policy, home, sibling)
	require.NoError(t, err)
	require.True(t, got.Enabled)
	require.True(t, got.Config.AllowNetwork)
	require.Equal(t, []string{private, key}, got.Config.Deny)
	require.Equal(t, []string{root}, got.Config.ReadOnly)
	require.Equal(t, []string{cwd, sibling}, got.Config.ReadWrite)
	require.Equal(t, []string{"sibling"}, got.Config.ReadOnlyFiles)
	require.Empty(t, got.Config.ReadWriteFiles)
	require.True(t, got.Config.Denies(key))
	require.True(t, got.Config.Denies(file))
	require.True(t, got.Config.Denies(filepath.Join(private, "new")))
	require.False(t, got.Config.Denies(cwd))
	require.False(t, got.Config.Denies(sibling))
	require.Equal(t, []string{private, "private/nested", cwd, sibling}, policy.Config.ReadWrite)
	require.Equal(t, []string{file, "./private", "~/key, file", private, nested}, policy.Config.Deny)

	again, err := PreparePolicy(cwd, "", got)
	require.NoError(t, err)
	require.Equal(t, got, again)
}

func TestPreparePolicyLiteralBaseDirectories(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(root, "$user")
	cwd := filepath.Join(home, "release[1]")
	private := filepath.Join(cwd, "private")
	key := filepath.Join(home, "key")
	pattern := filepath.Join(cwd, "file[1]")
	mkdirs(t, private, key, pattern)
	policy := Policy{Enabled: true, Config: Config{Deny: []string{"private", "~/key"}}}
	prepared, err := PreparePolicy(cwd, home, policy)
	require.NoError(t, err)
	require.Equal(t, []string{private, key}, prepared.Config.Deny)
	again, err := PreparePolicy(cwd, home, prepared)
	require.NoError(t, err)
	require.Equal(t, prepared, again)
	for _, raw := range []string{"file[1]", pattern} {
		policy.Config.Deny = []string{raw}
		_, err := PreparePolicy(cwd, home, policy)
		require.ErrorContains(t, err, "literal path")
	}
}

func TestPreparePolicyInvalidDeny(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "file"), nil, 0o600))
	for _, path := range []string{
		"", "  ", "file\x00", "file\n", "missing", "file/", "file/.", "~other/file", "~/file",
		"$HOME/file", "$(echo file)", "${HOME}", "`echo file`", "%USERPROFILE%/key",
		"*", "?", "[a-z]", "{a,b}", "../file", "link/../file", "//server/path",
	} {
		policy := Policy{Enabled: true, Config: Config{Deny: []string{"file", path}}}
		_, err := PreparePolicy(cwd, "", policy)
		require.ErrorContains(t, err, "sandbox deny", path)
	}
	_, err := PreparePolicy("relative", "", Policy{Enabled: true, Config: Config{Deny: []string{"file"}}})
	require.ErrorContains(t, err, "workspace")
}

func TestPreparePolicySocketTarget(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	listenUnix(t, filepath.Join(cwd, "s"))
	_, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: Config{Deny: []string{"s"}}})
	require.Error(t, err)
}

func TestPreparePolicySymlink(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	private := filepath.Join(cwd, "private")
	mkdirs(t, private)
	require.NoError(t, os.WriteFile(filepath.Join(private, "file"), nil, 0o600))
	link := filepath.Join(cwd, "alias")
	if err := os.Symlink(private, link); err != nil {
		t.Skip(err)
	}
	if filepath.Separator == '/' {
		_, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: Config{ReadWrite: []string{"alias/.."}}})
		require.ErrorContains(t, err, "symlink")
	}
	for _, name := range []string{"alias", "alias/file"} {
		_, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: Config{Deny: []string{name}}})
		require.ErrorContains(t, err, "symbolic link")
	}
	policy := Policy{Enabled: true, Config: Config{Deny: []string{private}, ReadWrite: []string{cwd, link}}}
	got, err := PreparePolicy(cwd, "", policy)
	require.NoError(t, err)
	require.Equal(t, []string{cwd}, got.Config.ReadWrite)
	require.True(t, got.Config.Denies(filepath.Join(link, "missing", "new")))
	_, err = PreparePolicy(cwd, "", policy, filepath.Join(link, "missing", "state"))
	require.ErrorContains(t, err, "required path")
}

func TestPreparePolicyConflicts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cwd := filepath.Join(root, "work")
	data := filepath.Join(cwd, "state")
	mkdirs(t, data)
	for _, name := range []string{".", root} {
		_, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: Config{Deny: []string{name}}})
		require.ErrorContains(t, err, "working directory")
	}
	policy := Policy{Enabled: true, Config: Config{Deny: []string{data}}}
	for _, required := range []string{data, "state/db"} {
		_, err := PreparePolicy(cwd, "", policy, required)
		require.ErrorContains(t, err, "required path")
	}
	policy.Config.ReadWrite = []string{data}
	_, err := PreparePolicy(cwd, "", policy)
	require.ErrorContains(t, err, "every grant")
	policy.Config.ReadWrite = []string{cwd}
	policy.Config.UnixSockets = []string{filepath.Join(data, "docker.sock")}
	_, err = PreparePolicy(cwd, "", policy)
	require.ErrorContains(t, err, "socket")
}

func TestPolicyDenyOnly(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	path := filepath.Join(cwd, "private")
	cfg := Config{AllowNetwork: true, Deny: []string{path}}
	require.True(t, Config{}.AllowsWriteDirectory(cwd))
	require.True(t, cfg.AllowsWriteDirectory(cwd))
	require.False(t, cfg.AllowsWriteDirectory(path))
	rs := resolve(cfg).existing()
	require.False(t, rs.empty())
	require.False(t, rs.hasGrants())
	require.Equal(t, cfg.Deny, rs.deny, "existing must not drop a vanished exclusion")
	require.True(t, cfg.Restricts())
	require.False(t, cfg.AllowsUnixSocket(filepath.Join(cwd, "other.sock")))
	require.False(t, cfg.AllowsUnixSocket(filepath.Join(path, "daemon.sock")))
	st := Status{Deny: rs.deny}
	require.True(t, st.AllowsWriteDirectory(cwd))
	require.False(t, st.AllowsWriteDirectory(path))
	require.ErrorIs(t, (DockerSandbox{}).EnterSandbox(cfg), ErrNotSupported)
}

func TestPolicyExcludesImplicitDevices(t *testing.T) {
	t.Parallel()
	rs := resolve(Config{ReadOnly: []string{"/"}, Deny: []string{"/dev"}})
	require.Empty(t, rs.readFiles)
	require.Empty(t, rs.writeFiles)
	require.Equal(t, []string{"/"}, rs.readDirs)
}

func TestStatusDenySnapshot(t *testing.T) {
	if _, unsupported := New(true).(NoneSandbox); unsupported {
		t.Skip("requires a sandbox backend")
	}
	cwd := t.TempDir()
	private := filepath.Join(cwd, "private")
	rs := resolve(Config{ReadWrite: []string{cwd}, Deny: []string{private}})
	setSandboxStateForTest(t, true, false, &rs)
	st := CurrentStatus(true)
	require.True(t, st.FilesystemRestricted)
	require.Equal(t, []string{private}, st.Deny)
	require.False(t, st.AllowsWriteDirectory(private))
	require.False(t, st.AllowsWriteDirectory(filepath.Join(private, "new")))
	require.True(t, st.AllowsWriteDirectory(private+"-other"))
	require.False(t, st.AllowsWriteDirectory(filepath.Dir(cwd)))
	st.Deny[0] = "changed"
	require.Equal(t, []string{private}, CurrentStatus(true).Deny)
}
