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
	"time"

	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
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
	locks       *fsext.FileLocks
}

// diskState captures the exact bytes on disk before the preview.
type diskState struct {
	exists  bool
	content []byte
}

var errFileChangedSincePlan = errors.New("file changed after the preview; read the file again before modifying it")

// matches reports whether the file still holds what the preview saw.
func (s diskState) matches(current []byte, exists bool) bool {
	if s.exists != exists {
		return false
	}
	return !exists || bytes.Equal(current, s.content)
}

// commit checks the preview, writes the file, then records the change.
func (c fileCommitter) commit(ctx context.Context, sessionID, path string, planned diskState, oldContent, newContent string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !planned.exists {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("failed to create parent directories: %w", err)
		}
	}
	err := c.locks.UpdateFile(ctx, path, 0o644, func(current []byte, exists bool) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !planned.matches(current, exists) {
			return nil, errFileChangedSincePlan
		}
		return []byte(newContent), nil
	})
	if err != nil {
		if errors.Is(err, errFileChangedSincePlan) {
			return err
		}
		return fmt.Errorf("failed to write file: %w", err)
	}
	c.record(ctx, sessionID, path, oldContent, newContent)
	return nil
}

type fileChangeRecorderKey struct{}

// WithFileChangeRecorder redirects only committed writes. In a worker the
// history service and its database stay in the parent process.
func WithFileChangeRecorder(ctx context.Context, record func(context.Context, FileChange)) context.Context {
	return context.WithValue(ctx, fileChangeRecorderKey{}, record)
}

// record tracks a completed write even if its history cannot be saved.
func (c fileCommitter) record(ctx context.Context, sessionID, path, oldContent, newContent string) {
	change := FileChange{Path: path, OldContent: oldContent, NewContent: newContent}
	if record, ok := ctx.Value(fileChangeRecorderKey{}).(func(context.Context, FileChange)); ok {
		record(context.WithoutCancel(ctx), change)
		return
	}
	if err := RecordFileChange(ctx, c.files, c.filetracker, sessionID, change); err != nil {
		slog.Warn("Failed to record committed change", "path", path, "error", err)
	}
}

// RecordFileChange updates the read tracker and file history from the exact
// contents observed at commit time. It never opens the named file.
func RecordFileChange(ctx context.Context, files history.Service, tracker filetracker.Service, sessionID string, change FileChange) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	path, oldContent, newContent := change.Path, change.OldContent, change.NewContent
	if tracker != nil && sessionID != "" {
		tracker.RecordRead(ctx, sessionID, path)
	}
	if files == nil || sessionID == "" {
		return nil
	}
	var previousErr error
	file, err := files.GetByPathAndSession(ctx, path, sessionID)
	if err != nil {
		if _, err := files.Create(ctx, sessionID, path, oldContent); err != nil {
			return fmt.Errorf("start file history: %w", err)
		}
	} else if file.Content != oldContent {
		// The file changed outside this session; keep what it held.
		if _, err := files.CreateVersion(ctx, sessionID, path, oldContent); err != nil {
			previousErr = fmt.Errorf("record previous file version: %w", err)
		}
	}
	if _, err := files.CreateVersion(ctx, sessionID, path, newContent); err != nil {
		return errors.Join(previousErr, fmt.Errorf("record file version: %w", err))
	}
	return previousErr
}

func (c fileCommitter) recordRead(ctx context.Context, sessionID, path string) {
	ctx = context.WithoutCancel(ctx)
	if c.filetracker != nil && sessionID != "" {
		c.filetracker.RecordRead(ctx, sessionID, path)
	}
}
