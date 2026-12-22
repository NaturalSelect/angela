package message

// NOTE: Context travels with the submission, not with a recovered draft.
type QueuedPrompt struct {
	Prompt      string
	Attachments []Attachment
	Context     PromptContext
}
