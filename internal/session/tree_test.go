package session

import (
	"testing"

	"github.com/NaturalSelect/angela/internal/db"
	"github.com/stretchr/testify/require"
)

func newTreeTestService(t *testing.T) Service {
	t.Helper()

	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	return NewService(db.New(conn), conn)
}

func TestGetTreeFromADescendantReturnsTheWholeTreeFromItsRoot(t *testing.T) {
	sessions := newTreeTestService(t)

	root, err := sessions.Create(t.Context(), "root")
	require.NoError(t, err)
	other, err := sessions.Create(t.Context(), "other")
	require.NoError(t, err)
	first, err := sessions.CreateTaskSession(t.Context(), "call-1", root.ID, "first")
	require.NoError(t, err)
	grandchild, err := sessions.CreateTaskSession(t.Context(), "call-2", first.ID, "grandchild")
	require.NoError(t, err)
	second, err := sessions.CreateTaskSession(t.Context(), "call-3", root.ID, "second")
	require.NoError(t, err)
	_, err = sessions.CreateTaskSession(t.Context(), "call-4", other.ID, "unrelated")
	require.NoError(t, err)

	tree, err := sessions.GetTree(t.Context(), grandchild.ID)
	require.NoError(t, err)

	require.Equal(t, root.ID, tree.Root().ID)
	var ids []string
	var depths []int
	for _, node := range tree.Nodes {
		ids = append(ids, node.Session.ID)
		depths = append(depths, node.Depth)
	}
	require.Equal(t, []string{root.ID, first.ID, grandchild.ID, second.ID}, ids)
	require.Equal(t, []int{0, 1, 2, 1}, depths)
}

func TestGetTreeOfALoneSessionIsJustThatSession(t *testing.T) {
	sessions := newTreeTestService(t)

	root, err := sessions.Create(t.Context(), "root")
	require.NoError(t, err)

	tree, err := sessions.GetTree(t.Context(), root.ID)
	require.NoError(t, err)
	require.Len(t, tree.Nodes, 1)
	require.Equal(t, root.ID, tree.Root().ID)
}

func TestGetTreeTreatsASessionWhoseParentIsGoneAsTheRoot(t *testing.T) {
	sessions := newTreeTestService(t)

	orphan, err := sessions.CreateTaskSession(t.Context(), "call-1", "no-such-parent", "orphan")
	require.NoError(t, err)
	child, err := sessions.CreateTaskSession(t.Context(), "call-2", orphan.ID, "child")
	require.NoError(t, err)

	tree, err := sessions.GetTree(t.Context(), child.ID)
	require.NoError(t, err)
	require.Equal(t, orphan.ID, tree.Root().ID)
	require.Len(t, tree.Nodes, 2)
}

func TestGetTreeOnAMissingSessionReportsIt(t *testing.T) {
	sessions := newTreeTestService(t)

	_, err := sessions.GetTree(t.Context(), "no-such-session")
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func TestTreeSumsTokensOverEverySessionButTakesTheCostFromTheRoot(t *testing.T) {
	sessions := newTreeTestService(t)

	root, err := sessions.Create(t.Context(), "root")
	require.NoError(t, err)
	child, err := sessions.CreateTaskSession(t.Context(), "call-1", root.ID, "child")
	require.NoError(t, err)

	// The child's cost is already rolled up into the root's.
	root.Cost = 1.5
	root.CacheReadTokens = 100
	root.CacheCreationTokens = 10
	root.UncachedInputTokens = 5
	root.GenOutputTokens = 50
	_, err = sessions.Save(t.Context(), root)
	require.NoError(t, err)
	child.Cost = 0.5
	child.CacheReadTokens = 1
	child.CacheCreationTokens = 2
	child.UncachedInputTokens = 3
	child.GenOutputTokens = 4
	_, err = sessions.Save(t.Context(), child)
	require.NoError(t, err)

	tree, err := sessions.GetTree(t.Context(), child.ID)
	require.NoError(t, err)

	require.InDelta(t, 1.5, tree.Cost(), 1e-9)
	usage := tree.TokenUsage()
	require.EqualValues(t, 101, usage.CacheReadTokens)
	require.EqualValues(t, 12, usage.CacheCreationTokens)
	require.EqualValues(t, 8, usage.UncachedInputTokens)
	require.EqualValues(t, 54, usage.OutputTokens)
	require.EqualValues(t, 121, usage.InputTokens())
}
