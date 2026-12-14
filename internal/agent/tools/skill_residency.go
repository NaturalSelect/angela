package tools

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/NaturalSelect/angela/internal/skills"
)

const ResidentSkillNotice = "This exact skill was already loaded. Reuse the earlier Read result; if you need to inspect specific lines, use a ranged Read."

type residentSkillsKey struct{}

// WithResidentSkills publishes an immutable snapshot for this tool batch.
func WithResidentSkills(ctx context.Context, snapshot map[string]string) context.Context {
	return context.WithValue(ctx, residentSkillsKey{}, snapshot)
}

func previousSkillRead(ctx context.Context, params ReadParams, tracker *skills.Tracker) string {
	if params.Offset != 0 || params.Limit != 0 || !strings.HasSuffix(params.FilePath, skills.SkillFileName) {
		return ""
	}
	snapshot, _ := ctx.Value(residentSkillsKey{}).(map[string]string)
	previous := snapshot[params.FilePath]
	if previous == "" || !tracker.IsActivationPath(params.FilePath) {
		return ""
	}
	return previous
}

// Read numbers every line. Unnumbered notices (including truncation) or
// additional diagnostics are not safe to replace with a residency notice.
func CompleteSkillRead(text string) bool {
	return strings.HasPrefix(text, "<file>\n     1|") && strings.HasSuffix(text, "\n</file>\n") && !strings.Contains(text, "\n\n(")
}

// Only immutable, embedded outputs are shared across turns. This is a
// version check, NOT a record of what a particular model has seen. After a
// binary upgrade, verify replayed content against this binary on first use.
var builtinOutputs sync.Map // Exact embedded path -> full rendered output.

func readBuiltinWithResidency(params ReadParams, tracker *skills.Tracker, previous string) Result {
	if previous != "" {
		if current, ok := builtinOutputs.Load(params.FilePath); ok && current == previous {
			return reuseSkill()
		}
	}
	result := readBuiltinFile(params, tracker)
	if params.Offset == 0 && params.Limit == 0 && tracker.IsActivationPath(params.FilePath) {
		response := result.Response()
		if !response.IsError && CompleteSkillRead(response.Content) {
			builtinOutputs.LoadOrStore(params.FilePath, response.Content)
			if response.Content == previous {
				return reuseSkill()
			}
		}
	}
	return result
}

func reuseSkill() Result {
	slog.Debug("Reused resident skill", "component", "skills")
	return Ok(ResidentSkillNotice)
}
