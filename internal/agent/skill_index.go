package agent

import (
	"fmt"
	"slices"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/skills"
)

type skillIndex struct {
	tracker *skills.Tracker
	visible map[string]string
}

func (a *sessionAgent) skillIndex(r resolvedAgent, opts fantasy.ProviderOptions) *skillIndex {
	// NOTE: A server may remove results without updating local history.
	if a.skillTracker == nil || r.editsContextOnServer(opts) {
		return nil
	}
	return &skillIndex{tracker: a.skillTracker, visible: make(map[string]string)}
}

func (s *skillIndex) prepare(messages []fantasy.Message) {
	if s == nil {
		return
	}
	for i, m := range messages {
		if m.Role != fantasy.MessageRoleTool {
			continue
		}
		copied := false
		for j, part := range m.Content {
			result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok || result.ProviderExecuted || !s.rewrite(&result) {
				continue
			}
			if !copied {
				messages[i].Content = slices.Clone(m.Content)
				copied = true
			}
			messages[i].Content[j] = result
		}
	}
}

func (s *skillIndex) rewrite(result *fantasy.ToolResultPart) bool {
	path, read := tools.SkillReadFromMetadata(result.ClientMetadata)
	if path == "" {
		return false
	}
	if read == nil || !s.tracker.IsActivationPath(path) {
		// NOTE: An incomplete or augmented read may show a new version.
		delete(s.visible, path)
		return false
	}
	text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output)
	if !ok {
		return false
	}
	// NOTE: Live results must compare equal to their escaped replay.
	body := reminder.Escape(text.Text)
	previous, found := s.visible[path]
	s.visible[path] = body
	if found && previous == body && read.Limit == 0 {
		body = fmt.Sprintf("Skill %q was loaded earlier. Reuse its last complete Read result if visible. Otherwise Read it again with limit %d to reload it.", reminder.Escape(path), tools.SkillReadLimit)
	}
	if text.Text == body {
		return false
	}
	text.Text = body
	result.Output = text
	result.ClientMetadata = ""
	return true
}
