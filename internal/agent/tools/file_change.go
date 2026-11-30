package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// FileChange describes one file rewritten by a tool. Path is recorded as
// supplied by the tool and may be relative to its working directory.
type FileChange struct {
	Path       string
	OldContent string
	NewContent string
	Created    bool
}

// DecodeFileChanges returns nil for untracked tools, invalid metadata or
// missing paths. Write records the new content in its input, not its result.
func DecodeFileChanges(toolName, callInput, resultMetadata string) []FileChange {
	data := []byte(resultMetadata)
	var change FileChange
	switch toolName {
	case toolnames.Edit:
		in, ok := decodeInput[EditParams](callInput)
		var meta EditResponseMetadata
		if !ok || json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{in.FilePath, meta.OldContent, meta.NewContent, meta.Created}
	case toolnames.MultiEdit:
		in, ok := decodeInput[MultiEditParams](callInput)
		var meta MultiEditResponseMetadata
		if !ok || json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{in.FilePath, meta.OldContent, meta.NewContent, meta.Created}
	case toolnames.Write:
		in, ok := decodeInput[WriteParams](callInput)
		var meta WriteResponseMetadata
		if !ok || json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{in.FilePath, meta.OldContent, in.Content, meta.Created}
	case toolnames.LSPReplaceSymbol:
		var meta ReplaceSymbolResponseMetadata
		if json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{Path: meta.FilePath, OldContent: meta.OldContent, NewContent: meta.NewContent}
	case toolnames.LSPRename:
		var meta RenameResponseMetadata
		if json.Unmarshal(data, &meta) != nil {
			return nil
		}
		var changes []FileChange
		for _, f := range meta.Files {
			if f.Path != "" {
				changes = append(changes, FileChange{Path: f.Path, OldContent: f.OldContent, NewContent: f.NewContent})
			}
		}
		return changes
	default:
		return nil
	}
	if change.Path == "" {
		return nil
	}
	return []FileChange{change}
}

type fileCommitter struct {
	files       history.Service
	filetracker filetracker.Service
}

// diskState captures the exact bytes on disk before the preview.
type diskState struct {
	exists  bool
	content []byte
}

var errFileChangedSincePlan = errors.New("file changed after the preview; read the file again before modifying it")

func (s diskState) verify(path string) error {
	if !s.exists {
		// NOTE: Follow symlinks as planning does, so a link to a missing file
		// can be written through. A newly occupied path is stale regardless
		// of what it contains.
		_, err := os.Stat(path)
		switch {
		case os.IsNotExist(err):
			return nil
		case err != nil:
			return fmt.Errorf("failed to check file: %w", err)
		default:
			return errFileChangedSincePlan
		}
	}
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return errFileChangedSincePlan
	}
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}
	if !bytes.Equal(content, s.content) {
		return errFileChangedSincePlan
	}
	return nil
}

// commit checks the preview, writes the file, then records the change.
func (c fileCommitter) commit(ctx context.Context, sessionID, path string, planned diskState, oldContent, newContent string) error {
	if err := planned.verify(path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("failed to create parent directories: %w", err)
	}
	if err := os.WriteFile(path, []byte(newContent), 0o644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	c.record(ctx, sessionID, path, oldContent, newContent)
	return nil
}

// record tracks a completed write even if its history cannot be saved.
func (c fileCommitter) record(ctx context.Context, sessionID, path, oldContent, newContent string) {
	c.recordRead(ctx, sessionID, path)
	if c.files == nil || sessionID == "" {
		return
	}
	file, err := c.files.GetByPathAndSession(ctx, path, sessionID)
	if err != nil {
		if _, err := c.files.Create(ctx, sessionID, path, oldContent); err != nil {
			slog.Warn("Failed to start file history", "path", path, "error", err)
			return
		}
	} else if file.Content != oldContent {
		// The file changed outside this session; keep what it held.
		if _, err := c.files.CreateVersion(ctx, sessionID, path, oldContent); err != nil {
			slog.Warn("Failed to record file version", "path", path, "error", err)
		}
	}
	if _, err := c.files.CreateVersion(ctx, sessionID, path, newContent); err != nil {
		slog.Warn("Failed to record file version", "path", path, "error", err)
	}
}

func (c fileCommitter) recordRead(ctx context.Context, sessionID, path string) {
	if c.filetracker != nil && sessionID != "" {
		c.filetracker.RecordRead(ctx, sessionID, path)
	}
}
