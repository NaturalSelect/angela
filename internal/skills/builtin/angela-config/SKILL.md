---
name: angela-config
description: Use when the user wants to change how Angela is configured — add or switch a provider or model, add an MCP server or LSP, adjust permissions, add a hook, disable a tool/skill/agent, or tune options — or asks what a config field does. Make the edit for them and validate it; don't just explain the field and stop.
---

# Angela Configuration

Angela uses one JSON format for `angela.json` and `.angela.json`. The system,
global, project and workspace layers are deep-merged at startup (exact
precedence in `reference/discovery.md`). When the user wants something
changed, make the change: locate the right file, write the minimal edit, and
validate it. Don't just describe the field and leave the edit to them —
that's the part they came to you to avoid.

## Principles

- You make the edit. Read the current file, write the smallest diff that
  gets the request done, validate it.
- When sandboxed, show the user the minimal system or global config edit
  to apply on the host. Don't substitute a project file for a trusted layer.
- Never write a secret literally — reference it with `$VAR` or
  `${VAR:?message}` (`reference/discovery.md`).
- Ask only what you can't infer, in one batch, before you write.
- Every edit ends with `angela config validate` passing clean and a note on
  whether the user needs to restart Angela.

## Procedure

Follow this every time, regardless of what's being changed:

1. **Pick a recipe** from the list below. If none fits, or you need a field
   a recipe doesn't cover, View
   `angela://skills/angela-config/reference/<topic>.md` for that one topic —
   don't read the whole reference tree speculatively.
2. **Locate the file to edit.** Run `angela dirs` to see candidate paths
   in merge order, then use the scope table below to pick one. If it
   doesn't exist yet, start it from `{}`.
3. **Read it first.** View the target file's current contents before
   editing. Config files deep-merge rather than get overwritten, but you can
   still clobber a sibling key by pasting a whole block carelessly.
4. **Ask only what you can't infer** — which model/provider, global vs.
   project scope, names of environment variables for secrets — in one
   batch. Skip anything the conversation, the current config, or a recipe
   default already answers.
5. **Make the minimal edit.** Add or change only the keys the request
   needs; leave the rest of the file untouched. Use Write only for a
   brand-new file.
6. **Validate.** Run `angela config validate` and check stderr as well as
   stdout. It checks but never edits `.gitignore`. A non-zero exit is a hard
   error — fix it and rerun. Treat every `warning:` line the same way,
   especially "Ignoring agent with unrecognized configuration" (it means the
   whole agent override was dropped). Repeat until it exits
   clean and no warning traces back to what you just wrote — a pre-existing
   warning unrelated to your edit (e.g. no git repo in a scratch directory)
   isn't yours to fix.
7. **Report back.** Say which file and which keys changed, and **tell the
   user whether they need to restart Angela** — a config file edited from
   outside Angela is not picked up automatically; only Angela's own writes
   are (e.g. a model switch from the TUI). Call `AngelaReload` (or tell the
   user to run `/reload`) to apply the change without a restart. It reloads
   config, skills, sub-agents and MCP servers; permission rules, LSP server
   definitions and TUI startup options still need a restart (LSPs can use
   `LSPRestart`). `AngelaInfo`'s `[config] dirty` flag confirms the file
   changed on disk if you need to double-check.

## Where to write it

| Change | Write to |
| --- | --- |
| Providers, slots, TUI/attribution/notification defaults | Shared global `angela.json` in `~/.config/angela` by default, or `$ANGELA_GLOBAL_CONFIG` |
| Machine-specific overrides, private API key references | Private global `.angela.json` in the same directory; both global files are trusted |
| MCP servers, LSPs, permission rules, hooks, `context_paths`, `skills_paths` specific to this repo | Project: `angela.json` at the repo root, or `.angela.json` for overrides (check Git ignores separately) |
| Anything written to `<data_directory>/angela.json` (default `.angela/angela.json`) | Only when the user explicitly asks — it's Angela's own highest-priority layer and overrides every other file |

If it's genuinely ambiguous, ask — don't guess between global and project.
Within that scope update the highest-priority definition of the **full key**.
Private global overrides shared global, but **new global keys default to the
shared file**. To keep a static API key private, define `providers.<id>.api_key`
in the private file before the user saves it through Angela. Defining only
`providers.<id>` there is not enough.

OAuth credentials belong only in the global `.oauth.json`. Never read, print
or hand-edit it. Legacy `providers.<id>.oauth`, its matching `api_key` and
`mcp.<name>.oauth_token` are ignored, not migrated. Tell the user to remove
those values manually, rotate exposed secrets and sign in again. See
`reference/discovery.md` for Git protection and recovery.

## Recipes

### Add or change a provider

**Ask:** which provider (or is it a custom OpenAI-compatible endpoint), and
the name of the environment variable holding the API key.
**Write** (global config, usually):
```json
{
  "providers": {
    "<id>": {
      "type": "openai-compat",
      "base_url": "https://.../v1",
      "api_key": "${MY_KEY_VAR:?set MY_KEY_VAR}"
    }
  }
}
```
**Watch out:** `base_url` conventions differ by `type` — `anthropic` wants
the bare host (no `/v1`); `openai`/`openai-compat`/`openrouter` want the
full path including `/v1`. On `anthropic`, an `api_key` that starts with
`Bearer ` is sent only as `Authorization`, and any other key in both
`x-api-key` and `Authorization: Bearer`.
GitHub Copilot doesn't take an `api_key` at all — send the user to
`angela login copilot` instead.
**Reference:** `reference/providers.md`

### Switch the main or chore model

**Ask:** which slot (`main` or `chore`) and which provider/model — or just
do it directly if the user already named a model.
**Write:**
```json
{ "slots": { "main": { "provider": "anthropic", "model": "claude-sonnet-4-20250514" } } }
```
**Watch out:** this changes the shared slot. For just one agent, use
`agents.<id>.model` instead. Run `/reload` after editing the file. A `main`
or `chore` model the provider doesn't offer is a hard error (`slot model not
offered by its provider`), not a silent fallback — use an exact model ID.
**Reference:** `reference/slots.md`

### Add an MCP server

**Ask:** stdio (local command) or http/sse (remote URL), and any auth
(bearer token env var, or `oauth: true`).
**Write:**
```json
{ "mcp": { "<name>": { "type": "stdio", "command": "npx", "args": ["-y", "pkg"] } } }
```
**Watch out:** `type` is required, never inferred. `docker` is a reserved
name with a one-line built-in config. `oauth: true` only works over `http`.
**Reference:** `reference/mcp.md`

### Add or override an LSP

**Ask:** usually nothing — for a name Angela already recognizes (`gopls`,
`typescript-language-server`, ...), `{}` is enough.
**Write:**
```json
{ "lsp": { "gopls": {} } }
```
**Watch out:** `options.auto_lsp` is off by default, so a server only starts
when listed here. Set `options.auto_lsp` to `true` to discover servers from
root markers instead.
**Reference:** `reference/lsp.md`

### Set startup defaults for yolo or sandbox

`sandbox` defaults to `true` and `yolo` defaults to `false`. Set them at the
top level of system or global files, not under `options` or `permissions`.
Use `permissions.rules` for additional sandbox path exclusions.
Restart Angela to apply changes. `--yolo=false` and `--sandbox=false`
override each setting for one launch. `--auto-accept-edits` overrides configured
yolo with edits-only approval. Sandbox defaults apply only to commands that
support `--sandbox`. See `angela-permissions` and `angela-sandbox` for details.

### Tune permissions

**Ask:** how much friction the user wants — every tool prompted, read-only
tools free, or only dangerous commands blocked.
**Write:**
```json
{
  "permissions": {
    "allowed_tools": ["Read", "LS", "Grep", "Glob"],
    "rules": [{ "action": "deny", "tool": "edit", "pattern": "**/.env*", "mode": "path" }]
  }
}
```
**Watch out:** deny always wins over allow regardless of rule order. Use
`options.disabled_tools` instead if the goal is hiding a tool entirely
rather than approving it faster.
**Reference:** `reference/permissions.md`

### Add a simple hook

**Ask:** which tool to match (regex) and what decision to make. If the
logic is more than a one-liner, hand off to the `angela-hooks` skill instead
of improvising here.
**Write:**
```json
{ "hooks": { "PreToolUse": [{ "matcher": "^Bash$", "command": "./hooks/check.sh" }] } }
```
**Watch out:** hooks are experimental — say so. `command` is required; an
empty `matcher` means "every tool call".
**Reference:** `reference/hooks.md`, or the `angela-hooks` skill for authoring.

### Adjust an agent (model, tools, on/off)

**Ask:** which agent ID (`explore`, `general`, a custom one, ...) and what
to change.
**Write:**
```json
{ "agents": { "explore": { "model": { "slot": "main" } } } }
```
For a specific model, put `provider` and `model` in `slots.<name>` and set
`model.slot` on the agent. Inline IDs in the agent's `model` object prevent
the config from loading. To follow the host, use `inherited: true` instead
of `slot`. Sharing a slot does not follow the host. Setting a source replaces
the whole previous selection, even for the same source, so include any
`variant` you want to keep. To adjust only presets,
use `"model": { "variant": "high" }` or clear them with `""` or `[]`.
**Watch out:** remove old agent-level `slot` and `variant` when migrating.
Either drops the *entire* JSON override with a warning, including `disabled`
and tool restrictions. Markdown agent files reject them too. Never skip
validation. `coder` can never be `disabled`.
**Reference:** `reference/agents.md`

### Disable a tool, skill, or agent

**Ask:** nothing extra — just the name.
**Write:**
```json
{ "options": { "disabled_tools": ["Sourcegraph"], "disabled_skills": ["jq"] } }
```
For an agent, use the `agents.<id>.disabled` recipe above instead.
**Watch out:** `options.disabled_tools` always wins over a per-agent
`allowed_tools` — an agent can't re-enable it.
**Reference:** `reference/options.md`

### Set up or troubleshoot Tailscale Funnel in `/remote`

**Check first:** match the exact message to the startup stage in
`angela://skills/angela-config/reference/options.md` under `options.remote`.
A device marked **Connected** may still lack a certificate domain or Funnel
permission. Neither is fixed by replacing the auth key.
**Write:** only for key-based registration, set `options.remote.tailscale_auth_key`
in system or global config to a startup environment reference such as
`$FUNNEL_KEY`. Browser login needs no config edit. DNS and access policy
belong in the Tailscale admin console, not `angela.json`.

### Options grab-bag (context files, TUI, compaction, skills_paths, ...)

**Ask:** only what that specific field needs — these are independent knobs.
**Write:** merge into the `options` object, e.g.:
```json
{ "options": { "tui": { "diff_mode": "unified" }, "skills_paths": ["./skills"] } }
```
**Watch out:** `.agents/skills`, `.angela/skills`, `.claude/skills`,
`.cursor/skills` are scanned by default — `skills_paths` is only for extra
locations beyond those. Likewise, `~/.config/angela/ANGELA.md` and
`~/.config/AGENTS.md` are already read as global context files for every
project — set `global_context_paths` only to point at a different file,
not to enable the feature.
**Reference:** `reference/options.md`

### Remove or undo a setting

**Ask:** nothing extra.
**Do:** to remove a key from a scope, delete all definitions in that scope,
just as Angela does. To undo only an override, remove just that definition;
the lower layer's value may become visible again. For agent
model presets, explicitly set `model.variant` to `[]` to clear them. If
unsure which file defines a setting, check each candidate from `angela dirs`
in priority order.
**Reference:** `reference/discovery.md`

## Common pitfalls

- Arrays normally **concatenate** across config layers. Agent permissions
  and `model.variant` replace earlier values (see `reference/discovery.md`).
- An unrecognized field inside `agents.<id>` drops that whole override with
  a warning. Check `angela config validate` even when the exit code is zero.
- `coder` can never be `disabled`.
- `tools.*.timeout` values are nanoseconds as an integer, not seconds.
- An `ANGELA_`-prefixed variable (e.g. `ANGELA_OPENAI_API_KEY`) shadows the
  bare one in every shell-expanded field.
- A project-level config only gets plain `$VAR`/`${VAR}` (no `$(cmd)`) in
  provider `api_key`/`base_url`/`extra_headers`, MCP `url`/`headers`/oauth
  fields, and permission rule patterns — put anything needing `$(cmd)` in
  the global config instead. See `reference/discovery.md`.
- A literal `$` in a URL must be escaped as `\$`.
- Model stream timeouts and retries are fixed. A response that is silent for
  two minutes is retried and no field changes that, so do not add one. See
  `reference/providers.md`.
- `disable_*` options read backwards on purpose: `true` turns the thing
  **off**.
- A config file edited on disk is not picked up automatically. Run
  `AngelaReload` (requires approval even in yolo mode) or have the user run
  `/reload`; permission rules, LSP definitions and TUI startup options still
  need a restart. Say which applies when you report back.

## Reference index

| File | Covers |
| --- | --- |
| `reference/discovery.md` | Config layering, merge rules, shell expansion, `$schema`, Angela's own env vars |
| `reference/providers.md` | `providers`, `base_url` conventions, `models`, `variants`, `request_compression`, Anthropic credentials, timeouts and retries |
| `reference/slots.md` | `slots` |
| `reference/agents.md` | `agents` |
| `reference/mcp.md` | `mcp` |
| `reference/lsp.md` | `lsp` |
| `reference/hooks.md` | `hooks` config shape (see the `angela-hooks` skill for authoring) |
| `reference/permissions.md` | `permissions` |
| `reference/options.md` | `options`, `/remote` Tailscale Funnel setup and troubleshooting, `env`, `tools`, user-invocable skills |
