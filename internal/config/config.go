package config

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/discover"
	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/oauth/copilot"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/invopop/jsonschema"
)

const (
	appName              = "angela"
	defaultDataDirectory = ".angela"
	defaultInitializeAs  = "AGENTS.md"

	// jsonSniffLimit caps how much of a connection-probe response is read
	// to decide whether it is JSON. Only the first non-space byte matters.
	jsonSniffLimit = 512

	// connectionProbeTimeout bounds a single connection test. A model
	// list is not a small response — a gateway fronting hundreds of
	// models sends tens of kilobytes — and a probe that gives up too
	// early fails on the correct base URL while a wrong one that lands
	// on a small error page answers instantly, which teaches users to
	// save the wrong endpoint.
	connectionProbeTimeout = 30 * time.Second
)

var defaultContextPaths = []string{
	".github/copilot-instructions.md",
	".cursorrules",
	".cursor/rules/",
	"CLAUDE.md",
	"CLAUDE.local.md",
	"GEMINI.md",
	"gemini.md",
	"angela.md",
	"angela.local.md",
	"Angela.md",
	"Angela.local.md",
	"ANGELA.md",
	"ANGELA.local.md",
	"AGENTS.md",
	"agents.md",
	"Agents.md",
}

// SlotName names a model configuration slot. The two seeds below
// ship with Angela; users may define any other name and point an agent
// at it via the agent's Model field.
type SlotName string

// String returns the string representation of the [SlotName].
func (s SlotName) String() string {
	return string(s)
}

const (
	// SlotMain is the workhorse model configuration.
	SlotMain SlotName = "main"
	// SlotChore is the cheap model configuration used for auxiliary
	// work such as titles and summaries.
	SlotChore SlotName = "chore"
	// SlotImage is the model configuration used by the built-in image
	// generation and editing tools.
	SlotImage SlotName = "image"
	// NOTE: SlotDecision has no fallback; unset means there is no decision model.
	SlotDecision SlotName = "decision"
)

const (
	AgentCoder        string = "coder"
	AgentCoDesign     string = "co-design"
	AgentDeepResearch string = "deep-research"
	AgentExplore      string = "explore"
	AgentGeneral      string = "general"
	AgentPlan         string = "plan"
	AgentWebFetch     string = "web-fetch"

	// The agents below back Angela's own auxiliary LLM calls. They are
	// hidden — resolvable by ID, but never offered for dispatch or
	// completion — so a user can retune their model and prompt without
	// them showing up as things to delegate to.
	AgentTitle         string = "title"
	AgentCompact       string = "compact"
	AgentGenerateAgent string = "generate-agent"
	AgentInitialize    string = "initialize"
	AgentCommit        string = "commit"
	AgentDescribe      string = "describe"
	AgentTranslate     string = "translate"
	AgentImage         string = "image"
	AgentDecision      string = "decision"
)

// AgentMode determines how an agent can be used.
type AgentMode string

const (
	// AgentModePrimary means the agent drives a session directly: it is
	// what a session can be switched to, and it is never dispatched via
	// the agent tool.
	AgentModePrimary AgentMode = "primary"
	// AgentModeSubagent means the agent can only be launched via the
	// agent tool.
	AgentModeSubagent AgentMode = "subagent"
	// AgentModeBranch means the agent is dispatched like a subagent but
	// forks the parent's transcript and then talks to the user directly.
	// The dispatching tool call stays suspended until the branch merges
	// or the user abandons it.
	AgentModeBranch AgentMode = "branch"
	// AgentModeCompact means the agent only ever summarizes another
	// agent's session — it is never dispatched via the agent tool and
	// never drives a session itself. It is resolved through a host
	// agent's CompactAgent field (or the built-in "compact" agent when
	// unset), the same way titling or agent generation resolve through
	// their own internal agent IDs.
	AgentModeCompact AgentMode = "compact"
)

type SlotDefinition struct {
	Alias    SlotName `json:"alias,omitempty" jsonschema:"minLength=1,description=Slot to inherit the provider and model from; only variant may be overridden,example=chore"`
	Model    string   `json:"model,omitempty" jsonschema:"description=The model ID as used by the provider API,example=gpt-4o"`
	Provider string   `json:"provider,omitempty" jsonschema:"description=The model provider ID that matches a key in the providers config,example=openai"`

	// NOTE: A nil pointer inherits. A present empty stack clears the presets.
	Variant *VariantStack `json:"variant,omitempty" jsonschema:"description=Default preset name or ordered list. On an alias omit to inherit or use [] to clear. An agent's own variant replaces the entire list."`
}

type SelectedModel struct {
	Model    string       `json:"model,omitempty"`
	Provider string       `json:"provider,omitempty"`
	Variant  VariantStack `json:"variant,omitempty"`
}

// IsZero reports whether m names nothing. It also makes omitzero see an
// explicitly empty variant stack as unset.
func (m SelectedModel) IsZero() bool {
	return m.Model == "" && m.Provider == "" && len(m.Variant) == 0
}

// NOTE: catwalk does not know this type; its providers only offer decision models.
const ProviderTypeTypeSafe catwalk.Type = "typesafe"

type ProviderConfig struct {
	DataMasking *bool `json:"data_masking,omitempty" jsonschema:"description=Override the default text masking policy for this provider"`
	// The provider's id.
	ID string `json:"id,omitempty" jsonschema:"description=Unique identifier for the provider,example=openai"`
	// The provider's name, used for display purposes.
	Name       string `json:"name,omitempty" jsonschema:"description=Human-readable name for the provider,example=OpenAI"`
	catalogURL string
	// NOTE: Keep the local template, trust policy and worker in one snapshot.
	localBaseURL         string
	localBaseURLResolver VariableResolver
	// The provider's API endpoint.
	BaseURL string `json:"base_url,omitempty" jsonschema:"description=Base URL for the provider's API,format=uri,example=https://api.openai.com/v1"`
	// The provider type, e.g. "openai", "anthropic", etc. if empty it defaults to openai-compat.
	Type catwalk.Type `json:"type,omitempty" jsonschema:"description=Provider type that determines the API format,default=openai-compat"`
	// UseResponses forces the OpenAI Responses API on or off for every
	// model of this provider. Left unset, the choice is made per model
	// from its ID, which only recognizes OpenAI's own names and so
	// misses gateway aliases that do speak one API or the other.
	UseResponses *bool `json:"use_responses,omitempty" jsonschema:"description=Force the OpenAI Responses API on or off for this provider; unset picks per model from its ID"`
	// Continuation makes follow-up calls send only their new input. It
	// applies to the models of this provider that use the Responses API,
	// and to every model of an anthropic provider.
	Continuation Continuation `json:"continuation,omitempty" jsonschema:"description=Send follow-ups as new input only; http continues server-stored Responses API responses or Anthropic message threads and websocket continues Responses API calls on a WebSocket connection; off or unset sends the full history; only for openai and openai-compat providers that use the Responses API and for anthropic providers\\, not copilot,enum=http,enum=websocket,enum=off"`
	Speed        Speed        `json:"speed,omitempty" jsonschema:"description=Processing speed for text requests; auto leaves the choice to the provider,enum=auto,enum=standard,enum=fast,enum=ultrafast,enum=flex"`
	// PromptCacheTTL sets how long the prompt cache entries Angela writes
	// live, for the provider types whose requests carry cache breakpoints
	// in the Anthropic format.
	PromptCacheTTL PromptCacheTTL `json:"prompt_cache_ttl,omitempty" jsonschema:"description=How long prompt cache entries live; 1h writes cost twice the base input price instead of 1.25 times\\, and 5m or unset keeps the API default; only for anthropic\\, bedrock\\, google-vertex\\, openrouter and vercel providers,enum=5m,enum=1h"`
	// The provider's API key.
	APIKey string `json:"api_key,omitempty" jsonschema:"description=API key for authentication with the provider,example=$OPENAI_API_KEY"`
	// The original API key template before resolution (for re-resolution on auth errors).
	APIKeyTemplate string `json:"-"`
	// OAuthToken for providers that use OAuth2 authentication.
	OAuthToken *oauth.Token `json:"-" jsonschema:"-"`
	loginOnly  bool
	// Marks the provider as disabled.
	Disable bool `json:"disable,omitempty" jsonschema:"description=Whether this provider is disabled,default=false"`

	// Custom system prompt prefix.
	SystemPromptPrefix string `json:"system_prompt_prefix,omitempty" jsonschema:"description=Custom prefix to add to system prompts for this provider"`

	// Extra headers to send with each request to the provider. Values
	// run through shell expansion at config-load time, so $VAR and
	// $(cmd) work the same way they do in MCP headers. A header whose
	// value resolves to the empty string (unset bare $VAR under
	// lenient nounset, $(echo), or literal "") is omitted from the
	// outgoing request rather than sent as "Header:".
	ExtraHeaders map[string]string `json:"extra_headers,omitempty" jsonschema:"description=Additional HTTP headers to send with requests"`
	// ExtraBody is merged verbatim into OpenAI-compatible request
	// bodies. String values are NOT shell-expanded: this is a plain
	// JSON passthrough so that arbitrary provider-extension fields
	// (numbers, nested objects, booleans) round-trip without a
	// recursive walker guessing at intent. If you need an env-var-
	// driven value at request time, put it in extra_headers, or in
	// the provider's top-level api_key / base_url, all of which do
	// expand.
	ExtraBody map[string]any `json:"extra_body,omitempty" jsonschema:"description=Additional fields to include in request bodies\\, only works with openai-compatible providers"`

	ProviderOptions map[string]any `json:"provider_options,omitempty" jsonschema:"description=Additional provider-specific options for this provider"`

	AnthropicBeta *AnthropicBeta `json:"anthropic_beta,omitempty" jsonschema:"description=anthropic-beta header values to force on or off\\, only works with anthropic providers"`

	RequestCompression *RequestCompression `json:"request_compression,omitempty" jsonschema:"description=Compress JSON request bodies; off unless set; ignored for bedrock and openrouter and vercel and azure and copilot providers"`

	// Used to pass extra parameters to the provider.
	ExtraParams map[string]string `json:"-"`

	// AWSAuthRefresh is a shell command run when Bedrock returns a
	// credential error. Output is discarded to avoid corrupting the TUI.
	AWSAuthRefresh string `json:"aws_auth_refresh,omitempty" jsonschema:"description=Shell command to run when AWS credentials expire (Bedrock only)."`

	// Skip cost accumulation for this provider when using subscription or flat rate billing.
	FlatRate bool `json:"flat_rate,omitempty" jsonschema:"description=Flat-rate mode for this provider"`

	// AutoDiscoverModels controls model discovery via /v1/models endpoint.
	// When Models is empty and this is nil or true, Angela auto-discovers
	// models. When true and Models is non-empty, discovered models are
	// merged in (user-specified models take precedence). When false,
	// only explicitly listed models are used.
	AutoDiscoverModels *bool `json:"discover_models,omitempty" jsonschema:"description=Auto-discover models from /v1/models endpoint. When true with existing models they are merged (yours win),default=true"`

	// The provider models
	Models []ProviderModel `json:"models,omitempty" jsonschema:"description=List of models available from this provider"`
}

// ProviderModel is one of a provider's models. It extends catwalk's
// own catalog metadata (cost, context window, reasoning capability,
// sampling defaults) with the presets Angela layers on top: catwalk
// is an external module with no room for either, and both belong
// next to the model they apply to rather than on every slot that
// happens to point at it.
type ProviderModel struct {
	catwalk.Model
	Cost        ModelCost `json:"cost,omitzero"`
	DataMasking *bool     `json:"data_masking,omitempty" jsonschema:"description=Override the provider text masking policy for this model"`

	// NOTE: Nil inherits model defaults. An empty list disables attachments.
	Attachments AttachmentTypes `json:"supports_attachments,omitzero"`

	// Think sets the default thinking mode for Anthropic-family
	// models that support it. A session can still flip this with
	// /think; Think only decides where a fresh session starts.
	Think bool `json:"think,omitempty" jsonschema:"description=Default thinking mode for Anthropic models that support reasoning"`

	// UseResponses overrides the provider-level use_responses for this
	// model only. Left unset, the provider setting and ID-based
	// defaults apply in the usual order.
	UseResponses *bool `json:"use_responses,omitempty" jsonschema:"description=Force the OpenAI Responses API on or off for this model only"`

	// Continuation overrides the provider-level continuation for this model
	// only. "off" turns off what the provider turned on.
	Continuation Continuation `json:"continuation,omitempty" jsonschema:"description=Send follow-ups as new input only for this model; overrides the provider-level setting,enum=http,enum=websocket,enum=off"`

	Speed Speed `json:"speed,omitempty" jsonschema:"description=Processing speed for this model; overrides the provider setting,enum=auto,enum=standard,enum=fast,enum=ultrafast,enum=flex"`

	// PromptCacheTTL overrides the provider-level prompt_cache_ttl for this
	// model only. "5m" turns off what the provider turned on.
	PromptCacheTTL PromptCacheTTL `json:"prompt_cache_ttl,omitempty" jsonschema:"description=How long prompt cache entries live for this model; overrides the provider-level setting,enum=5m,enum=1h"`

	AnthropicBeta *AnthropicBeta `json:"anthropic_beta,omitempty" jsonschema:"description=anthropic-beta header values to force on or off for this model only"`

	// Variants are named parameter presets over this model. They
	// override only the keys they name, so N models by M presets
	// stays N+M configs instead of N*M. Selecting one is how a
	// session overrides this model's defaults for a turn.
	Variants map[string]SelectedModelOverride `json:"variants,omitempty" jsonschema:"description=Named parameter presets layered over this model's defaults"`
}

type AttachmentTypes []string

const (
	attachmentImage = "image"
	attachmentVideo = "video"
	attachmentAudio = "audio"
	attachmentPDF   = "pdf"
)

func (types AttachmentTypes) supports(kind string, defaultEnabled bool) bool {
	if types == nil {
		return defaultEnabled
	}
	return slices.Contains(types, kind)
}

func (types AttachmentTypes) PDFSupport(defaultEnabled bool) bool {
	return types.supports(attachmentPDF, defaultEnabled)
}

func (types AttachmentTypes) RecordingSupport(defaultEnabled bool) (audio, video bool) {
	return types.supports(attachmentAudio, defaultEnabled), types.supports(attachmentVideo, defaultEnabled)
}

// NOTE: Image consumers use the embedded catalog flag, including after discovery.
func (m *ProviderModel) resolveImageSupport(catalogDefault bool) {
	m.SupportsImages = m.Attachments.supports(attachmentImage, catalogDefault)
}

// providerModelsToCatwalk strips Angela's own presets and returns the
// plain catalog entries, which is the shape the known-provider
// registry and model discovery both speak.
func providerModelsToCatwalk(models []ProviderModel) []catwalk.Model {
	out := make([]catwalk.Model, len(models))
	for i, m := range models {
		out[i] = m.Model
	}
	return out
}

// NOTE: Only the embedded model is catalog data; keep Angela's fields by ID.
func wrapCatwalkModels(models []catwalk.Model, existing []ProviderModel) []ProviderModel {
	byID := make(map[string]ProviderModel, len(existing))
	for _, m := range existing {
		byID[m.ID] = m
	}
	out := make([]ProviderModel, len(models))
	for i, m := range models {
		out[i] = byID[m.ID]
		out[i].Model = m
		out[i].resolveCost(m)
		out[i].resolveImageSupport(m.SupportsImages)
	}
	return out
}

// NOTE: OAuth tokens are opaque values, never shell templates.
func (c *ProviderConfig) ResolveAPIKey(resolver VariableResolver) (string, error) {
	if c.OAuthToken != nil {
		return c.OAuthToken.AccessToken, nil
	}
	return resolver.ResolveValue(c.APIKey)
}

// IsDecisionOnly reports whether the provider has decision models and no
// chat models, so it needs no base_url, models list or model discovery.
func (c *ProviderConfig) IsDecisionOnly() bool {
	return c.Type == ProviderTypeTypeSafe
}

// ToProvider converts the [ProviderConfig] to a [catwalk.Provider].
func (c *ProviderConfig) ToProvider() catwalk.Provider {
	// Convert config provider to provider.Provider format
	provider := catwalk.Provider{
		Name:        c.Name,
		ID:          catwalk.InferenceProvider(c.ID),
		Type:        c.Type,
		APIEndpoint: c.catalogURL,
		Models:      make([]catwalk.Model, len(c.Models)),
	}

	// Convert models
	for i, model := range c.Models {
		provider.Models[i] = catwalk.Model{
			ID:                     model.ID,
			Name:                   model.Name,
			CostPer1MIn:            model.CostPer1MIn,
			CostPer1MOut:           model.CostPer1MOut,
			CostPer1MInCached:      model.CostPer1MInCached,
			CostPer1MOutCached:     model.CostPer1MOutCached,
			ContextWindow:          model.ContextWindow,
			DefaultMaxTokens:       model.DefaultMaxTokens,
			CanReason:              model.CanReason,
			ReasoningLevels:        model.ReasoningLevels,
			DefaultReasoningEffort: model.DefaultReasoningEffort,
			SupportsImages:         model.SupportsImages,
			Options:                model.Options,
		}
	}

	return provider
}

// NOTE: The OAuth access token doubles as an API key only in memory.
func (c ProviderConfig) MarshalJSON() ([]byte, error) {
	type providerFields ProviderConfig
	if c.OAuthToken != nil {
		c.APIKey = ""
	}
	return json.Marshal(providerFields(c))
}

// NOTE: The merged endpoint and live environment can come from a project.
func (c *Config) setupCopilotOAuth(p *ProviderConfig, catalog []catwalk.Provider, baseEnv envSnapshot) error {
	endpoint := c.copilotOAuthBaseURL
	if endpoint == "" {
		for _, known := range catalog {
			if known.ID == catwalk.InferenceProviderCopilot {
				endpoint = known.APIEndpoint
				break
			}
		}
	}
	if endpoint == "" {
		return fmt.Errorf("no catalog or global base URL configured for Copilot OAuth")
	}
	resolved, err := resolveWebBaseURL(baseEnv, endpoint)
	if err != nil {
		return fmt.Errorf("invalid Copilot OAuth base URL: %w", err)
	}
	p.BaseURL = resolved
	p.ExtraHeaders = maps.Clone(p.ExtraHeaders)
	if p.ExtraHeaders == nil {
		p.ExtraHeaders = make(map[string]string)
	}
	maps.Copy(p.ExtraHeaders, copilot.Headers())
	return nil
}

type MCPType string

const (
	MCPStdio     MCPType = "stdio"
	MCPSSE       MCPType = "sse"
	MCPHttp      MCPType = "http"
	MCPContainer MCPType = "container"
)

type MCPConfig struct {
	Command       string            `json:"command,omitempty" jsonschema:"description=Command to execute for stdio MCP servers,example=npx"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"description=Environment variables to set for the MCP server"`
	Args          []string          `json:"args,omitempty" jsonschema:"description=Arguments to pass to the MCP server command"`
	Type          MCPType           `json:"type" jsonschema:"required,description=Type of MCP connection,enum=stdio,enum=sse,enum=http,enum=container,default=stdio"`
	URL           string            `json:"url,omitempty" jsonschema:"description=URL for HTTP or SSE MCP servers,format=uri,example=http://localhost:3000/mcp"`
	Disabled      bool              `json:"disabled,omitempty" jsonschema:"description=Whether this MCP server is disabled,default=false"`
	DisabledTools []string          `json:"disabled_tools,omitempty" jsonschema:"description=List of tools from this MCP server to disable,example=get-library-doc"`
	EnabledTools  []string          `json:"enabled_tools,omitempty" jsonschema:"description=Allow list of tools from this MCP server,example=get-library-doc"`
	Timeout       int               `json:"timeout,omitempty" jsonschema:"description=Timeout in seconds for MCP server connections,default=10,example=30,example=60,example=120"`

	// Headers are HTTP headers for HTTP/SSE MCP servers. Values run
	// through shell expansion at MCP startup, so $VAR and $(cmd)
	// work. A header whose value resolves to the empty string (unset
	// bare $VAR under lenient nounset, $(echo), or literal "") is
	// omitted from the outgoing request rather than sent as
	// "Header:".
	Headers map[string]string `json:"headers,omitempty" jsonschema:"description=HTTP headers for HTTP/SSE MCP servers"`

	Image   string   `json:"image,omitempty" jsonschema:"description=Container image for container MCP servers. Set either image or compose,example=mcp/time"`
	Compose string   `json:"compose,omitempty" jsonschema:"description=Path of a compose file for container MCP servers. Needs service. A relative path is resolved against the project directory,example=./compose.yaml"`
	Service string   `json:"service,omitempty" jsonschema:"description=Service of the compose file that speaks MCP over stdio. Its depends_on services start with it,example=mcp"`
	Volumes []string `json:"volumes,omitempty" jsonschema:"description=Mounts for container MCP servers as source:target[:options]. A relative source is resolved against the project directory,example=./data:/data:ro"`
	Network string   `json:"network,omitempty" jsonschema:"description=Network mode for container MCP servers,enum=bridge,enum=none,enum=host,default=bridge"`
	Workdir string   `json:"workdir,omitempty" jsonschema:"description=Working directory inside the container for container MCP servers"`

	OAuth bool `json:"oauth,omitempty" jsonschema:"description=Enable OAuth 2.1 authorization for HTTP or SSE MCP servers,default=false"`

	// OAuthClientID is an optional pre-registered OAuth client ID. Set
	// it for servers that do not support dynamic client registration
	// (e.g. GitHub, Slack) and instead issue client credentials when you
	// register an OAuth app. Values run through shell expansion, so
	// $VAR and $(cmd) work.
	OAuthClientID string `json:"oauth_client_id,omitempty" jsonschema:"description=Pre-registered OAuth client ID for servers without dynamic client registration"`

	// OAuthClientSecret is the optional secret paired with
	// OAuthClientID for confidential clients. Values run through shell
	// expansion, so $VAR and $(cmd) work.
	OAuthClientSecret string `json:"oauth_client_secret,omitempty" jsonschema:"description=Pre-registered OAuth client secret paired with oauth_client_id"`

	// OAuthCallbackPort pins the localhost port used for the OAuth
	// redirect listener. Set this when the OAuth provider requires an
	// exact-match callback URL (e.g. GitHub OAuth Apps). When omitted,
	// Angela picks the first free port from its default range.
	OAuthCallbackPort int `json:"oauth_callback_port,omitempty" jsonschema:"description=Fixed localhost port for the OAuth callback, required by providers that enforce exact-match redirect URIs"`
}

type LSPConfig struct {
	Disabled    bool              `json:"disabled,omitempty" jsonschema:"description=Whether this LSP server is disabled,default=false"`
	Command     string            `json:"command,omitempty" jsonschema:"description=Command to execute for the LSP server,example=gopls"`
	Args        []string          `json:"args,omitempty" jsonschema:"description=Arguments to pass to the LSP server command"`
	Env         map[string]string `json:"env,omitempty" jsonschema:"description=Environment variables to set to the LSP server command"`
	FileTypes   []string          `json:"filetypes,omitempty" jsonschema:"description=File types this LSP server handles,example=go,example=mod,example=rs,example=c,example=js,example=ts"`
	RootMarkers []string          `json:"root_markers,omitempty" jsonschema:"description=Files or directories that indicate the project root,example=go.mod,example=package.json,example=Cargo.toml"`
	InitOptions map[string]any    `json:"init_options,omitempty" jsonschema:"description=Initialization options passed to the LSP server during initialize request"`
	Options     map[string]any    `json:"options,omitempty" jsonschema:"description=LSP server-specific settings passed during initialization"`
	Timeout     int               `json:"timeout,omitempty" jsonschema:"description=Timeout in seconds for LSP server initialization,default=30,example=60,example=120"`
}

type TUIOptions struct {
	CompactMode bool   `json:"compact_mode,omitempty" jsonschema:"description=Enable compact mode for the TUI interface,default=false"`
	DiffMode    string `json:"diff_mode,omitempty" jsonschema:"description=Diff mode for the TUI interface,enum=unified,enum=split"`
	// Here we can add themes later or any TUI related options
	//

	Completions Completions `json:"completions,omitzero" jsonschema:"description=Completions UI options"`
	Transparent *bool       `json:"transparent,omitempty" jsonschema:"description=Enable transparent background for the TUI interface,default=false"`
	Scrollbar   string      `json:"scrollbar,omitempty" jsonschema:"description=Chat scrollbar visibility,enum=default,enum=always,enum=never,default=default"`
	// ShowSummary shows conversation summaries, and the automatic resume
	// prompt that follows them, expanded in the chat instead of folded to
	// one line.
	ShowSummary *bool `json:"show_summary,omitempty" jsonschema:"description=Show conversation summaries and the automatic resume prompt that follows them expanded in the chat instead of folded to one line,default=false"`
	// KittyPlaceholders overrides auto-detection of Kitty graphics Unicode
	// placeholder (virtual placement) support, which inline image
	// previews require. The built-in ImageGenerate/ImageEdit tools also
	// require it unless options.enable_image_tools is true.
	// Auto-detection recognizes kitty\, Ghostty\, and Rio; terminals such
	// as VS Code's integrated terminal or WezTerm answer the basic Kitty
	// graphics query but do not render placeholders correctly. Leave
	// unset to auto-detect.
	KittyPlaceholders *bool `json:"kitty_placeholders,omitempty" jsonschema:"description=Override detection of Kitty graphics Unicode placeholder support\\, needed for inline images and (unless options.enable_image_tools is true) the ImageGenerate/ImageEdit tools; unset auto-detects"`
}

// Completions defines options for the completions UI.
type Completions struct {
	MaxDepth *int `json:"max_depth,omitempty" jsonschema:"description=Maximum depth for the ls tool,default=0,example=10"`
	MaxItems *int `json:"max_items,omitempty" jsonschema:"description=Maximum number of items to return for the ls tool,default=1000,example=100"`
}

// Compaction defaults. A context window past
// CompactionLargeContextThreshold gets a fixed headroom reserve; a
// smaller one reserves a proportion of itself instead, because a fixed
// 20k reserve would swallow most of a 32k window.
const (
	CompactionLargeContextThreshold int64   = 200_000
	CompactionReserved              int64   = 20_000
	CompactionSmallContextRatio     float64 = 0.2
)

// CompactionOptions tunes when a conversation is automatically
// summarized to free context.
type CompactionOptions struct {
	Auto                  *bool    `json:"auto,omitempty" jsonschema:"description=Automatically compact when the context fills up,default=true"`
	LargeContextThreshold *int64   `json:"large_context_threshold,omitempty" jsonschema:"description=Context window size above which Reserved is used instead of SmallContextRatio,default=200000"`
	Reserved              *int64   `json:"reserved,omitempty" jsonschema:"description=Tokens kept free for the next turn on a large context window,default=20000"`
	SmallContextRatio     *float64 `json:"small_context_ratio,omitempty" jsonschema:"description=Proportion of a small context window kept free for the next turn,default=0.2"`
}

// AutoCompact reports whether automatic compaction is on. A nil
// receiver means "not configured", which is the default: on.
func (c *CompactionOptions) AutoCompact() bool {
	if c == nil || c.Auto == nil {
		return true
	}
	return *c.Auto
}

// ReserveFor returns how many tokens of a context window to keep free
// for the next turn.
func (c *CompactionOptions) ReserveFor(contextWindow int64) int64 {
	threshold := CompactionLargeContextThreshold
	reserved := CompactionReserved
	ratio := CompactionSmallContextRatio
	if c != nil {
		threshold = ptrValOr(c.LargeContextThreshold, threshold)
		reserved = ptrValOr(c.Reserved, reserved)
		ratio = ptrValOr(c.SmallContextRatio, ratio)
	}
	if contextWindow > threshold {
		return reserved
	}
	return int64(float64(contextWindow) * ratio)
}

func (c Completions) Limits() (depth, items int) {
	return ptrValOr(c.MaxDepth, 0), ptrValOr(c.MaxItems, 0)
}

// Scrollbar visibility options.
const (
	ScrollbarDefault = "default" // Auto-hide after 2 seconds
	ScrollbarAlways  = "always"  // Always show when content exceeds viewport
	ScrollbarNever   = "never"   // Never show scrollbar
)

type Permissions struct {
	AllowedTools []string          `json:"allowed_tools,omitempty" jsonschema:"description=List of tools that don't require permission prompts,example=bash,example=read"`
	Rules        []permission.Rule `json:"rules,omitempty" jsonschema:"description=Declarative permission rules evaluated in deny > ask > allow order"`
	Prompt       string            `json:"prompt,omitempty" jsonschema:"description=What to do when no rule settles a request,enum=ask,enum=deny"`
}

type TrailerStyle string

const (
	TrailerStyleNone         TrailerStyle = "none"
	TrailerStyleCoAuthoredBy TrailerStyle = "co-authored-by"
	TrailerStyleAssistedBy   TrailerStyle = "assisted-by"
)

type Attribution struct {
	TrailerStyle  TrailerStyle `json:"trailer_style,omitempty" jsonschema:"description=Style of attribution trailer to add to commits,enum=none,enum=co-authored-by,enum=assisted-by,default=assisted-by"`
	CoAuthoredBy  *bool        `json:"co_authored_by,omitempty" jsonschema:"description=Deprecated: use trailer_style instead"`
	GeneratedWith bool         `json:"generated_with,omitempty" jsonschema:"description=Add Generated with Angela line to commit messages and issues and PRs,default=true"`
}

// JSONSchemaExtend marks the co_authored_by field as deprecated in the schema.
func (Attribution) JSONSchemaExtend(schema *jsonschema.Schema) {
	if schema.Properties != nil {
		if prop, ok := schema.Properties.Get("co_authored_by"); ok {
			prop.Deprecated = true
		}
	}
}

// GeneratedWithNote renders the standalone "Generated with Angela"
// paragraph used where a full commit trailer doesn't apply, such as a
// pull request description. Like CommitTrailer, this is the single
// source of truth for the text: the bash tool's prompt and the
// Go-driven quick "commit" command both render through it. Returns
// "" when disabled.
func (a Attribution) GeneratedWithNote() string {
	if !a.GeneratedWith {
		return ""
	}
	return "\n\nGenerated with Angela"
}

// CommitTrailer renders the "Generated with Angela" line and/or the
// attribution trailer as a suffix to append to a commit message body,
// each on its own blank-line-separated paragraph. modelName is
// credited on both the assisted-by and co-authored-by styles;
// coAuthoredByEmail, if set, is appended to the co-authored-by style
// as "<email>". This is the single source of truth for the format:
// both the bash tool's prompt (which tells the model to type the
// same text by hand in a HEREDOC) and the Go-driven quick "commit"
// command render through it, so the two paths can't drift apart the
// way they once did. Returns "" when neither is configured.
func (a Attribution) CommitTrailer(modelName, coAuthoredByEmail string) string {
	var b strings.Builder
	b.WriteString(a.GeneratedWithNote())
	switch a.TrailerStyle {
	case TrailerStyleAssistedBy:
		b.WriteString("\n\nAssisted-by: " + modelName)
	case TrailerStyleCoAuthoredBy:
		b.WriteString("\n\nCo-Authored-By: Angela:" + modelName)
		if coAuthoredByEmail != "" {
			b.WriteString(" <" + coAuthoredByEmail + ">")
		}
	}
	return b.String()
}

type RemoteOptions struct {
	TailscaleAuthKey *string `json:"tailscale_auth_key,omitempty" jsonschema:"description=Tailscale auth key for Funnel node registration. Only system and global config may set it. Use a literal key or a $VAR or ${VAR} reference to Angela's startup environment. If empty\\, tsnet checks TS_AUTHKEY and TS_AUTH_KEY before interactive login."`

	// NOTE: Keep the expanded key out of config writes.
	resolvedTailscaleAuthKey string
}

type Options struct {
	DataMasking        *bool               `json:"data_masking,omitempty" jsonschema:"description=Mask sensitive text in model requests by default (off when unset)"`
	ContextPaths       []string            `json:"context_paths,omitempty" jsonschema:"description=Paths to files containing context information for the AI,example=.cursorrules,example=ANGELA.md"`
	GlobalContextPaths []string            `json:"global_context_paths,omitempty" jsonschema:"description=Paths to files containing global context information for the AI,default=~/.config/angela/ANGELA.md,default=~/.config/AGENTS.md"`
	SkillsPaths        []string            `json:"skills_paths,omitempty" jsonschema:"description=Paths to directories containing Agent Skills (folders with SKILL.md files),example=~/.config/angela/skills,example=./skills"`
	Reminders          []string            `json:"reminders,omitempty" jsonschema:"description=Extra notices injected as a system reminder at the end of every turn. Unlike context files\\, which sit in the system prompt and fade as a conversation grows\\, these are re-sent each turn so they stay in view. The text is used verbatim\\, so keep each entry short - every entry costs tokens on every turn.,example=Always run gofumpt before you finish a change"`
	TUI                *TUIOptions         `json:"tui,omitempty" jsonschema:"description=Terminal user interface options"`
	Remote             RemoteOptions       `json:"remote,omitzero" jsonschema:"description=Remote control options"`
	Compaction         *CompactionOptions  `json:"compaction,omitempty" jsonschema:"description=Conversation compaction options"`
	Translation        *TranslationOptions `json:"translation,omitempty" jsonschema:"description=Translation between the model's working language and the user's communication language"`
	Debug              bool                `json:"debug,omitempty" jsonschema:"description=Enable debug logging,default=false"`
	DebugLSP           bool                `json:"debug_lsp,omitempty" jsonschema:"description=Enable debug logging for LSP servers,default=false"`
	// DataDirectory is where Angela keeps per-project state such as
	// the SQLite database and workspace overrides. Relative paths are
	// resolved against the working directory; absolute paths are used
	// verbatim. After defaulting the stored value is always absolute.
	DataDirectory             string       `json:"data_directory,omitempty" jsonschema:"description=Directory for storing application data. Relative paths are resolved against the working directory; absolute paths are used as-is.,default=.angela,example=.angela"`
	DisabledTools             []string     `json:"disabled_tools,omitempty" jsonschema:"description=List of built-in tools to disable and hide from the agent,example=bash,example=sourcegraph"`
	MaxRecordingBytes         *int64       `json:"max_recording_bytes,omitempty" jsonschema:"description=Maximum total bytes of audio and video recordings per prompt or per Read tool call,minimum=1,default=12582912"`
	MaxParallelToolCalls      int          `json:"max_parallel_tool_calls,omitempty" jsonschema:"description=Maximum number of tool calls an agent can execute concurrently within one model response. Set to 1 to run them serially. Zero or unset uses the Fantasy default (currently 5).,minimum=0,default=0"`
	DisableProviderAutoUpdate bool         `json:"disable_provider_auto_update,omitempty" jsonschema:"description=Disable providers auto-update,default=false"`
	DisableDefaultProviders   bool         `json:"disable_default_providers,omitempty" jsonschema:"description=Ignore all default/embedded providers. When enabled\\, providers must be fully specified in the config file with base_url\\, models\\, and api_key - no merging with defaults occurs,default=false"`
	Attribution               *Attribution `json:"attribution,omitempty" jsonschema:"description=Attribution settings for generated content"`
	DisableMetrics            bool         `json:"disable_metrics,omitempty" jsonschema:"description=Disable sending metrics,default=false"`
	InitializeAs              string       `json:"initialize_as,omitempty" jsonschema:"description=Name of the context file to create/update during project initialization,default=AGENTS.md,example=AGENTS.md,example=ANGELA.md,example=CLAUDE.md,example=docs/LLMs.md"`
	AutoLSP                   *bool        `json:"auto_lsp,omitempty" jsonschema:"description=Automatically setup LSPs based on root markers. Off by default so no language server starts unless it is listed under lsp.,default=false"`
	Progress                  *bool        `json:"progress,omitempty" jsonschema:"description=Show indeterminate progress updates during long operations,default=true"`
	Notifications             string       `json:"notifications,omitempty" jsonschema:"description=Notification style to use. Options: auto (default)\\, native\\, osc\\, bell\\, disabled. Auto selects based on environment: native for local sessions\\, osc for SSH (with automatic OSC 99/777 detection).,enum=auto,enum=native,enum=osc,enum=bell,enum=disabled,default=auto"`
	DisabledSkills            []string     `json:"disabled_skills,omitempty" jsonschema:"description=List of skill names to disable and hide from the agent,example=angela-config"`
	AgentPaths                []string     `json:"agent_paths,omitempty" jsonschema:"description=Paths to directories containing agent markdown files,example=~/.config/angela/agents,example=./agents"`
	SubagentDepth             *int         `json:"subagent_depth,omitempty" jsonschema:"description=Maximum levels of subagent nesting allowed through the agent tool\\, counting a branch hop the same as a subagent hop. 2 (the default) lets a primary agent dispatch a subagent or branch that may itself dispatch one further level\\, 0 disables delegation entirely. Raising this multiplies token and time cost per dispatch chain.,minimum=0,default=2,example=3"`
	EnableImageTools          *bool        `json:"enable_image_tools,omitempty" jsonschema:"description=Built-in ImageGenerate/ImageEdit tools. Unset enables them only when the terminal supports Kitty graphics Unicode placeholders (inline previews); true enables them in any terminal (no preview where unsupported\\, images can still be saved with Export Image); false disables them"`
	CommitDiffRunes           *int         `json:"commit_diff_runes,omitempty" jsonschema:"description=Maximum number of characters (runes) of the staged diff sent to the model when generating a commit message. The same budget caps what angela describe sends when it describes a branch. A longer input is cut off and marked as truncated. Raising it costs more input tokens per run.,minimum=1,default=48000,example=100000"`
	DescribeLanguage          string       `json:"describe_language,omitempty" jsonschema:"description=Language for the text and section headings generated by angela describe and /describe. Leave blank to use the prompt's default.,example=Simplified Chinese"`
	VSCodeContext             *bool        `json:"vscode_context,omitempty" jsonschema:"description=Share the active file\\, the selected lines and the recently active files of a VS Code window with the model. Only takes effect when Angela runs in VS Code's integrated terminal and the Copilot Chat extension is active. The selection is sent with your messages and costs tokens\\, and it may come from a file outside the project.,default=true"`
	ImageToolContext          *bool        `json:"image_tool_context,omitempty" jsonschema:"description=Send the preview image that ImageGenerate and ImageEdit return to the model. Off by default\\, so the model only gets the text caption (image id\\, size and model)\\, which lets it pass the id to ImageEdit without seeing the pixels. Set true to also send the image. It costs tokens on every later request\\, and a text-only model cannot read it. The inline preview in the terminal and Export Image are unaffected.,default=false"`
}

// AutoLSPEnabled reports whether well-known language servers may start
// without an entry under lsp. A nil receiver or unset field defaults to
// false.
func (o *Options) AutoLSPEnabled() bool {
	if o == nil {
		return false
	}
	return ptrValOr(o.AutoLSP, false)
}

// NOTE: A nil receiver or unset field defaults to false.
func (o *Options) ImageToolContextEnabled() bool {
	if o == nil {
		return false
	}
	return ptrValOr(o.ImageToolContext, false)
}

// VSCodeContextEnabled reports whether the VS Code editor context may be
// shared with the model. A nil receiver or unset field means "not
// configured", which defaults to true.
func (o *Options) VSCodeContextEnabled() bool {
	if o == nil {
		return true
	}
	return ptrValOr(o.VSCodeContext, true)
}

func (c *Config) RecordingByteLimit() int64 {
	const defaultLimit int64 = 12 << 20
	if c.Options == nil {
		return defaultLimit
	}
	return ptrValOr(c.Options.MaxRecordingBytes, defaultLimit)
}

// DefaultCommitDiffRunes is the staged diff budget, in runes, when neither
// the --max-diff-runes flag nor options.commit_diff_runes is set.
const DefaultCommitDiffRunes = 48000

// DefaultSubagentDepth is the effective subagent dispatch depth when
// Options.SubagentDepth is unset: a primary agent may dispatch a
// subagent or branch, and that dispatch may make one further dispatch
// of its own.
const DefaultSubagentDepth = 2

// SubagentMaxDepth returns how many levels of subagent nesting are
// permitted. A nil receiver or unset field means "not configured",
// which defaults to DefaultSubagentDepth.
func (o *Options) SubagentMaxDepth() int {
	if o == nil {
		return DefaultSubagentDepth
	}
	return ptrValOr(o.SubagentDepth, DefaultSubagentDepth)
}

// ValidateOptions checks Options constraints that would otherwise only
// surface as confusing runtime behavior. A negative SubagentDepth, for
// instance, makes SubagentMaxDepth return a negative bound, so
// coordinator.buildTools's depth < max comparison fails at every depth
// and silently disables delegation instead of erroring. The shell-config
// option builtin already rejects a negative value at the source; this
// runs after config merging so angela.json and workspace overrides get
// the same guarantee.
func (c *Config) ValidateOptions() error {
	if limit := c.RecordingByteLimit(); limit < 1 {
		return fmt.Errorf("options.max_recording_bytes must be positive, got %d", limit)
	}
	if c.Options != nil && c.Options.MaxParallelToolCalls < 0 {
		return fmt.Errorf("options.max_parallel_tool_calls must be non-negative, got %d", c.Options.MaxParallelToolCalls)
	}
	if c.Options != nil && c.Options.SubagentDepth != nil && *c.Options.SubagentDepth < 0 {
		return fmt.Errorf("options.subagent_depth must be non-negative, got %d", *c.Options.SubagentDepth)
	}
	if c.Options != nil && c.Options.CommitDiffRunes != nil && *c.Options.CommitDiffRunes < 1 {
		return fmt.Errorf("options.commit_diff_runes must be positive, got %d", *c.Options.CommitDiffRunes)
	}
	if c.Options != nil {
		if err := validateLanguageName("options.describe_language", c.Options.DescribeLanguage); err != nil {
			return err
		}
	}
	if _, err := c.ResolveTranslationPolicy(nil); err != nil {
		slog.Warn("Translation disabled", "error", err)
	}
	return nil
}

// NOTE: Reject typos even on providers that ignore the setting.
func (c *Config) ValidateProviders() error {
	if c.Providers == nil {
		return nil
	}
	for id, provider := range c.Providers.Seq2() {
		if !provider.Continuation.Valid() {
			return fmt.Errorf("provider %q: continuation %q must be http, websocket or off", id, provider.Continuation)
		}
		if !provider.Speed.Valid() {
			return fmt.Errorf("provider %q: speed %q must be auto, standard, fast, ultrafast or flex", id, provider.Speed)
		}
		if !provider.PromptCacheTTL.Valid() {
			return fmt.Errorf("provider %q: prompt_cache_ttl %q must be 5m or 1h", id, provider.PromptCacheTTL)
		}
		for _, model := range provider.Models {
			if !model.Continuation.Valid() {
				return fmt.Errorf("provider %q model %q: continuation %q must be http, websocket or off", id, model.ID, model.Continuation)
			}
			if !model.Speed.Valid() {
				return fmt.Errorf("provider %q model %q: speed %q must be auto, standard, fast, ultrafast or flex", id, model.ID, model.Speed)
			}
			if !model.PromptCacheTTL.Valid() {
				return fmt.Errorf("provider %q model %q: prompt_cache_ttl %q must be 5m or 1h", id, model.ID, model.PromptCacheTTL)
			}
		}
	}
	return nil
}

type MCPs map[string]MCPConfig

type MCP struct {
	Name string    `json:"name"`
	MCP  MCPConfig `json:"mcp"`
}

func (m MCPs) Sorted() []MCP {
	sorted := make([]MCP, 0, len(m))
	for k, v := range m {
		sorted = append(sorted, MCP{
			Name: k,
			MCP:  v,
		})
	}
	slices.SortFunc(sorted, func(a, b MCP) int {
		return strings.Compare(a.Name, b.Name)
	})
	return sorted
}

type LSPs map[string]LSPConfig

type LSP struct {
	Name string    `json:"name"`
	LSP  LSPConfig `json:"lsp"`
}

func (l LSPs) Sorted() []LSP {
	sorted := make([]LSP, 0, len(l))
	for k, v := range l {
		sorted = append(sorted, LSP{
			Name: k,
			LSP:  v,
		})
	}
	slices.SortFunc(sorted, func(a, b LSP) int {
		return strings.Compare(a.Name, b.Name)
	})
	return sorted
}

// ResolvedEnv returns m.Env with every value expanded through the
// given resolver. The returned slice is of the form "KEY=value" sorted
// by key so callers get deterministic output; the receiver's Env map is
// not mutated. On the first resolution failure it returns nil and an
// error that identifies the offending key; the inner resolver error is
// already sanitized by ResolveValue and is wrapped with %w so
// errors.Is/As continues to work. Callers are expected to surface it
// (for MCP, via StateError on the status card) rather than silently
// spawn the server with an empty credential.
//
// The resolver choice matters: pass the shell resolver so $VAR / $(cmd)
// expand, or IdentityResolver to forward the template verbatim.
func (m MCPConfig) ResolvedEnv(r VariableResolver) ([]string, error) {
	return resolveEnvs(m.Env, r)
}

// ResolvedArgs returns m.Args with every element expanded through the
// given resolver. A fresh slice is allocated; m.Args is never mutated.
// On the first resolution failure it returns nil and an error
// identifying the offending positional index; the inner resolver error
// is already sanitized by ResolveValue and is wrapped with %w so
// errors.Is/As continues to work.
//
// See ResolvedEnv for guidance on picking a resolver.
func (m MCPConfig) ResolvedArgs(r VariableResolver) ([]string, error) {
	if len(m.Args) == 0 {
		return nil, nil
	}
	out := make([]string, len(m.Args))
	for i, a := range m.Args {
		v, err := r.ResolveValue(a)
		if err != nil {
			return nil, fmt.Errorf("arg %d: %w", i, err)
		}
		out[i] = v
	}
	return out, nil
}

// ResolvedURL returns m.URL expanded through the given resolver. The
// receiver is not mutated. Errors from the resolver are already
// sanitized by ResolveValue and are wrapped with %w for errors.Is/As.
//
// URLs run through the same shell-expansion pipeline as the other
// fields, so a literal '$' (e.g. OData query strings containing
// $filter/$select) must be escaped as '\$' or '${DOLLAR:-$}' to avoid
// being interpreted as a variable reference. Same constraint already
// applies to command, args, env, and headers.
//
// See ResolvedEnv for guidance on picking a resolver.
func (m MCPConfig) ResolvedURL(r VariableResolver) (string, error) {
	if m.URL == "" {
		return "", nil
	}
	v, err := r.ResolveValue(m.URL)
	if err != nil {
		return "", fmt.Errorf("url: %w", err)
	}
	return v, nil
}

// ResolvedHeaders returns m.Headers with every value expanded through
// the given resolver. A fresh map is allocated; m.Headers is never
// mutated. On the first resolution failure it returns nil and an error
// identifying the offending header name; the inner resolver error is
// already sanitized by ResolveValue and is wrapped with %w so
// errors.Is/As continues to work.
//
// A header whose value resolves to the empty string (unset bare $VAR
// under lenient nounset, $(echo), or literal "") is omitted from the
// returned map — sending "X-Auth:" with an empty value is rejected by
// some providers and the user's intent in "optional, env-gated
// header" is clearly "absent when the var isn't set."
//
// See ResolvedEnv for guidance on picking a resolver.
func (m MCPConfig) ResolvedHeaders(r VariableResolver) (map[string]string, error) {
	if len(m.Headers) == 0 {
		return map[string]string{}, nil
	}
	out := make(map[string]string, len(m.Headers))
	// Sort keys so failures are reported deterministically when more
	// than one header would fail.
	keys := make([]string, 0, len(m.Headers))
	for k := range m.Headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v, err := r.ResolveValue(m.Headers[k])
		if err != nil {
			return nil, fmt.Errorf("header %s: %w", k, err)
		}
		if v == "" {
			continue
		}
		out[k] = v
	}
	return out, nil
}

// ResolvedArgs returns l.Args with every element expanded through the
// given resolver. A fresh slice is allocated; l.Args is never mutated.
// On the first resolution failure it returns nil and an error
// identifying the offending positional index; the inner resolver error
// is already sanitized by ResolveValue and is wrapped with %w so
// errors.Is/As continues to work.
//
// Empty resolved values are kept (a deliberate "empty positional arg"
// like --flag "" is sometimes valid), matching MCPConfig.ResolvedArgs.
//
// The resolver choice matters: pass the shell resolver so $VAR / $(cmd)
// expand, or IdentityResolver to forward the template verbatim.
func (l LSPConfig) ResolvedArgs(r VariableResolver) ([]string, error) {
	if len(l.Args) == 0 {
		return nil, nil
	}
	out := make([]string, len(l.Args))
	for i, a := range l.Args {
		v, err := r.ResolveValue(a)
		if err != nil {
			return nil, fmt.Errorf("arg %d: %w", i, err)
		}
		out[i] = v
	}
	return out, nil
}

// ResolvedEnv returns l.Env with every value expanded through the
// given resolver. A fresh map is allocated; l.Env is never mutated.
// On the first resolution failure it returns nil and an error that
// identifies the offending key; the inner resolver error is already
// sanitized by ResolveValue and is wrapped with %w so errors.Is/As
// continues to work.
//
// Empty resolved values are kept ("FOO=" is a legitimate request;
// opt out via ${VAR:+...}), matching MCPConfig.ResolvedEnv.
//
// Shape note: this returns map[string]string rather than the []string
// shape MCPConfig.ResolvedEnv uses because the consumer
// (powernap.ClientConfig.Environment in internal/lsp/client.go) takes
// a map directly — returning a []string here would only force a
// round-trip back to a map at the call site.
//
// See ResolvedArgs for guidance on picking a resolver.
func (l LSPConfig) ResolvedEnv(r VariableResolver) (map[string]string, error) {
	if len(l.Env) == 0 {
		return map[string]string{}, nil
	}
	out := make(map[string]string, len(l.Env))
	// Sort keys so failures are reported deterministically when more
	// than one value would fail.
	keys := make([]string, 0, len(l.Env))
	for k := range l.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v, err := r.ResolveValue(l.Env[k])
		if err != nil {
			return nil, fmt.Errorf("env %q: %w", k, err)
		}
		out[k] = v
	}
	return out, nil
}

type Agent struct {
	ID          string `json:"id,omitempty" jsonschema:"description=Unique identifier for the agent"`
	Name        string `json:"name,omitempty" jsonschema:"description=Human-readable display name"`
	Description string `json:"description,omitempty" jsonschema:"description=What this agent does"`

	// Disabled uses a pointer so a markdown-layer "disabled: true" can
	// be explicitly re-enabled by a higher-priority layer's
	// "disabled: false", instead of false being indistinguishable
	// from unset.
	Disabled *bool `json:"disabled,omitempty" jsonschema:"description=Whether this agent is disabled"`

	// Hidden keeps an agent out of the agent tool's dispatch list and
	// out of UI completion, while leaving it resolvable by ID. It is a
	// pointer for the same reason as Disabled: so a user can un-hide a
	// built-in hidden agent with an explicit "hidden: false".
	//
	// Hidden is orthogonal to Mode: whether an agent is internal has
	// nothing to do with whether it is primary or a subagent.
	Hidden *bool `json:"hidden,omitempty" jsonschema:"description=Keep this agent out of the agent tool's dispatch list and UI completion"`

	// Mode controls how the agent can be used. Primary agents are
	// top-level; subagents are launched via the agent tool; a branch is
	// dispatched like a subagent but forks the caller's transcript and
	// hands the conversation to the user; compact only ever summarizes
	// another agent's session and is never dispatched or driven
	// directly.
	Mode AgentMode `json:"mode,omitempty" jsonschema:"description=Agent mode: primary or subagent or branch or compact,enum=primary,enum=subagent,enum=branch,enum=compact"`

	Model ModelSelection `json:"model,omitzero" jsonschema:"description=Reference a named slot or inherit from the dispatcher. A variant alone keeps the current source."`

	// MaxTokens caps the agent's output tokens. Zero means the model
	// default applies.
	MaxTokens *int64 `json:"max_tokens,omitempty" jsonschema:"description=Cap on the agent's output tokens; zero means the model default"`

	Prompt AgentPrompt `json:"prompt,omitzero" jsonschema:"description=Replace or append to the system prompt (Go template). A string replaces it."`

	// Temperature overrides the model's default sampling temperature.
	Temperature *float64 `json:"temperature,omitempty" jsonschema:"description=Sampling temperature override,minimum=0,maximum=1"`

	// AllowedTools controls which tools this layer grants. A nil
	// value means this layer did not mention allowed_tools (the
	// merge keeps whatever a lower-priority layer set); a non-nil
	// value is self-describing via its Kind: ToolSetAll grants every
	// tool, ToolSetInherited takes the coder's resolved set, and
	// ToolSetScope grants only Tools. ResolveAgents' output is always
	// non-nil with Kind == ToolSetScope: a fully materialized
	// whitelist with every deny list already applied.
	AllowedTools *AllowedToolSet `json:"allowed_tools,omitempty" jsonschema:"description=Tools available to this agent: an array of names\\, \"all\"\\, or \"inherited\""`

	// NOTE: A nil slice inherits the lower layer's list. An empty one clears it.
	DisabledTools []string `json:"disabled_tools,omitzero" jsonschema:"description=Tools to remove from the allowed set"`

	// AllowedMCP controls which MCP servers and tools are available,
	// with the same tri-state semantics as AllowedTools. nil means
	// this layer did not mention allowed_mcp.
	AllowedMCP *AllowedMCPSet `json:"allowed_mcp,omitempty" jsonschema:"description=MCP servers available to this agent: an object of server names\\, \"all\"\\, or \"inherited\""`

	// ContextPaths overrides the context paths for this agent.
	ContextPaths []string `json:"context_paths,omitempty" jsonschema:"description=Context file paths for this agent"`

	// AllowedAgents restricts which agent IDs this agent may dispatch
	// through the agent tool, with the same tri-state shape as
	// AllowedTools. nil means this layer did not mention the field; a
	// resolved nil or ToolSetAll means every dispatchable agent is
	// available, matching the behavior before this field existed; and
	// ToolSetScope grants only its Agents, where an empty list means
	// none are, which is equivalent to dropping the agent tool
	// entirely.
	AllowedAgents *AllowedAgentSet `json:"allowed_agents,omitempty" jsonschema:"description=Agent IDs this agent may dispatch through the agent tool: an array of agent IDs\\, or \"all\". Unset means every dispatchable agent is available."`

	// CompactAgent names the compact-mode agent that summarizes
	// sessions this agent drives. Empty, an unknown ID, or an ID that
	// does not resolve to a compact-mode agent all fall back to the
	// built-in "compact" agent.
	CompactAgent string `json:"compact_agent,omitempty" jsonschema:"description=ID of the compact-mode agent used to summarize this agent's sessions; unset or invalid falls back to the built-in compact agent"`

	// AllowYoloMerge controls whether yolo mode may auto-approve the
	// merge tool for this agent. Nil and true both allow it (the
	// workspace-wide --yolo-merge flag still has to be on); false
	// means merge always prompts regardless of yolo state.
	AllowYoloMerge *bool `json:"allow_yolo_merge,omitempty" jsonschema:"description=Whether yolo mode may auto-approve merges for this agent; default true"`
}

// IsHidden reports whether the agent should stay out of dispatch lists
// and UI completion. Unset means visible.
func (a Agent) IsHidden() bool {
	return a.Hidden != nil && *a.Hidden
}

// SwitchableAgents returns the agents a session can run on, sorted by ID
// so the list is stable across calls. Hidden agents back Angela's own
// internal calls and subagents are delegation targets; neither drives a
// session.
func SwitchableAgents(cfg *Config) []Agent {
	var agents []Agent
	for _, agentCfg := range cfg.Agents {
		if agentCfg.Mode != AgentModePrimary || agentCfg.IsHidden() {
			continue
		}
		agents = append(agents, agentCfg)
	}
	slices.SortFunc(agents, func(a, b Agent) int { return cmp.Compare(a.ID, b.ID) })
	return agents
}

// YoloMergeAllowed reports whether yolo mode may auto-approve the
// merge tool for this agent. Nil and true both allow it.
func (a Agent) YoloMergeAllowed() bool {
	return a.AllowYoloMerge == nil || *a.AllowYoloMerge
}

type Tools struct {
	Ls        ToolLs        `json:"ls,omitzero"`
	Grep      ToolGrep      `json:"grep,omitzero"`
	Glob      ToolGlob      `json:"glob,omitzero"`
	Read      ToolRead      `json:"read,omitzero"`
	Image     ToolImage     `json:"image,omitzero"`
	WebSearch ToolWebSearch `json:"web_search,omitzero"`
	WebFetch  ToolWebFetch  `json:"web_fetch,omitzero"`
}

type ToolLs struct {
	MaxDepth *int `json:"max_depth,omitempty" jsonschema:"description=Maximum depth for the ls tool,default=0,example=10"`
	MaxItems *int `json:"max_items,omitempty" jsonschema:"description=Maximum number of items to return for the ls tool,default=1000,example=100"`
}

// Limits returns the user-defined max-depth and max-items, or their defaults.
func (t ToolLs) Limits() (depth, items int) {
	return ptrValOr(t.MaxDepth, 0), ptrValOr(t.MaxItems, 0)
}

type ToolGrep struct {
	Timeout *time.Duration `json:"timeout,omitempty" jsonschema:"description=Timeout for the grep tool call,default=5s,example=10s"`
}

// GetTimeout returns the user-defined timeout or the default.
func (t ToolGrep) GetTimeout() time.Duration {
	return ptrValOr(t.Timeout, 5*time.Second)
}

type ToolGlob struct {
	Timeout *time.Duration `json:"timeout,omitempty" jsonschema:"description=Timeout for the glob tool call,default=30s,example=10s"`
}

// GetTimeout returns the user-defined timeout or the default.
func (t ToolGlob) GetTimeout() time.Duration {
	return ptrValOr(t.Timeout, 30*time.Second)
}

// DefaultMaxImageSize is the largest image file, in bytes, the read tool
// accepts when tools.read.max_image_size is unset.
const DefaultMaxImageSize = 200 * 1024

type ToolRead struct {
	MaxImageSize *int `json:"max_image_size,omitempty" jsonschema:"description=Maximum size in bytes of an image file the read tool will return,default=204800,example=1048576"`
}

// GetMaxImageSize returns the user-defined image size limit or the default.
func (t ToolRead) GetMaxImageSize() int {
	return ptrValOr(t.MaxImageSize, DefaultMaxImageSize)
}

type ToolImage struct {
	Timeout *time.Duration `json:"timeout,omitempty" jsonschema:"description=Timeout for an ImageGenerate/ImageEdit tool call. Image generation is slow and can legitimately take several minutes\\, so the default is generous.,default=10m,example=15m"`
}

// GetTimeout returns the user-defined timeout or the default.
func (t ToolImage) GetTimeout() time.Duration {
	return ptrValOr(t.Timeout, 10*time.Minute)
}

// ToolWebSearch configures the WebSearch/MultiSearch tools' engine
// router: which engine to try first, the fallback chain's total time
// budget, and credentials for engines that use one.
type ToolWebSearch struct {
	// Engine is the id tried first; the rest of the built-in engines
	// (in a fixed order) serve as fallback.
	Engine *string `json:"engine,omitempty" jsonschema:"description=Preferred web search engine id tried first before falling back through the rest,default=bing,example=tavily"`
	// Timeout bounds the fallback chain's total wall-clock time across
	// every engine attempted for one search.
	Timeout *time.Duration `json:"timeout,omitempty" jsonschema:"description=Total time budget for the web search fallback chain across all engines tried,default=30s,example=45s"`
	// APIKeys maps an engine id to its credential. Values support $VAR
	// shell-style expansion; engines with a keyless mode work without
	// an entry here.
	APIKeys map[string]string `json:"api_keys,omitempty" jsonschema:"description=Per-engine API keys keyed by engine id\\, supporting $VAR expansion"`
	// BingMarket is the market/locale Bing search results are scoped to.
	BingMarket string `json:"bing_market,omitempty" jsonschema:"description=Market/locale for Bing search results,default=en-US,example=en-GB"`
	// SearxngInstances overrides the built-in list of public SearXNG
	// instances tried in order.
	SearxngInstances []string          `json:"searxng_instances,omitempty" jsonschema:"description=Self-hosted or public SearXNG instance URLs tried in order"`
	BaseURLs         map[string]string `json:"base_urls,omitempty" jsonschema:"description=Per-engine API base URL overrides keyed by engine id (deepseek\\, exa\\, tavily\\, anysearch\\, firecrawl). Only the system and global config may set it; project and workspace values are ignored. Each value is an absolute http or https URL with an optional path prefix\\, or a single $VAR or ${VAR} reference read from the environment Angela started with. A URL may not carry credentials\\, a query or a fragment."`

	// NOTE: Keep expanded addresses out of config writes.
	resolvedBaseURLs map[string]string
}

// GetEngine returns the user-defined preferred engine id or the default.
func (t ToolWebSearch) GetEngine() string {
	return ptrValOr(t.Engine, "bing")
}

// GetTimeout returns the user-defined fallback chain timeout or the default.
func (t ToolWebSearch) GetTimeout() time.Duration {
	return ptrValOr(t.Timeout, 30*time.Second)
}

type ToolWebFetch struct {
	Engine  *string `json:"engine,omitempty" jsonschema:"description=Web fetch engine. Only the system and global config may set it\\, and project and workspace values are ignored.,enum=direct,enum=deepseek,default=direct"`
	BaseURL *string `json:"base_url,omitempty" jsonschema:"description=DeepSeek fetch API base URL override: an absolute http or https URL with an optional path prefix\\, or a single $VAR or ${VAR} reference read from the environment Angela started with. Unset uses the official URL; an empty or invalid value is an error. A URL may not carry credentials\\, a query or a fragment."`
	APIKey  *string `json:"api_key,omitempty" jsonschema:"description=DeepSeek fetch API key\\, supporting $VAR expansion from the environment Angela started with. When unset\\, DEEPSEEK_FETCH_API_KEY is used."`

	// NOTE: Keep expanded values out of config writes.
	resolvedBaseURL string
	resolvedAPIKey  string
}

func (t ToolWebFetch) GetEngine() string {
	return ptrValOr(t.Engine, "direct")
}

// NOTE: Only an omitted base URL selects the official service.
func (t ToolWebFetch) DeepSeek() (baseURL, apiKey string, enabled bool) {
	if t.GetEngine() != "deepseek" {
		return "", "", false
	}
	return t.resolvedBaseURL, t.resolvedAPIKey, true
}

// HookConfig defines a user-configured shell command that fires on a hook
// event (e.g. PreToolUse). This is a pure-data struct: matcher compilation
// is owned by hooks.Runner so a JSON round-trip, merge, or reload can't
// silently drop compiled state.
//
// Experimental: no compatibility guarantee. The format and supported
// events may change or be removed in a future release.
type HookConfig struct {
	// Friendly display name shown in the TUI. Falls back to Command when empty.
	Name string `json:"name,omitempty" jsonschema:"description=Friendly display name shown in the TUI for this hook"`
	// Regex pattern tested against the tool name. Empty means match all.
	Matcher string `json:"matcher,omitempty" jsonschema:"description=Regex pattern tested against the tool name. Empty means match all tools."`
	// Shell command to execute.
	Command string `json:"command" jsonschema:"required,description=Shell command to execute when the hook fires"`
	// Timeout in seconds. Default 30.
	Timeout int `json:"timeout,omitempty" jsonschema:"description=Timeout in seconds for the hook command,default=30"`
}

// DisplayName returns the hook name for display purposes. It returns Name
// when set, otherwise falls back to Command.
func (h *HookConfig) DisplayName() string {
	if h.Name != "" {
		return h.Name
	}
	return h.Command
}

// TimeoutDuration returns the hook timeout as a time.Duration, defaulting
// to 30s.
func (h *HookConfig) TimeoutDuration() time.Duration {
	if h.Timeout <= 0 {
		return 30 * time.Second
	}
	return time.Duration(h.Timeout) * time.Second
}

// Config holds the configuration for angela.
type Config struct {
	Schema string `json:"$schema,omitempty"`

	// Named model configurations. "main" and "chore" ship as seeds;
	// any other name may be defined and referenced by an agent.
	Slots map[SlotName]SlotDefinition `json:"slots,omitempty" jsonschema:"description=Named model configurations,example={\"main\":{\"model\":\"gpt-4o\",\"provider\":\"openai\"}}"`

	// Recently used models. Loaded from and persisted to a sidecar file
	// next to the scope's config file (see recent_models.go) rather than
	// this struct's own JSON encoding, so auto-recorded picks never
	// touch the hand-edited config.
	RecentModels map[SlotName][]SelectedModel `json:"recent_models,omitempty" jsonschema:"-"`

	copilotOAuthBaseURL string
	providerSetup       map[string]ProviderSetup
	providerEnv         env.Env
	expander            Expander
	agentFiles          map[string]Agent

	// The providers that are configured
	Providers *csync.Map[string, ProviderConfig] `json:"providers,omitempty" jsonschema:"description=AI provider configurations"`

	MCP MCPs `json:"mcp,omitempty" jsonschema:"description=Model Context Protocol server configurations"`

	LSP LSPs `json:"lsp,omitempty" jsonschema:"description=Language Server Protocol configurations"`

	Options *Options `json:"options,omitempty" jsonschema:"description=General application options"`

	Permissions *Permissions `json:"permissions,omitempty" jsonschema:"description=Permission settings for tool usage"`

	Yolo        bool     `json:"yolo,omitempty" jsonschema:"description=Start in yolo mode and skip permission prompts (system and global config only). Override with --yolo=false."`
	Sandbox     bool     `json:"sandbox,omitempty" jsonschema:"description=Enable OS-level sandboxing at startup on commands that support --sandbox (system and global config only). Override with --sandbox=false."`
	SandboxDeny []string `json:"sandbox_deny,omitempty" jsonschema:"description=Literal files or directories to deny when sandboxing is enabled (system and global config only). Paths accumulate across trusted layers and repeated --sandbox-deny flags."`

	Tools Tools `json:"tools,omitzero" jsonschema:"description=Tool configurations"`

	Hooks map[string][]HookConfig `json:"hooks,omitempty" jsonschema:"description=Experimental: user-defined shell commands that fire on hook events (e.g. PreToolUse). No compatibility guarantee; may change or be removed."`

	// Env is a map of environment variables set on startup.
	Env map[string]string `json:"env,omitempty" jsonschema:"description=Environment variables to set on startup"`

	// AgentConfigs holds user-defined agent overrides and custom agents.
	// These are merged over built-in defaults during SetupAgents().
	AgentConfigs map[string]Agent `json:"agents,omitempty" jsonschema:"description=Agent configurations and overrides"`

	// Agents is the resolved agent map (built-in + markdown + config).
	// Not serialized; rebuilt by SetupAgents() on every load.
	Agents map[string]Agent `json:"-"`
}

// cloneForWrite returns a copy of c that the store's typed field mutators
// may modify without racing readers of the currently published Config.
//
// Reads of a published Config take no lock beyond the pointer load, so a
// mutator must never write through the live pointer. Instead it clones,
// mutates the clone, and atomically swaps it in. The clone gives fresh
// copies of every field a typed mutator touches in place — Models,
// RecentModels, MCP, and Options (including TUI and Translation). Providers
// is a *csync.Map (internally synchronized) and is shared by reference;
// the remaining fields are immutable after load from the mutators'
// standpoint and are likewise shared.
func (c *Config) cloneForWrite() *Config {
	nc := *c
	if c.Slots != nil {
		nc.Slots = make(map[SlotName]SlotDefinition, len(c.Slots))
		for name, slot := range c.Slots {
			nc.Slots[name] = slot.clone()
		}
	}
	nc.RecentModels = maps.Clone(c.RecentModels)
	nc.MCP = maps.Clone(c.MCP)
	if c.Options != nil {
		opts := *c.Options
		opts.Translation = clonePtr(c.Options.Translation)
		if c.Options.TUI != nil {
			tui := *c.Options.TUI
			opts.TUI = &tui
		}
		nc.Options = &opts
	}
	return &nc
}

// ensureTUI returns c.Options.TUI, allocating Options and TUI as needed so
// callers can assign TUI fields without nil checks.
func (c *Config) ensureTUI() *TUIOptions {
	if c.Options == nil {
		c.Options = &Options{}
	}
	if c.Options.TUI == nil {
		c.Options.TUI = &TUIOptions{}
	}
	return c.Options.TUI
}

// NOTE: Setup needs the endpoint even if discovery or key lookup failed.
type ProviderSetup struct {
	BaseURL       string
	LocalEndpoint bool
	LocalKey      bool
	systemURL     string
	globalHeaders bool
	HasKey        bool
	Reserved      bool
}

func (c *Config) ProviderSetup(id string) ProviderSetup {
	setup := c.providerSetup[id]
	if p, ok := c.Providers.Get(id); ok {
		setup.Reserved = true
		if c.providerSetup == nil {
			setup.BaseURL = p.BaseURL
		}
	}
	return setup
}

// NOTE: Login-only entries support authentication but not model selection.
func (p *ProviderConfig) IsLoginOnly() bool {
	return p.loginOnly
}

// NOTE: Decision-only providers have no chat models, so they are never
// chat provider candidates.
func (c *Config) EnabledProviders() []ProviderConfig {
	var enabled []ProviderConfig
	for p := range c.Providers.Seq() {
		if !p.Disable && !p.loginOnly && !p.IsDecisionOnly() {
			enabled = append(enabled, p)
		}
	}
	return enabled
}

// IsConfigured  return true if at least one provider is configured
func (c *Config) IsConfigured() bool {
	return len(c.EnabledProviders()) > 0
}

func (c *Config) GetModel(provider, model string) *ProviderModel {
	if providerConfig, ok := c.Providers.Get(provider); ok {
		for _, m := range providerConfig.Models {
			if m.ID == model {
				return &m
			}
		}
	}
	return nil
}

// IsModelAvailable returns true if the provider is enabled and the model
// exists in its catalog. Unlike GetModel, it rejects disabled providers.
func (c *Config) IsModelAvailable(provider, model string) bool {
	providerConfig, ok := c.Providers.Get(provider)
	if !ok || providerConfig.Disable {
		return false
	}
	for _, m := range providerConfig.Models {
		if m.ID == model {
			return true
		}
	}
	return false
}

func (c *Config) GetProviderForSlot(slot SlotName) *ProviderConfig {
	model, ok := c.ModelForSlot(slot)
	if !ok {
		return nil
	}
	if providerConfig, ok := c.Providers.Get(model.Provider); ok {
		return &providerConfig
	}
	return nil
}

func (c *Config) GetModelForSlot(slot SlotName) *ProviderModel {
	model, ok := c.ModelForSlot(slot)
	if !ok {
		return nil
	}
	return c.GetModel(model.Provider, model.Model)
}

const maxRecentModelsPerType = 5

func allToolNames() []string {
	return []string{
		toolnames.Agent,
		toolnames.Bash,
		toolnames.Git,
		toolnames.AngelaInfo,
		toolnames.AngelaLogs,
		toolnames.AngelaReload,
		toolnames.JobOutput,
		toolnames.JobKill,
		toolnames.Download,
		toolnames.Edit,
		toolnames.MultiEdit,
		toolnames.LSPDiagnostics,
		toolnames.LSPReferences,
		toolnames.LSPRestart,
		toolnames.LSPSymbols,
		toolnames.LSPDefinition,
		toolnames.LSPCallHierarchy,
		toolnames.LSPRename,
		toolnames.LSPReplaceSymbol,
		toolnames.Fetch,
		toolnames.WebFetch,
		toolnames.WebSearch,
		toolnames.MultiSearch,
		toolnames.Glob,
		toolnames.Grep,
		toolnames.LS,
		toolnames.Question,
		toolnames.Sourcegraph,
		toolnames.ImageGenerate,
		toolnames.ImageEdit,
		toolnames.Todos,
		toolnames.Read,
		toolnames.Write,
		toolnames.ListMCPResources,
		toolnames.ReadMCPResource,
	}
}

func resolveAllowedTools(allTools []string, disabledTools []string) []string {
	if disabledTools == nil {
		return allTools
	}
	// filter out disabled tools (exclude mode)
	return filterSlice(allTools, disabledTools, false)
}

func filterSlice(data []string, mask []string, include bool) []string {
	var filtered []string
	for _, s := range data {
		// if include is true, we include items that ARE in the mask
		// if include is false, we include items that are NOT in the mask
		if include == slices.Contains(mask, s) {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

func exploreToolNames() []string {
	return []string{
		toolnames.Fetch, toolnames.AngelaInfo,
		toolnames.Glob, toolnames.Grep, toolnames.LS,
		toolnames.LSPCallHierarchy, toolnames.LSPDefinition, toolnames.LSPSymbols,
		toolnames.Sourcegraph, toolnames.Read, toolnames.Git,
	}
}

// NOTE: branchToolNames lists what every built-in branch gets: explore's
// read-only set, widened with the LSP lookups a design decision leans on, plus
// the two tools that make it a branch rather than a subagent — delegation, so
// it can buy breadth without reading everything itself, and a way to ask the
// user.
func branchToolNames() []string {
	return []string{
		toolnames.Agent, toolnames.Fetch, toolnames.AngelaInfo,
		toolnames.Glob, toolnames.Grep, toolnames.LS,
		toolnames.LSPCallHierarchy, toolnames.LSPDefinition, toolnames.LSPDiagnostics,
		toolnames.LSPReferences, toolnames.LSPSymbols,
		toolnames.Question, toolnames.Sourcegraph, toolnames.Read,
	}
}

// NOTE: planToolNames is the set plan and co-design get: the branch set plus the
// read-only Git tool, so they can read history without holding a shell. With no
// Bash they cannot write by construction, not only by a rule in their prompts.
func planToolNames() []string {
	return append(branchToolNames(), toolnames.Git)
}

// NOTE: deepResearchToolNames adds Bash and its job tools to the branch set. A
// root cause is a claim about what is already true, and reproducing a failure
// or running the one test that separates two hypotheses needs a shell. Nothing
// here edits, but every command goes through the normal permission checks.
func deepResearchToolNames() []string {
	return append(branchToolNames(), toolnames.Bash, toolnames.JobOutput, toolnames.JobKill)
}

// webFetchToolNames lists the tools the web-fetch sub-agent gets: raw
// fetch alongside the AI-driven web_fetch/web_search pair, plus enough
// code-search tools to follow a link or grep a page it saved to disk.
func webFetchToolNames() []string {
	return []string{
		toolnames.Fetch, toolnames.WebFetch, toolnames.WebSearch, toolnames.MultiSearch,
		toolnames.Glob, toolnames.Grep, toolnames.Read, toolnames.Sourcegraph,
	}
}

// warnUnknownTools logs a warning for any name in names that isn't a
// known built-in tool, catching typos in an agent's allowed_tools or
// disabled_tools without rejecting the config: an unrecognized name
// is inert, it just never matches a real tool in buildTools.
func warnUnknownTools(agentID, field string, names []string) {
	all := allToolNames()
	for _, name := range names {
		if !slices.Contains(all, name) {
			slog.Warn("Agent references an unknown tool name", "agent", agentID, "field", field, "tool", name)
		}
	}
}

// warnUnknownAgents logs a warning for any ID in allowed that isn't a
// known agent, catching a typo in allowed_agents without rejecting the
// config: an unrecognized ID is inert, it just can never be dispatched —
// but silently, since the agent tool only reports the IDs it does
// recognize.
func warnUnknownAgents(agentID string, allowed *AllowedAgentSet, known map[string]Agent) {
	if allowed == nil {
		return
	}
	for _, id := range allowed.Agents {
		if _, ok := known[id]; !ok {
			slog.Warn("Agent references an unknown agent id", "agent", agentID, "field", "allowed_agents", "id", id)
		}
	}
}

// warnUnknownCompactAgent logs a warning when compactAgent is set but
// either names an agent that doesn't exist, names one that isn't
// compact-mode, or is set on a compact-mode agent itself — a compact
// agent never drives a session, so it has nothing of its own to
// summarize. None of these reject the config: CompactAgentIDFor falls
// back to the built-in compact agent in every case, so this only
// surfaces what would otherwise be a silent typo.
func warnUnknownCompactAgent(agentID string, mode AgentMode, compactAgent string, known map[string]Agent) {
	if compactAgent == "" {
		return
	}
	if mode == AgentModeCompact {
		slog.Warn("A compact agent cannot itself use compact_agent; falling back to the built-in compact agent",
			"agent", agentID, "field", "compact_agent", "id", compactAgent)
		return
	}
	target, ok := known[compactAgent]
	if !ok {
		slog.Warn("Agent references an unknown compact_agent id; falling back to the built-in compact agent",
			"agent", agentID, "field", "compact_agent", "id", compactAgent)
		return
	}
	if target.Mode != AgentModeCompact {
		slog.Warn("Agent's compact_agent does not resolve to a compact-mode agent; falling back to the built-in compact agent",
			"agent", agentID, "field", "compact_agent", "id", compactAgent)
	}
}

// builtinAgents returns the default agent definitions. The base tool set
// has already had the global DisabledTools removed.
func builtinAgents(base []string, contextPaths []string) map[string]Agent {
	return map[string]Agent{
		AgentCoder: {
			ID:   AgentCoder,
			Name: "Coder",
			// Coder is the inheritance root, so both of its sets must
			// be explicit rather than inherited.
			Description:  "Angela's default agent — writes and edits code, runs commands, and delegates the rest.",
			Mode:         AgentModePrimary,
			Model:        ModelSelection{Slot: SlotMain},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetAll},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetAll},
			// NOTE: Git stays with explore; coder's bash runs read-only git.
			DisabledTools: []string{toolnames.Git},
		},
		AgentExplore: {
			ID:           AgentExplore,
			Name:         "Explore",
			Description:  "Fast read-only codebase scout — it locates and reports code, never reviews or judges it. Use it proactively, without waiting to be asked, whenever answering would mean searching or reading across several files: finding files by pattern, locating a symbol, definition or its callers, tracing a flow across modules, mapping the conventions a package follows, or answering a git-history question (who changed a line, when, and what the diff was) with its read-only git tool. Delegating keeps the conclusion in your context instead of the file dumps. Not for a single-fact lookup in a file you can already name, and not for judgment calls — what to build belongs to plan, a root cause that resists investigation to deep_research. It reads excerpts rather than whole files, so state the breadth you need: \"quick\" for one targeted lookup, \"medium\" for moderate exploration, \"very thorough\" for multiple locations and naming conventions.",
			Mode:         AgentModeSubagent,
			Model:        ModelSelection{Slot: SlotChore},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: filterSlice(base, exploreToolNames(), true)},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentGeneral: {
			ID:           AgentGeneral,
			Name:         "General",
			Description:  "General-purpose agent that carries a whole task through and reports back — it inherits the coder's tools, so it can search, analyze, run commands, and edit. Reserve it for work that is independent and can run in parallel with other work, such as several unrelated tracks dispatched as concurrent calls. Brief it completely — it starts with no memory of this conversation and cannot come back to ask what you meant.",
			Mode:         AgentModeSubagent,
			Model:        ModelSelection{Slot: SlotMain},
			ContextPaths: contextPaths,
			// General mirrors whatever the coder may use, so tightening
			// the coder tightens it too.
			AllowedTools:  &AllowedToolSet{Kind: ToolSetInherited},
			AllowedMCP:    &AllowedMCPSet{Kind: ToolSetInherited},
			DisabledTools: []string{toolnames.Todos},
		},
		AgentDeepResearch: {
			ID:          AgentDeepResearch,
			Name:        "DeepResearch",
			Description: "Forks this conversation into a branch for a problem that resists ordinary investigation, and hands back a reasoned conclusion. Use it proactively, without waiting to be asked, for a bug whose symptoms contradict the code you read, a fix that failed for reasons you cannot explain, an intermittent or timing-dependent failure, or an architectural choice that is hard to reverse and that you cannot decide with confidence. It reads, runs commands, and argues the question through with the user, but never edits — the finding is the product. Prefer plan when the question is what to build rather than what is true.",
			Mode:        AgentModeBranch,
			Model:       ModelSelection{Slot: SlotMain},
			// A root cause is only credible against the conventions the
			// code was written under, so it reads the same context files
			// the coder does.
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: filterSlice(base, deepResearchToolNames(), true)},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
			// A root cause is a finding, not a plan, so deep-research is
			// limited to reading the code rather than being able to reach
			// for plan or dispatch itself again through general.
			AllowedAgents: &AllowedAgentSet{Kind: ToolSetScope, Agents: []string{AgentExplore, AgentWebFetch}},
		},
		AgentPlan: {
			ID:          AgentPlan,
			Name:        "Plan",
			Description: "Forks this conversation into a branch where the user settles an implementation approach with you, then hands back a step-by-step plan to execute. Use it when the user explicitly asks for an implementation plan or when substantial design tradeoffs need discussion with the user before coding. Otherwise, skip planning for routine fixes, even if they need investigation. If a single clarification would settle the scope, use `Question` instead. It never edits files and has no shell; it can read git history through a read-only git tool.",
			Mode:        AgentModeBranch,
			Model:       ModelSelection{Slot: SlotMain},
			// The proposal is only worth as much as the conventions it
			// respects, so plan reads the project's context files the
			// same way the coder that executes it does.
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: filterSlice(base, planToolNames(), true)},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
			// A plan is a proposal to settle with the user, not a
			// license to hand the decision off again, so plan can only
			// delegate the read-only legwork behind it.
			AllowedAgents: &AllowedAgentSet{Kind: ToolSetScope, Agents: []string{AgentExplore, AgentWebFetch}},
		},
		AgentCoDesign: {
			ID:           AgentCoDesign,
			Name:         "Co-design",
			Description:  "Forks this conversation into a branch where you and the user design a whole solution together: it aligns on the problem and what makes it hard, verifies the user's direction against the code or proposes directions that are verified feasible, says plainly when no direction can solve the problem, refines the chosen direction into mechanisms, then designs each the way an engineer's design document does — why it works, the data it keeps, its rules, how its parts interact on the normal and failure paths, and the edge cases it handles. It transcribes the user's decisions, drafts sections when asked, suggests its own, and checks the design against the repository; every piece of the design enters only once the user has seen it and accepted it, or seen it follow from a decision they accepted, while how the code realizes it is left to the plans. It hands back a design document — background, design by mechanism with a worked example, trade-offs, risks and preconditions, follow-up work — not an implementation plan. The user exports it and splits it into plans, so do not start implementing it when it comes back: relay a short summary, mention that the Export Report command saves it to a file, and wait for the user to choose what to plan or build first. Anything you later plan or build from it keeps its design, as the contract at its end says. Unlike plan, which works out an implementation approach for the user to settle, co-design builds a solution's design with the user: use it when the user wants to understand and shape a design, not just sign one off. Do not fork it on your own initiative. Dispatch it only when the user asks to co-design or work out a design with you, and do not fork plan alongside it. Keep the dispatch prompt to the problem the user wants solved. It is read-only.",
			Mode:         AgentModeBranch,
			Model:        ModelSelection{Slot: SlotMain},
			ContextPaths: contextPaths,
			// NOTE: Co-design shares plan's set: read-only, with the Git tool and no shell.
			AllowedTools:  &AllowedToolSet{Kind: ToolSetScope, Tools: filterSlice(base, planToolNames(), true)},
			AllowedMCP:    &AllowedMCPSet{Kind: ToolSetScope},
			AllowedAgents: &AllowedAgentSet{Kind: ToolSetScope, Agents: []string{AgentExplore, AgentWebFetch}},
		},
		AgentWebFetch: {
			ID:           AgentWebFetch,
			Name:         "WebFetch",
			Description:  "Fetches and reads web pages, or searches the web, then answers a question about what it found — the pages never enter your context, only its report. Put the full URL(s) in the prompt together with the question itself: a summary is a task, so ask it for the summary rather than for the page to summarize yourself. Use it instead of the fetch tool whenever the answer needs extraction, summarization, or following links across several pages. It WILL FAIL on authenticated or private URLs (Google Docs, Confluence, Jira, private repositories) — use `gh` or an authenticated MCP tool for those.",
			Mode:         AgentModeSubagent,
			Model:        ModelSelection{Slot: SlotChore},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: filterSlice(base, webFetchToolNames(), true)},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},

		// Internal agents. Each backs one of Angela's own auxiliary LLM
		// calls; all are hidden and toolless.
		AgentTitle: {
			ID:           AgentTitle,
			Name:         "Title",
			Description:  "Names a session from its first user prompt.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotChore},
			MaxTokens:    new(int64(40)),
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentCompact: {
			ID:          AgentCompact,
			Name:        "Compact",
			Description: "Summarizes a conversation so work can continue in a fresh context.",
			Mode:        AgentModeCompact,
			Hidden:      new(true),
			// Compaction follows the host's model so the summary request
			// can reuse the prompt cache the conversation already wrote.
			Model:        ModelSelection{Inherited: true},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentGenerateAgent: {
			ID:           AgentGenerateAgent,
			Name:         "Generate Agent",
			Description:  "Writes a new agent definition from a description.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotMain},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentInitialize: {
			ID:          AgentInitialize,
			Name:        "Initialize",
			Description: "Writes the project's initial context file.",
			Mode:        AgentModeSubagent,
			Hidden:      new(true),
			// Model is deliberately unset: initialize never makes an LLM
			// call of its own. Its rendered prompt is injected into an
			// ordinary session and runs on whatever agent is primary.
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentCommit: {
			ID:           AgentCommit,
			Name:         "Commit",
			Description:  "Writes a commit message for the currently staged changes.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotChore},
			MaxTokens:    new(int64(150)),
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentDescribe: {
			ID:           AgentDescribe,
			Name:         "Describe",
			Description:  "Writes a description of the changes between two branches.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotChore},
			MaxTokens:    new(int64(1500)),
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentTranslate: {
			ID:           AgentTranslate,
			Name:         "Translate",
			Description:  "Translates user input and rewrites replies in the user's language.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotChore},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentImage: {
			ID:           AgentImage,
			Name:         "Image",
			Description:  "Selects the model used by the built-in image tools.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotImage},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
		AgentDecision: {
			ID:           AgentDecision,
			Name:         "Decision",
			Description:  "Selects the model used for decision calls.",
			Mode:         AgentModeSubagent,
			Hidden:       new(true),
			Model:        ModelSelection{Slot: SlotDecision},
			ContextPaths: contextPaths,
			AllowedTools: &AllowedToolSet{Kind: ToolSetScope},
			AllowedMCP:   &AllowedMCPSet{Kind: ToolSetScope},
		},
	}
}

// newCustomAgent returns the default Agent used as the merge base for
// an ID with no lower-priority definition yet (a brand-new markdown
// or JSON agent). Both permission sets default to
// ToolSetInherited so an agent that never mentions them mirrors the
// coder instead of silently getting a broader grant than the coder
// itself has; ResolveAgents materializes that into a concrete,
// deny-filtered list.
func newCustomAgent(contextPaths []string) Agent {
	return Agent{
		Model:        ModelSelection{Slot: SlotMain},
		Mode:         AgentModeSubagent,
		ContextPaths: contextPaths,
		AllowedTools: &AllowedToolSet{Kind: ToolSetInherited},
		AllowedMCP:   &AllowedMCPSet{Kind: ToolSetInherited},
	}
}

// mergeAgent overlays non-zero fields from override onto base. Each of
// the three permission fields (AllowedTools, DisabledTools,
// AllowedMCP) replaces the lower layer's value wholesale rather than
// being unioned with it. The ID is always forced to the map key (set
// by the caller after merge).
func mergeAgent(base, override Agent) Agent {
	if override.Name != "" {
		base.Name = override.Name
	}
	if override.Description != "" {
		base.Description = override.Description
	}
	if override.Mode != "" {
		base.Mode = override.Mode
	}
	base.Model = base.Model.overlaidBy(override.Model)
	base.Prompt = base.Prompt.overlaidBy(override.Prompt)
	if override.Temperature != nil {
		base.Temperature = override.Temperature
	}
	if override.AllowedTools != nil {
		base.AllowedTools = override.AllowedTools
	}
	if override.DisabledTools != nil {
		base.DisabledTools = override.DisabledTools
	}
	if override.AllowedMCP != nil {
		base.AllowedMCP = override.AllowedMCP
	}
	if override.ContextPaths != nil {
		base.ContextPaths = override.ContextPaths
	}
	if override.AllowedAgents != nil {
		base.AllowedAgents = override.AllowedAgents
	}
	if override.CompactAgent != "" {
		base.CompactAgent = override.CompactAgent
	}
	if override.Disabled != nil {
		base.Disabled = override.Disabled
	}
	if override.Hidden != nil {
		base.Hidden = override.Hidden
	}
	if override.MaxTokens != nil {
		base.MaxTokens = override.MaxTokens
	}
	if override.AllowYoloMerge != nil {
		base.AllowYoloMerge = override.AllowYoloMerge
	}
	return base
}

// ResolveAgents computes the resolved agent map from built-in
// defaults, markdown agent files, and user AgentConfigs without
// mutating c. The coder agent is resolved first because every other
// agent's ToolSetInherited expands to the coder's final sets.
// Callers that own an unpublished Config (initial load, tests, client
// snapshot refresh) may assign the result via SetupAgents; a running
// ConfigStore must go through ConfigStore.SetupAgents instead, which
// clones before swapping so concurrent readers never observe a
// partially-built map.
func (c *Config) ResolveAgents() map[string]Agent {
	base := resolveAllowedTools(allToolNames(), c.Options.DisabledTools)
	agents := builtinAgents(base, c.Options.ContextPaths)

	// Layer 2: markdown agent files.
	mdAgents := c.agentFiles
	if mdAgents == nil {
		mdAgents = DiscoverAgentFiles(c.Options.AgentPaths)
	}
	for key, override := range mdAgents {
		if replacement, retired := retiredAgentIDs[key]; retired {
			warnRetiredAgent(key, replacement)
			continue
		}
		existing, ok := agents[key]
		if !ok {
			existing = newCustomAgent(c.Options.ContextPaths)
		}
		merged := mergeAgent(existing, override)
		merged.ID = key
		agents[key] = merged
	}

	// Layer 3: user JSON overrides. Unlike markdown files,
	// which are validated while being parsed, these arrive straight
	// from JSON decoding, so they are validated here instead of being
	// trusted.
	for key, override := range c.AgentConfigs {
		if replacement, retired := retiredAgentIDs[key]; retired {
			warnRetiredAgent(key, replacement)
			continue
		}
		if err := ValidateAgent(key, override); err != nil {
			slog.Warn("Skipping invalid agent config", "agent", key, "error", err)
			continue
		}
		existing, ok := agents[key]
		if !ok {
			existing = newCustomAgent(c.Options.ContextPaths)
		}
		merged := mergeAgent(existing, override)
		merged.ID = key
		agents[key] = merged
	}

	coderTools, coderMCP := resolveCoderAgent(agents, c.Options.DisabledTools)

	// Materialize every other agent against the coder's resolved sets.
	// Materialize expands ToolSetAll to the full tool list and
	// ToolSetInherited to the coder's list, then applies
	// Options.DisabledTools followed by the agent's own DisabledTools,
	// so no higher-priority layer's allowed_tools can re-enable a
	// globally disabled tool. The result is always non-nil with
	// Kind == ToolSetScope: a self-contained, already-filtered
	// whitelist that buildTools can query with Allows without knowing
	// anything about how it was assembled.
	for key, a := range agents {
		if key == AgentCoder {
			continue
		}
		if a.Mode == AgentModeCompact {
			// A compact agent only ever generates a summary: force it
			// out of dispatch lists and strip tools and delegation
			// regardless of what any layer configured, the same way
			// the built-in compact agent has always been shaped.
			a.Hidden = new(true)
			a.AllowedTools = &AllowedToolSet{Kind: ToolSetScope}
			a.AllowedMCP = &AllowedMCPSet{Kind: ToolSetScope}
			a.AllowedAgents = &AllowedAgentSet{Kind: ToolSetScope}
		}
		resolvedTools := a.AllowedTools.Materialize(allToolNames(), coderTools.Tools, c.Options.DisabledTools, a.DisabledTools)
		warnUnknownTools(key, "allowed_tools", resolvedTools.Tools)
		warnUnknownTools(key, "disabled_tools", a.DisabledTools)
		resolvedMCP := a.AllowedMCP.Materialize(&coderMCP)
		a.AllowedTools = &resolvedTools
		a.AllowedMCP = &resolvedMCP
		agents[key] = a
	}

	// Remove disabled agents, but never disable coder.
	for key, a := range agents {
		warnUnknownAgents(key, a.AllowedAgents, agents)
		warnUnknownCompactAgent(key, a.Mode, a.CompactAgent, agents)
		if a.Disabled != nil && *a.Disabled && key != AgentCoder {
			delete(agents, key)
		}
	}

	return agents
}

// NOTE: Otherwise a stale override becomes an agent with every coder tool.
var retiredAgentIDs = map[string]string{
	"sketch": AgentCoDesign,
}

func warnRetiredAgent(id, replacement string) {
	slog.Warn("Ignoring config for a built-in agent that no longer exists",
		"agent", id, "replacement", replacement,
		"hint", "move these settings to the replacement agent, or remove them")
}

// NOTE: Coder is the inheritance root and cannot inherit from itself.
func resolveCoderAgent(agents map[string]Agent, globalDisabled []string) (AllowedToolSet, AllowedMCPSet) {
	coder := agents[AgentCoder]

	if coder.Model.Inherited {
		slog.Warn("The coder agent cannot inherit its model; using main instead")
		coder.Model = ModelSelection{Slot: SlotMain, Variant: coder.Model.Variant}
	}

	if coder.AllowedTools == nil || coder.AllowedTools.Kind == ToolSetInherited {
		if coder.AllowedTools != nil {
			slog.Warn("The coder agent cannot inherit allowed_tools; granting every tool instead")
		}
		coder.AllowedTools = &AllowedToolSet{Kind: ToolSetAll}
	}
	if coder.AllowedMCP == nil || coder.AllowedMCP.Kind == ToolSetInherited {
		if coder.AllowedMCP != nil {
			slog.Warn("The coder agent cannot inherit allowed_mcp; granting every MCP server instead")
		}
		coder.AllowedMCP = &AllowedMCPSet{Kind: ToolSetAll}
	}

	tools := coder.AllowedTools.Materialize(allToolNames(), nil, globalDisabled, coder.DisabledTools)
	warnUnknownTools(AgentCoder, "allowed_tools", tools.Tools)
	warnUnknownTools(AgentCoder, "disabled_tools", coder.DisabledTools)
	mcp := coder.AllowedMCP.Materialize(nil)

	coder.AllowedTools = &tools
	coder.AllowedMCP = &mcp
	agents[AgentCoder] = coder

	return tools, mcp
}

// prepareResolvedConfig fills in the fields derived from a Config's
// own contents. It must be called on a Config that is not yet visible
// to concurrent readers, and before the single setConfig that
// publishes it: mutating an already-published Config is exactly the
// half-built state the copy-on-write publish exists to prevent.
func prepareResolvedConfig(cfg *Config) {
	cfg.Agents = cfg.ResolveAgents()
	dropInvalidVariants(cfg)
	warnUnreadModelConfigs(cfg)
}

const UnusedSlotWarning = "Model config is never used; no agent names it"

func warnUnreadModelConfigs(cfg *Config) {
	referenced := make(map[SlotName]bool, len(cfg.Slots))
	mark := func(name SlotName) {
		for name != "" && !referenced[name] {
			referenced[name] = true
			name = cfg.Slots[name].Alias
		}
	}
	mark(SlotMain)
	mark(SlotChore)
	for _, agent := range cfg.Agents {
		mark(agent.Model.Slot)
	}
	for name := range cfg.Slots {
		if referenced[name] {
			continue
		}
		slog.Warn(UnusedSlotWarning,
			"model", name, "hint", "reference this name from an agent's model.slot or a slot alias, or remove it")
	}
}

// SetupAgents rebuilds the resolved Agents map in place. Only safe on
// a Config not yet published to concurrent readers (initial load,
// tests, client snapshot refresh); a running ConfigStore must call
// ConfigStore.SetupAgents, which clones before swapping.
func (c *Config) SetupAgents() {
	prepareResolvedConfig(c)
}

func (c *ProviderConfig) TestConnection(resolver VariableResolver) error {
	baseURL, err := c.resolveBaseURL(resolver)
	if err != nil {
		return err
	}
	return c.testConnection(baseURL, resolver)
}

func (c *ProviderConfig) testConnection(baseURL string, resolver VariableResolver) error {
	var (
		providerID = catwalk.InferenceProvider(c.ID)
		testURL    = ""
		hint       = ""
		headers    = make(map[string]string)
		apiKey, _  = resolver.ResolveValue(c.APIKey)
	)

	switch providerID {
	case catwalk.InferenceProviderMiniMax, catwalk.InferenceProviderMiniMaxChina:
		// NOTE: MiniMax has no good endpoint we can use to validate the API key.
		return nil
	case catwalk.InferenceProviderAlibabaSingapore:
		// NOTE: Alibaba has no good endpoint we can use to validate the API key.
		// Let's at least check the pattern.
		if !strings.HasPrefix(apiKey, "sk-") {
			return fmt.Errorf("invalid API key format for provider %s", c.ID)
		}
		return nil
	}

	switch c.Type {
	case catwalk.TypeOpenAI, catwalk.TypeOpenAICompat, catwalk.TypeOpenRouter:
		baseURL = NormalizeBaseURL(baseURL, c.Type)

		switch providerID {
		case catwalk.InferenceProviderOpenRouter:
			testURL = baseURL + "/credits"
		case catwalk.InferenceProviderOpenCodeGo:
			var err error
			testURL, err = openCodeModelsURL(baseURL)
			if err != nil {
				return fmt.Errorf("invalid base_url for provider %s: %w", c.ID, err)
			}
		default:
			testURL = baseURL + "/models"
		}
		if !looksVersioned(baseURL) {
			hint = fmt.Sprintf(" (base_url %q has no version segment; if this provider's API lives under /v1, try %q)", baseURL, baseURL+"/v1")
		}

		headers["Authorization"] = "Bearer " + apiKey
	case catwalk.TypeAnthropic:
		baseURL = NormalizeBaseURL(baseURL, c.Type)
		testURL = baseURL + "/v1/models"

		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
	case catwalk.TypeGoogle:
		testURL = baseURL + "/v1beta/models?key=" + url.QueryEscape(apiKey)
	case catwalk.TypeBedrock:
		// NOTE: Bedrock has a `/foundation-models` endpoint that we could in
		// theory use, but apparently the authorization is region-specific,
		// so it's not so trivial.
		if strings.HasPrefix(apiKey, "ABSK") { // Bedrock API keys
			return nil
		}
		return errors.New("not a valid bedrock api key")
	case catwalk.TypeVercel:
		// NOTE: Vercel does not validate API keys on the `/models` endpoint.
		if strings.HasPrefix(apiKey, "vck_") { // Vercel API keys
			return nil
		}
		return errors.New("not a valid vercel api key")
	}

	ctx, cancel := context.WithTimeout(context.Background(), connectionProbeTimeout)
	defer cancel()

	client := &http.Client{CheckRedirect: discover.CheckProviderRedirect}
	req, err := http.NewRequestWithContext(ctx, "GET", testURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request for provider %s: %w", c.ID, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for k, v := range c.ExtraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to create request for provider %s: %w", c.ID, err)
	}
	defer resp.Body.Close()

	switch providerID {
	case catwalk.InferenceProviderZAI:
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("failed to connect to provider %s: %s", c.ID, resp.Status)
		}
	default:
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusNotFound && hint != "" {
				return fmt.Errorf("failed to connect to provider %s: %s%s", c.ID, resp.Status, hint)
			}
			return fmt.Errorf("failed to connect to provider %s: %s", c.ID, resp.Status)
		}
		if err := checkJSONBody(resp.Body); err != nil {
			return fmt.Errorf("failed to connect to provider %s: %w%s", c.ID, err, hint)
		}
	}
	return nil
}

// checkJSONBody reports whether a probe response actually carries a JSON
// payload. A status code alone cannot distinguish a working API root from
// a base URL that merely resolves: gateways that serve a single-page admin
// UI (new-api, one-api) answer every unmatched route with 200 and an HTML
// shell, so probing the wrong root looks identical to success and the
// runtime request later lands on that same HTML.
func checkJSONBody(body io.Reader) error {
	head, err := io.ReadAll(io.LimitReader(body, jsonSniffLimit))
	if err != nil {
		return fmt.Errorf("could not read response: %w", err)
	}
	switch trimmed := bytes.TrimSpace(head); {
	case len(trimmed) == 0:
		return errors.New("empty response")
	case trimmed[0] == '{' || trimmed[0] == '[':
		return nil
	default:
		return errors.New("response is not JSON, so this is not an API endpoint")
	}
}

// resolveEnvs expands every value in envs through the given resolver
// and returns a fresh "KEY=value" slice sorted by key. The input map is
// not mutated. On the first resolution failure it returns nil and an
// error identifying the offending variable; the inner resolver error is
// already sanitized by ResolveValue and is wrapped with %w.
func resolveEnvs(envs map[string]string, r VariableResolver) ([]string, error) {
	if len(envs) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(envs))
	for k := range envs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	res := make([]string, 0, len(envs))
	for _, k := range keys {
		v, err := r.ResolveValue(envs[k])
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		res = append(res, fmt.Sprintf("%s=%s", k, v))
	}
	return res, nil
}

func ptrValOr[T any](t *T, el T) T {
	if t == nil {
		return el
	}
	return *t
}
