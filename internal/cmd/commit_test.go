package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/localgit"
	"github.com/NaturalSelect/angela/internal/stagedcommit"
)

func runGitForTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitCmd := exec.CommandContext(t.Context(), "git", args...)
	gitCmd.Dir = dir
	out, err := gitCmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return string(out)
}

func newTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	dir := t.TempDir()
	runGitForTest(t, dir, "init", "-q")
	runGitForTest(t, dir, "config", "user.name", "Test User")
	runGitForTest(t, dir, "config", "user.email", "test@example.com")
	runGitForTest(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func stageFileForTest(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	runGitForTest(t, dir, "add", name)
}

func TestStagedDiff_NothingStaged(t *testing.T) {
	t.Parallel()
	dir := newTestRepo(t)

	cmd := &cobra.Command{Use: "commit"}
	cmd.SetContext(t.Context())
	cmd.Flags().String("cwd", dir, "")
	require.ErrorIs(t, commitCmd.RunE(cmd, nil), stagedcommit.ErrNothingStaged)
}

func TestStagedDiff_ReturnsStagedChangesOnly(t *testing.T) {
	t.Parallel()
	dir := newTestRepo(t)
	stageFileForTest(t, dir, "staged.txt", "staged\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unstaged.txt"), []byte("unstaged\n"), 0o644))

	diff, err := localgit.New(dir).StagedDiff(t.Context())
	require.NoError(t, err)
	require.Contains(t, diff, "staged.txt")
	require.NotContains(t, diff, "unstaged.txt")
}

func TestStagedDiff_DiffFailure(t *testing.T) {
	t.Parallel()
	dir := newTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("bad"), 0o644))

	// Git's diagnostic for a corrupt index can vary by version and locale.
	gitDiff := exec.CommandContext(t.Context(), "git", "diff", "--cached", "--no-color")
	gitDiff.Dir = dir
	out, err := gitDiff.CombinedOutput()
	require.Error(t, err)

	_, err = localgit.New(dir).StagedDiff(t.Context())
	require.EqualError(t, err, "git diff failed: "+strings.TrimSpace(string(out)))
}

func TestStagedDiff_OutsideRepository(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	dir := t.TempDir()
	cmd := &cobra.Command{Use: "commit"}
	cmd.SetContext(t.Context())
	cmd.Flags().String("cwd", dir, "")
	require.EqualError(t, commitCmd.RunE(cmd, nil), dir+" is not inside a git repository")
}

// TestCommitStaged_RecordsMessageLiterally pins that the generated message
// reaches git untouched: shell metacharacters stay inert and the sign-off
// trailer is added.
func TestCommitStaged_RecordsMessageLiterally(t *testing.T) {
	t.Parallel()
	dir := newTestRepo(t)
	stageFileForTest(t, dir, "a.txt", "a\n")

	message := "fix: handle `$HOME` and \"quotes\"\n\nBody line with 'single' quotes."
	var stdout, stderr bytes.Buffer
	require.NoError(t, localgit.New(dir).CommitStagedTo(t.Context(), message, &stdout, &stderr))

	got := runGitForTest(t, dir, "log", "-1", "--format=%B")
	require.Contains(t, got, message)
	require.Contains(t, got, "Signed-off-by: Test User <test@example.com>")
}

// TestCommitStaged_SkipsHooks pins --no-verify: a failing pre-commit hook
// must not block recording the staged diff.
func TestCommitStaged_SkipsHooks(t *testing.T) {
	t.Parallel()
	dir := newTestRepo(t)
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	stageFileForTest(t, dir, "a.txt", "a\n")

	var stdout, stderr bytes.Buffer
	require.NoError(t, localgit.New(dir).CommitStagedTo(t.Context(), "chore: add a", &stdout, &stderr))
}

func TestCommitStaged_NothingToCommit(t *testing.T) {
	t.Parallel()
	dir := newTestRepo(t)

	var stdout, stderr bytes.Buffer
	err := localgit.New(dir).CommitStagedTo(t.Context(), "chore: nothing", &stdout, &stderr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "git commit failed")
}
