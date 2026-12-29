package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/datamasking"
	"github.com/NaturalSelect/angela/internal/discover"
	"github.com/NaturalSelect/angela/internal/log"
	"github.com/NaturalSelect/angela/internal/oauth/copilot"

	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	openaisdk "github.com/charmbracelet/openai-go/option"
)

// Copilot models that use the Responses API instead of Chat Completions.
var copilotResponsesModels = map[string]bool{
	"gpt-5.2":       true,
	"gpt-5.2-codex": true,
	"gpt-5.3-codex": true,
	"gpt-5.4":       true,
	"gpt-5.4-mini":  true,
	"gpt-5.5":       true,
	"gpt-5-mini":    true,
	"gpt-5.6-luna":  true,
	"gpt-5.6-terra": true,
	"gpt-5.6-sol":   true,
}

// openaiCompatResponsesAPIFunc returns the model filter used to select
// which models the given openai-compat provider dispatches through the
// Responses API instead of Chat Completions. The second return value is
// false when the provider never uses the Responses API. This is the
// single source of truth consulted both when constructing the provider
// (to opt into fantasy's Responses API routing) and when building
// per-call provider options (to know which options[Name] key the
// request will actually be read from).
func openaiCompatResponsesAPIFunc(providerID string) (fn func(modelID string) bool, ok bool) {
	switch providerID {
	case string(catwalk.InferenceProviderCopilot):
		return func(modelID string) bool { return copilotResponsesModels[modelID] }, true
	default:
		return nil, false
	}
}

// OpenCode models that user Anthropic Messages API instead of Chat Completions.
var opencodeMessagesModels = map[string]bool{
	"qwen3.7-max": true,
}

func usesOpenCodeMessages(providerID, modelID string) bool {
	switch providerID {
	case string(catwalk.InferenceProviderOpenCodeGo), string(catwalk.InferenceProviderOpenCodeZen):
		return opencodeMessagesModels[modelID]
	}
	return false
}

func isOpenAICompatProvider(typ catwalk.Type) bool {
	return typ == openaicompat.Name || discover.IsKnownCustomProvider(string(typ))
}

func responsesAPIEnabled(providerCfg config.ProviderConfig, modelCfg config.ProviderModel) bool {
	if use := effectiveUseResponses(providerCfg, modelCfg); use != nil {
		return *use
	}
	if isOpenAICompatProvider(providerCfg.Type) {
		fn, ok := openaiCompatResponsesAPIFunc(providerCfg.ID)
		return ok && fn(modelCfg.ID)
	}
	return openai.IsResponsesModel(modelCfg.ID)
}

// effectiveUseResponses returns the resolved use_responses flag for a
// model: model-level wins over provider-level, either may be unset.
func effectiveUseResponses(providerCfg config.ProviderConfig, modelCfg config.ProviderModel) *bool {
	if modelCfg.UseResponses != nil {
		return modelCfg.UseResponses
	}
	return providerCfg.UseResponses
}

// effectiveReasoningEffort returns the reasoning effort to apply for provider calls.
// An effort set explicitly in the model config wins outright: it is the user's own
// statement that the model reasons, and catalog metadata cannot know about hand-typed
// models or gateway aliases. Otherwise it takes the model default when valid, and
// finally falls back to the first configured reasoning level.
func effectiveReasoningEffort(model Model) string {
	if !model.CatwalkCfg.CanReason {
		return ""
	}

	if effort := model.CatwalkCfg.DefaultReasoningEffort; effort != "" && slices.Contains(model.CatwalkCfg.ReasoningLevels, effort) {
		return effort
	}
	if len(model.CatwalkCfg.ReasoningLevels) > 0 {
		return model.CatwalkCfg.ReasoningLevels[0]
	}
	return ""
}

var errModelDestinationChanged = errors.New("model destination changed during the turn")

type modelDestination struct {
	provider, model, baseURL string
	typ                      catwalk.Type
	project, location        string
}

// NOTE: Cloud SDKs can override an otherwise implicit endpoint.
type sdkEndpoints struct{ bedrock, vertex, gemini, images string }

func currentSDKEndpoints() sdkEndpoints {
	return sdkEndpoints{
		bedrock: os.Getenv("ANTHROPIC_BEDROCK_BASE_URL"),
		vertex:  os.Getenv("GOOGLE_VERTEX_BASE_URL"),
		gemini:  os.Getenv("GOOGLE_GEMINI_BASE_URL"),
		images:  cmp.Or(os.Getenv("OPENAI_BASE_URL"), openai.DefaultURL),
	}
}

func (e sdkEndpoints) destination(p config.ProviderConfig, model, baseURL string) modelDestination {
	if baseURL == "" {
		switch p.Type {
		case catwalk.TypeBedrock:
			baseURL = e.bedrock
		case catwalk.TypeVertexAI:
			if !isVertexClaude(model) {
				baseURL = e.vertex
			}
		case catwalk.TypeGoogle:
			baseURL = e.gemini
		}
	}
	return modelDestination{
		provider: p.ID, model: model, typ: p.Type,
		baseURL: config.NormalizeBaseURL(baseURL, p.Type),
		project: p.ExtraParams["project"], location: p.ExtraParams["location"],
	}
}

// NOTE: Compare the resolved endpoint, not a template read after reload.
type modelBinding struct {
	once        sync.Once
	destination modelDestination
	masking     bool
}

func (b *modelBinding) bind(dest modelDestination, masking bool) (bool, error) {
	b.once.Do(func() {
		b.destination = dest
		b.masking = masking
	})
	if b.destination != dest {
		return false, errModelDestinationChanged
	}
	return b.masking, nil
}

// NOTE: Freeze masking for a turn, even across credential refreshes.
type modelFactory struct {
	cfg       *config.ConfigStore
	snapshot  *config.Config
	binding   *modelBinding
	endpoints sdkEndpoints
	providers *providerCache
	policy    config.DataMaskingPolicy
	maskings  datamasking.Store
}

// models returns a factory over the coordinator's config. It is built per
// call rather than embedded so cfg keeps a single source of truth.
func (c *coordinator) models() modelFactory {
	endpoints := currentSDKEndpoints()
	snapshot, policy := c.cfg.ModelSnapshot()
	return modelFactory{
		cfg: c.cfg, snapshot: snapshot, providers: &c.providers, policy: policy,
		maskings: c.maskings, binding: new(modelBinding), endpoints: endpoints,
	}
}

// selectedModelDisplayName mirrors modelDisplayName for a model that
// was never built into a live agent.Model — such as a session's host
// agent, which the commit trailer credits without invoking it.
func (f modelFactory) selectedModelDisplayName(sel config.SelectedModel) string {
	if catalog := f.cfg.Config().GetModel(sel.Provider, sel.Model); catalog != nil {
		return cmp.Or(catalog.Name, sel.Model)
	}
	return sel.Model
}

func (f modelFactory) buildModel(ctx context.Context, active config.ActiveAgent, isSubAgent bool) (Model, error) {
	if retry, ok := ctx.Value(apiKeyRetryContext{}).(*apiKeyRetry); ok && retry.refresh != nil {
		return f.buildModelFromSnapshot(ctx, active, isSubAgent, retry.refresh)
	}
	// NOTE: Rebuilds keep the turn's masking policy, not its credentials.
	for range 2 {
		model, err := f.buildModelFromSnapshot(ctx, active, isSubAgent, nil)
		if !errors.Is(err, errProviderChanged) {
			return model, err
		}
	}
	return Model{}, errProviderChanged
}

func (f modelFactory) buildModelFromSnapshot(ctx context.Context, active config.ActiveAgent, isSubAgent bool, refresh *apiKeyRefresh) (Model, error) {
	agent := active.Agent
	modelCfg := active.Model
	if modelCfg.Provider == "" || modelCfg.Model == "" {
		return Model{}, errModelNotSelected
	}

	original, _ := f.snapshot.Providers.Get(modelCfg.Provider)
	current, policy := f.cfg.ModelSnapshot()
	if refresh != nil && current.Providers != refresh.snapshot.Providers {
		return Model{}, errProviderChanged
	}
	f.snapshot = current
	providerCfg, ok := current.Providers.Get(modelCfg.Provider)
	if !ok || providerCfg.Disable {
		return Model{}, errModelProviderNotConfigured
	}

	var catwalkModel *config.ProviderModel
	for _, m := range providerCfg.Models {
		if m.ID == modelCfg.Model {
			catwalkModel = &m
		}
	}
	if catwalkModel == nil {
		return Model{}, errModelNotFound
	}

	// NOTE: Presets can change the provider options used during construction.
	variants := modelCfg.Variant
	resolvedCatwalk, variantsApplied := catwalkModel.WithVariants(variants)
	for _, name := range variants {
		if !slices.Contains(variantsApplied, name) {
			slog.Warn("Unknown model variant; skipping it",
				"agent", agent.ID, "model", modelCfg.Model, "variant", name)
		}
	}

	think := active.Think

	promptCacheTTL, err := promptCacheTTLFor(providerCfg, resolvedCatwalk)
	if err != nil {
		return Model{}, err
	}

	in, err := f.providerInputs(providerCfg, resolvedCatwalk, think, isSubAgent, refresh)
	if err != nil {
		return Model{}, err
	}
	// NOTE: A reload before first use can only tighten masking.
	dest := currentSDKEndpoints().destination(providerCfg, modelCfg.Model, in.BaseURL)
	changed := dest != f.endpoints.destination(original, modelCfg.Model, original.BaseURL)
	in.DataMasking, err = f.binding.bind(dest, in.DataMasking || changed && policy.EnabledFor(modelCfg))
	if err != nil {
		return Model{}, err
	}
	provider, err := f.providerFromInputs(in)
	if err != nil {
		return Model{}, err
	}

	modelID := modelCfg.Model
	if modelCfg.Provider == openrouter.Name && isExactoSupported(modelID) {
		modelID += ":exacto"
	}

	languageModel, err := provider.LanguageModel(ctx, modelID)
	if err != nil {
		return Model{}, err
	}

	// NOTE: The SDK reads implicit endpoints during model construction.
	if in.BaseURL == "" && providerKeyResolver(f.cfg, current, providerCfg.ID) == nil {
		return Model{}, errProviderChanged
	}
	if in.DataMasking {
		languageModel = maskingLanguageModel{LanguageModel: languageModel, store: f.maskings}
	}
	resolved := Model{
		dataMasking:       in.DataMasking,
		Model:             languageModel,
		CatwalkCfg:        resolvedCatwalk,
		AttachmentFormats: AttachmentFormatsFor(provider.Name(), providerCfg, resolvedCatwalk),
		ModelCfg:          modelCfg,
		FlatRate:          providerCfg.FlatRate,
		Think:             think,
		Variants:          variantsApplied,

		PromptCacheTTL: promptCacheTTL,
	}

	// Baking the agent's temperature into the model's catalog options lets
	// every downstream reader of Model().CatwalkCfg.Options.Temperature
	// (mergeCallOptions, runSubAgent) pick it up without knowing about the
	// agent at all.
	if agent.Temperature != nil {
		resolved.CatwalkCfg.Options.Temperature = agent.Temperature
	}

	return resolved, nil
}

// NOTE: Debug mode buffers every body to log it, so only it pays that cost.
func (f modelFactory) providerHTTPClient() *http.Client {
	client := &http.Client{}
	if f.snapshot.Options.Debug {
		client = log.NewHTTPClient()
	}
	client.CheckRedirect = discover.CheckProviderRedirect
	return client
}

// NOTE: Replace SDK defaults before logging or sending the request.
type explicitAuthTransport struct {
	base http.RoundTripper
	auth http.Header
}

func (t explicitAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for _, name := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"} {
		req.Header.Del(name)
		if value := t.auth.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	return t.base.RoundTrip(req)
}

func keepExplicitAuth(client *http.Client, headers map[string]string, bearer string) {
	auth := http.Header{}
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		auth.Set(name, headers[name])
	}
	if bearer != "" {
		auth.Set("Authorization", "Bearer "+bearer)
	}
	client.Transport = explicitAuthTransport{base: cmp.Or(client.Transport, http.DefaultTransport), auth: auth}
}

func (f modelFactory) buildAnthropicProvider(in providerBuildInputs) (fantasy.Provider, error) {
	baseURL, apiKey, headers := in.BaseURL, in.APIKey, in.Headers
	providerID := in.ProviderCfg.ID
	var opts []anthropic.Option
	var bearer string
	client := f.providerHTTPClient()

	switch {
	case apiKey == "":
		if in.LocalEndpoint {
			// NOTE: Only a caller auth header disables both
			// Fantasy and SDK environment credentials.
			opts = append(opts, anthropic.WithHeaders(map[string]string{"X-Api-Key": ""}))
			keepExplicitAuth(client, headers, "")
		}
	case strings.HasPrefix(apiKey, "Bearer "):
		bearer = apiKey
	case providerID == string(catwalk.InferenceProviderMiniMax) || providerID == string(catwalk.InferenceProviderMiniMaxChina):
		bearer = "Bearer " + apiKey
	default:
		// X-Api-Key header
		opts = append(opts, anthropic.WithAPIKey(apiKey))
	}

	if bearer != "" {
		headers["Authorization"] = bearer
	}
	if len(headers) > 0 {
		opts = append(opts, anthropic.WithHeaders(headers))
	}

	if baseURL := config.NormalizeBaseURL(baseURL, catwalk.TypeAnthropic); baseURL != "" {
		opts = append(opts, anthropic.WithBaseURL(baseURL))
	}

	opts = append(opts, anthropic.WithHTTPClient(client))

	compressionOpts, err := requestCompressionOptions(in.Compression, anthropic.WithRequestCompression, anthropic.WithRequestCompressionLevel)
	if err != nil {
		return nil, err
	}
	opts = append(opts, compressionOpts...)

	continuationOpts, err := continuationOptions(in.Continuation, anthropic.WithMessageThreads, nil)
	if err != nil {
		return nil, err
	}
	opts = append(opts, continuationOpts...)
	return anthropic.New(opts...)
}

// NOTE: Fantasy omits empty keys, letting the SDK inherit OPENAI_API_KEY.
func keylessOpenAI(apiKey string, headers map[string]string) bool {
	if apiKey != "" {
		return false
	}
	for name := range headers {
		if strings.EqualFold(name, "Authorization") {
			return false
		}
	}
	return true
}

func (f modelFactory) buildOpenaiProvider(baseURL, apiKey string, headers map[string]string, useResponses *bool, compression *config.RequestCompression, continuation config.Continuation) (fantasy.Provider, error) {
	opts := []openai.Option{
		openai.WithAPIKey(apiKey),
		openai.WithUseResponsesAPI(),
		// Gateways are routinely configured as a plain "openai" provider
		// (the type defaults to it) while answering in the
		// chat-completions shape, where reasoning arrives as
		// delta.reasoning_content. The openai provider parses reasoning
		// only on its Responses path, so without these hooks the text is
		// read into nothing and the turn renders with no thinking at all.
		openai.WithLanguageModelOptions(
			openai.WithLanguageModelStreamExtraFunc(openaicompat.StreamExtraFunc),
			openai.WithLanguageModelExtraContentFunc(openaicompat.ExtraContentFunc),
		),
	}
	if keylessOpenAI(apiKey, headers) {
		opts = append(opts, openai.WithSDKOptions(openaisdk.WithHeaderDel("Authorization")))
	}
	if useResponses != nil {
		forced := *useResponses
		opts = append(opts, openai.WithResponsesAPIFunc(func(string) bool { return forced }))
	}
	opts = append(opts, openai.WithHTTPClient(f.providerHTTPClient()))
	if len(headers) > 0 {
		opts = append(opts, openai.WithHeaders(headers))
	}
	if baseURL := config.NormalizeBaseURL(baseURL, catwalk.TypeOpenAI); baseURL != "" {
		opts = append(opts, openai.WithBaseURL(baseURL))
	}

	compressionOpts, err := requestCompressionOptions(compression, openai.WithRequestCompression, openai.WithRequestCompressionLevel)
	if err != nil {
		return nil, err
	}
	opts = append(opts, compressionOpts...)

	continuationOpts, err := continuationOptions(continuation, openai.WithResponsesStoredContinuation, openai.WithResponsesWebSocket)
	if err != nil {
		return nil, err
	}
	opts = append(opts, continuationOpts...)
	return openai.New(opts...)
}

func (f modelFactory) buildOpenrouterProvider(apiKey string, headers map[string]string) (fantasy.Provider, error) {
	// NOTE: OpenRouter has no WithSDKOptions to disable implicit bearer auth.
	if keylessOpenAI(apiKey, headers) {
		return nil, fmt.Errorf("openrouter requires an API key or Authorization header")
	}
	opts := []openrouter.Option{
		openrouter.WithAPIKey(apiKey),
	}
	opts = append(opts, openrouter.WithHTTPClient(f.providerHTTPClient()))
	if len(headers) > 0 {
		opts = append(opts, openrouter.WithHeaders(headers))
	}
	return openrouter.New(opts...)
}

func (f modelFactory) buildVercelProvider(baseURL, apiKey string, headers map[string]string) (fantasy.Provider, error) {
	opts := []vercel.Option{
		vercel.WithAPIKey(apiKey),
	}
	if keylessOpenAI(apiKey, headers) {
		opts = append(opts, vercel.WithSDKOptions(openaisdk.WithHeaderDel("Authorization")))
	}
	if baseURL != "" {
		opts = append(opts, vercel.WithBaseURL(config.NormalizeBaseURL(baseURL, catwalk.TypeVercel)))
	}
	opts = append(opts, vercel.WithHTTPClient(f.providerHTTPClient()))
	if len(headers) > 0 {
		opts = append(opts, vercel.WithHeaders(headers))
	}
	return vercel.New(opts...)
}

func (f modelFactory) buildOpenaiCompatProvider(baseURL, apiKey string, headers map[string]string, extraBody map[string]any, providerID string, isSubAgent bool, useResponses *bool, compression *config.RequestCompression, continuation config.Continuation) (fantasy.Provider, error) {
	opts := []openaicompat.Option{
		openaicompat.WithBaseURL(config.NormalizeBaseURL(baseURL, catwalk.TypeOpenAICompat)),
		openaicompat.WithAPIKey(apiKey),
	}

	if keylessOpenAI(apiKey, headers) {
		opts = append(opts, openaicompat.WithSDKOptions(openaisdk.WithHeaderDel("Authorization")))
	}

	switch {
	case useResponses != nil:
		if *useResponses {
			opts = append(opts, openaicompat.WithUseResponsesAPI(),
				openaicompat.WithResponsesAPIFunc(func(string) bool { return true }))
		}
	default:
		if fn, ok := openaiCompatResponsesAPIFunc(providerID); ok {
			opts = append(opts, openaicompat.WithUseResponsesAPI(), openaicompat.WithResponsesAPIFunc(fn))
		}
	}

	// Set HTTP client based on provider and debug mode.
	var httpClient *http.Client
	switch providerID {
	case string(catwalk.InferenceProviderCopilot):
		httpClient = copilot.NewClient(isSubAgent, f.snapshot.Options.Debug)
		httpClient.CheckRedirect = discover.CheckProviderRedirect
	default:
		httpClient = f.providerHTTPClient()
	}
	opts = append(opts, openaicompat.WithHTTPClient(httpClient))

	if len(headers) > 0 {
		opts = append(opts, openaicompat.WithHeaders(headers))
	}

	for extraKey, extraValue := range extraBody {
		opts = append(opts, openaicompat.WithSDKOptions(openaisdk.WithJSONSet(extraKey, extraValue)))
	}

	compressionOpts, err := requestCompressionOptions(compression, openaicompat.WithRequestCompression, openaicompat.WithRequestCompressionLevel)
	if err != nil {
		return nil, err
	}
	opts = append(opts, compressionOpts...)

	continuationOpts, err := continuationOptions(continuation, openaicompat.WithResponsesStoredContinuation, openaicompat.WithResponsesWebSocket)
	if err != nil {
		return nil, err
	}
	opts = append(opts, continuationOpts...)

	return openaicompat.New(opts...)
}

func (f modelFactory) buildAzureProvider(baseURL, apiKey string, headers map[string]string, options map[string]string) (fantasy.Provider, error) {
	opts := []azure.Option{
		azure.WithBaseURL(baseURL),
		azure.WithAPIKey(apiKey),
		azure.WithUseResponsesAPI(),
	}
	opts = append(opts, azure.WithHTTPClient(f.providerHTTPClient()))
	if options == nil {
		options = make(map[string]string)
	}
	if apiVersion, ok := options["apiVersion"]; ok {
		opts = append(opts, azure.WithAPIVersion(apiVersion))
	}
	if len(headers) > 0 {
		opts = append(opts, azure.WithHeaders(headers))
	}

	return azure.New(opts...)
}

func (f modelFactory) buildBedrockProvider(baseURL, apiKey string, headers map[string]string, providerID string) (fantasy.Provider, error) {
	client := f.providerHTTPClient()
	opts := []bedrock.Option{bedrock.WithHTTPClient(client)}
	if baseURL != "" {
		opts = append(opts, bedrock.WithBaseURL(baseURL))
	}
	if len(headers) > 0 {
		opts = append(opts, bedrock.WithHeaders(headers))
	}

	switch {
	case apiKey != "":
		// NOTE: The SDK prefers the ambient token to this key.
		keepExplicitAuth(client, headers, apiKey)
		opts = append(opts, bedrock.WithAPIKey(apiKey))
	case os.Getenv("AWS_BEARER_TOKEN_BEDROCK") != "":
		opts = append(opts, bedrock.WithAPIKey(os.Getenv("AWS_BEARER_TOKEN_BEDROCK")))
	default:
		// Skip, let the SDK do authentication.
	}

	switch providerID {
	case string(catwalk.InferenceProviderBedrockEurope):
		opts = append(opts, bedrock.WithRegion("eu-west-1"))
	default:
		opts = append(opts, bedrock.WithRegion("us-east-1"))
	}

	return bedrock.New(opts...)
}

func (f modelFactory) buildGoogleProvider(in providerBuildInputs) (fantasy.Provider, error) {
	opts := []google.Option{
		google.WithBaseURL(in.BaseURL),
		google.WithGeminiAPIKey(in.APIKey),
	}
	client := f.providerHTTPClient()
	if in.LocalEndpoint && in.APIKey == "" {
		opts = append(opts, google.WithSkipAuth(true))
		keepExplicitAuth(client, in.Headers, "")
	}
	opts = append(opts, google.WithHTTPClient(client))
	if len(in.Headers) > 0 {
		opts = append(opts, google.WithHeaders(in.Headers))
	}

	compressionOpts, err := requestCompressionOptions(in.Compression, google.WithRequestCompression, google.WithRequestCompressionLevel)
	if err != nil {
		return nil, err
	}
	opts = append(opts, compressionOpts...)
	return google.New(opts...)
}

func isVertexClaude(modelID string) bool {
	return strings.Contains(modelID, "anthropic") || strings.Contains(modelID, "claude")
}

func (f modelFactory) buildGoogleVertexProvider(in providerBuildInputs) (fantasy.Provider, error) {
	claude := isVertexClaude(in.ModelID)
	if claude && in.BaseURL != "" {
		return nil, fmt.Errorf("cannot use a custom Vertex AI base_url for %s", in.ModelID)
	}
	project := strings.TrimSpace(in.ProviderCfg.ExtraParams["project"])
	location := strings.TrimSpace(in.ProviderCfg.ExtraParams["location"])
	// NOTE: Google.WithVertex panics on missing parameters.
	if project == "" || location == "" {
		return nil, fmt.Errorf("missing project and location settings for Vertex AI")
	}

	if claude {
		// NOTE: Google's delegate drops headers. Anthropic accepts them
		// directly but disables request compression on Vertex.
		if in.Compression != nil {
			return nil, fmt.Errorf("cannot use request_compression for %s on Vertex AI", in.ModelID)
		}
		return anthropic.New(
			anthropic.WithVertex(project, location),
			anthropic.WithHTTPClient(f.providerHTTPClient()),
			anthropic.WithHeaders(in.Headers),
		)
	}

	opts := []google.Option{
		google.WithVertex(project, location),
		google.WithBaseURL(in.BaseURL),
		google.WithHTTPClient(f.providerHTTPClient()),
		google.WithHeaders(in.Headers),
	}
	compressionOpts, err := requestCompressionOptions(in.Compression, google.WithRequestCompression, google.WithRequestCompressionLevel)
	if err != nil {
		return nil, err
	}
	opts = append(opts, compressionOpts...)

	return google.New(opts...)
}

// NOTE: A local URL can run a command too. Check the snapshot on both
// sides of its expansion before looking up the key with the same trust.
func resolveProvider(store *config.ConfigStore, snapshot *config.Config, provider config.ProviderConfig, refresh *apiKeyRefresh) (string, string, error) {
	if providerKeyResolver(store, snapshot, provider.ID) == nil {
		return "", "", errProviderChanged
	}
	baseURL, err := provider.ResolveBaseURL()
	if err != nil {
		if providerKeyResolver(store, snapshot, provider.ID) == nil {
			return "", "", errProviderChanged
		}
		return "", "", err
	}
	if refresh != nil {
		if !refresh.matches(snapshot, provider) || !refresh.current(store) || providerKeyResolver(store, snapshot, provider.ID) == nil {
			return "", "", errProviderChanged
		}
		return baseURL, refresh.key, nil
	}
	key, err := resolveProviderKey(store, snapshot, provider)
	if err != nil {
		return "", "", fmt.Errorf("resolve api_key of provider %q: %w", provider.ID, err)
	}
	return baseURL, key, nil
}

func (f modelFactory) providerInputs(providerCfg config.ProviderConfig, model config.ProviderModel, think, isSubAgent bool, refresh *apiKeyRefresh) (providerBuildInputs, error) {
	baseURL, apiKey, err := resolveProvider(f.cfg, f.snapshot, providerCfg, refresh)
	if err != nil {
		return providerBuildInputs{}, err
	}
	headers := maps.Clone(providerCfg.ExtraHeaders)
	if headers == nil {
		headers = make(map[string]string)
	}

	switch providerCfg.Type {
	case anthropic.Name:
		applyAnthropicBetas(headers, providerCfg, model, think)
	case openaicompat.Name:
		// NOTE: SDK body overrides would otherwise replace the tier only on HTTP.
		speed := speedFor(providerCfg, model)
		if _, ok := providerCfg.ExtraBody[speed.key]; speed.key != "" && ok {
			providerCfg.ExtraBody = maps.Clone(providerCfg.ExtraBody)
			delete(providerCfg.ExtraBody, speed.key)
		}
	}

	in := providerBuildInputs{
		DataMasking:   f.policy.EnabledFor(config.SelectedModel{Provider: providerCfg.ID, Model: model.ID}),
		ModelID:       model.ID,
		UseResponses:  effectiveUseResponses(providerCfg, model),
		Continuation:  continuationFor(providerCfg, model),
		IsSubAgent:    isSubAgent,
		Headers:       headers,
		APIKey:        apiKey,
		BaseURL:       baseURL,
		LocalEndpoint: f.snapshot.ProviderSetup(providerCfg.ID).LocalEndpoint,
		Compression:   requestCompressionFor(providerCfg),
	}
	providerCfg.Models = nil
	in.ProviderCfg = providerCfg
	return in, nil
}

func (f modelFactory) providerFromInputs(in providerBuildInputs) (fantasy.Provider, error) {
	if in.Continuation == "" || f.providers == nil {
		return f.buildResolvedProvider(in)
	}
	fingerprint, err := in.fingerprint(f.snapshot.Options.Debug)
	if err != nil {
		return nil, err
	}
	return f.providers.getOrBuild(in.cacheKey(), fingerprint, func() (fantasy.Provider, error) {
		return f.buildResolvedProvider(in)
	})
}

// providerBuildInputs is everything buildResolvedProvider reads, resolved
// once per turn. Its fields are exported only so fingerprint can encode
// them: a new input to buildResolvedProvider must become a field here, or a
// cached provider would outlive a change to it. ProviderCfg.ExtraParams is
// left out of the encoding on purpose, since only azure and vertex read it
// and neither gets a continuation, so neither is ever cached.
type providerBuildInputs struct {
	DataMasking   bool
	ProviderCfg   config.ProviderConfig
	ModelID       string
	UseResponses  *bool
	Continuation  config.Continuation
	IsSubAgent    bool
	Headers       map[string]string
	APIKey        string
	BaseURL       string
	LocalEndpoint bool
	Compression   *config.RequestCompression
}

func (in providerBuildInputs) cacheKey() providerCacheKey {
	return providerCacheKey{providerID: in.ProviderCfg.ID, modelID: in.ModelID, isSubAgent: in.IsSubAgent}
}

// fingerprint hashes the inputs and the debug flag that the per-type
// builders read from the config, so a cached provider is reused only while
// every one of them is unchanged.
func (in providerBuildInputs) fingerprint(debug bool) (string, error) {
	encoded, err := json.Marshal(struct {
		Inputs providerBuildInputs
		Debug  bool
	}{in, debug})
	if err != nil {
		return "", fmt.Errorf("fingerprint provider inputs: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func (f modelFactory) buildResolvedProvider(in providerBuildInputs) (fantasy.Provider, error) {
	providerCfg := in.ProviderCfg
	baseURL, apiKey, headers, compression := in.BaseURL, in.APIKey, in.Headers, in.Compression

	if usesOpenCodeMessages(providerCfg.ID, in.ModelID) {
		// NOTE: The OpenCode gateway is not known to support message threads.
		in.Continuation = ""
		return f.buildAnthropicProvider(in)
	}

	switch providerCfg.Type {
	case openai.Name:
		return f.buildOpenaiProvider(baseURL, apiKey, headers, in.UseResponses, compression, in.Continuation)
	case anthropic.Name:
		return f.buildAnthropicProvider(in)
	case openrouter.Name:
		return f.buildOpenrouterProvider(apiKey, headers)
	case vercel.Name:
		return f.buildVercelProvider(baseURL, apiKey, headers)
	case azure.Name:
		return f.buildAzureProvider(baseURL, apiKey, headers, providerCfg.ExtraParams)
	case bedrock.Name:
		if apiKey == "" && (in.LocalEndpoint || providerCfg.APIKey != "") {
			return nil, fmt.Errorf("cannot resolve the Bedrock API key for %s", providerCfg.ID)
		}
		return f.buildBedrockProvider(baseURL, apiKey, headers, providerCfg.ID)
	case google.Name:
		// NOTE: Fantasy sends these to an Anthropic client that
		// ignores the configured Gemini destination and headers.
		if isVertexClaude(in.ModelID) {
			return nil, fmt.Errorf("cannot use a Gemini provider for %s; use Vertex AI", in.ModelID)
		}
		return f.buildGoogleProvider(in)
	case catwalk.TypeVertexAI:
		return f.buildGoogleVertexProvider(in)
	default:
		if !isOpenAICompatProvider(providerCfg.Type) {
			return nil, fmt.Errorf("provider type not supported: %q", providerCfg.Type)
		}
		if providerCfg.Type == openaicompat.Name && providerCfg.ID == string(catwalk.InferenceProviderZAI) {
			// providerCfg is a value copy, but ExtraBody still aliases
			// the published config snapshot that other turns read.
			providerCfg.ExtraBody = maps.Clone(providerCfg.ExtraBody)
			if providerCfg.ExtraBody == nil {
				providerCfg.ExtraBody = map[string]any{}
			}
			providerCfg.ExtraBody["tool_stream"] = true
		}
		return f.buildOpenaiCompatProvider(baseURL, apiKey, headers, providerCfg.ExtraBody, providerCfg.ID, in.IsSubAgent, in.UseResponses, compression, in.Continuation)
	}
}

func isExactoSupported(modelID string) bool {
	supportedModels := []string{
		"moonshotai/kimi-k2-0905",
		"deepseek/deepseek-v3.1-terminus",
		"z-ai/glm-4.6",
		"openai/gpt-oss-120b",
		"qwen/qwen3-coder",
	}
	return slices.Contains(supportedModels, modelID)
}
