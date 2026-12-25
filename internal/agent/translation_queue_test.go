package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplyTranslationsRunsJobsInOrder(t *testing.T) {
	t.Parallel()
	var queue replyTranslations
	var got []int
	for _, n := range []int{1, 2, 3} {
		queue.enqueue("session", "reply", func() string {
			got = append(got, n)
			return ""
		})
	}

	require.NoError(t, queue.wait(t.Context(), "session"))
	require.Equal(t, []int{1, 2, 3}, got)
}

func TestReplyTranslationsWaitIsScopedToSession(t *testing.T) {
	t.Parallel()
	var queue replyTranslations
	done := make(chan struct{})
	queue.enqueue("other", "reply", func() string {
		<-done
		return ""
	})

	require.NoError(t, queue.wait(t.Context(), "session"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, queue.wait(ctx, "other"), context.Canceled)
	close(done)
	require.NoError(t, queue.wait(t.Context(), "other"))
}
