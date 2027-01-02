package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/fantasy"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/toolnames"
)

func renameTextChange(path string, end uint32, replacement string) protocol.DocumentChange {
	return protocol.DocumentChange{TextDocumentEdit: &protocol.TextDocumentEdit{
		TextDocument: protocol.OptionalVersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: protocol.URIFromPath(path)},
		},
		Edits: []protocol.Or_TextDocumentEdit_edits_Elem{{Value: protocol.TextEdit{
			Range:   protocol.Range{End: protocol.Position{Character: end}},
			NewText: replacement,
		}}},
	}}
}

// TestRenameRecordsBothSides pins the fix for a rename that only ever
// stored the pre-edit content: with one side missing, restoring a file
// from history brought back the text the rename had replaced.
func TestRenameRecordsBothSides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	first := filepath.Join(dir, "a.go")
	second := filepath.Join(dir, "b.go")
	require.NoError(t, os.WriteFile(first, []byte("old one\n"), 0o644))
	require.NoError(t, os.WriteFile(second, []byte("old two\n"), 0o644))

	files, recorded := newRecordingHistoryService(t, "", true)
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	tool := NewRenameTool(nil, files, tracker, nil).(*renameTool)

	paths := []string{first, second}
	before := tool.readAll(paths)
	require.Equal(t, map[string]string{first: "old one\n", second: "old two\n"}, before)

	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	ctx = WithFileChangeRecorder(ctx, func(ctx context.Context, change FileChange) {
		// NOTE: The user saves after our writes but before history is recorded.
		if change.Path == first {
			require.NoError(t, os.WriteFile(second, []byte("new two\nuser edit\n"), 0o644))
		}
		require.NoError(t, RecordFileChange(ctx, files, tracker, "session", change))
	})
	edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{
		renameTextChange(first, 3, "new"),
		renameTextChange(second, 3, "new"),
	}}
	resp := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(ctx).Response()
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, []FileChange{
		{Path: first, OldContent: "old one\n", NewContent: "new one\n"},
		{Path: second, OldContent: "old two\n", NewContent: "new two\n"},
	}, DecodeFileChanges(toolnames.LSPRename, "", resp.Metadata))
	require.Equal(t, "new two\nuser edit\n", tool.readAll(paths)[second])

	require.Equal(t,
		[]string{"old one\n", "new one\n", "old two\n", "new two\n"},
		*recorded,
		"every renamed file leaves both of its sides in history")
	require.Equal(t, paths, *reads)
}

func TestRenameChecksAllTransfersBeforeWriting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first := filepath.Join(dir, "first.go")
	second := filepath.Join(dir, "second.go")
	paths := []string{first, second}
	for _, path := range paths {
		require.NoError(t, os.WriteFile(path, []byte("old\r\n"), 0o600))
	}
	tool := NewRenameTool(nil, nil, nil, nil).(*renameTool)
	before := tool.readAll(paths)
	replace := protocol.TextEdit{Range: protocol.Range{End: protocol.Position{Character: 3}}, NewText: "<>&"}
	edit := protocol.WorkspaceEdit{
		Changes: map[protocol.DocumentURI][]protocol.TextEdit{protocol.URIFromPath(first): {replace}},
		DocumentChanges: []protocol.DocumentChange{{TextDocumentEdit: &protocol.TextDocumentEdit{
			TextDocument: protocol.OptionalVersionedTextDocumentIdentifier{
				TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: protocol.URIFromPath(second)},
			},
			Edits: []protocol.Or_TextDocumentEdit_edits_Elem{{Value: replace}},
		}}},
	}
	metadata := RenameResponseMetadata{Files: []RenamedFile{
		{Path: first, OldContent: "old\r\n", NewContent: "<>&\r\n"},
		{Path: second, OldContent: "old\r\n", NewContent: "<>&\r\n"},
	}}
	encoded, err := json.Marshal(metadata)
	require.NoError(t, err)
	tooLarge := errors.New("second history transfer too large")
	for _, tc := range []struct {
		budget     int
		historyErr error
		wantErr    error
	}{
		{len(encoded), tooLarge, tooLarge},
		{len(encoded) - 1, nil, errFileChangeMetadataSize},
		{len(encoded), nil, nil},
	} {
		var checked []string
		ctx := WithFileChangeLimits(t.Context(), FileChangeLimits{
			MetadataBytes: tc.budget,
			Check: func(change FileChange, index int) error {
				require.Equal(t, len(checked), index)
				checked = append(checked, change.Path)
				require.Equal(t, "old\r\n", change.OldContent)
				require.Equal(t, "<>&\r\n", change.NewContent)
				if index == 1 {
					return tc.historyErr
				}
				return nil
			},
		})
		resp := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(ctx).Response()
		require.Equal(t, tc.wantErr != nil, resp.IsError, resp.Content)
		require.Equal(t, paths, checked)
		if tc.wantErr != nil {
			require.Contains(t, resp.Content, tc.wantErr.Error())
			require.Equal(t, before, tool.readAll(paths))
		}
	}
	require.Equal(t, map[string]string{first: "<>&\r\n", second: "<>&\r\n"}, tool.readAll(paths))
}

func TestRenameRejectsChangesDuringApproval(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	for _, path := range []string{first, second} {
		require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o600))
	}
	files, recorded := newRecordingHistoryService(t, "", true)
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	tool := NewRenameTool(nil, files, tracker, nil).(*renameTool)
	edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{
		renameTextChange(first, 3, "new"), renameTextChange(second, 3, "new"),
	}}
	plan := tool.planEdit(RenameParams{Symbol: "old", NewName: "new"}, &edit, powernap.UTF16)
	require.Nil(t, plan.Response)
	require.NoError(t, os.WriteFile(second, []byte("user edit\nold\n"), 0o600))
	ctx := context.WithValue(t.Context(), SessionIDContextKey, t.Name())
	result := plan.Apply(ctx)
	require.True(t, result.Response().IsError)
	require.Contains(t, result.Response().Content, "file changed")
	require.False(t, result.committed)
	require.Empty(t, *recorded)
	require.Empty(t, *reads)
	require.Equal(t, map[string]string{first: "old\n", second: "user edit\nold\n"}, tool.readAll([]string{first, second}))
}

func TestRenameRejectsChangesDuringPreflight(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "example.go")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o600))
	files, recorded := newRecordingHistoryService(t, "", true)
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	tool := NewRenameTool(nil, files, tracker, nil).(*renameTool)
	edit := protocol.WorkspaceEdit{Changes: map[protocol.DocumentURI][]protocol.TextEdit{
		protocol.URIFromPath(path): {{Range: protocol.Range{End: protocol.Position{Character: 3}}, NewText: "new"}},
	}}
	predicted, err := json.Marshal(RenameResponseMetadata{Files: []RenamedFile{
		{Path: path, OldContent: "old\n", NewContent: "new\n"},
	}})
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	ctx = WithFileChangeLimits(ctx, FileChangeLimits{
		MetadataBytes: len(predicted),
		Check: func(change FileChange, index int) error {
			return os.WriteFile(path, []byte("old\nuser edit\n"), 0o600)
		},
	})
	result := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(ctx)
	resp := result.Response()
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "file changed")
	require.False(t, result.committed)
	require.Empty(t, resp.Metadata)
	require.Empty(t, *recorded)
	require.Empty(t, *reads)
	require.Equal(t, "old\nuser edit\n", tool.readAll([]string{path})[path])
}

func TestRenameKeepsUndoOnLaterConflict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second, third := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go"), filepath.Join(dir, "c.go")
	paths := []string{first, second, third}
	for _, path := range paths {
		require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o600))
	}
	files, recorded := newRecordingHistoryService(t, "", true)
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	tool := NewRenameTool(nil, files, tracker, nil).(*renameTool)
	edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{
		renameTextChange(first, 3, "new"),
		renameTextChange(second, 3, "new"),
		renameTextChange(third, 3, "new"),
	}}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	ctx = WithFileChangeLimits(ctx, FileChangeLimits{
		MetadataBytes: 1 << 20,
		Check: func(change FileChange, index int) error {
			if change.Path == second {
				return os.WriteFile(second, []byte("old\nuser edit\n"), 0o600)
			}
			return nil
		},
	})
	ctx, cancel := context.WithCancel(ctx)
	result := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(ctx)
	cancel()
	resp, err := result.Deliver(ctx)
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "partially applied")
	require.Contains(t, resp.Content, second)
	require.Equal(t, []FileChange{{Path: first, OldContent: "old\n", NewContent: "new\n"}},
		DecodeFileChanges(toolnames.LSPRename, "", resp.Metadata))
	require.Equal(t, []string{"old\n", "new\n"}, *recorded)
	require.Equal(t, []string{first}, *reads)
	require.Equal(t, map[string]string{first: "new\n", second: "old\nuser edit\n", third: "old\n"}, tool.readAll(paths))
}

func TestRenameWritesOnlyFinalVersionsOnPartialFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	paths := []string{first, second}
	for _, path := range paths {
		require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
	}
	files, recorded := newRecordingHistoryService(t, "", true)
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	tool := NewRenameTool(nil, files, tracker, nil).(*renameTool)
	edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{
		renameTextChange(first, 3, "intermediate"),
		renameTextChange(second, 3, "new"),
		renameTextChange(first, 12, "new"),
	}}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	ctx = WithFileChangeLimits(ctx, FileChangeLimits{
		MetadataBytes: 1 << 20,
		Check: func(change FileChange, index int) error {
			if change.NewContent == "intermediate" {
				return errors.New("intermediate version too large")
			}
			if change.Path == second {
				return os.WriteFile(second, []byte("user edit"), 0o600)
			}
			return nil
		},
	})
	result := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(ctx)
	require.True(t, result.committed)
	resp := result.Response()
	require.True(t, resp.IsError)
	require.False(t, resp.StopTurn)
	require.Contains(t, resp.Content, "partially applied")
	require.Contains(t, resp.Content, second)
	require.Equal(t, []FileChange{{Path: first, OldContent: "old", NewContent: "new"}},
		DecodeFileChanges(toolnames.LSPRename, "", resp.Metadata))
	require.Equal(t, []string{"old", "new"}, *recorded)
	require.Equal(t, []string{first}, *reads)
	require.Equal(t, map[string]string{first: "new", second: "user edit"}, tool.readAll(paths))
}

// TestRenameRecordsNothingWithoutSession pins that a rename outside a
// session touches neither history nor the read tracker, rather than
// filing versions under an empty session ID.
func TestRenameRecordsNothingWithoutSession(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o644))

	files, recorded := newRecordingHistoryService(t, "", true)
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	tool := NewRenameTool(nil, files, tracker, nil).(*renameTool)

	edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{renameTextChange(path, 3, "new")}}
	resp := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(t.Context()).Response()
	require.False(t, resp.IsError, resp.Content)

	require.Empty(t, *recorded)
	require.Empty(t, *reads)
}

func TestRenameRejectsResourceOperationsBeforeWriting(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"rename", "create", "delete"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			source := filepath.Join(dir, "old.go")
			target := filepath.Join(dir, "new.go")
			require.NoError(t, os.WriteFile(source, []byte("old\n"), 0o600))

			oldURI, newURI := protocol.URIFromPath(source), protocol.URIFromPath(target)
			var change protocol.DocumentChange
			switch name {
			case "rename":
				change.RenameFile = &protocol.RenameFile{OldURI: oldURI, NewURI: newURI}
			case "create":
				change.CreateFile = &protocol.CreateFile{URI: newURI}
			case "delete":
				change.DeleteFile = &protocol.DeleteFile{URI: oldURI}
			}
			edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{
				renameTextChange(source, 3, "new"), change,
			}}
			tool := NewRenameTool(nil, nil, nil, nil).(*renameTool)
			plan := tool.planEdit(RenameParams{}, &edit, powernap.UTF16)
			require.Nil(t, plan.Apply)
			require.NotNil(t, plan.Response)
			require.True(t, plan.Response.Response().IsError)
			require.Contains(t, plan.Response.Response().Content, "text edits")
			require.False(t, plan.Response.committed)
			got, err := os.ReadFile(source)
			require.NoError(t, err)
			require.Equal(t, "old\n", string(got))
			require.NoFileExists(t, target)
		})
	}
}

func TestRenameRejectsMissingSnapshotBeforeWriting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	present := filepath.Join(dir, "a.go")
	absent := filepath.Join(dir, "gone.go")
	require.NoError(t, os.WriteFile(present, []byte("old\n"), 0o644))

	files, recorded := newRecordingHistoryService(t, "", true)
	tool := NewRenameTool(nil, files, newFileTracker(t, time.Time{}), nil).(*renameTool)

	before := tool.readAll([]string{present, absent})
	require.NotContains(t, before, absent)

	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	edit := protocol.WorkspaceEdit{DocumentChanges: []protocol.DocumentChange{
		renameTextChange(present, 3, "new"),
		renameTextChange(absent, 0, "new"),
	}}
	resp := tool.planEdit(RenameParams{}, &edit, powernap.UTF16).Apply(ctx).Response()
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, absent)
	require.Empty(t, resp.Metadata)
	require.NoFileExists(t, absent)
	require.Equal(t, before, tool.readAll([]string{present}))
	require.Empty(t, *recorded)
}

// TestRenamePlanRejectsBadInput pins that the arguments are checked
// before the language server is consulted, so a malformed call never
// reaches the gate.
func TestRenamePlanRejectsBadInput(t *testing.T) {
	t.Parallel()

	tool := NewRenameTool(nil, nil, nil, nil).(*renameTool)

	for name, params := range map[string]RenameParams{
		"no symbol":   {NewName: "After"},
		"no new name": {Symbol: "Before"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan := tool.plan(context.Background(), params)
			require.NotNil(t, plan.Response)
			require.True(t, plan.Response.Response().IsError)
			require.Nil(t, plan.Apply)
		})
	}
}

// TestRenameToolPlans pins that rename reaches the gate as a planner.
func TestRenameToolPlans(t *testing.T) {
	t.Parallel()

	require.Implements(t, (*Planner)(nil), NewRenameTool(nil, nil, nil, nil))
}

// TestRenamePlanSymbolNotFound pins the error path reached when the
// symbol cannot be resolved to any LSP-backed position — no live
// language server is needed to reach it.
func TestRenamePlanSymbolNotFound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tool := NewRenameTool(newLSPManagerWithNoClients(t), nil, nil, nil).(*renameTool)

	plan := tool.plan(t.Context(), RenameParams{Symbol: "NoSuchSymbolXYZ", NewName: "After", Path: dir})
	require.NotNil(t, plan.Response)
	require.True(t, plan.Response.Response().IsError)
	require.Contains(t, plan.Response.Response().Content, "not found")
	require.Nil(t, plan.Apply)
}

// TestRenameToolRun_PropagatesPlanResponse pins that run() returns
// whatever plan() settled on directly, without invoking Apply.
func TestRenameToolRun_PropagatesPlanResponse(t *testing.T) {
	t.Parallel()

	tool := NewRenameTool(nil, nil, nil, nil).(*renameTool)

	resp := tool.run(t.Context(), RenameParams{NewName: "After"}, fantasy.ToolCall{}).Response()
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "symbol is required")
}

// TestRenameToolPlanCapitalized pins that the exported Plan method
// decodes the call's JSON input before delegating to plan(), and
// reports malformed input instead of panicking on it.
func TestRenameToolPlanCapitalized(t *testing.T) {
	t.Parallel()

	tool := NewRenameTool(nil, nil, nil, nil).(*renameTool)

	t.Run("decodes valid input", func(t *testing.T) {
		t.Parallel()
		input, err := json.Marshal(RenameParams{Symbol: "Before"})
		require.NoError(t, err)

		plan, err := tool.Plan(t.Context(), fantasy.ToolCall{Input: string(input)})
		require.NoError(t, err)
		require.NotNil(t, plan.Response)
		require.True(t, plan.Response.Response().IsError)
		require.Contains(t, plan.Response.Response().Content, "new_name is required")
	})

	t.Run("rejects malformed input", func(t *testing.T) {
		t.Parallel()
		plan, err := tool.Plan(t.Context(), fantasy.ToolCall{Input: `{not valid json`})
		require.NoError(t, err)
		require.NotNil(t, plan.Response)
		require.True(t, plan.Response.Response().IsError)
	})
}
