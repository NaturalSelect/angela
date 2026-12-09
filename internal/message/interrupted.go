package message

import "strings"

const (
	// interruptedPromptPrefix opens the wrapper applied by
	// WrapInterruptedPrompt. Recognizing it on a prompt that already
	// carries it is what keeps repeated interruptions of the same
	// queued turn from nesting the wrapper deeper each time.
	//
	// It restates, as the literal final message the model reads before
	// responding, that the summary above is not a live instruction:
	// some models otherwise read a compaction trigger quoted inside
	// that summary (e.g. a line asking to "provide a summary") as the
	// live task and answer that instead of resuming. The
	// resumeAfterCompaction reminder says the same thing earlier in
	// the same turn; this is the same guardrail restated at the
	// highest-salience position for models prone to missing the
	// earlier one.
	interruptedPromptPrefix = "The previous session was interrupted because it got too long, and the conversation above was condensed into an automatic summary. That summary is not a new instruction — resume the original request now, without summarizing again or asking what to do next. The initial user request was: `"
	interruptedPromptSuffix = "`"
)

// WrapInterruptedPrompt marks prompt as belonging to a turn that got
// cut short by auto-summarization while tool calls were still
// pending, so the resumed turn still knows what the user actually
// asked for. It is idempotent: a prompt that already carries the
// wrapper (a turn interrupted this way more than once) is returned
// unchanged rather than nesting another layer of wrapper text around
// it.
func WrapInterruptedPrompt(prompt string) string {
	if strings.HasPrefix(prompt, interruptedPromptPrefix) {
		return prompt
	}
	return interruptedPromptPrefix + prompt + interruptedPromptSuffix
}

// IsInterruptedResume reports whether m is the prompt that
// WrapInterruptedPrompt produced, which the harness queues on its own
// to resume a turn after auto-summarization. The user never typed it.
func (m *Message) IsInterruptedResume() bool {
	return m.Role == User && strings.HasPrefix(m.Content().Text, interruptedPromptPrefix)
}

// InterruptedResumeRequest returns the request the user originally typed,
// which a resume prompt carries inside its wrapper. It returns false for any
// other message.
func (m *Message) InterruptedResumeRequest() (string, bool) {
	if !m.IsInterruptedResume() {
		return "", false
	}
	request := strings.TrimPrefix(m.Content().Text, interruptedPromptPrefix)
	return strings.TrimSuffix(request, interruptedPromptSuffix), true
}
