package localgit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/NaturalSelect/angela/internal/branchdiff"
	"github.com/NaturalSelect/angela/internal/stagedcommit"
)

type Repository struct {
	dir       string
	path      string
	lookupErr error
	env       []string
}

// NOTE: Resolve Git and its environment before loading project settings.
// A missing Git installation should only affect Git commands.
func New(dir string) Repository {
	path, err := exec.LookPath("git")
	return Repository{
		dir:       dir,
		path:      path,
		lookupErr: err,
		env:       append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "PWD="+dir),
	}
}

func (r Repository) StagedDiff(ctx context.Context) (string, error) {
	return stagedcommit.ReadDiff(ctx, r.run)
}

func (r Repository) BranchChanges(ctx context.Context, base, head string) (string, error) {
	return branchdiff.Changes(ctx, r.run, base, head)
}

func (r Repository) CommitStaged(ctx context.Context, message string) error {
	var output bytes.Buffer
	if err := r.execute(ctx, &output, &output, stagedcommit.BuildCommitArgs(message)...); err != nil {
		return gitError("commit", output.String(), err)
	}
	return nil
}

func (r Repository) CommitStagedTo(ctx context.Context, message string, stdout, stderr io.Writer) error {
	if err := r.execute(ctx, stdout, stderr, stagedcommit.BuildCommitArgs(message)...); err != nil {
		return fmt.Errorf("git commit failed: %w", err)
	}
	return nil
}

func (r Repository) run(ctx context.Context, args ...string) (string, error) {
	if args[0] == "diff" {
		args = append([]string{"diff", "--no-ext-diff", "--no-textconv"}, args[1:]...)
	}
	var stdout, stderr bytes.Buffer
	if err := r.execute(ctx, &stdout, &stderr, args...); err != nil {
		return "", gitError(args[0], stderr.String(), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func gitError(verb, detail string, err error) error {
	if text := strings.TrimSpace(detail); text != "" {
		err = errors.New(text)
	}
	return fmt.Errorf("git %s failed: %w", verb, err)
}

func (r Repository) execute(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
	if r.lookupErr != nil {
		return r.lookupErr
	}
	// NOTE: --no-verify alone still runs prepare-commit-msg and post-commit.
	options := []string{"--no-pager", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}
	cmd := exec.CommandContext(ctx, r.path, append(options, args...)...)
	cmd.Dir = r.dir
	cmd.Env = r.env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
