package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/skills"
)

func bindSkill(t *testing.T, ctx context.Context, tracker *skills.Tracker, path, body string) context.Context {
	t.Helper()
	input, err := json.Marshal(ReadParams{FilePath: path})
	require.NoError(t, err)
	index := NewSkillResidency(tracker)
	index.Observe(skillReadPair("prior", string(input), body))
	return index.Bind(ctx)
}

func TestSkillPreflightDiskEditsAndBypass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "example", "SKILL.md")
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
	write := func(version string) {
		require.NoError(t, os.WriteFile(path, []byte("---\nname: example\ndescription: sample\n---\n"+version), 0o600))
		fixed := time.Unix(10000, 0)
		require.NoError(t, os.Chtimes(path, fixed, fixed))
	}
	write("v1")
	active := skills.Discover([]string{dir})
	require.Len(t, active, 1)
	tracker := skills.NewTracker(active)
	read := NewReadTool(nil, newFileTracker(t, time.Time{}), tracker, dir, config.ToolRead{}, dir)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	params := ReadParams{FilePath: path}
	original := runViewTool(t, read, ctx, params)
	require.Contains(t, original.Content, "v1")
	resident := bindSkill(t, ctx, tracker, path, original.Content)
	// A resumed session has prior tool output but a fresh in-memory tracker.
	tracker = skills.NewTracker(active)
	read = NewReadTool(nil, newFileTracker(t, time.Time{}), tracker, dir, config.ToolRead{}, dir)
	require.Empty(t, tracker.LoadedNames())
	reused := runViewTool(t, read, resident, params)
	require.Equal(t, residentSkillNotice(path), reused.Content)
	require.Equal(t, []string{"example"}, tracker.LoadedNames())
	var meta ReadResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(reused.Metadata), &meta))
	require.Equal(t, ReadResponseMetadata{FilePath: path, ResourceType: ReadResourceSkill, ResourceName: "example", ResourceDescription: "sample"}, meta)
	require.Equal(t, original.Content, runViewTool(t, read, ctx, params).Content)
	require.Equal(t, original.Content, runViewTool(t, read, resident, ReadParams{FilePath: path, Limit: 100}).Content)
	write("v2")
	require.Contains(t, runViewTool(t, read, resident, params).Content, "v2")
	require.NoError(t, os.Remove(path))
	require.True(t, runViewTool(t, read, resident, params).IsError)
}

func TestSkillPreflightBuiltinChecksVersionAndScope(t *testing.T) {
	t.Parallel()
	path := skills.BuiltinPrefix + "jq/SKILL.md"
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	read := NewReadTool(nil, nil, tracker, t.TempDir(), config.ToolRead{})
	params := ReadParams{FilePath: path}
	old := bindSkill(t, t.Context(), tracker, path, "<file>\n     1|old version\n</file>\n")
	original := runViewTool(t, read, old, params)
	require.True(t, completeSkillRead(original.Content))
	ctx := bindSkill(t, t.Context(), tracker, path, original.Content)
	tracker = skills.NewTracker(skills.DiscoverBuiltin())
	read = NewReadTool(nil, nil, tracker, t.TempDir(), config.ToolRead{})
	reused := runViewTool(t, read, ctx, params)
	require.Equal(t, []string{"jq"}, tracker.LoadedNames())
	var meta ReadResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(reused.Metadata), &meta))
	require.Equal(t, ReadResourceSkill, meta.ResourceType)
	require.Equal(t, path, meta.FilePath)
	require.Equal(t, "jq", meta.ResourceName)
	require.NotEmpty(t, meta.ResourceDescription)
	require.Empty(t, meta.Content)
	notice := reused.Content
	require.Contains(t, notice, path)
	require.Contains(t, notice, "limit 1000000")
	require.Equal(t, original.Content, runViewTool(t, read, ctx, ReadParams{FilePath: path, Limit: 1000000}).Content)
	require.Equal(t, original.Content, runViewTool(t, read, t.Context(), params).Content)
	child := NewSkillResidency(nil).Bind(ctx)
	require.Equal(t, original.Content, runViewTool(t, read, child, params).Content)
	tracker.SetActive(nil)
	require.Equal(t, original.Content, runViewTool(t, read, ctx, params).Content)
}
