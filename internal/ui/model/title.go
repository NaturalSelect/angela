package model

import (
	"context"
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// handleGenerateTitle handles dialog.ActionGenerateTitle. Picked from the
// palette it first asks for an optional guidance, and once the user has
// answered, even with nothing, it generates the title.
func (m *UI) handleGenerateTitle(msg dialog.ActionGenerateTitle) tea.Cmd {
	if !msg.Asked {
		m.dialog.CloseDialog(dialog.CommandsID)
		m.dialog.OpenDialog(dialog.NewArguments(
			m.com,
			"Generate Session Title",
			"Names the session again from the prompt that opened it. Leave the prompt empty for the default title.",
			[]commands.Argument{{ID: "PROMPT", Title: "Prompt", Description: "What the title should focus on or how it should read (optional)."}},
			msg,
		))
		return nil
	}

	m.dialog.CloseDialog(dialog.ArgumentsID)
	return m.generateSessionTitle(msg.SessionID, msg.Guidance)
}

// generateSessionTitle asks the workspace to name sessionID again from
// the prompt that opened it, steered by guidance when it is not blank.
// The session list and header pick the new title up from the session
// update the workspace publishes, so success needs no state change here.
func (m *UI) generateSessionTitle(sessionID, guidance string) tea.Cmd {
	slot := m.com.SessionRenames.Reserve(sessionID)
	pending := pendingInfo("Generating session title")
	notice := m.startRemoteNotice(pending.Msg)
	return tea.Batch(
		util.CmdHandler(pending),
		func() tea.Msg {
			ctx := slot.Wait(context.Background())
			defer slot.Release()
			err := m.com.Workspace.AgentRegenerateTitle(ctx, sessionID, guidance)
			switch {
			case errors.Is(err, context.Canceled):
				// NOTE: A cancelled request is neither a failure nor an update;
				// only the "Generating" toast is left to clear.
				return notice.result(util.ClearStatusMsg{}, "", "")
			case err != nil:
				local := fmt.Errorf("failed to generate session title: %w", err)
				if errors.Is(err, agent.ErrSessionBusy) {
					return notice.result(util.NewErrorMsg(local), "warning", "Session is busy. Try again when the turn ends.")
				}
				return notice.failed(local, "Could not generate the session title. Check the host.")
			}
			const text = "Session title updated"
			return notice.result(util.NewInfoMsg(text), "success", text)
		},
	)
}
