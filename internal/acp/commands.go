package acp

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/message"
)

// slashCommand is one entry of the editor's "/" menu. Exactly one of custom,
// prompt and builtin is set. A custom command that carries a skill is a
// skill.
type slashCommand struct {
	name    string
	custom  *commands.CustomCommand
	prompt  *commands.MCPPrompt
	builtin *builtinCommand
}

// expansion is what a slash command turns a prompt into. Most commands give
// the text and files for a model turn. A built-in that answers by itself
// sets act instead, and its result is the reply shown to the editor.
type expansion struct {
	text        string
	attachments []message.Attachment
	act         func(ctx context.Context) (string, error)
	command     string
}

func (c slashCommand) skill() bool {
	return c.custom != nil && c.custom.Skill != nil
}

func (c slashCommand) arguments() []commands.Argument {
	switch {
	case c.prompt != nil:
		return c.prompt.Arguments
	case c.builtin != nil:
		return c.builtin.args
	default:
		return c.custom.Arguments
	}
}

func (c slashCommand) description() string {
	switch {
	case c.builtin != nil:
		return c.builtin.description
	case c.prompt != nil:
		return cmp.Or(c.prompt.Description, c.prompt.Title, "Prompt from MCP server "+c.prompt.ClientID)
	case c.skill():
		return cmp.Or(c.custom.Skill.Description, "Skill")
	default:
		return "Custom command"
	}
}

// inputHint is what the editor shows before the user has typed anything
// after the command name. It is empty when the command takes no input.
func (c slashCommand) inputHint() string {
	args := c.arguments()
	switch {
	case c.skill():
		return "what to do with this skill (optional)"
	case len(args) == 0:
		return ""
	case len(args) == 1:
		return cmp.Or(args[0].Title, args[0].ID)
	default:
		parts := make([]string, len(args))
		for i, a := range args {
			parts[i] = a.ID + "=value"
		}
		return strings.Join(parts, " ")
	}
}

type commandSnapshot struct {
	commands  []slashCommand
	available []protocol.AvailableCommand
}

// NOTE: Invalidations never wait for a filesystem walk or an editor write.
type commandCatalog struct {
	ws           Workspace
	changed      chan struct{}
	localDirty   atomic.Bool
	promptsDirty atomic.Bool

	mu      sync.Mutex
	local   []commands.CustomCommand
	current commandSnapshot
}

func newCommandCatalog(ws Workspace) *commandCatalog {
	return &commandCatalog{ws: ws, changed: make(chan struct{}, 1)}
}

func (c *commandCatalog) invalidateLocal() {
	c.localDirty.Store(true)
	c.invalidatePrompts()
}

func (c *commandCatalog) invalidatePrompts() {
	c.promptsDirty.Store(true)
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *commandCatalog) snapshot(ctx context.Context) commandSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.promptsDirty.Swap(false) && c.current.commands != nil {
		return c.current
	}
	if c.localDirty.Swap(false) || c.current.commands == nil {
		custom, err := c.ws.ListCustomCommands(ctx)
		if err != nil {
			slog.Warn("Failed to load custom commands", "error", err)
		}
		entries, skillsErr := c.ws.ListSkills(ctx)
		if skillsErr != nil {
			slog.Warn("Failed to load skill commands", "error", skillsErr)
		}
		if err != nil || skillsErr != nil {
			c.localDirty.Store(true)
			c.promptsDirty.Store(true)
		}
		c.local = append(custom, commands.FromSkillCatalog(entries)...)
	}
	prompts, err := c.ws.ListMCPPrompts(ctx)
	if err != nil {
		slog.Warn("Failed to load MCP prompts", "error", err)
		c.promptsDirty.Store(true)
	}
	cmds := mergeCommands(c.local, prompts)
	c.current = commandSnapshot{commands: cmds, available: availableCommands(cmds)}
	return c.current
}

func mergeCommands(custom []commands.CustomCommand, prompts []commands.MCPPrompt) []slashCommand {
	var out []slashCommand
	seen := make(map[string]struct{})
	add := func(c slashCommand) {
		if c.name == "" || strings.ContainsFunc(c.name, unicode.IsSpace) {
			return
		}
		if _, dup := seen[c.name]; dup {
			return
		}
		seen[c.name] = struct{}{}
		out = append(out, c)
	}

	for _, c := range builtinCommands() {
		add(c)
	}
	for i := range custom {
		add(slashCommand{name: custom[i].Name, custom: &custom[i]})
	}

	// NOTE: Stable order prevents spurious updates for map-backed prompts.
	slices.SortFunc(prompts, func(a, b commands.MCPPrompt) int { return cmp.Compare(a.ID, b.ID) })
	for i := range prompts {
		add(slashCommand{name: prompts[i].ID, prompt: &prompts[i]})
	}
	return out
}

func availableCommands(cmds []slashCommand) []protocol.AvailableCommand {
	out := make([]protocol.AvailableCommand, len(cmds))
	for i, c := range cmds {
		out[i] = protocol.AvailableCommand{Name: c.name, Description: c.description(), InputHint: c.inputHint()}
	}
	return out
}

func (c *commandCatalog) advertiseChanges(ctx context.Context, client protocol.Client, reg *registry) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.changed:
			for _, s := range reg.all() {
				s.cmdMu.Lock()
				if s.cmdOpen {
					list := c.snapshot(ctx).available
					// NOTE: Reloading a session can replace it during the scan.
					if current, _ := reg.get(s.id); current == s {
						sendCommands(ctx, client, s, list)
					}
				}
				s.cmdMu.Unlock()
			}
		}
	}
}

// openCommands makes a session eligible for command updates and sends it
// its first list.
//
// NOTE: A session stays closed until the editor can route updates for it.
// For session/new that is after the response is written, so an MCP event
// that lands earlier must not send, or the update would be dropped and
// remembered as delivered. The list is read under the lock, so a change
// between reading and sending cannot leave an older list behind.
func (c *commandCatalog) openCommands(ctx context.Context, client protocol.Client, s *liveSession) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	s.cmdOpen = true
	sendCommands(ctx, client, s, c.snapshot(ctx).available)
}

// sendCommands needs s.cmdMu. An empty list is only sent to replace a
// longer one.
func sendCommands(ctx context.Context, c protocol.Client, s *liveSession, list []protocol.AvailableCommand) {
	if slices.Equal(s.commands, list) {
		return
	}
	err := c.SessionUpdate(ctx, protocol.SessionNotification{
		SessionID: s.id,
		Update:    protocol.AvailableCommandsUpdate{Commands: list},
	})
	if err != nil {
		slog.Warn("Failed to send available commands", "session_id", s.id, "error", err)
		return
	}
	s.commands = list
}

// expandCommand turns a prompt that starts with a known /command into what
// the TUI would have sent for it, plus any files the command attaches.
// Anything else is returned unchanged, because a leading slash is as likely
// to be a path.
func (c *commandCatalog) expandCommand(ctx context.Context, sessionID, text string) (expansion, error) {
	name, input, ok := splitCommand(text)
	if !ok {
		return expansion{text: text}, nil
	}
	cmds := c.snapshot(ctx).commands
	i := slices.IndexFunc(cmds, func(c slashCommand) bool { return c.name == name })
	if i < 0 {
		return expansion{text: text}, nil
	}
	return cmds[i].expand(ctx, c.ws, sessionID, input)
}

func splitCommand(text string) (name, input string, ok bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "/")
	if !ok || body == "" {
		return "", "", false
	}
	name, rest, _ := cutSpace(body)
	return name, strings.TrimSpace(rest), true
}

// expand mirrors the TUI. A custom command has its placeholders filled in,
// a skill is attached as a markdown file next to what the user typed, an MCP
// prompt is fetched from its server, and a built-in does what its palette
// entry does.
func (c slashCommand) expand(ctx context.Context, ws Workspace, sessionID, input string) (expansion, error) {
	switch {
	case c.builtin != nil:
		if len(c.builtin.args) == 0 && input != "" {
			return expansion{}, invalidParams("/%s takes no input", c.name)
		}
		values, err := bindArguments(c.builtin.args, input)
		if err != nil {
			return expansion{}, c.usageError(err)
		}
		exp, err := c.builtin.run(ws, sessionID, values)
		exp.command = c.name
		return exp, err

	case c.skill():
		content, res, err := ws.ReadSkill(ctx, c.custom.Skill.SkillFilePath)
		if err != nil {
			return expansion{}, internalError("read skill /%s: %v", c.name, err)
		}
		name := cmp.Or(res.Name, c.custom.Skill.Name)
		skill := message.Attachment{FilePath: name, FileName: name, MimeType: "text/markdown", Content: content}
		return expansion{text: input, attachments: []message.Attachment{skill}}, nil

	case c.prompt != nil:
		values, err := bindArguments(c.arguments(), input)
		if err != nil {
			return expansion{}, c.usageError(err)
		}
		text, err := ws.GetMCPPrompt(c.prompt.ClientID, c.prompt.PromptID, values)
		if err != nil {
			return expansion{}, internalError("run /%s: %v", c.name, err)
		}
		if strings.TrimSpace(text) == "" {
			return expansion{}, internalError("/%s returned no text", c.name)
		}
		return expansion{text: text}, nil

	default:
		values, err := bindArguments(c.arguments(), input)
		if err != nil {
			return expansion{}, c.usageError(err)
		}
		text := substituteArguments(c.custom.Content, values)
		if len(c.arguments()) == 0 && input != "" {
			text += "\n\n" + input
		}
		return expansion{text: text}, nil
	}
}

func (c slashCommand) usageError(err error) error {
	return invalidParams("/%s: %v. Usage: /%s %s", c.name, err, c.name, c.inputHint())
}

// bindArguments maps the text after a command name onto its arguments. One
// argument takes the whole text. Several take NAME=value pairs, where a
// value with spaces is wrapped in double quotes.
func bindArguments(args []commands.Argument, input string) (map[string]string, error) {
	switch len(args) {
	case 0:
		return nil, nil
	case 1:
		if input != "" {
			return map[string]string{args[0].ID: input}, nil
		}
		if args[0].Required {
			return nil, fmt.Errorf("%s is required", cmp.Or(args[0].Title, args[0].ID))
		}
		return nil, nil
	}

	pairs, err := parseKeyValues(input)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(pairs))
	for key, value := range pairs {
		i := slices.IndexFunc(args, func(a commands.Argument) bool { return strings.EqualFold(a.ID, key) })
		if i < 0 {
			return nil, fmt.Errorf("unknown argument %s", key)
		}
		values[args[i].ID] = value
	}
	for _, a := range args {
		if _, ok := values[a.ID]; !ok && a.Required {
			return nil, fmt.Errorf("%s is required", a.ID)
		}
	}
	return values, nil
}

func parseKeyValues(input string) (map[string]string, error) {
	out := make(map[string]string)
	for rest := strings.TrimSpace(input); rest != ""; rest = strings.TrimSpace(rest) {
		key, value, ok := strings.Cut(rest, "=")
		if !ok || key == "" || strings.ContainsFunc(key, unicode.IsSpace) {
			field, _, _ := cutSpace(rest)
			return nil, fmt.Errorf("expected NAME=value, got %q", field)
		}
		if quoted, ok := strings.CutPrefix(value, `"`); ok {
			text, after, closed := strings.Cut(quoted, `"`)
			if !closed {
				return nil, fmt.Errorf("missing closing quote for %s", key)
			}
			out[key], rest = text, after
			continue
		}
		out[key], rest, _ = cutSpace(value)
	}
	return out, nil
}

func cutSpace(s string) (before, after string, found bool) {
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], s[i:], true
	}
	return s, "", false
}

// substituteArguments fills in $NAME placeholders in one pass, longest name
// first, so $FILE cannot eat the start of $FILENAME and a value that
// contains another placeholder is left alone.
func substituteArguments(content string, values map[string]string) string {
	if len(values) == 0 {
		return content
	}
	names := slices.SortedFunc(maps.Keys(values), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	pairs := make([]string, 0, 2*len(names))
	for _, name := range names {
		pairs = append(pairs, "$"+name, values[name])
	}
	return strings.NewReplacer(pairs...).Replace(content)
}
