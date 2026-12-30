Field reference. The procedure lives in `angela://skills/angela-config/SKILL.md`.

# providers

`providers` maps a provider ID to its configuration. A slot's `provider`
references that ID. Agents reference the slot through `model.slot`.

For private static keys, define `providers.<id>.api_key` in the global
`.angela.json` before saving through Angela. Otherwise new keys go to shared
`angela.json`. Prefer environment references. Interactive login uses only the
global `.oauth.json`. Inline `oauth` and a matching `api_key` are ignored, not
migrated; see `reference/discovery.md` for cleanup and sign-in.

| Field                  | Type              | Notes                                                          |
| ---------------------- | ----------------- | -------------------------------------------------------------- |
| `id`                   | string            | Provider identifier                                             |
| `name`                 | string            | Display name                                                    |
| `type`                 | string            | API format: `openai`, `openai-compat`, `openrouter`, `vercel`, `anthropic`, `google`, `azure`, `bedrock`, `google-vertex`, `litellm`, `llamacpp`, `lmstudio`, `ollama`, `omlx`, `typesafe`. Custom providers default to `openai-compat`; built-in providers take theirs from the catalog. `typesafe` only offers decision models (the `decision` slot): it needs an `api_key` but no `models` and no `base_url` (default `https://api.typesafe.ai`), is skipped by model discovery, and cannot be used as a chat model |
| `data_masking`         | bool              | Override `options.data_masking` for this provider. Explicit CLI and TUI overrides take precedence. |
| `use_responses`        | bool              | Force the OpenAI Responses API on or off for this provider; unset picks per model from its ID |
| `continuation`         | string            | `http`, `websocket` or `off` (default). Sends follow-ups as new input only. On the Responses API, `http` keeps responses on the server (`store=true`) and `websocket` continues over a WebSocket without HTTP fallback. On `anthropic`, `http` uses message threads (`message-threads-2026-08-12` beta, kept about 5 minutes) and `websocket` is ignored; turn it on only for the Anthropic API or a gateway that supports the beta, because a gateway that ignores threads drops the system prompt and history without an error. Neither is for zero data retention. Applies to `openai` and `openai-compat` models that use the Responses API and to `anthropic`; ignored for `azure` and Copilot. The model-level value overrides this one |
| `prompt_cache_ttl`     | string            | `5m` (API default, same as unset) or `1h`. How long the prompt cache entries Angela writes live. `1h` writes cost twice the base input price instead of 1.25 times, and Angela uses twice the input rate instead of `cache_write`; a gateway that drops `ttl` writes five minute entries, but Angela's cost totals still use the one hour rate. Needs no beta. Applies to `anthropic`, `bedrock`, `google-vertex`, `openrouter` and `vercel`; other types ignore it with a warning. The model-level value overrides this one |
| `base_url`             | string            | API base URL; shell-expanded, `$(cmd)` only from system/global config. Required for a custom provider (one without it is skipped), except `typesafe` |
| `api_key`              | string            | Shell-expanded, `$(cmd)` only from system/global config         |
| `disable`              | bool              | Default `false`                                                 |
| `flat_rate`            | bool              | Skip cost accumulation for subscription/flat-rate billing       |
| `discover_models`      | bool              | Default `true`, for custom providers only. Fetches `/v1/models` automatically when `models` is empty; if you list `models` too, discovery runs only when this is explicitly `true`, and the discovered ones are merged in (yours win). Set `false` to use only what you list |
| `system_prompt_prefix` | string            | Prefix prepended to system prompts for this provider            |
| `extra_headers`        | object            | Extra HTTP headers; values shell-expanded (empty ones dropped), `$(cmd)` only from system/global |
| `extra_body`           | object            | Merged verbatim into OpenAI-compatible request bodies; **not** shell-expanded |
| `provider_options`     | object            | Provider-specific options                                       |
| `speed`                | string            | `auto`, `standard`, `fast`, `ultrafast` or `flex` for text calls; see below |
| `anthropic_beta`       | object            | `{"enable": [...], "disable": [...]}` of `anthropic-beta` values to force on or off; `type: anthropic` only, see below |
| `request_compression`  | object            | `{"encoding": "gzip\|br\|zstd\|deflate", "level": "..."}` compresses request bodies of 1 KB or more; off unless set, see below |
| `aws_auth_refresh`     | string            | Shell command run when Bedrock credentials expire               |
| `models`               | array             | Model catalog, see below. A custom provider left with no models (listed or discovered) is skipped, except `typesafe` |

```json
{
  "providers": {
    "deepseek": {
      "type": "openai-compat",
      "base_url": "https://api.deepseek.com/v1",
      "api_key": "${DEEPSEEK_API_KEY:?set DEEPSEEK_API_KEY}",
      "models": [
        {
          "id": "deepseek-chat",
          "name": "DeepSeek Chat",
          "context_window": 128000,
          "max_tokens": 8192,
          "cost": {
            "input": 0.27,
            "output": 1.1,
            "cache_write": 0.27,
            "cache_read": 0.07
          },
          "can_reason": false,
          "supports_attachments": false
        }
      ]
    }
  }
}
```

## `base_url` conventions differ by `type`

- **`anthropic`** wants the bare host (`https://api.anthropic.com`, no `/v1`)
  because the SDK appends `v1/messages` itself. A stray `/v1` or
  `/v1/messages` suffix is stripped automatically.
- **`openai`, `openai-compat`, `openrouter`** never add a version segment, so
  `base_url` must be exactly what the vendor's docs show, `/v1` included. It
  is never guessed or appended. An accidentally copied `/chat/completions` or
  `/responses` suffix is stripped.

## Entries in `models`

| Field                                             | Type   | Notes                                       |
| ------------------------------------------------- | ------ | ------------------------------------------- |
| `id`, `name`                                      | string | Required; `id` is the provider's model ID   |
| `context_window`, `max_tokens`            | int    | Required                                    |
| `cost`                                            | string or object | Optional. `"auto"` (default), `"free"` or a price table in USD per million tokens. |
| `can_reason`                                      | bool   | Required                                    |
| `supports_attachments`                            | bool or array | Optional. `true` enables images only, `false` disables attachments. A list enables exactly the named types: `image`, `video`, `audio`, `pdf`. |
| `reasoning_levels`                                | array  | Effort levels the model accepts |
| `reasoning_effort`                        | string | Default effort for this model. Only sent when `can_reason` is true and the value is in `reasoning_levels`; otherwise the first level is sent, and nothing is sent if `reasoning_levels` is empty |
| `options`                                         | object | `temperature`, `top_p`, `top_k`, `frequency_penalty`, `presence_penalty`, `provider_options` |
| `think`                                           | bool   | Default thinking mode for Anthropic reasoners |
| `data_masking`                                    | bool   | Override provider masking for this model only, including explicit `false`. |
| `use_responses`                                   | bool   | Force the OpenAI Responses API on or off for this model only; overrides the provider-level setting |
| `continuation`                                    | string | `http`, `websocket` or `off`; overrides the provider-level setting for this model only, and `off` turns off what the provider turned on. It takes effect only when the model uses the Responses API, or on `anthropic` with `http`. A model on chat completions ignores it without a warning, and so does `http` when `provider_options` sets `store` to `false`. To make sure a model gets it, set `use_responses: true` on that model; unset, the model ID decides, and gateway aliases are often not recognized |
| `prompt_cache_ttl`                                | string | `5m` or `1h`; overrides the provider-level setting for this model only, and `5m` turns off what the provider turned on |
| `anthropic_beta`                                  | object | Layered over the provider's `anthropic_beta` for this model only |
| `speed`                                           | string | Overrides the provider's processing tier for this model |
| `variants`                                        | object | Named parameter presets, see below           |

Omit `cost` or set it to `"auto"` to use catalog pricing. Custom providers use
prices from discovery or the first priced catalog entry with the exact same
model ID. Unknown models without prices have a zero estimate. Use `"free"` to
record no cost even if the provider reports one. A price object replaces all
rates: `input`, `output`, `cache_write` and `cache_read` must be non-negative
numbers and omitted rates are zero. OpenRouter's reported cost takes precedence
over estimates. Do not write the old flat price fields.

Omit `supports_attachments` to inherit image support from the catalog or
model discovery. Audio and video then default on for known Gemini chat IDs
on Google or Gemini on Vertex, and off elsewhere. An explicit list replaces
all defaults. Use `["image", "video"]` for images and video, `["audio"]` for
audio only, or `["image", "video", "audio"]` for all three. Do not repeat a
type. Keep the full model entry because matching IDs replace other metadata.

PDFs default on for known Gemini chat IDs on Google, image-capable Claude
models on Anthropic and image-capable GPT-4o, GPT-4.1 and GPT-5 models on
OpenAI. For other compatible models, include `"pdf"` explicitly, for example
`["image", "pdf"]`. PDFs go to the model whole, up to 5 MiB each.

With audio enabled, Google and the Responses API on OpenAI, OpenAI-compatible
and Azure support WAV, MP3, M4A, Ogg (`.ogg`) and WebM audio (`.weba`).
Chat Completions, OpenRouter and Vercel support WAV and MP3 only.
Only Google supports MP4 and WebM (`.webm`) video. No other adapter accepts
recordings. The list cannot enable an unsupported format, even for a Gemini
alias. Check the backend and model before enabling a format. See
`options.max_recording_bytes`.

## `speed`

The last variant setting `speed` wins over the model, then the provider.
On `openai` and `openai-compat`, `speed` sets `service_tier` on HTTP requests
and WebSocket frames. `standard` sends `default`, `fast` sends `priority`,
and `ultrafast` and `flex` are sent unchanged.
For OpenAI `ultrafast`, use an eligible model on the Responses API. Set
`use_responses: true` for unrecognized model aliases. Angela passes the tier
through to Chat Completions too, but OpenAI does not list it for that API.
On `anthropic`, `standard` and `fast` set `speed` without changing the capacity
field `service_tier`. With `ultrafast` or `flex`, Angela warns and omits `speed`.
Other types and OpenCode's Messages route ignore unsupported tiers with a warning.

An explicit value overrides the equivalent native option, including a compat
provider's HTTP-only `extra_body.service_tier`. `auto` clears that field and
lets the server choose. Omit `speed` everywhere to preserve native options.
Gateways may ignore or reject a tier. Pricing can change for all text calls,
including titles, summaries, commit messages, descriptions and agent generation.
Angela does not adjust estimated costs for speed.

## variants

A variant is a named preset layered over a model's own parameters. It carries
no provider or model ID — it is a different way to call the *same* model, so N
models with M presets stays N+M configs instead of N×M. Every field is
optional and overrides only the keys it names; `provider_options` merges key by
key. Select presets via `slots.<name>.variant` or `agents.<id>.model.variant`.
Unknown names are skipped. A model's own `reasoning_levels` are seeded as
variants automatically, named after each level; a user-defined variant that
reuses one of those names replaces its behavior instead of adding a duplicate.

Variants stack. `variant` takes one name or an ordered list, such as
`["high", "mcp"]`. They apply in list order and a later one overrides an
earlier one on every key both set; there is no exclusivity. An agent's
`model.variant` replaces its source's list rather than extending it. Set it
to `""` or `[]` to clear presets without changing the model.

Variant fields: `speed`, `think`, `reasoning_effort`, `context_window`, `max_tokens`,
`temperature`, `top_p`, `top_k`, `frequency_penalty`, `presence_penalty`,
`provider_options`, `anthropic_beta`.

`context_window` overrides the window in tokens for usage reporting and
automatic compaction, not the provider's actual limit. It must be nonnegative.
Zero marks the window as unknown and skips automatic compaction.

Values are validated at load time — `temperature`/`top_p` must be finite and
in `0`–`1`, `max_tokens` must not be negative (the JSON schema also caps it
at `200000` and `reasoning_effort` at `low`/`medium`/`high`, which the loader
does not enforce), and the penalties must be finite — and a variant that fails is dropped with a warning rather than
failing the whole config load.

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
          "cost": "auto",
          "can_reason": true,
          "supports_attachments": true,
          "variants": {
            "deep": { "think": true, "max_tokens": 32768 },
            "fast": { "speed": "fast" },
            "reset": { "speed": "auto" }
          }
        }
      ]
    }
  }
}
```

A slot or an agent can name one of these variants — see `reference/slots.md`
and `reference/agents.md`.

## `anthropic_beta`

On a `type: anthropic` provider, Angela builds the `anthropic-beta` header from
the values in `extra_headers`, the betas the configuration implies, and
`anthropic_beta.enable`, minus `anthropic_beta.disable`. It is accepted on the
provider, on a model and on a variant; the layer nearest the request wins per
value, and `disable` beats `enable` within one layer. Bedrock and Vertex ignore
it.

Automatic betas, each added only when its feature is configured:

| Beta | Added when |
| ---- | ---------- |
| `interleaved-thinking-2025-05-14` | thinking is on, or `provider_options.thinking` is set |
| `context-management-2025-06-27` | `provider_options.extra_body.context_management` is set |
| `compact-2026-01-12` | a context-management edit has a `type` starting with `compact_` |
| `fast-mode-2026-02-01` | Effective `speed` is `fast`, including native `extra_body.speed` when not overridden |
| `task-budgets-2026-03-13` | `extra_body.output_config.task_budget` is set |
| `thinking-display-updates-2026-08-18` | `provider_options.thinking_display` is `updates` |
| `mcp-client-2025-11-20` | `extra_body.mcp_servers` is set |

Anything else, such as `advisor-tool-2026-03-01`, goes in `enable`. Switch an
automatic one off by listing it in `disable`.

## `request_compression`

A large conversation is resent in full on every turn, so on a slow or metered
link the upload dominates the wait. Setting `request_compression` on a provider
compresses each JSON request body of 1 KB or more and sends it with a
`Content-Encoding` header. It is off unless set.

```json
{
  "providers": {
    "gateway": {
      "type": "anthropic",
      "base_url": "https://gateway.example.com",
      "api_key": "$GATEWAY_API_KEY",
      "request_compression": { "encoding": "br", "level": "6" }
    }
  }
}
```

| Encoding  | `level`                                        | Default     |
| --------- | ---------------------------------------------- | ----------- |
| `gzip`    | `"1"` to `"9"`                                 | `"6"`       |
| `br`      | `"0"` to `"11"`                                | `"4"`       |
| `zstd`    | `"fastest"`, `"default"`, `"better"`, `"best"` | `"default"` |
| `deflate` | `"1"` to `"9"`                                 | `"6"`       |

- `level` is a string and is optional. An invalid level or an unknown
  `encoding` makes the provider fail to build, so the error shows up when the
  model is selected.
- The server must be able to read the encoding you pick. A server that does not
  usually answers `400`, which surfaces as an error. Only a `415` is treated as
  "encoding not supported", so test a new gateway before relying on it. The
  official Anthropic API is known to accept only `gzip`.
- `gzip` is the most widely accepted encoding. `br` compresses a few percent
  better and level 6 is a good size for the time. `zstd` and `deflate` are
  rejected by some gateways, so check before choosing them.
- It applies to `anthropic`, `openai`, `openai-compat` (and the known custom
  types built on it), `google` and `google-vertex` providers. `bedrock`,
  `openrouter`, `vercel`, `azure` and the Copilot provider ignore it, log a
  warning and send plaintext. The decision model and image generation never
  compress. Vertex acceptance of compressed bodies has not been verified, and
  Claude models served through Vertex are never compressed.
- The highest-priority config layer that names `request_compression` replaces
  it as a whole, so a higher layer's `encoding` never inherits a lower layer's
  `level`.
- With `options.debug` on, the request log shows
  `<N bytes, Content-Encoding: br>` instead of the body.

## `type: anthropic` credentials

The form of `api_key` picks the header:

| `api_key`                              | Sent as                                 |
| -------------------------------------- | --------------------------------------- |
| Starts with `Bearer `                  | `Authorization` only                    |
| Any key, on `minimax` or `minimax-china` | `Authorization: Bearer <key>` only    |
| Anything else                          | Both `x-api-key` and `Authorization: Bearer <key>` |
| Empty, with no auth header in `extra_headers` | `ANTHROPIC_API_KEY` from the environment, in both `Authorization` and `x-api-key` |

- A provider that sets `Authorization` or `x-api-key` in `extra_headers` and
  has no `api_key` sends only those headers.
- A provider with a credential of its own never sends the environment key.
  Say so when a user asks whether their `ANTHROPIC_API_KEY` leaks to a gateway.

## Timeouts and retries

No config field changes any of these. Do not invent one; tell the user the
limit is fixed.

- A streamed response that delivers no data for two minutes is canceled and
  retried as a transient error. A step of the main agent loop is retried up
  to five times with waits of 5, 10, 20, 40 and 80 seconds. Context compaction
  and the helper calls (session titles, commit messages, change descriptions,
  side questions) are retried up to three times with waits of 5, 10 and 20
  seconds. The two minutes start when the request is sent, so a slow first
  byte counts. Server keepalives (SSE comments, Anthropic pings) count as
  data. Tool run time does not.
- `angela agent create` is not streamed and gives up after two minutes in
  total.
- With `continuation: websocket`, an idle connection is kept for about five
  minutes. After that, or when the server drops it, the next call reconnects
  and sends the full history once. That is not an error.
- With `options.debug` on, a request body is logged as it is sent and a
  response body once the response is closed, so a long streamed answer shows
  in the log only when it ends or is canceled. A WebSocket logs only the
  handshake status and headers. Only response headers named like
  `authorization`, `api-key`, `token` or `secret` are redacted, so `Set-Cookie`
  is logged as it is. Bodies are not redacted either, so tell the user the log
  can hold their prompts before they share it.
