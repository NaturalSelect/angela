package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// newTestConfigStore builds a real config.ConfigStore rooted at a
// throwaway HOME/XDG tree, mirroring internal/config's own
// isolateReloadEnv test helper, so a test never reads or writes the
// developer's real config files. Callers must not use t.Parallel():
// it calls t.Setenv.
func newTestConfigStore(t *testing.T) *config.ConfigStore {
	t.Helper()
	return newTestConfigStoreInDir(t, t.TempDir())
}

// newTestConfigStoreInDir is newTestConfigStore for a caller that needs
// control over the working directory the store resolves paths against
// (e.g. project-initialization checks that read directory contents).
func newTestConfigStoreInDir(t *testing.T, workingDir string) *config.ConfigStore {
	t.Helper()
	isolated := t.TempDir()
	t.Setenv("HOME", isolated)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(isolated, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(isolated, ".local", "share"))
	t.Setenv("ANGELA_GLOBAL_CONFIG", filepath.Join(isolated, ".config", "angela"))

	store, err := config.Load(workingDir, t.TempDir(), false)
	require.NoError(t, err)
	return store
}

// awFixture bundles an AppWorkspace with gomock doubles for every
// service dependency AppWorkspace can reach through app.App, so tests
// can set expectations without a real database or LLM provider.
type awFixture struct {
	ws       *AppWorkspace
	app      *app.App
	sessions *MockSessionService
	messages *MockMessageService
	history  *MockHistoryService
	files    *MockFileTracker
	coord    *MockCoordinator
}

// newAWFixture builds an AppWorkspace over app.NewForTest with every
// mockable service wired to a gomock double. The config store is nil,
// which is safe here: none of the methods exercised through this
// fixture read AppWorkspace.store.
func newAWFixture(t *testing.T) *awFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := app.NewForTest(t.Context())
	t.Cleanup(a.ShutdownForTest)

	fx := &awFixture{
		app:      a,
		sessions: NewMockSessionService(ctrl),
		messages: NewMockMessageService(ctrl),
		history:  NewMockHistoryService(ctrl),
		files:    NewMockFileTracker(ctrl),
		coord:    NewMockCoordinator(ctrl),
	}
	a.Sessions = fx.sessions
	a.Messages = fx.messages
	a.History = fx.history
	a.FileTracker = fx.files
	a.AgentCoordinator = fx.coord
	fx.ws = NewAppWorkspace(a, nil)
	return fx
}

func TestAppWorkspace_CreateSession(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		want := session.Session{ID: "s1", Title: "hello"}
		fx.sessions.EXPECT().Create(gomock.Any(), "hello").Return(want, nil)
		fx.coord.EXPECT().AdoptDraft(gomock.Any(), "s1").Return(nil)

		got, err := fx.ws.CreateSession(t.Context(), "hello")
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("insert failed")
		fx.sessions.EXPECT().Create(gomock.Any(), "hello").Return(session.Session{}, boom)

		_, err := fx.ws.CreateSession(t.Context(), "hello")
		require.ErrorIs(t, err, boom)
	})

	t.Run("propagates a failed draft adoption", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		want := session.Session{ID: "s1", Title: "hello"}
		boom := errors.New("draft adoption failed")
		fx.sessions.EXPECT().Create(gomock.Any(), "hello").Return(want, nil)
		fx.coord.EXPECT().AdoptDraft(gomock.Any(), "s1").Return(boom)

		_, err := fx.ws.CreateSession(t.Context(), "hello")
		require.ErrorIs(t, err, boom,
			"a session created before its draft pick lands must not look like a plain success")
	})

	t.Run("skips draft adoption mid-onboarding", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.app.AgentCoordinator = nil
		want := session.Session{ID: "s1", Title: "hello"}
		fx.sessions.EXPECT().Create(gomock.Any(), "hello").Return(want, nil)

		got, err := fx.ws.CreateSession(t.Context(), "hello")
		require.NoError(t, err,
			"onboarding creates a session before any coordinator exists to adopt a draft into it")
		require.Equal(t, want, got)
	})
}

// TestAppWorkspace_GetSession_NotFound pins that the session package's
// sentinel error survives the AppWorkspace passthrough unwrapped, since
// callers above this layer branch on errors.Is(err, session.ErrSessionNotFound).
func TestAppWorkspace_GetSession_NotFound(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.sessions.EXPECT().Get(gomock.Any(), "missing").Return(session.Session{}, session.ErrSessionNotFound)

	_, err := fx.ws.GetSession(t.Context(), "missing")
	require.ErrorIs(t, err, session.ErrSessionNotFound)
}

func TestAppWorkspace_GetSession_Success(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	want := session.Session{ID: "s1", Title: "hello"}
	fx.sessions.EXPECT().Get(gomock.Any(), "s1").Return(want, nil)

	got, err := fx.ws.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// newTestImagesApp returns an app.App wired to a real, SQLite-backed
// Images service (there is no MockImagesService in this package,
// unlike the other awFixture dependencies), plus a session ID already
// present in the same database so callers can create fixture images
// that satisfy the generated images table's foreign key.
func newTestImagesApp(t *testing.T) (*app.App, string) {
	t.Helper()
	a := app.NewForTest(t.Context())
	t.Cleanup(a.ShutdownForTest)

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	q := db.New(conn)
	a.Images = images.NewService(q)

	sessionID := uuid.New().String()
	_, err = q.CreateSession(t.Context(), db.CreateSessionParams{ID: sessionID, Title: "Test Session"})
	require.NoError(t, err)

	return a, sessionID
}

// TestAppWorkspace_GetGeneratedImage_Success verifies that a generated
// image persisted through the Images service round-trips through the
// AppWorkspace passthrough unchanged, including its raw bytes.
func TestAppWorkspace_GetGeneratedImage_Success(t *testing.T) {
	t.Parallel()
	a, sessionID := newTestImagesApp(t)
	created, err := a.Images.Create(t.Context(), images.CreateParams{
		SessionID: sessionID,
		Prompt:    "a cat",
		Provider:  "openai",
		Model:     "gpt-image-1",
		MIMEType:  "image/png",
		Width:     16,
		Height:    16,
		Data:      []byte("fake-png-bytes"),
	})
	require.NoError(t, err)

	got, err := NewAppWorkspace(a, nil).GetGeneratedImage(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, created, got)
}

// TestAppWorkspace_GetGeneratedImage_NotFound pins that the images
// package's sentinel error survives the AppWorkspace passthrough
// unwrapped, since callers above this layer (the UI's image preview)
// branch on errors.Is(err, images.ErrNotFound).
func TestAppWorkspace_GetGeneratedImage_NotFound(t *testing.T) {
	t.Parallel()
	a, _ := newTestImagesApp(t)

	_, err := NewAppWorkspace(a, nil).GetGeneratedImage(t.Context(), "img_doesnotexist")
	require.ErrorIs(t, err, images.ErrNotFound)
}

// TestAppWorkspace_ListSessionImages_Success verifies that a
// session's generated images round-trip through the AppWorkspace
// passthrough, newest first.
func TestAppWorkspace_ListSessionImages_Success(t *testing.T) {
	t.Parallel()
	a, sessionID := newTestImagesApp(t)

	first, err := a.Images.Create(t.Context(), images.CreateParams{
		SessionID: sessionID,
		Prompt:    "a cat",
		Provider:  "openai",
		Model:     "gpt-image-1",
		MIMEType:  "image/png",
		Data:      []byte("fake-png-bytes-1"),
	})
	require.NoError(t, err)
	second, err := a.Images.Create(t.Context(), images.CreateParams{
		SessionID: sessionID,
		Prompt:    "a dog",
		Provider:  "openai",
		Model:     "gpt-image-1",
		MIMEType:  "image/png",
		Data:      []byte("fake-png-bytes-2"),
	})
	require.NoError(t, err)

	got, err := NewAppWorkspace(a, nil).ListSessionImages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, second.ID, got[0].ID)
	require.Equal(t, first.ID, got[1].ID)
}

func TestAppWorkspace_ListSessions(t *testing.T) {
	t.Parallel()

	t.Run("returns sessions", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		want := []session.Session{{ID: "s1"}, {ID: "s2"}}
		fx.sessions.EXPECT().List(gomock.Any()).Return(want, nil)

		got, err := fx.ws.ListSessions(t.Context())
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	t.Run("empty list is not an error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.sessions.EXPECT().List(gomock.Any()).Return(nil, nil)

		got, err := fx.ws.ListSessions(t.Context())
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("query failed")
		fx.sessions.EXPECT().List(gomock.Any()).Return(nil, boom)

		_, err := fx.ws.ListSessions(t.Context())
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_ListSessionPage(t *testing.T) {
	t.Parallel()

	t.Run("passes the cursor and limit through", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		after := session.PageCursor{UpdatedAt: 42, ID: "s0"}
		want := session.Page{
			Sessions: []session.Session{{ID: "s1"}},
			HasMore:  true,
			Next:     session.PageCursor{UpdatedAt: 41, ID: "s1"},
		}
		fx.sessions.EXPECT().ListPage(gomock.Any(), after, 50).Return(want, nil)

		got, err := fx.ws.ListSessionPage(t.Context(), after, 50)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("query failed")
		fx.sessions.EXPECT().ListPage(gomock.Any(), session.PageCursor{}, 1).Return(session.Page{}, boom)

		_, err := fx.ws.ListSessionPage(t.Context(), session.PageCursor{}, 1)
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_RenameSession(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		var locked bool
		fx.coord.EXPECT().LockSession(gomock.Any(), "s1").DoAndReturn(func(context.Context, string) (func(), bool) {
			locked = true
			return func() { locked = false }, true
		})
		var saved bool
		fx.sessions.EXPECT().Rename(gomock.Any(), "s1", "新标题").Do(func(context.Context, string, string) {
			require.True(t, locked)
			saved = true
		}).Return(nil)
		title := message.BilingualText{Working: "new", Communication: "新标题"}
		fx.coord.EXPECT().TranslateTitleInput(gomock.Any(), "s1", "新标题").DoAndReturn(func(context.Context, string, string) message.BilingualText {
			require.True(t, saved)
			require.False(t, locked)
			return title
		})
		fx.sessions.EXPECT().RenameIfProvisional(gomock.Any(), "s1", "新标题", title).Return(nil)
		require.NoError(t, fx.ws.RenameSession(t.Context(), "s1", "新标题"))
		require.False(t, locked)
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.app.AgentCoordinator = nil
		boom := errors.New("rename failed")
		fx.sessions.EXPECT().Rename(gomock.Any(), "s1", "new").Return(boom)

		err := fx.ws.RenameSession(t.Context(), "s1", "new")
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_DeleteSession(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.sessions.EXPECT().Delete(gomock.Any(), "s1").Return(nil)

		require.NoError(t, fx.ws.DeleteSession(t.Context(), "s1"))
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("delete failed")
		fx.sessions.EXPECT().Delete(gomock.Any(), "s1").Return(boom)

		require.ErrorIs(t, fx.ws.DeleteSession(t.Context(), "s1"), boom)
	})
}

func TestAppWorkspace_CreateAgentToolSessionID(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	fx.sessions.EXPECT().CreateAgentToolSessionID("msg-1", "call-1").Return("msg-1$$call-1")

	require.Equal(t, "msg-1$$call-1", fx.ws.CreateAgentToolSessionID("msg-1", "call-1"))
}

func TestAppWorkspace_ParseAgentToolSessionID(t *testing.T) {
	t.Parallel()

	t.Run("recognized agent tool session", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.sessions.EXPECT().ParseAgentToolSessionID("msg-1$$call-1").Return("msg-1", "call-1", true)

		msgID, callID, ok := fx.ws.ParseAgentToolSessionID("msg-1$$call-1")
		require.True(t, ok)
		require.Equal(t, "msg-1", msgID)
		require.Equal(t, "call-1", callID)
	})

	t.Run("not an agent tool session", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		fx.sessions.EXPECT().ParseAgentToolSessionID("plain-id").Return("", "", false)

		_, _, ok := fx.ws.ParseAgentToolSessionID("plain-id")
		require.False(t, ok)
	})
}

// TestAppWorkspace_SetCurrentSession pins that reporting the current
// session never errors, including when clearing it with an empty ID
// (landing screen) and when herdr is not attached (nil client).
func TestAppWorkspace_SetCurrentSession(t *testing.T) {
	t.Parallel()

	for _, sessionID := range []string{"sess-1", ""} {
		t.Run("sessionID="+sessionID, func(t *testing.T) {
			t.Parallel()
			fx := newAWFixture(t)
			require.NoError(t, fx.ws.SetCurrentSession(t.Context(), sessionID))
		})
	}
}

// TestAppWorkspace_SetClientImageSupport pins that reporting client
// image support in local mode never errors and always reaches the
// underlying App, for both a positive and negative report.
func TestAppWorkspace_SetClientImageSupport(t *testing.T) {
	t.Parallel()

	for _, supported := range []bool{true, false} {
		t.Run(fmt.Sprintf("supported=%v", supported), func(t *testing.T) {
			t.Parallel()
			fx := newAWFixture(t)
			require.NoError(t, fx.ws.SetClientImageSupport(t.Context(), supported))
			require.Equal(t, supported, fx.app.ClientImageSupported())
		})
	}
}

// TestAppWorkspace_ListMessages_FlushError verifies that a FlushAll
// failure short-circuits before List runs: List debounces streaming
// updates in memory, so a caller must never read stale state after a
// failed flush. The mock has no List expectation, so an unwanted call
// would fail the test on its own.
func TestAppWorkspace_ListMessages_FlushError(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	boom := errors.New("flush failed")
	fx.messages.EXPECT().FlushAll(gomock.Any()).Return(boom)

	got, err := fx.ws.ListMessages(t.Context(), "sess-1")
	require.ErrorIs(t, err, boom)
	require.Nil(t, got)
}

func TestAppWorkspace_ListMessages_Success(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	want := []message.Message{{ID: "m1"}, {ID: "m2"}}
	gomock.InOrder(
		fx.messages.EXPECT().FlushAll(gomock.Any()).Return(nil),
		fx.messages.EXPECT().List(gomock.Any(), "sess-1").Return(want, nil),
	)

	got, err := fx.ws.ListMessages(t.Context(), "sess-1")
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestAppWorkspace_ListMessagePage_FlushError(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	boom := errors.New("flush failed")
	fx.messages.EXPECT().FlushAll(gomock.Any()).Return(boom)

	got, err := fx.ws.ListMessagePage(t.Context(), "sess-1", "", 200)
	require.ErrorIs(t, err, boom)
	require.Empty(t, got.Messages)
}

func TestAppWorkspace_ListMessagePage_Success(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	want := message.Page{Messages: []message.Message{{ID: "m1"}, {ID: "m2"}}, HasOlder: true}
	gomock.InOrder(
		fx.messages.EXPECT().FlushAll(gomock.Any()).Return(nil),
		fx.messages.EXPECT().ListPage(gomock.Any(), "sess-1", "m3", 200).Return(want, nil),
	)

	got, err := fx.ws.ListMessagePage(t.Context(), "sess-1", "m3", 200)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestAppWorkspace_ListMessageTail(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	want := message.Page{Messages: []message.Message{{ID: "m2"}}, HasOlder: true}
	gomock.InOrder(
		fx.messages.EXPECT().FlushAll(gomock.Any()).Return(nil),
		fx.messages.EXPECT().ListTail(gomock.Any(), "sess-1", 1).Return(want, nil),
	)
	got, err := fx.ws.ListMessageTail(t.Context(), "sess-1", 1)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestAppWorkspace_ListMessagePageSince(t *testing.T) {
	t.Parallel()
	fx := newAWFixture(t)
	want := []message.Message{{ID: "m2"}}
	boom := errors.New("flush failed")
	gomock.InOrder(
		fx.messages.EXPECT().FlushAll(gomock.Any()).Return(boom),
		fx.messages.EXPECT().FlushAll(gomock.Any()).Return(nil),
		fx.messages.EXPECT().ListSincePage(gomock.Any(), "sess-1", "m2", 1).Return(want, "m3", nil),
	)
	_, _, err := fx.ws.ListMessagePageSince(t.Context(), "sess-1", "m2", 1)
	require.ErrorIs(t, err, boom)
	got, next, err := fx.ws.ListMessagePageSince(t.Context(), "sess-1", "m2", 1)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, "m3", next)
}

func TestAppWorkspace_ListUserMessages(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		want := []message.Message{{ID: "m1"}}
		fx.messages.EXPECT().ListUserMessages(gomock.Any(), "sess-1").Return(want, nil)

		got, err := fx.ws.ListUserMessages(t.Context(), "sess-1")
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("query failed")
		fx.messages.EXPECT().ListUserMessages(gomock.Any(), "sess-1").Return(nil, boom)

		_, err := fx.ws.ListUserMessages(t.Context(), "sess-1")
		require.ErrorIs(t, err, boom)
	})
}

func TestAppWorkspace_ListAllUserMessages(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		want := []message.Message{{ID: "m1"}, {ID: "m2"}}
		fx.messages.EXPECT().ListAllUserMessages(gomock.Any()).Return(want, nil)

		got, err := fx.ws.ListAllUserMessages(t.Context())
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	t.Run("propagates service error", func(t *testing.T) {
		t.Parallel()
		fx := newAWFixture(t)
		boom := errors.New("query failed")
		fx.messages.EXPECT().ListAllUserMessages(gomock.Any()).Return(nil, boom)

		_, err := fx.ws.ListAllUserMessages(t.Context())
		require.ErrorIs(t, err, boom)
	})
}

type eventsProbe struct{ name string }

func TestAppWorkspace_Events(t *testing.T) {
	t.Parallel()

	newWorkspace := func(t *testing.T) (*AppWorkspace, *app.App) {
		t.Helper()
		a := app.NewForTest(t.Context())
		t.Cleanup(a.ShutdownForTest)
		return NewAppWorkspace(a, nil), a
	}
	next := func(t *testing.T, ch <-chan pubsub.Event[any]) (pubsub.Event[any], bool) {
		t.Helper()
		select {
		case ev, ok := <-ch:
			return ev, ok
		case <-time.After(5 * time.Second):
			require.FailNow(t, "timed out waiting for an event")
			return pubsub.Event[any]{}, false
		}
	}

	t.Run("every subscriber receives every event", func(t *testing.T) {
		t.Parallel()
		ws, a := newWorkspace(t)
		first := ws.Events(t.Context())
		second := ws.Events(t.Context())

		a.SendEvent(eventsProbe{name: "one"})

		for _, ch := range []<-chan pubsub.Event[any]{first, second} {
			ev, ok := next(t, ch)
			require.True(t, ok)
			require.Equal(t, pubsub.UpdatedEvent, ev.Type)
			require.Equal(t, eventsProbe{name: "one"}, ev.Payload)
		}
	})

	t.Run("cancelling one subscription leaves the others running", func(t *testing.T) {
		t.Parallel()
		ws, a := newWorkspace(t)
		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancelled := ws.Events(cancelledCtx)
		kept := ws.Events(t.Context())

		cancel()
		require.Eventually(t, func() bool {
			select {
			case _, ok := <-cancelled:
				return !ok
			default:
				return false
			}
		}, 5*time.Second, 5*time.Millisecond, "a cancelled subscription must close its channel")

		a.SendEvent(eventsProbe{name: "after"})
		ev, ok := next(t, kept)
		require.True(t, ok)
		require.Equal(t, eventsProbe{name: "after"}, ev.Payload)
	})
}

// NOTE: Not parallel, because newTestConfigStore calls t.Setenv.
func TestAppWorkspace_ListCustomCommands(t *testing.T) {
	store := newTestConfigStore(t)
	ws := NewAppWorkspace(nil, store)

	got, err := ws.ListCustomCommands(t.Context())
	require.NoError(t, err)
	require.Empty(t, got, "a fresh data directory has no custom commands")

	dir := filepath.Join(store.Config().Options.DataDirectory, "commands")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "greet.md"), []byte("Say hello to $NAME."), 0o644))

	got, err = ws.ListCustomCommands(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "project:greet", got[0].ID)
	require.Equal(t, "Say hello to $NAME.", got[0].Content)
	require.Len(t, got[0].Arguments, 1)
	require.Equal(t, "NAME", got[0].Arguments[0].ID)
}
