package model

import (
	"context"
	"log/slog"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/message"
)

// NOTE: Literal prompts can start with the same prefix as shell commands.
type editorText struct {
	text  string
	shell bool
}

func (v editorText) hasLiteralBang() bool {
	return !v.shell && strings.HasPrefix(strings.TrimSpace(v.text), "!")
}

func (m *UI) unsentEditorText() editorText {
	if m.promptHistory.browsing != nil {
		return m.promptHistory.draft
	}
	return m.currentEditorText()
}

func (m *UI) currentEditorText() editorText {
	return editorText{text: m.textarea.Value(), shell: m.bangMode}
}

func (m *UI) setEditorText(value editorText) {
	m.textarea.SetValue(value.text)
	m.textarea.MoveToEnd()
	m.bangMode = value.shell
	m.bangWasEmpty = value.shell && value.text == ""
	m.setEditorPrompt(m.permissionModeCached())
}

// promptHistoryLoadedMsg is sent when prompt history is loaded.
type promptHistoryLoadedMsg struct {
	sessionID string
	gen       uint64
	messages  []editorText
}

func (m *UI) applyPromptHistory(msg promptHistoryLoadedMsg) {
	if msg.sessionID != m.currentSessionID() || msg.gen != m.historyGen {
		return
	}
	m.promptHistory.messages = msg.messages
	if m.promptHistory.browsing == nil {
		m.historyReset()
	}
}

// loadPromptHistory loads user messages for history navigation.
func (m *UI) loadPromptHistory() tea.Cmd {
	sessionID := m.currentSessionID()
	if sessionID != m.historySession {
		m.historySession = sessionID
		m.promptHistory.messages = nil
		m.historyReset()
	}
	m.historyGen++
	gen := m.historyGen
	ws := m.com.Workspace
	return func() tea.Msg {
		ctx := context.Background()
		var messages []message.Message
		var err error

		if sessionID != "" {
			messages, err = ws.ListUserMessages(ctx, sessionID)
		} else {
			messages, err = ws.ListAllUserMessages(ctx)
		}
		if err != nil {
			slog.Error("Failed to load prompt history", "error", err)
			return promptHistoryLoadedMsg{sessionID: sessionID, gen: gen}
		}

		texts := make([]editorText, 0, len(messages))
		for _, msg := range messages {
			if text := msg.Content().Text; text != "" {
				texts = append(texts, editorText{text: text})
			}
			for _, sc := range msg.ShellCommands() {
				texts = append(texts, editorText{text: sc.Command, shell: true})
			}
		}
		return promptHistoryLoadedMsg{sessionID: sessionID, gen: gen, messages: texts}
	}
}

// handleHistoryUp handles up arrow for history navigation.
func (m *UI) handleHistoryUp(msg tea.Msg) tea.Cmd {
	prevHeight := m.textarea.Height()
	// Navigate to older history entry from cursor position (0,0).
	if m.textarea.Length() == 0 || m.isAtEditorStart() {
		if m.historyPrev() {
			// we send this so that the textarea moves the view to the correct position
			// without this the cursor will show up in the wrong place.
			return m.updateTextareaWithPrevHeight(nil, prevHeight)
		}
	}

	// First move cursor to start before entering history. Only do this once
	// we're already on the first visual row of the first line -- a wrapped
	// long line still has rows above the cursor to visit first.
	if m.textarea.Line() == 0 && m.textarea.LineInfo().RowOffset == 0 {
		m.textarea.CursorStart()
		return nil
	}

	// Let textarea handle normal cursor movement.
	return m.updateTextarea(msg)
}

// handleHistoryDown handles down arrow for history navigation.
func (m *UI) handleHistoryDown(msg tea.Msg) tea.Cmd {
	prevHeight := m.textarea.Height()
	// Navigate to newer history entry from end of text.
	if m.isAtEditorEnd() {
		if m.historyNext() {
			// we send this so that the textarea moves the view to the correct position
			// without this the cursor will show up in the wrong place.
			return m.updateTextareaWithPrevHeight(nil, prevHeight)
		}
	}

	// First move cursor to end before navigating history. Only do this once
	// we're already on the last visual row of the last line -- a wrapped
	// long line still has rows below the cursor to visit first.
	info := m.textarea.LineInfo()
	if m.textarea.Line() == max(m.textarea.LineCount()-1, 0) && info.RowOffset == info.Height-1 {
		m.textarea.MoveToEnd()
		return m.updateTextarea(nil)
	}

	// Let textarea handle normal cursor movement.
	return m.updateTextarea(msg)
}

// handleHistoryEscape handles escape for exiting history navigation.
func (m *UI) handleHistoryEscape(msg tea.Msg) tea.Cmd {
	prevHeight := m.textarea.Height()
	// Return to current draft when browsing history.
	if m.promptHistory.browsing != nil {
		m.restoreHistoryDraft()
		return m.updateTextareaWithPrevHeight(nil, prevHeight)
	}

	// Let textarea handle escape normally.
	return m.updateTextarea(msg)
}

// updateHistoryDraft updates history state when text is modified.
func (m *UI) updateHistoryDraft(oldValue string) {
	if m.textarea.Value() != oldValue {
		m.historyReset()
		m.promptHistory.draft = m.currentEditorText()
	}
}

func (m *UI) restoreHistoryDraft() {
	m.setEditorText(m.promptHistory.draft)
	m.historyReset()
}

// historyPrev changes the text area content to the previous message in the history
// it returns false if it could not find the previous message.
func (m *UI) historyPrev() bool {
	h := &m.promptHistory
	if h.browsing == nil {
		if len(h.messages) == 0 {
			return false
		}
		// NOTE: A shell can refresh history while we browse the old list.
		h.browsing = h.messages
		h.index = -1
		h.draft = m.currentEditorText()
	}
	if h.index+1 >= len(h.browsing) {
		return false
	}
	h.index++
	m.setEditorText(h.browsing[h.index])
	m.textarea.MoveToBegin()
	return true
}

// historyNext changes the text area content to the next message in the history
// it returns false if it could not find the next message.
func (m *UI) historyNext() bool {
	h := &m.promptHistory
	if h.browsing == nil {
		return false
	}
	if h.index == 0 {
		m.restoreHistoryDraft()
		return true
	}
	h.index--
	m.setEditorText(h.browsing[h.index])
	return true
}

// historyReset resets the history, but does not clear the message
// it just sets the current draft to empty and the position in the history.
func (m *UI) historyReset() {
	m.promptHistory.index = -1
	m.promptHistory.browsing = nil
	m.promptHistory.draft = editorText{}
}

// isAtEditorStart returns true if we are at the 0 line and 0 col in the
// textarea. A long line that soft-wraps spans several visual rows, so
// RowOffset must also be checked; otherwise the start of any wrapped row
// within the first line would be mistaken for the true start of the input.
func (m *UI) isAtEditorStart() bool {
	info := m.textarea.LineInfo()
	return m.textarea.Line() == 0 && info.RowOffset == 0 && info.ColumnOffset == 0
}

// isAtEditorEnd returns true if we are in the last line and the last column
// in the textarea. As with isAtEditorStart, a wrapped last line requires
// checking that we're on its last visual row too.
func (m *UI) isAtEditorEnd() bool {
	lineCount := m.textarea.LineCount()
	if lineCount == 0 {
		return true
	}
	if m.textarea.Line() != lineCount-1 {
		return false
	}
	info := m.textarea.LineInfo()
	if info.RowOffset != info.Height-1 {
		return false
	}
	return info.CharOffset >= info.CharWidth-1 || info.CharWidth == 0
}
