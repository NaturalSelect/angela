package chat

import (
	"slices"
	"strings"

	"charm.land/glamour/v2"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

// replyMarkdown renders an assistant reply with every fenced code block drawn
// as a code box, and remembers where the boxes of the last render landed.
type replyMarkdown struct {
	// trailingProse is the stable-prefix cache for the growing last prose
	// segment, and for a reply with no code block at all.
	trailingProse streamingMarkdown
	segments      []renderedSegment
	boxes         []codeBoxLayout
	// NOTE: Only a locally supplied URL may make a code block clickable.
	pairingURL string
	// copied is the number of the box whose button reads "Copied", or 0.
	copied int
}

type renderedSegment struct {
	assistantSection
	copyStart, copyEnd int
}

// codeBoxLayout locates one code box in the rendered reply.
type codeBoxLayout struct {
	code               string
	topRow             int
	copyStart, copyEnd int
}

func (r *replyMarkdown) Reset() {
	r.trailingProse.Reset()
	r.segments = nil
	r.boxes = nil
}

// Render returns the reply as glamour prose and code boxes joined by blank
// lines. Finished segments are served from a per-position cache, so while a
// reply streams only the last segment is rendered again.
func (r *replyMarkdown) Render(sty *styles.Styles, content string, width int, renderer *glamour.TermRenderer, finished bool) string {
	segments := splitFencedCodeBlocks(content)
	if !slices.ContainsFunc(segments, func(s markdownSegment) bool { return s.isCode }) {
		r.segments, r.boxes = nil, nil
		if finished {
			return r.trailingProse.RenderFinished(content, width, renderer)
		}
		return r.trailingProse.Render(content, width, renderer)
	}

	if grow := len(segments) - len(r.segments); grow > 0 {
		r.segments = append(r.segments, make([]renderedSegment, grow)...)
	}
	r.boxes = r.boxes[:0]
	gap := 1
	if r.pairingURL != "" {
		// NOTE: Keep both pairing links visible in short terminals.
		gap = 0
	}
	parts := make([]string, len(segments))
	row, number := 0, 0
	for i, segment := range segments {
		var rendered *renderedSegment
		switch {
		case segment.isCode:
			number++
			rendered = r.cachedCodeBox(i, sty, segment, number, width)
			r.boxes = append(r.boxes, codeBoxLayout{
				code:      segment.text,
				topRow:    row,
				copyStart: rendered.copyStart,
				copyEnd:   rendered.copyEnd,
			})
		case i == len(segments)-1 && !finished:
			parts[i] = trimGlamourMargins(r.trailingProse.Render(segment.text, width, renderer))
		default:
			rendered = r.cachedProse(i, segment, width, renderer)
		}
		if rendered != nil {
			parts[i] = rendered.out
		}
		row += countLines(parts[i]) + gap
	}
	return strings.Join(parts, strings.Repeat("\n", gap+1))
}

func (r *replyMarkdown) cachedCodeBox(i int, sty *styles.Styles, segment markdownSegment, number, width int) *renderedSegment {
	rendered := &r.segments[i]
	key := fnvFields([]byte(segment.text), []byte(segment.language), []byte{byte(min(number, maxNumberedCodeBlocks+1))})
	// NOTE: Extra 0 is prose, so a box is 1, or 2 while its button reads Copied.
	copied := number == r.copied
	extra := uint64(1)
	if copied {
		extra = 2
	}
	if !rendered.hit(width, key, extra) {
		segment.hyperlink = r.pairingURL != "" && segment.text == r.pairingURL
		box, start, end := renderCodeBox(sty, segment, number, width, copied)
		rendered.store(width, key, extra, box, 0)
		rendered.copyStart, rendered.copyEnd = start, end
	}
	return rendered
}

func (r *replyMarkdown) cachedProse(i int, segment markdownSegment, width int, renderer *glamour.TermRenderer) *renderedSegment {
	rendered := &r.segments[i]
	key := fnv64(segment.text)
	if !rendered.hit(width, key, 0) {
		rendered.store(width, key, 0, renderProse(segment.text, renderer), 0)
	}
	return rendered
}

func renderProse(text string, renderer *glamour.TermRenderer) string {
	mu := common.LockMarkdownRenderer(renderer)
	mu.Lock()
	defer mu.Unlock()
	out, err := renderer.Render(text)
	if err != nil {
		return text
	}
	return trimGlamourMargins(out)
}

// CopyTargetAt returns the number of the box whose Copy button covers the cell
// at (row, col) of the last render.
func (r *replyMarkdown) CopyTargetAt(row, col int) (number int, ok bool) {
	for i, box := range r.boxes {
		if box.topRow == row && col >= box.copyStart && col < box.copyEnd {
			return i + 1, true
		}
	}
	return 0, false
}

// codeBlock returns the code of the numbered box, counting from 1.
func (r *replyMarkdown) codeBlock(number int) (string, bool) {
	if number < 1 || number > len(r.boxes) {
		return "", false
	}
	return r.boxes[number-1].code, true
}
