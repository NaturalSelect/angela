package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/skills"
)

func TestReadSkillUsesCurrentDiskContents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "example", skills.SkillFileName)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
	write := func(content string) {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		fixed := time.Unix(10000, 0)
		require.NoError(t, os.Chtimes(path, fixed, fixed))
	}
	const header = "---\nname: example\ndescription: "
	write(header + "original\n---\nv1")
	tracker := skills.NewTracker(skills.Discover([]string{dir}))
	read := NewReadTool(nil, newFileTracker(t, time.Time{}), tracker, dir, config.ToolRead{}, dir)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	params := ReadParams{FilePath: path}
	content := header + "modified\n---\nv2"
	write(content)
	for range 2 {
		result := runViewTool(t, read, ctx, params)
		require.Contains(t, result.Content, "v2")
		var meta ReadResponseMetadata
		require.NoError(t, json.Unmarshal([]byte(result.Metadata), &meta))
		require.Equal(t, ReadResponseMetadata{
			FilePath: path, Content: content, ResourceType: ReadResourceSkill,
			ResourceName: "example", ResourceDescription: "modified", FullSkillRead: &params,
		}, meta)
	}
	require.Equal(t, []string{"example"}, tracker.LoadedNames("session"))
	params.Limit = SkillReadLimit
	result := runViewTool(t, read, ctx, params)
	_, full := SkillReadFromMetadata(result.Metadata)
	require.Equal(t, &params, full)

	other := context.WithValue(t.Context(), SessionIDContextKey, "other")
	for _, invalid := range []string{"not a skill", "---\nname: wrong\ndescription: changed\n---\nv3"} {
		write(invalid)
		for range 2 {
			result := runViewTool(t, read, other, ReadParams{FilePath: path})
			var meta ReadResponseMetadata
			require.NoError(t, json.Unmarshal([]byte(result.Metadata), &meta))
			require.Equal(t, ReadResponseMetadata{FilePath: path, Content: invalid}, meta)
		}
	}
	require.Empty(t, tracker.LoadedNames("other"))
}

func TestReadSkillRequiresCompleteActivation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "example", skills.SkillFileName)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
	const header = "---\nname: example\ndescription: example\n"
	const body = header + "---\ninstructions"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	tracker := skills.NewTracker(skills.Discover([]string{dir}))
	read := NewReadTool(nil, newFileTracker(t, time.Time{}), tracker, dir, config.ToolRead{}, dir)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	check := func(params ReadParams) {
		t.Helper()
		result := runViewTool(t, read, ctx, params)
		require.False(t, result.IsError, result.Content)
		_, full := SkillReadFromMetadata(result.Metadata)
		require.Nil(t, full)
		require.Empty(t, tracker.LoadedNames("session"))
	}
	check(ReadParams{FilePath: path, Limit: 4})
	check(ReadParams{FilePath: path, Offset: 1})
	check(ReadParams{FilePath: filepath.Join("example", skills.SkillFileName)})
	ref := filepath.Join(filepath.Dir(path), "reference.md")
	require.NoError(t, os.WriteFile(ref, []byte(body), 0o600))
	check(ReadParams{FilePath: ref})
	require.NoError(t, os.WriteFile(path, []byte(body+strings.Repeat("x", MaxLineLength)), 0o600))
	check(ReadParams{FilePath: path})
	require.NoError(t, os.WriteFile(path, []byte(header+"disable-model-invocation: true\n---\nmanual"), 0o600))
	check(ReadParams{FilePath: path})
}

func TestReadSkillWithDiagnosticsStillRecordsActivation(t *testing.T) {
	t.Parallel()
	const path = "/example/SKILL.md"
	tracker := skills.NewTracker([]*skills.Skill{{Name: "example", SkillFilePath: path}})
	meta := ReadResponseMetadata{FilePath: path, Content: "---\nname: example\ndescription: current\n---\ninstructions"}
	meta.recordSkill(ReadParams{FilePath: path}, tracker, "session", "project diagnostics")
	require.Equal(t, []string{"example"}, tracker.LoadedNames("session"))
	require.Equal(t, "current", meta.ResourceDescription)
	require.Nil(t, meta.FullSkillRead)
}

func TestReadSkillBuiltinAlwaysReturnsFullResult(t *testing.T) {
	t.Parallel()
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	params := ReadParams{FilePath: skills.BuiltinPrefix + "jq/SKILL.md"}
	read := NewReadTool(nil, nil, tracker, t.TempDir(), config.ToolRead{})
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	original := runViewTool(t, read, ctx, params)
	require.Contains(t, original.Content, "name: jq")
	require.Equal(t, original, runViewTool(t, read, ctx, params))
	_, full := SkillReadFromMetadata(original.Metadata)
	require.Equal(t, &params, full)
	require.Equal(t, []string{"jq"}, tracker.LoadedNames("session"))
	other := context.WithValue(t.Context(), SessionIDContextKey, "other")
	short := runViewTool(t, read, other, ReadParams{FilePath: params.FilePath, Limit: 5})
	_, full = SkillReadFromMetadata(short.Metadata)
	require.Nil(t, full)
	tracker.SetActive([]*skills.Skill{{Name: "jq", SkillFilePath: "/override/jq/SKILL.md"}})
	shadowed := runViewTool(t, read, other, params)
	require.Equal(t, original.Content, shadowed.Content)
	_, full = SkillReadFromMetadata(shadowed.Metadata)
	require.Nil(t, full)
	require.Empty(t, tracker.LoadedNames("other"))
}
