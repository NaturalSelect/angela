package message

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestLastTurnEnvironmentFollowsVisibleHistory(t *testing.T) {
	t.Parallel()

	first := reminder.TurnEnvironment{Date: "1/1/2026", Git: reminder.GitHead{Branch: "main", Commit: strings.Repeat("a", 40)}}
	second := first
	second.Git.Branch = "feature"
	third := second
	third.Date = "1/2/2026"
	initial, _ := first.AppendTo(nil, reminder.TurnEnvironment{})
	branch, _ := second.AppendTo(nil, first)
	date, _ := third.AppendTo(nil, second)
	user := func(text string) Message {
		return Message{Role: User, Parts: []ContentPart{TextContent{Text: text}}}
	}
	editor := reminder.EditorNotice(reminder.EditorContext{ActiveFile: "a.go"})
	attachment := user(initial[0])
	attachment.Parts = append(attachment.Parts, BinaryContent{})
	summary := user(initial[1])
	summary.IsSummaryMessage = true
	history := []Message{
		user(initial[0]), user(initial[1]), user("question"), user(branch[0]), user(date[0]),
		user(reminder.Wrap(editor)), attachment, summary, user(reminder.Wrap("Today's date: invalid")),
	}
	require.Equal(t, first, LastTurnEnvironment(history[:3]))
	require.Equal(t, second, LastTurnEnvironment(history[:4]))
	require.Equal(t, third, LastTurnEnvironment(history))
	require.Equal(t, PromptContext(editor), LastPromptContext(history))
	require.Empty(t, LastTurnEnvironment(history[5:]))
	notices, _ := third.AppendTo(nil, LastTurnEnvironment(history))
	require.Empty(t, notices)

	outside := reminder.TurnEnvironment{Date: third.Date, Git: reminder.GitHead{NotRepository: true}}
	notices, _ = outside.AppendTo(nil, third)
	require.Len(t, notices, 1)
	history = append(history, user(notices[0]))
	require.Equal(t, outside, LastTurnEnvironment(history))
	notices, _ = outside.AppendTo(nil, LastTurnEnvironment(history))
	require.Empty(t, notices)
}
