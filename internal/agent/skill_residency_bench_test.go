package agent

import (
	"fmt"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/skills"
)

// Model 32 steps of ordinary reads after a skill read. Only the index work
// is timed, not the construction of the synthetic conversation.
func BenchmarkSkillResidency(b *testing.B) {
	for _, size := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			tracker := skills.NewTracker([]*skills.Skill{{Name: "demo", SkillFilePath: "/demo/SKILL.md"}})
			var msgs []fantasy.Message
			for i := 0; i < size/2+32; i++ {
				input := `{"file_path":"/project/main.go"}`
				if i == 0 {
					input = `{"file_path":"/demo/SKILL.md"}`
				}
				msgs = append(msgs, skillReadPair(fmt.Sprint(i), input, "<file>\n     1|body\n</file>\n")...)
			}
			b.ReportAllocs()
			for b.Loop() {
				index := skillResidency{tracker: tracker}
				start := 0
				for step := range 32 {
					end := size + 2*step
					index.observe(msgs[start:end])
					start = end
				}
			}
		})
	}
}
