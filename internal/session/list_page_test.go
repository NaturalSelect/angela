package session

import (
	"database/sql"
	"testing"

	"github.com/NaturalSelect/angela/internal/db"
	"github.com/stretchr/testify/require"
)

func newPagingService(t *testing.T) (Service, *sql.DB) {
	t.Helper()

	dir := t.TempDir()
	conn, err := db.Connect(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dir)) })
	return NewService(db.New(conn), conn), conn
}

// insertSessionAt pins updated_at, which Create always sets to "now".
func insertSessionAt(t *testing.T, conn *sql.DB, id string, updatedAt int64) {
	t.Helper()

	_, err := conn.ExecContext(t.Context(),
		"INSERT INTO sessions (id, title, updated_at, created_at) VALUES (?, ?, ?, ?)",
		id, id, updatedAt, updatedAt)
	require.NoError(t, err)
}

func pageIDs(page Page) []string {
	ids := make([]string, len(page.Sessions))
	for i, s := range page.Sessions {
		ids[i] = s.ID
	}
	return ids
}

func TestListPageReturnsTheNewestSessionsFirst(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		insertSessionAt(t, conn, id, int64(1000+i))
	}

	page, err := svc.ListPage(t.Context(), PageCursor{}, 3)
	require.NoError(t, err)
	require.Equal(t, []string{"e", "d", "c"}, pageIDs(page))
	require.True(t, page.HasMore)
	require.Equal(t, PageCursor{UpdatedAt: 1002, ID: "c"}, page.Next)
}

func TestListPageWalksToTheOldestSession(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		insertSessionAt(t, conn, id, int64(1000+i))
	}

	var got []string
	var hasMore []bool
	cursor := PageCursor{}
	for {
		page, err := svc.ListPage(t.Context(), cursor, 2)
		require.NoError(t, err)
		got = append(got, pageIDs(page)...)
		hasMore = append(hasMore, page.HasMore)
		if !page.HasMore {
			break
		}
		cursor = page.Next
	}

	require.Equal(t, []string{"e", "d", "c", "b", "a"}, got)
	require.Equal(t, []bool{true, true, false}, hasMore)
}

func TestListPageAgreesWithList(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	// "b" and "c" share a timestamp, so the id breaks the tie.
	insertSessionAt(t, conn, "a", 3000)
	insertSessionAt(t, conn, "c", 2000)
	insertSessionAt(t, conn, "b", 2000)
	insertSessionAt(t, conn, "d", 1000)

	all, err := svc.List(t.Context())
	require.NoError(t, err)

	var paged []string
	cursor := PageCursor{}
	for {
		page, err := svc.ListPage(t.Context(), cursor, 1)
		require.NoError(t, err)
		paged = append(paged, pageIDs(page)...)
		if !page.HasMore {
			break
		}
		cursor = page.Next
	}

	allIDs := pageIDs(Page{Sessions: all})
	require.Equal(t, []string{"a", "c", "b", "d"}, allIDs)
	require.Equal(t, allIDs, paged, "paging must neither repeat nor skip sessions")
}

func TestListPageWithoutSessions(t *testing.T) {
	t.Parallel()

	svc, _ := newPagingService(t)

	page, err := svc.ListPage(t.Context(), PageCursor{}, 5)
	require.NoError(t, err)
	require.Empty(t, page.Sessions)
	require.False(t, page.HasMore)
	require.Equal(t, PageCursor{}, page.Next)
}

func TestListPageBeyondTheEndKeepsTheCursor(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	insertSessionAt(t, conn, "a", 1000)
	cursor := PageCursor{UpdatedAt: 1000, ID: "a"}

	page, err := svc.ListPage(t.Context(), cursor, 5)
	require.NoError(t, err)
	require.Empty(t, page.Sessions)
	require.False(t, page.HasMore)
	require.Equal(t, cursor, page.Next)
}

func TestListPageSkipsChildSessions(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	insertSessionAt(t, conn, "root", 1000)
	_, err := svc.CreateTaskSession(t.Context(), "tool-call", "root", "child")
	require.NoError(t, err)

	page, err := svc.ListPage(t.Context(), PageCursor{}, 5)
	require.NoError(t, err)
	require.Equal(t, []string{"root"}, pageIDs(page))
}

func TestListPageContinuesAfterTheCursorSessionIsDeleted(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	for i, id := range []string{"a", "b", "c"} {
		insertSessionAt(t, conn, id, int64(1000+i))
	}

	first, err := svc.ListPage(t.Context(), PageCursor{}, 1)
	require.NoError(t, err)
	require.Equal(t, []string{"c"}, pageIDs(first))
	require.NoError(t, svc.Delete(t.Context(), "c"))

	next, err := svc.ListPage(t.Context(), first.Next, 5)
	require.NoError(t, err)
	require.Equal(t, []string{"b", "a"}, pageIDs(next))
}

func TestListSummaryPageOrdersRootSessionsWithoutDecodingState(t *testing.T) {
	t.Parallel()

	svc, conn := newPagingService(t)
	insertSessionAt(t, conn, "b", 10)
	insertSessionAt(t, conn, "a", 10)
	insertSessionAt(t, conn, "new", 99)
	insertSessionAt(t, conn, "mid", 5)
	// NOTE: Neither cursor range may count children toward the page limit.
	_, err := conn.ExecContext(t.Context(), `INSERT INTO sessions
		(id, parent_session_id, title, updated_at, created_at, active_agent, todos) VALUES
		('ab', 'new', 'Child', 10, 10, NULL, NULL),
		('child', 'new', 'Child', 9, 9, NULL, NULL),
		('old', NULL, 'Older session', 1, 1, '{', '[')`)
	require.NoError(t, err)

	first, err := svc.ListSummaryPage(t.Context(), PageCursor{}, 2)
	require.NoError(t, err)
	require.Equal(t, []Summary{
		{ID: "new", Title: "new", UpdatedAt: 99},
		{ID: "a", Title: "a", UpdatedAt: 10},
	}, first.Sessions)
	require.Equal(t, PageCursor{UpdatedAt: 10, ID: "a"}, first.Next)

	last, err := svc.ListSummaryPage(t.Context(), first.Next, 3)
	require.NoError(t, err)
	require.Equal(t, []Summary{
		{ID: "b", Title: "b", UpdatedAt: 10},
		{ID: "mid", Title: "mid", UpdatedAt: 5},
		{ID: "old", Title: "Older session", UpdatedAt: 1},
	}, last.Sessions)
	require.Zero(t, last.Next, "an exact final page has no cursor")

	empty, err := svc.ListSummaryPage(t.Context(), PageCursor{UpdatedAt: 1, ID: "old"}, 2)
	require.NoError(t, err)
	require.Empty(t, empty.Sessions)
	require.Zero(t, empty.Next)
}

func TestListSummaryPageRejectsANonPositiveLimit(t *testing.T) {
	t.Parallel()

	svc, _ := newPagingService(t)
	for _, limit := range []int{0, -1} {
		_, err := svc.ListSummaryPage(t.Context(), PageCursor{}, limit)
		require.Error(t, err, "limit %d", limit)
	}
}

func TestListPageRejectsANonPositiveLimit(t *testing.T) {
	t.Parallel()

	svc, _ := newPagingService(t)

	for _, limit := range []int{0, -1} {
		_, err := svc.ListPage(t.Context(), PageCursor{}, limit)
		require.Error(t, err, "limit %d", limit)
	}
}
