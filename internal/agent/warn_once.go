package agent

import (
	"fmt"
	"log/slog"
	"sync"
)

// onceWarner logs each distinct warning once.
// NOTE: Provider and model builds run every turn, so a setting that is ignored for a provider would repeat its warning for the whole session.
type onceWarner struct {
	seen sync.Map
	log  func(msg string, args ...any)
}

var warnings = &onceWarner{log: slog.Warn}

func (w *onceWarner) warn(msg string, args ...any) {
	key := fmt.Sprint(append([]any{msg}, args...)...)
	if _, seen := w.seen.LoadOrStore(key, struct{}{}); seen {
		return
	}
	w.log(msg, args...)
}
