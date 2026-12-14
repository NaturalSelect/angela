package skills

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalRouting(t *testing.T) {
	t.Parallel()
	active := []*Skill{
		{Name: "jq", Description: "Filter and reshape JSON data"},
		{Name: "angela-mcp", Description: "Configure an MCP server"},
		{Name: "review", Description: "代码审查"},
		{Name: "manual", DisableModelInvocation: true},
	}
	r := NewRouter(active)
	for _, tt := range []struct {
		query string
		want  []string
	}{
		{"", nil},
		{"hello", nil},
		{"fix a typo in README.md", nil},
		{"bump the version in a JSON file", nil},
		{"jquery", nil},
		{"manual", nil},
		{"filter JSON", []string{"jq"}},
		{"use JQ", []string{"jq"}},
		{"配置MCP服务器", []string{"angela-mcp"}},
		{"请帮我做代码审查", []string{"review"}},
		{"/angela-mcp and filter JSON", []string{"angela-mcp", "jq"}},
	} {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			got, err := r.Select(t.Context(), tt.query, nil)
			require.NoError(t, err)
			var names []string
			for _, s := range got {
				names = append(names, s.Name)
			}
			require.Equal(t, tt.want, names)
		})
	}
}

func TestRoutingEnhancement(t *testing.T) {
	t.Parallel()
	a, b := &Skill{Name: "jq"}, &Skill{Name: "translate"}
	r := NewRouter([]*Skill{a, b, {Name: "hidden", DisableModelInvocation: true}})
	for _, tt := range []struct {
		name   string
		answer []string
		err    error
		want   []*Skill
	}{
		{"remote abstention", nil, nil, nil},
		{"semantic recovery", []string{"translate", "hidden", "translate", "unknown"}, nil, []*Skill{b}},
		{"failure", nil, errors.New("offline"), []*Skill{a}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := r.Select(t.Context(), "jq", func(_ context.Context, _ string, catalog []*Skill) ([]string, error) {
				require.Equal(t, []*Skill{a, b}, catalog)
				return tt.answer, tt.err
			})
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, tt.want, got)
		})
	}
}
