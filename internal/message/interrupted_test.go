package message

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWrapInterruptedPromptIsIdempotent(t *testing.T) {
	t.Parallel()

	once := WrapInterruptedPrompt("fix the build")
	require.Contains(t, once, "fix the build")
	require.Equal(t, once, WrapInterruptedPrompt(once))
}

func TestIsInterruptedResume(t *testing.T) {
	t.Parallel()

	text := func(role MessageRole, s string) *Message {
		return &Message{Role: role, Parts: []ContentPart{TextContent{Text: s}}}
	}
	tests := []struct {
		name string
		msg  *Message
		want bool
	}{
		{"wrapped user prompt", text(User, WrapInterruptedPrompt("fix the build")), true},
		{"typed user prompt", text(User, "fix the build"), false},
		{"wrapper quoted mid-text", text(User, "see: "+WrapInterruptedPrompt("x")), false},
		{"assistant echoing the wrapper", text(Assistant, WrapInterruptedPrompt("x")), false},
		{"no text", &Message{Role: User}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, tt.msg.IsInterruptedResume())
		})
	}
}
