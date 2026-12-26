---
name: angela-setup
description: Use when a new user needs help setting up Angela from scratch — choosing a provider, configuring API keys, selecting models, setting permissions, adding MCP servers, and tuning options. Guides the user through each step interactively.
---

# Angela Setup Guide

You are guiding a new user through Angela's initial configuration. Walk
through the steps below **in order**, asking one question at a time. Skip
sections the user says they don't need. Run `angela dirs` and check the
existing settings before editing. Unless the user asks for project config,
use the global directory (`~/.config/angela` by default or `$ANGELA_GLOBAL_CONFIG`).
Angela trusts both global files: shared `angela.json`, then private
`.angela.json`. Project and workspace settings can override them.

Update the highest-priority definition of the full key in the chosen scope.
New global keys default to the shared file. To keep a static API key private,
define `providers.<id>.api_key` in the private file **before** the user saves
it through Angela. A private provider name or endpoint alone isn't enough.

## Step 1 — Choose a Provider

Ask the user which LLM provider they want to use. Common options:

| Provider | `type` | Needs `base_url`? | Needs `api_key`? |
| --- | --- | --- | --- |
| Anthropic | `anthropic` | No (default works) | Yes (`ANTHROPIC_API_KEY`) |
| OpenAI | `openai` | No (default works) | Yes (`OPENAI_API_KEY`) |
| Google Gemini | `google` | No | Yes (`GEMINI_API_KEY`) |
| OpenRouter | `openrouter` | No (the catalog supplies `https://openrouter.ai/api/v1`) | Yes (`OPENROUTER_API_KEY`) |
| AWS Bedrock | `bedrock` | No | No (uses AWS credentials; `aws_auth_refresh` can run a refresh command) |
| GitHub Copilot | (built-in) | No | No — run `angela login copilot` instead |
| Ollama (local) | `ollama` | Yes: `http://localhost:11434/v1` | No |
| Any OpenAI-compatible | `openai-compat` | Yes | Usually yes |

Guide the user to set the API key via an environment variable and reference
it with shell expansion (`$VAR` or `${VAR:?message}`). Never write raw API
keys into config files. **GitHub Copilot is the exception**: tell the user to
run `angela login copilot` (or `angela login -f copilot` to force
re-authentication) instead. Provider and MCP OAuth tokens go only in
`.oauth.json` in the global config directory. Never open or edit that file.
Legacy `providers.<id>.oauth`, a matching `api_key` and `mcp.<name>.oauth_token`
are ignored, not migrated. Have the user remove them manually, rotate exposed
credentials and sign in again.
`angela logout copilot` removes the stored credentials again (`-f` skips the
confirmation prompt).

`type` also accepts `vercel`, `azure`, `google-vertex`, `litellm`, `llamacpp`,
`lmstudio`, and `omlx` for less common setups — see
`angela://skills/angela-config/reference/providers.md` for the full provider
field reference.

```json
{
  "providers": {
    "anthropic": {
      "type": "anthropic",
      "api_key": "${ANTHROPIC_API_KEY:?Set ANTHROPIC_API_KEY in your shell profile}"
    }
  }
}
```

### `base_url` conventions

- **`anthropic`**: bare host only (`https://api.anthropic.com`). The SDK
  appends `v1/messages` automatically. A stray `/v1` suffix is stripped.
- **`openai` / `openai-compat` / `openrouter`**: full path including `/v1`.
  Angela never guesses a missing version segment.
- **`ollama`**: `http://localhost:11434/v1`.

For local providers (`ollama`, `lmstudio`, `llamacpp`, `omlx`, `litellm`, or
any custom `openai-compat` entry with a `base_url`), the user doesn't have to
list models: when `models` is empty Angela requests `<base_url>/models` at
startup (3-second limit) and uses what it finds. Set `"discover_models": true`
to also merge discovered models into a hand-written `models` list, or
`false` to turn discovery off.

If the user wants multiple providers, configure them all — Angela supports
any number of providers simultaneously.

## Step 2 — Select Models

Angela has two model slots you normally configure:

- **`main`** — the primary model for coding, planning, and tool use.
- **`chore`** — a cheaper/faster model for session titles, commit messages, and
  web fetches. Compaction does not use it by default: it follows the model of
  the agent it summarizes.

(A third slot, `image`, is used by the built-in image generation and editing
tools. A fourth, `decision`, is for a decision model from a `google` or
`typesafe` provider. Neither falls back to a chat model. Nothing uses
`decision` yet, so setup does not need it.)

Ask the user which models to use. If unsure, suggest sensible defaults for
their provider. Reference models with `provider` (the key from Step 1) and
`model` (the provider's model ID). The model must be one the provider
actually offers: a `main` or `chore` slot naming a model its provider doesn't
offer fails config loading with `slot model not offered by its provider`
(naming a provider that isn't configured falls back to a default instead).

```json
{
  "slots": {
    "main": {
      "provider": "anthropic",
      "model": "claude-sonnet-4-20250514"
    },
    "chore": {
      "provider": "anthropic",
      "model": "claude-haiku-4-5-20251001"
    }
  }
}
```

### Optional: Variants

If the user wants different parameter presets for the same model (e.g. a
"deep thinking" mode), set up variants under that model's catalog entry in
`providers`, not under `slots`. A slot is a `provider` + `model` reference
with an optional `variant` naming one or more of those variants as its default
(`"variant": "deep"`, or `"variant": ["deep", "mcp"]` to stack them in order,
the later one winning). An agent's `model.variant` replaces the slot's
presets. Set it to `""` or `[]` to clear them.
Overriding a known provider's model by `id` replaces its whole
catalog entry, so copy the model's other fields (context window, costs,
capabilities — see `angela://skills/angela-config/reference/providers.md`)
along with the variants, or the resolved model loses that data:

```json
{
  "providers": {
    "anthropic": {
      "models": [
        {
          "id": "claude-sonnet-4-20250514",
          "name": "Claude Sonnet 4",
          "context_window": 200000,
          "max_tokens": 16384,
          "cost_per_1m_in": 3,
          "cost_per_1m_out": 15,
          "cost_per_1m_in_cached": 0.3,
          "cost_per_1m_out_cached": 0.3,
          "can_reason": true,
          "supports_attachments": true,
          "variants": {
            "deep": { "think": true, "max_tokens": 32768 },
            "fast": { "think": false, "temperature": 0 }
          }
        }
      ]
    }
  }
}
```

## Step 3 — Permissions

Ask the user how they want to handle tool permissions. Three common setups:

### Conservative (default)

Calls that nothing else settles are prompted; in-workspace reads and
read-only commands still pass without a prompt. Good for learning what Angela
does.

```json
{
  "permissions": {
    "prompt": "ask"
  }
}
```

### Balanced

Read-only tools run freely; writes and commands are prompted.

```json
{
  "permissions": {
    "allowed_tools": ["Read", "LS", "Grep", "Glob"],
    "prompt": "ask"
  }
}
```

### Permissive

Most things run freely; dangerous commands still prompt (an allow rule or
`allowed_tools` entry can't waive that) and the deny rules below refuse
edits to secrets.

```json
{
  "permissions": {
    "allowed_tools": ["Read", "LS", "Grep", "Glob", "Edit", "MultiEdit", "Write", "Bash"],
    "prompt": "ask",
    "rules": [
      { "action": "deny", "tool": "edit", "pattern": "**/.env*", "mode": "path" },
      { "action": "deny", "tool": "edit", "pattern": "**/id_rsa", "mode": "path" },
      { "action": "allow", "tool": "Bash", "pattern": "git status*" },
      { "action": "allow", "tool": "Bash", "pattern": "git diff*" },
      { "action": "allow", "tool": "Bash", "pattern": "git log*" }
    ]
  }
}
```

## Step 4 — MCP Servers (Optional)

Ask if the user wants to connect MCP (Model Context Protocol) servers. Common
ones:

### GitHub MCP

```json
{
  "mcp": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer $GITHUB_TOKEN" }
    }
  }
}
```

### Filesystem MCP (Node.js)

```json
{
  "mcp": {
    "filesystem": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/path/to/dir"]
    }
  }
}
```

### Docker MCP Gateway

If the user has Docker installed with the MCP plugin, this is the whole
config. Angela can also write it for them: when `docker mcp version`
succeeds and no `docker` MCP entry exists yet, the command palette offers
**Enable Docker MCP Catalog** (and **Disable Docker MCP Catalog** once it's
enabled), which saves this same entry to the global config. Mention that
too:

```json
{
  "mcp": {
    "docker": {
      "type": "stdio",
      "command": "docker",
      "args": ["mcp", "gateway", "run"]
    }
  }
}
```

### Custom MCP Server

For any stdio-based MCP server:

```json
{
  "mcp": {
    "my-server": {
      "type": "stdio",
      "command": "/path/to/server",
      "args": ["--flag"],
      "env": { "API_KEY": "$MY_API_KEY" }
    }
  }
}
```

## Step 5 — Agent Tuning (Optional)

Ask if the user wants to customize built-in agents. Common adjustments:

- Point `general`, `plan`, `co-design`, or `deep-research` at a cheaper model
  — they all default to `main`:

```json
{
  "agents": {
    "general": { "model": { "slot": "chore" } }
  }
}
```

`explore`, `web-fetch`, `title`, `translate`, `commit` and `describe` already
default to `chore`. For a specific model, reuse a matching slot or define
`provider` and `model` in a new slot such as `slots.worker`. Set
`"model": { "slot": "worker" }` on the agent, never the IDs themselves.
To change only presets, use `"model": { "variant": "deep" }`.

Only `"model": { "inherited": true }` follows a host's model switches.
Sharing its slot does not. The built-in `compact` inherits by default so it
can reuse the conversation's prompt cache. To always summarize on `main`,
set `"compact": { "model": { "slot": "main" } }` under `agents` instead.

Never leave `slot` or `variant` at the agent's top level. Either drops the
whole JSON override with a warning, including tool restrictions and
`disabled`. See `angela://skills/angela-config/reference/agents.md`.

- Disable unused agents:

```json
{
  "agents": {
    "web-fetch": { "disabled": true }
  }
}
```

- Adjust subagent nesting depth (default is 2):

```json
{
  "options": {
    "subagent_depth": 3
  }
}
```

## Step 6 — Hooks (Optional)

Ask if the user wants pre-execution hooks. Hooks run shell commands before
tool calls and can allow, deny, rewrite input, or inject context. Mention
that hooks are experimental: no compatibility guarantee, and the feature
may change or be removed in a future release.

A simple example — auto-approve read-only tools:

```json
{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "^(Read|LS|Grep|Glob)$",
        "command": "echo '{\"decision\":\"allow\"}'"
      }
    ]
  }
}
```

For complex hooks, point the user to the `angela-hooks` skill.

## Step 7 — TUI and Options (Optional)

Ask about preferences:

```json
{
  "options": {
    "tui": {
      "compact_mode": false,
      "diff_mode": "unified",
      "transparent": false
    },
    "attribution": {
      "trailer_style": "assisted-by",
      "generated_with": true
    },
    "notifications": "auto"
  }
}
```

## Step 8 — Context Files (Optional)

If the user has project-specific instructions, mention that Angela
automatically reads these files from the working directory (no config
needed):

- `.github/copilot-instructions.md`
- `.cursorrules`, `.cursor/rules/`
- `CLAUDE.md`, `CLAUDE.local.md`
- `GEMINI.md`
- `ANGELA.md`, `ANGELA.local.md`
- `AGENTS.md` (no `.local.md` variant, unlike the others)

For instructions that should apply to every project, Angela already reads
`~/.config/angela/ANGELA.md` and `~/.config/AGENTS.md` by default — just
create one of those files, no config needed. Only set
`global_context_paths` if the user wants a different location instead:

```json
{
  "options": {
    "global_context_paths": ["~/notes/my-global-instructions.md"]
  }
}
```

## Step 9 — Verify

After writing the config, verify it works:

1. Run `angela config validate`; fix errors and review `warning:` lines on
   stderr. It checks the global `.gitignore` without changing it. Normal startup
   maintains rules for private config, credentials, state, locks and temporary
   files, respecting negations. If OAuth protection is insufficient, login and
   refresh are blocked, not valid tokens or logout. Check permissions and
   conflicting rules; the user must untrack files already tracked by Git.
2. Run `angela` to start.
3. Check that the model selector (Ctrl+L, or Ctrl+M) shows the configured
   models.
4. Try a simple prompt to confirm the provider connection.

If the user hits errors, check:
- API key environment variables are set in the shell profile.
- `base_url` follows the convention for the provider type.
- JSON syntax is valid (use `$schema` for IDE help).
- Re-run `angela config validate` after each fix.

## Checklist

After setup, confirm these with the user:

- [ ] Provider configured with API key via environment variable
- [ ] Main and chore models selected
- [ ] Permission level chosen
- [ ] MCP servers added (if needed)
- [ ] Context files in place (if needed)
