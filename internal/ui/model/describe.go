package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/branchdiff"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/vscodemcp"
)

// describeViewerFile is the fixed name a description is written under in the
// viewer directory. A later run reuses the file and VS Code reuses its tab.
const describeViewerFile = "describe.md"

// describeReadyMsg carries a generated description for Update to show in a
// Viewer dialog. openErr is set when the description was meant for VS Code
// and could not be opened there.
type describeReadyMsg struct {
	base, head  string
	description string
	notice      *remoteOperation
	openErr     error
}

// handleDescribe handles dialog.ActionDescribe.
func (m *UI) handleDescribe(msg dialog.ActionDescribe) tea.Cmd {
	if msg.Base == "" {
		m.dialog.CloseDialog(dialog.CommandsID)
		m.dialog.OpenDialog(dialog.NewArguments(
			m.com,
			"Describe Branch Changes",
			"Writes a pull request description of what the head branch changed since it forked from the base. Nothing is committed or modified.",
			[]commands.Argument{
				{ID: "BASE", Title: "Base Branch", Description: "Branch or commit to compare against, such as main.", Required: true},
				{ID: "HEAD", Title: "Head Branch", Description: "Defaults to the checked out commit."},
			},
			dialog.ActionDescribe{SessionID: msg.SessionID},
		))
		return nil
	}

	m.dialog.CloseDialog(dialog.ArgumentsID)
	head := msg.Head
	if head == "" {
		head = "HEAD"
	}
	return tea.Batch(m.showPending(describingInfo), m.describeBranchCmd(msg.SessionID, msg.Base, head))
}

func (m *UI) describeBranchCmd(sessionID, base, head string) tea.Cmd {
	// NOTE: A browser request needs the result in the shared viewer, not
	// a file opened in the host's editor.
	remoteRequest := m.control.applying != nil
	var notice *remoteOperation
	if remoteRequest {
		notice = m.startRemoteNotice(describingInfo.Msg)
		m.control.description = notice
	}
	inVSCode := !remoteRequest && m.inVSCode()
	open := m.openInVSCode
	if open == nil {
		open = (&vscodemcp.Client{}).Open
	}
	var dir string
	var dirErr error
	if inVSCode {
		dir, dirErr = m.viewerDir()
	}

	return func() tea.Msg {
		ctx := context.Background()

		const failed = "Could not describe branch changes. Check the host."
		changes, err := m.com.Workspace.BranchChanges(ctx, base, head)
		switch {
		case errors.Is(err, branchdiff.ErrNotRepository):
			const text = "The workspace is not inside a git repository"
			return notice.result(util.NewWarnMsg(text), "warning", text)
		case errors.Is(err, branchdiff.ErrNoChanges):
			return notice.result(util.NewWarnMsg(err.Error()), "warning", "No changes between the selected revisions")
		case err != nil:
			return notice.failed(err, failed)
		}

		description, err := m.com.Workspace.AgentGenerateChangeDescription(ctx, sessionID, base, head, changes)
		if err != nil {
			return notice.failed(fmt.Errorf("failed to generate change description: %w", err), failed)
		}

		ready := describeReadyMsg{base: base, head: head, description: description, notice: notice}
		if !inVSCode {
			return ready
		}
		if dirErr != nil {
			ready.openErr = dirErr
			return ready
		}
		if err := openDescriptionInVSCode(ctx, dir, description, open); err != nil {
			ready.openErr = err
			return ready
		}
		return util.ReportInfo("Opened the description in VS Code")()
	}
}

// openDescriptionInVSCode writes description to dir and opens it with open.
//
// NOTE: `code` opens files, so the text goes to a file in the viewer
// directory, which `angela vacuum` also cleans.
func openDescriptionInVSCode(ctx context.Context, dir, description string, open func(context.Context, vscodemcp.OpenRequest) error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, describeViewerFile)
	if err := os.WriteFile(path, []byte(description+"\n"), 0o600); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, openInVSCodeTimeout)
	defer cancel()
	return open(ctx, vscodemcp.OpenRequest{Path: path})
}

// openDescriptionViewer shows a generated description in a Viewer dialog.
func (m *UI) openDescriptionViewer(msg describeReadyMsg) {
	if msg.notice != nil {
		// NOTE: A newer notice need not supersede the description.
		if msg.notice != m.control.description || msg.notice.sessionID != m.currentSessionID() ||
			!m.com.Remote.Connected(msg.notice.generation) {
			return
		}
		m.control.description = nil
		m.finishRemoteNotice(msg.notice, "", "")
	}
	// NOTE: Closing first keeps a second run from stacking a second viewer.
	m.dialog.CloseDialog(dialog.ViewerID)
	m.dialog.OpenDialog(dialog.NewViewer(m.com, dialog.ViewerSpec{
		Title:         "Describe",
		TitleInfo:     msg.base + "..." + msg.head,
		Content:       msg.description,
		Markdown:      true,
		ShareRemotely: msg.notice != nil,
	}))
}
