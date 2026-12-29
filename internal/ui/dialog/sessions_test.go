package dialog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// sessionsWorkspace is the least workspace the sessions dialog needs: a
// record of every mutation so a test can assert on what the dialog asked
// for.
type sessionsWorkspace struct {
	deleteErr     error
	deletedIDs    []string
	renamed       map[string]string
	agentReady    bool
	busySessionID string

	// pages answers ListSessionPage by the cursor it is asked after.
	pages        map[session.PageCursor]session.Page
	pageErr      error
	pageRequests []sessionPageRequest
}

type sessionPageRequest struct {
	after session.PageCursor
	limit int
}

func (w *sessionsWorkspace) ListSessionPage(_ context.Context, after session.PageCursor, limit int) (session.Page, error) {
	w.pageRequests = append(w.pageRequests, sessionPageRequest{after: after, limit: limit})
	if w.pageErr != nil {
		return session.Page{}, w.pageErr
	}
	return w.pages[after], nil
}

func (w *sessionsWorkspace) DeleteSession(_ context.Context, id string) error {
	w.deletedIDs = append(w.deletedIDs, id)
	return w.deleteErr
}

func (w *sessionsWorkspace) RenameSession(_ context.Context, id, title string) error {
	w.renamed[id] = title
	return nil
}

func (w *sessionsWorkspace) AgentIsReady() bool { return w.agentReady }

func (w *sessionsWorkspace) AgentIsSessionBusy(id string) bool { return id == w.busySessionID }

// newTestSessions builds the dialog against a sessionsWorkspace holding
// the given sessions as its only page, opened on selectedID.
func newTestSessions(t *testing.T, sessions []session.Session, selectedID string) (*Session, *sessionsWorkspace) {
	t.Helper()
	return newTestSessionsPage(t, session.Page{Sessions: sessions}, selectedID)
}

// newTestSessionsPage builds the dialog on first, opened on selectedID.
func newTestSessionsPage(t *testing.T, first session.Page, selectedID string) (*Session, *sessionsWorkspace) {
	t.Helper()
	s := styles.CharmtonePantera()
	ws := &sessionsWorkspace{
		agentReady: true,
		renamed:    make(map[string]string),
		pages:      make(map[session.PageCursor]session.Page),
	}
	com := &common.Common{Styles: &s}
	return NewSessions(com, ws, selectedID, first, false), ws
}

func twoTestSessions() []session.Session {
	return []session.Session{
		{ID: "s1", Title: "First"},
		{ID: "s2", Title: "Second"},
	}
}

// numberedSessions returns the sessions s<from> through s<to>, newest first.
func numberedSessions(from, to int) []session.Session {
	var sessions []session.Session
	for i := from; i <= to; i++ {
		sessions = append(sessions, session.Session{ID: fmt.Sprintf("s%d", i), Title: fmt.Sprintf("Session %d", i)})
	}
	return sessions
}

// pageOf wraps sessions in a page whose cursor points past its last one.
func pageOf(sessions []session.Session, hasMore bool) session.Page {
	page := session.Page{Sessions: sessions, HasMore: hasMore}
	if len(sessions) > 0 {
		page.Next = session.PageCursor{UpdatedAt: int64(len(sessions)), ID: sessions[len(sessions)-1].ID}
	}
	return page
}

// TestNewSessions_SelectsRequestedSession verifies the dialog opens on
// the session that matches selectedID, or the first one when no
// session matches (including when there are none at all).
func TestNewSessions_SelectsRequestedSession(t *testing.T) {
	t.Parallel()

	t.Run("a known id", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, twoTestSessions(), "s2")
		require.Equal(t, 1, d.list.Selected())
		item, ok := d.list.SelectedItem().(*SessionItem)
		require.True(t, ok)
		require.Equal(t, "s2", item.ID())
	})

	t.Run("an unknown id falls back to the first session", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, twoTestSessions(), "missing")
		require.Equal(t, 0, d.list.Selected())
	})

	t.Run("no sessions at all", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, nil, "")
		require.Equal(t, -1, d.list.Selected())
		require.Nil(t, d.list.SelectedItem())
	})
}

func TestSessions_ID(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessions(t, twoTestSessions(), "s1")
	require.Equal(t, SessionsID, d.ID())
}

func TestSessions_HandleMsg_Close(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessions(t, twoTestSessions(), "s1")
	require.Equal(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

// TestSessions_HandleMsg_Navigation verifies up/down wrap around the
// ends of the list.
func TestSessions_HandleMsg_Navigation(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessions(t, twoTestSessions(), "s1")
	require.True(t, d.list.IsSelectedFirst())

	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	require.True(t, d.list.IsSelectedLast(), "up from the first item must wrap to the last")

	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	require.True(t, d.list.IsSelectedFirst(), "down from the last item must wrap to the first")
}

// TestSessions_Paging_ReadsNextPageNearTheEnd verifies moving the selection
// within the preload margin of the loaded sessions asks for the next page,
// and that the page extends the list once it arrives.
func TestSessions_Paging_ReadsNextPageNearTheEnd(t *testing.T) {
	t.Parallel()

	down := tea.KeyPressMsg{Code: tea.KeyDown}
	first := pageOf(numberedSessions(1, 15), true)
	second := pageOf(numberedSessions(16, 20), false)
	d, ws := newTestSessionsPage(t, first, "s1")
	ws.pages[first.Next] = second

	// Index 5 is the first one within sessionsPreloadMargin of the end.
	for range 4 {
		require.Nil(t, d.HandleMsg(down))
	}
	require.False(t, d.loadingPage)

	action, ok := d.HandleMsg(down).(ActionCmd)
	require.True(t, ok)
	require.True(t, d.loadingPage)
	require.Nil(t, d.HandleMsg(down), "a page already on its way must not be asked for again")

	msg, ok := action.Cmd().(SessionsPageMsg)
	require.True(t, ok)
	require.Equal(t, first.Next, msg.After)
	require.Equal(t, second, msg.Page)
	require.Equal(t, []sessionPageRequest{{after: first.Next, limit: SessionsPageSize}}, ws.pageRequests)

	require.Nil(t, d.AppendPage(msg), "nothing is left after the last page")
	require.False(t, d.loadingPage)
	require.False(t, d.hasMore)
	require.Equal(t, second.Next, d.next)
	require.Len(t, d.sessions, 20)
	require.Len(t, visibleSessionIDs(d), 20)
}

// TestSessions_Paging_StaysPutWhileFarFromTheEnd verifies the next page is
// not read before the selection nears the end, or when none is left.
func TestSessions_Paging_StaysPutWhileFarFromTheEnd(t *testing.T) {
	t.Parallel()

	down := tea.KeyPressMsg{Code: tea.KeyDown}

	t.Run("far from the end", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessionsPage(t, pageOf(numberedSessions(1, 30), true), "s1")

		require.Nil(t, d.HandleMsg(down))
		require.False(t, d.loadingPage)
		require.Empty(t, ws.pageRequests)
	})

	t.Run("no more sessions", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessionsPage(t, pageOf(numberedSessions(1, 15), false), "s1")

		for range 14 {
			require.Nil(t, d.HandleMsg(down))
		}
		require.False(t, d.loadingPage)
		require.Empty(t, ws.pageRequests)
	})
}

// TestSessions_Paging_NextStopsAtTheLoadedEnd verifies down on the last
// loaded session waits for the next page rather than wrapping to the first.
func TestSessions_Paging_NextStopsAtTheLoadedEnd(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessionsPage(t, pageOf(numberedSessions(1, 3), true), "s3")
	require.True(t, d.list.IsSelectedLast())

	action, ok := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown}).(ActionCmd)
	require.True(t, ok)
	require.NotNil(t, action.Cmd)
	require.True(t, d.list.IsSelectedLast(), "the selection must not wrap while more sessions remain")
}

// TestSessions_Paging_FilterReadsEveryPage verifies a filter keeps reading
// pages until none are left, so a search covers every session.
func TestSessions_Paging_FilterReadsEveryPage(t *testing.T) {
	t.Parallel()

	first := pageOf(numberedSessions(1, 3), true)
	d, _ := newTestSessionsPage(t, first, "s1")

	action, ok := d.HandleMsg(tea.KeyPressMsg{Code: 's', Text: "s"}).(ActionCmd)
	require.True(t, ok)
	require.NotNil(t, action.Cmd)
	require.True(t, d.loadingPage)

	second := pageOf(numberedSessions(4, 5), true)
	cmd := d.AppendPage(SessionsPageMsg{After: first.Next, Page: second})
	require.NotNil(t, cmd, "a filter must go on to the next page")
	require.True(t, d.loadingPage)

	third := pageOf(numberedSessions(6, 7), false)
	require.Nil(t, d.AppendPage(SessionsPageMsg{After: second.Next, Page: third}))
	require.False(t, d.loadingPage)
	require.Len(t, d.sessions, 7)
	require.Len(t, visibleSessionIDs(d), 7)
}

// TestSessions_Paging_FilterSurvivesAnAppendedPage verifies a page that
// arrives under a filter shows only the sessions that match it, so the
// highlighted session is still one the user typed for.
func TestSessions_Paging_FilterSurvivesAnAppendedPage(t *testing.T) {
	t.Parallel()

	first := pageOf([]session.Session{
		{ID: "a1", Title: "alpha"},
		{ID: "b2", Title: "beta"},
		{ID: "g3", Title: "gamma"},
	}, true)
	d, _ := newTestSessionsPage(t, first, "a1")
	for _, r := range "beta" {
		d.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	require.Equal(t, []string{"b2"}, visibleSessionIDs(d))

	second := pageOf([]session.Session{
		{ID: "a4", Title: "alpha two"},
		{ID: "b5", Title: "big eta"},
	}, false)
	require.Nil(t, d.AppendPage(SessionsPageMsg{After: first.Next, Page: second}))

	require.Equal(t, []string{"b2", "b5"}, visibleSessionIDs(d))
	require.Equal(t, 2, d.list.Len(), "the list must keep showing only what the filter matches")
	resp, ok := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionSelectSession)
	require.True(t, ok)
	require.Equal(t, "b2", resp.Session.ID)
}

func TestSessions_PasteFirstMatchOnLaterPage(t *testing.T) {
	t.Parallel()
	first := pageOf(twoTestSessions(), true)
	d, _ := newTestSessionsPage(t, first, "s2")
	d.HandleMsg(tea.PasteMsg{Content: "needle"})
	require.True(t, d.loadingPage)
	require.Nil(t, d.list.SelectedItem())
	const w, h = 80, 24
	area := uv.Rect(2, 1, w-4, h-2)
	d.Draw(uv.NewScreenBuffer(w, h), area)

	match := session.Session{ID: "later", Title: "needle found"}
	d.AppendPage(SessionsPageMsg{After: first.Next, Page: pageOf([]session.Session{match}, false)})
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Len(t, p.Options, 1)
	require.Equal(t, 0, p.Selected)
	require.True(t, p.Options[0].Selected)
	require.Equal(t, match.ID, p.Options[0].ID)
	require.Equal(t, ActionSelectSession{match}, d.HandleMsg(enterKey))

	scr := uv.NewScreenBuffer(w, h)
	d.Draw(scr, area)
	for y, line := range strings.Split(ansi.Strip(scr.Render()), "\n") {
		if before, _, found := strings.Cut(line, match.Title); found {
			click := tea.MouseClickMsg{Button: tea.MouseLeft, X: ansi.StringWidth(before), Y: y}
			require.Equal(t, ActionSelectSession{match}, d.HandleMsg(click))
			return
		}
	}
	t.Fatal("the first match was not drawn")
}

func TestSessions_FilteredConfirmationPinsID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		start, confirm tea.KeyPressMsg
	}{
		{"delete", ctrlX(), keyMsg('y')},
		{"rename", tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}, enterKey},
	} {
		for _, refresh := range []string{"before draw", "page", "replace rows"} {
			t.Run(tc.name+"/"+refresh, func(t *testing.T) {
				t.Parallel()
				first := pageOf([]session.Session{
					{ID: "unrelated", Title: "Other"},
					{ID: "target", Title: "big eta"},
				}, true)
				d, ws := newTestSessionsPage(t, first, "unrelated")
				d.HandleMsg(tea.PasteMsg{Content: "beta"})
				require.Equal(t, "target", d.selectedSessionItem().ID())
				d.HandleMsg(tc.start)
				p, ok := RemotePanel(d)
				require.True(t, ok)
				require.Len(t, p.Options, 1)
				require.Equal(t, "target", p.Options[p.Selected].ID)
				d.HandleMsg(tea.PasteMsg{Content: "new"})

				if refresh != "before draw" {
					better := session.Session{ID: "better", Title: "beta"}
					d.AppendPage(SessionsPageMsg{After: first.Next, Page: pageOf([]session.Session{better}, false)})
					require.Equal(t, []string{"better", "target"}, visibleSessionIDs(d))
					require.Equal(t, "target", d.selectedSessionItem().ID())
					if refresh == "replace rows" {
						d.list.SetItems(sessionItems(d.com.Styles, d.sessionsMode, false, d.sessions...)...)
						d.list.SetSelected(0)
					}
					d.HandleMsg(keyMsg('!'))
					d.list.SetSelected(0)
					scr := uv.NewScreenBuffer(64, 18)
					cur := d.Draw(scr, uv.Rect(0, 0, 64, 18))
					require.Equal(t, "target", d.selectedSessionItem().ID())
					require.True(t, d.selectedSessionItem().focused)
					if tc.name == "rename" {
						require.NotNil(t, cur)
						require.Contains(t, strings.Split(ansi.Strip(scr.Render()), "\n")[cur.Y], "new!")
					}
					// NOTE: A stale selection must not redirect the command.
					d.list.SetSelected(0)
				}
				p, ok = RemotePanel(d)
				require.True(t, ok)
				require.Equal(t, "target", p.Options[p.Selected].ID)
				require.True(t, p.Options[p.Selected].Selected)
				require.Zero(t, d.list.Selected(), "projection must not move the cursor")
				action, ok := d.HandleMsg(tc.confirm).(ActionCmd)
				require.True(t, ok)
				require.Nil(t, action.Cmd())
				require.Equal(t, sessionsModeNormal, d.sessionsMode)
				if tc.name == "delete" {
					require.Equal(t, []string{"target"}, ws.deletedIDs)
				} else {
					want := "new"
					if refresh != "before draw" {
						want += "!"
					}
					require.Equal(t, want, p.Input)
					require.Equal(t, map[string]string{"target": want}, ws.renamed)
					require.Contains(t, visibleSessionIDs(d), "target")
					d.UpdateTitle(session.Session{ID: "target", Title: want})
				}
				require.Equal(t, "Other", d.sessions[0].Title)
				require.Equal(t, "beta", d.input.Value())
				require.NotContains(t, visibleSessionIDs(d), "target")
				require.Equal(t, len(visibleSessionIDs(d)), d.list.Len())
			})
		}
	}
}

func TestSessions_ConfirmationNeedsExistingTarget(t *testing.T) {
	t.Parallel()
	for _, start := range []tea.KeyPressMsg{ctrlX(), {Code: 'r', Mod: tea.ModCtrl}} {
		t.Run(start.String(), func(t *testing.T) {
			t.Parallel()
			d, _ := newTestSessions(t, twoTestSessions(), "s1")
			d.HandleMsg(tea.PasteMsg{Content: "missing"})
			require.Nil(t, d.HandleMsg(start))
			require.Equal(t, sessionsModeNormal, d.sessionsMode)

			for _, removeRow := range []bool{false, true} {
				d, ws := newTestSessions(t, twoTestSessions(), "s1")
				d.HandleMsg(start)
				d.HandleMsg(tea.PasteMsg{Content: "replacement"})
				if removeRow {
					d.list.SetItems(sessionItems(d.com.Styles, d.sessionsMode, false, d.sessions[1])...)
				} else {
					d.removeSession("s1")
				}
				_, ok := RemotePanel(d)
				require.False(t, ok, "never project a confirmation for a replacement row")
				confirm := enterKey
				if start == ctrlX() {
					confirm = keyMsg('y')
				}
				require.Nil(t, d.HandleMsg(confirm))
				require.Equal(t, sessionsModeNormal, d.sessionsMode)
				require.Empty(t, ws.deletedIDs)
				require.Empty(t, ws.renamed)
				require.Contains(t, visibleSessionIDs(d), "s2")
			}
		})
	}
}

func TestSessions_RenameScrollsToReorderedTarget(t *testing.T) {
	t.Parallel()
	first := pageOf([]session.Session{{ID: "target", Title: "big eta"}}, true)
	d, _ := newTestSessionsPage(t, first, "target")
	d.HandleMsg(tea.PasteMsg{Content: "beta"})
	d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	d.HandleMsg(tea.PasteMsg{Content: "draft"})
	better := numberedSessions(1, remoteRows+1)
	for i := range better {
		better[i].Title = "beta"
	}
	d.AppendPage(SessionsPageMsg{After: first.Next, Page: pageOf(better, false)})
	scr := uv.NewScreenBuffer(60, 14)
	cur := d.Draw(scr, uv.Rect(0, 0, 60, 14))
	require.NotNil(t, cur)
	require.Positive(t, d.list.OffsetIndex())
	require.Contains(t, strings.Split(ansi.Strip(scr.Render()), "\n")[cur.Y], "draft")
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "target", p.Options[p.Selected].ID)
	require.Equal(t, "draft", p.Input)
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.Equal(t, "target", d.selectedSessionItem().ID())
	require.Equal(t, "beta", d.input.Value())
}

// TestSessions_Paging_DropsStalePages verifies a page that no longer matches
// the one asked for does not change the list.
func TestSessions_Paging_DropsStalePages(t *testing.T) {
	t.Parallel()

	first := pageOf(numberedSessions(1, 15), true)
	extra := pageOf(numberedSessions(16, 20), false)

	t.Run("answering another cursor", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessionsPage(t, first, "s1")
		require.NotNil(t, d.loadNextPageCmd())

		other := session.PageCursor{UpdatedAt: 1, ID: "other"}
		require.Nil(t, d.AppendPage(SessionsPageMsg{After: other, Page: extra}))
		require.True(t, d.loadingPage)
		require.Len(t, d.sessions, 15)
	})

	t.Run("no page was asked for", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessionsPage(t, first, "s1")

		require.Nil(t, d.AppendPage(SessionsPageMsg{After: first.Next, Page: extra}))
		require.Len(t, d.sessions, 15)
		require.True(t, d.hasMore)
	})
}

// TestSessions_Paging_ReadErrorWarnsAndRetries verifies a failed read leaves
// the list as it was and lets the next request try again.
func TestSessions_Paging_ReadErrorWarnsAndRetries(t *testing.T) {
	t.Parallel()

	first := pageOf(numberedSessions(1, 15), true)
	d, ws := newTestSessionsPage(t, first, "s1")
	ws.pageErr = errors.New("boom")

	msg, ok := d.loadNextPageCmd()().(SessionsPageMsg)
	require.True(t, ok)
	require.ErrorIs(t, msg.Err, ws.pageErr)

	warn := d.AppendPage(msg)
	require.NotNil(t, warn)
	info, ok := warn().(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeWarn, info.Type)
	require.Contains(t, info.Msg, "boom")
	require.False(t, d.loadingPage)
	require.True(t, d.hasMore)
	require.Len(t, d.sessions, 15)

	require.NotNil(t, d.loadNextPageCmd(), "the read must be retried")
}

// TestSessions_Paging_DeleteKeepsTheCursor verifies deleting the last loaded
// session does not move where the next page starts.
func TestSessions_Paging_DeleteKeepsTheCursor(t *testing.T) {
	t.Parallel()

	first := pageOf(numberedSessions(1, 3), true)
	d, ws := newTestSessionsPage(t, first, "s3")

	d.HandleMsg(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
	d.HandleMsg(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotContains(t, visibleSessionIDs(d), "s3")

	d.loadNextPageCmd()()
	require.Equal(t, []sessionPageRequest{{after: first.Next, limit: SessionsPageSize}}, ws.pageRequests)
}

// TestSessions_HandleMsg_Select verifies enter dispatches the
// highlighted session.
func TestSessions_HandleMsg_Select(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessions(t, twoTestSessions(), "s1")
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})

	action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	resp, ok := action.(ActionSelectSession)
	require.True(t, ok)
	require.Equal(t, "s2", resp.Session.ID)
}

// TestSessions_HandleMsg_TypingFiltersList verifies free text narrows
// the list through the shared fuzzy filter.
func TestSessions_HandleMsg_TypingFiltersList(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessions(t, twoTestSessions(), "s1")
	var lastAction Action
	for _, r := range "Second" {
		lastAction = d.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, ok := lastAction.(ActionCmd)
	require.True(t, ok)
	require.Len(t, d.list.FilteredItems(), 1)
	item, ok := d.list.SelectedItem().(*SessionItem)
	require.True(t, ok)
	require.Equal(t, "s2", item.ID())
}

// TestSessions_HandleMsg_DeleteFlow verifies a busy session refuses
// deletion with a warning, an idle session moves into the confirm
// step, and both confirming and cancelling behave as their key
// implies.
func TestSessions_HandleMsg_DeleteFlow(t *testing.T) {
	t.Parallel()

	t.Run("a busy session refuses with a warning instead of confirming", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessions(t, twoTestSessions(), "s1")
		ws.busySessionID = "s1"

		action := d.HandleMsg(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
		resp, ok := action.(ActionCmd)
		require.True(t, ok)
		msg := resp.Cmd()
		info, ok := msg.(util.InfoMsg)
		require.True(t, ok)
		require.Equal(t, util.InfoTypeWarn, info.Type)
		require.Equal(t, sessionsModeNormal, d.sessionsMode)
	})

	t.Run("confirming removes the session and asks the workspace to delete it", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessions(t, twoTestSessions(), "s1")

		d.HandleMsg(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
		require.Equal(t, sessionsModeDeleting, d.sessionsMode)

		action := d.HandleMsg(tea.KeyPressMsg{Code: 'y', Text: "y"})
		resp, ok := action.(ActionCmd)
		require.True(t, ok)
		resp.Cmd()
		require.Equal(t, []string{"s1"}, ws.deletedIDs)
		require.Equal(t, sessionsModeNormal, d.sessionsMode)
		require.NotContains(t, visibleSessionIDs(d), "s1")
	})

	t.Run("cancelling leaves every session in place", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessions(t, twoTestSessions(), "s1")

		d.HandleMsg(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
		d.HandleMsg(tea.KeyPressMsg{Code: 'n', Text: "n"})

		require.Equal(t, sessionsModeNormal, d.sessionsMode)
		require.Empty(t, ws.deletedIDs)
		require.ElementsMatch(t, []string{"s1", "s2"}, visibleSessionIDs(d))
	})
}

// visibleSessionIDs collects the IDs of the SessionItems currently
// shown in the dialog's list.
func visibleSessionIDs(d *Session) []string {
	var ids []string
	for _, it := range d.list.FilteredItems() {
		if si, ok := it.(*SessionItem); ok && si != nil {
			ids = append(ids, si.ID())
		}
	}
	return ids
}

// TestSessions_HandleMsg_RenameFlow verifies typed text reaches the
// selected item's rename input, confirming with a non-blank title
// saves it, and a blank title or cancelling leaves the session alone.
func TestSessions_HandleMsg_RenameFlow(t *testing.T) {
	t.Parallel()

	t.Run("confirming a typed title saves it", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessions(t, twoTestSessions(), "s1")
		d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
		require.Equal(t, sessionsModeUpdating, d.sessionsMode)

		for _, r := range "Renamed" {
			d.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
		}

		action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		resp, ok := action.(ActionCmd)
		require.True(t, ok)
		resp.Cmd()
		require.Equal(t, sessionsModeNormal, d.sessionsMode)
		require.Equal(t, map[string]string{"s1": "Renamed"}, ws.renamed)
	})

	t.Run("confirming a blank title saves nothing", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessions(t, twoTestSessions(), "s1")
		d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})

		action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.Nil(t, action)
		require.Empty(t, ws.renamed)
		require.Equal(t, sessionsModeNormal, d.sessionsMode)
	})

	t.Run("cancelling discards the typed title", func(t *testing.T) {
		t.Parallel()
		d, ws := newTestSessions(t, twoTestSessions(), "s1")
		d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
		d.HandleMsg(tea.KeyPressMsg{Code: 'X', Text: "X"})

		action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
		require.Nil(t, action)
		require.Equal(t, sessionsModeNormal, d.sessionsMode)
		require.Empty(t, ws.renamed)
	})
}

func TestSessionTitleUpdatePreservesDraftAndSelection(t *testing.T) {
	t.Parallel()
	d, ws := newTestSessions(t, twoTestSessions(), "s2")
	d.UpdateTitle(session.Session{ID: "s1", Title: "Replaced"})
	require.Equal(t, "s2", d.selectedSessionItem().ID())
	d.HandleMsg(tea.PasteMsg{Content: "Second"})
	d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	d.HandleMsg(tea.PasteMsg{Content: "My draft"})
	d.UpdateTitle(session.Session{ID: "s2", Title: "No longer matches"})
	require.Equal(t, "My draft", d.renameItem.InputValue())
	action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionCmd)
	require.Nil(t, action.Cmd())
	require.Equal(t, "My draft", ws.renamed["s2"])
	require.Zero(t, d.list.Len())
}

func TestRemoteSessionsShowFilteredLanguage(t *testing.T) {
	t.Parallel()
	for _, mode := range []sessionsMode{sessionsModeNormal, sessionsModeUpdating, sessionsModeDeleting} {
		d, _ := newTestSessions(t, []session.Session{{ID: "s1", Title: "Login", TitleTranslation: "登录"}}, "s1")
		d.showTranslation = true
		d.rebuildRows()
		d.HandleMsg(tea.PasteMsg{Content: "登录"})
		if mode != sessionsModeNormal {
			d.beginEdit(mode)
		}
		panel, ok := RemotePanel(d)
		require.True(t, ok)
		require.Len(t, panel.Options, 1)
		require.Equal(t, "登录", panel.Options[0].Label)
	}
}

func TestSessionsRenamePreservesBackgroundUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	conn, err := db.Connect(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dir)) })
	sessions := session.NewService(db.New(conn), conn)
	before, err := sessions.Create(ctx, "old title")
	require.NoError(t, err)
	sty := styles.CharmtonePantera()
	ws := workspace.NewAppWorkspace(&app.App{Sessions: sessions}, nil)
	d := NewSessions(&common.Common{Styles: &sty}, ws, before.ID, session.Page{Sessions: []session.Session{before}}, false)
	d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	d.HandleMsg(tea.KeyPressMsg{Code: 'N', Text: "New title"})

	before.SummaryMessageID = "background-summary"
	before.Todos = []session.Todo{{Content: "keep me", Status: session.TodoStatusPending}}
	_, err = sessions.Save(ctx, before)
	require.NoError(t, err)
	require.NoError(t, sessions.AddCost(ctx, before.ID, 0.75))

	action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionCmd)
	require.Nil(t, action.Cmd())
	after, err := sessions.Get(ctx, before.ID)
	require.NoError(t, err)
	require.Equal(t, "New title", after.Title)
	require.Equal(t, 0.75, after.Cost)
	require.Equal(t, before.SummaryMessageID, after.SummaryMessageID)
	require.Equal(t, before.Todos, after.Todos)
}

func TestSessions_Draw(t *testing.T) {
	t.Parallel()

	draw := func(d *Session) string {
		scr := uv.NewScreenBuffer(60, 20)
		d.Draw(scr, uv.Rect(0, 0, 60, 20))
		return ansi.Strip(scr.Render())
	}

	t.Run("normal mode lists every session", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, twoTestSessions(), "s1")
		content := draw(d)
		require.Contains(t, content, "Sessions")
		require.Contains(t, content, "First")
		require.Contains(t, content, "Second")
	})

	t.Run("deleting mode asks for confirmation", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, twoTestSessions(), "s1")
		d.HandleMsg(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
		require.Contains(t, draw(d), "Delete this session?")
	})

	t.Run("updating mode asks for a new title", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, twoTestSessions(), "s2")
		d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown}) // move selection so the scroll loop runs
		d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
		content := draw(d)
		require.Contains(t, content, "Rename this session?")
	})

	t.Run("rename without a session keeps the filter visible", func(t *testing.T) {
		t.Parallel()
		d, _ := newTestSessions(t, nil, "")
		d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
		require.Equal(t, sessionsModeNormal, d.sessionsMode)
		require.Contains(t, draw(d), "Enter session name")
	})
}

// TestSessions_Help verifies each mode narrows the help hints to the
// keys that mode actually accepts.
func TestSessions_Help(t *testing.T) {
	t.Parallel()

	d, _ := newTestSessions(t, twoTestSessions(), "s1")

	keys := func() []string {
		var out []string
		for _, b := range d.ShortHelp() {
			out = append(out, b.Help().Key)
		}
		return out
	}

	require.ElementsMatch(t, []string{"↑↓", "ctrl+r", "ctrl+x", "enter", "esc"}, keys())
	require.NotEmpty(t, d.FullHelp())

	d.HandleMsg(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
	require.ElementsMatch(t, []string{"y", "n"}, keys())
	require.NotEmpty(t, d.FullHelp())

	d.HandleMsg(tea.KeyPressMsg{Code: 'n', Text: "n"})
	d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	require.ElementsMatch(t, []string{"enter", "esc"}, keys())
	require.NotEmpty(t, d.FullHelp())
}

// TestSessions_CursorAccountsForWideRunes verifies the filter
// input's screen cursor lands past double-width runes (CJK text) by
// their real display width, not by rune count.
func TestSessions_CursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	dASCII, _ := newTestSessions(t, twoTestSessions(), "s1")
	for _, r := range "abc" {
		dASCII.HandleMsg(keyMsg(r))
	}
	curASCII := dASCII.Cursor()
	require.NotNil(t, curASCII)

	dCJK, _ := newTestSessions(t, twoTestSessions(), "s1")
	for _, r := range "不好呀" {
		dCJK.HandleMsg(keyMsg(r))
	}
	curCJK := dCJK.Cursor()
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}
