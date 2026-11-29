package tools

import (
	"testing"

	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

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
