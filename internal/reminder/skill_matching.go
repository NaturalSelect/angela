package reminder

import "strings"

// SkillMatches distinguishes a completed empty match from a skipped match.
func SkillMatches(names []string) string {
	if len(names) == 0 {
		return "No skills match the following user request. Proceed without activating a skill."
	}
	return "Relevant skills for the following user request: " + strings.Join(escapeAll(names), ", ") + "."
}
