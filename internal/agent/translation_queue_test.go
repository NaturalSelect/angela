package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func TestReplyTranslationsRunsJobsInOrder(t *testing.T) {
	t.Parallel()
	var queue translationJobs
	var got []int
	for _, n := range []int{1, 2, 3} {
		queue.enqueue(t.Context(), "session", "reply", func(context.Context) string {
			got = append(got, n)
			return ""
		})
	}

	require.NoError(t, queue.wait(t.Context(), "session"))
	require.Equal(t, []int{1, 2, 3}, got)
}

func TestCancelAllDrainsTranslationsAndRejectsNewJobs(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	c.translations.enqueue(c.lifetime, id, "running", func(ctx context.Context) string {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return ""
	})
	awaitScheduling(t, started)
	unexpected := make(chan struct{}, 2)
	late := func(context.Context) string {
		unexpected <- struct{}{}
		return ""
	}
	c.translations.enqueue(c.lifetime, id, "queued", late)
	stopped := make(chan struct{})
	go func() {
		c.CancelAll()
		close(stopped)
	}()
	awaitScheduling(t, cancelled)
	select {
	case <-stopped:
		t.Error("shutdown did not wait for persistence")
	default:
	}
	close(release)
	awaitScheduling(t, stopped)
	c.translations.enqueue(c.lifetime, id, "after shutdown", late)
	require.NoError(t, c.WaitForTranslations(t.Context(), id))
	require.Empty(t, unexpected)
	require.Empty(t, c.translations.snapshot(id))
}

func TestTranslationShutdownCancelsBackgroundCompaction(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	tr, _ := c.newTranslator()
	started := make(chan struct{})
	stopped := make(chan struct{})
	tr.modelFor = func(ctx context.Context, _ string, _ config.TranslationPolicy) (translationCall, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return translationCall{}, ctx.Err()
	}
	tr.scheduleCompaction(id)
	awaitScheduling(t, started)
	c.CancelAll()
	select {
	case <-stopped:
	default:
		t.Fatal("shutdown did not drain the translation compaction")
	}
	tr.scheduleCompaction(id)
	require.Empty(t, tr.jobs.compactions)
}

func TestTranslationDeletionCancelsCompaction(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go c.forgetDeletedSessions(ctx, c.sessions.Subscribe(ctx))
	tr, _ := c.newTranslator()
	started := make(chan struct{})
	tr.modelFor = func(ctx context.Context, _ string, _ config.TranslationPolicy) (translationCall, error) {
		close(started)
		<-ctx.Done()
		return translationCall{}, ctx.Err()
	}
	tr.scheduleCompaction(id)
	awaitScheduling(t, started)
	require.NoError(t, c.sessions.Delete(ctx, id))
	waitTranslationCompaction(t, tr, id)
	tr.jobs.mu.Lock()
	defer tr.jobs.mu.Unlock()
	require.NotContains(t, tr.jobs.compactions, id)
}

func TestTranslationShutdownHonorsDrainDeadline(t *testing.T) {
	t.Parallel()
	var queue translationJobs
	started := make(chan struct{})
	release := make(chan struct{})
	queue.enqueue(t.Context(), "session", "reply", func(context.Context) string {
		close(started)
		<-release
		return ""
	})
	awaitScheduling(t, started)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := queue.shutdown(ctx)
	close(release)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, queue.wait(t.Context(), "session"))
}

func TestReplyTranslationsWaitIsScopedToSession(t *testing.T) {
	t.Parallel()
	var queue translationJobs
	done := make(chan struct{})
	queue.enqueue(t.Context(), "other", "reply", func(context.Context) string {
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
