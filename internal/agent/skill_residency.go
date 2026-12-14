package agent

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// A Run owns one index. The first step seeds it from the effective history
// (after compaction, undo or fork); subsequent steps only contribute their
// newly delivered results. Neither a tool attempt nor a historical loaded
// flag establishes that the model has actually seen the instructions.
type skillResidency struct {
	tracker  *skills.Tracker
	pending  map[string]string
	resident map[string]string
}

// observe processes only the new suffix in PrepareStep's private messages.
// Results from a parallel batch can arrive together before the next preflight;
// collapse duplicates there and on replay without changing stored messages.
func (r *skillResidency) observe(messages []fantasy.Message) {
	if r.tracker == nil {
		return
	}
	updated := false
	for i, m := range messages {
		switch m.Role {
		case fantasy.MessageRoleAssistant:
			for _, part := range m.Content {
				call, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part)
				if !ok || call.ToolName != toolnames.Read || call.ProviderExecuted || call.ToolCallID == "" || !strings.Contains(call.Input, skills.SkillFileName) {
					continue
				}
				var args tools.ReadParams
				if json.Unmarshal([]byte(call.Input), &args) != nil || args.Offset != 0 || args.Limit != 0 || !r.tracker.IsActivationPath(args.FilePath) {
					continue
				}
				if r.pending == nil {
					r.pending = make(map[string]string)
				}
				r.pending[call.ToolCallID] = args.FilePath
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
				path, ok := r.pending[result.ToolCallID]
				if !ok {
					continue
				}
				delete(r.pending, result.ToolCallID)
				text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output)
				if !ok || !tools.CompleteSkillRead(text.Text) {
					continue
				}
				if r.resident[path] != text.Text {
					// Snapshots already handed to a tool batch remain immutable.
					if r.resident == nil {
						r.resident = make(map[string]string)
					} else if !updated {
						r.resident = maps.Clone(r.resident)
					}
					updated = true
					r.resident[path] = text.Text
					continue
				}
				if !copied {
					messages[i].Content = slices.Clone(m.Content)
					copied = true
				}
				result.Output = fantasy.ToolResultOutputContentText{Text: tools.ResidentSkillNotice(path)}
				messages[i].Content[j] = result
			}
		}
	}
}
