package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/shim"
)

type workerLogCapture struct {
	shim.Client
	entries []workerLog
}

func (c *workerLogCapture) Request(_ context.Context, _ string, in, _ any) error {
	c.entries = append(c.entries, in.(workerLog))
	return nil
}

func TestWorkerLogFiltersPrivateData(t *testing.T) {
	t.Parallel()
	capture := &workerLogCapture{}
	handler := workerLogHandler{peer: capture, level: slog.LevelDebug}
	logger := slog.New(handler).With("name", "fixture", "command", "private command")
	logger.Debug("Launch failed", "error", &os.PathError{Path: "private path", Err: os.ErrPermission}, "env", "private environment")
	logger.Warn("MCP log", "data", "private server output", "error", errors.New("private URL"))
	logger.WithGroup("details").With("name", "private name").Info("Received event", "server", "private server")
	require.NoError(t, handler.Handle(t.Context(), slog.NewRecord(time.Now(), slog.LevelInfo, "unattributed server output", 0)))
	require.Equal(t, []workerLog{
		{Level: slog.LevelDebug, Message: "Launch failed", Fields: map[string]string{"name": "fixture", "error": os.ErrPermission.Error()}},
		{Level: slog.LevelWarn, Message: "MCP log", Fields: map[string]string{"name": "fixture"}},
		{Level: slog.LevelInfo, Message: "Received event", Fields: map[string]string{"name": "fixture"}},
	}, capture.entries)
}
