package sandbox

import (
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/NaturalSelect/angela/internal/sandbox/internal/psec"
)

func longTestPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return resolved
}

func TestPSECPaths(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	for _, path := range []string{"", `C:relative`, `\current`, `\\server\share`, `\\?\C:\file`, `\\.\pipe\it`, `C:\`, `C:\file:stream`, `NUL.txt`, `aux`, `some.\file`, "trailing ", "line\nbreak", `wild*`} {
		_, err := PSECPath(cwd, path)
		require.Error(t, err, "path %q", path)
	}
	want := filepath.Join(longTestPath(t, cwd), "数据", "cache")
	path, err := PSECPath(cwd, `数据/cache`)
	require.NoError(t, err)
	require.Equal(t, want, path)
	require.NoDirExists(t, want)
	created, err := EnsurePSECDirectory(cwd, `数据/cache`)
	require.NoError(t, err)
	require.Equal(t, want, created)
	require.DirExists(t, created)
	_, err = EnsurePSECDirectory(cwd, created)
	require.NoError(t, err)
}

func TestPSECShortWorkspace(t *testing.T) {
	if _, local := localPSECTest(t); !local {
		return
	}
	cwd := filepath.Join(longTestPath(t, t.TempDir()), "long workspace name")
	private := filepath.Join(cwd, "private")
	require.NoError(t, os.MkdirAll(private, 0o700))
	name, err := windows.UTF16PtrFromString(cwd)
	require.NoError(t, err)
	size, err := windows.GetShortPathName(name, nil, 0)
	require.NoError(t, err)
	buf := make([]uint16, size)
	n, err := windows.GetShortPathName(name, &buf[0], size)
	require.NoError(t, err)
	require.Less(t, n, size)
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(short, cwd) {
		t.Skip("volume has no short names for the test directory")
	}

	cfg := Config{ReadWrite: []string{short, cwd}, Deny: []string{"private", private}, AllowNetwork: true}
	policy, err := PreparePolicy(short, "", Policy{Enabled: true, Config: cfg})
	require.NoError(t, err)
	require.Equal(t, []string{private}, policy.Config.Deny)
	require.True(t, policy.Config.Denies(filepath.Join(short, "private", "new")))
	_, err = PreparePolicy(short, "", policy, filepath.Join(short, "private", "state"))
	require.ErrorContains(t, err, "required path")

	support := psec.Support{Features: psec.FeatureFilesystemDeny}
	prepared, err := preparePSECPolicy(short, policy.Config, nil, support)
	require.NoError(t, err)
	require.Equal(t, cwd, prepared.workingDir)
	require.Equal(t, []string{cwd}, prepared.grants.ReadWrite)
	require.Equal(t, []string{private}, prepared.grants.Deny)
	status := Status{Backend: BackendPSEC, WriteDirs: prepared.grants.ReadWrite, Deny: prepared.grants.Deny}
	require.True(t, status.AllowsWriteDirectory(filepath.Join(short, "state")))
	require.False(t, status.AllowsWriteDirectory(filepath.Join(short, "private", "state")))
	require.False(t, status.AllowsWriteDirectory(filepath.Dir(short)))

	cfg.ReadWrite = []string{filepath.Dir(short)}
	_, err = preparePSECPolicy(short, cfg, nil, support)
	require.ErrorContains(t, err, "read-write directory grant")
}

func TestPSECNormalizeGrants(t *testing.T) {
	cwd := t.TempDir()
	tool := t.TempDir()
	outside := t.TempDir()
	file := filepath.Join(outside, "attachment.txt")
	exe := filepath.Join(tool, "angela.exe")
	nested := filepath.Join(cwd, "nested")
	require.NoError(t, os.Mkdir(nested, 0o700))
	attachment := filepath.Join(nested, "input.wav")
	for _, name := range []string{file, exe, attachment} {
		require.NoError(t, os.WriteFile(name, nil, 0o600))
	}
	t.Setenv("PATH", strings.Join([]string{nested, tool, strings.ToUpper(tool), os.TempDir(), os.Getenv("USERPROFILE"), `C:\`, os.Getenv("SystemRoot"), "."}, ";"))
	t.Setenv("LOCALAPPDATA", t.TempDir())
	cfg := Config{ReadWrite: []string{cwd, "."}, ReadOnly: []string{strings.ToUpper(cwd), nested}, ReadOnlyFiles: []string{file, attachment}, AllowNetwork: true}
	grants, err := normalizePSECGrants(cwd, cfg, exe, psecToolDirectories(os.TempDir()))
	require.NoError(t, err)
	require.Equal(t, []string{longTestPath(t, cwd)}, grants.ReadWrite)
	require.Equal(t, []string{longTestPath(t, tool)}, grants.ReadOnly)
	require.Equal(t, []string{longTestPath(t, file), longTestPath(t, exe)}, grants.ReadOnlyFiles)
	require.Empty(t, grants.ReadWriteFiles)
	require.Empty(t, grants.UnixSockets)
	for _, invalid := range []Config{
		{ReadOnly: []string{file}},
		{ReadWriteFiles: []string{cwd}},
		{ReadOnlyFiles: []string{"missing"}},
		{ReadWrite: []string{"missing"}},
	} {
		_, err := normalizePSECGrants(cwd, invalid, exe, nil)
		require.Error(t, err)
	}
	for _, invalid := range []Config{{}, {AllowNetwork: true, UnixSockets: []string{"docker"}}} {
		_, err := preparePSECPolicy(cwd, invalid, nil, psec.Support{})
		require.ErrorIs(t, err, ErrNotSupported)
	}
}

func TestPSECNormalizeDeny(t *testing.T) {
	cwd := t.TempDir()
	exe := filepath.Join(t.TempDir(), "angela.exe")
	private := filepath.Join(cwd, "private")
	sibling := private + "-tools"
	local := t.TempDir()
	programs := filepath.Join(local, "Programs")
	tool := filepath.Join(programs, "blocked", "bin")
	for _, dir := range []string{private, sibling, tool} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	file := filepath.Join(cwd, "denied.txt")
	secret := filepath.Join(private, "secret")
	for _, name := range []string{exe, file, secret} {
		require.NoError(t, os.WriteFile(name, nil, 0o600))
	}
	t.Setenv("PATH", tool+";"+sibling)
	t.Setenv("LOCALAPPDATA", local)
	cfg := Config{
		ReadWrite: []string{private}, ReadWriteFiles: []string{secret},
		ReadOnly: []string{tool}, ReadOnlyFiles: []string{file},
		Deny: []string{"PRIVATE", private, file, programs}, AllowNetwork: true,
	}
	grants, err := normalizePSECGrants(cwd, cfg, exe, psecToolDirectories(os.TempDir()))
	require.NoError(t, err)
	require.Equal(t, []string{longTestPath(t, private), longTestPath(t, file), longTestPath(t, programs)}, grants.Deny)
	require.Empty(t, grants.ReadWrite)
	require.Empty(t, grants.ReadWriteFiles)
	require.Equal(t, []string{longTestPath(t, sibling)}, grants.ReadOnly)
	require.Equal(t, []string{longTestPath(t, exe)}, grants.ReadOnlyFiles)
	for _, denied := range []string{exe, filepath.Dir(exe), cwd, filepath.Dir(cwd), "missing", ""} {
		_, err := normalizePSECGrants(cwd, Config{Deny: []string{denied}}, exe, nil)
		require.Error(t, err, "deny %q", denied)
	}
}

func TestPSECRejectsHardlinks(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	file := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(cwd, "sub"), 0o700))
	alias := filepath.Join(cwd, "sub", "alias")
	require.NoError(t, os.Link(file, alias))
	for _, cfg := range []Config{{ReadWrite: []string{cwd}}, {ReadWriteFiles: []string{alias}}} {
		_, err := normalizePSECGrants(cwd, cfg, file, nil)
		require.ErrorContains(t, err, "hard links")
	}
}

func TestPSECRejectsReparseTarget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cwd, outside := filepath.Join(root, "cwd"), filepath.Join(root, "outside")
	require.NoError(t, os.Mkdir(cwd, 0o700))
	require.NoError(t, os.Mkdir(outside, 0o700))
	link := filepath.Join(cwd, "link")
	// NOTE: Directory junctions work without Developer Mode or elevation.
	system, err := windows.GetSystemDirectory()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), filepath.Join(system, "cmd.exe"), "/d", "/c", "mklink", "/J", "cwd\\link", "outside")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	_, err = PSECPath(cwd, link)
	require.Error(t, err)
	_, err = EnsurePSECDirectory(cwd, `link\cache`)
	require.Error(t, err)
	require.NoDirExists(t, filepath.Join(outside, "cache"))
	status := Status{Backend: BackendPSEC, WriteDirs: []string{longTestPath(t, outside)}}
	require.False(t, status.AllowsWriteDirectory(filepath.Join(link, "cache")))
	file := filepath.Join(outside, "target")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for _, path := range []string{link, filepath.Join(link, "target")} {
		cfg := Config{Deny: []string{path}}
		_, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: cfg})
		require.ErrorContains(t, err, "reparse point")
		_, err = normalizePSECGrants(cwd, cfg, file, nil)
		require.ErrorContains(t, err, "invalid PSEC deny")
	}
	_, err = normalizePSECGrants(cwd, Config{ReadWrite: []string{cwd}}, link, nil)
	require.ErrorContains(t, err, "reparse")
}

func TestPSECPolicyExactWrite(t *testing.T) {
	if flag.Arg(0) == "psec-policy-write" || flag.Arg(0) == "psec-policy-descendant" {
		_, received, err := AcceptPSECStartup()
		require.NoError(t, err)
		require.Equal(t, flag.Arg(0) == "psec-policy-write", received)
		f, err := os.OpenFile(filepath.Join(flag.Arg(1), "write.txt"), os.O_WRONLY, 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		_, err = os.OpenFile(filepath.Join(flag.Arg(1), "sibling.txt"), os.O_WRONLY, 0)
		require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
		// The workspace grant still permits ordinary reads and writes, but
		// neither an exact file nor a descendant of a denied root is usable.
		require.NoError(t, os.WriteFile("visible", []byte("ok"), 0o600))
		data, err := os.ReadFile("visible")
		require.NoError(t, err)
		require.Equal(t, "ok", string(data))
		_, err = os.ReadDir("private")
		require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
		for _, path := range []string{"denied.txt", filepath.Join("private", "nested", "secret")} {
			_, err := os.ReadFile(path)
			require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED, "read %s", path)
			err = os.WriteFile(path, nil, 0o600)
			require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED, "write %s", path)
		}
		err = os.WriteFile(filepath.Join("private", "new"), nil, 0o600)
		require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
		if !received {
			return
		}
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPSECPolicyExactWrite$", "--", "psec-policy-descendant", flag.Arg(1))
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		require.NoError(t, child.Run())
		conn, err := net.DialTimeout("tcp", flag.Arg(2), 5*time.Second)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		return
	}
	cfg := Config{Deny: []string{"private", "denied.txt"}, AllowNetwork: true}
	api := requirePSECHost(t, true)
	exe, local := localPSECTest(t)
	if !local {
		return
	}
	root := t.TempDir()
	path := filepath.Join(root, "write.txt")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sibling.txt"), nil, 0o600))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	cwd := t.TempDir()
	nested := filepath.Join(cwd, "private", "nested")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	secret := filepath.Join(nested, "secret")
	for _, file := range []string{secret, filepath.Join(cwd, "denied.txt")} {
		require.NoError(t, os.WriteFile(file, []byte("host"), 0o600))
	}
	cfg.ReadWrite = []string{cwd, nested}
	cfg.ReadWriteFiles = []string{path, secret}
	cfg.ReadOnly = []string{root}
	policy, err := preparePSECPolicy(cwd, cfg, psecToolDirectories(os.TempDir()), api.support)
	require.NoError(t, err)
	logPSECPolicy(t, policy.wire)
	launch := psecLaunch{
		environ:  os.Environ(),
		hostTemp: os.TempDir(),
		args:     []string{exe, "-test.run=^TestPSECPolicyExactWrite$", "-test.v", "--", "psec-policy-write", root, listener.Addr().String()},
		startup:  PSECStartup{OriginalDir: root, WorkingDir: policy.workingDir},
		streams:  [3]*os.File{os.Stdin, os.Stdout, os.Stderr},
		grants:   policy.grants,
	}
	code, err := launch.run(t.Context(), api, policy.wire)
	require.NoError(t, err)
	require.Zero(t, code)
}
