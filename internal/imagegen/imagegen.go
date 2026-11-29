// NOTE: Package imagegen adapts fantasy's ImageModel for Angela's image tools.
package imagegen

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"

	"github.com/NaturalSelect/angela/internal/config"
)

const (
	DefaultModel          = "gpt-image-1"
	DefaultRequestTimeout = 10 * time.Minute
	maxEditSources        = 16
)

// Endpoint describes the OpenAI-compatible image API a Client talks to.
type Endpoint struct {
	// ProviderID identifies the configured provider this endpoint came
	// from (e.g. "openai"). It is informational only; it does not
	// affect request construction.
	ProviderID string
	// Model is the image model to request, e.g. "gpt-image-1" or
	// "dall-e-3". Empty defaults to DefaultModel.
	Model string
	// NOTE: An empty BaseURL uses OPENAI_BASE_URL or OpenAI's default URL.
	BaseURL string
	// APIKey authenticates requests.
	APIKey string
	// NOTE: UserAgent replaces the provider's default User-Agent when non-empty.
	UserAgent string
	// Headers are extra HTTP headers sent with every request, e.g. for
	// gateway routing. They are applied after UserAgent, so a
	// User-Agent entry here wins.
	Headers map[string]string
	// Timeout bounds a single Generate or Edit call. Zero or negative
	// uses DefaultRequestTimeout.
	Timeout time.Duration
}

// Source is one input image supplied to Edit.
type Source struct {
	// Name is the filename reported to the API, e.g. "image.png".
	Name string
	// MIMEType is the source image's content type, e.g. "image/png".
	MIMEType string
	// Data is the raw image bytes.
	Data []byte
}

// Request describes one image generation or edit call.
type Request struct {
	// Prompt is the text description of the desired image.
	Prompt string
	// Size is the requested output size, e.g. "1024x1024" or "auto".
	// Empty lets the API pick a default.
	Size string
	// Quality is the requested rendering quality (e.g. "high",
	// "medium", "low", "auto", "standard", "hd" — the set of accepted
	// values depends on the model). Empty lets the API pick a default.
	Quality string
	// Background is the requested background handling: "transparent",
	// "opaque", or "auto". Empty lets the API pick a default.
	Background string
	// Sources holds the input image(s) for Edit. Generate ignores this
	// field; Edit requires between 1 and 16 entries.
	Sources []Source
}

// Output is one generated or edited image.
type Output struct {
	// Data is the raw, decoded image bytes.
	Data []byte
	// MIMEType is Data's content type, e.g. "image/png".
	MIMEType string
	// RevisedPrompt is the model's rewritten prompt, when the API
	// returns one (dall-e-3 only). Empty otherwise.
	RevisedPrompt string
}

// Client generates and edits images through an OpenAI-compatible Images
// API.
type Client interface {
	// Model reports the image model this Client requests.
	Model() string
	// Generate creates a new image from a text prompt.
	Generate(ctx context.Context, r Request) (Output, error)
	// Edit creates a new image from a prompt and one or more source
	// images.
	Edit(ctx context.Context, r Request) (Output, error)
}

func New(ctx context.Context, ep Endpoint) (Client, error) {
	if ep.APIKey == "" {
		return nil, errors.New("imagegen: missing API key")
	}
	baseURL := cmp.Or(ep.BaseURL, os.Getenv("OPENAI_BASE_URL"))
	provider, err := openai.New(
		openai.WithAPIKey(ep.APIKey),
		openai.WithBaseURL(config.NormalizeBaseURL(baseURL, catwalk.TypeOpenAI)),
		openai.WithUserAgent(ep.UserAgent),
		// NOTE: Slow non-streaming image calls must not use a streaming idle timeout.
		openai.WithHTTPClient(&http.Client{}),
	)
	if err != nil {
		return nil, fmt.Errorf("imagegen: create OpenAI provider: %w", err)
	}
	images, ok := provider.(fantasy.ImageModelProvider)
	if !ok {
		return nil, errors.New("imagegen: OpenAI provider does not support image models")
	}
	model, err := images.ImageModel(ctx, cmp.Or(ep.Model, DefaultModel))
	if err != nil {
		return nil, fmt.Errorf("imagegen: create image model: %w", err)
	}
	timeout := ep.Timeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	return &openaiClient{model: model, timeout: timeout, headers: maps.Clone(ep.Headers)}, nil
}

type openaiClient struct {
	model   fantasy.ImageModel
	timeout time.Duration
	headers map[string]string
}

func (c *openaiClient) Model() string { return c.model.Model() }

func (c *openaiClient) Generate(ctx context.Context, r Request) (Output, error) {
	return c.call(ctx, "generate", r, nil)
}

func (c *openaiClient) Edit(ctx context.Context, r Request) (Output, error) {
	switch {
	case len(r.Sources) == 0:
		return Output{}, errors.New("imagegen: edit requires at least one source image")
	case len(r.Sources) > maxEditSources:
		return Output{}, fmt.Errorf("imagegen: edit supports at most %d source images, got %d", maxEditSources, len(r.Sources))
	}
	files := make([]fantasy.FilePart, len(r.Sources))
	for i, src := range r.Sources {
		files[i] = fantasy.FilePart{Filename: src.Name, MediaType: src.MIMEType, Data: src.Data}
	}
	return c.call(ctx, "edit", r, files)
}

func (c *openaiClient) call(ctx context.Context, operation string, r Request, files []fantasy.FilePart) (Output, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var opts openai.ImageProviderOptions
	if r.Quality != "" {
		opts.Quality = &r.Quality
	}
	if r.Background != "" {
		opts.Background = &r.Background
	}
	resp, err := c.model.Generate(ctx, fantasy.ImageCall{
		Prompt:          r.Prompt,
		Files:           files,
		N:               new(int64(1)),
		Size:            r.Size,
		Headers:         c.headers,
		ProviderOptions: openai.NewImageProviderOptions(&opts),
	})
	if err != nil {
		return Output{}, fmt.Errorf("imagegen: %s image: %w", operation, err)
	}
	if resp == nil || len(resp.Images) == 0 || len(resp.Images[0].Data) == 0 {
		return Output{}, errors.New("imagegen: response contained no image data")
	}
	img := resp.Images[0]
	out := Output{Data: img.Data}
	switch img.MediaType {
	case "image/png", "image/jpeg", "image/webp":
		out.MIMEType = img.MediaType
	default:
		out.MIMEType = http.DetectContentType(img.Data)
	}
	if meta, ok := img.ProviderMetadata[openai.Name].(*openai.ImageFileMetadata); ok {
		out.RevisedPrompt = meta.RevisedPrompt
	}
	return out, nil
}
