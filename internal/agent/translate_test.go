package agent

import (
	"testing"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/stretchr/testify/require"
)

func TestTranslateTextRejectsEmptyInput(t *testing.T) {
	t.Parallel()

	coord := &coordinator{}
	got, err := coord.TranslateText(t.Context(), "session", " \n\t")
	require.Empty(t, got)
	require.ErrorContains(t, err, "no text to translate")
}

func TestTranslateTextFailsWhenAgentIsNotConfigured(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	coord := &coordinator{
		sessions: env.sessions,
		cfg: config.NewTestStore(&config.Config{
			Providers: csync.NewMap[string, config.ProviderConfig](),
			Options:   &config.Options{},
		}),
	}

	got, err := coord.TranslateText(t.Context(), "session", "Rewrite this")
	require.Empty(t, got)
	require.ErrorContains(t, err, "failed to resolve the translate agent")
}

func TestTranslateTextUsesPromptAndReturnsTrimmedText(t *testing.T) {
	t.Parallel()

	var body []byte
	server := commitCompletionServer(t, "\n  Use simpler words.  \n", &body)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.TranslateText(t.Context(), "", "Explain this response.")
	require.NoError(t, err)
	require.Equal(t, "Use simpler words.", got)
	require.Contains(t, string(body), "Explain this response.")
	require.Contains(t, string(body), "Keep every fact, name, number, link, and file path.")
	require.Contains(t, string(body), "Output only the rewritten message.")
}

func TestTranslateTextKeepsMarkdownResponseIntact(t *testing.T) {
	t.Parallel()

	const translated = "## Summary\n\nKeep `code` and fenced blocks unchanged.\n\n```go\nfmt.Println(\"hello\")\n```"
	server := commitCompletionServer(t, translated, nil)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.TranslateText(t.Context(), "", "Rewrite the Markdown.")
	require.NoError(t, err)
	require.Equal(t, translated, got)
}

func TestTranslateTextRejectsEmptyModelResponse(t *testing.T) {
	t.Parallel()

	server := commitCompletionServer(t, " \n\t", nil)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	got, err := coord.TranslateText(t.Context(), "", "Rewrite this.")
	require.Empty(t, got)
	require.ErrorContains(t, err, "translation returned an empty message")
}
