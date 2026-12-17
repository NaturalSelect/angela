package agent

import (
	"fmt"
	"testing"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/skills"
)

func BenchmarkSkillResidency(b *testing.B) {
	const path = "/demo/SKILL.md"
	a := &sessionAgent{skillTracker: skills.NewTracker([]*skills.Skill{{Name: "demo", SkillFilePath: path}})}
	for _, size := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			msgs := make([]fantasy.Message, size+64)
			for i := 0; i < len(msgs); i += 2 {
				msgs[i].Role = fantasy.MessageRoleAssistant
				msgs[i+1] = fantasy.Message{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
					fantasy.ToolResultPart{ClientMetadata: `{"file_path":"/project/main.go","content":"body"}`},
				}}
			}
			msgs[1].Content[0] = skillReadPart(b, "first", path, "body", 0)
			b.ReportAllocs()
			for b.Loop() {
				index := a.skillIndex(resolvedAgent{}, nil)
				index.prepare(msgs[:size])
				for i := size; i < len(msgs); i += 2 {
					index.prepare(msgs[i : i+2])
				}
			}
		})
	}
}
