package skills

import (
	"sort"
	"sync"
)

// Tracker tracks which skills have been loaded (read) during a session.
// It is safe for concurrent use.
//
// Note: Tracking is name-based and limited to active skills only. If a builtin
// skill is overridden by a user skill, only the user skill (which is active)
// can be marked as loaded. This prevents misattribution when reading builtin
// files that have been overridden.
type Tracker struct {
	mu          sync.RWMutex
	loaded      map[string]bool
	activeNames map[string]bool // Set of active skill names (post-dedup, post-filter)
	activePaths map[string]activationInfo
}

type activationInfo struct {
	name, description string
}

// NewTracker creates a new skill tracker with the given active skill names.
// Only skills in activeSkills can be marked as loaded.
func NewTracker(activeSkills []*Skill) *Tracker {
	t := &Tracker{loaded: make(map[string]bool)}
	t.SetActive(activeSkills)
	return t
}

// SetActive replaces the set of active skill names after a reload. Skills
// already marked as loaded stay marked, even if they are no longer active,
// so the compaction reminder keeps what the model has already read.
func (t *Tracker) SetActive(activeSkills []*Skill) {
	if t == nil {
		return
	}
	activeNames := make(map[string]bool, len(activeSkills))
	paths := make(map[string]activationInfo, len(activeSkills))
	for _, s := range activeSkills {
		activeNames[s.Name] = true
		if s.SkillFilePath != "" && !s.DisableModelInvocation {
			paths[s.SkillFilePath] = activationInfo{name: s.Name, description: s.Description}
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.activeNames = activeNames
	t.activePaths = paths
}

// IsActivationPath matches only the exact location advertised to the model.
// Reference files, manual-only skills and shadowed copies are ordinary reads.
func (t *Tracker) IsActivationPath(path string) bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, ok := t.activePaths[path]
	return ok
}

// MarkReused records a read restored from history and returns the skill card
// fields from the same catalog snapshot. A reload may have retired the path
// since preflight; in that case the caller must deliver the normal result.
func (t *Tracker) MarkReused(path string) (name, description string, ok bool) {
	if t == nil {
		return "", "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	info, ok := t.activePaths[path]
	if !ok {
		return "", "", false
	}
	t.loaded[info.name] = true
	return info.name, info.description, true
}

// MarkLoaded marks a skill as having been loaded.
// Only marks as loaded if the skill is in the active set (not overridden/disabled).
func (t *Tracker) MarkLoaded(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Only track if this skill is actually active (not overridden by user skill).
	if t.activeNames[name] {
		t.loaded[name] = true
	}
}

// IsLoaded returns true if the skill has been loaded.
func (t *Tracker) IsLoaded(name string) bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.loaded[name]
}

// LoadedNames returns the names of all skills that have been loaded, sorted
// alphabetically. Safe to call on a nil Tracker (returns nil).
func (t *Tracker) LoadedNames() []string {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.loaded) == 0 {
		return nil
	}
	names := make([]string, 0, len(t.loaded))
	for name := range t.loaded {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// LoadedCount returns the number of unique skills that have been loaded.
// Safe to call on a nil Tracker (returns 0).
func (t *Tracker) LoadedCount() int {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.loaded)
}
