package model

import (
	"context"
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"mvdan.cc/sh/v3/syntax"

	"github.com/NaturalSelect/angela/internal/stagedcommit"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

type commitRepository interface {
	StagedDiff(ctx context.Context) (string, error)
	CommitStaged(ctx context.Context, message string) error
}

func (m *UI) commitStagedChanges(sessionID string) tea.Cmd {
	// NOTE: Remote input is only marked during dispatch, not when the
	// asynchronous command executes. Bind both Git steps to the same route.
	var repo commitRepository = m.com.Workspace
	if m.control.applying != nil {
		repo = workerCommit{ws: m.com.Workspace}
	}
	pending := pendingInfo("Committing staged changes")
	notice := m.startRemoteNotice(pending.Msg)
	const failed = "Could not commit staged changes. Check the host."
	return tea.Batch(
		util.CmdHandler(pending),
		func() tea.Msg {
			ctx := context.Background()
			diff, err := repo.StagedDiff(ctx)
			if errors.Is(err, stagedcommit.ErrNothingStaged) {
				const text = "Nothing staged to commit"
				return notice.result(util.NewWarnMsg(text), "warning", text)
			}
			if err != nil {
				return notice.failed(err, failed)
			}

			message, err := m.com.Workspace.AgentGenerateCommitMessage(ctx, sessionID, diff)
			if err != nil {
				return notice.failed(fmt.Errorf("failed to generate commit message: %w", err), failed)
			}

			if err := repo.CommitStaged(ctx, message); err != nil {
				return notice.failed(err, failed)
			}

			subject, _, _ := strings.Cut(message, "\n")
			return notice.result(util.NewInfoMsg("Committed: "+subject), "success", "Committed staged changes")
		},
	)
}

func (m *UI) handleCommit(msg dialog.ActionCommit) tea.Cmd {
	m.dialog.CloseDialog(dialog.CommandsID)
	return m.commitStagedChanges(msg.SessionID)
}

type workerCommit struct {
	ws workspace.Workspace
}

func (w workerCommit) StagedDiff(ctx context.Context) (string, error) {
	return stagedcommit.ReadDiff(ctx, w.git)
}

func (w workerCommit) CommitStaged(ctx context.Context, message string) error {
	_, err := w.git(ctx, stagedcommit.BuildCommitArgs(message)...)
	return err
}

func (w workerCommit) git(ctx context.Context, args ...string) (string, error) {
	words := make([]string, 0, len(args)+1)
	words = append(words, "git")
	for _, arg := range args {
		quoted, err := syntax.Quote(arg, syntax.LangBash)
		if err != nil {
			return "", fmt.Errorf("cannot quote %q for shell: %w", arg, err)
		}
		words = append(words, quoted)
	}

	resp, err := w.ws.AgentRunShellCommand(ctx, "", strings.Join(words, " "), 0, nil, false)
	if err != nil {
		return "", err
	}
	output := strings.TrimSpace(resp.Output)
	if resp.ExitCode != 0 {
		return "", fmt.Errorf("git %s failed: %s", args[0], output)
	}
	return output, nil
}
