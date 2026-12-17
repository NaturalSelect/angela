package skills

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrackerSessionIsolation(t *testing.T) {
	t.Parallel()
	const builtin = BuiltinPrefix + "jq/SKILL.md"
	const disk = "/skills/go-doc/SKILL.md"
	tracker := NewTracker([]*Skill{{Name: "jq", SkillFilePath: builtin}, {Name: "go-doc", SkillFilePath: disk}})
	require.False(t, tracker.MarkLoaded("", builtin, "jq"))
	require.True(t, tracker.MarkLoaded("first", builtin, "jq"))
	require.True(t, tracker.MarkLoaded("first", builtin, "jq"), "repeated reads are still valid activations")
	require.Empty(t, tracker.LoadedNames("second"))
	require.True(t, tracker.MarkLoaded("second", disk, "go-doc"))
	require.Equal(t, []string{"jq"}, tracker.LoadedNames("first"))
	tracker.ForgetSession("first")
	require.Empty(t, tracker.LoadedNames("first"))
	require.Equal(t, []string{"go-doc"}, tracker.LoadedNames("second"))
	require.True(t, tracker.IsActivationPath(builtin))
}

func TestTrackerRequiresAdvertisedPathAndName(t *testing.T) {
	t.Parallel()
	const disk = "/skills/jq/SKILL.md"
	tracker := NewTracker([]*Skill{
		{Name: "jq", SkillFilePath: disk},
		{Name: "manual", SkillFilePath: "/manual/SKILL.md", DisableModelInvocation: true},
	})
	for _, path := range []string{BuiltinPrefix + "jq/SKILL.md", "/skills/jq/reference.md", "/manual/SKILL.md", ""} {
		require.False(t, tracker.IsActivationPath(path))
		require.False(t, tracker.MarkLoaded("session", path, "jq"))
	}
	require.False(t, tracker.MarkLoaded("session", disk, "renamed"))
	require.Empty(t, tracker.LoadedNames("session"))
	require.True(t, tracker.MarkLoaded("session", disk, "jq"))
}

func TestTrackerReloadKeepsSessionHistory(t *testing.T) {
	t.Parallel()
	tracker := NewTracker([]*Skill{{Name: "go-doc", SkillFilePath: "/go-doc/SKILL.md"}})
	require.True(t, tracker.MarkLoaded("session", "/go-doc/SKILL.md", "go-doc"))
	tracker.SetActive([]*Skill{{Name: "added-later", SkillFilePath: "/added-later/SKILL.md"}})
	require.False(t, tracker.MarkLoaded("other", "/go-doc/SKILL.md", "go-doc"))
	require.True(t, tracker.MarkLoaded("session", "/added-later/SKILL.md", "added-later"))
	require.Equal(t, []string{"added-later", "go-doc"}, tracker.LoadedNames("session"))
}

func TestTrackerNilSafety(t *testing.T) {
	t.Parallel()
	var tracker *Tracker
	tracker.SetActive(nil)
	require.False(t, tracker.IsActivationPath("/go-doc/SKILL.md"))
	require.False(t, tracker.MarkLoaded("session", "/go-doc/SKILL.md", "go-doc"))
	require.Nil(t, tracker.LoadedNames("session"))
	tracker.ForgetSession("session")
}
