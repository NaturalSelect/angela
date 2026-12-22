package message

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestLastPromptContext(t *testing.T) {
	t.Parallel()

	first := reminder.EditorNotice(reminder.EditorContext{ActiveFile: "a.go"})
	second := reminder.EditorNotice(reminder.EditorContext{ActiveFile: "b.go"})
	user := func(text string) Message {
		return Message{Role: User, Parts: []ContentPart{TextContent{Text: text}}}
	}
	withAttachment := user(reminder.Wrap(first))
	withAttachment.Parts = append(withAttachment.Parts, BinaryContent{})
	history := []Message{
		user(reminder.Wrap(first)), user("one"),
		user(reminder.Wrap(second)), user("two"),
		user(reminder.Wrap("unrelated")), user(first), withAttachment,
	}
	require.Empty(t, LastPromptContext(nil))
	require.Empty(t, LastPromptContext(history[4:]))
	require.Equal(t, PromptContext(first), LastPromptContext(history[:2]))
	last := LastPromptContext(history)
	require.Equal(t, PromptContext(second), last)
	notices, next := PromptContext(second).AppendTo(nil, last)
	require.Empty(t, notices)
	require.Equal(t, last, next)
	notices, next = PromptContext(first).AppendTo(nil, last)
	require.Equal(t, []string{reminder.Wrap(first)}, notices)
	require.Equal(t, PromptContext(first), next)
}
