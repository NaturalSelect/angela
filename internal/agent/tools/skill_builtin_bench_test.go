package tools

import (
	"testing"

	"github.com/NaturalSelect/angela/internal/skills"
)

func BenchmarkSkillBuiltin(b *testing.B) {
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	for _, name := range []string{"jq", "angela-setup"} {
		params := ReadParams{FilePath: skills.BuiltinPrefix + name + "/SKILL.md"}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				readBuiltinFile(params, tracker, "session")
			}
		})
	}
}
