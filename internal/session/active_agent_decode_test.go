package session

import (
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
)

// newActiveAgentTestService builds a session service over a real
// SQLite file, and hands back the connection so a test can write a
// column value the service itself would never produce.
func newActiveAgentTestService(t *testing.T) (Service, *sql.DB) {
	t.Helper()

	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	return NewService(db.New(conn), conn), conn
}

// corruptActiveAgent writes a blob the decoder cannot read, standing in
// for a truncated write, a downgrade, or a hand-edited database.
func corruptActiveAgent(t *testing.T, conn *sql.DB, sessionID string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		"UPDATE sessions SET active_agent = ? WHERE id = ?", `{"agent":`, sessionID)
	require.NoError(t, err)
}

// TestACorruptActiveAgentIsNotAFreshSession is A4. An undecodable blob
// used to be logged and dropped, leaving the zero state — which reads
// downstream as "this session never picked anything" and quietly moved
// it onto the default agent, model and provider. The failure has to
// reach the caller instead.
func TestACorruptActiveAgentIsNotAFreshSession(t *testing.T) {
	sessions, conn := newActiveAgentTestService(t)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	require.NoError(t, sessions.UpdateActiveAgent(t.Context(), created.ID, config.ActiveAgentState{
		Agent:        "reviewer",
		SessionModel: config.ModelSelection{Provider: "mock", Model: "large-model"},
	}))

	corruptActiveAgent(t, conn, created.ID)

	_, err = sessions.Get(t.Context(), created.ID)
	require.Error(t, err, "a session whose agent cannot be decoded must not load as a default one")
	require.Contains(t, err.Error(), created.ID,
		"the error must name the session so it can be repaired")

	_, err = sessions.GetLast(t.Context())
	require.Error(t, err)

	_, err = sessions.List(t.Context())
	require.Error(t, err)
}

// TestAnEmptyActiveAgentIsAFreshSession is the other half: absent is
// not corrupt. A session that has never picked anything must still load
// cleanly, or every session would fail closed on its first turn.
func TestAnEmptyActiveAgentIsAFreshSession(t *testing.T) {
	sessions, _ := newActiveAgentTestService(t)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, fetched.ActiveAgent.IsZero(),
		"a session that picked nothing carries no delta")

	listed, err := sessions.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
}

// TestAStoredActiveAgentRoundTrips guards the happy path the two tests
// above bracket: a decodable delta must survive the write and the read
// unchanged, or "fail closed on corruption" would be indistinguishable
// from "fail closed on everything".
func TestAStoredActiveAgentRoundTrips(t *testing.T) {
	sessions, conn := newActiveAgentTestService(t)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	want := config.ActiveAgentState{
		Agent:        "reviewer",
		SessionModel: config.ModelSelection{Provider: "mock", Model: "large-model"},
		AgentPicks: map[string]config.ModelSelection{
			"explore": {Provider: "mock", Model: "small-model"},
			"general": {Inherited: true},
		},
	}
	require.NoError(t, sessions.UpdateActiveAgent(t.Context(), created.ID, want))

	var raw string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		"SELECT active_agent FROM sessions WHERE id = ?", created.ID).Scan(&raw))
	require.JSONEq(t, `{
		"agent": "reviewer",
		"session_selection": {"provider": "mock", "model": "large-model"},
		"agent_selections": {
			"explore": {"provider": "mock", "model": "small-model"},
			"general": {"inherited": true}
		}
	}`, raw)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, want, fetched.ActiveAgent)
}

func TestActiveAgentSelectionMigration(t *testing.T) {
	sessions, conn := newActiveAgentTestService(t)
	ctx := t.Context()
	require.NoError(t, goose.DownToContext(ctx, conn, "migrations", 20261225000000))

	insert := func(id string, state any) {
		t.Helper()
		_, err := conn.ExecContext(ctx, `INSERT INTO sessions
			(id, title, agent, active_agent, created_at, updated_at)
			VALUES (?, 'test', 'reviewer', ?, 100, 123)`, id, state)
		require.NoError(t, err)
	}
	insert("root", `{
		"agent":"reviewer", "think":false, "extra":42,
		"session_model":{"model":{"provider":"mock","model":"large","variant":"default"},"variant":""},
		"agent_picks":{
			"explore":{"model":{"provider":"mock","model":"small","variant":["a","b"]}},
			"general":{"inherited":true,"variant":"careful"},
			"session":{"variant":[]},
			"0":{"inherited":true},
			"qa.review[1]":{"variant":["fast","deep"]}
		}
	}`)
	insert("local", `{"agent":"reviewer","think":true,"session_model":{"inherited":true,"variant":[]}}`)
	insert("tree", `{"agent":"reviewer","agent_picks":{"custom-id":{"model":{"provider":"p","model":"m"}}}}`)
	insert("mixed", `{"agent":"reviewer","session_model":{"variant":"fast"},
		"agent_picks":{"general":{"inherited":true}},"agent_selections":{"general":{"variant":"new"}}}`)

	insert("absent", nil)
	unchanged := map[string]string{
		"empty":      "",
		"truncated":  `{"agent":"reviewer","session_model":`,
		"pre-stack":  `{"agent":"reviewer","model":{"model":"old","provider":"old"},"agent_models":{},"think":true}`,
		"current":    `{"agent":"reviewer", "session_selection":{"provider":"p","model":"m"}}`,
		"conflict":   `{"agent":"reviewer", "session_selection":{"inherited":true},"session_model":{"variant":"old"}}`,
		"bad-map":    `{"agent":"reviewer","agent_picks":[{"inherited":true}]}`,
		"bad-think":  `{"agent":"reviewer","think":"false","session_model":{"variant":"old"}}`,
		"bad-pick":   `{"agent":"reviewer","session_model":{"model":"not an object"}}`,
		"bad-entry":  `{"agent":"reviewer","agent_picks":{"one":{"inherited":true},"two":"broken"}}`,
		"bad-model":  `{"agent":"reviewer","session_model":{"model":{"provider":"p"}}}`,
		"bad-stack":  `{"agent":"reviewer","session_model":{"variant":["ok",7]}}`,
		"bad-source": `{"agent":"reviewer","session_model":{"inherited":true,"model":{"provider":"p","model":"m"}}}`,
	}
	for id, raw := range unchanged {
		insert(id, raw)
	}

	require.NoError(t, goose.UpContext(ctx, conn, "migrations"))
	root, err := sessions.Get(ctx, "root")
	require.NoError(t, err)
	require.Equal(t, config.ActiveAgentState{
		Agent:        "reviewer",
		Think:        new(false),
		SessionModel: config.ModelSelection{Provider: "mock", Model: "large", Variant: new(config.VariantStack)},
		AgentPicks: map[string]config.ModelSelection{
			"explore":      {Provider: "mock", Model: "small", Variant: &config.VariantStack{"a", "b"}},
			"general":      {Inherited: true, Variant: &config.VariantStack{"careful"}},
			"session":      {Variant: new(config.VariantStack)},
			"0":            {Inherited: true},
			"qa.review[1]": {Variant: &config.VariantStack{"fast", "deep"}},
		},
	}, root.ActiveAgent)

	read := func(id string) sql.NullString {
		t.Helper()
		var raw sql.NullString
		var updated int64
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT active_agent, updated_at FROM sessions WHERE id = ?", id).Scan(&raw, &updated))
		require.Equal(t, int64(123), updated, id)
		return raw
	}
	raw := read("root").String
	require.NotContains(t, raw, `"session_model"`)
	require.NotContains(t, raw, `"agent_picks"`)
	require.Contains(t, raw, `"extra":42`)
	require.JSONEq(t, `{"agent":"reviewer","think":true,
		"session_selection":{"inherited":true,"variant":[]}}`, read("local").String)
	require.JSONEq(t, `{"agent":"reviewer",
		"agent_selections":{"custom-id":{"provider":"p","model":"m"}}}`, read("tree").String)
	require.JSONEq(t, `{"agent":"reviewer","session_selection":{"variant":"fast"},
		"agent_picks":{"general":{"inherited":true}},
		"agent_selections":{"general":{"variant":"new"}}}`, read("mixed").String)
	require.False(t, read("absent").Valid)
	for id, want := range unchanged {
		require.Equal(t, sql.NullString{String: want, Valid: true}, read(id), id)
	}
	_, err = sessions.Get(ctx, "truncated")
	require.ErrorContains(t, err, "truncated")

	_, err = conn.ExecContext(ctx, "UPDATE sessions SET title = 'renamed' WHERE id = 'root'")
	require.NoError(t, err)
	var updated int64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT updated_at FROM sessions WHERE id = 'root'").Scan(&updated))
	require.Greater(t, updated, int64(123), "normal updates must still refresh session timestamps")
}

func TestDecoderIgnoresLegacyModelPicksAfterMigration(t *testing.T) {
	sessions, conn := newActiveAgentTestService(t)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	for _, legacy := range []string{
		`{"agent":"reviewer","model":{"model":"old","provider":"old"},"variant":"careful",
		  "agent_models":{"reviewer":{"model":{"model":"old","provider":"old"}}},"think":true}`,
		`{"agent":"reviewer","session_model":{"model":{"model":"old","provider":"old"},"variant":"careful"},
		  "agent_picks":{"explore":{"model":{"model":"old","provider":"old"}},"general":{"inherited":true}},"think":true}`,
	} {
		_, err = conn.ExecContext(t.Context(),
			"UPDATE sessions SET active_agent = ? WHERE id = ?", legacy, created.ID)
		require.NoError(t, err)
		require.NoError(t, goose.UpContext(t.Context(), conn, "migrations"))

		fetched, err := sessions.Get(t.Context(), created.ID)
		require.NoError(t, err)
		require.Equal(t, config.ActiveAgentState{Agent: "reviewer", Think: new(true)}, fetched.ActiveAgent)
	}
}

// TestDeletingASessionWithACorruptAgentStillAnnounces pins the one
// caller that must tolerate the bad blob. The row is already gone, so
// what it used to run is moot — refusing to publish the deletion would
// leave every listener caching a session that no longer exists.
func TestDeletingASessionWithACorruptAgentStillAnnounces(t *testing.T) {
	sessions, conn := newActiveAgentTestService(t)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	corruptActiveAgent(t, conn, created.ID)

	events := sessions.Subscribe(t.Context())
	require.NoError(t, sessions.Delete(t.Context(), created.ID))

	select {
	case ev := <-events:
		require.Equal(t, created.ID, ev.Payload.ID,
			"the deletion must carry the identity subscribers evict on")
	default:
		t.Fatal("deleting a session with a corrupt agent published nothing")
	}
}
