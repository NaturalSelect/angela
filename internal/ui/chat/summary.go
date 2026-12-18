package chat

import (
	"fmt"
	"math"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

const (
	summaryExpectedTokens     = 15_000
	summaryProgressAtEstimate = 0.90
	// NOTE: Keeps the bar short of full until the summary has finished.
	summaryProgressCap = 0.99
	// NOTE: The bar shrinks toward the minimum on narrow terminals so the
	// line does not wrap.
	summaryProgressBarWidth    = 30
	summaryProgressBarMinWidth = 10

	// NOTE: Shorter tails read as a stray dash rather than a rule.
	summaryDividerMinTail = 3

	summaryExpandHint = " · space to expand"
	resumeHeaderText  = "↳ Resumed: "
)

// SummaryFoldable is an item that follows the summary display setting.
type SummaryFoldable interface {
	// SetSummaryFolded folds the item to its one-line header, or expands it.
	// Items that are not compaction output ignore it.
	SetSummaryFolded(folded bool)
}

var (
	_ SummaryFoldable     = (*AssistantMessageItem)(nil)
	_ SummaryFoldable     = (*UserMessageItem)(nil)
	_ Expandable          = (*UserMessageItem)(nil)
	_ list.MouseClickable = (*UserMessageItem)(nil)
)

// SetSummaryFolded folds a summary message to its one-line header, or
// expands it. It does nothing for any other message.
func (a *AssistantMessageItem) SetSummaryFolded(folded bool) {
	if !a.message.IsSummaryMessage || a.summaryFolded == folded {
		return
	}
	a.summaryFolded = folded
	a.Bump()
}

// toggleSummaryFolded reports whether the summary body is shown afterwards.
func (a *AssistantMessageItem) toggleSummaryFolded() bool {
	a.SetSummaryFolded(!a.summaryFolded)
	return !a.summaryFolded
}

// renderSummary renders the header (a progress bar while streaming, a notice
// when the run was lost), the body when expanded, and any failure banner.
func (a *AssistantMessageItem) renderSummary(width int) string {
	failed := a.message.IsErrorLike() || a.message.IsTruncated()
	canceled := a.message.FinishReason() == message.FinishReasonCanceled

	var sections []string
	switch {
	case !a.message.IsFinished() && a.summaryInterrupted:
		sections = append(sections, a.renderSummaryInterrupted(width))
	case !a.message.IsFinished():
		sections = append(sections, a.renderSummaryProgress(width))
	case !failed && !canceled:
		sections = append(sections, a.renderSummaryHeader(width))
	}
	if !a.summaryFolded && strings.TrimSpace(a.message.Content().Text) != "" {
		a.contentTop = 0
		if len(sections) > 0 {
			// NOTE: The blank row joining the header to the body is part of the offset.
			a.contentTop = lipgloss.Height(strings.Join(sections, "\n\n")) + 1
		}
		sections = append(sections, a.cachedContent(width))
	}
	switch {
	case canceled:
		sections = append(sections, a.sty.Messages.AssistantCanceled.Render("Canceled"))
	case failed:
		sections = append(sections, a.cachedError(width))
	}

	out := strings.Join(sections, "\n\n")
	return a.renderHighlighted(out, width, lipgloss.Height(out))
}

// NOTE: The spinner is not drawn here; its ticks only refresh the timer.
func (a *AssistantMessageItem) renderSummaryProgress(width int) string {
	tokens := summaryStreamedTokens(a.message)
	fraction := summaryProgress(tokens)
	label := " Compacting " + summaryElapsed(a.message)
	stats := fmt.Sprintf("%d%% · ↓%s tokens", int(math.Round(fraction*100)), common.FormatTokensCompact(int64(tokens)))
	left := a.sty.Tool.IconPending.String() + a.sty.Messages.SummaryText.Render(label) + " "
	right := " " + a.sty.Messages.SummaryText.Render(stats)
	spare := width - lipgloss.Width(summaryDividerLead(a.sty)) - lipgloss.Width(left) - lipgloss.Width(right) - summaryDividerMinTail
	cells := min(max(spare, summaryProgressBarMinWidth), summaryProgressBarWidth)
	return summaryDivider(a.sty, left+renderSummaryProgressBar(a.sty, fraction, cells)+right, width)
}

func (a *AssistantMessageItem) renderSummaryInterrupted(width int) string {
	label := a.sty.Tool.IconCancelled.String() + a.sty.Messages.SummaryText.Render(" Compaction interrupted")
	return summaryDivider(a.sty, label, width)
}

func (a *AssistantMessageItem) renderSummaryHeader(width int) string {
	tokens := skills.ApproxTokenCount(a.message.Content().Text)
	fold := styles.FoldOpenIcon
	if a.summaryFolded {
		fold = styles.FoldClosedIcon
	}
	label := a.sty.Messages.SummaryText.Render(fold+" ") + a.sty.Tool.IconSuccess.String() +
		a.sty.Messages.SummaryText.Render(fmt.Sprintf(" Context compacted · ~%s tokens", common.FormatTokensCompact(int64(tokens))))
	// NOTE: The arrow already marks the line as foldable; spelling out the key
	// on every unselected summary is noise.
	if a.summaryFolded && a.focused {
		label += a.sty.Messages.ThinkingTruncationHint.Render(summaryExpandHint)
	}
	return summaryDivider(a.sty, label, width)
}

// summaryDivider draws the header as a rule across the transcript, because a
// compaction is the boundary between the context before it and after it.
// The rule is dropped when the label leaves no room for it.
func summaryDivider(sty *styles.Styles, label string, width int) string {
	lead := summaryDividerLead(sty)
	tail := width - lipgloss.Width(lead) - lipgloss.Width(label) - 1
	if tail < summaryDividerMinTail {
		return lead + label
	}
	return lead + label + " " + sty.Section.Line.Render(strings.Repeat(styles.SectionSeparator, tail))
}

func summaryDividerLead(sty *styles.Styles) string {
	return sty.Section.Line.Render(strings.Repeat(styles.SectionSeparator, 2)) + " "
}

// NOTE: The turn timer would also count the turn that triggered the summary.
func summaryElapsed(msg *message.Message) string {
	return common.FormatDuration(time.Since(time.Unix(msg.CreatedAt, 0)))
}

// NOTE: Reasoning counts too, since usage is only reported when the step ends.
func summaryStreamedTokens(msg *message.Message) int {
	return skills.ApproxTokenCount(msg.ReasoningContent().Thinking) +
		skills.ApproxTokenCount(msg.Content().Text)
}

func summaryProgress(tokens int) float64 {
	linear := float64(tokens) * summaryProgressAtEstimate / summaryExpectedTokens
	if tokens <= summaryExpectedTokens {
		return linear
	}

	// NOTE: Match the linear slope at the estimate, then slow down.
	const remaining = 1 - summaryProgressAtEstimate
	excess := linear - summaryProgressAtEstimate
	return min(summaryProgressCap, 1-remaining/(1+excess/remaining))
}

func renderSummaryProgressBar(sty *styles.Styles, fraction float64, cells int) string {
	filled := min(int(fraction*float64(cells)), cells)
	return sty.Messages.SummaryProgressFilled.Render(strings.Repeat("▰", filled)) +
		sty.Messages.SummaryProgressEmpty.Render(strings.Repeat("▱", cells-filled))
}
