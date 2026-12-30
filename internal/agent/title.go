package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/x/ansi"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
)

const NewSessionTitle = "New Session"

func (a *sessionAgent) shouldGenerateTitle(sess session.Session, msgs []message.Message) bool {
	if sess.TitleTranslation != "" || (!a.isSubAgent && sess.Title != NewSessionTitle && sess.Title != DefaultSessionName) {
		return false
	}
	return a.generateTitle != nil && !hasUserTextMessage(msgs)
}

type initialTitleKey struct{}

// NOTE: The fallback must respect manual renames too.
func WithInitialTitle(ctx context.Context, title string) context.Context {
	return context.WithValue(ctx, initialTitleKey{}, title)
}

// ErrNoTitlePrompt reports that there is no prompt the title model can use.
var ErrNoTitlePrompt = errors.New("session has no prompt to title")

// sessionTitle is a title the title agent produced, together with what
// producing it cost.
type sessionTitle struct {
	text       message.BilingualText
	cost       float64
	translator *translator
}

func (t *sessionTitle) translate(ctx context.Context, sessionID string) {
	if t.translator != nil && ctx.Err() == nil {
		t.text.Communication = t.translator.translateTitle(ctx, sessionID, t.text.Working, toCommunicationLanguage)
	}
}

// titleClaims records the sessions whose title is being written, so the
// automatic first-prompt title and a manual regeneration never run for
// the same session at once. The zero value is ready to use.
//
// Each held session maps to a channel that release closes, which is what
// lets await sleep until the owner is done.
type titleClaims struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// claim reports whether the caller now owns sessionID's title, without
// waiting. A caller that gets true must call release.
func (t *titleClaims) claim(sessionID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.claimLocked(sessionID)
}

// await blocks until the caller owns sessionID's title or ctx ends. It
// reports whether another owner held the title first. A caller that gets
// a nil error must call release.
func (t *titleClaims) await(ctx context.Context, sessionID string) (waited bool, err error) {
	for {
		t.mu.Lock()
		if t.claimLocked(sessionID) {
			t.mu.Unlock()
			return waited, nil
		}
		owner := t.held[sessionID]
		t.mu.Unlock()

		waited = true
		select {
		case <-owner:
		case <-ctx.Done():
			return waited, ctx.Err()
		}
	}
}

func (t *titleClaims) claimLocked(sessionID string) bool {
	if _, taken := t.held[sessionID]; taken {
		return false
	}
	if t.held == nil {
		t.held = make(map[string]chan struct{})
	}
	t.held[sessionID] = make(chan struct{})
	return true
}

func (t *titleClaims) release(sessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if owner, ok := t.held[sessionID]; ok {
		close(owner)
		delete(t.held, sessionID)
	}
}

type titleInput struct {
	text            string
	editor          message.PromptContext
	media           []message.BinaryContent
	priorMediaTypes []string
}

type titlePrompt struct {
	text   string
	editor message.PromptContext
	files  []fantasy.FilePart
}

func (p titlePrompt) isEmpty() bool {
	return p.text == "" && len(p.files) == 0
}

func (input titleInput) forModel(model Model) titlePrompt {
	for _, mime := range input.priorMediaTypes {
		if titleMediaType(model, mime) != "" {
			return titlePrompt{}
		}
	}
	return titlePrompt{text: input.text, editor: input.editor, files: titleMediaFiles(model, input.media)}
}

func titleMediaType(model Model, mime string) string {
	if model.CatwalkCfg.SupportsImages && strings.HasPrefix(mime, "image/") {
		return mime
	}
	return model.AttachmentFormats.wireMIME(mime)
}

func titleMediaFiles(model Model, media []message.BinaryContent) []fantasy.FilePart {
	var files []fantasy.FilePart
	for _, part := range media {
		mime := titleMediaType(model, part.MIMEType)
		if mime == "" || len(part.Data) == 0 {
			continue
		}
		var name string
		if part.Path != "" {
			name = filepath.Base(part.Path)
		}
		files = append(files, fantasy.FilePart{Filename: name, MediaType: mime, Data: part.Data})
	}
	return files
}

func priorTitleMediaTypes(msgs []message.Message) []string {
	var types []string
	for _, msg := range msgs {
		if msg.Role != message.User || msg.IsReminder() {
			continue
		}
		for _, part := range msg.BinaryContent() {
			mime := part.MIMEType
			if len(part.Data) > 0 && (strings.HasPrefix(mime, "image/") || message.IsPDFOrRecordingMIME(mime)) {
				types = append(types, mime)
			}
		}
	}
	return types
}

func (c *coordinator) startSessionTitle(ctx context.Context, sessionID string, input titleInput) {
	ctx, finish := c.translations.trackTitle(ctx, sessionID)
	if finish == nil {
		return
	}
	go func() {
		defer finish()
		c.generateSessionTitle(ctx, sessionID, input)
	}()
}

// generateSessionTitle is the callback a session agent fires on the
// first user prompt of a session. The session agent decides when a
// title is needed; which model and prompt produce it stays here.
//
// There is exactly one attempt. The old small-then-large fallback chain
// paid for a second LLM call to rescue a title, which is not worth it:
// the deferred fallback below already guarantees every session gets a
// name. RegenerateTitle is the manual retry for when that attempt fails.
func (c *coordinator) generateSessionTitle(ctx context.Context, sessionID string, input titleInput) {
	if input.text == "" && len(input.media) == 0 {
		return
	}
	// NOTE: A regeneration in flight owns the title and may still fail, so
	// this waits its turn instead of giving up.
	waited, err := c.titles.await(ctx, sessionID)
	if err != nil {
		slog.Warn("Gave up waiting to title the session", "sessionID", sessionID, "error", err)
		return
	}
	defer c.titles.release(sessionID)

	// NOTE: A failed title attempt still needs a name, even during shutdown.
	skipFallback := waited
	defer func() {
		// NOTE: Whoever held the title first already left it named or on
		// the placeholder, so a placeholder written now could only replace
		// a title they saved.
		if skipFallback {
			return
		}
		fallbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.saveAutomaticTitle(fallbackCtx, sessionID, nil); err != nil {
			slog.Error("Failed to save fallback session title", "error", err)
		}
	}()

	title, err := c.requestSessionTitle(ctx, sessionID, input.forModel, "")
	if errors.Is(err, ErrNoTitlePrompt) {
		skipFallback = true
		return
	}
	if err != nil {
		slog.Error("Failed to generate session title", "error", err)
		return
	}

	// NOTE: A completed generation must reach storage even during shutdown.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), translationWriteTimeout)
	err = c.saveAutomaticTitle(writeCtx, sessionID, &title)
	cancel()
	if err != nil {
		slog.Error("Failed to save session title", "error", err)
		return
	}
	skipFallback = true
	title.translate(ctx, sessionID)
	if title.text.Communication != "" {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), translationWriteTimeout)
		defer cancel()
		if err := c.sessions.RenameIfProvisional(writeCtx, sessionID, title.text.Working, title.text); err != nil {
			slog.Error("Failed to save session title translation", "error", err)
		}
	}
}

// NOTE: Only the final check and write need to exclude manual renames.
func (c *coordinator) saveAutomaticTitle(ctx context.Context, sessionID string, title *sessionTitle) error {
	// NOTE: A billing error must not trigger a fallback rename.
	if title != nil {
		if err := c.recordTitleCost(ctx, sessionID, title.cost); err != nil {
			slog.Error("Failed to record automatic title cost", "error", err)
		}
	}
	text := message.BilingualText{Working: DefaultSessionName}
	if title != nil {
		text = title.text
	}
	if initial, guarded := ctx.Value(initialTitleKey{}).(string); guarded {
		unlock, ok := c.LockSession(ctx, sessionID)
		if !ok {
			return ErrSessionBusy
		}
		defer unlock()
		return c.sessions.RenameIfProvisional(ctx, sessionID, initial, text)
	}
	return c.sessions.RenameWithTranslation(ctx, sessionID, text)
}

// RegenerateTitle names a session again from the prompt that opened it.
// A non-blank guidance tells the title agent what the title should focus
// on or how it should read.
//
// NOTE: Unlike generateSessionTitle it reports failure to the caller and
// leaves the current title untouched, so a retry can never replace a
// good title with the placeholder.
func (c *coordinator) RegenerateTitle(ctx context.Context, sessionID, guidance string) error {
	// NOTE: Refusing up front spares a model call whose result could not
	// be saved.
	if c.IsSessionBusy(sessionID) || !c.titles.claim(sessionID) {
		return ErrSessionBusy
	}
	defer c.titles.release(sessionID)

	msgs, err := c.messages.List(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list session messages: %w", err)
	}
	if len(msgs) == 0 {
		return ErrNoTitlePrompt
	}

	title, err := c.requestSessionTitle(ctx, sessionID, func(model Model) titlePrompt {
		return openingPrompt(msgs, model)
	}, guidance)
	if err != nil {
		return err
	}
	title.translate(ctx, sessionID)
	// NOTE: A rejected rename still consumed a provider response.
	return errors.Join(
		c.saveRegeneratedTitle(ctx, sessionID, title.text),
		c.recordTitleCost(ctx, sessionID, title.cost),
	)
}

// NOTE: Keep a turn from starting between the busy check and rename.
func (c *coordinator) saveRegeneratedTitle(ctx context.Context, sessionID string, title message.BilingualText) error {
	if unlock, ok := c.LockSession(ctx, sessionID); ok {
		defer unlock()
	}
	if c.IsSessionBusy(sessionID) {
		return ErrSessionBusy
	}
	if err := c.sessions.RenameWithTranslation(ctx, sessionID, title); err != nil {
		return fmt.Errorf("save session title: %w", err)
	}
	return nil
}

func (c *coordinator) recordTitleCost(ctx context.Context, sessionID string, cost float64) error {
	if cost == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	defer c.trackCost(ctx, sessionID, "")()
	if err := c.sessions.AddCost(ctx, sessionID, cost); err != nil {
		return fmt.Errorf("save session title cost: %w", err)
	}
	return nil
}

func openingPrompt(msgs []message.Message, model Model) titlePrompt {
	var firstShellCommand string
	for i, msg := range msgs {
		if msg.Role != message.User || msg.IsReminder() {
			continue
		}
		opening := titlePrompt{text: messageTitleText(msg), files: titleMediaFiles(model, msg.BinaryContent())}
		if !opening.isEmpty() {
			// NOTE: Later turns may refer to a different file or selection.
			opening.editor = message.LastPromptContext(msgs[:i])
			return opening
		}
		if firstShellCommand == "" {
			if cmds := msg.ShellCommands(); len(cmds) > 0 {
				firstShellCommand = "$ " + cmds[0].Command
			}
		}
	}
	return titlePrompt{text: firstShellCommand}
}

// maxTitleAttachmentBytes caps how much of a text attachment a title is
// derived from.
//
// NOTE: A pasted file can run to megabytes, and the title agent only needs
// its opening to name it.
const maxTitleAttachmentBytes = 4096

// attachmentTitleText returns the opening of data when mimeType marks it
// as text, and "" otherwise.
func attachmentTitleText(mimeType string, data []byte) string {
	if !strings.HasPrefix(mimeType, "text/") {
		return ""
	}
	data = data[:min(len(data), maxTitleAttachmentBytes)]
	// NOTE: The cap can split a multi-byte rune at its end.
	return strings.TrimSpace(strings.ToValidUTF8(string(data), ""))
}

// callTitlePrompt returns the text a turn's title is derived from: the
// working prompt, or the opening of the first text attachment when the user
// sent attachments alone, as a large paste does.
func callTitlePrompt(call SessionAgentCall) string {
	if call.Prompt != "" {
		return call.Prompt
	}
	for _, attachment := range call.Attachments {
		if text := attachmentTitleText(attachment.MimeType, attachment.Content); text != "" {
			return text
		}
	}
	return ""
}

// NOTE: The original input is for display, not for the title model.
func messageTitleText(msg message.Message) string {
	if text := strings.TrimSpace(msg.Content().Text); text != "" {
		return text
	}
	for _, binary := range msg.BinaryContent() {
		if text := attachmentTitleText(binary.MIMEType, binary.Data); text != "" {
			return text
		}
	}
	return ""
}

// titleRequestPrompt is the message the title agent is asked to name. A
// blank guidance adds nothing to it.
//
// NOTE: The guidance sits after the content, not inside it, because the
// title agent treats the content as data and ignores instructions found
// there.
func titleRequestPrompt(content, guidance string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Generate a concise title for the following content:\n\n%s\n", content)
	if guidance = strings.TrimSpace(guidance); guidance != "" {
		fmt.Fprintf(&b, "\nTitle guidance from the user: %s\n", guidance)
	}
	b.WriteString(" <think>\n\n</think>")
	return b.String()
}

func (c *coordinator) requestSessionTitle(ctx context.Context, sessionID string, selectPrompt func(Model) titlePrompt, guidance string) (sessionTitle, error) {
	// NOTE: An unreadable session should not prevent titling.
	host := c.instanceFor(ctx, sessionID)
	if host.Agent.ID == "" {
		slog.Warn("Failed to resolve the session's agent for titling; using the configured title model",
			"sessionID", sessionID)
	}
	factory := c.models()
	active, model, err := factory.resolveInternalModel(ctx, config.AgentTitle, host)
	if err != nil {
		return sessionTitle{}, fmt.Errorf("resolve the title agent: %w", err)
	}
	input := selectPrompt(model)
	if input.isEmpty() {
		return sessionTitle{}, ErrNoTitlePrompt
	}
	systemPrompt, err := factory.buildInternalPrompt(ctx, active.Agent, model, prompt.WithExtra(map[string]any{
		"EditorContext":  input.editor,
		"HasAttachments": len(input.files) > 0,
	}))
	if err != nil {
		return sessionTitle{}, fmt.Errorf("build the title prompt: %w", err)
	}
	providerCfg, _ := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	systemPromptPrefix := providerCfg.SystemPromptPrefix

	tr, enabled := c.newTranslator()
	if enabled {
		systemPrompt += "\nWrite the title in " + tr.policy.WorkingLanguage + "."
		if strings.TrimSpace(guidance) != "" {
			guidance, err = tr.translateText(ctx, translationRequest{sessionID: sessionID, direction: toWorkingLanguage}, guidance)
			if err != nil {
				return sessionTitle{}, fmt.Errorf("translate title guidance: %w", err)
			}
		}
	}
	streamCall := fantasy.AgentStreamCall{
		Prompt:          titleRequestPrompt(input.text, guidance),
		Files:           input.files,
		Headers:         sessionHeaders(sessionID),
		ProviderOptions: speedOnlyOptions(providerCfg, model.CatwalkCfg),
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = prependSystemPromptPrefix(opts.Messages, systemPromptPrefix)
			return callCtx, prepared, nil
		},
	}

	agent := fantasy.NewAgent(
		model.Model,
		fantasy.WithSystemPrompt(systemPrompt+"\n /no_think"),
		fantasy.WithMaxOutputTokens(titleMaxTokens(active.Agent, model)),
		fantasy.WithUserAgent(userAgent),
		fantasy.WithStreamIdleTimeout(streamIdleTimeout),
	)
	resp, err := agent.Stream(withModelSession(ctx, sessionID), streamCall)
	var cost float64
	if resp != nil {
		cost = model.billedCost(model.usageCost(resp.TotalUsage), addOpenrouterCosts(nil, resp.Steps))
	}
	if err == nil && OutputTruncated(resp) {
		err = ErrOutputTruncated
	}
	if err != nil {
		// NOTE: Neither title writer sees a rejected response.
		return sessionTitle{}, errors.Join(fmt.Errorf("generate the title: %w", err), c.recordTitleCost(ctx, sessionID, cost))
	}

	title := strings.ReplaceAll(ResponseText(resp), "\n", " ")

	// Remove thinking tags if present.
	title = thinkTagRegex.ReplaceAllString(title, "")
	title = orphanThinkTagRegex.ReplaceAllString(title, "")

	title = strings.TrimSpace(title)
	if title == "" {
		if input.text == "" {
			return sessionTitle{}, errors.Join(errors.New("title model returned an empty title"), c.recordTitleCost(ctx, sessionID, cost))
		}
		// LLM returned empty content. Use the prompt itself as a
		// fallback title, truncated to 50 chars, before resorting to
		// the generic default.
		fallback := strings.ReplaceAll(input.text, "\n", " ")
		fallback = strings.TrimSpace(fallback)
		if len(fallback) > 50 {
			fallback = ansi.Truncate(fallback, 50, "…")
		}
		title = cmp.Or(fallback, DefaultSessionName)
	}

	result := sessionTitle{text: message.BilingualText{Working: title}, cost: cost}
	if enabled {
		result.text.WorkingLanguage = tr.policy.WorkingLanguage
		result.translator = &tr
	}
	return result, nil
}

// titleMaxTokens honours the agent's configured cap, falling back to the
// model's own default. A reasoning model needs room for its thinking
// budget on top of the handful of tokens a title costs, so a cap that
// small would make it hit FinishReasonLength every time.
func titleMaxTokens(agentCfg config.Agent, model Model) int64 {
	if model.CatwalkCfg.CanReason {
		return model.CatwalkCfg.DefaultMaxTokens
	}
	if agentCfg.MaxTokens != nil && *agentCfg.MaxTokens > 0 {
		return *agentCfg.MaxTokens
	}
	return model.CatwalkCfg.DefaultMaxTokens
}
