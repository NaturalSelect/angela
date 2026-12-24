package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

func TestLiveTranslationTranslatesOnlyLastBlock(t *testing.T) {
	upstream, apiKey, model := liveAnthropicEndpoint(t)
	c, id := translationCoordinator(t)
	cfg := c.cfg.Config()
	cfg.Providers.Set("live", config.ProviderConfig{
		ID: "live", Type: catwalk.TypeAnthropic, BaseURL: upstream.String(), APIKey: apiKey,
		Models: []config.ProviderModel{{Model: catwalk.Model{ID: model, ContextWindow: 200_000, DefaultMaxTokens: 512}}},
	})
	cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "live", Model: model}
	for _, entry := range []struct {
		role message.MessageRole
		text string
	}{
		{message.User, "你能记住这个代号吗？" + liveSecretWord},
		{message.Assistant, "Your code name is " + liveSecretWord + "."},
	} {
		_, err := c.messages.Create(t.Context(), id, message.CreateMessageParams{
			Role: entry.role, Parts: []message.ContentPart{message.TextContent{Text: entry.text}},
		})
		require.NoError(t, err)
	}
	req := translationRequest{sessionID: id, policy: c.cfg.TranslationPolicy(), direction: toWorkingLanguage}
	question, err := c.translateText(t.Context(), req, "为什么要等到明天？")
	require.NoError(t, err)
	require.Contains(t, question, "?")
	require.Regexp(t, `(?i)tomorrow`, question)
	req.direction = toCommunicationLanguage
	reply, err := c.translateText(t.Context(), req, "The office is closed today.")
	require.NoError(t, err)
	require.Regexp(t, `\p{Han}`, reply)
	for _, text := range []string{question, reply} {
		require.NotContains(t, text, liveSecretWord)
		require.NotContains(t, text, "<input>")
		require.NotContains(t, text, "Speaker:")
	}
}
