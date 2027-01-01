package model

import (
	"context"
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/stagedcommit"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

func (m *UI) commitStagedChanges(sessionID string) tea.Cmd {
	ws := m.com.Workspace
	pending := pendingInfo("Committing staged changes")
	notice := m.startRemoteNotice(pending.Msg)
	const failed = "Could not commit staged changes. Check the host."
	return tea.Batch(
		util.CmdHandler(pending),
		func() tea.Msg {
			ctx := context.Background()
			diff, err := ws.StagedDiff(ctx)
			if errors.Is(err, stagedcommit.ErrNothingStaged) {
				const text = "Nothing staged to commit"
				return notice.result(util.NewWarnMsg(text), "warning", text)
			}
			if err != nil {
				return notice.failed(err, failed)
			}

			message, err := ws.AgentGenerateCommitMessage(ctx, sessionID, diff)
			if err != nil {
				return notice.failed(fmt.Errorf("failed to generate commit message: %w", err), failed)
			}

			if err := ws.CommitStaged(ctx, message); err != nil {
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
