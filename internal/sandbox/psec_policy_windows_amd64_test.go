package sandbox

import (
	"errors"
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
)

func TestPSECPaths(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	for _, path := range []string{"", `C:relative`, `\current`, `\\server\share`, `\\?\C:\file`, `\\.\pipe\it`, `C:\`, `C:\file:stream`, `NUL.txt`, `aux`, `some.\file`, "trailing ", "line\nbreak", `wild*`} {
		_, err := PSECPath(cwd, path)
		require.Error(t, err, "path %q", path)
	}
	want := filepath.Join(cwd, "数据", "cache")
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
	grants, err := normalizePSECGrants(cwd, cfg, exe)
	require.NoError(t, err)
	require.Equal(t, []string{cwd}, grants.ReadWrite)
	require.Equal(t, []string{tool}, grants.ReadOnly)
	require.Equal(t, []string{file, exe}, grants.ReadOnlyFiles)
	require.Empty(t, grants.ReadWriteFiles)
	require.Empty(t, grants.UnixSockets)
	for _, invalid := range []Config{
		{ReadOnly: []string{file}},
		{ReadWriteFiles: []string{cwd}},
		{ReadOnlyFiles: []string{"missing"}},
		{ReadWrite: []string{"missing"}},
	} {
		_, err := normalizePSECGrants(cwd, invalid, exe)
		require.Error(t, err)
	}
	for _, invalid := range []Config{{}, {AllowNetwork: true, UnixSockets: []string{"docker"}}} {
		_, _, err := preparePSECPolicy(cwd, invalid)
		require.ErrorIs(t, err, ErrNotSupported)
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
		_, err := normalizePSECGrants(cwd, cfg, file)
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
	_, err = normalizePSECGrants(cwd, Config{ReadWrite: []string{cwd}}, link)
	require.ErrorContains(t, err, "reparse")
}

func TestPSECPolicyExactWrite(t *testing.T) {
	if flag.Arg(0) == "psec-policy-write" {
		_, received, err := AcceptPSECStartup()
		require.NoError(t, err)
		require.True(t, received)
		f, err := os.OpenFile(filepath.Join(flag.Arg(1), "write.txt"), os.O_WRONLY, 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		_, err = os.OpenFile(filepath.Join(flag.Arg(1), "sibling.txt"), os.O_WRONLY, 0)
		require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
		conn, err := net.DialTimeout("tcp", flag.Arg(2), 5*time.Second)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		return
	}
	api, err := loadPSEC()
	if errors.Is(err, ErrNotSupported) && os.Getenv("ANGELA_TEST_PSEC") != "1" {
		t.Skip(err)
	}
	require.NoError(t, err)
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
	grants, wire, err := preparePSECPolicy(cwd, Config{
		ReadWrite: []string{cwd}, ReadWriteFiles: []string{path},
		ReadOnly: []string{root}, AllowNetwork: true,
	})
	require.NoError(t, err)
	launch := psecLaunch{
		args:    []string{exe, "-test.run=^TestPSECPolicyExactWrite$", "-test.v", "--", "psec-policy-write", root, listener.Addr().String()},
		startup: PSECStartup{OriginalDir: root, WorkingDir: cwd},
		streams: [3]*os.File{os.Stdin, os.Stdout, os.Stderr},
		grants:  grants,
	}
	code, err := launch.run(t.Context(), api, wire)
	require.NoError(t, err)
	require.Zero(t, code)
}
