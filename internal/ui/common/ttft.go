package common

import (
	"fmt"
	"time"

	"github.com/NaturalSelect/angela/internal/message"
)

// StepTTFT reports the time to first token for a single agent step: the
// time from the model request being sent to the first streamed model
// output. It is ineligible (ok=false) when the message has no Finish
// part or the recorded value is unset (0), which covers older messages,
// cancellations, errors, and summary messages that never went through
// OnStepFinish.
func StepTTFT(msg *message.Message) (ttft time.Duration, ok bool) {
	if msg == nil {
		return 0, false
	}
	finish := msg.FinishPart()
	if finish == nil || finish.TTFTMs <= 0 {
		return 0, false
	}
	return time.Duration(finish.TTFTMs) * time.Millisecond, true
}

// AverageTTFT reports the mean time to first token across an accumulated
// total and step count, rounded to the nearest millisecond. It is used
// for a session-wide average (see session.Session.TTFTTotalMs /
// TTFTStepCount), as opposed to StepTTFT which reports a single step.
func AverageTTFT(totalMs, stepCount int64) (ttft time.Duration, ok bool) {
	if totalMs <= 0 || stepCount <= 0 {
		return 0, false
	}
	meanMs := (totalMs + stepCount/2) / stepCount
	return time.Duration(meanMs) * time.Millisecond, true
}

// FormatTTFT renders a time to first token. Unlike FormatDuration it
// keeps sub-second precision, since a typical TTFT is well under a
// minute.
func FormatTTFT(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return FormatDuration(d)
	}
}
