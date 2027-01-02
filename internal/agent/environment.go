package agent

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/NaturalSelect/angela/internal/reminder"
)

func readTurnEnvironment(ctx context.Context, dir string) reminder.TurnEnvironment {
	return reminder.TurnEnvironment{
		Date: time.Now().Format(reminder.TurnDateLayout),
		Git:  readGitHead(ctx, dir),
	}
}

func readGitHead(ctx context.Context, dir string) reminder.GitHead {
	if dir == "" {
		return reminder.GitHead{}
	}

	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	git := func(args ...string) (string, error) {
		argv := append([]string{"--no-pager", "--no-optional-locks"}, args...)
		cmd := exec.CommandContext(ctx, "git", argv...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "LC_ALL=C")
		// NOTE: A child of Git may keep the output pipes open.
		cmd.WaitDelay = 100 * time.Millisecond
		out, err := cmd.Output()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return strings.TrimSuffix(string(out), "\n"), err
	}
	exitOne := func(err error) bool {
		exit, ok := err.(*exec.ExitError)
		return ok && exit.ExitCode() == 1
	}

	var head reminder.GitHead
	ref, err := git("symbolic-ref", "--quiet", "HEAD")
	if err == nil {
		var ok bool
		head.Branch, ok = strings.CutPrefix(ref, "refs/heads/")
		if !ok || !head.Valid() {
			return reminder.GitHead{}
		}
	} else if !exitOne(err) || ref != "" {
		// NOTE: Other fatal errors, such as a bad config, say nothing about
		// whether the workspace is still a repository.
		exit, ok := err.(*exec.ExitError)
		if ok && exit.ExitCode() == 128 && strings.HasPrefix(string(exit.Stderr), "fatal: not a git repository (or any ") {
			return reminder.GitHead{NotRepository: true}
		}
		return reminder.GitHead{}
	}

	log, err := git("log", "-1", "--no-show-signature", "--format=%H%x00%s", "HEAD", "--")
	if err != nil {
		// NOTE: A failed log alone doesn't mean the branch is unborn.
		if head.Branch != "" {
			out, err := git("show-ref", "--verify", "--quiet", "--", ref)
			if exitOne(err) && out == "" {
				return head
			}
		}
		return reminder.GitHead{}
	}

	var ok bool
	head.Commit, head.Subject, ok = strings.Cut(log, "\x00")
	if !ok || head.Commit == "" || strings.ContainsAny(head.Subject, "\x00\n") || !head.Valid() {
		return reminder.GitHead{}
	}
	return head
}
