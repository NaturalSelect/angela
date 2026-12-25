package message

// NOTE: Context travels with the submission, not with a recovered draft.
type QueuedPrompt struct {
	Prompt      string
	Generated   bool
	Attachments []Attachment
	Context     PromptContext
}
