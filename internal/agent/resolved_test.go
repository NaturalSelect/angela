package agent

import (
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func TestLendPrefixSendsTheToolsButRunsNone(t *testing.T) {
	t.Parallel()

	var runs atomic.Int32
	tool := newCountingTool("counter", &runs)
	host := resolvedAgent{
		ID:           "host",
		SystemPrompt: "HOST SYSTEM PROMPT",
		FormalTools:  []fantasy.AgentTool{tool},
		ActualTools:  []fantasy.AgentTool{tool},
	}

	lent := host.lendPrefix("INSTRUCTIONS")

	require.True(t, lent.inheritsPrefix())
	require.Equal(t, "HOST SYSTEM PROMPT", lent.SystemPrompt)
	require.Equal(t, host.FormalTools, lent.FormalTools)
	require.Empty(t, lent.ActualTools)
	require.Equal(t, "INSTRUCTIONS", lent.SupplementalPrompt)

	require.False(t, host.inheritsPrefix(), "lending must not change the host")
	require.Len(t, host.ActualTools, 1)
}

func TestComposeUserPrompt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		supplemental string
		want         string
	}{
		{name: "normal turn", supplemental: "", want: "the text"},
		{name: "borrowed prefix", supplemental: "INSTRUCTIONS", want: "INSTRUCTIONS\n\nthe text"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := resolvedAgent{SupplementalPrompt: tt.supplemental}
			require.Equal(t, tt.want, r.composeUserPrompt("the text"))
		})
	}
}
