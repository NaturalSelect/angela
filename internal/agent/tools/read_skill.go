package tools

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/NaturalSelect/angela/internal/skills"
)

func (m *ReadResponseMetadata) recordSkill(params ReadParams, tracker *skills.Tracker, sessionID, diagnostics string) {
	if params.Offset != 0 || filepath.Base(params.FilePath) != skills.SkillFileName {
		return
	}
	// NOTE: Parse the bytes we returned, not a second read after an edit.
	skill, err := skills.ParseContent([]byte(m.Content))
	if err != nil {
		return
	}
	skill.Path = filepath.Dir(m.FilePath)
	if skill.Validate() != nil {
		return
	}
	m.ResourceType = ReadResourceSkill
	m.ResourceName = skill.Name
	m.ResourceDescription = skill.Description
	if skill.DisableModelInvocation || !tracker.MarkLoaded(sessionID, params.FilePath, skill.Name) {
		return
	}
	// NOTE: Diagnostics need to reach the model even when the file is unchanged.
	if diagnostics == "" {
		m.FullSkillRead = &params
	}
}

func SkillReadFromMetadata(metadata string) (path string, full *ReadParams) {
	if !strings.Contains(metadata, skills.SkillFileName) {
		return "", nil
	}
	// NOTE: Skip the potentially large content duplicated in Read metadata.
	var meta struct {
		FilePath      string          `json:"file_path"`
		FullSkillRead *ReadParams     `json:"full_skill_read"`
		Hook          json.RawMessage `json:"hook"`
	}
	if json.Unmarshal([]byte(metadata), &meta) != nil {
		return "", nil
	}
	// NOTE: Hooks can rewrite the call or append instructions to the result.
	if meta.FullSkillRead == nil || meta.Hook != nil {
		return meta.FilePath, nil
	}
	return meta.FullSkillRead.FilePath, meta.FullSkillRead
}
