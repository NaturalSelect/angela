package reminder

// SkillMatches distinguishes a completed empty match from a skipped match.
// The caller supplies XML with the individual metadata fields already escaped.
func SkillMatches(catalog string) string {
	if catalog == "" {
		return "No skills match the following user request. Proceed without activating a skill."
	}
	return "Relevant skills for the following user request only:\n" + catalog
}
