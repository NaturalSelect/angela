package agent

import (
	"log/slog"
	"slices"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

// lastEditorNotice returns the text of the newest editor notice in msgs, or
// "" when there is none. After a compaction msgs starts at the summary, so
// the notices the summary replaced no longer count.
func lastEditorNotice(msgs []message.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !msgs[i].IsReminder() {
			continue
		}
		if notice, ok := reminder.PersistedEditorNotice(msgs[i].Content().Text); ok {
			return notice
		}
	}
	return ""
}

func (a *sessionAgent) snapshotEditor() reminder.EditorContext {
	if a.editorContext == nil {
		return reminder.EditorContext{}
	}
	editor, ok := a.editorContext()
	if !ok {
		return reminder.EditorContext{}
	}
	editor.RecentFiles = slices.Clone(editor.RecentFiles)
	if editor.Selection != nil {
		selection := *editor.Selection
		editor.Selection = &selection
	}
	return editor
}

// NOTE: Compare in delivery order, since earlier prompts can be withdrawn.
func (call *SessionAgentCall) appendEditorNotice(notices []string, last string) ([]string, string) {
	text := reminder.EditorNotice(call.editor, last)
	if text == "" {
		return notices, last
	}
	slog.Debug("Injecting editor context", "session_id", call.SessionID)
	return append(notices, reminder.Wrap(text)), text
}
