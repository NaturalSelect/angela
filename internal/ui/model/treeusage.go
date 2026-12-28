package model

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// treeUsageNoticeSeq provides unique IDs for session tree usage notices,
// mirroring cacheNoticeSeq, so running the command more than once in the
// same session does not collide with the previous notice's item ID.
var treeUsageNoticeSeq atomic.Int64

// treeUsageComputedMsg carries the session tree fetched off the Update
// goroutine.
type treeUsageComputedMsg struct {
	sessionID string
	tree      session.Tree
}

// showTreeUsage fetches the tree the current session belongs to and
// reports its token usage as an in-memory chat notice, mirroring
// showCache.
func (m *UI) showTreeUsage() tea.Cmd {
	if !m.hasSession() {
		return nil
	}

	sessionID := m.session.ID
	return func() tea.Msg {
		tree, err := m.com.Workspace.GetSessionTree(context.Background(), sessionID)
		if err != nil {
			return util.ReportError(err)()
		}
		return treeUsageComputedMsg{sessionID: sessionID, tree: tree}
	}
}

// appendTreeUsageNotice appends the tree's usage to the chat as an
// in-memory notice that is never written to the session's message history.
func (m *UI) appendTreeUsageNotice(tree session.Tree) tea.Cmd {
	var translated string
	for i := range tree.Nodes {
		if tree.Nodes[i].Session.TitleTranslation != "" {
			translated = formatTreeUsage(tree, true)
			break
		}
	}
	item := chat.NewSystemNoticeItem(m.com.Styles, &message.Message{
		ID:          fmt.Sprintf("tree-usage-notice-%d", treeUsageNoticeSeq.Add(1)),
		Role:        message.System,
		Translation: translated,
		Parts: []message.ContentPart{
			message.TextContent{Text: formatTreeUsage(tree, false)},
		},
	})
	m.chat.AppendMessages(item)
	return m.chat.ScrollToBottomAndAnimate()
}

// formatTreeUsage renders a header with the session count and total cost,
// the tree's total input and output tokens, then one indented line per
// session.
//
// NOTE: Only the header shows a cost. A session's cost already includes
// its descendants', so a per-line cost would read as additive when it is
// not.
func formatTreeUsage(tree session.Tree, showTranslation bool) string {
	sessions := "sessions"
	if len(tree.Nodes) == 1 {
		sessions = "session"
	}
	header := fmt.Sprintf("Session tree usage%s%d %s", turnStatusSeparator, len(tree.Nodes), sessions)
	if cost := formatCost(tree.Cost()); cost != "" {
		header += turnStatusSeparator + cost + " excl. running agents"
	}

	total := tree.TokenUsage()
	totalLine := formatInOut(total)
	if hitRate, ok := common.CacheHitRate(total.CacheReadTokens, total.CacheCreationTokens, total.UncachedInputTokens); ok {
		totalLine += turnStatusSeparator + fmt.Sprintf("%.2f%% cache hit", hitRate)
	}

	lines := []string{header, totalLine}
	for _, node := range tree.Nodes {
		label := node.Session.DisplayTitle(showTranslation)
		if node.Session.Agent != "" {
			label = node.Session.Agent + turnStatusSeparator + label
		}
		lines = append(lines, fmt.Sprintf("%s%s  %s", strings.Repeat("  ", node.Depth), label, formatInOut(node.Session.TokenUsage())))
	}
	return strings.Join(lines, "\n")
}

func formatInOut(usage session.TokenUsage) string {
	return "in " + common.FormatTokensCompact(usage.InputTokens()) +
		turnStatusSeparator + "out " + common.FormatTokensCompact(usage.OutputTokens)
}
