package app

import (
	"sync"

	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
)

// mcpListKey names one kind of list on one MCP server.
type mcpListKey struct {
	server string
	kind   mcp.EventType
}

// mcpListRefreshes runs the refreshes of one MCP list one at a time. The zero
// value is ready to use.
//
// NOTE: The registry only checks that the server is still current, not which
// read is newer, so two refreshes in flight could commit the older list last.
type mcpListRefreshes struct {
	mu sync.Mutex
	// running holds every list being refreshed. Its value is true when
	// another refresh was requested meanwhile.
	running map[mcpListKey]bool
}

// request reports whether the caller must run the refresh for key. If one is
// already running, it is asked to run once more instead.
func (r *mcpListRefreshes) request(key mcpListKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, running := r.running[key]; running {
		r.running[key] = true
		return false
	}
	if r.running == nil {
		r.running = make(map[mcpListKey]bool)
	}
	r.running[key] = false
	return true
}

// finished reports whether the refresh for key must run again, because
// another was requested while it ran. Otherwise the list is free.
func (r *mcpListRefreshes) finished(key mcpListKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[key] {
		r.running[key] = false
		return true
	}
	delete(r.running, key)
	return false
}
