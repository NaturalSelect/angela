package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func initConfigRepo(t *testing.T, dir string) func(string, ...string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git is not installed")
	}
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), git, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_DIR="+filepath.Join(dir, ".git"), "GIT_WORK_TREE="+dir, "GIT_CONFIG_COUNT=0")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return string(out)
	}
	run("", "init", "-q")
	return run
}

func TestOAuthProtectionGitignore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	run := initConfigRepo(t, dir)
	store := &ConfigStore{globalDataPath: filepath.Join(dir, "angela.json")}
	require.NoError(t, store.EnsureOAuthProtection())
	require.NoError(t, store.CheckOAuthProtection())
	ignored := []string{".angela.json", ".oauth.json", "recent_models.json", "projects.json", "locks/provider.lock"}
	for _, base := range []string{"angela.json", ".angela.json", ".oauth.json", "recent_models.json", ".gitignore"} {
		ignored = append(ignored, base+".lock", base+".18446744073709551615.tmp")
	}
	paths := []string{"angela.json", ".gitignore", "locks", "projects.json.lock", "other.tmp"}
	for _, name := range ignored {
		paths = append(paths, name, "nested/"+name)
	}
	out := run(strings.Join(paths, "\n")+"\n", "check-ignore", "--no-index", "--stdin")
	require.ElementsMatch(t, ignored, strings.Fields(out))
}

func TestOAuthProtectionPreservesGitignore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, original, missing string
	}{
		{"empty", "", "/.oauth.json"},
		{"custom only", "# retained\ncustom", "/.oauth.json"},
		{"missing temp rule", "# retained\n/.oauth.json\ncustom", "/.oauth.json.*.tmp"},
		{"minimal rules", "\ufeff# retained\r\n/.oauth.json  \r\n/.oauth.json.*.tmp\r\ncustom", ""},
		{"wildcards", "*.json\n*.tmp\n!projects.json\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, ".gitignore")
			store := &ConfigStore{globalDataPath: filepath.Join(dir, "angela.json")}
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o640))
			stamp := time.Unix(1000000000, 0)
			require.NoError(t, os.Chtimes(path, stamp, stamp))
			before, err := os.Stat(path)
			require.NoError(t, err)
			for range 2 {
				err := store.EnsureOAuthProtection()
				if tc.missing != "" {
					require.ErrorContains(t, err, tc.missing)
				} else {
					require.NoError(t, err)
				}
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.original, string(data))
			require.NoFileExists(t, path+".lock")
			after, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, before.Mode().Perm(), after.Mode().Perm())
			require.True(t, after.ModTime().Equal(stamp))
		})
	}
}

func TestOAuthProtectionNegations(t *testing.T) {
	t.Parallel()
	for _, exception := range []string{
		"!.oauth.json", "!/.oauth.json", "!*.json", "!/**", "!/.oa?th*.json", "!**/.[!x]auth.json",
		"!*.tmp", "!/.oauth.json.*.tmp", "!**/.oauth.json.[7-9]4*.tmp", "!*.42.tmp", "!*.[[:digit:]]*.tmp",
		"!/.oauth.json.18446744073709551615.tmp", "!/.oauth.json.?????????????.tmp",
	} {
		t.Run(exception, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, ".gitignore")
			store := &ConfigStore{globalDataPath: filepath.Join(dir, "angela.json")}
			for _, existing := range []string{"", "/.oauth.json\n/.oauth.json.*.tmp\n"} {
				original := "# private-marker\n" + existing + exception
				require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
				for _, check := range []func() error{store.CheckOAuthProtection, store.EnsureOAuthProtection} {
					err := check()
					require.ErrorContains(t, err, ".gitignore")
					require.ErrorContains(t, err, ".oauth.json")
					require.NotContains(t, err.Error(), "private-marker")
					data, err := os.ReadFile(path)
					require.NoError(t, err)
					require.Equal(t, original, string(data))
				}
			}
		})
	}
}

func TestOAuthProtectionMatchesGit(t *testing.T) {
	t.Parallel()
	for _, exception := range []string{
		"![-.]*.json", "![.-]*.json", "!.*.[a-z-]*", "!*.JSON",
		"![ab]/*", "!**/[ab]/*.tmp", `!\[ab\]/*`, "![[:alpha:]]/*", "![!/]*.json", "![]/.]*.tmp", "!.[]/o]auth.json",
		"![[:alpha:]./]*.json", `![\]/.]*.tmp`, "![ab]/[xy]*.tmp",
		"![-.]*.tmp", "![.-]*.tmp", "!*.4[2-].tmp", "!*.42.TMP",
		"!docs/[a-z]*.md", "!**/docs/[a-z]*.json", `!docs/file\ name`, "!notes[0-9].json", "![a-z]*.md",
		"!**/.[o/]auth.json", `!\.oauth.json`, "!*.bak[0-9].tmp", "!*.bak[0-9].json", "!*.json.[0-9]*.tmp",
	} {
		t.Run(exception, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git := initConfigRepo(t, dir)
			store := oauthTestStore(dir)
			rules := "/.oauth.json\n/.oauth.json.*.tmp\n" + exception + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(rules), 0o600))
			for _, name := range []string{".oauth.json", ".oauth.json.42.tmp"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
			}
			for _, fold := range []string{"false", "true"} {
				git("", "config", "core.ignoreCase", fold)
				exposed := git("", "ls-files", "--others", "--exclude-standard", "--", ".oauth.json", ".oauth.json.42.tmp")
				for _, check := range []func() error{store.CheckOAuthProtection, store.EnsureOAuthProtection} {
					require.Equal(t, exposed != "", check() != nil, "core.ignoreCase=%s, exposed: %s", fold, exposed)
				}
			}
		})
	}
}

func TestOAuthProtectionRuleOrder(t *testing.T) {
	t.Parallel()
	for _, rules := range []string{
		"!*.json\n/.oauth.json\n!*.tmp\n/.oauth.json.*.tmp\n",
		"*.json\n*.tmp\n!*.42.tmp\n/.oauth.json.42.tmp\n",
		"/.oauth.json\n/.oauth.json.*.tmp\n!nested/*.json\n!.oauth.json/\n# !*.tmp\n",
		"/.oauth.json\n/.oauth.json.*.tmp\n!/.oauth.json.18446744073709551616.tmp\n",
	} {
		dir := t.TempDir()
		store := &ConfigStore{globalDataPath: filepath.Join(dir, "angela.json")}
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(rules), 0o600))
		require.NoError(t, store.CheckOAuthProtection(), rules)
		require.NoError(t, store.EnsureOAuthProtection(), rules)
	}
}

func TestCheckOAuthProtectionReadOnly(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "global")
	store := &ConfigStore{globalDataPath: filepath.Join(dir, "angela.json")}
	path := filepath.Join(dir, ".gitignore")
	require.ErrorContains(t, store.CheckOAuthProtection(), ".gitignore")
	require.NoDirExists(t, dir)
	require.NoError(t, os.Mkdir(dir, 0o700))
	for _, rules := range []string{"/.oauth.json\n", "/.oauth.json.*.tmp\n", "*.json\n*.tmp\n"} {
		require.NoError(t, os.WriteFile(path, []byte(rules), 0o600))
		err := store.CheckOAuthProtection()
		if strings.HasPrefix(rules, "*") {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, ".oauth.json")
		}
		require.NoFileExists(t, path+".lock")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, rules, string(data))
	}
}

func TestOAuthProtectionUnsafePaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &ConfigStore{globalDataPath: filepath.Join(dir, "angela.json")}
	path := filepath.Join(dir, ".gitignore")
	require.NoError(t, os.Mkdir(path, 0o700))
	require.ErrorContains(t, store.CheckOAuthProtection(), ".gitignore")
	require.ErrorContains(t, store.EnsureOAuthProtection(), ".gitignore")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, []byte("# private-marker\x00"), 0o600))
	err := store.EnsureOAuthProtection()
	require.ErrorContains(t, err, ".gitignore")
	require.NotContains(t, err.Error(), "private-marker")
	require.NoError(t, os.Remove(path))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.WriteFile(path, []byte("*.json\n*.tmp\n"), 0))
		require.ErrorContains(t, store.CheckOAuthProtection(), ".gitignore")
		require.ErrorContains(t, store.EnsureOAuthProtection(), ".gitignore")
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Symlink("missing", path))
		require.ErrorContains(t, store.EnsureOAuthProtection(), ".gitignore")
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Chmod(dir, 0o555))
		err := store.EnsureOAuthProtection()
		require.NoError(t, os.Chmod(dir, 0o700))
		require.ErrorContains(t, err, ".gitignore")
		require.NoFileExists(t, path)
	}
	require.NoError(t, os.WriteFile(path, []byte("# read only"), 0o444))
	require.ErrorContains(t, store.EnsureOAuthProtection(), ".gitignore")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "# read only", string(data))
}

func TestOAuthProtectionNoGlobalPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	for _, global := range []string{"", "angela.json"} {
		store := &ConfigStore{globalDataPath: global}
		require.Error(t, store.EnsureOAuthProtection())
		require.Error(t, store.CheckOAuthProtection())
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestCreateGlobalGitignoreDoesNotReplaceConcurrentFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".gitignore")
	const original = "# created after the initial check\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.ErrorIs(t, createGlobalGitignore(path), os.ErrExist)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(data))
}

func TestOAuthProtectionConcurrent(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "global")
	global := filepath.Join(dir, "angela.json")
	start := make(chan struct{})
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for range cap(errs) {
		wg.Go(func() {
			store := &ConfigStore{globalDataPath: global}
			<-start
			errs <- store.EnsureOAuthProtection()
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	require.NoError(t, err)
	require.ElementsMatch(t, globalGitignoreRules, strings.Fields(string(data)))
}
