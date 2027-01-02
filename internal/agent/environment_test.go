package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/reminder"
)

func initEnvironmentRepo(t *testing.T, dir string) func(...string) string {
	t.Helper()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	return git
}

func TestReadGitHead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()
	git := initEnvironmentRepo(t, dir)
	require.Equal(t, reminder.GitHead{Branch: "main"}, readGitHead(ctx, dir))

	tracked := filepath.Join(dir, "tracked")
	require.NoError(t, os.WriteFile(tracked, []byte("original"), 0o644))
	git("add", "tracked")
	const subject = `First <commit> on "main"`
	git("commit", "-m", subject, "-m", "Not part of the subject")
	first := reminder.GitHead{Branch: "main", Commit: git("rev-parse", "HEAD"), Subject: subject}
	require.Equal(t, first, readGitHead(ctx, dir))

	require.NoError(t, os.WriteFile(tracked, []byte("staged"), 0o644))
	git("add", "tracked")
	require.NoError(t, os.WriteFile(tracked, []byte("unstaged"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked"), []byte("new"), 0o644))
	require.Equal(t, first, readGitHead(ctx, dir))

	git("switch", "-c", "feature/topic")
	topic := first
	topic.Branch = "feature/topic"
	require.Equal(t, topic, readGitHead(ctx, dir))

	git("commit", "--amend", "-m", "Amended subject")
	amended := reminder.GitHead{Branch: topic.Branch, Commit: git("rev-parse", "HEAD"), Subject: "Amended subject"}
	require.NotEqual(t, first.Commit, amended.Commit)
	require.Equal(t, amended, readGitHead(ctx, dir))

	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", linked, "main")
	require.Equal(t, first, readGitHead(ctx, linked))

	git("reset", "--soft", first.Commit)
	require.Equal(t, topic, readGitHead(ctx, dir))
	git("switch", "--detach")
	require.Equal(t, reminder.GitHead{Commit: first.Commit, Subject: first.Subject}, readGitHead(ctx, dir))
}

func TestReadTurnEnvironment(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	git := initEnvironmentRepo(t, dir)
	git("commit", "--allow-empty", "-m", "Initial commit")
	before := time.Now().Format("1/2/2006")
	env := readTurnEnvironment(t.Context(), dir)
	require.Contains(t, []string{before, time.Now().Format("1/2/2006")}, env.Date)
	require.Equal(t, reminder.GitHead{Branch: "main", Commit: git("rev-parse", "HEAD"), Subject: "Initial commit"}, env.Git)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	withoutGit := readTurnEnvironment(canceled, dir)
	require.NotEmpty(t, withoutGit.Date)
	require.Zero(t, withoutGit.Git)

	withoutGit.Date = env.Date
	notices, last := withoutGit.AppendTo(nil, env)
	require.Empty(t, notices)
	require.Equal(t, env, last)

	require.NoError(t, os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, "saved-git")))
	outside := readTurnEnvironment(t.Context(), dir)
	outside.Date = env.Date
	notices, last = outside.AppendTo(nil, env)
	require.Len(t, notices, 1)
	require.Contains(t, notices[0], "not a Git repository")
	require.False(t, last.Git.Available())
	notices, _ = outside.AppendTo(nil, last)
	require.Empty(t, notices)
	notices, _ = outside.AppendTo(nil, reminder.TurnEnvironment{Date: outside.Date})
	require.Empty(t, notices)
	notices, _ = env.AppendTo(nil, last)
	require.Len(t, notices, 1)
	require.NotContains(t, notices[0], "Previous:")
}

func TestReadGitHeadLogErrorDoesNotIndicateUnbornBranch(t *testing.T) {
	dir := t.TempDir()
	git := initEnvironmentRepo(t, dir)
	git("commit", "--allow-empty", "-m", "Initial commit")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "log.showSignature")
	t.Setenv("GIT_CONFIG_VALUE_0", "invalid")
	require.Zero(t, readGitHead(t.Context(), dir))
}
