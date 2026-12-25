package session

import (
	"sync"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEstimatedUsageStateSurvivesFetchModifySave(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.EstimatedUsage = true

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.True(t, saved.EstimatedUsage)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, fetched.EstimatedUsage)

	fetched.Todos = []Todo{{
		Content:    "Check estimate state",
		Status:     TodoStatusInProgress,
		ActiveForm: "Checking estimate state",
	}}

	updated, err := sessions.Save(t.Context(), fetched)
	require.NoError(t, err)
	require.True(t, updated.EstimatedUsage)

	refetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, refetched.EstimatedUsage)
}

func TestPartialUpdatesReportMissingSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	conn, err := db.Connect(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dir)) })
	sessions := NewService(db.New(conn), conn)
	require.ErrorIs(t, sessions.Rename(ctx, "missing", "title"), ErrSessionNotFound)
	require.ErrorIs(t, sessions.UpdateTodos(ctx, "missing", nil), ErrSessionNotFound)
}

func TestEstimatedUsageStateCanBeClearedByExplicitSave(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.EstimatedUsage = true

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.True(t, saved.EstimatedUsage)

	saved.EstimatedUsage = false
	updated, err := sessions.Save(t.Context(), saved)
	require.NoError(t, err)
	require.False(t, updated.EstimatedUsage)

	refetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.False(t, refetched.EstimatedUsage)
}

// AddCost is applied to ancestors while their own turn is writing title,
// tokens and todos. It must therefore write cost and nothing else — the
// Get-add-Save it replaced carried a whole stale row back to SQLite.
func TestAddCostWritesOnlyTheCost(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "original title")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.Cost = 0.25
	created.Todos = []Todo{{
		Content:    "keep me",
		Status:     TodoStatusInProgress,
		ActiveForm: "keeping me",
	}}
	before, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)

	require.NoError(t, sessions.AddCost(t.Context(), created.ID, 0.75))

	after, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)

	require.InDelta(t, 1.0, after.Cost, 1e-9)
	require.Equal(t, before.Title, after.Title)
	require.Equal(t, before.PromptTokens, after.PromptTokens)
	require.Equal(t, before.CompletionTokens, after.CompletionTokens)
	require.Equal(t, before.Todos, after.Todos)
	require.Equal(t, before.SummaryMessageID, after.SummaryMessageID)
}

// A cost roll-up onto a session that is already gone must say so rather
// than silently discarding the amount.
func TestAddCostOnAMissingSessionReportsIt(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	err = sessions.AddCost(t.Context(), "no-such-session", 0.5)
	require.ErrorIs(t, err, ErrSessionNotFound)
}

// AddUsage lands on sessions whose own turn is writing the title, the
// context-window counters and the todos, so it must touch the cost and
// the lifetime counters and nothing else.
func TestAddUsageWritesOnlyCostAndLifetimeCounters(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "original title")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.Cost = 0.25
	created.CacheReadTokens = 10
	created.CacheCreationTokens = 20
	created.UncachedInputTokens = 30
	created.GenOutputTokens = 40
	created.GenDurationMs = 5000
	created.Todos = []Todo{{
		Content:    "keep me",
		Status:     TodoStatusInProgress,
		ActiveForm: "keeping me",
	}}
	before, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)

	require.NoError(t, sessions.AddUsage(t.Context(), Session{
		ID:                  created.ID,
		Title:               "ignored title",
		PromptTokens:        999,
		CompletionTokens:    999,
		Cost:                0.75,
		CacheReadTokens:     1,
		CacheCreationTokens: 2,
		UncachedInputTokens: 3,
		GenOutputTokens:     4,
		GenDurationMs:       500,
	}))

	after, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)

	require.InDelta(t, 1.0, after.Cost, 1e-9)
	require.EqualValues(t, 11, after.CacheReadTokens)
	require.EqualValues(t, 22, after.CacheCreationTokens)
	require.EqualValues(t, 33, after.UncachedInputTokens)
	require.EqualValues(t, 44, after.GenOutputTokens)
	require.EqualValues(t, 5500, after.GenDurationMs)

	require.Equal(t, before.Title, after.Title)
	require.Equal(t, before.PromptTokens, after.PromptTokens)
	require.Equal(t, before.CompletionTokens, after.CompletionTokens)
	require.Equal(t, before.Todos, after.Todos)
}

func TestAddUsageOnAMissingSessionReportsIt(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	err = sessions.AddUsage(t.Context(), Session{ID: "no-such-session", GenOutputTokens: 1})
	require.ErrorIs(t, err, ErrSessionNotFound)
}

// GenOutputTokens and GenDurationMs are lifetime generation-rate
// counters, distinct from the context-window PromptTokens/
// CompletionTokens pair. Save must write them through and a fresh
// fetch must read back exactly what was written.
func TestSaveAndFetchPersistGenStats(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "gen stats")
	require.NoError(t, err)
	require.Zero(t, created.GenOutputTokens)
	require.Zero(t, created.GenDurationMs)

	created.GenOutputTokens = 12345
	created.GenDurationMs = 67890

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.EqualValues(t, 12345, saved.GenOutputTokens)
	require.EqualValues(t, 67890, saved.GenDurationMs)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.EqualValues(t, 12345, fetched.GenOutputTokens)
	require.EqualValues(t, 67890, fetched.GenDurationMs)
}

// TTFTTotalMs and TTFTStepCount are lifetime time-to-first-token
// counters, accumulated and persisted the same way as GenOutputTokens/
// GenDurationMs. Save must write them through and a fresh fetch must
// read back exactly what was written.
func TestSaveAndFetchPersistTTFTStats(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "ttft stats")
	require.NoError(t, err)
	require.Zero(t, created.TTFTTotalMs)
	require.Zero(t, created.TTFTStepCount)

	created.TTFTTotalMs = 4200
	created.TTFTStepCount = 7

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.EqualValues(t, 4200, saved.TTFTTotalMs)
	require.EqualValues(t, 7, saved.TTFTStepCount)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.EqualValues(t, 4200, fetched.TTFTTotalMs)
	require.EqualValues(t, 7, fetched.TTFTStepCount)
}

// CacheReadTokens and CacheCreationTokens are lifetime cache-usage
// counters, accumulated and persisted the same way as GenOutputTokens/
// GenDurationMs. Save must write them through and a fresh fetch must
// read back exactly what was written.
func TestSaveAndFetchPersistCacheStats(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "cache stats")
	require.NoError(t, err)
	require.Zero(t, created.CacheReadTokens)
	require.Zero(t, created.CacheCreationTokens)
	require.Zero(t, created.UncachedInputTokens)

	created.CacheReadTokens = 5000
	created.CacheCreationTokens = 20000
	created.UncachedInputTokens = 300

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.EqualValues(t, 5000, saved.CacheReadTokens)
	require.EqualValues(t, 20000, saved.CacheCreationTokens)
	require.EqualValues(t, 300, saved.UncachedInputTokens)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.EqualValues(t, 5000, fetched.CacheReadTokens)
	require.EqualValues(t, 20000, fetched.CacheCreationTokens)
	require.EqualValues(t, 300, fetched.UncachedInputTokens)
}

// Sibling sub-sessions reach a shared ancestor concurrently. Every
// increment has to survive; a read-add-write keeps only the last.
func TestConcurrentAddCostKeepsEveryIncrement(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "parent")
	require.NoError(t, err)

	const writers = 16
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, sessions.AddCost(t.Context(), created.ID, 0.01))
		}()
	}
	wg.Wait()

	after, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.InDelta(t, writers*0.01, after.Cost, 1e-9,
		"concurrent increments overwrote each other")
}

func newThinkingTestService(t *testing.T) Service {
	t.Helper()
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	return NewService(db.New(conn), conn)
}

func TestThinkingStartedAtIsReadBackAndCleared(t *testing.T) {
	sessions := newThinkingTestService(t)
	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	require.Zero(t, created.ThinkingStartedAt)

	startedAt := time.UnixMilli(1_700_000_000_123)
	require.NoError(t, sessions.SetThinkingStartedAt(t.Context(), created.ID, startedAt))

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, startedAt.UnixMilli(), fetched.ThinkingStartedAt)

	listed, err := sessions.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, startedAt.UnixMilli(), listed[0].ThinkingStartedAt)

	require.NoError(t, sessions.SetThinkingStartedAt(t.Context(), created.ID, time.Time{}))
	cleared, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Zero(t, cleared.ThinkingStartedAt)
}

// A run holds one copy of its session for its whole length and saves it at
// the end of every step, so a Save carrying a stale clock must not win.
func TestThinkingStartedAtSurvivesSaveOfStaleCopy(t *testing.T) {
	sessions := newThinkingTestService(t)
	stale, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	startedAt := time.UnixMilli(1_700_000_000_123)
	require.NoError(t, sessions.SetThinkingStartedAt(t.Context(), stale.ID, startedAt))

	stale.Title = "renamed"
	saved, err := sessions.Save(t.Context(), stale)
	require.NoError(t, err)
	require.Equal(t, startedAt.UnixMilli(), saved.ThinkingStartedAt)

	fetched, err := sessions.Get(t.Context(), stale.ID)
	require.NoError(t, err)
	require.Equal(t, startedAt.UnixMilli(), fetched.ThinkingStartedAt)
}

func TestSavePreservesTranslationCharges(t *testing.T) {
	t.Parallel()
	sessions, _ := newPagingService(t)
	ctx := t.Context()
	sess, err := sessions.Create(ctx, "test")
	require.NoError(t, err)
	require.NoError(t, sessions.AddTranslationCost(ctx, sess.ID, 0.25))
	for range 2 {
		sess, err = sessions.Save(ctx, sess)
		require.NoError(t, err)
		require.Equal(t, 0.25, sess.Cost)
		require.Zero(t, sess.TurnCost())
	}
}

func TestSaveStepPreservesBackgroundCharges(t *testing.T) {
	t.Parallel()
	sessions, _ := newPagingService(t)
	ctx := t.Context()
	sess, err := sessions.Create(ctx, "test")
	require.NoError(t, err)
	step := Session{ID: sess.ID, Cost: 0.25, PromptTokens: 10, CompletionTokens: 4, GenOutputTokens: 4}
	require.NoError(t, sessions.AddCost(ctx, sess.ID, 0.5))
	require.NoError(t, sessions.UpdateTitleAndUsage(ctx, sess.ID, "new title", 1, 1, 0.125))
	_, err = sessions.SaveStep(ctx, step)
	require.NoError(t, err)
	got, err := sessions.SaveStep(ctx, step)
	require.NoError(t, err)
	require.Equal(t, "new title", got.Title)
	require.Equal(t, 1.125, got.Cost)
	require.EqualValues(t, 8, got.GenOutputTokens)
	require.EqualValues(t, 10, got.PromptTokens)
	require.EqualValues(t, 4, got.CompletionTokens)
}

func TestSetThinkingStartedAtPublishesTheSession(t *testing.T) {
	sessions := newThinkingTestService(t)
	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	events := sessions.Subscribe(t.Context())
	startedAt := time.UnixMilli(1_700_000_000_123)
	require.NoError(t, sessions.SetThinkingStartedAt(t.Context(), created.ID, startedAt))

	select {
	case event := <-events:
		require.Equal(t, pubsub.UpdatedEvent, event.Type)
		require.Equal(t, startedAt.UnixMilli(), event.Payload.ThinkingStartedAt)
	case <-time.After(2 * time.Second):
		t.Fatal("no session update was published")
	}
}

func TestSetThinkingStartedAtReportsAMissingSession(t *testing.T) {
	sessions := newThinkingTestService(t)

	err := sessions.SetThinkingStartedAt(t.Context(), "missing", time.Now())
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func TestDeletedSessionDoesNotLeaveItsThinkingClockBehind(t *testing.T) {
	sessions := newThinkingTestService(t)
	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	require.NoError(t, sessions.SetThinkingStartedAt(t.Context(), created.ID, time.Now()))

	require.NoError(t, sessions.Delete(t.Context(), created.ID))

	impl, ok := sessions.(*service)
	require.True(t, ok)
	impl.thinkingMu.RLock()
	defer impl.thinkingMu.RUnlock()
	require.NotContains(t, impl.thinkingStartedAt, created.ID)
}

func TestDeleteRemovesTheWholeSubtree(t *testing.T) {
	sessions := newThinkingTestService(t)

	parent, err := sessions.Create(t.Context(), "parent")
	require.NoError(t, err)
	other, err := sessions.Create(t.Context(), "other")
	require.NoError(t, err)
	child, err := sessions.CreateTaskSession(t.Context(), "call-1", parent.ID, "child")
	require.NoError(t, err)
	sibling, err := sessions.CreateTaskSession(t.Context(), "call-2", parent.ID, "sibling")
	require.NoError(t, err)
	grandchild, err := sessions.CreateTaskSession(t.Context(), "call-3", child.ID, "grandchild")
	require.NoError(t, err)
	otherChild, err := sessions.CreateTaskSession(t.Context(), "call-4", other.ID, "other child")
	require.NoError(t, err)

	events := sessions.Subscribe(t.Context())
	require.NoError(t, sessions.Delete(t.Context(), parent.ID))

	for _, gone := range []Session{parent, child, sibling, grandchild} {
		_, err := sessions.Get(t.Context(), gone.ID)
		require.ErrorIs(t, err, ErrSessionNotFound, gone.Title)
	}
	for _, kept := range []Session{other, otherChild} {
		_, err := sessions.Get(t.Context(), kept.ID)
		require.NoError(t, err, kept.Title)
	}

	var deleted []string
	for len(deleted) < 4 {
		select {
		case ev := <-events:
			require.Equal(t, pubsub.DeletedEvent, ev.Type)
			deleted = append(deleted, ev.Payload.ID)
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d deleted events were published", len(deleted))
		}
	}
	require.ElementsMatch(t, []string{parent.ID, child.ID, sibling.ID, grandchild.ID}, deleted)
	require.Equal(t, parent.ID, deleted[len(deleted)-1])
}

func TestDeleteReportsAMissingSession(t *testing.T) {
	sessions := newThinkingTestService(t)

	err := sessions.Delete(t.Context(), "missing")
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func TestListChildrenReturnsOnlyDirectChildrenInCreationOrder(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	parent, err := sessions.Create(t.Context(), "parent")
	require.NoError(t, err)
	other, err := sessions.Create(t.Context(), "other")
	require.NoError(t, err)

	first, err := sessions.CreateTaskSession(t.Context(), "call-1", parent.ID, "first")
	require.NoError(t, err)
	second, err := sessions.CreateTaskSession(t.Context(), "call-2", parent.ID, "second")
	require.NoError(t, err)
	_, err = sessions.CreateTaskSession(t.Context(), "call-3", first.ID, "grandchild")
	require.NoError(t, err)
	_, err = sessions.CreateTaskSession(t.Context(), "call-4", other.ID, "unrelated")
	require.NoError(t, err)

	children, err := sessions.ListChildren(t.Context(), parent.ID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	require.Equal(t, first.ID, children[0].ID)
	require.Equal(t, second.ID, children[1].ID)
	require.Equal(t, parent.ID, children[0].ParentSessionID)

	none, err := sessions.ListChildren(t.Context(), second.ID)
	require.NoError(t, err)
	require.Empty(t, none)
}
