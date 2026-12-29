package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/datamasking"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/imagegen"
)

func TestMaskingInternalAgents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord, env := newModelPrefTestCoordinatorEnv(t, nil)
	coord.maskings = datamasking.NewStore(env.conn)
	coord.cfg.SetDataMaskingMode(config.MaskingOn)
	sess, err := env.sessions.Create(ctx, DefaultSessionName)
	require.NoError(t, err)
	const input = "192.0.2.37"
	createUserPrompt(t, coord, sess.ID, input)
	bodies := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		bodies <- string(b)
		writeTitleCompletion(w, "<summary>answer</summary>", 20, 1)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, coord, server.URL)
	require.NoError(t, coord.RegenerateTitle(ctx, sess.ID, ""))
	_, err = coord.AskSideQuestion(ctx, sess.ID, input, "")
	require.NoError(t, err)
	_, err = coord.GenerateChangeDescription(ctx, sess.ID, "main", "feature", input)
	require.NoError(t, err)
	_, err = coord.GenerateCommitMessage(ctx, sess.ID, input)
	require.NoError(t, err)
	token, err := db.New(env.conn).GetSessionPlaceholder(ctx, db.GetSessionPlaceholderParams{SessionID: sess.ID, Original: input})
	require.NoError(t, err)
	require.NoError(t, coord.Summarize(ctx, sess.ID))
	require.Len(t, bodies, 5)
	for range 5 {
		body := <-bodies
		require.NotContains(t, body, input)
		require.Contains(t, body, token)
	}
}

func TestMaskingChildSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord, env := newModelPrefTestCoordinatorEnv(t, nil)
	coord.maskings = datamasking.NewStore(env.conn)
	coord.cfg.SetDataMaskingMode(config.MaskingOn)
	parent, err := env.sessions.Create(ctx, "parent")
	require.NoError(t, err)
	child, err := env.sessions.CreateTaskSession(ctx, "child", parent.ID, "child")
	require.NoError(t, err)
	server := commitCompletionServer(t, "answer", nil)
	defer server.Close()
	setMockProviderBaseURL(t, coord, server.URL)
	resolved := resolveCoder(t, coord)
	a, _ := testSessionAgent(env, resolved.Model.Model, nil, "test")
	const input = "192.0.2.37"
	_, err = a.Run(withModelSession(ctx, parent.ID), SessionAgentCall{SessionID: child.ID, Agent: resolved, Prompt: input})
	require.NoError(t, err)
	q := db.New(env.conn)
	_, err = q.GetSessionPlaceholder(ctx, db.GetSessionPlaceholderParams{SessionID: child.ID, Original: input})
	require.NoError(t, err)
	rows, err := q.ListSessionMaskings(ctx, parent.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, env.sessions.Delete(ctx, parent.ID))
	rows, err = q.ListSessionMaskings(ctx, child.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestMaskingImageReload(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("TEST_IMAGE_KEY", "dummy")
	writeConfig := func(id string, masking bool) {
		t.Helper()
		raw := fmt.Sprintf(`{
			"providers": {"gateway": {"base_url":"http://localhost", "api_key":"$TEST_IMAGE_KEY", "data_masking":%[2]t, "models":[{"id":%[1]q}]}},
			"slots": {"image": {"provider":"gateway", "model":%[1]q}}
		}`, id, masking)
		require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(raw), 0o600))
	}
	writeConfig("original", false)
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	coord := &coordinator{cfg: store}
	current := coord.newImageClient(nil)
	writeConfig("replacement", true)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	client, err := current(t.Context())
	require.NoError(t, err)
	require.Equal(t, "original", client.Model())
	_, masked := client.(maskingImageClient)
	require.False(t, masked)
	next, err := coord.newImageClient(nil)(t.Context())
	require.NoError(t, err)
	require.Equal(t, "replacement", next.Model())
	require.IsType(t, maskingImageClient{}, next)
}

func TestMaskingBindsChatAndImageDestinationsAcrossReload(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint          string
		moved, changedSelection bool
	}{
		{name: "same endpoint", endpoint: "https://original.invalid/v1"},
		{name: "new endpoint", endpoint: "https://replacement.invalid/v1", moved: true},
		{name: "live endpoint", endpoint: "$TEST_MASKING_ENDPOINT", moved: true},
		{name: "new endpoint and selection", endpoint: "$TEST_MASKING_ENDPOINT", moved: true, changedSelection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
			t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
			t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
			const original = "https://original.invalid/v1"
			t.Setenv("TEST_MASKING_ENDPOINT", original)
			project := t.TempDir()
			write := func(endpoint, selection string, mask bool) {
				t.Helper()
				raw := fmt.Sprintf(`{
					"providers":{"gateway":{"type":"openai","base_url":%q,"api_key":"local-key",
						"models":[{"id":"m","data_masking":%t},{"id":"next","data_masking":true}]}},
					"slots":{"image":{"provider":"gateway","model":%q}}
				}`, endpoint, mask, selection)
				require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(raw), 0o600))
			}
			write("$TEST_MASKING_ENDPOINT", "m", false)
			store, err := config.Load(project, t.TempDir(), false)
			require.NoError(t, err)
			coord := &coordinator{cfg: store}
			active := config.ActiveAgent{Model: config.SelectedModel{Provider: "gateway", Model: "m"}}
			factory, pending := coord.models(), coord.models()
			model, err := factory.buildModel(t.Context(), active, false)
			require.NoError(t, err)
			require.False(t, model.dataMasking)
			rebuild := factory.rebuilder(active, false)
			image := coord.newImageClient(nil)
			selection := "m"
			if tc.changedSelection {
				selection = "next"
			}
			write(tc.endpoint, selection, !tc.changedSelection)
			require.NoError(t, store.ReloadFromDisk(t.Context()))
			// NOTE: The template can change after loading.
			t.Setenv("TEST_MASKING_ENDPOINT", "https://replacement.invalid/v1")
			rebuilt, err := rebuild(t.Context())
			if tc.moved {
				require.ErrorIs(t, err, errModelDestinationChanged)
			} else {
				require.NoError(t, err)
				_, masked := rebuilt.(maskingLanguageModel)
				require.False(t, masked)
				other := active
				other.Model.Model = "next"
				_, err = factory.buildModel(t.Context(), other, false)
				require.ErrorIs(t, err, errModelDestinationChanged)
			}
			client, err := image(t.Context())
			if tc.changedSelection {
				require.ErrorIs(t, err, errModelDestinationChanged)
				return
			}
			require.NoError(t, err)
			_, masked := client.(maskingImageClient)
			require.Equal(t, tc.moved, masked)
			first, err := pending.buildModel(t.Context(), active, false)
			require.NoError(t, err)
			require.Equal(t, tc.moved, first.dataMasking)
			_, masked = first.Model.(maskingLanguageModel)
			require.Equal(t, tc.moved, masked)
			fresh, err := coord.models().buildModel(t.Context(), active, false)
			require.NoError(t, err)
			require.True(t, fresh.dataMasking)
		})
	}
}

func TestMaskingImageRequests(t *testing.T) {
	t.Parallel()
	prompts := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Prompt string `json:"prompt"`
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			req.Prompt = r.FormValue("prompt")
		} else if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		prompts <- req.Prompt
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": "eA==", "revised_prompt": req.Prompt}}, "output_format": "png"})
	}))
	defer srv.Close()
	coord := newImageReadyCoordinator(t)
	cfg := coord.cfg.Config()
	provider, _ := cfg.Providers.Get(defaultImageProvider)
	provider.BaseURL = srv.URL
	provider.DataMasking = new(true)
	cfg.Providers.Set(defaultImageProvider, provider)
	factory := coord.newImageClient(nil)
	coord.cfg.SetDataMaskingMode(config.MaskingOff)
	client, err := factory(t.Context())
	require.NoError(t, err)
	req := imagegen.Request{Prompt: "example 192.0.2.37"}
	out, err := client.Generate(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, req.Prompt, out.RevisedPrompt)
	req.Sources = []imagegen.Source{{Name: "test.png", MIMEType: "image/png", Data: []byte("x")}}
	out, err = client.Edit(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, []byte("x"), out.Data)
	for range 2 {
		s := <-prompts
		require.True(t, strings.HasPrefix(s, "example [~M"))
		require.NotContains(t, s, "192.0.2.37")
	}
}

func TestMaskingDecisionDestination(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"jev-latest","usage":{"input_tokens":3,"output_tokens":1},"answers":{"verdict":{"type":"choice","choice":"allow","confidence":0.9,"probabilities":{"allow":0.9,"deny":0.05,"ask":0.05}}}}`)
	}))
	defer srv.Close()
	coord := newModelPrefTestCoordinator(t, nil)
	setDecisionSlot(coord, config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "k", BaseURL: srv.URL, DataMasking: new(true)}, "jev-latest")
	call := allowDenyAskCall()
	call.Input = []fantasy.MessagePart{fantasy.TextPart{Text: "example 192.0.2.37"}}
	resp, err := coord.Decide(t.Context(), call)
	require.NoError(t, err)
	answer, ok := resp.Choice("verdict")
	require.True(t, ok)
	require.Equal(t, "allow", answer.Choice)
	body := <-requests
	require.Contains(t, body, "example [~M")
	require.NotContains(t, body, "192.0.2.37")
}
