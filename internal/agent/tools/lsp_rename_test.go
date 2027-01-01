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
)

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

	// The language server writes the files; the tool records what it
	// finds afterwards.
	require.NoError(t, os.WriteFile(first, []byte("new one\n"), 0o644))
	require.NoError(t, os.WriteFile(second, []byte("new two\n"), 0o644))

	tool.recordRename(t.Context(), "session", paths, before)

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
		err := tool.applyRename(ctx, paths, before, edit, powernap.UTF16)
		require.ErrorIs(t, err, tc.wantErr)
		require.Equal(t, paths, checked)
		if tc.wantErr != nil {
			require.Equal(t, before, tool.readAll(paths))
		}
	}
	require.Equal(t, map[string]string{first: "<>&\r\n", second: "<>&\r\n"}, tool.readAll(paths))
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

	tool.recordRename(t.Context(), "", []string{path}, map[string]string{path: "old\n"})

	require.Empty(t, *recorded)
	require.Empty(t, *reads)
}

// TestRenameSkipsUnreadableFiles pins that a file the tool could not
// snapshot is left out of history rather than recorded with an empty
// previous version, which would look like the rename created it.
func TestRenameSkipsUnreadableFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	present := filepath.Join(dir, "a.go")
	absent := filepath.Join(dir, "gone.go")
	require.NoError(t, os.WriteFile(present, []byte("old\n"), 0o644))

	files, recorded := newRecordingHistoryService(t, "", true)
	tool := NewRenameTool(nil, files, newFileTracker(t, time.Time{}), nil).(*renameTool)

	before := tool.readAll([]string{present, absent})
	require.NotContains(t, before, absent)

	require.NoError(t, os.WriteFile(present, []byte("new\n"), 0o644))
	tool.recordRename(t.Context(), "session", []string{present, absent}, before)

	require.Equal(t, []string{"old\n", "new\n"}, *recorded)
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
