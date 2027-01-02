package editorcontext

import "github.com/NaturalSelect/angela/internal/reminder"

func (s Snapshot) Notice() string {
	if !s.Connected {
		return ""
	}
	select {
	case <-s.retired:
		return ""
	default:
	}
	editor := reminder.EditorContext{ActiveFile: s.ActiveFile, RecentFiles: s.RecentFiles}
	if sel := s.Selection; sel != nil {
		editor.Selection = &reminder.EditorSelection{StartLine: sel.StartLine, EndLine: sel.EndLine, Text: sel.Text}
	}
	return reminder.EditorNotice(editor)
}
