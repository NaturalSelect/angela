package tools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestFileCommitterStartsHistoryWithoutDuplicate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	files, versions := newRecordingHistoryService(t, "", true)
	c := fileCommitter{files: files}
	require.NoError(t, c.commit(t.Context(), "session", path, "old", "new"))
	require.Equal(t, []string{"old", "new"}, *versions)
}

func TestFileCommitterDoesNotRecordFailedWrite(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	c := fileCommitter{NewMockHistoryService(ctrl), NewMockFileTracker(ctrl)}
	require.Error(t, c.commit(t.Context(), "session", t.TempDir(), "", "new"))
}

func TestFileCommitterKeepsWriteOnHistoryError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file")
	files := NewMockHistoryService(gomock.NewController(t))
	files.EXPECT().GetByPathAndSession(t.Context(), path, "session").Return(history.File{}, os.ErrNotExist)
	files.EXPECT().Create(t.Context(), "session", path, "").Return(history.File{}, errors.New("history unavailable"))
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	c := fileCommitter{files, tracker}
	require.NoError(t, c.commit(t.Context(), "session", path, "", "new"))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(content))
	require.Equal(t, []string{path}, *reads)
}

func TestDecodeFileChanges(t *testing.T) {
	t.Parallel()
	const input = `{"file_path":"dir/file","content":"from input"}`
	const meta = `{"old_content":"old","new_content":"new","created":true}`
	for _, tc := range []struct {
		name, tool, input, meta string
		want                    []FileChange
	}{
		{"edit", toolnames.Edit, input, meta, []FileChange{{"dir/file", "old", "new", true}}},
		{"multi edit", toolnames.MultiEdit, input, meta, []FileChange{{"dir/file", "old", "new", true}}},
		{"write", toolnames.Write, input, meta, []FileChange{{"dir/file", "old", "from input", true}}},
		{"replace symbol", toolnames.LSPReplaceSymbol, "", `{"file_path":"src","old_content":"a","new_content":"b"}`, []FileChange{{"src", "a", "b", false}}},
		{"rename", toolnames.LSPRename, "", `{"files":[{"path":"a","old_content":"x","new_content":"y"},{},{"path":"b","old_content":"u","new_content":"v"}]}`, []FileChange{{"a", "x", "y", false}, {"b", "u", "v", false}}},
		{"invalid metadata", toolnames.Edit, input, "{", nil},
		{"missing metadata", toolnames.Write, input, "", nil},
		{"missing input", toolnames.Write, "", meta, nil},
		{"missing path", toolnames.LSPReplaceSymbol, input, meta, nil},
		{"untracked", toolnames.Read, input, meta, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, DecodeFileChanges(tc.tool, tc.input, tc.meta))
		})
	}
}
