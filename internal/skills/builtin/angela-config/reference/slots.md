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
  no decision model and callers get an error. A configured slot enhances
  skill routing by default, sending the user request and skill metadata to
  the provider. Set `options.skill_routing.use_decision_model` to false to
  keep selection local, or `options.skill_routing.enabled` to false to skip it.

Any other slot name may be defined; it takes effect only when an agent's
`slot` field names it. A slot is mostly a pure reference — thinking mode,
sampling parameters, and the variant presets themselves all live on the
model's catalog entry under `providers.<id>.models[]` (see
`reference/providers.md`), not on the slot. The one exception is `variant`,
which only *names* those presets as this slot's own default.

| Field      | Type                      | Notes                                                                |
| ---------- | ------------------------- | ----------------------------------------------------------------------- |
| `provider` | string                    | **Required**; a key in `providers`                                      |
| `model`    | string                    | **Required**; the provider's model ID                                   |
| `variant`  | string or list of strings | Default variants for this slot, applied in order (later wins); an agent's own `variant` always wins |

A slot that no agent's `slot` field ever names still loads fine, but logs a
startup warning since it has no effect (`main` and `chore` are exempt).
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
  carried over.

Other slots (e.g. `image`) are not checked against the chat catalog, since they
may name models it does not list.

```json
{
  "slots": {
    "main": { "provider": "anthropic", "model": "claude-sonnet-4-20250514" },
    "chore": { "provider": "anthropic", "model": "claude-haiku-4-20250514", "variant": "fast" }
  }
}
```
