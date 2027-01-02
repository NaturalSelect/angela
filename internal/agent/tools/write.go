package tools

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/diff"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/toolnames"

	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/permission"
)

//go:embed write.md
var writeDescription string

type WriteParams struct {
	FilePath string `json:"file_path" description:"The path to the file to write"`
	Content  string `json:"content" description:"The content to write to the file"`
}

type WritePermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

// DiffPreview lets the permission package offer this write to an
// external code editor for review, without importing this package.
func (p WritePermissionsParams) DiffPreview() (filePath, oldContent, newContent string) {
	return p.FilePath, p.OldContent, p.NewContent
}

type WriteResponseMetadata struct {
	FilePath   string  `json:"file_path,omitempty"`
	NewContent *string `json:"new_content,omitempty"`
	Diff       string  `json:"diff"`
	Additions  int     `json:"additions"`
	Removals   int     `json:"removals"`
	OldContent string  `json:"old_content,omitempty"`
	// Created reports whether the write created FilePath rather than
	// overwriting it, so a later undo knows to delete it instead of
	// restoring OldContent (which is empty either way).
	Created bool `json:"created,omitempty"`
}

type writeTool struct {
	fantasy.AgentTool

	lspManager  *lsp.Manager
	files       history.Service
	filetracker filetracker.Service
	locks       *fsext.FileLocks
	workingDir  string
}

func NewWriteTool(
	lspManager *lsp.Manager,
	files history.Service,
	filetracker filetracker.Service,
	locks *fsext.FileLocks,
	workingDir string,
) fantasy.AgentTool {
	t := &writeTool{
		lspManager:  lspManager,
		files:       files,
		filetracker: filetracker,
		locks:       locks,
		workingDir:  workingDir,
	}
	t.AgentTool = NewTool(toolnames.Write, writeDescription, t.run)
	return t
}

func (t *writeTool) run(ctx context.Context, params WriteParams, call fantasy.ToolCall) Result {
	plan := t.plan(ctx, params)
	if plan.Response != nil {
		return *plan.Response
	}
	return plan.Apply(ctx)
}

func (t *writeTool) Plan(ctx context.Context, call fantasy.ToolCall) (Plan, error) {
	params, ok := decodeInput[WriteParams](call.Input)
	if !ok {
		return settled(Fail(fmt.Sprintf("invalid input for %s", toolnames.Write))), nil
	}
	return t.plan(ctx, params), nil
}

// plan reads what the write would replace and works out the diff,
// without creating anything. Nothing here touches the file being
// written, so a refused write leaves the disk as it found it.
func (t *writeTool) plan(ctx context.Context, params WriteParams) Plan {
	if params.FilePath == "" {
		return settled(Fail("file_path is required"))
	}

	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return settled(Fail("session_id is required"))
	}

	filePath := filepathext.SmartJoin(t.workingDir, params.FilePath)

	var planned diskState
	oldContent := ""
	fileInfo, err := os.Stat(filePath)
	switch {
	case err == nil:
		if fileInfo.IsDir() {
			return settled(Fail(fmt.Sprintf("Path is a directory, not a file: %s", filePath)))
		}

		modTime := fileInfo.ModTime().Truncate(time.Second)
		lastRead := t.filetracker.LastReadTime(ctx, sessionID, filePath)
		if modTime.After(lastRead) {
			return settled(Fail(fmt.Sprintf("File %s has been modified since it was last read.\nLast modification: %s\nLast read: %s\n\nPlease read the file again before modifying it.",
				filePath, modTime.Format(time.RFC3339), lastRead.Format(time.RFC3339))))
		}

		oldBytes, err := os.ReadFile(filePath)
		if err != nil {
			return settled(FailErr("failed to read file", err))
		}
		planned = diskState{exists: true, content: oldBytes}
		oldContent = string(oldBytes)
		if oldContent == params.Content {
			return settled(Fail(fmt.Sprintf("File %s already contains the exact content. No changes made.", filePath)))
		}
	case !os.IsNotExist(err):
		return settled(FailErr("error checking file", err))
	}

	unified, additions, removals := diff.GenerateDiff(
		oldContent,
		params.Content,
		strings.TrimPrefix(filePath, t.workingDir),
	)
	metadata := WriteResponseMetadata{
		Diff:       unified,
		Additions:  additions,
		Removals:   removals,
		OldContent: oldContent,
		Created:    !planned.exists,
	}

	return Plan{
		Preview: permission.Preview{
			Description: fmt.Sprintf("Create file %s", filePath),
			Params: WritePermissionsParams{
				FilePath:   filePath,
				OldContent: oldContent,
				NewContent: params.Content,
			},
		},
		Refusal: metadata,
		Apply: func(ctx context.Context) Result {
			return t.apply(ctx, params, filePath, sessionID, planned, metadata)
		},
	}
}

func (t *writeTool) apply(
	ctx context.Context,
	params WriteParams,
	filePath, sessionID string,
	planned diskState,
	metadata WriteResponseMetadata,
) Result {
	c := fileCommitter{t.files, t.filetracker, t.locks}
	metadata.FilePath = filePath
	// NOTE: Only rewritten writes lack the effective content in the saved call.
	if ctx.Value(rewrittenInputKey{}) != nil {
		metadata.NewContent = &params.Content
	}
	change := FileChange{Path: filePath, OldContent: metadata.OldContent, NewContent: params.Content, Created: metadata.Created}
	return c.apply(ctx, sessionID, planned, change, metadata, func() string {
		notifyLSPs(ctx, t.lspManager, params.FilePath)
		result := fmt.Sprintf("<result>\nFile successfully written: %s\n</result>", filePath)
		return result + getDiagnostics(filePath, t.lspManager)
	})
}
