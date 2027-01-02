package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission/shellscan"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

func oversizedOutput() string {
	var b strings.Builder
	for i := range tools.MaxOutputLength {
		b.WriteString("line ")
		b.WriteString(strings.Repeat("x", i%7))
		b.WriteString("\n")
	}
	return b.String()
}

func runSpilling(t *testing.T, root, sessionID string, resp fantasy.ToolResponse) fantasy.ToolResponse {
	t.Helper()
	inner, _ := newFakeTool(t, toolnames.Bash, resp)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, sessionID)
	got, err := newSpillingTool(inner, root).Run(ctx, fantasy.ToolCall{ID: "call-1", Name: toolnames.Bash})
	require.NoError(t, err)
	return got
}

func TestConcurrentSpillsKeepEachCallsFullText(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	text := oversizedOutput()
	inner := tools.NewParallelTool("reader", "read", func(_ context.Context, _ struct{}, call fantasy.ToolCall) tools.Result {
		return tools.Ok(call.ID + "\n" + text)
	})
	tool := newSpillingTool(inner, root)
	for _, id := range []string{"first", "second"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, "session")
			resp, err := tool.Run(ctx, fantasy.ToolCall{ID: id, Input: `{}`})
			require.NoError(t, err)
			match := spilledPathPattern.FindStringSubmatch(resp.Content)
			require.Len(t, match, 2)
			saved, err := os.ReadFile(match[1])
			require.NoError(t, err)
			require.Equal(t, id+"\n"+text, string(saved))
		})
	}
}

func TestSpillingTool_ShortOutputPassesThrough(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	got := runSpilling(t, root, "session-a", fantasy.NewTextResponse("hello"))

	require.Equal(t, "hello", got.Content)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries, "short output must not create files")
}

func TestSpillingTool_LongOutputIsSavedInFull(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	full := oversizedOutput()
	got := runSpilling(t, root, "session-a", fantasy.NewTextResponse(full))

	files, err := filepath.Glob(filepath.Join(root, "session-a", "output-*.txt"))
	require.NoError(t, err)
	require.Len(t, files, 1)

	saved, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Equal(t, full, string(saved), "the saved file must hold the untruncated output")

	require.True(t, strings.HasPrefix(got.Content, tools.TruncateOutput(full)))
	require.Contains(t, got.Content, files[0], "the model must be told where the full output is")
	require.Less(t, len(got.Content), len(full))
}

func TestSpillingTool_ZeroWidthOutput(t *testing.T) {
	t.Parallel()
	full := "first" + strings.Repeat("\n", 5*tools.MaxOutputLength) + "last"
	got := runSpilling(t, t.TempDir(), "session", fantasy.NewTextResponse(full))
	match := spilledPathPattern.FindStringSubmatch(got.Content)
	require.Len(t, match, 2)
	require.Less(t, len(got.Content), len(full))
	require.True(t, strings.HasPrefix(got.Content, "first"))
	require.Contains(t, got.Content, "last")
	saved, err := os.ReadFile(match[1])
	require.NoError(t, err)
	require.Equal(t, full, string(saved))
}

func TestSpillingTool_KeepsErrorFlag(t *testing.T) {
	t.Parallel()

	got := runSpilling(t, t.TempDir(), "session-a", fantasy.NewTextErrorResponse(oversizedOutput()))

	require.True(t, got.IsError)
}

func TestSpillingTool_UnsafeSessionIDTruncatesWithoutSaving(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	root := filepath.Join(parent, "tool-output")
	got := runSpilling(t, root, "../escape", fantasy.NewTextResponse(oversizedOutput()))

	require.Contains(t, got.Content, "could not be saved")
	require.NoDirExists(t, root)
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing may be written outside the tool-output root")
}

func TestSpillingTool_LeavesNonTextResponsesAlone(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	image := fantasy.NewImageResponse([]byte(oversizedOutput()), "image/png")
	got := runSpilling(t, root, "session-a", image)

	require.Equal(t, image, got)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestWrapToolsWithSpill_SkipsExemptTools(t *testing.T) {
	t.Parallel()

	exempt := []string{toolnames.Read, toolnames.Agent, toolnames.LoadReport, toolnames.ProposalRead, toolnames.Merge}
	var inputs []fantasy.AgentTool
	for _, name := range append(exempt, toolnames.Bash) {
		tool, _ := newFakeTool(t, name, fantasy.ToolResponse{})
		inputs = append(inputs, tool)
	}

	out := wrapToolsWithSpill(inputs, t.TempDir())

	require.Len(t, out, len(inputs))
	for _, tool := range out {
		_, wrapped := tool.(*spillingTool)
		if tool.Info().Name == toolnames.Bash {
			require.True(t, wrapped, "Bash must be wrapped")
			continue
		}
		require.False(t, wrapped, "%s must not be wrapped", tool.Info().Name)
	}
}

// A result with one enormous line, such as minified JSON, cannot be paged
// through with Read, which cuts a line at tools.MaxLineLength bytes. The
// file must hold the text exactly as the tool returned it, and the notice
// must send the model to Bash for the part Read cannot show.
func TestSpillingTool_SavesLongLinesUnchangedAndPointsToBash(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	var words []string
	for i := range 20_000 {
		words = append(words, fmt.Sprintf("item%d", i))
	}
	oneLine := strings.Join(words, ",")
	require.NotContains(t, oneLine, "\n")

	got := runSpilling(t, root, "session-a", fantasy.NewTextResponse(oneLine))

	files, err := filepath.Glob(filepath.Join(root, "session-a", "output-*.txt"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	saved, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Equal(t, oneLine, string(saved), "the saved file must not be modified")

	require.Contains(t, got.Content, "use Bash on that file")
	require.Contains(t, got.Content, "tail -c", "the notice must show a command that reaches a byte range")
	require.Contains(t, got.Content, "grep -oE", "the notice must show a command that shows text around a match")
	require.NotContains(t, got.Content, "Do not re-run")
}

// A delegated session's ID is messageID$$toolCallID. The notice sends the
// model to Bash with this path, where an unquoted $$ expands to the shell's
// process ID, and the permission scanner refuses to judge the command.
func TestSpillingTool_DelegatedSessionPathIsSafeInUnquotedShellCommand(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	got := runSpilling(t, root, "msg-37$$call_1", fantasy.NewTextResponse(oversizedOutput()))

	match := spilledPathPattern.FindStringSubmatch(got.Content)
	require.NotNil(t, match, "the result must say where the full output went")
	path := match[1]

	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, oversizedOutput(), string(saved))

	require.NotContains(t, path, "$")
	command := "tail -c +60001 " + path + " | head -c 2000"
	scan := shellscan.Scan(command, root)
	require.False(t, scan.Opaque, "an unquoted path must be analyzable: %s", scan.Reason)
}

func TestSpillingTool_NoticeOmitsBashHintWhenReadCanShowEveryLine(t *testing.T) {
	t.Parallel()

	got := runSpilling(t, t.TempDir(), "session-a", fantasy.NewTextResponse(oversizedOutput()))

	require.NotContains(t, got.Content, "use Bash on that file")
	require.NotContains(t, got.Content, "tail -c")
	require.Contains(t, got.Content, "Use Read with offset and limit")
}
