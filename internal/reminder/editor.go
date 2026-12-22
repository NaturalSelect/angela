package reminder

import (
	_ "embed"
	"slices"
	"strings"
	"text/template"
)

const (
	// maxSelectionLines and maxSelectionRunes cap how much of a selection
	// reaches the model, whichever is hit first. The model can read the
	// file for the rest, and the notice repeats whenever the editor
	// state changes.
	maxSelectionLines = 50
	maxSelectionRunes = 2000

	// NOTE: The heading also identifies context in saved conversations.
	editorNoticeHeading = "The user's VS Code editor as of the message that follows:"
)

//go:embed templates/vscode_context.md.tpl
var editorContextTemplate string

var editorContextTmpl = template.Must(template.New("vscode_context").Parse(editorContextTemplate))

// EditorContext is what the user's VS Code window shows. Paths are written
// the way the model should see them.
type EditorContext struct {
	ActiveFile string
	// Selection is nil while the editor holds a bare cursor.
	Selection *EditorSelection
	// RecentFiles lists the files that were active, newest first.
	RecentFiles []string
}

// EditorSelection is the text selected in the active file.
type EditorSelection struct {
	// StartLine and EndLine are 1-based and inclusive.
	StartLine, EndLine int
	Text               string
}

type editorNoticeView struct {
	Heading     string
	ActiveFile  string
	RecentFiles []string
	Selection   *selectionView
}

type selectionView struct {
	StartLine, EndLine int
	Text               string
	Fence              string
	Truncated          bool
}

// NOTE: Render at submission so the queue never holds an unbounded selection.
func EditorNotice(editor EditorContext) string {
	if editor.ActiveFile == "" {
		return ""
	}
	var out strings.Builder
	if err := editorContextTmpl.Execute(&out, newEditorNoticeView(editor)); err != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

func PersistedPromptContext(persisted string) (string, bool) {
	if !IsWrapped(persisted) {
		return "", false
	}
	text := strings.TrimSpace(persisted)
	text = strings.TrimPrefix(text, "<"+Tag+">")
	text = strings.TrimSuffix(text, "</"+Tag+">")
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, editorNoticeHeading) {
		return "", false
	}
	return text, true
}

func newEditorNoticeView(editor EditorContext) editorNoticeView {
	// File names and the selected text come from the user's repository,
	// which cannot be trusted to stay inside the reminder block.
	recent := slices.DeleteFunc(slices.Clone(editor.RecentFiles), func(file string) bool {
		return file == editor.ActiveFile
	})
	view := editorNoticeView{
		Heading:     editorNoticeHeading,
		ActiveFile:  Escape(editor.ActiveFile),
		RecentFiles: escapeAll(recent),
	}
	if editor.Selection != nil {
		view.Selection = newSelectionView(*editor.Selection)
	}
	return view
}

func newSelectionView(sel EditorSelection) *selectionView {
	// NOTE: Submission runs on the input loop, so scan only what we can show.
	text := strings.TrimSuffix(sel.Text, "\n")
	truncated := false
	lines, runes := 1, 0
	for i, r := range text {
		if r == '\n' {
			lines++
		}
		if lines > maxSelectionLines || runes == maxSelectionRunes {
			text = text[:i]
			truncated = true
			break
		}
		runes++
	}
	text = Escape(text)
	return &selectionView{
		StartLine: sel.StartLine,
		EndLine:   sel.EndLine,
		Text:      text,
		Fence:     fenceFor(text),
		Truncated: truncated,
	}
}

// fenceFor returns a code fence longer than any run of backticks in text,
// so the text cannot close the block early.
func fenceFor(text string) string {
	longest, run := 0, 0
	for _, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}
