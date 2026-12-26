Field reference. The procedure lives in `angela://skills/angela-config/SKILL.md`.

# agents

`agents` maps an agent ID to overrides for a built-in agent, or to a brand new
agent. Built-in agents you can override: `coder`, `explore`, `general`,
`plan`, `co-design`, `deep-research`, `web-fetch`, plus the hidden internal
ones `title`, `translate`, `compact`, `generate-agent`, `initialize`,
`commit`, `describe`, `image` (selects the model for the image tools) and
`decision` (selects the decision model; nothing calls it yet).

The built-in modes: `coder` is `primary`; `explore`, `general` and `web-fetch`
are `subagent`; `plan`, `co-design` and `deep-research` are `branch`; `compact`
is `compact`. An agent you define from scratch defaults to `mode: subagent`,
`model: { slot: main }`, and `allowed_tools`/`allowed_mcp` of `"inherited"`.

| Field            | Type   | Notes                                                              |
| ---------------- | ------ | ------------------------------------------------------------------ |
| `name`           | string | Display name                                                        |
| `description`    | string | What the agent does; shown to the dispatching model                 |
| `mode`           | string | `primary` (drives a session), `subagent` (dispatched via the Agent tool), `branch` (dispatched like a subagent, but forks the caller's transcript and talks to the user), `compact` (only ever summarizes another agent's session; always hidden and toolless whatever else is configured) |
| `model`          | object | Model source and optional presets, or a preset override alone. See below. |
| `max_tokens`     | int    | Output-token cap; omit for the model default                        |
| `prompt`         | object \| string | `{ "action": "append", "content": "..." }` extends the existing system prompt. Use `"replace"` or a plain string to replace it. Both forms support Go templates. |
| `temperature`    | number | 0–1                                                                 |
| `disabled`       | bool   | Turn the agent off                                                  |
| `hidden`         | bool   | Keep it out of dispatch lists and UI completion while still resolvable by ID |
| `allowed_tools`  | array \| string | Array of tool names, or `"all"`, or `"inherited"` (mirror the coder's resolved set) |
| `disabled_tools` | array  | Removed from the resolved allow list                                |
| `allowed_mcp`    | object \| string | Object mapping server name to allowed tool names (empty array = the whole server), or `"all"`, or `"inherited"` |
| `allowed_agents` | array \| string | Array of agent IDs, or `"all"`. Unset = every dispatchable agent is available |
| `compact_agent`  | string | ID of a `mode: compact` agent that summarizes this agent's sessions. Unset, unknown, or non-compact IDs fall back to the built-in `compact` agent |
| `context_paths`  | array  | Context files for this agent                                        |
| `allow_yolo_merge` | bool | Default `true`. Set `false` so this agent's `Merge` always prompts, even in yolo mode with `--yolo-merge` (see `reference/permissions.md`) |

A markdown agent file accepts only `name`, `description`, `mode`, `model`,
`temperature`, `allowed_tools`, `disabled_tools`, `allowed_mcp`,
`allowed_agents`, `disabled`, `hidden`, `max_tokens` and `compact_agent` in its
frontmatter (the body becomes the prompt); an unknown key is rejected. Put
`context_paths` and `allow_yolo_merge` in `angela.json` instead.

In interactive sessions the top-level conversation and `branch` agents
launch both branches and subagents in the background by default. Pass
`run_in_background: false` to the `Agent` tool to wait for the result.
A `subagent`, `angela run` or `angela acp` can only dispatch subagents
synchronously. A branch hop uses up `options.subagent_depth` like any other
dispatch.
`disabled` and `hidden` are tri-state: omitting them inherits the lower layer,
and an explicit `false` can re-enable or un-hide something a lower-priority
layer turned off.

> [!IMPORTANT]
> An unrecognized field inside `agents.<id>`, including the old top-level
> `slot` or `variant`, drops the **entire override** with a warning. That
> includes `disabled` and any tool restrictions. Markdown rejects the file.
> Run `angela config validate` after any `agents.*` edit and fix every agent
> warning.

`coder` can never be `disabled`. Its `allowed_tools: "inherited"` or
`allowed_mcp: "inherited"` degrades to `"all"` with a warning. A global
`options.disabled_tools` always wins over a per-agent `allowed_tools`.

## `agents.<id>.model`

Use the same object in JSON and markdown frontmatter. To select a specific
model, reference a slot. Putting `provider` or `model` inside this object
prevents the JSON config from loading or rejects the markdown file.
Pick one source:

- `{ "slot": "main" }` — a key in `slots`. Most agents default to `main`;
  `explore`, `web-fetch`, `title`, `translate`, `commit` and `describe`
  default to `chore`. `image` and `decision` default to their own slots and
  never fall back to chat models.
- `{ "inherited": true }` — follow the host's current model. Sharing a slot
  does not do this. The built-in `compact` inherits from the session it
  summarizes. With no host, an inheriting chat agent uses `coder`'s configured
  selection. `coder` itself cannot inherit and falls back to `main`.

Add `variant` to any source or set it alone to keep the existing source.
It takes a name or a list applied in order, later names winning. `""` or
`[]` clears presets. Across config layers, then a tree-wide agent choice,
then a session choice, setting a source replaces the whole earlier selection
and drops its variant override, even for the same source. A variant alone
replaces just the presets.

To migrate, change `{ "slot": "main", "variant": "deep" }` to
`{ "model": { "slot": "main", "variant": "deep" } }`. Convert the old
`slot: inherited` to `model: { inherited: true }`. `model: { slot: inherited }`
now names an ordinary slot. Move inline IDs to `slots.<name>` or reuse a
matching slot, keeping agent-specific presets in `model.variant`. Angela
migrates saved session and tree-wide choices from the previous format
automatically. You don't need to create slots for those choices.

```json
{
  "slots": {
    "review": { "provider": "openai", "model": "gpt-5" }
  },
  "agents": {
    "explore": { "model": { "slot": "chore" } },
    "general": { "disabled": true },
    "reviewer": {
      "name": "Reviewer",
      "description": "Reviews a diff for correctness and safety.",
      "mode": "subagent",
      "model": { "slot": "review", "variant": "deep" },
      "allowed_tools": ["Read", "Grep", "Glob", "LS"],
      "allowed_mcp": { "github": ["create_issue"] }
    }
  }
}
```
