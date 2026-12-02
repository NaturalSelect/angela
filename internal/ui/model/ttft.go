package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// TTFTDistribution summarizes the per-step time to first token across a
// session's qualifying assistant steps: those with a Finish part
// carrying a recorded TTFT, the same eligibility guard common.StepTTFT
// applies to a single step. All values are in milliseconds.
type TTFTDistribution struct {
	// QualifyingSteps and TotalSteps let callers report how many of
	// the session's assistant steps the distribution is based on.
	QualifyingSteps int
	TotalSteps      int
	Min             float64
	P10             float64
	Median          float64
	// P90 sits near the slow end of the distribution, so it is the
	// useful one for spotting a degraded tail.
	P90 float64
	Max float64
}

// computeTTFTDistribution reports the time-to-first-token distribution
// across msgs' qualifying assistant steps, alongside how many of the
// session's assistant steps qualified. ok is false when none qualify,
// in which case dist carries no usable timing data (TotalSteps is still
// set).
func computeTTFTDistribution(msgs []*message.Message) (dist TTFTDistribution, ok bool) {
	var values []float64
	for _, msg := range msgs {
		if msg == nil || msg.Role != message.Assistant {
			continue
		}
		dist.TotalSteps++
		if ttft, ttftOK := common.StepTTFT(msg); ttftOK {
			values = append(values, float64(ttft.Milliseconds()))
		}
	}
	if len(values) == 0 {
		return dist, false
	}

	slices.Sort(values)
	dist.QualifyingSteps = len(values)
	dist.Min = values[0]
	dist.Max = values[len(values)-1]
	dist.Median = tpsMedian(values)
	dist.P10 = values[tpsPercentileIndex(len(values), 0.1)]
	dist.P90 = values[tpsPercentileIndex(len(values), 0.9)]
	return dist, true
}

// ttftNoticeSeq provides unique IDs for TTFT distribution notices,
// mirroring tpsNoticeSeq, so running the command more than once in the
// same session does not collide with the previous notice's item ID.
var ttftNoticeSeq atomic.Int64

// ttftComputedMsg carries the result of computing a session's TTFT
// distribution, fetched off the Update goroutine.
type ttftComputedMsg struct {
	sessionID string
	dist      TTFTDistribution
	ok        bool
	totalMs   int64
	stepCount int64
}

// showTTFT fetches the current session's messages and reports the
// time-to-first-token distribution across its qualifying assistant steps
// as an in-memory chat notice, mirroring showTPS.
func (m *UI) showTTFT() tea.Cmd {
	if !m.hasSession() {
		return nil
	}

	sessionID, totalMs, stepCount := m.session.ID, m.session.TTFTTotalMs, m.session.TTFTStepCount
	return func() tea.Msg {
		msgs, err := m.com.Workspace.ListMessages(context.Background(), sessionID)
		if err != nil {
			return util.ReportError(err)()
		}
		msgPtrs := make([]*message.Message, len(msgs))
		for i := range msgs {
			msgPtrs[i] = &msgs[i]
		}
		dist, ok := computeTTFTDistribution(msgPtrs)
		return ttftComputedMsg{
			sessionID: sessionID,
			dist:      dist,
			ok:        ok,
			totalMs:   totalMs,
			stepCount: stepCount,
		}
	}
}

// appendTTFTNotice appends dist (or a "not enough data" notice when ok
// is false) to the chat as an in-memory notice, mirroring
// appendTPSNotice: the snapshot is never written to the session's
// message history.
func (m *UI) appendTTFTNotice(dist TTFTDistribution, ok bool, totalMs, stepCount int64) tea.Cmd {
	t := m.com.Styles
	item := chat.NewSystemNoticeItem(t, &message.Message{
		ID:   fmt.Sprintf("ttft-notice-%d", ttftNoticeSeq.Add(1)),
		Role: message.System,
		Parts: []message.ContentPart{
			message.TextContent{Text: formatTTFTDistribution(dist, ok, totalMs, stepCount)},
		},
	})
	m.chat.AppendMessages(item)
	return m.chat.ScrollToBottomAndAnimate()
}

// ttftBarLine renders one "label: [bar] 820ms" distribution row, scaled
// against the distribution's own max. A longer bar means a slower first
// token, the opposite of a tok/s bar.
func ttftBarLine(label string, valueMs, maxMs float64) string {
	value := time.Duration(valueMs * float64(time.Millisecond))
	return fmt.Sprintf("%-*s [%s] %s", tpsBarLabelWidth, label+":", tpsBar(valueMs, maxMs), common.FormatTTFT(value))
}

// formatTTFTDistribution renders a session-wide average TTFT line,
// computed via common.AverageTTFT from totalMs/stepCount (the session's
// cumulative counters), followed by dist as a row of bar charts (one
// per statistic), or a "not enough data yet" notice when ok is false.
// The average line reads "avg n/a" when the session has no usable
// cumulative data yet.
func formatTTFTDistribution(dist TTFTDistribution, ok bool, totalMs, stepCount int64) string {
	avgLine := "avg n/a"
	if avg, avgOK := common.AverageTTFT(totalMs, stepCount); avgOK {
		avgLine = fmt.Sprintf("avg %s TTFT (over %d steps)", common.FormatTTFT(avg), stepCount)
	}

	if !ok {
		if dist.TotalSteps == 0 {
			return avgLine + "\nNo assistant steps in this session yet."
		}
		return fmt.Sprintf(
			"%s\nNot enough data yet: 0 of %d assistant step(s) have a TTFT recorded (steps without timing data excluded).",
			avgLine, dist.TotalSteps,
		)
	}
	rows := []string{
		ttftBarLine("min", dist.Min, dist.Max),
		ttftBarLine("p10", dist.P10, dist.Max),
		ttftBarLine("median", dist.Median, dist.Max),
		ttftBarLine("p90", dist.P90, dist.Max),
		ttftBarLine("max", dist.Max, dist.Max),
	}
	return fmt.Sprintf(
		"%s\nBased on %d of %d assistant steps (steps without timing data excluded)\n%s",
		avgLine, dist.QualifyingSteps, dist.TotalSteps, strings.Join(rows, "\n"),
	)
}
