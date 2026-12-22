package message

import "github.com/NaturalSelect/angela/internal/reminder"

// NOTE: Keep only the rendered text, not a live reference to the input source.
type PromptContext string

// NOTE: Use visible history so undo and compaction reset deduplication.
func LastPromptContext(msgs []Message) PromptContext {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !msgs[i].IsReminder() {
			continue
		}
		if text, ok := reminder.PersistedPromptContext(msgs[i].Content().Text); ok {
			return PromptContext(text)
		}
	}
	return ""
}

// NOTE: Advance the returned context only after the prompt commits.
func (c PromptContext) AppendTo(notices []string, last PromptContext) ([]string, PromptContext) {
	if c == "" || c == last {
		return notices, last
	}
	return append(notices, reminder.Wrap(string(c))), c
}
