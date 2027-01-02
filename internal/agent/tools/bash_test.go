package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func TestBashTool_WorkingDirectoryMatchesPreview(t *testing.T) {
	// NOTE: Resolving from the process would select the wrong project.
	root := t.TempDir()
	t.Chdir(root)
	workspace := filepath.Join(root, "project")
	nested := filepath.Join(workspace, "project")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	outside := t.TempDir()
	tool := newBashToolForTest(workspace)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	for _, tc := range []struct{ name, dir, want string }{
		{"omitted", "", workspace},
		{"dot", ".", workspace},
		{"relative", "project", nested},
		{"parent", "..", root},
		{"absolute", outside, outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := BashParams{Command: "pwd", WorkingDir: tc.dir}
			input, err := json.Marshal(params)
			require.NoError(t, err)
			access, ok := AccessOfTool(tool, toolnames.Bash, string(input), workspace)
			require.True(t, ok)
			require.Equal(t, tc.want, access.Path)
			preview := PreviewOfTool(tool, toolnames.Bash, string(input), workspace)

			resp := runBashTool(t, tool, ctx, params)
			require.False(t, resp.IsError, resp.Content)
			var meta BashResponseMetadata
			require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
			require.Equal(t, access.Path, strings.TrimSpace(meta.Output))
			require.Equal(t, access.Path, meta.WorkingDirectory)
			require.Equal(t, BashPermissionsParams{Command: "pwd", WorkingDir: access.Path}, preview.Params)
		})
	}
}

func TestBashTool_DefaultAutoBackgroundThreshold(t *testing.T) {
	workingDir := t.TempDir()
	tool := newBashToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "default threshold",
		Command:     "echo done",
	})

	require.False(t, resp.IsError)
	var meta BashResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.False(t, meta.Background)
	require.Empty(t, meta.ShellID)
	require.Contains(t, meta.Output, "done")
}

func TestBashTool_CustomAutoBackgroundThreshold(t *testing.T) {
	workingDir := t.TempDir()
	tool := newBashToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description:         "custom threshold",
		Command:             "sleep 1.5 && echo done",
		AutoBackgroundAfter: 1,
	})

	require.False(t, resp.IsError)
	var meta BashResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Background)
	require.NotEmpty(t, meta.ShellID)
	require.Contains(t, resp.Content, "moved to background")

	bgManager := shell.GetBackgroundShellManager()
	require.NoError(t, bgManager.Kill(meta.ShellID, "test-session"))
}

func newBashToolForTest(workingDir string) fantasy.AgentTool {
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	return NewBashTool(workingDir, attribution, "test-model")
}

func runBashTool(t *testing.T, tool fantasy.AgentTool, ctx context.Context, params BashParams) fantasy.ToolResponse {
	t.Helper()

	input, err := json.Marshal(params)
	require.NoError(t, err)

	call := fantasy.ToolCall{
		ID:    "test-call",
		Name:  toolnames.Bash,
		Input: string(input),
	}

	resp, err := tool.Run(ctx, call)
	require.NoError(t, err)
	return resp
}

func TestTruncateOutputValidUTF8(t *testing.T) {
	t.Parallel()
	// CJK characters are 2 cells wide; this string is far wider than
	// MaxOutputLength so TruncateOutput must truncate it.
	content := strings.Repeat("你好世界", MaxOutputLength)

	out := TruncateOutput(content)
	require.True(t, utf8.ValidString(out), "truncated output must stay valid UTF-8")
	require.Contains(t, out, "lines truncated")
}

func TestTruncateOutputByteLimit(t *testing.T) {
	t.Parallel()
	padding := strings.Repeat("\n", maxOutputBytes/2-1)
	content := padding + "界\x1b[0m" + padding
	require.True(t, ExceedsOutputLimit(content))
	first, last := outputEnds(content)
	require.Equal(t, padding, first)
	require.Equal(t, padding, last)
	require.False(t, ExceedsOutputLimit(strings.Repeat("\n", maxOutputBytes)))
}

func TestTruncateOutputShortContent(t *testing.T) {
	t.Parallel()
	content := "short output"
	require.Equal(t, content, TruncateOutput(content))
}

func TestTruncateOutputEmoji(t *testing.T) {
	t.Parallel()
	// Emoji with ZWJ sequences should not be split.
	content := strings.Repeat("👨‍👩‍👧‍👦", MaxOutputLength)

	out := TruncateOutput(content)
	require.True(t, utf8.ValidString(out), "truncated output must stay valid UTF-8")
	require.Contains(t, out, "lines truncated")
}
