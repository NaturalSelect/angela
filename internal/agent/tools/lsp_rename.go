package tools

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"

	"charm.land/fantasy"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"

	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/lsp"
	lsputil "github.com/NaturalSelect/angela/internal/lsp/util"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

type RenameParams struct {
	Symbol  string `json:"symbol" description:"The symbol name to rename"`
	NewName string `json:"new_name" description:"The new name for the symbol"`
	Path    string `json:"path,omitempty" description:"The directory to search in. Defaults to the current working directory."`
}

// RenamePermissionsParams names the symbol change for the permission
// dialog. A rename rewrites every file holding a reference, so what the
// user needs to approve is the symbol going from one name to the other,
// not a diff of each file it touches.
type RenamePermissionsParams struct {
	Symbol  string `json:"symbol"`
	NewName string `json:"new_name"`
}

// RenameResponseMetadata records each renamed file's content before and
// after the edit, so a later undo can restore it without re-deriving
// the edit from the language server.
type RenameResponseMetadata struct {
	Files []RenamedFile `json:"files"`
}

type RenamedFile struct {
	Path       string `json:"path"`
	OldContent string `json:"old_content"`
	NewContent string `json:"new_content"`
}

//go:embed lsp_rename.md
var renameDescription string

type renameTool struct {
	fantasy.AgentTool

	lspManager  *lsp.Manager
	files       history.Service
	filetracker filetracker.Service
	locks       *fsext.FileLocks
}

func NewRenameTool(
	lspManager *lsp.Manager,
	files history.Service,
	filetracker filetracker.Service,
	locks *fsext.FileLocks,
) fantasy.AgentTool {
	t := &renameTool{
		lspManager:  lspManager,
		files:       files,
		filetracker: filetracker,
		locks:       locks,
	}
	t.AgentTool = NewTool(toolnames.LSPRename, renameDescription, t.run)
	return t
}

func (t *renameTool) run(ctx context.Context, params RenameParams, call fantasy.ToolCall) Result {
	plan := t.plan(ctx, params)
	if plan.Response != nil {
		return *plan.Response
	}
	return plan.Apply(ctx)
}

func (t *renameTool) Plan(ctx context.Context, call fantasy.ToolCall) (Plan, error) {
	params, ok := decodeInput[RenameParams](call.Input)
	if !ok {
		return settled(Fail(fmt.Sprintf("invalid input for %s", toolnames.LSPRename))), nil
	}
	return t.plan(ctx, params), nil
}

// plan asks the language server what the rename would touch. That
// answer is a proposal, not a write: nothing reaches disk until Apply.
func (t *renameTool) plan(ctx context.Context, params RenameParams) Plan {
	if params.Symbol == "" {
		return settled(Fail("symbol is required"))
	}
	if params.NewName == "" {
		return settled(Fail("new_name is required"))
	}

	workingDir := cmp.Or(params.Path, ".")
	resolved, err := resolveSymbol(ctx, t.lspManager, params.Symbol, workingDir)
	if err != nil {
		return settled(Failf("Symbol '%s' not found", params.Symbol))
	}

	edit, err := resolved.client.Rename(ctx, resolved.path, resolved.line, resolved.char, params.NewName)
	if err != nil {
		slog.Error("Failed to rename symbol", "error", err, "symbol", params.Symbol)
		return settled(Failf("rename failed: %s", err))
	}
	if edit == nil {
		return settled(Ok(fmt.Sprintf("No rename edits generated for symbol '%s'", params.Symbol)))
	}

	return t.planEdit(params, edit, resolved.client.GetOffsetEncoding())
}

func (t *renameTool) planEdit(params RenameParams, edit *protocol.WorkspaceEdit, encoding powernap.OffsetEncoding) Plan {
	// NOTE: Undo can restore text, but not a change in file existence.
	for _, change := range edit.DocumentChanges {
		if change.TextDocumentEdit == nil {
			return settled(Fail("symbol rename supports only text edits; the language server requested a file creation, deletion or move"))
		}
	}
	affectedFiles := collectAffectedFiles(edit)
	before := t.readAll(affectedFiles)

	return Plan{
		Preview: permission.Preview{
			Description: fmt.Sprintf("Rename '%s' to '%s'", params.Symbol, params.NewName),
			Params: RenamePermissionsParams{
				Symbol:  params.Symbol,
				NewName: params.NewName,
			},
		},
		Apply: func(ctx context.Context) Result {
			result := t.applyRename(ctx, affectedFiles, before, *edit, encoding)
			if result.resp.IsError {
				return result
			}

			var b strings.Builder
			fmt.Fprintf(&b, "Renamed '%s' to '%s' in %d file(s):\n\n", params.Symbol, params.NewName, len(affectedFiles))
			for _, f := range affectedFiles {
				fmt.Fprintf(&b, "  %s\n", f)
			}

			text := b.String()
			if len(affectedFiles) > 0 {
				text += "\n" + getDiagnostics(affectedFiles[0], t.lspManager)
			}
			result.resp.Content = text
			return result
		},
	}
}

func (t *renameTool) applyRename(ctx context.Context, paths []string, before map[string]string, edit protocol.WorkspaceEdit, encoding powernap.OffsetEncoding) Result {
	if err := ctx.Err(); err != nil {
		return FailErr("rename canceled", err)
	}
	// NOTE: Reject the whole proposal if approval outlived its ranges.
	// Each locked write still checks its own snapshot for later changes.
	if !maps.Equal(before, t.readAll(paths)) {
		return FailErr("failed to apply rename edits", errFileChangedSincePlan)
	}
	limits, limited := ctx.Value(fileChangeLimitsKey{}).(FileChangeLimits)
	if limited {
		preview, err := lsputil.PreviewWorkspaceEdit(ctx, before, edit, encoding)
		if err != nil {
			return FailErr("failed to preview rename edits", err)
		}
		if err := limits.checkRename(paths, before, preview); err != nil {
			return FailErr("failed to apply rename edits", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return FailErr("rename canceled", err)
	}

	applied, err := lsputil.ApplyWorkspaceEditChecked(context.WithoutCancel(ctx), t.locks, before, edit, encoding)
	if err != nil && len(applied) == 0 {
		return FailErr("failed to apply rename edits", err)
	}

	// NOTE: A later conflict must not hide earlier writes from Undo.
	renamed := t.recordRename(ctx, GetSessionFromContext(ctx), paths, before, applied)
	notifyLSPs(ctx, t.lspManager, "")
	result := Ok("")
	if err != nil {
		result = FailErr("rename partially applied", err)
	}
	if err != nil && limited {
		// NOTE: Intermediate versions may exceed the final transfer budget.
		after := make(map[string]string, len(renamed))
		for _, file := range renamed {
			after[file.Path] = file.NewContent
		}
		if checkErr := limits.checkRename(paths, before, after); checkErr != nil {
			result = Halt(result.resp.Content + "; cannot transfer partial rename for undo: " + checkErr.Error())
			result.resp.Metadata = MissingFileChangeMetadata
			return result.MarkCommitted()
		}
	}
	return result.WithMetadata(RenameResponseMetadata{Files: renamed}).MarkCommitted()
}

func (limits FileChangeLimits) checkRename(paths []string, before, after map[string]string) error {
	// NOTE: Count the encoded files incrementally so an oversized rename
	// never needs to allocate the whole response to discover it won't fit.
	remaining := limits.MetadataBytes
	index := 0
	for _, path := range paths {
		oldContent, existed := before[path]
		newContent, exists := after[path]
		if !existed || !exists {
			continue
		}
		change := FileChange{Path: path, OldContent: oldContent, NewContent: newContent}
		if err := limits.Check(change, index); err != nil {
			return err
		}
		encoded, err := json.Marshal(RenamedFile{Path: path, OldContent: oldContent, NewContent: newContent})
		if err != nil {
			return err
		}
		if index > 0 {
			remaining -= len(",")
		}
		remaining -= len(encoded)
		if remaining < 0 {
			return errFileChangeMetadataSize
		}
		index++
	}
	var envelope RenameResponseMetadata
	if index > 0 {
		envelope.Files = []RenamedFile{}
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if len(encoded) > remaining {
		return errFileChangeMetadataSize
	}
	return nil
}

// readAll snapshots the files a rename is about to rewrite, so both
// sides of the change can be recorded once it lands.
func (t *renameTool) readAll(paths []string) map[string]string {
	before := make(map[string]string, len(paths))
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			slog.Warn("Failed to read file for version tracking", "path", path, "error", err)
			continue
		}
		before[path] = string(content)
	}
	return before
}

func (t *renameTool) recordRename(ctx context.Context, sessionID string, paths []string, before map[string]string, applied map[string]lsputil.AppliedFile) []RenamedFile {
	if sessionID == "" {
		return nil
	}
	c := fileCommitter{t.files, t.filetracker, t.locks}
	var renamed []RenamedFile
	for _, path := range paths {
		file, written := applied[path]
		if !written {
			continue
		}
		oldContent := before[path]
		c.record(ctx, sessionID, path, oldContent, file.Content)
		renamed = append(renamed, RenamedFile{Path: path, OldContent: oldContent, NewContent: file.Content})
	}
	return renamed
}
