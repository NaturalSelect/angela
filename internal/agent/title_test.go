package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/session"
)

// TestTitleMaxTokens pins the three-way precedence: a reasoning model
// always gets its full default budget (thinking needs the room), a
// non-reasoning model honors an explicit agent override, and otherwise
// falls back to the model's own default.
func TestTitleMaxTokens(t *testing.T) {
	t.Parallel()

	reasoning := Model{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
		CanReason:        true,
		DefaultMaxTokens: 8000,
	}}}
	require.Equal(t, int64(8000), titleMaxTokens(config.Agent{MaxTokens: ptrTo(int64(40))}, reasoning),
		"a reasoning model must keep its full budget even with an agent override")

	withOverride := Model{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{DefaultMaxTokens: 8000}}}
	require.Equal(t, int64(40), titleMaxTokens(config.Agent{MaxTokens: ptrTo(int64(40))}, withOverride),
		"a non-reasoning model must honor the agent's own cap")

	require.Equal(t, int64(8000), titleMaxTokens(config.Agent{}, withOverride),
		"with no override, the model's own default applies")

	require.Equal(t, int64(8000), titleMaxTokens(config.Agent{MaxTokens: ptrTo(int64(0))}, withOverride),
		"a zero override must not disable the model default")
}

// TestGenerateSessionTitleEmptyPromptIsANoOp pins that an empty user
// prompt never touches the session at all, not even the fallback name.
func TestGenerateSessionTitleEmptyPromptIsANoOp(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	coord := &coordinator{sessions: env.sessions, cfg: config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{},
	})}

	sess, err := env.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)

	coord.GenerateTitle(t.Context(), sess.ID, "")

	after, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Original Title", after.Title)
}

// TestGenerateSessionTitleFallsBackWhenTitleAgentIsNotConfigured pins
// that a session still gets a usable name when the title agent cannot
// be resolved at all (e.g. no coder agent configured).
func TestGenerateSessionTitleFallsBackWhenTitleAgentIsNotConfigured(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	coord := &coordinator{sessions: env.sessions, cfg: config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{},
	})}

	sess, err := env.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)

	coord.GenerateTitle(t.Context(), sess.ID, "help me fix a bug")

	after, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, DefaultSessionName, after.Title)
}

// TestGenerateSessionTitleFallsBackWhenTheProviderIsUnreachable pins
// the deferred-fallback guarantee end to end: the title agent resolves
// cleanly (model, system prompt, everything), but the completion call
// itself fails, and the session must still land on the default title
// rather than being left titleless.
func TestGenerateSessionTitleFallsBackWhenTheProviderIsUnreachable(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)

	sess, err := coord.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)

	// The mock provider points at an unreachable address; bound the call
	// so the SDK's connection-retry backoff doesn't stall the test.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	coord.GenerateTitle(ctx, sess.ID, "help me fix a bug")

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, DefaultSessionName, after.Title)
}

func TestFirstPromptTitleAfterShell(t *testing.T) {
	t.Parallel()

	shell := []message.Message{userMessage(message.ShellCommand{Command: "pwd"})}
	t.Run("existing title", func(t *testing.T) {
		t.Parallel()
		sa, _, _ := newStreamTestAgent(t)
		require.False(t, sa.shouldGenerateTitle(session.Session{Title: "Manual name"}, shell))
		require.False(t, sa.shouldGenerateTitle(session.Session{Title: NewSessionTitle, TitleTranslation: "新会话"}, shell))
		require.True(t, sa.shouldGenerateTitle(session.Session{Title: DefaultSessionName}, shell))
	})

	for _, tc := range []struct {
		name   string
		rename bool
		title  *sessionTitle
		want   string
	}{
		{"success", false, &sessionTitle{text: message.BilingualText{Working: "Generated"}}, "Generated"},
		{"fallback", false, nil, DefaultSessionName},
		{"rename before success", true, &sessionTitle{text: message.BilingualText{Working: "Generated"}}, "Manual name"},
		{"rename before fallback", true, nil, "Manual name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sa, env, resolved := newStreamTestAgent(t)
			coord := &coordinator{sessions: env.sessions, rootExecutor: sa}
			ctx := t.Context()
			sess, err := env.sessions.Create(ctx, NewSessionTitle)
			require.NoError(t, err)
			_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{Role: message.User, Parts: shell[0].Parts})
			require.NoError(t, err)
			requested := make(chan context.Context, 1)
			sa.generateTitle = func(ctx context.Context, _ string, _ titleInput) { requested <- ctx }
			_, err = sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Prompt: "Explain the output", Agent: resolved})
			require.NoError(t, err)
			select {
			case titleCtx := <-requested:
				if tc.rename {
					require.NoError(t, env.sessions.Rename(ctx, sess.ID, "Manual name"))
				}
				require.NoError(t, coord.saveAutomaticTitle(titleCtx, sess.ID, tc.title))
			case <-time.After(5 * time.Second):
				t.Fatal("first prompt did not request a title")
			}
			after, err := env.sessions.Get(ctx, sess.ID)
			require.NoError(t, err)
			require.Equal(t, tc.want, after.Title)
		})
	}
}

func TestShellTitleRespectsRenameWhileGenerating(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		rename bool
		fail   bool
		want   string
	}{
		{"success", false, false, "Shell title"},
		{"fallback", false, true, DefaultSessionName},
		{"rename before success", true, false, "My title"},
		{"rename before fallback", true, true, "My title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			coord := newModelPrefTestCoordinator(t, nil)
			sess, err := coord.sessions.Create(t.Context(), NewSessionTitle)
			require.NoError(t, err)
			var requested atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requested.Store(true)
				// NOTE: Rename while the model response is still in flight.
				if tc.rename {
					if err := coord.sessions.Rename(t.Context(), sess.ID, "My title"); err != nil {
						t.Error(err)
					}
				}
				if tc.fail {
					http.Error(w, "failed", http.StatusBadRequest)
					return
				}
				writeTitleCompletion(w, "Shell title", 1, 1)
			}))
			defer server.Close()
			setMockProviderBaseURL(t, coord, server.URL)
			coord.GenerateTitle(WithInitialTitle(t.Context(), NewSessionTitle), sess.ID, "$ pwd")
			require.True(t, requested.Load())
			after, err := coord.sessions.Get(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Equal(t, tc.want, after.Title)
		})
	}
}

func userMessage(parts ...message.ContentPart) message.Message {
	return message.Message{Role: message.User, Parts: parts}
}

// TestOpeningPrompt pins which text a retried title is derived from: the
// first real prompt wins, a shell command only stands in when no prompt
// exists, and reminders and assistant output are never a source.
func TestOpeningPrompt(t *testing.T) {
	t.Parallel()

	shell := userMessage(message.ShellCommand{Command: "ls -la"})
	prompt := userMessage(message.TextContent{Text: "  help me fix a bug  "})
	reminder := userMessage(message.TextContent{Text: "<system-reminder>\nTodo list\n</system-reminder>"})
	assistant := message.Message{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "sure"}}}
	pasted := userMessage(
		message.TextContent{},
		message.BinaryContent{Path: "paste_1.txt", MIMEType: "text/plain; charset=utf-8", Data: []byte("stack trace: nil pointer\n")},
	)
	image := userMessage(
		message.TextContent{},
		message.BinaryContent{Path: "paste_1.png", MIMEType: "image/png", Data: []byte("fake-png-bytes")},
	)

	tests := []struct {
		name string
		msgs []message.Message
		want string
	}{
		{name: "empty session", want: ""},
		{name: "first prompt, trimmed", msgs: []message.Message{prompt}, want: "help me fix a bug"},
		{name: "prompt beats an earlier shell command", msgs: []message.Message{shell, prompt}, want: "help me fix a bug"},
		{name: "shell command when there is no prompt", msgs: []message.Message{shell}, want: "$ ls -la"},
		{name: "skips reminders", msgs: []message.Message{reminder, prompt}, want: "help me fix a bug"},
		{name: "ignores assistant text", msgs: []message.Message{assistant}, want: ""},
		{name: "blank prompt is not a prompt", msgs: []message.Message{userMessage(message.TextContent{Text: "   "})}, want: ""},
		{name: "text attachment stands in for a missing prompt", msgs: []message.Message{pasted}, want: "stack trace: nil pointer"},
		{name: "unsupported image is not a prompt", msgs: []message.Message{image}, want: ""},
		{name: "shell command when media is unsupported", msgs: []message.Message{image, shell}, want: "$ ls -la"},
		{name: "earliest message wins over a later prompt", msgs: []message.Message{pasted, prompt}, want: "stack trace: nil pointer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, titlePrompt{text: tt.want}, openingPrompt(tt.msgs, Model{}))
		})
	}
}

// TestCallTitlePrompt pins what the first turn of a session is titled
// from: the typed prompt when there is one, otherwise the opening of a
// text attachment. A large paste arrives as an attachment with no typed
// prompt, and used to leave the session on its placeholder title.
func TestCallTitlePrompt(t *testing.T) {
	t.Parallel()

	text := message.Attachment{FileName: "paste_1.txt", MimeType: "text/plain; charset=utf-8", Content: []byte("  stack trace: nil pointer\n")}
	image := message.Attachment{FileName: "paste_1.png", MimeType: "image/png", Content: []byte("fake-png-bytes")}
	long := message.Attachment{FileName: "paste_2.txt", MimeType: "text/plain", Content: []byte(strings.Repeat("a", 3*maxTitleAttachmentBytes))}
	split := message.Attachment{FileName: "paste_3.txt", MimeType: "text/plain", Content: []byte(strings.Repeat("a", maxTitleAttachmentBytes-1) + "é")}

	require.Equal(t, "fix it", callTitlePrompt(SessionAgentCall{Prompt: "fix it", Attachments: []message.Attachment{text}}))
	require.Equal(t, "stack trace: nil pointer", callTitlePrompt(SessionAgentCall{Attachments: []message.Attachment{text}}))
	require.Equal(t, "stack trace: nil pointer", callTitlePrompt(SessionAgentCall{Attachments: []message.Attachment{image, text}}))
	require.Empty(t, callTitlePrompt(SessionAgentCall{Attachments: []message.Attachment{image}}))
	require.Empty(t, callTitlePrompt(SessionAgentCall{}))
	require.Len(t, callTitlePrompt(SessionAgentCall{Attachments: []message.Attachment{long}}), maxTitleAttachmentBytes)
	require.Equal(t, strings.Repeat("a", maxTitleAttachmentBytes-1), callTitlePrompt(SessionAgentCall{Attachments: []message.Attachment{split}}),
		"a rune cut by the cap must be dropped, not sent as invalid UTF-8")
}

// TestHasUserTextMessageCountsTextAttachments pins that a session whose
// only user content is a pasted text file still counts as having a prompt
// to title, while an image-only or shell-only session does not.
func TestHasUserTextMessageCountsTextAttachments(t *testing.T) {
	t.Parallel()

	pasted := userMessage(
		message.TextContent{},
		message.BinaryContent{Path: "paste_1.txt", MIMEType: "text/plain", Data: []byte("stack trace")},
	)
	image := userMessage(
		message.TextContent{},
		message.BinaryContent{Path: "paste_1.png", MIMEType: "image/png", Data: []byte("fake-png-bytes")},
	)
	shell := userMessage(message.ShellCommand{Command: "ls -la"})

	require.True(t, hasUserTextMessage([]message.Message{pasted}))
	require.False(t, hasUserTextMessage([]message.Message{image}))
	require.False(t, hasUserTextMessage([]message.Message{shell}))
}

func createUserPrompt(t *testing.T, coord *coordinator, sessionID, text string) {
	t.Helper()
	_, err := coord.messages.Create(t.Context(), sessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	})
	require.NoError(t, err)
}

// TestRegenerateTitleWithoutAPromptKeepsTheTitle pins that a session with
// nothing to title is refused with a typed error and left untouched.
func TestRegenerateTitleWithoutAPromptKeepsTheTitle(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	sess, err := coord.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)

	require.ErrorIs(t, coord.RegenerateTitle(t.Context(), sess.ID, ""), ErrNoTitlePrompt)

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Original Title", after.Title)
}

// TestRegenerateTitleReportsProviderFailureAndKeepsTheTitle is the point
// of the manual retry: unlike the automatic path, a failed attempt must
// reach the caller and must not overwrite the title with the placeholder.
func TestRegenerateTitleReportsProviderFailureAndKeepsTheTitle(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	sess, err := coord.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "help me fix a bug")

	// The mock provider points at an unreachable address; bound the call
	// so the SDK's connection-retry backoff doesn't stall the test.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.Error(t, coord.RegenerateTitle(ctx, sess.ID, ""))

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Original Title", after.Title)
}

// TestRegenerateTitleReplacesThePlaceholder covers the recovery the
// command exists for: a session stuck on the placeholder title gets a
// real one, built from the prompt that opened it.
func TestRegenerateTitleReplacesThePlaceholder(t *testing.T) {
	t.Parallel()

	var body []byte
	server := commitCompletionServer(t, "Fix login bug", &body)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	sess, err := coord.sessions.Create(t.Context(), DefaultSessionName)
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")
	createUserPrompt(t, coord, sess.ID, "a later message that must not be titled")

	require.NoError(t, coord.RegenerateTitle(t.Context(), sess.ID, ""))

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Fix login bug", after.Title)
	require.Contains(t, string(body), "the login form rejects valid passwords")
	require.NotContains(t, string(body), "a later message that must not be titled")
}

// TestTitleRequestPrompt pins that guidance follows the content and that a
// blank one leaves the request exactly as the automatic title sends it.
func TestTitleRequestPrompt(t *testing.T) {
	t.Parallel()

	const plain = "Generate a concise title for the following content:\n\nfix the login form\n <think>\n\n</think>"
	require.Equal(t, plain, titleRequestPrompt("fix the login form", ""))
	require.Equal(t, plain, titleRequestPrompt("fix the login form", " \n\t"))
	require.Equal(t,
		"Generate a concise title for the following content:\n\nfix the login form\n\nTitle guidance from the user: name the CSS bug\n <think>\n\n</think>",
		titleRequestPrompt("fix the login form", "  name the CSS bug \n"))
}

func TestTitleUsesOpeningEditorContext(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord := newModelPrefTestCoordinator(t, nil)
	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if strings.HasPrefix(gjson.GetBytes(body, "messages|@reverse|0.content").String(), "Generate a concise title") {
			requests <- gjson.GetBytes(body, "messages.0.content").String()
		}
		writeTitleCompletion(w, "Coupon validation", 1, 1)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, coord, server.URL)
	sess, err := coord.sessions.Create(ctx, NewSessionTitle)
	require.NoError(t, err)
	editor := reminder.EditorNotice(reminder.EditorContext{
		ActiveFile:  "cart/coupon.go",
		Selection:   &reminder.EditorSelection{StartLine: 12, EndLine: 13, Text: "func validateCoupon() {\n// </vscode_context>"},
		RecentFiles: []string{"cart/cart.go"},
	})
	_, err = coord.Run(ctx, sess.ID, message.QueuedPrompt{Prompt: "Explain this function", Context: message.PromptContext(editor)})
	require.NoError(t, err)
	require.NoError(t, coord.WaitForTranslations(ctx, sess.ID))

	later := reminder.EditorNotice(reminder.EditorContext{ActiveFile: "unrelated.go"})
	createUserPrompt(t, coord, sess.ID, reminder.Wrap(later))
	createUserPrompt(t, coord, sess.ID, "A different question")
	require.NoError(t, coord.RegenerateTitle(ctx, sess.ID, "focus on validation"))

	require.Len(t, requests, 2)
	for range 2 {
		system := <-requests
		require.Contains(t, system, "<vscode_context>")
		require.Contains(t, system, "Active file: cart/coupon.go")
		require.Contains(t, system, "Selected lines 12-13")
		require.Contains(t, system, "validateCoupon")
		require.Contains(t, system, "cart/cart.go")
		require.Equal(t, 1, strings.Count(system, "</vscode_context>"))
		require.NotContains(t, system, "unrelated.go")
	}
}

func TestTitleMediaFiles(t *testing.T) {
	t.Parallel()
	model := Model{AttachmentFormats: AttachmentFormats{SupportsPDF: true, m4a: "audio/m4a", video: true}}
	image := message.BinaryContent{Path: "/private/screen.png", MIMEType: "image/png", Data: []byte("screenshot")}
	pdf := message.BinaryContent{Path: "/private/report.pdf", MIMEType: message.MIMEPDF, Data: []byte("%PDF-1.7")}
	audio := message.BinaryContent{MIMEType: message.MIMEM4A, Data: []byte("audio bytes")}
	video := message.BinaryContent{Path: "/private/trace.webm", MIMEType: message.MIMEWebM, Data: []byte("video bytes")}
	media := []message.BinaryContent{
		image, pdf, audio,
		{Path: "/private/paste.txt", MIMEType: "text/plain", Data: []byte("text excerpt")},
		{MIMEType: "application/octet-stream", Data: []byte("unknown")},
		{MIMEType: message.MIMEPDF},
		video,
	}
	want := []fantasy.FilePart{
		{Filename: "report.pdf", MediaType: message.MIMEPDF, Data: pdf.Data},
		{MediaType: "audio/m4a", Data: audio.Data},
		{Filename: "trace.webm", MediaType: message.MIMEWebM, Data: video.Data},
	}
	require.Equal(t, want, titleMediaFiles(model, media))
	model.CatwalkCfg.SupportsImages = true
	want = append([]fantasy.FilePart{{Filename: "screen.png", MediaType: "image/png", Data: image.Data}}, want...)
	require.Equal(t, want, titleMediaFiles(model, media))
	require.Equal(t, audio, media[2])
}

func TestTitleUsesOpeningImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		text                 string
		chatImages           bool
		titleImages          bool
		firstTitle           string
		wantFirstTitle       string
		wantAfterLaterPrompt string
	}{
		{name: "text and image retained for title even if chat omits image", text: "Explain this", titleImages: true, firstTitle: "Checkout screenshot", wantFirstTitle: "Checkout screenshot", wantAfterLaterPrompt: "Checkout screenshot"},
		{name: "image alone qualifies and a blank response is not retried automatically", chatImages: true, titleImages: true, wantFirstTitle: DefaultSessionName, wantAfterLaterPrompt: DefaultSessionName},
		{name: "unsupported image alone leaves room for the next prompt", chatImages: true, firstTitle: "Later topic", wantFirstTitle: NewSessionTitle, wantAfterLaterPrompt: "Later topic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			coord := newModelPrefTestCoordinator(t, nil)
			cfg := coord.cfg.Config()
			coder := cfg.Agents[config.AgentCoder]
			coder.Model = config.ModelSelection{Slot: config.SlotMain}
			cfg.Agents[config.AgentCoder] = coder

			requests := make(chan []byte, 4)
			var titleCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if gjson.GetBytes(body, "model").String() != "small-model" {
					writeTitleCompletion(w, "Chat reply", 1, 1)
					return
				}
				requests <- body
				title := "Regenerated title"
				if titleCalls.Add(1) == 1 {
					title = tc.firstTitle
				}
				writeTitleCompletion(w, title, 1, 1)
			}))
			t.Cleanup(server.Close)
			setMockProviderBaseURL(t, coord, server.URL)
			provider, ok := cfg.Providers.Get("mock")
			require.True(t, ok)
			for i := range provider.Models {
				m := &provider.Models[i]
				if m.ID == "small-model" {
					m.SupportsImages = tc.titleImages
				} else {
					m.SupportsImages = tc.chatImages
				}
			}
			cfg.Providers.Set("mock", provider)
			priceMockModels(t, coord)

			sess, err := coord.sessions.Create(ctx, NewSessionTitle)
			require.NoError(t, err)
			opening := message.Attachment{FileName: "checkout.png", MimeType: "image/png", Content: []byte("opening screenshot")}
			later := message.Attachment{FileName: "later.png", MimeType: "image/png", Content: []byte("later screenshot")}
			run := func(text, activeFile string, attachment message.Attachment) {
				t.Helper()
				editor := reminder.EditorNotice(reminder.EditorContext{ActiveFile: activeFile})
				_, err := coord.Run(ctx, sess.ID, message.QueuedPrompt{
					Prompt: text, Attachments: []message.Attachment{attachment}, Context: message.PromptContext(editor),
				})
				require.NoError(t, err)
				require.NoError(t, coord.WaitForTranslations(ctx, sess.ID))
			}
			run(tc.text, "checkout.go", opening)
			after, err := coord.sessions.Get(ctx, sess.ID)
			require.NoError(t, err)
			require.Equal(t, tc.wantFirstTitle, after.Title)
			wantCost := 0.002
			if tc.titleImages {
				wantCost += 0.002
			}
			require.InDelta(t, wantCost, after.Cost, 1e-9)
			if !tc.titleImages {
				require.ErrorIs(t, coord.RegenerateTitle(ctx, sess.ID, "do not call the model"), ErrNoTitlePrompt)
				require.Empty(t, requests)
			}
			run("Later topic", "other.go", later)
			after, err = coord.sessions.Get(ctx, sess.ID)
			require.NoError(t, err)
			require.Equal(t, tc.wantAfterLaterPrompt, after.Title)
			require.Len(t, requests, 1)
			require.NoError(t, coord.RegenerateTitle(ctx, sess.ID, "name the component"))
			after, err = coord.sessions.Get(ctx, sess.ID)
			require.NoError(t, err)
			require.Equal(t, "Regenerated title", after.Title)
			require.Len(t, requests, 2)
			for i := range 2 {
				body := <-requests
				system := gjson.GetBytes(body, "messages.0.content").String()
				content := gjson.GetBytes(body, "messages|@reverse|0.content")
				if tc.titleImages {
					require.Contains(t, system, "Use attached media")
					require.Contains(t, system, "checkout.go")
					require.NotContains(t, system, "other.go")
					images := content.Get(`#(type=="image_url")#`).Array()
					require.Len(t, images, 1)
					require.Equal(t, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(opening.Content), images[0].Get("image_url.url").String())
					content = content.Get(`#(type=="text").text`)
					require.NotContains(t, content.String(), "Later topic")
					if tc.text != "" {
						require.Contains(t, content.String(), tc.text)
					}
				} else {
					require.False(t, content.IsArray())
					require.NotContains(t, system, "Use attached media")
					require.Contains(t, system, "other.go")
					require.Contains(t, content.String(), "Later topic")
				}
				if i == 1 {
					require.Contains(t, content.String(), "Title guidance from the user: name the component")
				}
			}
		})
	}
}

func TestRegenerateTitleRestoresAudioOnResponses(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord := newModelPrefTestCoordinator(t, nil)
	cfg := coord.cfg.Config()
	var chatBody []byte
	chat := commitCompletionServer(t, "PDF report", &chatBody)
	t.Cleanup(chat.Close)
	setMockProviderBaseURL(t, coord, chat.URL)
	provider, ok := cfg.Providers.Get("mock")
	require.True(t, ok)
	provider.UseResponses = new(false)
	for i := range provider.Models {
		if provider.Models[i].ID == "small-model" {
			provider.Models[i].Attachments = config.AttachmentTypes{"audio", "pdf"}
		}
	}
	cfg.Providers.Set("mock", provider)

	sess, err := coord.sessions.Create(ctx, NewSessionTitle)
	require.NoError(t, err)
	pdf := []byte("%PDF-1.7\noriginal report")
	ogg := []byte("OggS\x00original audio")
	_, err = coord.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "Compare the recording and report"},
			message.BinaryContent{Path: "/private/report.pdf", MIMEType: message.MIMEPDF, Data: pdf},
			message.BinaryContent{Path: "/private/note.ogg", MIMEType: message.MIMEOgg, Data: ogg},
		},
	})
	require.NoError(t, err)

	require.NoError(t, coord.RegenerateTitle(ctx, sess.ID, ""))
	require.Contains(t, string(chatBody), base64.StdEncoding.EncodeToString(pdf))
	require.NotContains(t, string(chatBody), base64.StdEncoding.EncodeToString(ogg))
	require.NotContains(t, string(chatBody), "omitted")

	responses := newFakeResponsesServer(t, responsesTextEvents("resp_title", "Recording and report"))
	provider.BaseURL = responses.server.URL + "/v1"
	for i := range provider.Models {
		if provider.Models[i].ID == "small-model" {
			provider.Models[i].UseResponses = new(true)
		}
	}
	cfg.Providers.Set("mock", provider)
	require.NoError(t, coord.RegenerateTitle(ctx, sess.ID, ""))
	bodies := responses.recordedBodies()
	require.Len(t, bodies, 1)
	body, err := json.Marshal(bodies[0])
	require.NoError(t, err)
	content := gjson.GetBytes(body, `input.#(role=="user").content`)
	require.Contains(t, content.Get(`#(type=="input_text").text`).String(), "Compare the recording and report")
	require.Equal(t, "data:application/pdf;base64,"+base64.StdEncoding.EncodeToString(pdf), content.Get(`#(type=="input_file").file_data`).String())
	require.Equal(t, "report.pdf", content.Get(`#(type=="input_file").filename`).String())
	require.Equal(t, "data:audio/ogg;base64,"+base64.StdEncoding.EncodeToString(ogg), content.Get(`#(type=="input_audio").audio_url`).String())
}

func TestTitleRequestIncludesGitConflict(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	dir := coord.cfg.WorkingDir()
	git := func(args ...string) error {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		return cmd.Run()
	}
	commit := func(text, subject string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "checkout.go"), []byte(text), 0o644))
		require.NoError(t, git("add", "checkout.go"))
		require.NoError(t, git("commit", "-m", subject))
	}
	require.NoError(t, git("init", "-b", "main"))
	commit("original", "Initial checkout")
	require.NoError(t, git("branch", "discounts"))
	commit("main change", "Update checkout")
	require.NoError(t, git("switch", "discounts"))
	commit("branch change", "Apply coupons")
	require.Error(t, git("merge", "main"))

	var body []byte
	server := commitCompletionServer(t, "Checkout conflicts", &body)
	defer server.Close()
	setMockProviderBaseURL(t, coord, server.URL)
	sess, err := coord.sessions.Create(t.Context(), NewSessionTitle)
	require.NoError(t, err)
	coord.GenerateTitle(t.Context(), sess.ID, "Please resolve these conflicts")

	request := string(body)
	require.Contains(t, request, "Please resolve these conflicts")
	require.Contains(t, request, "<git_status>")
	require.Contains(t, request, "Current branch: discounts")
	require.Contains(t, request, "UU checkout.go")
	require.Contains(t, request, "Apply coupons")
	require.NotContains(t, request, "branch change")
}

// TestRegenerateTitleSendsTheGuidance covers the point of the optional
// prompt: what the user typed reaches the title agent next to the opening
// prompt, so the title can be steered.
func TestRegenerateTitleSendsTheGuidance(t *testing.T) {
	t.Parallel()

	var body []byte
	server := commitCompletionServer(t, "Login CSS bug", &body)
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	sess, err := coord.sessions.Create(t.Context(), DefaultSessionName)
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")

	require.NoError(t, coord.RegenerateTitle(t.Context(), sess.ID, "name the CSS bug"))

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Login CSS bug", after.Title)
	require.Contains(t, string(body), "the login form rejects valid passwords")
	require.Contains(t, string(body), "Title guidance from the user: name the CSS bug")
	require.NotContains(t, string(body), "<git_status>")
	require.NotContains(t, string(body), "<vscode_context>")
}

// writeTitleCompletion answers a chat-completions request with a streamed
// reply carrying content and a final usage chunk, so the title call has
// tokens to report.
func writeTitleCompletion(w http.ResponseWriter, content string, promptTokens, completionTokens int) {
	writeCompletionWithUsage(w, content, promptTokens, completionTokens, "stop")
}

func writeCompletionWithUsage(w http.ResponseWriter, content string, promptTokens, completionTokens int, finish string) {
	encoded, _ := json.Marshal(content)
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: "+`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"}}]}`+"\n\n")
	fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", encoded)
	fmt.Fprintf(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`+"\n\n", finish)
	fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n",
		promptTokens, completionTokens, promptTokens+completionTokens)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// priceMockModels gives every model of the shared mock provider a price,
// so a title call has a cost to report.
func priceMockModels(t *testing.T, coord *coordinator) {
	t.Helper()
	p, ok := coord.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	for i := range p.Models {
		p.Models[i].CostPer1MIn = 1000
		p.Models[i].CostPer1MOut = 1000
	}
	coord.cfg.Config().Providers.Set("mock", p)
}

// markBusy registers a running turn for sessionID on the coordinator's
// primary agent and returns a func that ends it.
func markBusy(t *testing.T, coord *coordinator, sessionID string) func() {
	t.Helper()
	sa, ok := coord.rootExecutor.(*sessionAgent)
	require.True(t, ok)
	ac := &activeCancel{cancel: func() {}}
	sa.activeRequests.Set(sessionID, ac)
	return func() { sa.activeRequests.CompareAndDelete(sessionID, ac) }
}

func TestRejectedTitleStillBilled(t *testing.T) {
	t.Parallel()
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newModelPrefTestCoordinator(t, nil)
			priceMockModels(t, c)
			parent, child := exploreChild(t, c)
			createUserPrompt(t, c, child, "first prompt")
			require.NoError(t, c.sessions.Rename(ctx, child, "Original"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeCompletionWithUsage(w, "Incomplete", 10, 5, "length")
			}))
			defer server.Close()
			setMockProviderBaseURL(t, c, server.URL)
			want := DefaultSessionName
			if manual {
				require.ErrorIs(t, c.RegenerateTitle(ctx, child, ""), ErrOutputTruncated)
				want = "Original"
			} else {
				c.GenerateTitle(ctx, child, "first prompt")
			}
			for _, id := range []string{parent, child} {
				sess, err := c.sessions.Get(ctx, id)
				require.NoError(t, err)
				require.InDelta(t, 0.015, sess.Cost, 1e-9)
				if id == child {
					require.Equal(t, want, sess.Title)
				}
			}
		})
	}
}

func TestAutomaticTitleSavedBeforeTranslation(t *testing.T) {
	t.Parallel()
	for _, shutdown := range []bool{true, false} {
		t.Run(fmt.Sprintf("shutdown=%t", shutdown), func(t *testing.T) {
			t.Parallel()
			c, id := translationCoordinator(t)
			priceMockModels(t, c)
			ctx := t.Context()
			started, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), "Generate a concise title") {
					writeTitleCompletion(w, "Login form", 10, 5)
					return
				}
				close(started)
				select {
				case <-release:
					writeTranslationCompletion(w, "登录表单")
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			defer resume()
			setMockProviderBaseURL(t, c, server.URL)
			c.startSessionTitle(WithInitialTitle(ctx, "session"), id, titleInput{text: "Fix login"})
			awaitScheduling(t, started)
			s, err := c.sessions.Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "Login form", s.Title)
			require.Equal(t, "English", s.TitleWorkingLanguage)
			require.InDelta(t, 0.015, s.Cost, 1e-9)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			require.ErrorIs(t, c.WaitForTranslations(cancelled, id), context.Canceled)
			want := s.Title
			if shutdown {
				c.CancelAll()
			} else {
				want = "My title"
				require.NoError(t, c.sessions.Rename(ctx, id, want))
				resume()
			}
			require.NoError(t, c.WaitForTranslations(ctx, id))
			s, err = c.sessions.Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, want, s.Title)
			require.Empty(t, s.TitleTranslation)
		})
	}
}

func TestRegenerationRejectsFailedGuidanceTranslation(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx := t.Context()
	createUserPrompt(t, c, id, "Fix login")
	original := message.BilingualText{Working: "Original", WorkingLanguage: "English", Communication: "原始标题"}
	require.NoError(t, c.sessions.RenameWithTranslation(ctx, id, original))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch requests.Add(1) {
		case 1:
			writeTranslationCompletion(w, " ")
		case 2:
			writeTranslationCompletion(w, "Focus on login")
		case 3:
			writeTitleCompletion(w, "Login", 1, 1)
		default:
			writeTranslationCompletion(w, "登录")
		}
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	require.ErrorContains(t, c.RegenerateTitle(ctx, id, "突出登录"), "translate title guidance")
	require.EqualValues(t, 1, requests.Load())
	s, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, original.Working, s.Title)
	require.Equal(t, original.WorkingLanguage, s.TitleWorkingLanguage)
	require.Equal(t, original.Communication, s.TitleTranslation)
	require.NoError(t, c.RegenerateTitle(ctx, id, "突出登录"))
	s, err = c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "登录", s.TitleTranslation)
}

func TestDetachedTitleBilledOnceAcrossTurnBoundary(t *testing.T) {
	t.Parallel()
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed=%t", delayed), func(t *testing.T) {
			t.Parallel()
			c := newModelPrefTestCoordinator(t, nil)
			priceMockModels(t, c)
			parent, child := exploreChild(t, c)
			ctx := t.Context()
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(started)
				<-release
				writeTitleCompletion(w, "A title", 10, 5)
			}))
			defer server.Close()
			defer unblock()
			setMockProviderBaseURL(t, c, server.URL)
			_, err := c.rollingUpCost(ctx, child, func() (*fantasy.AgentResult, error) {
				go func() {
					defer close(done)
					c.GenerateTitle(ctx, child, "prompt")
				}()
				awaitScheduling(t, started)
				if !delayed {
					unblock()
					awaitScheduling(t, done)
				}
				return nil, c.sessions.AddCost(ctx, child, 0.5)
			})()
			require.NoError(t, err)
			unblock()
			awaitScheduling(t, done)
			for _, id := range []string{child, parent} {
				sess, err := c.sessions.Get(ctx, id)
				require.NoError(t, err)
				require.InDelta(t, 0.515, sess.Cost, 1e-9)
				require.Zero(t, sess.PromptTokens)
				require.Zero(t, sess.CompletionTokens)
			}
		})
	}
}

func TestForegroundTitleBilledOnceThroughNestedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newModelPrefTestCoordinator(t, nil)
	root, parent := exploreChild(t, c)
	child := siblingChild(t, c, parent)
	sess, err := c.sessions.Get(ctx, child)
	require.NoError(t, err)
	agent, resolved := newMockAgent(t, "mock", 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		require.NoError(t, c.saveAutomaticTitle(ctx, call.SessionID, &sessionTitle{text: message.BilingualText{Working: "Title"}, cost: 0.25}))
		require.NoError(t, c.sessions.AddCost(ctx, call.SessionID, 0.5))
		return agentResultWithText("done"), nil
	})
	_, err = c.rollingUpCost(ctx, parent, func() (*fantasy.AgentResult, error) {
		outcome := c.executeSubAgent(ctx, sess, subAgentParams{Agent: agent, Resolved: resolved, SessionID: parent}, false)
		return nil, outcome.Err
	})()
	require.NoError(t, err)
	for _, id := range []string{child, parent, root} {
		stored, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, 0.75, stored.Cost)
	}
}

func TestIdleBranchOperationCostsReachParent(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"title", "summary", "rejected"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			c := newModelPrefTestCoordinator(t, nil)
			priceMockModels(t, c)
			parent, child := exploreChild(t, c)
			asBranch(t, c, child)
			createUserPrompt(t, c, child, "first prompt")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				text := "A title"
				if operation == "summary" {
					text = "<summary>accepted</summary>"
				}
				writeTitleCompletion(w, text, 10, 5)
			}))
			defer server.Close()
			setMockProviderBaseURL(t, c, server.URL)
			ctx := t.Context()
			want := 0.015
			switch operation {
			case "title":
				require.NoError(t, c.RegenerateTitle(ctx, child, ""))
			case "summary":
				require.NoError(t, c.Summarize(ctx, child))
			case "rejected":
				require.ErrorContains(t, c.Summarize(ctx, child), "missing <summary>")
				want *= summaryMaxAttempts
			}
			for _, id := range []string{child, parent} {
				sess, err := c.sessions.Get(ctx, id)
				require.NoError(t, err)
				require.InDelta(t, want, sess.Cost, 1e-9)
			}
		})
	}
}

// TestRegenerateTitleLeavesTheContextCountersAlone pins that the title
// call's tokens are not added to the session's token counters. Those hold
// the current context size, so adding to them on an idle session in the
// middle of its life inflates the context figure until the next turn.
func TestRegenerateTitleLeavesTheContextCountersAlone(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTitleCompletion(w, "Fix login bug", 120, 7)
	}))
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)
	priceMockModels(t, coord)

	sess, err := coord.sessions.Create(t.Context(), DefaultSessionName)
	require.NoError(t, err)
	sess.PromptTokens = 50000
	sess.CompletionTokens = 300
	_, err = coord.sessions.Save(t.Context(), sess)
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")

	require.NoError(t, coord.RegenerateTitle(t.Context(), sess.ID, ""))

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Fix login bug", after.Title)
	require.Equal(t, int64(50000), after.PromptTokens, "the title call must not grow the context size")
	require.Equal(t, int64(300), after.CompletionTokens, "the title call must not grow the context size")
	require.Positive(t, after.Cost, "the title call is still paid for, so its cost is recorded")
}

// TestRegenerateTitleRefusedWhileTheSessionIsBusy pins the guard at the
// coordinator, so a client that skips the UI check cannot bypass it. The
// refusal must come before the model call, which would be wasted.
func TestRegenerateTitleRefusedWhileTheSessionIsBusy(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeTitleCompletion(w, "Fix login bug", 1, 1)
	}))
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	sess, err := coord.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")
	defer markBusy(t, coord, sess.ID)()

	require.ErrorIs(t, coord.RegenerateTitle(t.Context(), sess.ID, ""), ErrSessionBusy)
	require.Zero(t, requests.Load(), "a refused request must not pay for a model call")

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Original Title", after.Title)
}

// TestRegenerateTitleLosesTheRaceToATurn covers the window the up-front
// check cannot: the session is idle when the request starts and busy by
// the time the model answers. Compaction writes the whole session row
// back when it finishes, so saving the title now would be undone.
func TestRegenerateTitleLosesTheRaceToATurn(t *testing.T) {
	t.Parallel()

	var endTurn func()
	coord := newModelPrefTestCoordinator(t, nil)
	sess, err := coord.sessions.Create(t.Context(), "Original Title")
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		endTurn = markBusy(t, coord, sess.ID)
		writeTitleCompletion(w, "Fix login bug", 10, 5)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, coord, server.URL)

	priceMockModels(t, coord)
	require.ErrorIs(t, coord.RegenerateTitle(t.Context(), sess.ID, ""), ErrSessionBusy)
	require.NotNil(t, endTurn, "the model must have been called before the session turned busy")
	endTurn()

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Original Title", after.Title)
	require.InDelta(t, 0.015, after.Cost, 1e-9)
}

func TestAutomaticTitleBillsFailedRename(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, env := newModelPrefTestCoordinatorEnv(t, nil)
	priceMockModels(t, c)
	parent, child := exploreChild(t, c)
	_, err := env.conn.ExecContext(ctx, `CREATE TRIGGER reject_generated_title BEFORE UPDATE OF title ON sessions
		WHEN NEW.title = 'Generated title' BEGIN SELECT RAISE(ABORT, 'rename refused'); END`)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTitleCompletion(w, "Generated title", 10, 5)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	c.GenerateTitle(ctx, child, "first prompt")
	for _, id := range []string{child, parent} {
		stored, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.InDelta(t, 0.015, stored.Cost, 1e-9)
		if id == child {
			require.Equal(t, DefaultSessionName, stored.Title)
		}
	}
}

func TestRegenerateTitleBillsFailedRename(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, env := newModelPrefTestCoordinatorEnv(t, nil)
	parent, child := exploreChild(t, c)
	createUserPrompt(t, c, child, "first prompt")
	before, err := c.sessions.Get(ctx, child)
	require.NoError(t, err)
	_, err = env.conn.ExecContext(ctx, `CREATE TRIGGER reject_rename BEFORE UPDATE OF title ON sessions
		BEGIN SELECT RAISE(ABORT, 'rename refused'); END`)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTitleCompletion(w, "New title", 10, 5)
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	priceMockModels(t, c)
	require.ErrorContains(t, c.RegenerateTitle(ctx, child, ""), "rename refused")
	after, err := c.sessions.Get(ctx, child)
	require.NoError(t, err)
	require.Equal(t, before.Title, after.Title)
	require.InDelta(t, 0.015, after.Cost, 1e-9)
	root, err := c.sessions.Get(ctx, parent)
	require.NoError(t, err)
	require.InDelta(t, 0.015, root.Cost, 1e-9)
}

// TestRegenerateTitleWaitsForTheAutomaticTitle pins that a regeneration
// cannot land while the first-prompt title call is still running. That
// call is detached from the turn and renames the session to the
// placeholder if it fails, which would undo the regenerated title.
func TestRegenerateTitleWaitsForTheAutomaticTitle(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRequest := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(entered)
			<-release
			writeTitleCompletion(w, "Automatic title", 1, 1)
			return
		}
		writeTitleCompletion(w, "Manual title", 1, 1)
	}))
	// NOTE: Deferred after server.Close so it runs first, because Close
	// blocks on the parked request.
	defer server.Close()
	defer releaseRequest()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)
	sess, err := coord.sessions.Create(t.Context(), DefaultSessionName)
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")

	done := make(chan struct{})
	go func() {
		defer close(done)
		coord.GenerateTitle(t.Context(), sess.ID, "the login form rejects valid passwords")
	}()
	<-entered

	require.ErrorIs(t, coord.RegenerateTitle(t.Context(), sess.ID, ""), ErrSessionBusy)
	require.Equal(t, int32(1), requests.Load(), "a refused request must not pay for a model call")

	releaseRequest()
	<-done

	require.NoError(t, coord.RegenerateTitle(t.Context(), sess.ID, ""), "the automatic title is finished, so the session is free again")
	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Manual title", after.Title)
}

// TestAutomaticTitleWaitsForARegeneration pins that the first-prompt title
// is not dropped because a manual regeneration is running. That
// regeneration can still fail, here because a turn starts, and then
// nothing else would ever name the session.
func TestAutomaticTitleWaitsForARegeneration(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRequest := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(entered)
			<-release
			writeTitleCompletion(w, "Manual title", 1, 1)
			return
		}
		writeTitleCompletion(w, "Automatic title", 1, 1)
	}))
	// NOTE: Deferred after server.Close so it runs first, because Close
	// blocks on the parked request.
	defer server.Close()
	defer releaseRequest()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)
	sess, err := coord.sessions.Create(t.Context(), DefaultSessionName)
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")

	regenerated := make(chan error, 1)
	go func() { regenerated <- coord.RegenerateTitle(t.Context(), sess.ID, "") }()
	<-entered
	defer markBusy(t, coord, sess.ID)()

	automatic := make(chan struct{})
	go func() {
		defer close(automatic)
		coord.GenerateTitle(t.Context(), sess.ID, "the login form rejects valid passwords")
	}()
	select {
	case <-automatic:
		require.FailNow(t, "the automatic title must wait for the regeneration instead of giving up")
	case <-time.After(100 * time.Millisecond):
	}

	releaseRequest()
	require.ErrorIs(t, <-regenerated, ErrSessionBusy, "the turn that started meanwhile makes the regeneration lose")
	<-automatic

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Automatic title", after.Title)
}

// TestAutomaticTitleKeepsARegeneratedTitleWhenItFails pins that an
// automatic title which had to wait for a regeneration does not undo it.
// The regeneration succeeds, then the automatic call fails, and its
// placeholder fallback would rename the session back to the default.
func TestAutomaticTitleKeepsARegeneratedTitleWhenItFails(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRequest := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(entered)
			<-release
			writeTitleCompletion(w, "Manual title", 1, 1)
			return
		}
		http.Error(w, "boom", http.StatusBadRequest)
	}))
	// NOTE: Deferred after server.Close so it runs first, because Close
	// blocks on the parked request.
	defer server.Close()
	defer releaseRequest()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)
	sess, err := coord.sessions.Create(t.Context(), DefaultSessionName)
	require.NoError(t, err)
	createUserPrompt(t, coord, sess.ID, "the login form rejects valid passwords")

	regenerated := make(chan error, 1)
	go func() { regenerated <- coord.RegenerateTitle(t.Context(), sess.ID, "") }()
	<-entered

	automatic := make(chan struct{})
	go func() {
		defer close(automatic)
		coord.GenerateTitle(t.Context(), sess.ID, "the login form rejects valid passwords")
	}()
	select {
	case <-automatic:
		require.FailNow(t, "the automatic title must wait for the regeneration")
	case <-time.After(100 * time.Millisecond):
	}

	releaseRequest()
	require.NoError(t, <-regenerated)
	<-automatic
	require.GreaterOrEqual(t, requests.Load(), int32(2), "the automatic title must have tried and failed")

	after, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Manual title", after.Title)
}

// TestTitleClaimsAwaitGivesUpWhenTheContextEnds pins that waiting for a
// session's title never outlives the caller.
func TestTitleClaimsAwaitGivesUpWhenTheContextEnds(t *testing.T) {
	t.Parallel()

	var claims titleClaims
	require.True(t, claims.claim("s1"))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	waited, err := claims.await(ctx, "s1")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, waited, "the session was held, so the caller did have to wait")

	claims.release("s1")
	waited, err = claims.await(t.Context(), "s1")
	require.NoError(t, err, "a released session can be claimed again")
	require.False(t, waited, "nobody held it, so there was nothing to wait for")
	require.False(t, claims.claim("s1"), "the second owner holds it now")
}
