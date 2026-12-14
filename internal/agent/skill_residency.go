package agent

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

const residentSkillNotice = "This exact skill is already loaded in the current context. Reuse the earlier Read result."

// deduplicateSkillReads derives residency from the actual outgoing messages,
// not a history of reads. A fork, undo or compaction that drops the earlier
// result therefore restores the next copy automatically. Keep the transcript
// intact: each result can become the first surviving copy on a later request.
func deduplicateSkillReads(msgs []fantasy.Message, tracker *skills.Tracker) []fantasy.Message {
	if tracker == nil {
		return msgs
	}
	pending := make(map[string]string)
	resident := make(map[string]string)
	out := msgs
	duplicates := 0
	for i, m := range msgs {
		switch m.Role {
		case fantasy.MessageRoleAssistant:
			for _, part := range m.Content {
				call, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part)
				if !ok || call.ToolName != toolnames.Read || call.ProviderExecuted || call.ToolCallID == "" {
					continue
				}
				var args tools.ReadParams
				if json.Unmarshal([]byte(call.Input), &args) != nil || args.Offset != 0 || args.Limit != 0 || !tracker.IsActivationPath(args.FilePath) {
					continue
				}
				pending[call.ToolCallID] = args.FilePath
			}
		case fantasy.MessageRoleTool:
			if len(pending) == 0 {
				continue
			}
			copied := false
			for j, part := range m.Content {
				result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
				if !ok {
					continue
				}
				path, ok := pending[result.ToolCallID]
				if !ok {
					continue
				}
				delete(pending, result.ToolCallID)
				text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output)
				if !ok || !completeSkillRead(text.Text) {
					continue
				}
				// Compare the latest version, not a set: A -> B -> A must deliver A again.
				if resident[path] != text.Text {
					resident[path] = text.Text
					continue
				}
				if duplicates == 0 {
					out = slices.Clone(msgs)
				}
				if !copied {
					out[i].Content = slices.Clone(m.Content)
					copied = true
				}
				result.Output = fantasy.ToolResultOutputContentText{Text: residentSkillNotice}
				out[i].Content[j] = result
				duplicates++
			}
		}
	}
	if duplicates > 0 {
		slog.Debug("Deduplicated skill results in model context", "component", "skills", "duplicates", duplicates)
	}
	return out
}

// Read numbers every line. Unnumbered notices (including truncation) or
// additional diagnostics are not safe to replace with a residency notice.
func completeSkillRead(text string) bool {
	return strings.HasPrefix(text, "<file>\n     1|") && strings.HasSuffix(text, "\n</file>\n") && !strings.Contains(text, "\n\n(")
}
