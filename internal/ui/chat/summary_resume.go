package chat

import (
	"strings"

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

// renderResumeHeader renders the folded resume prompt as a subtitle of the
// compaction divider above it, indented to sit under the divider's label.
func (m *UserMessageItem) renderResumeHeader(width int) string {
	request, _ := m.message.InterruptedResumeRequest()
	label := strings.Repeat(" ", lipgloss.Width(summaryDividerLead(m.sty))) +
		m.sty.Messages.SummaryText.Render(resumeHeaderText)
	request = strings.Join(strings.Fields(request), " ")
	header := label + m.sty.Messages.SummaryResumeRequest.Render(request)
	header = ansi.Truncate(header, width, "…")
	return m.renderHighlighted(header, width, lipgloss.Height(header))
}

// renderResumeLine lines the folded resume prompt up with assistant output,
// since it is not something the user typed and must not look like it.
func (m *UserMessageItem) renderResumeLine(width int) string {
	prefix := m.sty.Messages.AssistantBlurred.Render()
	if m.focused {
		prefix = m.sty.Messages.AssistantFocused.Render()
	}
	return prefix + m.RawRender(width)
}
