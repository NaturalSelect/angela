package skills

import (
	"fmt"
	"testing"
)

func BenchmarkSkillRouter(b *testing.B) {
	for _, n := range []int{15, 100, 500} {
		catalog := make([]*Skill, n)
		for i := range catalog {
			catalog[i] = &Skill{Name: fmt.Sprintf("helper-%d", i), Description: "Use this skill when the user needs to manage a project configuration file."}
		}
		mgr := NewManager(catalog, catalog, nil)
		_ = mgr.Router()
		for _, mode := range []string{"rebuild", "reuse"} {
			b.Run(fmt.Sprintf("%d/%s", n, mode), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var r *Router
					if mode == "rebuild" {
						r = NewRouter(catalog)
					} else {
						r = mgr.Router()
					}
					_, _ = r.Select(b.Context(), "review helper-2", nil)
				}
			})
		}
	}
}
