package skills

import (
	"maps"
	"slices"
	"sync"
)

type Tracker struct {
	mu          sync.RWMutex
	activePaths map[string]string
	loaded      map[string]map[string]struct{}
}

func NewTracker(activeSkills []*Skill) *Tracker {
	t := &Tracker{loaded: make(map[string]map[string]struct{})}
	t.SetActive(activeSkills)
	return t
}

func (t *Tracker) SetActive(activeSkills []*Skill) {
	if t == nil {
		return
	}
	paths := make(map[string]string, len(activeSkills))
	for _, s := range activeSkills {
		if s.SkillFilePath != "" && !s.DisableModelInvocation {
			paths[s.SkillFilePath] = s.Name
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// NOTE: Compaction reminders still need reads from before a reload.
	t.activePaths = paths
}

func (t *Tracker) IsActivationPath(path string) bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, ok := t.activePaths[path]
	return ok
}

func (t *Tracker) MarkLoaded(sessionID, path, name string) bool {
	if t == nil || sessionID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if active, ok := t.activePaths[path]; !ok || active != name {
		return false
	}
	if t.loaded[sessionID] == nil {
		t.loaded[sessionID] = make(map[string]struct{})
	}
	t.loaded[sessionID][name] = struct{}{}
	return true
}

func (t *Tracker) LoadedNames(sessionID string) []string {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return slices.Sorted(maps.Keys(t.loaded[sessionID]))
}

func (t *Tracker) ForgetSession(sessionID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.loaded, sessionID)
}
