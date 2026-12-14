package tools

import (
	"context"
	"maps"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// SkillResidency indexes the effective transcript of one request. Only a
// full result establishes residency, never a historical loaded bit.
type SkillResidency struct {
	tracker  *skills.Tracker
	pending  map[string]string
	snapshot skillSnapshot
}

// NewSkillResidency returns nil when tracking is disabled.
func NewSkillResidency(tracker *skills.Tracker) *SkillResidency {
	if tracker == nil {
		return nil
	}
	return &SkillResidency{tracker: tracker}
}

type residentSkillsKey struct{}

type skillSnapshot struct {
	entries   map[string]string
	published bool
}

// Clone on the first change after publication, not for each historical read.
func (s *skillSnapshot) put(path, text string) {
	if s.entries == nil {
		s.entries = make(map[string]string)
	} else if s.published {
		s.entries = maps.Clone(s.entries)
	}
	s.published = false
	s.entries[path] = text
}

// Bind always masks a parent agent's snapshot, including when disabled.
func (r *SkillResidency) Bind(ctx context.Context) context.Context {
	var snapshot skillSnapshot
	if r != nil {
		r.snapshot.published = true
		snapshot = r.snapshot
	}
	return context.WithValue(ctx, residentSkillsKey{}, snapshot)
}

// Observe processes only new messages. A one-shot request passes its whole
// history once. Replace duplicate results on a private copy of the parts.
func (r *SkillResidency) Observe(messages []fantasy.Message) {
	if r == nil {
		return
	}
	for i, m := range messages {
		switch m.Role {
		case fantasy.MessageRoleAssistant:
			for _, part := range m.Content {
				if call, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok {
					r.record(call)
				}
			}
		case fantasy.MessageRoleTool:
			if len(r.pending) == 0 {
				continue
			}
			copied := false
			for j, part := range m.Content {
				result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
				if !ok {
					continue
				}
				if replacement, duplicate := r.settle(result); duplicate {
					if !copied {
						messages[i].Content = slices.Clone(m.Content)
						copied = true
					}
					messages[i].Content[j] = replacement
				}
			}
		}
	}
}

func (r *SkillResidency) record(call fantasy.ToolCallPart) {
	if call.ToolName != toolnames.Read || call.ProviderExecuted || call.ToolCallID == "" || !strings.Contains(call.Input, skills.SkillFileName) {
		return
	}
	params, ok := decodeInput[ReadParams](call.Input)
	if !ok || !params.isActivation(r.tracker) {
		return
	}
	if r.pending == nil {
		r.pending = make(map[string]string)
	}
	r.pending[call.ToolCallID] = params.FilePath
}

func (r *SkillResidency) settle(result fantasy.ToolResultPart) (fantasy.ToolResultPart, bool) {
	path, ok := r.pending[result.ToolCallID]
	if !ok {
		return result, false
	}
	delete(r.pending, result.ToolCallID)
	text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output)
	if !ok || !completeSkillRead(text.Text) {
		return result, false
	}
	if r.snapshot.entries[path] != text.Text {
		r.snapshot.put(path, text.Text)
		return result, false
	}
	result.Output = fantasy.ToolResultOutputContentText{Text: residentSkillNotice(path)}
	return result, true
}
