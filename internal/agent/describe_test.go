package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
)

// TestGenerateChangeDescriptionRejectsEmptyChanges pins that blank input
// never reaches agent resolution: the zero-value coordinator has no config
// or sessions, so only a check that runs first can produce this error.
func TestGenerateChangeDescriptionRejectsEmptyChanges(t *testing.T) {
	t.Parallel()

	coord := &coordinator{}
	got, err := coord.GenerateChangeDescription(t.Context(), "sess", "main", "feature", "  \n\t")
	require.Empty(t, got)
	require.ErrorContains(t, err, "no changes to describe")
}

// TestGenerateChangeDescriptionFailsWhenDescribeAgentIsNotConfigured pins
// that an unresolvable describe agent surfaces as a wrapped error instead
// of panicking or silently falling back.
func TestGenerateChangeDescriptionFailsWhenDescribeAgentIsNotConfigured(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	coord := &coordinator{sessions: env.sessions, cfg: config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{},
	})}

	got, err := coord.GenerateChangeDescription(t.Context(), "sess", "main", "feature", "Diff:\ndiff --git a/x b/x\n+added line")
	require.Empty(t, got)
	require.ErrorContains(t, err, "failed to resolve the describe agent")
}

func TestSessionChangeTextBillsEveryResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, text, finish string }{
		{"accepted", "Add a test", "stop"},
		{"empty", "   ", "stop"},
		{"truncated", "partial", "length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newModelPrefTestCoordinator(t, nil)
			priceMockModels(t, c)
			parent, child := exploreChild(t, c)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeCompletionWithUsage(w, tc.text, 10, 5, tc.finish)
			}))
			defer server.Close()
			setMockProviderBaseURL(t, c, server.URL)
			_, describeErr := c.GenerateChangeDescription(ctx, child, "main", "dev", "+line")
			_, commitErr := c.GenerateCommitMessage(ctx, child, "+line")
			for _, err := range []error{describeErr, commitErr} {
				switch tc.name {
				case "accepted":
					require.NoError(t, err)
				case "empty":
					require.ErrorContains(t, err, "empty")
				case "truncated":
					require.ErrorIs(t, err, ErrOutputTruncated)
				}
			}
			for _, id := range []string{child, parent} {
				sess, err := c.sessions.Get(ctx, id)
				require.NoError(t, err)
				require.InDelta(t, 0.03, sess.Cost, 1e-9)
				require.Zero(t, sess.PromptTokens)
				require.Zero(t, sess.CompletionTokens)
				if id == child {
					require.EqualValues(t, 20, sess.UncachedInputTokens)
				}
			}
		})
	}
}

func TestChangeTextRejectsTruncatedOutput(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeCompletionWithUsage(w, "partial", 10, 5, "length")
	}))
	defer server.Close()
	c := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, c, server.URL)
	description, err := c.GenerateChangeDescription(t.Context(), "", "main", "dev", "+line")
	require.ErrorIs(t, err, ErrOutputTruncated)
	require.Empty(t, description)
	commit, err := c.GenerateCommitMessage(t.Context(), "", "+line")
	require.ErrorIs(t, err, ErrOutputTruncated)
	require.Empty(t, commit)
}

func TestChangeDescriptionKeepsAllTextBlocks(t *testing.T) {
	t.Parallel()
	server := newFakeResponsesServer(t, responsesTextEvents("resp_1", "```markdown\nFirst ", "second\n```"))
	c := newModelPrefTestCoordinator(t, nil)
	provider, ok := c.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	provider.UseResponses = new(true)
	provider.BaseURL = server.server.URL
	c.cfg.Config().Providers.Set("mock", provider)
	got, err := c.GenerateChangeDescription(t.Context(), "", "main", "dev", "+line")
	require.NoError(t, err)
	require.Equal(t, "First second", got)
}

// TestGenerateChangeDescriptionRejectsEmptyModelResponse pins that a model
// reply with nothing but whitespace is a failure, not an empty description
// handed back to the caller.
func TestGenerateChangeDescriptionRejectsEmptyModelResponse(t *testing.T) {
	t.Parallel()

	server := commitCompletionServer(t, "   ", nil)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.GenerateChangeDescription(t.Context(), "", "main", "feature", "Diff:\ndiff --git a/x b/x\n+added line")
	require.Empty(t, got)
	require.ErrorContains(t, err, "change description generation returned an empty description")
}

// TestGenerateChangeDescriptionNamesBothBranchesAndKeepsMarkdown pins that
// the model is told which branches are compared, and that the Markdown it
// returns survives intact, including inline code at the end of a line and a
// fence the model wrapped around the whole answer.
func TestGenerateChangeDescriptionNamesBothBranchesAndKeepsMarkdown(t *testing.T) {
	t.Parallel()

	const inner = "## Summary\nAdds the `login` command."

	var gotBody []byte
	server := commitCompletionServer(t, "```markdown\n"+inner+"\n```", &gotBody)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.GenerateChangeDescription(t.Context(), "", "origin/main", "feature/login", "Diff:\ndiff --git a/x b/x\n+added line")
	require.NoError(t, err)
	require.Equal(t, inner, got)
	require.Contains(t, string(gotBody), "feature/login")
	require.Contains(t, string(gotBody), "origin/main")
	require.NotContains(t, string(gotBody), "Write the description in ")
}

func TestGenerateChangeDescriptionLanguage(t *testing.T) {
	t.Parallel()

	var gotBody []byte
	server := commitCompletionServer(t, "## 摘要\n新增 `login` 命令。", &gotBody)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)
	coord.cfg.Config().Options.DescribeLanguage = "  Simplified Chinese  "

	got, err := coord.GenerateChangeDescription(t.Context(), "", "main", "feature/login", "Commits:\n- add login")
	require.NoError(t, err)
	require.Contains(t, string(gotBody), "Write the description in Simplified Chinese, translating the section headings as well.")
	require.Equal(t, "## 摘要\n新增 `login` 命令。", got)
}

// TestGenerateChangeDescriptionTruncatesTheTailOfTheChanges pins that an
// over-budget input is cut from the end, so the commit list and diffstat
// that lead it still reach the model.
func TestGenerateChangeDescriptionTruncatesTheTailOfTheChanges(t *testing.T) {
	t.Parallel()

	var gotBody []byte
	server := commitCompletionServer(t, "feat: add things", &gotBody)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)
	coord.cfg.Overrides().CommitDiffRunes = new(120)

	changes := "Commits:\n- add the first thing\n\nDiff:\n" + strings.Repeat("+added line\n", 200)
	_, err := coord.GenerateChangeDescription(t.Context(), "", "main", "feature", changes)
	require.NoError(t, err)
	require.Contains(t, string(gotBody), "add the first thing")
	require.Contains(t, string(gotBody), "(diff truncated)")
	require.NotContains(t, string(gotBody), strings.Repeat("+added line\\n", 50),
		"the budget must cut the diff well below its full length")
}

// TestStripCodeFence pins that only a fence wrapping the whole text is
// removed.
func TestStripCodeFence(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ in, want string }{
		"plain text":           {"## Summary\nbody", "## Summary\nbody"},
		"surrounding space":    {"\n  ## Summary  \n", "## Summary"},
		"fence with language":  {"```markdown\n## Summary\n```", "## Summary"},
		"bare fence":           {"```\n## Summary\nbody\n```", "## Summary\nbody"},
		"leading fence only":   {"```go\nfoo()\n```\nand more text", "```go\nfoo()\n```\nand more text"},
		"inline code at start": {"`a` and `b`", "`a` and `b`"},
		"one line of backtick": {"```", "```"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, stripCodeFence(tc.in))
		})
	}
}

// TestDescribePromptAsksForNoTitle pins that the built-in prompt tells the
// model to leave the title out and does not ask for a commit-style first line.
func TestDescribePromptAsksForNoTitle(t *testing.T) {
	t.Parallel()

	tpl := string(describePromptTmpl)
	require.Contains(t, tpl, "Do not write a title")
	require.NotContains(t, tpl, "Conventional Commits")
	require.NotContains(t, tpl, "72 characters")
}
