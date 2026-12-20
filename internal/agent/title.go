package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/charmbracelet/x/ansi"
)

const NewSessionTitle = "New Session"

func (a *sessionAgent) shouldGenerateTitle(title string, msgs []message.Message) bool {
	if !a.isSubAgent && title != NewSessionTitle && title != DefaultSessionName {
		return false
	}
	return a.generateTitle != nil && !hasUserTextMessage(msgs)
}

type initialTitleKey struct{}

// NOTE: The fallback must respect manual renames too.
func WithInitialTitle(ctx context.Context, title string) context.Context {
	return context.WithValue(ctx, initialTitleKey{}, title)
}

// ErrNoTitlePrompt reports that a session holds no user prompt or shell
// command to derive a title from.
var ErrNoTitlePrompt = errors.New("session has no prompt to title")

// sessionTitle is a title the title agent produced, together with what
// producing it cost.
type sessionTitle struct {
	text             string
	promptTokens     int64
	completionTokens int64
	cost             float64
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

// generateSessionTitle is the callback a session agent fires on the
// first user prompt of a session. The session agent decides when a
// title is needed; which model and prompt produce it stays here.
//
// There is exactly one attempt. The old small-then-large fallback chain
// paid for a second LLM call to rescue a title, which is not worth it:
// the deferred fallback below already guarantees every session gets a
// name. RegenerateTitle is the manual retry for when that attempt fails.
func (c *coordinator) generateSessionTitle(ctx context.Context, sessionID, userPrompt string) {
	if userPrompt == "" {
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

	// Ensure the session always gets a title even if every path below
	// fails or the context is cancelled before we finish.
	var titleSaved bool
	defer func() {
		// NOTE: Whoever held the title first already left it named or on
		// the placeholder, so a placeholder written now could only replace
		// a title they saved.
		if titleSaved || waited {
			return
		}
		fallbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.saveAutomaticTitle(fallbackCtx, sessionID, nil); err != nil {
			slog.Error("Failed to save fallback session title", "error", err)
		}
	}()

	title, err := c.requestSessionTitle(ctx, sessionID, userPrompt, "")
	if err != nil {
		slog.Error("Failed to generate session title", "error", err)
		return
	}

	// Atomically update only title and usage fields to avoid overriding other
	// concurrent session updates.
	if err := c.saveAutomaticTitle(ctx, sessionID, &title); err != nil {
		slog.Error("Failed to save session title and usage", "error", err)
		return
	}
	titleSaved = true
}

// NOTE: Only the final check and write need to exclude manual renames.
func (c *coordinator) saveAutomaticTitle(ctx context.Context, sessionID string, title *sessionTitle) error {
	if initial, guarded := ctx.Value(initialTitleKey{}).(string); guarded {
		unlock, ok := c.LockSession(ctx, sessionID)
		if !ok {
			return ErrSessionBusy
		}
		defer unlock()
		sess, err := c.sessions.Get(ctx, sessionID)
		if err != nil {
			return err
		}
		if sess.Title != initial {
			if title != nil && title.cost != 0 {
				return c.sessions.AddCost(ctx, sessionID, title.cost)
			}
			return nil
		}
	}
	if title == nil {
		return c.sessions.Rename(ctx, sessionID, DefaultSessionName)
	}
	return c.sessions.UpdateTitleAndUsage(ctx, sessionID, title.text, title.promptTokens, title.completionTokens, title.cost)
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
	prompt := openingPrompt(msgs)
	if prompt == "" {
		return ErrNoTitlePrompt
	}

	title, err := c.requestSessionTitle(ctx, sessionID, prompt, guidance)
	if err != nil {
		return err
	}
	return c.saveRegeneratedTitle(ctx, sessionID, title)
}

// saveRegeneratedTitle stores a regenerated title and the cost of
// producing it.
//
// NOTE: The write happens under the session's dispatch lock because a turn
// or a compaction saves the whole session row when it finishes, so a title
// written while one is running would be reverted. The lock keeps one from
// starting between the busy check and the write.
//
// NOTE: The token counters are not touched. They hold the session's current
// context size, which the title call has no part in.
func (c *coordinator) saveRegeneratedTitle(ctx context.Context, sessionID string, title sessionTitle) error {
	if unlock, ok := c.LockSession(ctx, sessionID); ok {
		defer unlock()
	}
	if c.IsSessionBusy(sessionID) {
		return ErrSessionBusy
	}
	if err := c.sessions.Rename(ctx, sessionID, title.text); err != nil {
		return fmt.Errorf("save session title: %w", err)
	}
	if title.cost == 0 {
		return nil
	}
	if err := c.sessions.AddCost(ctx, sessionID, title.cost); err != nil {
		return fmt.Errorf("save session title cost: %w", err)
	}
	return nil
}

// openingPrompt returns the text a session's title is derived from: its
// first real user prompt, or failing that its first shell command in the
// form generateSessionTitle is given. It returns "" when the session has
// neither.
func openingPrompt(msgs []message.Message) string {
	var firstShellCommand string
	for _, msg := range msgs {
		if msg.Role != message.User || msg.IsReminder() {
			continue
		}
		if text := messageTitleText(msg); text != "" {
			return text
		}
		if firstShellCommand == "" {
			if cmds := msg.ShellCommands(); len(cmds) > 0 {
				firstShellCommand = "$ " + cmds[0].Command
			}
		}
	}
	return firstShellCommand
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
// typed prompt, or the opening of the first text attachment when the user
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

// messageTitleText returns what a user message offers a title: its typed
// text, or the opening of its first text attachment.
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

// requestSessionTitle asks the title agent to name a conversation that
// opened with userPrompt, steered by guidance when it is not blank. It
// persists nothing.
func (c *coordinator) requestSessionTitle(ctx context.Context, sessionID, userPrompt, guidance string) (sessionTitle, error) {
	// Titling runs on behalf of the session, so it inherits that
	// session's model where the two share a model role. An unreadable
	// session degrades to plain config resolution rather than failing
	// the title.
	host := c.instanceFor(ctx, sessionID)
	if host.Agent.ID == "" {
		slog.Warn("Failed to resolve the session's agent for titling; using the configured title model",
			"sessionID", sessionID)
	}
	active, model, systemPrompt, err := c.models().resolveInternalAgent(ctx, config.AgentTitle, host)
	if err != nil {
		return sessionTitle{}, fmt.Errorf("resolve the title agent: %w", err)
	}
	providerCfg, _ := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	systemPromptPrefix := providerCfg.SystemPromptPrefix

	streamCall := fantasy.AgentStreamCall{
		Prompt:          titleRequestPrompt(userPrompt, guidance),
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
	if err != nil {
		return sessionTitle{}, fmt.Errorf("generate the title: %w", err)
	}
	if resp.Response.FinishReason == fantasy.FinishReasonLength {
		return sessionTitle{}, errors.New("title generation hit the output token limit")
	}

	title := strings.ReplaceAll(resp.Response.Content.Text(), "\n", " ")

	// Remove thinking tags if present.
	title = thinkTagRegex.ReplaceAllString(title, "")
	title = orphanThinkTagRegex.ReplaceAllString(title, "")

	title = strings.TrimSpace(title)
	if title == "" {
		// LLM returned empty content. Use the prompt itself as a
		// fallback title, truncated to 50 chars, before resorting to
		// the generic default.
		fallback := strings.ReplaceAll(userPrompt, "\n", " ")
		fallback = strings.TrimSpace(fallback)
		if len(fallback) > 50 {
			fallback = ansi.Truncate(fallback, 50, "…")
		}
		title = cmp.Or(fallback, DefaultSessionName)
	}

	// Calculate usage and cost.
	var costOverride *float64
	for _, step := range resp.Steps {
		stepCost := openrouterCost(step.ProviderMetadata)
		if stepCost != nil {
			newCost := *stepCost
			if costOverride != nil {
				newCost += *costOverride
			}
			costOverride = &newCost
		}
	}

	cost := model.usageCost(resp.TotalUsage)

	// Use override cost if available (e.g., from OpenRouter).
	if costOverride != nil {
		cost = *costOverride
	}

	// Skip cost accumulation
	if model.FlatRate {
		cost = 0
	}

	return sessionTitle{
		text:             title,
		promptTokens:     resp.TotalUsage.InputTokens + resp.TotalUsage.CacheCreationTokens,
		completionTokens: resp.TotalUsage.OutputTokens,
		cost:             cost,
	}, nil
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
