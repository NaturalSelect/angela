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

// commitStagedChanges commits the staged changes without confirmation. The
// model supplies only the message; stagedcommit selects the git commands and
// workspaceGit runs them without persisting them in the chat history.
func (m *UI) commitStagedChanges(sessionID string) tea.Cmd {
	return tea.Batch(
		util.CmdHandler(util.InfoMsg{
			Type:     util.InfoTypeInfo,
			Msg:      "Committing staged changes",
			Animated: true,
		}),
		func() tea.Msg {
			ctx := context.Background()
			diff, err := stagedcommit.ReadDiff(ctx, m.workspaceGit)
			if errors.Is(err, stagedcommit.ErrNothingStaged) {
				return util.ReportWarn("Nothing staged to commit")()
			}
			if err != nil {
				return util.ReportError(err)()
			}

			message, err := m.com.Workspace.AgentGenerateCommitMessage(ctx, sessionID, diff)
			if err != nil {
				return util.ReportError(fmt.Errorf("failed to generate commit message: %w", err))()
			}

			if _, err := m.workspaceGit(ctx, stagedcommit.BuildCommitArgs(message)...); err != nil {
				return util.ReportError(err)()
			}

			subject, _, _ := strings.Cut(message, "\n")
			return util.ReportInfo("Committed: " + subject)()
		},
	)
}

// handleCommit handles dialog.ActionCommit.
func (m *UI) handleCommit(msg dialog.ActionCommit) tea.Cmd {
	m.dialog.CloseDialog(dialog.CommandsID)
	return m.commitStagedChanges(msg.SessionID)
}
