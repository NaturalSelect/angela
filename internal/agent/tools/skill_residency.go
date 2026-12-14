package tools

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/NaturalSelect/angela/internal/skills"
)

// ResidentSkillNotice gives the model a recovery path if the earlier
// result is no longer visible despite being in the local transcript.
func ResidentSkillNotice(path string) string {
	return fmt.Sprintf("Skill %q was loaded earlier. Reuse the previous Read result if visible. Otherwise Read it again with an explicit positive limit to reload it.", path)
}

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
			if reused, ok := reuseSkill(params.FilePath, tracker); ok {
				return reused
			}
		}
	}
	result := readBuiltinFile(params, tracker)
	if params.Offset == 0 && params.Limit == 0 && tracker.IsActivationPath(params.FilePath) {
		response := result.Response()
		if !response.IsError && CompleteSkillRead(response.Content) {
			builtinOutputs.LoadOrStore(params.FilePath, response.Content)
			if response.Content == previous {
				if reused, ok := reuseSkill(params.FilePath, tracker); ok {
					return reused
				}
			}
		}
	}
	return result
}

func reuseSkill(path string, tracker *skills.Tracker) (Result, bool) {
	name, description, ok := tracker.MarkReused(path)
	if !ok {
		return Result{}, false
	}
	slog.Debug("Reused resident skill", "component", "skills")
	return Ok(ResidentSkillNotice(path)).WithMetadata(ReadResponseMetadata{
		FilePath: path, ResourceType: ReadResourceSkill,
		ResourceName: name, ResourceDescription: description,
	}), true
}
