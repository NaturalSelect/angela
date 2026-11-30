// Package stagedcommit shares the git commands for reading and committing
// staged changes between the CLI and the TUI.
package stagedcommit

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Git runs git with args and returns its trimmed standard output. A failure
// must carry git's own message.
type Git func(ctx context.Context, args ...string) (string, error)

// ErrNotRepository indicates that the repository probe failed.
var ErrNotRepository = errors.New("not inside a git repository")

// ErrNothingStaged indicates that git returned a blank staged diff.
var ErrNothingStaged = errors.New("nothing staged")

// ReadDiff reads the staged changes without color. It probes the repository
// first so git does not interpret the command as a no-index diff. A failed
// probe returns ErrNotRepository together with git's own message, because
// the probe also fails inside a repository that git refuses to open.
func ReadDiff(ctx context.Context, git Git) (string, error) {
	if _, err := git(ctx, "rev-parse", "--is-inside-work-tree"); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotRepository, err)
	}
	diff, err := git(ctx, "diff", "--cached", "--no-color")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(diff) == "" {
		return "", ErrNothingStaged
	}
	return diff, nil
}

// BuildCommitArgs signs off the commit and skips repository hooks so the
// staged changes are committed as they stand. The message is one argument.
func BuildCommitArgs(message string) []string {
	return []string{"commit", "-s", "--no-verify", "-m", message}
}
