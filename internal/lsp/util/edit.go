package util

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/NaturalSelect/angela/internal/fsext"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
)

// NOTE: A removed or moved file is distinct from an empty file.
type AppliedFile struct {
	Content string
	Exists  bool
}

type workspaceEditor struct {
	locks *fsext.FileLocks

	// NOTE: Only previews and checked edits track successive writes.
	preview bool
	before  map[string]string
	applied map[string]AppliedFile
}

func (e workspaceEditor) snapshot(path string) (string, bool) {
	if file, ok := e.applied[path]; ok {
		return file.Content, file.Exists
	}
	content, ok := e.before[path]
	return content, ok
}

func (e workspaceEditor) checkSnapshot(path string, current []byte, exists bool) error {
	expected, ok := e.snapshot(path)
	if ok != exists || expected != string(current) {
		return fmt.Errorf("file changed after the preview: %s", path)
	}
	return nil
}

func (e workspaceEditor) applyTextEdits(ctx context.Context, uri protocol.DocumentURI, edits []protocol.TextEdit, encoding powernap.OffsetEncoding) error {
	path, err := uri.Path()
	if err != nil {
		return fmt.Errorf("invalid URI: %w", err)
	}

	if e.preview {
		content, ok := e.snapshot(path)
		if !ok {
			// NOTE: Only files with a snapshot can contribute to history.
			return nil
		}
		next, err := editedText(content, edits, encoding)
		if err != nil {
			return err
		}
		e.applied[path] = AppliedFile{Content: next, Exists: true}
		return nil
	}

	var next string
	var changeErr error
	err = e.locks.UpdateFile(ctx, path, 0o644, func(content []byte, exists bool) ([]byte, error) {
		if e.applied != nil {
			changeErr = e.checkSnapshot(path, content, exists)
			if changeErr != nil {
				return nil, changeErr
			}
		}
		if !exists {
			changeErr = fmt.Errorf("failed to read file: %w", os.ErrNotExist)
			return nil, changeErr
		}
		next, changeErr = editedText(string(content), edits, encoding)
		return []byte(next), changeErr
	})
	if err != nil {
		if changeErr != nil {
			return changeErr
		}
		if errors.Is(err, fsext.ErrFileLockTimeout) || ctx.Err() != nil {
			return err
		}
		var readErr *fsext.ReadError
		if errors.As(err, &readErr) {
			return fmt.Errorf("failed to read file: %w", err)
		}
		return fmt.Errorf("failed to write file: %w", err)
	}

	if e.applied != nil {
		e.applied[path] = AppliedFile{Content: next, Exists: true}
	}
	return nil
}

func editedText(content string, edits []protocol.TextEdit, encoding powernap.OffsetEncoding) (string, error) {
	for i, edit := range edits {
		for j := i + 1; j < len(edits); j++ {
			if rangesOverlap(edit.Range, edits[j].Range) {
				return "", fmt.Errorf("overlapping edits detected between edit %d and %d", i, j)
			}
		}
	}

	// NOTE: Work backwards so earlier offsets still refer to the original text.
	ordered := slices.Clone(edits)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].Range.Start, ordered[j].Range.Start
		if a.Line != b.Line {
			return a.Line > b.Line
		}
		return a.Character > b.Character
	})
	lineEnding := "\n"
	if strings.Contains(content, "\r\n") {
		lineEnding = "\r\n"
	}
	lines := strings.Split(content, lineEnding)
	for _, edit := range ordered {
		next, err := applyTextEdit(lines, edit, encoding)
		if err != nil {
			return "", fmt.Errorf("failed to apply edit: %w", err)
		}
		lines = next
	}
	result := strings.Join(lines, lineEnding)
	if strings.HasSuffix(content, lineEnding) && !strings.HasSuffix(result, lineEnding) {
		result += lineEnding
	}
	return result, nil
}

func applyTextEdit(lines []string, edit protocol.TextEdit, encoding powernap.OffsetEncoding) ([]string, error) {
	startLine := int(edit.Range.Start.Line)
	endLine := int(edit.Range.End.Line)

	// Validate positions before accessing lines.
	if startLine < 0 || startLine >= len(lines) {
		return nil, fmt.Errorf("invalid start line: %d", startLine)
	}
	if endLine < 0 || endLine >= len(lines) {
		endLine = len(lines) - 1
	}

	// Create result slice with initial capacity
	result := make([]string, 0, len(lines))

	// Copy lines before edit
	result = append(result, lines[:startLine]...)

	// Get the prefix of the start line
	startLineContent := lines[startLine]
	startChar := CharacterToByteOffset(startLineContent, edit.Range.Start.Character, encoding)
	prefix := startLineContent[:startChar]

	// Get the suffix of the end line
	endLineContent := lines[endLine]
	endChar := CharacterToByteOffset(endLineContent, edit.Range.End.Character, encoding)
	suffix := endLineContent[endChar:]

	// Handle the edit
	if edit.NewText == "" {
		if prefix+suffix != "" {
			result = append(result, prefix+suffix)
		}
	} else {
		// Split new text into lines, being careful not to add extra newlines
		// newLines := strings.Split(strings.TrimRight(edit.NewText, "\n"), "\n")
		newLines := strings.Split(edit.NewText, "\n")

		if len(newLines) == 1 {
			// Single line change
			result = append(result, prefix+newLines[0]+suffix)
		} else {
			// Multi-line change
			result = append(result, prefix+newLines[0])
			result = append(result, newLines[1:len(newLines)-1]...)
			result = append(result, newLines[len(newLines)-1]+suffix)
		}
	}

	// Add remaining lines
	if endLine+1 < len(lines) {
		result = append(result, lines[endLine+1:]...)
	}

	return result, nil
}

func (e workspaceEditor) exists(path string) bool {
	if e.preview {
		_, ok := e.snapshot(path)
		return ok
	}
	_, err := os.Stat(path)
	return err == nil
}

// NOTE: Rename and recursive removal have no UpdateFile callback.
// Check their file operands immediately before the operation.
func (e workspaceEditor) checkResource(path string) error {
	if e.applied == nil {
		return nil
	}
	current, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return e.checkSnapshot(path, nil, false)
	}
	if err != nil {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return e.checkSnapshot(path, nil, false)
		}
		return fmt.Errorf("failed to read file: %w", err)
	}
	return e.checkSnapshot(path, current, true)
}

func (e workspaceEditor) createFile(ctx context.Context, path string) error {
	if e.applied == nil {
		return os.WriteFile(path, nil, 0o644)
	}
	return e.locks.UpdateFile(ctx, path, 0o644, func(current []byte, exists bool) ([]byte, error) {
		return nil, e.checkSnapshot(path, current, exists)
	})
}

func (e workspaceEditor) deleteFile(ctx context.Context, path string, recursive bool) error {
	if _, existed := e.snapshot(path); existed {
		// NOTE: RemoveFile skips the callback if the file disappeared.
		checked := false
		err := e.locks.RemoveFile(ctx, path, func(current []byte) error {
			checked = true
			return e.checkSnapshot(path, current, true)
		})
		if err != nil {
			return fmt.Errorf("failed to delete file: %w", err)
		}
		if !checked {
			return e.checkSnapshot(path, nil, false)
		}
		return nil
	}
	if err := e.checkResource(path); err != nil {
		return err
	}
	if recursive {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("failed to delete directory recursively: %w", err)
		}
	} else if err := os.Remove(path); err != nil {
		return fmt.Errorf("failed to delete file: %w", err)
	}
	return nil
}

func (e workspaceEditor) applyDocumentChange(ctx context.Context, change protocol.DocumentChange, encoding powernap.OffsetEncoding) error {
	if change.CreateFile != nil {
		path, err := change.CreateFile.URI.Path()
		if err != nil {
			return fmt.Errorf("invalid URI: %w", err)
		}

		opts := change.CreateFile.Options
		if opts != nil && !opts.Overwrite && opts.IgnoreIfExists && e.exists(path) {
			return nil
		}
		if !e.preview {
			if err := e.createFile(ctx, path); err != nil {
				return fmt.Errorf("failed to create file: %w", err)
			}
		}
		if e.applied != nil {
			e.applied[path] = AppliedFile{Exists: true}
		}
	}

	if change.DeleteFile != nil {
		path, err := change.DeleteFile.URI.Path()
		if err != nil {
			return fmt.Errorf("invalid URI: %w", err)
		}

		if !e.preview {
			recursive := change.DeleteFile.Options != nil && change.DeleteFile.Options.Recursive
			if err := e.deleteFile(ctx, path, recursive); err != nil {
				return err
			}
		}
		if e.applied != nil {
			e.applied[path] = AppliedFile{}
		}
	}

	if change.RenameFile != nil {
		var newPath, oldPath string
		var err error

		oldPath, err = change.RenameFile.OldURI.Path()
		if err != nil {
			return err
		}

		newPath, err = change.RenameFile.NewURI.Path()
		if err != nil {
			return err
		}

		opts := change.RenameFile.Options
		if opts != nil && !opts.Overwrite && e.exists(newPath) {
			return fmt.Errorf("target file already exists and overwrite is not allowed: %s", newPath)
		}
		if !e.preview {
			if err := e.checkResource(oldPath); err != nil {
				return err
			}
			if err := e.checkResource(newPath); err != nil {
				return err
			}
			if err := os.Rename(oldPath, newPath); err != nil {
				return fmt.Errorf("failed to rename file: %w", err)
			}
		}
		if e.applied != nil {
			content, ok := e.snapshot(oldPath)
			e.applied[oldPath] = AppliedFile{}
			e.applied[newPath] = AppliedFile{Content: content, Exists: ok}
		}
	}

	if change.TextDocumentEdit != nil {
		textEdits := make([]protocol.TextEdit, len(change.TextDocumentEdit.Edits))
		for i, edit := range change.TextDocumentEdit.Edits {
			var err error
			textEdits[i], err = edit.AsTextEdit()
			if err != nil {
				return fmt.Errorf("invalid edit type: %w", err)
			}
		}
		return e.applyTextEdits(ctx, change.TextDocumentEdit.TextDocument.URI, textEdits, encoding)
	}

	return nil
}

// CharacterToByteOffset converts an LSP character position to a byte offset
// in line. Positions beyond the end of the line map to its length.
func CharacterToByteOffset(line string, character uint32, encoding powernap.OffsetEncoding) int {
	switch encoding {
	case powernap.UTF8:
		return int(min(uint64(character), uint64(len(line))))
	case powernap.UTF16:
		return powernap.PositionToByteOffset(line, character)
	default:
		return utf32ToByteOffset(line, character)
	}
}

// utf32ToByteOffset converts a UTF-32 codepoint offset to a byte offset.
func utf32ToByteOffset(lineText string, codepointOffset uint32) int {
	if codepointOffset == 0 {
		return 0
	}

	var codepointCount uint32
	for byteOffset := range lineText {
		if codepointCount >= codepointOffset {
			return byteOffset
		}
		codepointCount++
	}
	return len(lineText)
}

// ApplyWorkspaceEdit applies the given WorkspaceEdit to the filesystem.
// The encoding parameter specifies the position encoding used by the LSP server
// (UTF8, UTF16, or UTF32). This affects how character offsets are interpreted.
func ApplyWorkspaceEdit(ctx context.Context, locks *fsext.FileLocks, edit protocol.WorkspaceEdit, encoding powernap.OffsetEncoding) error {
	return workspaceEditor{locks: locks}.apply(ctx, edit, encoding)
}

// NOTE: Return successful writes even on failure so Undo can restore them.
func ApplyWorkspaceEditChecked(ctx context.Context, locks *fsext.FileLocks, before map[string]string, edit protocol.WorkspaceEdit, encoding powernap.OffsetEncoding) (map[string]AppliedFile, error) {
	editor := workspaceEditor{locks: locks, before: before, applied: make(map[string]AppliedFile)}
	err := editor.apply(ctx, edit, encoding)
	return editor.applied, err
}

// NOTE: Preview uses the same operation order without touching disk.
func PreviewWorkspaceEdit(ctx context.Context, before map[string]string, edit protocol.WorkspaceEdit, encoding powernap.OffsetEncoding) (map[string]string, error) {
	after := make(map[string]string, len(before))
	maps.Copy(after, before)
	editor := workspaceEditor{preview: true, before: before, applied: make(map[string]AppliedFile)}
	err := editor.apply(ctx, edit, encoding)
	for path, file := range editor.applied {
		if file.Exists {
			after[path] = file.Content
		} else {
			delete(after, path)
		}
	}
	return after, err
}

func (e workspaceEditor) apply(ctx context.Context, edit protocol.WorkspaceEdit, encoding powernap.OffsetEncoding) error {
	for uri, textEdits := range edit.Changes {
		if err := e.applyTextEdits(ctx, uri, textEdits, encoding); err != nil {
			return fmt.Errorf("failed to apply text edits: %w", err)
		}
	}

	for _, change := range edit.DocumentChanges {
		if err := e.applyDocumentChange(ctx, change, encoding); err != nil {
			return fmt.Errorf("failed to apply document change: %w", err)
		}
	}

	return nil
}

// rangesOverlap checks if two LSP ranges overlap.
// Per the LSP specification, ranges are half-open intervals [start, end),
// so adjacent ranges where one's end equals another's start do NOT overlap.
// See https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#range
func rangesOverlap(r1, r2 protocol.Range) bool {
	if r1.Start.Line > r2.End.Line || r2.Start.Line > r1.End.Line {
		return false
	}
	if r1.Start.Line == r2.End.Line && r1.Start.Character >= r2.End.Character {
		return false
	}
	if r2.Start.Line == r1.End.Line && r2.Start.Character >= r1.End.Character {
		return false
	}
	return true
}
