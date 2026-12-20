package workspace

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shell"
)

func TestPersistShellOutput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	conn, err := db.Connect(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dir)) })
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)
	ws := NewAppWorkspace(&app.App{Messages: messages}, nil)
	sess, err := sessions.Create(ctx, "shell test")
	require.NoError(t, err)

	const command = "exit 17"
	result := shell.CaptureResult{Output: "output", ExitCode: 17}
	var messageID string
	ctx = WithShellMessageID(ctx, func(id string) { messageID = id })
	require.NoError(t, ws.persistShellOutput(ctx, sess.ID, command, result))
	stored, err := messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.NotEmpty(t, messageID)
	require.Equal(t, stored[0].ID, messageID)
	require.Equal(t, message.User, stored[0].Role)
	require.Equal(t, []message.ShellCommand{{Command: command, Output: result.Output, ExitCode: 17}}, stored[0].ShellCommands())

	require.NoError(t, sessions.Delete(ctx, sess.ID))
	_, err = messages.Create(ctx, sess.ID, message.CreateMessageParams{Role: message.User})
	require.ErrorIs(t, err, session.ErrSessionNotFound)
	require.ErrorIs(t, ws.persistShellOutput(ctx, sess.ID, command, result), session.ErrSessionNotFound)
	require.Equal(t, stored[0].ID, messageID)
	stored, err = messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Empty(t, stored)
}
