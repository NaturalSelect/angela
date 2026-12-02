package common

import (
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/stretchr/testify/require"
)

func TestStepTTFT(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		msg      *message.Message
		wantTTFT time.Duration
		wantOK   bool
	}{
		{
			name: "qualifies: recorded TTFT",
			msg: &message.Message{
				Parts: []message.ContentPart{message.Finish{TTFTMs: 820}},
			},
			wantTTFT: 820 * time.Millisecond,
			wantOK:   true,
		},
		{
			name: "excluded: TTFT unset (unknown)",
			msg: &message.Message{
				Parts: []message.ContentPart{message.Finish{GenDurationMs: 5000, OutputTokens: 100}},
			},
			wantOK: false,
		},
		{
			name:   "excluded: no finish part",
			msg:    &message.Message{Parts: []message.ContentPart{message.TextContent{Text: "hi"}}},
			wantOK: false,
		},
		{
			name:   "excluded: nil message",
			msg:    nil,
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ttft, ok := StepTTFT(tt.msg)
			require.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				require.Equal(t, tt.wantTTFT, ttft)
			}
		})
	}
}

func TestAverageTTFT(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		totalMs   int64
		stepCount int64
		want      time.Duration
		wantOK    bool
	}{
		{name: "exact mean", totalMs: 3000, stepCount: 3, want: time.Second, wantOK: true},
		{name: "rounds up to the nearest ms", totalMs: 1001, stepCount: 3, want: 334 * time.Millisecond, wantOK: true},
		{name: "rounds down to the nearest ms", totalMs: 1000, stepCount: 3, want: 333 * time.Millisecond, wantOK: true},
		{name: "excluded: no steps", totalMs: 0, stepCount: 0, wantOK: false},
		{name: "excluded: zero total", totalMs: 0, stepCount: 4, wantOK: false},
		{name: "excluded: zero count", totalMs: 500, stepCount: 0, wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ttft, ok := AverageTTFT(tt.totalMs, tt.stepCount)
			require.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				require.Equal(t, tt.want, ttft)
			}
		})
	}
}

func TestFormatTTFT(t *testing.T) {
	t.Parallel()

	tests := []struct {
		d    time.Duration
		want string
	}{
		{d: 850 * time.Millisecond, want: "850ms"},
		{d: 999 * time.Millisecond, want: "999ms"},
		{d: time.Second, want: "1.0s"},
		{d: 1250 * time.Millisecond, want: "1.2s"},
		{d: 12 * time.Second, want: "12.0s"},
		{d: 75 * time.Second, want: "1m 15s"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, FormatTTFT(tt.d))
		})
	}
}
