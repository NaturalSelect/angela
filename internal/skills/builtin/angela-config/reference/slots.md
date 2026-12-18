Field reference. The procedure lives in `angela://skills/angela-config/SKILL.md`.

# slots

`slots` maps a **slot name** to the model that fills it. Four slots ship
with Angela:

- **`main`** — the workhorse, used by `coder` and most agents.
- **`chore`** — the cheap model for auxiliary work such as titles and
  summaries.
- **`image`** — the model used by the built-in image generation/editing
  tools. Needs a provider of type `openai` or `openai-compat` that
  implements `/images/*` and has an `api_key`. If this slot is not configured
  it falls back to provider `openai`, model `gpt-image-1`. By default the
  tools are only registered in a terminal that supports Kitty graphics
  Unicode placeholders (see `options.tui.kitty_placeholders`); on an
  unsupported terminal (e.g. VS Code's integrated terminal) they stay hidden
  regardless of this slot's configuration, unless
  `options.enable_image_tools` is `true`.
- **`decision`** — the model behind the hidden `decision` agent. It is a
  decision model, not a chat model: it answers typed questions such as
  choosing one option from a list. Needs a provider of type `google` (Gemini
  Developer API only, not Vertex; default model `gemini-decision-1`) or
  `typesafe` (default model `jev-latest`, default base URL
  `https://api.typesafe.ai`), with an `api_key`. Unlike every other agent,
  `decision` has no fallback to `main`: if the slot is not configured there is
  no decision model and callers get an error. Infrastructure only: nothing in
  Angela calls it yet.

An agent or a slot alias can reference any custom slot. A slot either selects
a model directly or names another slot with `alias`. Thinking mode, sampling
parameters, and variant presets live under `providers.<id>.models[]` (see
`reference/providers.md`). The slot's `variant` only names those presets.

| Field      | Type                      | Notes                                                                |
| ---------- | ------------------------- | ----------------------------------------------------------------------- |
| `provider` | string                    | Required for a direct selection. A key in `providers`. |
| `model`    | string                    | Required for a direct selection. The provider's model ID. |
| `variant`  | string or list of strings | Optional presets applied in order. On an alias, `[]` clears inherited presets. |
| `alias`    | string                    | Another slot's name. Only `variant` may appear alongside it. |

Aliases follow the target's provider and model. Omit `variant` to inherit the
target's presets, supply a name or list to replace them in full, or use `[]`
to run without presets. Following an alias chain from the requested slot,
the first explicit `variant` wins, including `[]`. An agent's own `variant`
replaces the slot defaults.

Aliases may chain across config layers. To change an alias's presets in a
higher layer, repeat `alias` alongside `variant`. Repeating `alias` alone
restores inheritance even for the same target. To replace an alias with a
direct selection, set both `provider` and `model`. The target must exist
after merging, except that `main` and `chore` can use implicit defaults.
Empty targets, `inherited`, and cycles are invalid.

A slot unreachable from any agent, `main`, or `chore` logs a startup warning.
`inherited` is reserved for agents ("run on the model that dispatched me") and
is never a valid slot name; a slot called that is ignored with a warning.

How `main` and `chore` are validated at load time:

- If the slot's `provider` is not configured, angela quietly falls back to a
  default model.
- If the provider is configured but does not offer `model`, loading **fails**
  with `slot model not offered by its provider` instead of falling back. Check
  the ID against `providers.<id>.models` (or the provider's discovered models).
- `variant` is kept through this resolution. When `chore` is not set and angela
  reuses `main` for it (custom/local providers), `main`'s `variant` is not
  carried over. An explicit alias to `main` inherits it unless overridden.

Only selections reached from `main` or `chore` are checked against the chat
catalog. Other slots (e.g. `image`) may name models it does not list.

```json
{
  "slots": {
    "main": { "provider": "anthropic", "model": "claude-sonnet-4-20250514" },
    "chore": { "provider": "anthropic", "model": "claude-haiku-4-20250514", "variant": "fast" },
    "shared": { "alias": "chore", "variant": ["low", "fast"] }
  },
  "agents": {
    "explore": { "slot": "shared" },
    "general": { "slot": "shared" }
  }
}
```

Set `slots.shared.alias` to `main` and run `/reload` to switch both agents.
Explicit agent and session model choices still take priority.
