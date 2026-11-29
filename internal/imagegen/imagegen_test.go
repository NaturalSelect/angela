package imagegen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

// testEndpoint returns an Endpoint pointed at srv with a fixed API key,
// ready to pass to New.
func testEndpoint(model string, srv *httptest.Server, headers map[string]string) Endpoint {
	return Endpoint{
		ProviderID: "openai",
		Model:      model,
		BaseURL:    srv.URL,
		APIKey:     "test-api-key",
		Headers:    headers,
	}
}

func newTestClient(t *testing.T, ep Endpoint) Client {
	t.Helper()
	client, err := New(t.Context(), ep)
	require.NoError(t, err)
	return client
}

// writeJSON writes v to w as a JSON body, mimicking the Images API.
func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(w).Encode(v))
}

// writeImageResponse writes a minimal, well-formed ImagesResponse body
// carrying a single image.
func writeImageResponse(t *testing.T, w http.ResponseWriter, outputFormat, b64 string) {
	t.Helper()
	writeJSON(t, w, map[string]any{
		"created": 1,
		"data": []map[string]any{
			{"b64_json": b64, "revised_prompt": "a revised prompt"},
		},
		"output_format": outputFormat,
	})
}

func TestImageEmptyKeyDoesNotUseAmbientCredentials(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "unrelated-key")
	_, err := New(t.Context(), Endpoint{})
	require.EqualError(t, err, "imagegen: missing API key")
}

func TestImageBaseURLFromEnvironment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeImageResponse(t, w, "png", "eA==")
	}))
	defer srv.Close()
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	client := newTestClient(t, Endpoint{APIKey: "key"})
	out, err := client.Generate(t.Context(), Request{Prompt: "x"})
	require.NoError(t, err)
	require.Equal(t, []byte("x"), out.Data)
}

func TestNew_DefaultsModelWhenEmpty(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, Endpoint{APIKey: "key"})
	require.Equal(t, DefaultModel, client.Model())
}

func TestNew_KeepsExplicitModel(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, Endpoint{APIKey: "key", Model: "dall-e-3"})
	require.Equal(t, "dall-e-3", client.Model())
}

func TestNew_DefaultsTimeoutWhenUnset(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, Endpoint{APIKey: "key"})
	oc, ok := client.(*openaiClient)
	require.True(t, ok)
	require.Equal(t, DefaultRequestTimeout, oc.timeout)
}

func TestNew_KeepsExplicitTimeout(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, Endpoint{APIKey: "key", Timeout: 90 * time.Second})
	oc, ok := client.(*openaiClient)
	require.True(t, ok)
	require.Equal(t, 90*time.Second, oc.timeout)
}

func TestGenerate_HitsGenerationsEndpointWithAuthHeadersAndBody(t *testing.T) {
	t.Parallel()

	wantImage := []byte("hello generated image bytes \x00\x01\xff")
	b64 := base64.StdEncoding.EncodeToString(wantImage)

	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotCustom string
		gotBody   map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Custom-Header")

		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(body, &gotBody))

		writeImageResponse(t, w, "png", b64)
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, map[string]string{"X-Custom-Header": "custom-value"}))
	out, err := client.Generate(t.Context(), Request{
		Prompt:     "a cat wearing a hat",
		Size:       "1024x1024",
		Quality:    "high",
		Background: "opaque",
		Sources:    []Source{{Name: "ignored.png"}},
	})
	require.NoError(t, err)

	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "/images/generations", gotPath)
	require.Equal(t, "Bearer test-api-key", gotAuth)
	require.Equal(t, "custom-value", gotCustom)

	require.Equal(t, "a cat wearing a hat", gotBody["prompt"])
	require.Equal(t, "gpt-image-1", gotBody["model"])
	require.Equal(t, "1024x1024", gotBody["size"])
	require.Equal(t, "high", gotBody["quality"])
	require.Equal(t, "opaque", gotBody["background"])
	require.EqualValues(t, 1, gotBody["n"])
	require.NotContains(t, gotBody, "response_format")

	require.Equal(t, wantImage, out.Data)
	require.Equal(t, "image/png", out.MIMEType)
	require.Equal(t, "a revised prompt", out.RevisedPrompt)
}

func TestUserAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		userAgent string
		headers   map[string]string
		want      func(t *testing.T, got string)
	}{
		{
			name:      "endpoint user agent replaces the SDK default",
			userAgent: "Angela/test",
			want: func(t *testing.T, got string) {
				require.Equal(t, "Angela/test", got)
			},
		},
		{
			name: "unset uses the fantasy default",
			want: func(t *testing.T, got string) {
				require.Contains(t, got, "Charm-Fantasy/")
			},
		},
		{
			name:      "configured header wins over the endpoint user agent",
			userAgent: "Angela/test",
			headers:   map[string]string{"user-agent": "custom-agent"},
			want: func(t *testing.T, got string) {
				require.Equal(t, "custom-agent", got)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotUA string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotUA = r.Header.Get("User-Agent")
				writeImageResponse(t, w, "png", base64.StdEncoding.EncodeToString([]byte("img")))
			}))
			defer srv.Close()

			ep := testEndpoint("gpt-image-1", srv, tt.headers)
			ep.UserAgent = tt.userAgent
			_, err := newTestClient(t, ep).Generate(t.Context(), Request{Prompt: "a cat"})
			require.NoError(t, err)

			tt.want(t, gotUA)
		})
	}
}

func TestGenerate_ResponseFormatOnlySetForDallE(t *testing.T) {
	t.Parallel()
	tests := []struct {
		model       string
		wantPresent bool
	}{
		{"dall-e-2", true},
		{"dall-e-3", true},
		{"gpt-image-1", false},
		{"gpt-image-1-mini", false},
		{"gpt-image-1.5", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			t.Parallel()

			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(body, &gotBody))
				writeImageResponse(t, w, "png", base64.StdEncoding.EncodeToString([]byte("x")))
			}))
			defer srv.Close()

			client := newTestClient(t, testEndpoint(tt.model, srv, nil))
			_, err := client.Generate(t.Context(), Request{Prompt: "x"})
			require.NoError(t, err)

			if tt.wantPresent {
				require.Equal(t, "b64_json", gotBody["response_format"])
			} else {
				require.NotContains(t, gotBody, "response_format")
			}
		})
	}
}

func TestGenerate_MIMETypeFallsBackToSniffingWhenOutputFormatMissing(t *testing.T) {
	t.Parallel()

	// PNG magic bytes, enough for http.DetectContentType to recognize.
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	b64 := base64.StdEncoding.EncodeToString(pngMagic)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"created": 1,
			"data":    []map[string]any{{"b64_json": b64}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	out, err := client.Generate(t.Context(), Request{Prompt: "x"})
	require.NoError(t, err)
	require.Equal(t, "image/png", out.MIMEType)
	require.Empty(t, out.RevisedPrompt)
}

func TestGenerate_EmptyDataProducesError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"created": 1, "data": []map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	_, err := client.Generate(t.Context(), Request{Prompt: "x"})
	require.ErrorContains(t, err, "imagegen: generate image:")
	require.ErrorContains(t, err, "no image data")
}

func TestGenerate_EmptyB64JSONProducesError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"created": 1,
			"data":    []map[string]any{{"b64_json": ""}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	_, err := client.Generate(t.Context(), Request{Prompt: "x"})
	require.ErrorContains(t, err, "no image data")
}

func TestGenerate_InvalidBase64ProducesError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"created": 1,
			"data":    []map[string]any{{"b64_json": "not-valid-base64!!"}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	_, err := client.Generate(t.Context(), Request{Prompt: "x"})
	require.ErrorContains(t, err, "not valid base64")
}

func TestGenerate_RespectsCanceledContext(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeImageResponse(t, w, "png", base64.StdEncoding.EncodeToString([]byte("x")))
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := client.Generate(ctx, Request{Prompt: "x"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestEdit_SingleSourceMultipartRequest(t *testing.T) {
	t.Parallel()

	srcBytes := []byte("source image bytes \x00\x01\x02\xff")
	outBytes := []byte("edited image bytes")
	outB64 := base64.StdEncoding.EncodeToString(outBytes)

	var (
		gotMethod      string
		gotPath        string
		gotContentType string
		gotAuth        string
		gotPrompt      string
		gotModel       string
		gotFileName    string
		gotFileCT      string
		gotFileBytes   []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")

		require.NoError(t, r.ParseMultipartForm(10<<20))
		gotPrompt = r.FormValue("prompt")
		gotModel = r.FormValue("model")
		require.Equal(t, "1024x1024", r.FormValue("size"))
		require.Equal(t, "high", r.FormValue("quality"))
		require.Equal(t, "transparent", r.FormValue("background"))
		require.Equal(t, "1", r.FormValue("n"))
		require.Equal(t, "v", r.Header.Get("X-Custom-Header"))

		files := r.MultipartForm.File["image"]
		require.Len(t, files, 1)
		fh := files[0]
		gotFileName = fh.Filename
		gotFileCT = fh.Header.Get("Content-Type")

		f, err := fh.Open()
		require.NoError(t, err)
		defer f.Close()
		gotFileBytes, err = io.ReadAll(f)
		require.NoError(t, err)

		writeImageResponse(t, w, "png", outB64)
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, map[string]string{"X-Custom-Header": "v"}))
	out, err := client.Edit(t.Context(), Request{
		Prompt:     "add a hat",
		Size:       "1024x1024",
		Quality:    "high",
		Background: "transparent",
		Sources: []Source{
			{Name: "cat.png", MIMEType: "image/png", Data: srcBytes},
		},
	})
	require.NoError(t, err)

	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "/images/edits", gotPath)
	require.Contains(t, gotContentType, "multipart/form-data")
	require.Equal(t, "Bearer test-api-key", gotAuth)
	require.Equal(t, "add a hat", gotPrompt)
	require.Equal(t, "gpt-image-1", gotModel)
	require.Equal(t, "cat.png", gotFileName)
	require.Equal(t, "image/png", gotFileCT)
	require.Equal(t, srcBytes, gotFileBytes)

	require.Equal(t, outBytes, out.Data)
}

func TestEdit_MultipleSourcesUseFileArrayField(t *testing.T) {
	t.Parallel()

	sources := make([]Source, 16)
	for i := range sources {
		sources[i] = Source{Name: fmt.Sprintf("%d.webp", i), MIMEType: "image/webp", Data: []byte{byte(i)}}
	}
	outB64 := base64.StdEncoding.EncodeToString([]byte("out"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseMultipartForm(10<<20))

		// A single source is sent under "image"; multiple sources are
		// sent as repeated "image[]" fields.
		require.Empty(t, r.MultipartForm.File["image"])
		files := r.MultipartForm.File["image[]"]
		require.Len(t, files, len(sources))
		for i, fh := range files {
			require.Equal(t, sources[i].Name, fh.Filename)
			require.Equal(t, sources[i].MIMEType, fh.Header.Get("Content-Type"))
			f, err := fh.Open()
			require.NoError(t, err)
			b, err := io.ReadAll(f)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			require.Equal(t, sources[i].Data, b)
		}

		writeImageResponse(t, w, "png", outB64)
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	_, err := client.Edit(t.Context(), Request{
		Prompt:  "combine these",
		Sources: sources,
	})
	require.NoError(t, err)
}

func TestEdit_ResponseFormatOnlySetForDallE(t *testing.T) {
	t.Parallel()
	tests := []struct {
		model       string
		wantPresent bool
	}{
		{"dall-e-2", true},
		{"gpt-image-1", false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			t.Parallel()

			var gotResponseFormat string
			var sawResponseFormat bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, r.ParseMultipartForm(10<<20))
				if vs, ok := r.MultipartForm.Value["response_format"]; ok && len(vs) > 0 {
					sawResponseFormat = true
					gotResponseFormat = vs[0]
				}
				writeImageResponse(t, w, "png", base64.StdEncoding.EncodeToString([]byte("x")))
			}))
			defer srv.Close()

			client := newTestClient(t, testEndpoint(tt.model, srv, nil))
			_, err := client.Edit(t.Context(), Request{
				Prompt:  "x",
				Sources: []Source{{Name: "a.png", MIMEType: "image/png", Data: []byte("a")}},
			})
			require.NoError(t, err)

			require.Equal(t, tt.wantPresent, sawResponseFormat)
			if tt.wantPresent {
				require.Equal(t, "b64_json", gotResponseFormat)
			}
		})
	}
}

func TestEdit_NoSourcesProducesError(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, Endpoint{APIKey: "key", Model: "gpt-image-1"})
	_, err := client.Edit(t.Context(), Request{Prompt: "x"})
	require.EqualError(t, err, "imagegen: edit requires at least one source image")
}

func TestEdit_TooManySourcesProducesError(t *testing.T) {
	t.Parallel()

	sources := make([]Source, maxEditSources+1)
	for i := range sources {
		sources[i] = Source{Name: "a.png", MIMEType: "image/png", Data: []byte("a")}
	}

	client := newTestClient(t, Endpoint{APIKey: "key", Model: "gpt-image-1"})
	_, err := client.Edit(t.Context(), Request{Prompt: "x", Sources: sources})
	require.EqualError(t, err, "imagegen: edit supports at most 16 source images, got 17")
}

func TestEdit_EmptyDataProducesError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"created": 1, "data": []map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint("gpt-image-1", srv, nil))
	_, err := client.Edit(t.Context(), Request{
		Prompt:  "x",
		Sources: []Source{{Name: "a.png", MIMEType: "image/png", Data: []byte("a")}},
	})
	require.ErrorContains(t, err, "imagegen: edit image:")
	require.ErrorContains(t, err, "no image data")
}

func TestImageRequestTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	ep := testEndpoint(DefaultModel, srv, nil)
	ep.Timeout = 50 * time.Millisecond
	client := newTestClient(t, ep)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := client.Generate(ctx, Request{Prompt: "x"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, ctx.Err())
}

func TestImageProviderError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"unsupported size"}}`)
	}))
	defer srv.Close()

	client := newTestClient(t, testEndpoint(DefaultModel, srv, nil))
	_, err := client.Generate(t.Context(), Request{Prompt: "x"})
	require.ErrorContains(t, err, "imagegen: generate image:")
	var providerErr *fantasy.ProviderError
	require.ErrorAs(t, err, &providerErr)
	require.Equal(t, http.StatusBadRequest, providerErr.StatusCode)
	require.Contains(t, string(providerErr.ResponseBody), "unsupported size")
}

func TestImageOutputMIMEType(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ format, want string }{
		{"png", "image/png"},
		{"jpeg", "image/jpeg"},
		{"webp", "image/webp"},
		{"", "image/jpeg"},
		{"unknown", "image/jpeg"},
	} {
		t.Run(tt.format, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeImageResponse(t, w, tt.format, base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff}))
			}))
			defer srv.Close()
			out, err := newTestClient(t, testEndpoint(DefaultModel, srv, nil)).Generate(t.Context(), Request{Prompt: "x"})
			require.NoError(t, err)
			require.Equal(t, tt.want, out.MIMEType)
		})
	}
}
