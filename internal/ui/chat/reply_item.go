package chat

import (
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

const (
	codeBlockCopiedMessage  = "Code block copied to clipboard"
	codeBlockCopiedDuration = 1500 * time.Millisecond
)

// NOTE: The sequence keeps an older timer from clearing a later copy.
type CodeBlockCopiedExpiredMsg struct {
	ItemID string
	Seq    int
}

type replyMessageItem struct {
	*list.Versioned
	*highlightableMessageItem
	*cachedMessageItem
	*focusableMessageItem

	sty        *styles.Styles
	reply      replyMarkdown
	contentTop int
	copiedSeq  int
}

func newReplyMessageItem(sty *styles.Styles) replyMessageItem {
	v := list.NewVersioned()
	return replyMessageItem{
		Versioned:                v,
		highlightableMessageItem: defaultHighlighter(sty, v),
		cachedMessageItem:        &cachedMessageItem{},
		focusableMessageItem:     newFocusableMessageItem(v),
		sty:                      sty,
	}
}

func (r *replyMessageItem) clearCache() {
	r.cachedMessageItem.clearCache()
	r.reply.Reset()
}

func (r *replyMessageItem) renderReply(content string, width int, finished bool) string {
	renderer := common.MarkdownRenderer(r.sty, width)
	return r.reply.Render(r.sty, content, width, renderer, finished)
}

func (r *replyMessageItem) codeBlockAt(x, y int) int {
	number, _ := r.reply.CopyTargetAt(y-r.contentTop, x-MessageLeftPaddingTotal)
	return number
}

func codeBlockNumberForKey(key string) int {
	if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		return int(key[0] - '0')
	}
	return 0
}

func (r *replyMessageItem) copyBlock(itemID string, number int) tea.Cmd {
	code, ok := r.reply.codeBlock(number)
	if !ok {
		return nil
	}
	r.copiedSeq++
	r.setCopiedBlock(number)
	return tea.Batch(
		common.CopyToClipboard(code, codeBlockCopiedMessage),
		expireCodeBlockCopied(itemID, r.copiedSeq),
	)
}

func (r *replyMessageItem) setCopiedBlock(number int) {
	r.reply.copied = number
	// NOTE: Keep the block layout and cached segments for the next render.
	r.cachedMessageItem.clearCache()
	r.Bump()
}

func expireCodeBlockCopied(itemID string, seq int) tea.Cmd {
	return tea.Tick(codeBlockCopiedDuration, func(time.Time) tea.Msg {
		return CodeBlockCopiedExpiredMsg{ItemID: itemID, Seq: seq}
	})
}

func (r *replyMessageItem) ExpireCodeBlockCopied(seq int) {
	if seq == r.copiedSeq && r.reply.copied != 0 {
		r.setCopiedBlock(0)
	}
}
