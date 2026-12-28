# Angela Development Guide

## Project Overview

Angela is a fork of Crush which is a terminal-based AI coding assistant built in Go by
[Charm](https://charm.land). It connects to LLMs and gives them tools to read,
write, and execute code. It supports multiple providers (Anthropic, OpenAI,
Gemini, Bedrock, Copilot, MiniMax, Vercel, and more), integrates with
LSPs for code intelligence, and supports extensibility via MCP servers and
agent skills.

The module path is `github.com/NaturalSelect/angela`.

## Architecture

```
main.go                            CLI entry point (cobra via internal/cmd)
internal/
  app/app.go                       Top-level wiring: DB, config, agents, LSP, MCP, events
  cmd/                             CLI commands (root, run, commit, session, agent, acp, config,
                                    login, logout, models, stats, logs, dirs, projects, pprof,
                                    update-providers, upgrade, vacuum)
  config/
    config.go                      Config struct, context file paths, agent definitions
    load.go                        angela.json loading and validation
    provider.go                    Provider configuration and model resolution
  agent/
    agent.go                       SessionAgent: runs LLM conversations per session
    coordinator.go                 Coordinator: manages named agents ("coder", "explore", "general",
                                    "web-fetch", "plan", "co-design", "deep-research") and
                                    resolves the "compact" agent that summarizes sessions
    hooked_tool.go                 Decorator that runs PreToolUse hooks before tool execution
    prompts.go                     Loads Go-template system prompts
    agenttest/                     Test helpers for Coordinator construction (mock providers)
    notify/                        Agent lifecycle notification events (done, error, auth, SSO)
    prompt/                        System prompt template engine (Go templates + runtime data)
    templates/                     System prompt templates (coder.md.tpl, explore.md.tpl, plan.md.tpl, etc.)
    tools/                         All built-in tools (bash, edit, read, grep, glob, etc.)
      mcp/                         MCP client integration
  acp/                             Agent Client Protocol agent for editors (`angela acp`, stdio)
    protocol/                      Angela's own ACP types and ports (no SDK imports)
    caelis/                        The only package allowed to import the ACP SDK (depguard)
  workspace/                       Workspace interface the TUI consumes, and its in-process
                                    AppWorkspace (acp and cmd declare or hold what they need)
  remote/                           Remote control listener, pairing protocol and connection modes
  hookevents/                      Canonical hook event names (lets config and hooks share them
                                    without an import cycle)
  hooks/                           Hook engine: runs user shell commands on hook events
    hooks.go                       Decision types, aggregation logic, event constants
    runner.go                      Parallel hook execution, timeout, dedup
    input.go                       Stdin payload builder, env vars, stdout parsing (Angela + Claude Code compat)
  session/session.go               Session CRUD backed by SQLite
  message/                         Message model and content types
  db/                              SQLite via sqlc, with migrations
    sql/                           Raw SQL queries (consumed by sqlc)
    migrations/                    Schema migrations
  lsp/                             LSP client manager, auto-discovery, on-demand startup
  ui/                              Bubble Tea v2 TUI (see internal/ui/AGENTS.md)
  permission/                      Tool permission checking and allow-lists
    shellscan/                     Shell command AST scanner for permission decisions
  sandbox/                         OS-level isolation for the process and the commands it runs
                                    (Landlock, Seatbelt, Docker detection)
  containermcp/                    Runs MCP servers in Docker or Podman containers: resolves the
                                    engine endpoint, translates `angela.json` or compose files
                                    into a container group, opens a stdio session, and tells the
                                    sandbox which engine socket to allow
  editorapproval/                  External-editor diff review, built on vscodemcp
  editorcontext/                   Tracks the active file, selection and recently active files of a
                                    VS Code window through a vscodemcp `Watch` session; feeds the
                                    editor notice in `reminder` and the TUI header
  vscodemcp/                       Client for VS Code's Copilot Chat private MCP endpoint (lock file
                                    discovery, all six upstream tools: `open_diff`, `close_diff`,
                                    `get_vscode_info`, `get_selection`, `get_diagnostics` and
                                    `update_session_name`), `Watch`, a long-lived session that
                                    receives the pushed `selection_changed`, `diagnostics_changed`
                                    and `add_file_reference` notifications, plus `Open`, which
                                    shows a single file through the `code` CLI; `vscodemcptest/`
                                    holds the fake server
  skills/                          Skill file discovery and loading
    builtin/                       Embedded builtin skills (setup, hooks, config, jq, etc.)
  shell/                           Bash command execution with background job support
  commands/                        Slash commands and MCP prompt discovery & parsing
  question/                        Interactive user question service via PubSub
  reminder/                        System prompt <system-reminder> injection (todo, skills, MCP)
  event/                           Telemetry (PostHog)
  pubsub/                          Internal pub/sub for cross-component messaging
  filetracker/                     Tracks files touched per session
  undo/                            Reverts the last turn's file edits, messages and sub-sessions
  imagegen/                        Image generation and editing through fantasy's OpenAI image model
  images/                          SQLite storage for images produced by the image tools
  scratch/                         Data-directory folders that hold only regenerable files
                                    (tool-output, webfetch, mcp-media, viewer) and the
                                    age-guarded sweep behind `angela vacuum`; writers take
                                    their folder names from here
  history/                         Per-session file version history (the before and after
                                    contents that undo and the file viewer read)
  projects/                        Recent projects tracking & persistence
  oauth/                           OAuth2 token models & credential persistence (Copilot, MCP)
  discover/                        Local LLM service auto-discovery (Ollama, LM Studio, etc.)
  toolnames/                       Built-in tool name constants (breaks import cycles)
  websearch/                       Web search engine abstraction: Router fallback chain,
                                    multi-engine merge, time range parsing (see engines/
                                    for the bing/ddg/exa/tavily/... implementations)
  browserhttp/                     Shared HTTP client and Chrome User-Agent for fetch and web
                                    search tools
  diff/                            Unified diff text generation & line stats
  diffdetect/                      Detect unified diff format markers in text
  branchdiff/                      Gathers the commit subjects, diffstat and diff of one branch
                                    against another through a caller-supplied git runner (behind
                                    `angela describe` and the TUI `/describe`)
  stagedcommit/                    Git conventions for reading and committing staged changes in the CLI and TUI
  clipboard/                       Cross-platform clipboard read/write (text + PNG)
  log/                             Structured logging (slog + lumberjack rotation), plus the debug
                                    HTTP client that logs model traffic. It passes a response body
                                    through as it arrives and logs it on close, and it never reads
                                    a 101 upgrade body, which is a live WebSocket connection
  env/                             Environment variable abstraction (testable)
  home/                            Home directory & XDG config path resolution
  lock/                            Cross-process advisory file locking
  version/                         App version, commit SHA, build ID
  update/                          GitHub release update checker and the engine behind
                                    `angela upgrade` (version selection, cosign-verified
                                    checksums, download, binary or package-manager install)
  ansiext/                         ANSI control char escaping for safe terminal display
  csync/                           Concurrency-safe generic collections (Map, Slice, etc.)
  filepathext/                     Cross-platform filepath utilities (SmartJoin, glob prefix)
  fsext/                           Extended filesystem utilities (find-up, ownership, ignore)
  stringext/                       String utilities (capitalize, normalize, base64 check)
  dns/                             Android/Termux DNS resolver fallback config
  herdr/                           herdr terminal multiplexer integration (status reporting)
  profiling/                       Per-process pprof endpoint on a private Unix socket / named
                                    pipe, the client behind `angela pprof`, and in-process
                                    capture behind the TUI "Export Profile" command (no TCP port)
lib/
  paintbrush/                      Vendored go-ansi-paintbrush (image to ANSI blocks), patched
                                    to wait for its result collector; keep upstream's MIT license
                                    and the Fira Mono OFL license in assets/OFL.txt
```

### Key Dependency Roles

- **`charm.land/fantasy`**: LLM provider abstraction layer. Handles protocol
  differences between Anthropic, OpenAI, Gemini, etc. Used in `internal/app`
  and `internal/agent`.
- **`charm.land/bubbletea/v2`**: TUI framework powering the interactive UI.
- **`charm.land/lipgloss/v2`**: Terminal styling.
- **`charm.land/glamour/v2`**: Markdown rendering in the terminal.
- **`charm.land/catwalk`**: Snapshot/golden-file testing for TUI components.
- **`sqlc`**: Generates Go code from SQL queries in `internal/db/sql/`.

### Key Patterns

- **Config is a Service**: accessed via `config.Service`, not global state.
- **Tools are self-documenting**: each tool has a `.go` implementation and a
  `.md` description file in `internal/agent/tools/`.
- **System prompts are Go templates**: `internal/agent/templates/*.md.tpl`
  with runtime data injected.
- **Prompt changes**: Exercise restraint. Make only the smallest change needed
  to achieve the intended behavior.
- **Context files**: Angela reads AGENTS.md, ANGELA.md, CLAUDE.md, GEMINI.md
  (plus `CLAUDE.local.md`, `ANGELA.local.md`, `Angela.local.md` and
  `angela.local.md`) from the working directory for
  project-specific instructions. It also reads `~/.config/angela/ANGELA.md`
  and `~/.config/AGENTS.md` by default for instructions that apply to every
  project (`options.global_context_paths`; see `internal/config/load.go`
  and `internal/agent/prompt/prompt.go`).
- **Config format**: `angela.json` (or `.angela.json`) is the only config
  format. Files are discovered from the system path, the global config and
  data directories, and by walking up from the working directory to the git
  worktree root, then deep-merged with the layer closest to the project
  winning. See `internal/config/load.go`.
- **Persistence**: SQLite + sqlc. All queries live in `internal/db/sql/`,
  generated code in `internal/db/`. Migrations in `internal/db/migrations/`.
- **Pub/sub**: `internal/pubsub` for decoupled communication between agent,
  UI, and services.
- **UI boundary**: only `internal/ui/**` and `internal/cmd/**` may import
  `internal/ui`. Core packages stay UI-free; the `ui-boundary` depguard rule
  in `.golangci.yml` enforces it. `angela run` hands its spinner to
  `app.RunNonInteractive` through `app.SpinnerFunc`. Likewise,
  `internal/app`, `internal/workspace` and `internal/acp` do not import
  Bubble Tea (the `tea-boundary` rule); events travel as plain values and
  `app.ForwardEvents` hands them to a callback that `internal/cmd` points at
  the `tea.Program`.
- **Hooks**: User-defined shell commands in `angela.json`
  that fire before tool execution. The engine (`internal/hooks/`) is
  independent of fantasy and agent — it takes inputs, runs commands,
  returns decisions. The `hookedTool` decorator in
  `internal/agent/hooked_tool.go` wraps tools at the coordinator level.
  Hooks run before permission checks. See `docs/hooks/README.md` for the user-facing
  protocol. **Experimental**: the hook config format and behavior carry no
  compatibility guarantee and may change or be removed in a future release.
- **CGO disabled**: builds with `CGO_ENABLED=0` and
  `GOEXPERIMENT=greenteagc`.

## Build/Test/Lint Commands

- **Build**: `go build .` or `go run .`
- **Test**: `task test` or `go test ./...` (run single test:
  `go test ./internal/agent/prompt -run TestPrompt_BuildRendersContextFiles`)
- **Update Golden Files**: `go test ./... -update` (regenerates `.golden`
  files when test output changes)
  - Update specific package:
    `go test ./internal/ui/diffview -update` (in this case,
    we're updating "diffview")
- **Lint**: `task lint:fix`
- **Format**: `task fmt` (`gofumpt -w .`)
- **Modernize**: `task modernize` (runs `modernize` which makes code
  simplifications)
- **Dev**: `task dev` (runs with profiling enabled)
- **Install**: `task install` (builds and installs the binary)
- **Schema**: `task schema` (generates `schema.json` for config validation)
- **SQLC**: `task sqlc` (regenerates Go code from SQL queries)

### Live model tests

Tests named `TestLive*` in `internal/agent/` call real model endpoints. They
skip themselves when their variables are unset, so `go test ./...` never needs
a key. Each endpoint takes a base URL, an API key and an optional model.

| Variables                                                                        | Endpoint                                      |
| -------------------------------------------------------------------------------- | --------------------------------------------- |
| `ANGELA_TEST_RESPONSES_BASE_URL`, `ANGELA_TEST_RESPONSES_API_KEY`, `ANGELA_TEST_RESPONSES_MODEL` | An OpenAI Responses API endpoint |
| `ANGELA_TEST_ANTHROPIC_BASE_URL`, `ANGELA_TEST_ANTHROPIC_API_KEY`, `ANGELA_TEST_ANTHROPIC_MODEL` | An endpoint that accepts the message-threads beta |

- Run them with `go test -count=1 -run '^TestLive' -v ./internal/agent/`. They
  spend real tokens.
- `.github/workflows/live.yml` runs them on pushes to main, on manual runs and
  on non-draft pull requests. A fork PR waits for a maintainer to approve it
  in the `fork-pr` environment first (`ai-checks.yml`, one approval for both
  reviews, docs and live tests). A missing secret fails the job instead of
  skipping the tests.
- Keep keys in the git-ignored `.env` and never print them.
- The VCR cassettes behind `TestCoderAgent` are a separate matter. They replay
  offline. `scripts/record.sh` re-records them through
  `ANGELA_TEST_RECORD_API_KEY` and `ANGELA_TEST_RECORD_BASE_URL`. The
  cassettes record a local placeholder URL, never the gateway. Ordinary test
  runs need neither. Editing a builtin skill's `name` or
  `description` changes the system prompt and invalidates every cassette.

## Code Style Guidelines

- **Imports**: Use `goimports` formatting, group stdlib, external, internal
  packages.
- **Formatting**: Use gofumpt (stricter than gofmt), enabled in
  golangci-lint.
- **Naming**: Standard Go conventions — PascalCase for exported, camelCase
  for unexported.
- **Types**: Prefer explicit types, use type aliases for clarity (e.g.,
  `type AgentName string`).
- **Error handling**: Return errors explicitly, use `fmt.Errorf` for
  wrapping.
- **Context**: Always pass `context.Context` as first parameter for
  operations.
- **Interfaces**: Define interfaces in consuming packages, keep them small
  and focused.
- **Structs**: Use struct embedding for composition, group related fields.
- **Constants**: Use typed constants with iota for enums, group in const
  blocks.
- **Testing**: Use testify's `require` package, parallel tests with
  `t.Parallel()`, `t.SetEnv()` to set environment variables. Always use
  `t.Tempdir()` when in need of a temporary directory. This directory does
  not need to be removed.
- **JSON tags**: Use snake_case for JSON field names.
- **File permissions**: Use octal notation (0o755, 0o644) for file
  permissions.
- **Log messages**: Log messages must start with a capital letter (e.g.,
  "Failed to save session" not "failed to save session").
  - This is enforced by `task lint:log` which runs as part of `task lint`.
- **Comments**: End comments in periods unless comments are at the end of the
  line.

## Testing with Mock Providers

When writing tests that involve provider configurations, use the mock
providers to avoid API calls:

```go
func TestYourFunction(t *testing.T) {
    // Enable mock providers for testing
    originalUseMock := config.UseMockProviders
    config.UseMockProviders = true
    defer func() {
        config.UseMockProviders = originalUseMock
        config.ResetProviders()
    }()

    // Reset providers to ensure fresh mock data
    config.ResetProviders()

    // Your test code here - providers will now return mock data
    providers := config.Providers()
    // ... test logic
}
```

## Formatting

- ALWAYS format any Go code you write.
  - First, try `gofumpt -w .`.
  - If `gofumpt` is not available, use `goimports`.
  - If `goimports` is not available, use `gofmt`.
  - You can also use `task fmt` to run `gofumpt -w .` on the entire project,
    as long as `gofumpt` is on the `PATH`.

## Comments

- Comments that live on their own lines should start with capital letters and
  end with periods. Wrap comments at 78 columns.

## Committing

- ALWAYS use semantic commits (`fix:`, `feat:`, `chore:`, `refactor:`,
  `docs:`, `sec:`, etc).
- Try to keep commits to one line, not including your attribution. Only use
  multi-line commits when additional context is truly necessary.

## Working on the TUI (UI)

Anytime you need to work on the TUI, read `internal/ui/AGENTS.md` before
starting work.

## Styling System

The styling system lives in `internal/ui/styles/` and is organized into
three layers:

- **`quickstyle.go`**: The stable base theme builder. `quickStyle(opts)`
  constructs a `Styles` struct from `quickStyleOpts` — a palette of
  design tokens (primary, secondary, fgBase, bgBase, success, error, etc.).
  `quickStyle` must be fully token-driven: never hardcode specific
  `charmtone.*` colors here (except Chroma syntax highlighting, which is
  pending tokenization). This lets any theme reuse the base without
  inheriting Charmtone-specific colors.
- **`themes.go`**: Defines concrete themes. Each theme function (e.g.
  `CharmtonePantera`) calls `quickStyle` with its palette, then applies
  theme-specific overrides as needed.
- **`styles.go`**: Defines the `Styles` struct and its documentation —
  the shape of what `quickStyle` produces.

**Adding theme-specific overrides**: When a style genuinely needs a
color that doesn't fit the token model (e.g. the bang prompt uses
Salt/Hazy/Larple), keep `quickStyle` on the closest semantic token and
override only the differing colors in the theme function:

```go
func CharmtonePantera() Styles {
	s := quickStyle(quickStyleOpts{ /* palette */ })

	// Override only the colors that differ from the token defaults.
	s.Editor.PromptBangIconFocused = s.Editor.PromptBangIconFocused.
		Foreground(charmtone.Salt).
		Background(charmtone.Hazy)

	return s
}
```

**Adding a new theme**: Add a function in `themes.go` that returns the
result of `quickStyle` with a `quickStyleOpts` palette (plus any needed
overrides).
