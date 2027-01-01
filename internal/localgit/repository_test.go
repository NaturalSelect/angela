package localgit

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/stagedcommit"
)

func TestLocalGitKeepsLaunchEnvironment(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	ctx := t.Context()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test User")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test User")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	require.NoError(t, exec.CommandContext(ctx, "git", "init", "-q", dir).Run())
	hooks := filepath.Join(dir, ".git", "hooks")
	require.NoError(t, os.MkdirAll(hooks, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	stage := func(text string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte(text), 0o644))
		require.NoError(t, exec.CommandContext(ctx, "git", "-C", dir, "add", "file").Run())
	}
	stage("initial\n")
	t.Setenv("GIT_EXTERNAL_DIFF", filepath.Join(dir, "missing-diff-program"))
	repo := New(dir)
	var stdout, stderr bytes.Buffer
	require.NoError(t, repo.CommitStagedTo(ctx, "initial", &stdout, &stderr), "%s", &stderr)
	require.Contains(t, stdout.String(), "initial")
	stage("changed\n")
	t.Setenv("GIT_DIR", filepath.Join(dir, "missing"))
	t.Setenv("PATH", t.TempDir())
	diff, err := repo.StagedDiff(ctx)
	require.NoError(t, err)
	require.Contains(t, diff, "+changed")
	message := "fix: keep `$HOME` and 'quotes' literal"
	require.NoError(t, repo.CommitStaged(ctx, message))
	changes, err := repo.BranchChanges(ctx, "HEAD^", "HEAD")
	require.NoError(t, err)
	require.Contains(t, changes, message)
	_, err = repo.BranchChanges(ctx, "--stat", "HEAD")
	require.ErrorContains(t, err, "invalid revision")
	_, err = repo.StagedDiff(ctx)
	require.ErrorIs(t, err, stagedcommit.ErrNothingStaged)
	require.ErrorContains(t, repo.CommitStaged(ctx, "empty"), "git commit failed")
	require.ErrorContains(t, repo.CommitStagedTo(ctx, "empty", &stdout, &stderr), "git commit failed")
}

func TestGitMissingAtStartup(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	repo := New(t.TempDir())
	_, err := repo.StagedDiff(t.Context())
	require.ErrorIs(t, err, exec.ErrNotFound)
}
