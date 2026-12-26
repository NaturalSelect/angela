package message

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func addMessage(t *testing.T, svc Service, sessionID string, role MessageRole, text string) string {
	t.Helper()
	created, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
		Role:  role,
		Parts: []ContentPart{TextContent{Text: text}},
	})
	require.NoError(t, err)
	return created.ID
}

func TestListSinceStartsAtTheGivenMessage(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	var ids []string
	for _, text := range []string{"a", "b", "c", "d"} {
		ids = append(ids, addMessage(t, svc, sess, User, text))
	}

	got, err := svc.ListSince(t.Context(), sess, ids[2])
	require.NoError(t, err)
	require.Equal(t, []string{"c", "d"}, texts(got))

	got, err = svc.ListSince(t.Context(), sess, ids[3])
	require.NoError(t, err)
	require.Equal(t, []string{"d"}, texts(got))
}

func TestListSinceFallsBackToTheWholeSession(t *testing.T) {
	t.Parallel()

	svc, src, other := forkFixture(t)
	for _, text := range []string{"a", "b", "c"} {
		addMessage(t, svc, src, User, text)
	}
	foreign := addMessage(t, svc, other, User, "elsewhere")

	for name, since := range map[string]string{
		"empty":           "",
		"unknown":         uuid.New().String(),
		"other session's": foreign,
	} {
		got, err := svc.ListSince(t.Context(), src, since)
		require.NoError(t, err, name)
		require.Equal(t, []string{"a", "b", "c"}, texts(got), name)
	}
}

func TestListSincePage(t *testing.T) {
	t.Parallel()
	svc, sess, other := forkFixture(t)
	ctx := t.Context()
	msgs, next, err := svc.ListSincePage(ctx, sess, "", 2)
	require.NoError(t, err)
	require.Empty(t, msgs)
	require.Empty(t, next)

	addMessage(t, svc, sess, User, "a")
	foreign := addMessage(t, svc, other, User, "elsewhere")
	addMessage(t, svc, sess, Assistant, "b")
	third := addMessage(t, svc, sess, Tool, "c")
	addMessage(t, svc, sess, Assistant, "d")
	msgs, next, err = svc.ListSincePage(ctx, sess, "", 2)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, texts(msgs))
	require.Equal(t, third, next)
	msgs, next, err = svc.ListSincePage(ctx, sess, next, 2)
	require.NoError(t, err)
	require.Equal(t, []string{"c", "d"}, texts(msgs))
	require.Empty(t, next)

	require.NoError(t, svc.Delete(ctx, third))
	for _, cursor := range []string{third, foreign} {
		msgs, next, err = svc.ListSincePage(ctx, sess, cursor, 2)
		require.ErrorIs(t, err, ErrCursorNotFound)
		require.Empty(t, msgs)
		require.Empty(t, next)
	}
	_, _, err = svc.ListSincePage(ctx, sess, "", 0)
	require.Error(t, err)
}

func TestGetLastMessageIDUsesSessionInsertionOrder(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	ctx := t.Context()
	id, err := f.svc.GetLastMessageID(ctx, f.sess)
	require.NoError(t, err)
	require.Empty(t, id)

	f.add(t, Assistant, "call", 200)
	last := f.add(t, Tool, "result", 100)
	other := newTestSession(t, db.New(f.conn))
	addMessage(t, f.svc, other.ID, User, "elsewhere")

	id, err = f.svc.GetLastMessageID(ctx, f.sess)
	require.NoError(t, err)
	require.Equal(t, last, id)
}

func TestGetLastMessageIDPropagatesCancellation(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := svc.GetLastMessageID(ctx, sess)
	require.ErrorIs(t, err, context.Canceled)
}

func TestGetLastMessageIDSkipsAttachmentDecoding(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	ctx := t.Context()
	last := f.add(t, User, "attachment", 100)
	const parts = `[{"type":"binary","data":{"Data":"!"}}]`
	_, err := f.conn.ExecContext(ctx, "UPDATE messages SET parts = ? WHERE id = ?", parts, last)
	require.NoError(t, err)
	_, err = f.svc.ListTail(ctx, f.sess, 1)
	require.Error(t, err)

	id, err := f.svc.GetLastMessageID(ctx, f.sess)
	require.NoError(t, err)
	require.Equal(t, last, id)
}

func BenchmarkMessageHistory(b *testing.B) {
	ctx := b.Context()
	conn, err := db.Connect(ctx, b.TempDir())
	require.NoError(b, err)
	b.Cleanup(func() { _ = conn.Close() })
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(b, err)
	b.Cleanup(func() { _ = tx.Rollback() })
	q := db.New(tx)
	sess, err := q.CreateSession(ctx, db.CreateSessionParams{ID: uuid.NewString(), Title: "history"})
	require.NoError(b, err)
	svc := NewService(q)
	params := CreateMessageParams{
		Role:  Assistant,
		Parts: []ContentPart{TextContent{Text: strings.Repeat("x", 512)}, Finish{Reason: FinishReasonEndTurn}},
	}
	const total = 10_000
	var since string
	for i := range total {
		m, err := svc.CreateUnpublished(ctx, sess.ID, params)
		require.NoError(b, err)
		if i == total-3 {
			since = m.ID
		}
	}
	require.NoError(b, tx.Commit())
	svc = NewService(db.New(conn))
	b.Run("full", func(b *testing.B) {
		for b.Loop() {
			_, err := svc.List(ctx, sess.ID)
			require.NoError(b, err)
		}
	})
	b.Run("first_page", func(b *testing.B) {
		for b.Loop() {
			_, _, err := svc.ListSincePage(ctx, sess.ID, "", 200)
			require.NoError(b, err)
		}
	})
	b.Run("resume_page", func(b *testing.B) {
		for b.Loop() {
			_, err := svc.ListTail(ctx, sess.ID, 200)
			require.NoError(b, err)
		}
	})
	b.Run("last_three", func(b *testing.B) {
		for b.Loop() {
			_, _, err := svc.ListSincePage(ctx, sess.ID, since, 200)
			require.NoError(b, err)
		}
	})
}

func TestListPageReturnsTheTailOldestFirst(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	for _, text := range []string{"a", "b", "c", "d", "e"} {
		addMessage(t, svc, sess, User, text)
	}

	page, err := svc.ListPage(t.Context(), sess, "", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"c", "d", "e"}, texts(page.Messages))
	require.True(t, page.HasOlder)
}

func TestListPageWalksBackToTheStartOfTheSession(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	for _, text := range []string{"a", "b", "c", "d", "e"} {
		addMessage(t, svc, sess, User, text)
	}

	var pages [][]string
	cursor := ""
	for {
		page, err := svc.ListPage(t.Context(), sess, cursor, 2)
		require.NoError(t, err)
		pages = append(pages, texts(page.Messages))
		if !page.HasOlder {
			break
		}
		cursor = page.Messages[0].ID
	}

	require.Equal(t, [][]string{{"d", "e"}, {"b", "c"}, {"a"}}, pages)
}

func TestListPageEndingExactlyAtTheStartHasNothingOlder(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	for _, text := range []string{"a", "b", "c"} {
		addMessage(t, svc, sess, User, text)
	}

	page, err := svc.ListPage(t.Context(), sess, "", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, texts(page.Messages))
	require.False(t, page.HasOlder)
}

// A tool result is stored after the assistant message that called it, so a
// page that began on one would show the call as interrupted. The results
// move to the older page, which then ends with their call.
func TestListPageNeverStartsOnAToolResult(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	addMessage(t, svc, sess, User, "u0")
	addMessage(t, svc, sess, Assistant, "a1")
	addMessage(t, svc, sess, Tool, "t1")
	addMessage(t, svc, sess, Tool, "t2")
	addMessage(t, svc, sess, User, "u1")
	addMessage(t, svc, sess, Assistant, "a2")

	newest, err := svc.ListPage(t.Context(), sess, "", 4)
	require.NoError(t, err)
	require.Equal(t, []string{"u1", "a2"}, texts(newest.Messages))
	require.True(t, newest.HasOlder)

	older, err := svc.ListPage(t.Context(), sess, newest.Messages[0].ID, 4)
	require.NoError(t, err)
	require.Equal(t, []string{"u0", "a1", "t1", "t2"}, texts(older.Messages))
	require.False(t, older.HasOlder)
}

func TestListPageKeepsAPageThatIsAllToolResults(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	addMessage(t, svc, sess, User, "u0")
	for _, text := range []string{"t1", "t2", "t3", "t4"} {
		addMessage(t, svc, sess, Tool, text)
	}

	page, err := svc.ListPage(t.Context(), sess, "", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"t2", "t3", "t4"}, texts(page.Messages))
	require.True(t, page.HasOlder, "the page still needs a cursor to continue from")
}

func TestListPageOfAnEmptySession(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)

	page, err := svc.ListPage(t.Context(), sess, "", 5)
	require.NoError(t, err)
	require.Empty(t, page.Messages)
	require.False(t, page.HasOlder)
}

func TestListPageRejectsABadCursorOrLimit(t *testing.T) {
	t.Parallel()

	svc, src, other := forkFixture(t)
	addMessage(t, svc, src, User, "a")
	foreign := addMessage(t, svc, other, User, "elsewhere")

	_, err := svc.ListPage(t.Context(), src, uuid.New().String(), 5)
	require.ErrorIs(t, err, ErrCursorNotFound, "an unknown cursor")

	_, err = svc.ListPage(t.Context(), src, foreign, 5)
	require.ErrorIs(t, err, ErrCursorNotFound, "a cursor from another session")

	_, err = svc.ListPage(t.Context(), src, "", 0)
	require.Error(t, err, "a zero limit")
	require.NotErrorIs(t, err, ErrCursorNotFound)
}

// vanishingCursorQuerier deletes the cursor row right before the page is
// read, the way an undo can between ListPage's lookup and its query.
type vanishingCursorQuerier struct {
	db.Querier
	conn   *sql.DB
	cursor string
}

func (q vanishingCursorQuerier) ListMessagesBySessionBefore(ctx context.Context, arg db.ListMessagesBySessionBeforeParams) ([]db.Message, error) {
	if _, err := q.conn.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", q.cursor); err != nil {
		return nil, err
	}
	return q.Querier.ListMessagesBySessionBefore(ctx, arg)
}

func TestListPageReportsACursorDeletedMidRead(t *testing.T) {
	t.Parallel()

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	q := db.New(conn)
	sess := newTestSession(t, q).ID

	setup := NewService(q)
	addMessage(t, setup, sess, User, "a")
	cursor := addMessage(t, setup, sess, User, "b")

	svc := NewService(vanishingCursorQuerier{Querier: q, conn: conn, cursor: cursor})
	_, err = svc.ListPage(t.Context(), sess, cursor, 5)
	require.ErrorIs(t, err, ErrCursorNotFound)
}

func TestListPageBeforeTheFirstMessageIsEmptyWithoutError(t *testing.T) {
	t.Parallel()

	svc, sess := newTestService(t)
	first := addMessage(t, svc, sess, User, "a")
	addMessage(t, svc, sess, User, "b")

	page, err := svc.ListPage(t.Context(), sess, first, 5)
	require.NoError(t, err)
	require.Empty(t, page.Messages)
	require.False(t, page.HasOlder)
}

// promptFixture is a service whose messages can be given distinct creation
// times, which the clock alone would not: created_at counts whole seconds.
type promptFixture struct {
	svc  Service
	sess string
	conn *sql.DB
}

func newPromptFixture(t *testing.T) promptFixture {
	t.Helper()
	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	q := db.New(conn)
	return promptFixture{svc: NewService(q), sess: newTestSession(t, q).ID, conn: conn}
}

// add stores a message created at the given second and returns its ID.
func (f promptFixture) add(t *testing.T, role MessageRole, text string, at int64) string {
	t.Helper()
	id := addMessage(t, f.svc, f.sess, role, text)
	_, err := f.conn.ExecContext(t.Context(), "UPDATE messages SET created_at = ? WHERE id = ?", at, id)
	require.NoError(t, err)
	return id
}

// A page may start in the middle of a turn. The turn's duration is measured
// from its prompt, so the page has to say when that was.
func TestListPageCarriesThePromptOfATurnItStartsInTheMiddleOf(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	f.add(t, User, "u0", 100)
	f.add(t, Assistant, "a1", 110)
	f.add(t, Tool, "t1", 120)
	f.add(t, Assistant, "a2", 130)
	f.add(t, Tool, "t2", 140)
	f.add(t, Assistant, "a3", 150)

	newest, err := f.svc.ListPage(t.Context(), f.sess, "", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"a2", "t2", "a3"}, texts(newest.Messages))
	require.EqualValues(t, 100, newest.PromptAt)

	tail, err := f.svc.ListTail(t.Context(), f.sess, 3)
	require.NoError(t, err)
	require.True(t, tail.HasOlder)
	require.Equal(t, newest.Messages, tail.Messages)
	require.Zero(t, tail.PromptAt)

	oldest, err := f.svc.ListPage(t.Context(), f.sess, newest.Messages[0].ID, 3)
	require.NoError(t, err)
	require.Equal(t, []string{"u0", "a1", "t1"}, texts(oldest.Messages))
	require.Zero(t, oldest.PromptAt, "a page that starts with its prompt needs no other")
}

func TestListPageCarriesTheNearestPromptNotAnOlderOne(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	f.add(t, User, "u0", 100)
	f.add(t, Assistant, "a1", 110)
	f.add(t, User, "u1", 200)
	f.add(t, Assistant, "a2", 210)
	f.add(t, Assistant, "a3", 220)

	page, err := f.svc.ListPage(t.Context(), f.sess, "", 2)
	require.NoError(t, err)
	require.Equal(t, []string{"a2", "a3"}, texts(page.Messages))
	require.EqualValues(t, 200, page.PromptAt)
}

func TestListPageLooksPastRemindersForThePrompt(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	f.add(t, User, "u0", 100)
	// More reminders than one read of the user messages holds.
	for range 10 {
		f.add(t, User, reminder.Wrap("nudge"), 150)
	}
	f.add(t, Assistant, "a1", 160)

	page, err := f.svc.ListPage(t.Context(), f.sess, "", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"a1"}, texts(page.Messages))
	require.True(t, page.HasOlder)
	require.EqualValues(t, 100, page.PromptAt, "a reminder is not the prompt the turn belongs to")
}

func TestListPageWithoutAPromptBeforeItCarriesNone(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	f.add(t, Assistant, "a1", 100)
	f.add(t, Assistant, "a2", 110)
	f.add(t, Assistant, "a3", 120)

	page, err := f.svc.ListPage(t.Context(), f.sess, "", 2)
	require.NoError(t, err)
	require.True(t, page.HasOlder)
	require.Zero(t, page.PromptAt)
}

func TestListPageThatReachesTheStartCarriesNoPrompt(t *testing.T) {
	t.Parallel()

	f := newPromptFixture(t)
	f.add(t, User, "u0", 100)
	f.add(t, Assistant, "a1", 110)

	page, err := f.svc.ListPage(t.Context(), f.sess, "", 5)
	require.NoError(t, err)
	require.False(t, page.HasOlder)
	require.Zero(t, page.PromptAt)
}
