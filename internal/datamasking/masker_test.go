package datamasking

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/db"
)

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	literal := placeholder()
	for _, s := range []string{literal, "Asia/Shanghai", "zh-CN", "2001:db8::12", "192.0.2.17", "13812345678", "110101199001011234", "mysql://example@192.0.2.1/db", "sk-" + strings.Repeat("x", 24), "eyJabcdefghijk.abcdefghijk.abcdefghijk", "-----BEGIN PRIVATE KEY-----\nexample\n-----END PRIVATE KEY-----"} {
		text := s
		m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { text = m.Text(text) })
		require.NoError(t, err)
		require.NotEqual(t, s, text)
		require.Equal(t, s, m.RestoreText(text))
		for i := 1; i < len(text); i++ {
			a, b := SplitPending("a" + text[:i])
			require.Equal(t, "a", a)
			require.Equal(t, text[:i], b)
		}
	}
	for _, s := range []string{"localhost 127.0.0.1 0.0.0.0 ::1", "1238138123456789", "256.1.1.1", "/Asia/Shanghai", "foo-zh-CN"} {
		require.Empty(t, matches(s))
	}
}

func TestCredentialLabelsAndLiteralMarkers(t *testing.T) {
	t.Parallel()
	for _, label := range []string{"DB_PASSWORD=", "OPENAI_API_KEY=", "APP_SECRET: ", "secret_key=", "access_token=", "Bearer "} {
		value := "example1234567890"
		s := label + value
		m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { s = m.Text(s) })
		require.NoError(t, err)
		require.NotContains(t, s, value)
		require.True(t, strings.HasPrefix(s, label))
		require.Equal(t, label+value, m.RestoreText(s))
	}
	original := "-----BEGIN PRIVATE KEY-----\n" + placeholder() + "\nexample\n-----END PRIVATE KEY-----"
	s := original
	m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { s = m.Text(s) })
	require.NoError(t, err)
	require.NotContains(t, s, "example")
	require.Equal(t, original, m.RestoreText(s))
}

func TestJSONAndEcho(t *testing.T) {
	t.Parallel()
	original := ` { "arr": [ {"password":"a\"b\ncd123", "192.0.2.1":"192.0.2.1"},9007199254740993,null,true] }`
	s, echo := original, "a\"b\ncd123"
	m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { echo = m.Text(echo); s = m.JSON(s) })
	require.NoError(t, err)
	require.Contains(t, s, echo)
	require.NotContains(t, s, "cd123")
	require.Contains(t, s, `"192.0.2.1":`)
	require.Contains(t, s, "9007199254740993")
	require.JSONEq(t, original, m.RestoreJSON(s))
	require.Equal(t, `{"a":"`+echo, m.RestoreJSON(`{"a":"`+echo))
}

func TestSessionMaskings(t *testing.T) {
	t.Parallel()
	ctx, dir := t.Context(), t.TempDir()
	conn, err := db.Connect(ctx, dir)
	require.NoError(t, err)
	q := db.New(conn)
	for _, id := range []string{"a", "b"} {
		_, err = q.CreateSession(ctx, db.CreateSessionParams{ID: id})
		require.NoError(t, err)
	}
	mask := func(ctx context.Context, id, s string) (string, error) {
		_, err := NewStore(conn).Mask(ctx, id, func(m *Masker) { s = m.Text(s) })
		return s, err
	}
	type result struct {
		value string
		err   error
	}
	ch := make(chan result, 8)
	for range cap(ch) {
		go func() { s, err := mask(ctx, "a", "password: example-value"); ch <- result{s, err} }()
	}
	first := <-ch
	require.NoError(t, first.err)
	for range cap(ch) - 1 {
		r := <-ch
		require.NoError(t, r.err)
		require.Equal(t, first.value, r.value)
	}
	require.NoError(t, db.Release(dir))
	conn, err = db.Connect(ctx, dir)
	require.NoError(t, err)
	defer db.Release(dir)
	token, err := mask(ctx, "a", "example-value")
	require.NoError(t, err)
	require.Equal(t, "password: "+token, first.value)
	other, err := mask(ctx, "b", "password: example-value")
	require.NoError(t, err)
	require.NotEqual(t, other, first.value)
	m, err := NewStore(conn).Mask(ctx, "a", func(m *Masker) { m.Text("unrelated") })
	require.NoError(t, err)
	require.Equal(t, token, m.RestoreText(token))
	q = db.New(conn)
	require.NoError(t, q.DeleteSession(ctx, "a"))
	rows, err := q.ListSessionMaskings(ctx, "a")
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = mask(ctx, "a", "192.0.2.1")
	require.Error(t, err)
}
