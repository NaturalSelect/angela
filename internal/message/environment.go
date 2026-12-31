package message

import "github.com/NaturalSelect/angela/internal/reminder"

// NOTE: Date and HEAD can change independently. Only visible reminders
// count, so undo and compaction also restore the right comparison point.
func LastTurnEnvironment(msgs []Message) reminder.TurnEnvironment {
	var last reminder.TurnEnvironment
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := &msgs[i]
		if msg.IsSummaryMessage || !msg.IsReminder() {
			continue
		}
		snapshot, ok := reminder.ParseEnvironmentNotice(msg.Content().Text)
		if !ok {
			continue
		}
		if last.Date == "" {
			last.Date = snapshot.Date
		}
		if !last.Git.Available() {
			last.Git = snapshot.Git
		}
		if last.Date != "" && last.Git.Available() {
			break
		}
	}
	return last
}
