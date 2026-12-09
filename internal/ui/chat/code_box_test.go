package chat

import (
	"regexp"
	"strings"
	"testing"

	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// hasBackground matches a background color in an SGR sequence, wherever the
// terminal writer packed it among the other attributes.
var hasBackground = regexp.MustCompile(`[\[;]48;2;`)

// locate returns the row and column where needle first appears in the
// rendered text once its ANSI sequences are stripped.
func locate(t *testing.T, rendered, needle string) (row, col int) {
	t.Helper()
	for row, line := range strings.Split(ansi.Strip(rendered), "\n") {
		if idx := strings.Index(line, needle); idx >= 0 {
			return row, ansi.StringWidth(line[:idx])
		}
	}
	require.Failf(t, "text not found", "%q is not in:\n%s", needle, ansi.Strip(rendered))
	return 0, 0
}

func TestSplitFencedCodeBlocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    []markdownSegment
	}{
		{name: "empty", content: "", want: nil},
		{
			name:    "prose only",
			content: "just prose",
			want:    []markdownSegment{{text: "just prose"}},
		},
		{
			name:    "prose code prose",
			content: "before\n```go\nfunc main() {}\n```\nafter",
			want: []markdownSegment{
				{text: "before\n"},
				{text: "func main() {}", language: "go", isCode: true},
				{text: "after"},
			},
		},
		{
			name:    "tilde fence without language",
			content: "~~~\nx\n~~~",
			want:    []markdownSegment{{text: "x", isCode: true}},
		},
		{
			name:    "longer fence keeps inner fences",
			content: "````md\n```go\nx\n```\n````\n",
			want:    []markdownSegment{{text: "```go\nx\n```", language: "md", isCode: true}},
		},
		{
			name:    "shorter fence does not close",
			content: "````\nx\n```\ny\n````",
			want:    []markdownSegment{{text: "x\n```\ny", isCode: true}},
		},
		{
			name:    "unclosed block runs to the end",
			content: "intro\n```py\nprint(1)\nprint(2)",
			want: []markdownSegment{
				{text: "intro\n"},
				{text: "print(1)\nprint(2)", language: "py", isCode: true},
			},
		},
		{
			name:    "opening fence alone",
			content: "```go",
			want:    []markdownSegment{{language: "go", isCode: true}},
		},
		{
			name:    "empty block",
			content: "```\n```",
			want:    []markdownSegment{{isCode: true}},
		},
		{
			name:    "fence nested in a list stays prose",
			content: "- item\n  ```go\n  x\n  ```\n",
			want:    []markdownSegment{{text: "- item\n  ```go\n  x\n  ```\n"}},
		},
		{
			name:    "info string keeps the first word",
			content: "```go title=x\nx\n```",
			want:    []markdownSegment{{text: "x", language: "go", isCode: true}},
		},
		{
			name:    "backtick in a backtick info string is not a fence",
			content: "```a`b\nx",
			want:    []markdownSegment{{text: "```a`b\nx"}},
		},
		{
			name:    "closing fence may carry trailing spaces",
			content: "```\nx\n```  \nafter",
			want: []markdownSegment{
				{text: "x", isCode: true},
				{text: "after"},
			},
		},
		{
			name:    "closing fence indented four spaces does not close",
			content: "```\nx\n    ```\ny",
			want:    []markdownSegment{{text: "x\n    ```\ny", isCode: true}},
		},
		{
			name:    "windows line endings",
			content: "```go\r\nx\r\n```\r\n",
			want:    []markdownSegment{{text: "x", language: "go", isCode: true}},
		},
		{
			name:    "blank prose between blocks is dropped",
			content: "\n\n```\nx\n```\n\n```\ny\n```\n\n",
			want: []markdownSegment{
				{text: "x", isCode: true},
				{text: "y", isCode: true},
			},
		},
		{
			name:    "indentation and tabs inside code survive",
			content: "```\n\tindented\n    four\n```",
			want:    []markdownSegment{{text: "\tindented\n    four", isCode: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, splitFencedCodeBlocks(tt.content))
		})
	}
}

func TestRenderCodeBox(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	block := markdownSegment{text: "func main() {}", language: "go", isCode: true}

	t.Run("frame and labels", func(t *testing.T) {
		t.Parallel()
		box, start, end := renderCodeBox(&sty, block, 1, 40, false)
		lines := strings.Split(ansi.Strip(box), "\n")
		require.Len(t, lines, 3)
		for _, line := range lines {
			require.Equal(t, 40, ansi.StringWidth(line), "every row must span the box width: %q", line)
		}
		require.True(t, strings.HasPrefix(lines[0], "╭─ go "), lines[0])
		require.True(t, strings.HasSuffix(lines[0], " Copy 1 ─╮"), lines[0])
		require.True(t, strings.HasPrefix(lines[1], "│ func main() {} "), lines[1])
		require.True(t, strings.HasSuffix(lines[1], " │"), lines[1])
		require.True(t, strings.HasPrefix(lines[2], "╰─"), lines[2])
		require.True(t, strings.HasSuffix(lines[2], "─╯"), lines[2])
		require.Equal(t, " Copy 1 ", string([]rune(lines[0])[start:end]))
	})

	t.Run("long lines wrap inside the frame", func(t *testing.T) {
		t.Parallel()
		long := markdownSegment{text: strings.Repeat("a", 36), isCode: true}
		box, _, _ := renderCodeBox(&sty, long, 1, 20, false)
		lines := strings.Split(ansi.Strip(box), "\n")
		require.Len(t, lines, 5, "36 columns of code in a 16 column body wrap to three rows")
		for _, line := range lines {
			require.Equal(t, 20, ansi.StringWidth(line), line)
		}
		require.Equal(t, long.text, strings.Join(func() []string {
			var rows []string
			for _, line := range lines[1:4] {
				rows = append(rows, strings.TrimSpace(strings.Trim(line, "│")))
			}
			return rows
		}(), ""))
	})

	t.Run("blocks past nine lose their number", func(t *testing.T) {
		t.Parallel()
		box, start, end := renderCodeBox(&sty, block, 10, 40, false)
		top := strings.Split(ansi.Strip(box), "\n")[0]
		require.True(t, strings.HasSuffix(top, " Copy ─╮"), top)
		require.Equal(t, " Copy ", string([]rune(top)[start:end]))
	})

	t.Run("a box too narrow for the label has no copy target", func(t *testing.T) {
		t.Parallel()
		box, start, end := renderCodeBox(&sty, block, 1, 8, false)
		require.Equal(t, start, end)
		top := strings.Split(ansi.Strip(box), "\n")[0]
		require.Equal(t, "╭─ go ─╮", top)
	})

	t.Run("long language is truncated before it reaches the label", func(t *testing.T) {
		t.Parallel()
		named := markdownSegment{text: "x", language: strings.Repeat("l", 60), isCode: true}
		box, start, end := renderCodeBox(&sty, named, 1, 30, false)
		top := strings.Split(ansi.Strip(box), "\n")[0]
		require.Equal(t, 30, ansi.StringWidth(top), top)
		require.Equal(t, " Copy 1 ", string([]rune(top)[start:end]))
		require.Contains(t, top, "…")
	})

	t.Run("a copied box reads Copied where the button was", func(t *testing.T) {
		t.Parallel()
		normal, start, end := renderCodeBox(&sty, block, 1, 40, false)
		copied, copiedStart, copiedEnd := renderCodeBox(&sty, block, 1, 40, true)
		require.Equal(t, start, copiedStart)
		require.Equal(t, end, copiedEnd)
		top := strings.Split(ansi.Strip(copied), "\n")[0]
		require.True(t, strings.HasSuffix(top, " Copied ─╮"), top)
		require.Equal(t, " Copied ", string([]rune(top)[copiedStart:copiedEnd]))
		require.NotEqual(t, normal, copied)
	})

	t.Run("the button is filled and the frame is not", func(t *testing.T) {
		t.Parallel()
		for _, copied := range []bool{false, true} {
			box, _, _ := renderCodeBox(&sty, block, 1, 40, copied)
			lines := strings.Split(box, "\n")
			require.True(t, hasBackground.MatchString(lines[0]), "the button carries a background, copied=%v: %q", copied, lines[0])
			require.False(t, hasBackground.MatchString(lines[1]), "the code row stays on the surface, copied=%v: %q", copied, lines[1])
			require.False(t, hasBackground.MatchString(lines[2]), "the bottom border stays on the surface, copied=%v: %q", copied, lines[2])
		}
	})
}

func TestReplyMarkdown(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	const width = 60
	renderer := common.MarkdownRenderer(&sty, width)
	content := "Intro\n\n```go\nfmt.Println(\"a\")\n```\n\nMiddle\n\n```\n\tindented\n```\n"

	t.Run("copy targets cover only the labels", func(t *testing.T) {
		t.Parallel()
		var reply replyMarkdown
		out := reply.Render(&sty, content, width, renderer, true)

		row1, col1 := locate(t, out, "Copy 1")
		number, ok := reply.CopyTargetAt(row1, col1)
		require.True(t, ok)
		require.Equal(t, 1, number)
		code, ok := reply.codeBlock(number)
		require.True(t, ok)
		require.Equal(t, "fmt.Println(\"a\")", code)

		row2, col2 := locate(t, out, "Copy 2")
		number, ok = reply.CopyTargetAt(row2, col2)
		require.True(t, ok)
		require.Equal(t, 2, number)
		code, ok = reply.codeBlock(number)
		require.True(t, ok)
		require.Equal(t, "\tindented", code, "copy keeps the original tab")

		_, ok = reply.CopyTargetAt(row1, 0)
		require.False(t, ok, "the corner is not a button")
		_, ok = reply.CopyTargetAt(row1+1, col1)
		require.False(t, ok, "the code row is not a button")
		_, ok = reply.CopyTargetAt(0, col1)
		require.False(t, ok, "prose is not a button")

		code, ok = reply.codeBlock(2)
		require.True(t, ok)
		require.Equal(t, "\tindented", code)
		_, ok = reply.codeBlock(3)
		require.False(t, ok)
		_, ok = reply.codeBlock(0)
		require.False(t, ok)
	})

	t.Run("marking a box copied redraws only that box", func(t *testing.T) {
		t.Parallel()
		var reply replyMarkdown
		reply.Render(&sty, content, width, renderer, true)

		// NOTE: Segments are intro, box 1, middle, box 2.
		reply.segments[1].out = "CACHED BOX ONE"
		reply.copied = 2
		out := reply.Render(&sty, content, width, renderer, true)
		require.Contains(t, out, "CACHED BOX ONE", "box 1 must not be drawn again")
		plain := ansi.Strip(out)
		require.Contains(t, plain, "Copied")
		require.NotContains(t, plain, "Copy 2")

		reply.copied = 0
		restored := ansi.Strip(reply.Render(&sty, content, width, renderer, true))
		require.Contains(t, restored, "Copy 2")
		require.NotContains(t, restored, "Copied")
	})

	t.Run("a reply without code keeps the plain markdown render", func(t *testing.T) {
		t.Parallel()
		var reply replyMarkdown
		var plain streamingMarkdown
		const prose = "Hello **world**.\n\n- one\n- two\n"
		require.Equal(t, plain.RenderFinished(prose, width, renderer), reply.Render(&sty, prose, width, renderer, true))
		require.Empty(t, reply.boxes)
	})

	t.Run("finished segments are served from the cache while streaming", func(t *testing.T) {
		t.Parallel()
		var reply replyMarkdown
		streaming := "```go\na\n```\n\nstream"
		first := reply.Render(&sty, streaming, width, renderer, false)
		require.True(t, reply.segments[0].valid)

		reply.segments[0].out = "CACHED BOX"
		second := reply.Render(&sty, streaming+"ing more", width, renderer, false)
		require.True(t, strings.HasPrefix(second, "CACHED BOX\n\n"), "the code box must not be drawn again")
		require.NotEqual(t, first, second)
		require.Contains(t, ansi.Strip(second), "streaming more")
	})

	t.Run("a width change redraws the boxes", func(t *testing.T) {
		t.Parallel()
		var reply replyMarkdown
		wide := reply.Render(&sty, content, width, renderer, true)
		narrow := reply.Render(&sty, content, 30, common.MarkdownRenderer(&sty, 30), true)
		topWide := strings.Split(ansi.Strip(wide), "\n")
		topNarrow := strings.Split(ansi.Strip(narrow), "\n")
		row, _ := locate(t, wide, "Copy 1")
		require.Equal(t, width, ansi.StringWidth(topWide[row]))
		row, _ = locate(t, narrow, "Copy 1")
		require.Equal(t, 30, ansi.StringWidth(topNarrow[row]))
	})

	t.Run("reset drops the layout", func(t *testing.T) {
		t.Parallel()
		var reply replyMarkdown
		reply.Render(&sty, content, width, renderer, true)
		reply.Reset()
		require.Empty(t, reply.boxes)
		require.Empty(t, reply.segments)
	})
}
