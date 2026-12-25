package chat

import (
	"encoding/json"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

// QuestionToolMessageItem renders question tool calls in the chat.
type QuestionToolMessageItem struct {
	*baseToolMessageItem
	view *QuestionToolRenderContext
}

func (q *QuestionToolMessageItem) SetShowTranslation(show bool) {
	if q.view.showTranslation != show {
		q.view.showTranslation = show
		q.clearCache()
		q.Bump()
	}
}

func (q *QuestionToolMessageItem) HandleKeyEvent(key tea.KeyMsg) (bool, tea.Cmd) {
	return handleToolCopy(key, q.formatToolForCopy)
}

func (q *QuestionToolMessageItem) formatToolForCopy() string {
	if display := q.view.translatedResult(q.result); display != "" {
		return display
	}
	return q.baseToolMessageItem.formatToolForCopy()
}

var _ ToolMessageItem = (*QuestionToolMessageItem)(nil)

// NewQuestionToolMessageItem creates a new [QuestionToolMessageItem].
func NewQuestionToolMessageItem(
	sty *styles.Styles,
	toolCall message.ToolCall,
	result *message.ToolResult,
	canceled bool,
) ToolMessageItem {
	view := &QuestionToolRenderContext{}
	return &QuestionToolMessageItem{baseToolMessageItem: newBaseToolMessageItem(sty, toolCall, result, view, canceled), view: view}
}

// QuestionToolRenderContext renders question tool messages.
type QuestionToolRenderContext struct{ showTranslation bool }

func (q *QuestionToolRenderContext) translatedResult(result *message.ToolResult) string {
	if !q.showTranslation || result == nil || result.Metadata == "" {
		return ""
	}
	var meta tools.QuestionResponseMetadata
	if json.Unmarshal([]byte(result.Metadata), &meta) != nil {
		return ""
	}
	return meta.Display
}

// RenderTool implements the [ToolRenderer] interface.
func (q *QuestionToolRenderContext) RenderTool(sty *styles.Styles, width int, opts *ToolRenderOpts) string {
	cappedWidth := cappedMessageWidth(width)
	if opts.IsPending() {
		return pendingTool(sty, toolnames.Question, opts.Anim, opts.Compact)
	}

	var params tools.QuestionParams
	if err := json.Unmarshal([]byte(opts.ToolCall.Input), &params); err != nil {
		return toolErrorContent(sty, &message.ToolResult{Content: "Invalid parameters"}, cappedWidth)
	}

	display := q.translatedResult(opts.Result)
	if display != "" && len(params.Questions) > 0 {
		if blocks := parseQuestionBlocks(display); len(blocks) > 0 {
			params.Questions[0].Question = blocks[0].question
		}
	}
	headerText := questionSummary(params)
	header := toolHeader(sty, opts.Status, toolnames.Question, cappedWidth, opts, headerText)
	if opts.Compact {
		return header
	}

	if earlyState, ok := toolEarlyStateContent(sty, opts, cappedWidth); ok {
		return joinToolParts(header, earlyState)
	}

	if opts.HasEmptyResult() {
		return header
	}

	translated := display != ""
	if !translated {
		display = opts.Result.Content
	}
	body := formatQuestionAnswers(sty, display, cappedWidth-toolBodyLeftPaddingTotal, translated)
	if body == "" {
		return header
	}

	return joinToolParts(header, sty.Tool.Body.Render(body))
}

// questionSummary builds a short header summary from the question params.
func questionSummary(params tools.QuestionParams) string {
	n := len(params.Questions)
	if n == 0 {
		return ""
	}
	if n == 1 {
		return ansi.Truncate(params.Questions[0].Question, 60, "…")
	}
	first := ansi.Truncate(params.Questions[0].Question, 40, "…")
	return fmt.Sprintf("%s (+%d more)", first, n-1)
}

// questionBlock holds a parsed Q&A block from the tool result.
type questionBlock struct {
	question string
	answer   string
	notes    []string
}

// parseQuestionBlocks splits the tool result into per-question blocks,
// correctly handling the Notes subsection within each block.
func parseQuestionBlocks(content string) []questionBlock {
	// Split on "QN: " boundaries rather than \n\n since notes
	// introduce extra \n\n within a single question block.
	var rawBlocks []string
	lines := strings.Split(content, "\n")
	var current []string
	for _, line := range lines {
		if strings.HasPrefix(line, "Q") && len(current) > 0 {
			rest := strings.TrimPrefix(line, "Q")
			if idx := strings.IndexByte(rest, ':'); idx > 0 {
				allDigits := true
				for _, c := range rest[:idx] {
					if c < '0' || c > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					rawBlocks = append(rawBlocks, strings.Join(current, "\n"))
					current = nil
				}
			}
		}
		current = append(current, line)
	}
	if len(current) > 0 {
		rawBlocks = append(rawBlocks, strings.Join(current, "\n"))
	}

	blocks := make([]questionBlock, 0, len(rawBlocks))
	for _, raw := range rawBlocks {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}

		var b questionBlock

		// Strip the "QN: <question>\n" prefix.
		if nlIdx := strings.IndexByte(raw, '\n'); nlIdx >= 0 {
			b.question = strings.TrimSpace(raw[:nlIdx])
			// Remove the "QN: " prefix from the question text.
			if colonIdx := strings.Index(b.question, ": "); colonIdx >= 0 {
				b.question = b.question[colonIdx+2:]
			}
			raw = raw[nlIdx+1:]
		}

		// Split off notes section if present.
		if notesIdx := strings.Index(raw, "\n\nNotes:"); notesIdx >= 0 {
			b.answer = strings.TrimSpace(raw[:notesIdx])
			notesRaw := raw[notesIdx+len("\n\nNotes:"):]
			for _, noteLine := range strings.Split(notesRaw, "\n") {
				noteLine = strings.TrimSpace(noteLine)
				if strings.HasPrefix(noteLine, "- ") {
					b.notes = append(b.notes, strings.TrimPrefix(noteLine, "- "))
				}
			}
		} else {
			b.answer = strings.TrimSpace(raw)
		}

		blocks = append(blocks, b)
	}

	return blocks
}

// formatQuestionAnswers parses the tool result and formats answers with
// styling for display in the chat body.
func formatQuestionAnswers(sty *styles.Styles, content string, width int, translated bool) string {
	if content == "" {
		return ""
	}

	blocks := parseQuestionBlocks(content)
	if len(blocks) == 0 {
		return ""
	}

	var lines []string
	for _, b := range blocks {
		icon := sty.Tool.IconSuccess.Render()
		answer := styleAnswer(sty, b.answer, translated)

		// Show question text in subtle style, answer on same line.
		qText := sty.Tool.TodoStatusNote.Render(b.question)
		line := fmt.Sprintf("%s %s %s", icon, qText, answer)
		line = ansi.Truncate(line, width, "…")
		lines = append(lines, line)

		for _, note := range b.notes {
			noteLine := sty.Tool.TodoStatusNote.Render("  ╰ " + note)
			noteLine = ansi.Truncate(noteLine, width, "…")
			lines = append(lines, noteLine)
		}
	}

	return strings.Join(lines, "\n")
}

// styleAnswer extracts the meaningful part of an answer string and styles it.
// An answer may span multiple lines (e.g. multi-choice selections plus a
// custom fill-in), so each line is styled independently and rejoined.
func styleAnswer(sty *styles.Styles, answer string, translated bool) string {
	answer = strings.TrimSpace(answer)
	lines := strings.Split(answer, "\n")
	styled := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		styled = append(styled, styleAnswerLine(sty, line, translated))
	}
	return strings.Join(styled, sty.Tool.TodoStatusNote.Render(", "))
}

// styleAnswerLine styles a single answer line.
func styleAnswerLine(sty *styles.Styles, answer string, translated bool) string {
	switch {
	case answer == "User answered: yes":
		return sty.Tool.TodoCompletedIcon.Render("Yes")
	case answer == "User answered: no":
		return sty.Tool.StateCancelled.Render("No")
	case strings.HasPrefix(answer, "User selected:"):
		selected := strings.TrimPrefix(answer, "User selected: ")
		if !translated {
			var ids []string
			if json.Unmarshal([]byte(selected), &ids) == nil {
				selected = strings.Join(ids, ", ")
			}
		}
		return sty.Tool.ParamMain.Render(selected)
	case strings.HasPrefix(answer, "User provided:"):
		text := strings.TrimPrefix(answer, "User provided: ")
		return sty.Tool.ParamMain.Render(text)
	case answer == "User skipped this question":
		return sty.Tool.StateCancelled.Render("Skipped")
	default:
		return answer
	}
}
