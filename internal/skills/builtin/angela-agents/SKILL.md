---
name: angela-agents
description: Use when the user wants to create, configure, override, or debug an agent — adding a custom sub-agent, branch agent, or compact agent via angela.json or a markdown file; adjusting a built-in agent's tools, model slot, or system prompt; controlling dispatch depth or branch behavior; or understanding how the multi-agent system works.
---

# Angela Agents

Angela's multi-agent system lets you create specialized agents and control how
they are dispatched. The main `coder` agent can delegate tasks to sub-agents
via the `Agent` tool. You configure agents in `angela.json` or as markdown
files in an agent directory.

For config edits, follow the `angela-config` skill procedure: read the file,
make the minimal edit, run `angela config validate`, report whether a restart
is needed.

## Built-in Agents

| ID | Mode | Description |
|---|---|---|
| `coder` | primary | Main agent; has access to all tools except `Git` (kept for `explore`). Cannot be disabled. |
| `explore` | subagent | Fast codebase explorer. Read-only: Glob, Grep, LS, Read, Fetch, Sourcegraph, AngelaInfo, Git, LSPDefinition, LSPSymbols, LSPCallHierarchy. |
| `general` | subagent | General-purpose; inherits coder's tools minus `Todos`. |
| `plan` | branch | Turns a request into an agreed implementation plan. No edit/write/`Bash` tools; has the read-only `Git` tool for history (reads, searches, asks the user). |
| `co-design` | branch | Designs a whole solution with the user, mechanism by mechanism, and hands back a design document to export and build through plans. No edit/write/`Bash` tools, but has the read-only `Git` tool; only forked when the user asks. |
| `deep-research` | branch | Investigates a hard question; has `Bash`, `JobOutput`, `JobKill` to reproduce a failure, but no edit/write. |
| `web-fetch` | subagent | Fetches and analyzes web pages or searches the web. |

`plan`, `co-design` and `deep-research` can dispatch only `explore` and
`web-fetch` (their `allowed_agents`).

Of those three, only `deep-research` holds `Bash`, and it has no edit tools. That
is a rule in its prompt, not a structural limit: a command can still change the
working tree. Its commands go through the normal permission checks, but yolo
mode (and a sandbox,
which switches to yolo) removes the per-command prompt, so only a deny rule
stops one. `plan` and `co-design` have no `Bash`, so they cannot write. To let
`plan` run commands, add `Bash` to its `allowed_tools`.

Hidden internal agents (`title`, `translate`, `compact`, `generate-agent`,
`initialize`, `commit`, `describe`, `image`, `decision`) can be overridden
but are not dispatched via the `Agent` tool. A leftover override for the
retired `sketch` agent is ignored with a warning; move its settings to
`co-design`.

## Agent Modes

- **primary** — Drives a session directly. Multiple primary agents are allowed.
- **subagent** — Dispatched via the `Agent` tool. Subject to `subagent_depth` budget.
- **branch** — Dispatched like a subagent but forks the conversation and hands
  it to the user. The user drives it; it ends by merging its proposal back.
- **compact** — Summarizes another agent's session. Never dispatched; referenced
  via `compact_agent`.

## Config Fields (`agents.<id>`)

| Field | Type | Notes |
|---|---|---|
| `name` | string | Display name. |
| `description` | string | Shown to the dispatching model. |
| `mode` | string | `primary`, `subagent`, `branch`, or `compact`. |
| `model` | object | One model source with optional `variant`, or just `variant` (see Agent Models). |
| `max_tokens` | int | Output-token cap; omit for model default. |
| `prompt` | object \| string | `{ "action": "append", "content": "..." }` extends the existing system prompt. Use `"replace"` or a plain string to replace it. Both forms support Go templates. |
| `temperature` | number | 0–1. |
| `disabled` | bool | Turn the agent off. `coder` can never be disabled. |
| `hidden` | bool | Keep out of dispatch lists while still resolvable by ID. |
| `allowed_tools` | array \| string | Tool names, `"all"`, or `"inherited"` (mirrors coder's set). |
| `disabled_tools` | array | Removed from the resolved allow-list. |
| `allowed_mcp` | object \| string | Object of server → tools, `"all"`, or `"inherited"`. |
| `allowed_agents` | array \| string | Agent IDs or `"all"`. Unset = no restriction. Empty array removes the `Agent` tool. |
| `compact_agent` | string | ID of the `compact`-mode agent that summarizes this agent's sessions. |
| `context_paths` | array | Context file paths for this agent (overrides the default list). JSON only. |
| `allow_yolo_merge` | bool | JSON only. `false` makes `Merge` always prompt for this agent, even under `--yolo --yolo-merge`. Default `true`. |

> [!IMPORTANT]
> An unrecognized key, including the old agent-level `slot` or `variant`,
> drops the **entire** JSON override with a warning, including `disabled` and
> tool restrictions. In markdown the whole file is rejected. Always run
> `angela config validate` after editing `agents.*` and fix agent warnings.

`disabled` and `hidden` are tri-state: omitting inherits the lower layer;
an explicit `false` re-enables or un-hides something a lower-priority layer
disabled.

`coder` cannot inherit `allowed_tools` or `allowed_mcp`: `"inherited"` there
degrades to `"all"` with a warning. `options.disabled_tools` always wins over
a per-agent `allowed_tools`.

## Agent Models

`agents.<id>.model` and markdown frontmatter `model` take the same object.
For a specific model, reuse a matching slot or define `provider` and `model`
under `slots.<name>` in `angela.json`. Never put either ID inside the agent's
`model` object. Choose one source:

- `{ "slot": "main" }` — a named slot. Most agents default to `main`;
  `explore`, `web-fetch`, `title`, `translate`, `commit` and `describe` use
  `chore` by default. `image` and `decision` default to their own slots and
  have no chat fallback.
- `{ "inherited": true }` — the only way to follow the host's current model.
  Sharing its slot does not follow its session switches. The built-in
  `compact` inherits the model of the session it summarizes. Without a host,
  an inheriting chat agent uses `coder`'s configured selection. `coder`
  cannot inherit and falls back to `main`.

Add `variant` to any of these or supply only `variant` to keep the source.
Use a name or an ordered list (later presets win); `""` or `[]` clears the
presets. To migrate `{ "slot": "main", "variant": "high" }`, write
`{ "model": { "slot": "main", "variant": "high" } }`. Change the old YAML
`slot: inherited` to `model: { inherited: true }`. `model: { slot: inherited }`
now names an ordinary slot. The format of slots and provider models is unchanged.

## Dispatch Depth

`options.subagent_depth` caps how many levels deep the `Agent` tool may
recursively dispatch. Default is `2` (primary → sub-agent → one more level).
`0` disables delegation entirely; negative values are rejected. A branch hop counts the same as a sub-agent
hop.

```json
{ "options": { "subagent_depth": 3 } }
```

In the TUI, `/subagents` (**Subagent Limits**) changes depth and maximum
concurrent children without editing config. Tab between fields and press Enter
on the last field to apply, or Esc to cancel. Changes apply to this workspace
across sessions and config reloads until restart. Lowering either limit does
not stop running children. Raising depth restores a previously omitted
`Agent` tool when the next turn's tools are built.

Dispatch runs one way: the top-level session and branches can dispatch
branches and sub-agents, while a sub-agent can only dispatch sub-agents. Branch
agents are never dispatched by `angela run`.

## Sub-agent Tool Constraints

At runtime, regardless of config:
- Sub-agents always lose the `Question` tool (no user to ask); so does every
  agent in a non-interactive run such as `angela run`.
- Sub-agents lose the `Agent` tool once the `subagent_depth` budget is
  exhausted.
- Branch agents keep `Question` (they talk directly to the user).
- Branch agents always get `Merge`, `ProposalWrite`, `ProposalEdit` and
  `ProposalRead`, and primary and branch agents always get `LoadReport`, even
  if `allowed_tools` omits them.
- `compact`-mode agents are stripped of all tools, MCP, and delegation.

## Recipes

### Override a built-in agent's model slot

```json
{ "agents": { "explore": { "model": { "slot": "main" } } } }
```

### Restrict a built-in agent's tools

```json
{
  "agents": {
    "plan": {
      "allowed_tools": ["Glob", "Grep", "LS", "Read", "Fetch", "Sourcegraph", "AngelaInfo", "Bash"]
    }
  }
}
```

### Create a custom sub-agent

```json
{
  "agents": {
    "reviewer": {
      "name": "Reviewer",
      "description": "Reviews a diff for correctness and safety.",
      "mode": "subagent",
      "model": { "slot": "main" },
      "allowed_tools": ["Read", "Grep", "Glob", "LS"],
      "allowed_mcp": { "github": ["create_issue"] }
    }
  }
}
```

### Create a branch agent

```json
{
  "agents": {
    "pairing": {
      "mode": "branch",
      "model": { "inherited": true },
      "description": "Work through a problem together before committing to an approach.",
      "prompt": "You are exploring a problem with the user. Ask before assuming."
    }
  }
}
```

Angela prepends a fixed preamble that tells the branch it is talking to you
directly. The fork message tells it whether the parent can keep working or
is waiting for the result. Your `prompt` sets its role.

### Disable an agent

```json
{ "agents": { "general": { "disabled": true } } }
```

## Branch Agent Lifecycle

1. **Fork** — starts with a copy of the conversation up to the call, then the
   task the coder gave it.
2. **Talk** — you drive it; tools, permissions, and `/` commands all work.
3. **Merge** — the branch drafts a proposal with `ProposalWrite`/`ProposalEdit`,
   then calls `Merge`, which takes no arguments and hands that proposal back.
   Always asks for approval (even in yolo mode unless `--yolo-merge` was
   passed). Per-agent `"allow_yolo_merge": false` also forces a prompt
   regardless of `--yolo-merge`.
   Approving ends the branch. The parent gets the proposal in a notification
   for a background branch or as the `Agent` result for a foreground branch.
   Denying keeps the branch open so you can redirect it. `Merge` is refused
   while background agents launched from the branch are still running or
   their results are unread (see Background Agents).
4. **Abandon** — `/abort` drops the branch without merging. The parent gets
   a notification for a background branch. For a foreground branch, the
   waiting call returns an error and ends the parent's turn. Ending a branch
   stops its background agents.

## Background Agents

The `Agent` tool launches both sub-agents and branches in the background by
default where supported. Omit `run_in_background` or set it to `true` for an
immediate launch receipt with an `agent_id` (`agt_...`). Set it to `false`
to wait for the result in the same call.

When the agent ends or the user merges or abandons a background branch, the
launching session receives a notification with the status (`completed`,
`failed` or `stopped`) and result. This starts a new turn if the caller is
idle. A completed agent's report is available later with `LoadReport`.

- Offered only to the top-level session and branches in an interactive
  session, and only while the `Agent` tool is available to them. Sub-agents
  and non-interactive callers such as `angela run` and `angela acp` dispatch
  sub-agents synchronously.
- `AgentStatus` lists the session's background agents (or one, given
  `agent_id`); `AgentStop` ends one. Both are added automatically alongside
  the `Agent` tool, even if `allowed_tools` omits them.
- From TUI startup, each parent can run 8 direct children at once by default.
  Foreground agents, background agents and branches share that limit. A branch
  counts until merged or abandoned. `/subagents` accepts a maximum of 1 or
  more. New launches require a free slot. This cap does not apply to
  `angela run` or `angela acp`.
- They survive the launching turn ending or being cancelled; a stop, deleting
  the session, or shutting down ends them. After a restart a launched agent
  with no notice shows as `interrupted`.
- In the TUI, the "Sub-sessions" command lists them and has a Stop button for
  running background agents.

## Markdown Agent Files

Agents can also be defined as markdown files instead of JSON. Angela looks
for them in these directories (priority ascending; last writer wins):

1. `~/.claude/agents/`, `~/.agents/agents/`, `~/.config/angela/agents/`
2. Paths in `options.agent_paths`
3. Project `.claude/agents/`, `.agents/agents/`, `.angela/agents/`

In a git checkout, the same project directories at the git root are also
scanned, at lower priority than those in the working directory. If
`$ANGELA_AGENTS_DIR` is set, it **replaces the global list** (item 1) only;
`options.agent_paths` and the project directories still apply.

Create agents with the CLI:

```sh
angela agent create "Reviews a diff for correctness"
# writes to .angela/agents/<generated-id>.md
```

Or list all available agents:

```sh
angela agent list
```

The file name (without `.md`) is the agent ID and the body is the system
prompt. Frontmatter accepts `name`, `description`, `mode`, `model`,
`temperature`, `allowed_tools`, `disabled_tools`, `allowed_mcp`,
`allowed_agents`, `disabled`, `hidden`, `max_tokens` and `compact_agent`;
`context_paths` and `allow_yolo_merge` are JSON-only. Agent IDs must match
`^[a-z0-9]+(?:-[a-z0-9]+)*$`. Symlinked files and directories are skipped.
Unknown frontmatter fields are a hard error (file is skipped with a warning).
A new agent with no `mode` is a `subagent` and, unless it sets them, inherits
coder's tools and MCP set.

## Layer Precedence

Built-in defaults < markdown files < `angela.json`. For models, apply the
agent's tree-wide choice next and the current session's choice last. Setting
a source replaces the whole selection and drops the previous `variant`
override, even for the same source. Setting only `variant` replaces the
presets, not the source. Angela automatically migrates saved session and
tree-wide choices from the previous format, including preset overrides.
