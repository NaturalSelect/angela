package tools

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/skills"
)

func TestSkillPreflightColdBuiltinReader(t *testing.T) {
	t.Parallel()
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	path := skills.BuiltinPrefix + "angela-setup/SKILL.md"
	params := ReadParams{FilePath: path}
	full := readBuiltinFile(params, nil).Response().Content
	require.True(t, completeSkillRead(full))
	ctx := bindSkill(t, t.Context(), tracker, path, full)
	resident := residentSkillRead(ctx, params, tracker)
	var reader builtinReader
	_, found := reader.rendered.Load(path)
	require.False(t, found)
	require.Equal(t, residentSkillNotice(path), reader.read(params, tracker, resident).Response().Content)
	output, found := reader.rendered.Load(path)
	require.True(t, found)
	require.Equal(t, full, output)
	require.Equal(t, residentSkillNotice(path), reader.read(params, tracker, resident).Response().Content)
	require.Equal(t, full, reader.read(params, tracker, residentSkillRead(t.Context(), params, tracker)).Response().Content)
}

func BenchmarkSkillBuiltin(b *testing.B) {
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	for _, name := range []string{"jq", "angela-setup"} {
		params := ReadParams{FilePath: skills.BuiltinPrefix + name + "/SKILL.md"}
		var reader builtinReader
		prev := reader.read(params, tracker, residentRead{path: params.FilePath}).Response().Content
		resident := residentRead{path: params.FilePath, previous: prev}
		b.Run(name+"/warm", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				reader.read(params, tracker, resident)
			}
		})
		b.Run(name+"/render", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				readBuiltinFile(params, tracker)
			}
		})
	}
}
