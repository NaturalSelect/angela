package chat

import (
	"image"
	"image/color"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

const (
	// codeBoxInset is the columns between the box edge and the code: a border
	// and one column of padding.
	codeBoxInset    = 2
	minCodeBoxWidth = 8
	// codeBoxLabelX is where the language label starts, after the corner and
	// one border glyph.
	codeBoxLabelX         = 2
	maxNumberedCodeBlocks = 9
	codeBoxTabSpaces      = "    "

	// NOTE: Same width as " Copy 1 ", so the button does not move when it flips.
	codeBoxCopiedLabel = " Copied "
)

// markdownSegment is one top-level piece of an assistant reply: prose for
// glamour, or the body of a fenced code block.
type markdownSegment struct {
	// NOTE: For code, text excludes the fences and the trailing newlines.
	text      string
	language  string
	isCode    bool
	hyperlink bool
}

type codeFence struct {
	char     byte
	length   int
	language string
}

// splitFencedCodeBlocks cuts a reply into prose and fenced code blocks.
//
// NOTE: Only column-0 fences count, so code nested in a list stays in its
// prose segment for glamour. A block with no closing fence runs to the end,
// which is how a streaming reply looks.
func splitFencedCodeBlocks(content string) []markdownSegment {
	content = strings.ReplaceAll(content, "\r\n", "\n")

	var segments []markdownSegment
	proseStart := 0
	for pos := 0; pos < len(content); {
		line, next := nextLine(content, pos)
		fence, ok := parseOpeningFence(line)
		if !ok {
			pos = next
			continue
		}
		segments = appendProse(segments, content[proseStart:pos])

		bodyEnd, resume := len(content), len(content)
		for p := next; p < len(content); {
			l, n := nextLine(content, p)
			if fence.isClosedBy(l) {
				bodyEnd, resume = p, n
				break
			}
			p = n
		}
		segments = append(segments, markdownSegment{
			text:     strings.TrimRight(content[next:bodyEnd], "\n"),
			language: fence.language,
			isCode:   true,
		})
		pos, proseStart = resume, resume
	}
	return appendProse(segments, content[proseStart:])
}

func nextLine(s string, pos int) (line string, next int) {
	end := strings.IndexByte(s[pos:], '\n')
	if end < 0 {
		return s[pos:], len(s)
	}
	return s[pos : pos+end], pos + end + 1
}

func appendProse(segments []markdownSegment, text string) []markdownSegment {
	if strings.TrimSpace(text) == "" {
		return segments
	}
	return append(segments, markdownSegment{text: text})
}

func parseOpeningFence(line string) (codeFence, bool) {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return codeFence{}, false
	}
	char := line[0]
	run := len(line) - len(strings.TrimLeft(line, string(char)))
	if run < 3 {
		return codeFence{}, false
	}
	info := strings.TrimSpace(line[run:])
	// NOTE: CommonMark forbids a backtick in the info string of a backtick fence.
	if char == '`' && strings.Contains(info, "`") {
		return codeFence{}, false
	}
	fence := codeFence{char: char, length: run}
	if words := strings.Fields(info); len(words) > 0 {
		fence.language = words[0]
	}
	return fence, true
}

func (f codeFence) isClosedBy(line string) bool {
	indent := len(line) - len(strings.TrimLeft(line, " "))
	if indent > 3 {
		return false
	}
	rest := line[indent:]
	run := len(rest) - len(strings.TrimLeft(rest, string(f.char)))
	return run >= f.length && strings.TrimSpace(rest[run:]) == ""
}

// renderCodeBox draws block as a rounded frame with the language inset into
// the top border and a "Copy N" button at its right end, which reads "Copied"
// while copied is set. copyStart and copyEnd are the button's columns relative
// to the box; they are equal when the box is too narrow for one.
func renderCodeBox(sty *styles.Styles, block markdownSegment, number, width int, copied bool) (box string, copyStart, copyEnd int) {
	width = max(width, minCodeBoxWidth)

	code := strings.ReplaceAll(block.text, "\t", codeBoxTabSpaces)
	bodyWidth := width - 2*codeBoxInset
	qr := block.language == "qr" && strings.Trim(code, " ▀▄█\n") == ""
	switch {
	case block.hyperlink:
		link := lipgloss.NewStyle().Underline(true).Hyperlink(code)
		code = link.Render(ansi.Hardwrap(code, bodyWidth, true))
	case !qr:
		if highlighted, err := common.SyntaxHighlightLexerName(sty, code, block.language, nil); err == nil {
			code = highlighted
		}
		code = ansi.Hardwrap(trimTrailingBlankLines(code), bodyWidth, true)
	case lipgloss.Width(code) > bodyWidth:
		// NOTE: A wrapped QR code cannot be scanned. Keep the original for copy.
		code = ansi.Wrap("Widen the terminal to scan the QR code.", bodyWidth, "")
		qr = false
	}

	height := countLines(code) + 2
	buf := uv.NewScreenBuffer(width, height)

	border := list.ToStyle(sty.Messages.CodeBoxBorder)
	span := strings.Repeat("─", width-2)
	common.SetSpan(&buf, 0, 0, border, "╭"+span+"╮")
	common.SetSpan(&buf, 0, height-1, border, "╰"+span+"╯")
	for y := 1; y < height-1; y++ {
		common.SetSpan(&buf, 0, y, border, "│")
		common.SetSpan(&buf, width-1, y, border, "│")
	}
	if qr {
		pixels := uv.Style{Fg: color.White, Bg: color.Black}
		for y, row := range strings.Split(code, "\n") {
			common.SetSpan(&buf, codeBoxInset, y+1, pixels, row)
		}
	} else {
		uv.NewStyledString(code).Draw(&buf, image.Rect(codeBoxInset, 1, width-codeBoxInset, height-1))
	}

	// NOTE: Labels pad themselves with spaces so they overwrite the border
	// glyphs and read as inset into the border.
	labelsEnd := width - 1
	copyLabel, copyStyle := copyLabelText(number), sty.Messages.CodeBoxCopy
	if copied {
		copyLabel, copyStyle = codeBoxCopiedLabel, sty.Messages.CodeBoxCopied
	}
	if x := width - 2 - ansi.StringWidth(copyLabel); x >= codeBoxLabelX {
		common.SetSpan(&buf, x, 0, list.ToStyle(copyStyle), copyLabel)
		copyStart, copyEnd = x, width-2
		labelsEnd = x
	}
	// NOTE: Three columns go to the label's padding and the border glyph that
	// must stay before the next element.
	if maxLanguage := labelsEnd - codeBoxLabelX - 3; block.language != "" && maxLanguage >= 1 {
		language := ansi.Truncate(block.language, maxLanguage, "…")
		common.SetSpan(&buf, codeBoxLabelX, 0, list.ToStyle(sty.Messages.CodeBoxLanguage), " "+language+" ")
	}
	return buf.Render(), copyStart, copyEnd
}

func copyLabelText(number int) string {
	if number > maxNumberedCodeBlocks {
		return " Copy "
	}
	return " Copy " + strconv.Itoa(number) + " "
}

// NOTE: Chroma ends its output with a newline that would draw as a blank row.
func trimTrailingBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	for len(lines) > 1 && ansi.Strip(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}
