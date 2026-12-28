package model

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

func usageTestTree(rootCost float64) session.Tree {
	return session.Tree{Nodes: []session.TreeNode{
		{
			Session: session.Session{
				ID: "s1", Title: "root", Cost: rootCost,
				CacheReadTokens: 800, CacheCreationTokens: 100, UncachedInputTokens: 100, GenOutputTokens: 50,
			},
			Depth: 0,
		},
		{
			Session: session.Session{
				ID: "s2", Title: "child", Agent: "explore",
				UncachedInputTokens: 200, GenOutputTokens: 30,
			},
			Depth: 1,
		},
		{
			Session: session.Session{
				ID: "s3", Title: "grandchild",
				UncachedInputTokens: 300, GenOutputTokens: 20,
			},
			Depth: 2,
		},
	}}
}

func TestFormatTreeUsage(t *testing.T) {
	t.Parallel()

	t.Run("lists every session under the totals", func(t *testing.T) {
		t.Parallel()

		want := "Session tree usage · 3 sessions · $1.50 excl. running agents\n" +
			"in 1.5k · out 100 · 53.33% cache hit\n" +
			"root  in 1.0k · out 50\n" +
			"  explore · child  in 200 · out 30\n" +
			"    grandchild  in 300 · out 20"
		require.Equal(t, want, formatTreeUsage(usageTestTree(1.5), false))
	})

	t.Run("leaves the cost out when nothing was charged", func(t *testing.T) {
		t.Parallel()

		text := formatTreeUsage(usageTestTree(0), false)
		require.Contains(t, text, "Session tree usage · 3 sessions\n")
		require.NotContains(t, text, "$")
	})

	t.Run("leaves the hit rate out without any input", func(t *testing.T) {
		t.Parallel()

		text := formatTreeUsage(session.Tree{Nodes: []session.TreeNode{{Session: session.Session{ID: "s1", Title: "root"}}}}, false)
		require.Equal(t, "Session tree usage · 1 session\nin 0 · out 0\nroot  in 0 · out 0", text)
	})
}

func TestShowTreeUsage_NoSession(t *testing.T) {
	t.Parallel()

	m := newTestUI()
	m.session = nil
	require.Nil(t, m.showTreeUsage())
}

func TestShowTreeUsage_FetchesTheTreeOfTheCurrentSession(t *testing.T) {
	t.Parallel()

	tree := usageTestTree(1.5)
	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().GetSessionTree(gomock.Any(), "s1").Return(tree, nil)

	m := newBusyUIWithWorkspace(ws)
	cmd := m.showTreeUsage()
	require.NotNil(t, cmd)

	result := cmd()
	computed, ok := result.(treeUsageComputedMsg)
	require.True(t, ok, "expected treeUsageComputedMsg, got %T: %v", result, result)
	require.Equal(t, "s1", computed.sessionID)
	require.Equal(t, tree, computed.tree)
}

func TestShowTreeUsage_ReportsFetchError(t *testing.T) {
	t.Parallel()

	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().GetSessionTree(gomock.Any(), "s1").Return(session.Tree{}, errors.New("boom"))

	m := newBusyUIWithWorkspace(ws)
	cmd := m.showTreeUsage()
	require.NotNil(t, cmd)

	result := cmd()
	info, ok := result.(util.InfoMsg)
	require.True(t, ok, "expected an error toast, got %T: %v", result, result)
	require.Equal(t, util.InfoTypeError, info.Type)
}

func TestUpdate_TreeUsageComputedMsg_AppendsNotice(t *testing.T) {
	t.Parallel()

	m := newBusyUIWithWorkspace(NewMockWorkspace(gomock.NewController(t)))
	_, cmd := m.Update(treeUsageComputedMsg{sessionID: "s1", tree: usageTestTree(1.5)})
	require.Equal(t, 1, m.chat.Len())
	require.NotNil(t, cmd)
}

func TestUpdate_TreeUsageComputedMsg_DropsStaleSession(t *testing.T) {
	t.Parallel()

	m := newBusyUIWithWorkspace(NewMockWorkspace(gomock.NewController(t)))
	m.Update(treeUsageComputedMsg{sessionID: "stale-session", tree: usageTestTree(1.5)})
	require.Equal(t, 0, m.chat.Len())
}
