package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/NaturalSelect/angela/internal/shim"
)

type workerLog struct {
	Level   slog.Level        `json:"level"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields"`
}

type workerLogHandler struct {
	peer    shim.Client
	level   slog.Level
	attrs   []slog.Attr
	grouped bool
}

func (h workerLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h workerLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if !h.grouped {
		h.attrs = slices.Concat(h.attrs, attrs)
	}
	return h
}

func (h workerLogHandler) WithGroup(name string) slog.Handler {
	h.grouped = h.grouped || name != ""
	return h
}

func (h workerLogHandler) Handle(ctx context.Context, r slog.Record) error {
	// NOTE: The standard logger and dependencies can log arbitrary server output.
	source := r.Source()
	if source == nil || !strings.HasPrefix(source.Function, "github.com/NaturalSelect/angela/internal/") {
		return nil
	}
	entry := workerLog{Level: r.Level, Message: r.Message, Fields: make(map[string]string)}
	for _, attr := range h.attrs {
		entry.add(attr)
	}
	if !h.grouped {
		r.Attrs(entry.add)
	}
	return h.peer.Request(ctx, "app.log", entry, nil)
}

// NOTE: Logs are model-readable. Never relay raw errors, commands or payloads.
func (entry workerLog) add(attr slog.Attr) bool {
	switch attr.Key {
	case "name", "server", "tool", "event", "hooks", "decision", "duration":
		switch attr.Value.Kind() {
		case slog.KindString, slog.KindInt64, slog.KindUint64, slog.KindDuration, slog.KindBool:
			entry.Fields[attr.Key] = attr.Value.String()
		}
	case "error":
		err, _ := attr.Value.Any().(error)
		for _, cause := range []error{os.ErrNotExist, os.ErrPermission, exec.ErrNotFound, context.DeadlineExceeded, context.Canceled} {
			if errors.Is(err, cause) {
				entry.Fields[attr.Key] = cause.Error()
				break
			}
		}
	}
	return true
}

func logWorkerEvent(ctx context.Context, entry workerLog) (struct{}, error) {
	slog.Log(ctx, entry.Level, entry.Message, "worker", entry.Fields)
	return struct{}{}, nil
}
