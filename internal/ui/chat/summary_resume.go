package chat

import (
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// SetSummaryFolded folds the resume prompt the harness queues after
// auto-compaction to one line, or expands it. It does nothing for a prompt
// the user typed.
func (m *UserMessageItem) SetSummaryFolded(folded bool) {
	if !m.message.IsInterruptedResume() || m.summaryFolded == folded {
		return
	}
	m.summaryFolded = folded
	m.Bump()
}

// ToggleExpanded implements [Expandable].
//
// NOTE: A typed prompt always reports expanded, so the caller does not scroll.
func (m *UserMessageItem) ToggleExpanded() bool {
	m.SetSummaryFolded(!m.summaryFolded)
	return !m.summaryFolded
}

// HandleMouseClick implements [list.MouseClickable].
func (m *UserMessageItem) HandleMouseClick(btn ansi.MouseButton, _, _ int) bool {
	return btn == ansi.MouseLeft && m.message.IsInterruptedResume()
}

func (m *UserMessageItem) renderResumeHeader(width int) string {
	header := m.sty.Messages.SummaryText.Render(resumeHeaderText) +
		m.sty.Messages.ThinkingTruncationHint.Render(summaryExpandHint)
	header = ansi.Wrap(header, width, "")
	return m.renderHighlighted(header, width, lipgloss.Height(header))
}
