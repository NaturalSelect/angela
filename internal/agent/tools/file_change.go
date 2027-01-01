package tools

import (
	"bytes"
	"cmp"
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

func RecordsFileChanges(name string) bool {
	switch name {
	case toolnames.Edit, toolnames.MultiEdit, toolnames.Write, toolnames.LSPReplaceSymbol, toolnames.LSPRename:
		return true
	}
	return false
}

// NOTE: A lost result after a confirmed write must prevent Undo from
// discarding the turn.
const MissingFileChangeMetadata = `{"file_changes_unavailable":true}`

type rewrittenInputKey struct{}

func WithRewrittenInput(ctx context.Context) context.Context {
	return context.WithValue(ctx, rewrittenInputKey{}, true)
}

// NOTE: The saved call is the model's request, not necessarily what ran.
func DecodeFileChanges(toolName, callInput, resultMetadata string) []FileChange {
	if resultMetadata == MissingFileChangeMetadata {
		return nil
	}
	data := []byte(resultMetadata)
	var change FileChange
	switch toolName {
	case toolnames.Edit, toolnames.MultiEdit, toolnames.Write:
		var meta struct {
			WriteResponseMetadata
			Hook struct {
				InputRewrite bool `json:"input_rewrite"`
			} `json:"hook"`
		}
		if json.Unmarshal(data, &meta) != nil {
			return nil
		}
		// NOTE: Older sessions omitted the path. Never guess it for a
		// rewritten call, or mistake hook-only metadata for a write.
		legacy := meta.FilePath == ""
		hasEdit := meta.Created || meta.OldContent != "" || meta.NewContent != nil || meta.Diff != ""
		if legacy && (meta.Hook.InputRewrite || !hasEdit) {
			return nil
		}
		change = FileChange{Path: meta.FilePath, OldContent: meta.OldContent, Created: meta.Created}
		if meta.NewContent != nil {
			change.NewContent = *meta.NewContent
		}
		useWriteInput := toolName == toolnames.Write && (legacy || meta.NewContent == nil)
		if legacy || useWriteInput {
			in, ok := decodeInput[WriteParams](callInput)
			if !ok {
				return nil
			}
			change.Path = cmp.Or(change.Path, in.FilePath)
			if useWriteInput {
				change.NewContent = in.Content
			}
		}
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

var (
	errFileChangedSincePlan   = errors.New("file changed after the preview; read the file again before modifying it")
	errFileChangeMetadataSize = errors.New("file change metadata exceeds the sandbox transfer limit")
)

// matches reports whether the file still holds what the preview saw.
func (s diskState) matches(current []byte, exists bool) bool {
	if s.exists != exists {
		return false
	}
	return !exists || bytes.Equal(current, s.content)
}

// NOTE: Check both transfers before writing, but run diagnostics afterwards.
func (c fileCommitter) apply(ctx context.Context, sessionID string, planned diskState, change FileChange, metadata any, report func() string) Result {
	if err := ctx.Err(); err != nil {
		return Fail(err.Error())
	}
	limits, limited := ctx.Value(fileChangeLimitsKey{}).(FileChangeLimits)
	if limited {
		if err := limits.Check(change, 0); err != nil {
			return Fail(err.Error())
		}
	}
	result := Ok("").WithMetadata(metadata)
	if limited && len(result.resp.Metadata) > limits.MetadataBytes {
		return Fail(errFileChangeMetadataSize.Error())
	}
	if err := c.commit(ctx, sessionID, change.Path, planned, change.OldContent, change.NewContent); err != nil {
		return Fail(err.Error())
	}
	result.resp.Content = report()
	return result.MarkCommitted()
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

type fileChangeLimitsKey struct{}

// NOTE: Each history transfer has its own sequence number and size limit.
// All files in the result share a single metadata allowance.
type FileChangeLimits struct {
	Check         func(change FileChange, index int) error
	MetadataBytes int
}

func WithFileChangeLimits(ctx context.Context, limits FileChangeLimits) context.Context {
	return context.WithValue(ctx, fileChangeLimitsKey{}, limits)
}

// NOTE: Wrappers add their fields after it is too late to reject the edit.
func ReserveFileChangeMetadata(ctx context.Context, n int) context.Context {
	limits, ok := ctx.Value(fileChangeLimitsKey{}).(FileChangeLimits)
	if !ok {
		return ctx
	}
	limits.MetadataBytes -= n
	return WithFileChangeLimits(ctx, limits)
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
