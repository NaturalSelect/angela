package tools

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/NaturalSelect/angela/internal/skills"
)

func residentSkillNotice(path string) string {
	return fmt.Sprintf("Skill %q was loaded earlier. Reuse the previous Read result if visible. Otherwise Read it again with limit %d to reload it.", path, skillReadLimit)
}

func (params ReadParams) isActivation(tracker *skills.Tracker) bool {
	return params.Offset == 0 && params.Limit == 0 && strings.HasSuffix(params.FilePath, skills.SkillFileName) && tracker.IsActivationPath(params.FilePath)
}

type residentRead struct{ path, previous string }

func residentSkillRead(ctx context.Context, params ReadParams, tracker *skills.Tracker) residentRead {
	if !params.isActivation(tracker) {
		return residentRead{}
	}
	snapshot, _ := ctx.Value(residentSkillsKey{}).(skillSnapshot)
	return residentRead{path: params.FilePath, previous: snapshot.entries[params.FilePath]}
}

// Recheck the active path under the tracker lock in case of a reload.
func (r residentRead) reuse(output string, tracker *skills.Tracker) (Result, bool) {
	if r.previous == "" || r.previous != output || !completeSkillRead(output) {
		return Result{}, false
	}
	name, description, ok := tracker.MarkReused(r.path)
	if !ok {
		return Result{}, false
	}
	slog.Debug("Reused resident skill", "component", "skills")
	return Ok(residentSkillNotice(r.path)).WithMetadata(ReadResponseMetadata{
		FilePath: r.path, ResourceType: ReadResourceSkill, ResourceName: name, ResourceDescription: description,
	}), true
}
