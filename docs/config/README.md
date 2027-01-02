# Config

> [!NOTE]
> This document was designed for both humans and agents.

> [!TIP]
>
> Angela can configure itself via a builtin config skill. That is to say, you
> can generally just tell Angela what you want to configure using natural
> language, and it will make the edit and check it with
> `angela config validate` before reporting back.

Angela reads two global files at startup: shared `angela.json`, then private
`.angela.json`. Both live in `~/.config/angela` by default
(`%USERPROFILE%\.config\angela` on Windows). Set `ANGELA_GLOBAL_CONFIG` to
change the directory. Both files must be strict JSON: comments and
trailing commas are rejected. Some examples below are tagged `jsonc` and carry
`//` comments as explanation, so strip those before copying them.

```json
{
  "$schema": "https://raw.githubusercontent.com/NaturalSelect/angela/main/schema.json",
  "providers": {
    "ollama": {
      "type": "ollama",
      "base_url": "http://localhost:11434/v1"
    }
  },
  "permissions": {
    "allowed_tools": ["Read", "Edit"]
  },
  "mcp": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer $GITHUB_TOKEN" }
    }
  }
}
```

Local providers such as Ollama discover their models automatically. Declare
models yourself only when you need to; see [Providers](#providers).

Selected string fields — API keys, MCP headers, and similar credential-bearing
values — run through shell expansion when they are used, so `$VAR` and
`$(cmd)` work in the global config:

```json
{
  "providers": {
    "my-secret-provider": {
      "type": "openai-compat",
      "base_url": "https://api.example.com/v1",
      "api_key": "$(op read my-secret-key)"
    }
  }
}
```

A project-level `angela.json` restricts `$(cmd)` in some of these fields —
see [Security](#security).

## Security

Both global files are trusted, including a shared `angela.json` synced through
Git. Review changes before using them. A project `.angela.json` does not gain
this trust just because it has the same name as the private global file.

Angela loads project files automatically from the working directory up to the
git worktree root, even in a repository you just cloned. The system and both
global configs get full shell expansion, `$(cmd)` included, wherever offered. A
project-level config is more restricted: the fields most likely to matter for
credential exfiltration or a hostile takeover only expand plain
`$VAR`/`${VAR}` and a leading `~`, never `$(cmd)`:

- Permission rule patterns (`permissions.rules[].pattern`)
- Provider data fields: `api_key`, `base_url`, `extra_headers`
- MCP data fields: `url`, `headers`, `oauth_client_id`, `oauth_client_secret`

Header maps merge by exact header name. If any project header remains, Angela
uses environment-only expansion for the entire map. Adding a workspace header
cannot enable commands in the other entries. A `null` value keeps an inherited
header. Use an empty string to remove it. A project or workspace `base_url`
cannot receive a provider's inherited global headers. Discovery resolves the
API key independently of headers, just like inference.

Only the startup environment, system config and global config can set the
Bedrock and Vertex AI SDK endpoints through `ANTHROPIC_BEDROCK_BASE_URL`
and `GOOGLE_VERTEX_BASE_URL`. The same restriction applies to
`VERTEXAI_LOCATION`, `VERTEXAI_PROJECT` and their `ANGELA_` overrides,
since Vertex uses them to build the request URL. References in these
settings also use only trusted environment values.

Only the system and global configs can set [startup defaults](#startup-defaults),
[Web fetch](#web-fetch) options, [Web search](#web-search) base URLs and the
[Funnel auth key](#funnel-authentication)
`options.remote.tailscale_auth_key`. None supports command substitution.

Everywhere else — including MCP and LSP `command`, `args`, and `env` — a
project config keeps full shell expansion, since those fields already run an
arbitrary program; restricting command substitution inside them would not
add any safety. A project config can still point an MCP or LSP server's
`command` at anything, so the advice above stands: don't launch Angela in a
directory whose config you haven't read.

### OAuth credentials and Git

Angela stores provider and MCP OAuth tokens only in `.oauth.json` in the
**global config directory**. It is not a config layer. Use `angela login copilot`
or the MCP sign-in dialog rather than pasting a token into a config file.

For Copilot OAuth, Angela uses the catalog endpoint unless the system or global
config sets `providers.copilot.base_url`. Use a literal URL or a single `$VAR`
from the startup environment. Project and workspace settings cannot redirect
this credential.

**Upgrading:** Angela ignores `providers.<id>.oauth`, an `api_key` matching
that entry's access token, and `mcp.<name>.oauth_token` in config files.
It neither migrates nor deletes them. Remove these entries and any copies of
the tokens manually, then sign in again. Keep unrelated static API keys and
MCP's `"oauth": true` setting. Revoke or rotate any credentials ever exposed.

Angela creates `.gitignore` in the global config directory only if it is
missing. The defaults ignore `.angela.json`, `.oauth.json`, local state such
as `recent_models.json` and `projects.json`, locks and temporary files.
Angela never edits an existing `.gitignore`. If you manage it yourself, make
sure it ignores `/.oauth.json` and `/.oauth.json.*.tmp`. If either is exposed,
Angela warns and blocks new authorization and token refresh. Valid tokens and
logout still work.
Check permissions and conflicting rules with `angela config validate`; it
checks protection without changing `.gitignore`. Git ignores do not apply to
already tracked files. Stop tracking those yourself (for example, run
`git rm --cached -- .oauth.json` in that directory if Git tracks it).

### Data masking

Masking is off by default. To mask text for all models except an internal
provider, and re-enable it for a model that provider forwards externally,
merge these fields into your existing configuration:

```json
{
  "options": { "data_masking": true },
  "providers": {
    "internal": {
      "data_masking": false,
      "models": [{ "id": "forwarded", "data_masking": true }]
    }
  }
}
```

Angela checks the actual destination of each request, including title,
summary, image prompt and decision calls. It does not infer trust from URLs.
A model setting overrides the provider, which overrides the global default.
`angela --data-masking` forces masking for every model, even when a project
config disables it. `angela run --data-masking=false` forces it off.

Open **Data Masking** in the command palette and choose **Inherit**,
**Force on** or **Force off**. Press Enter to confirm or Esc to cancel.
The choice applies to this workspace until exit. Forced modes
override even the flag. Inherit restores the flag or file settings. Changes
apply to the next turn or independent task, not an in-flight request or retry.

Angela replaces recognized credentials, connection strings, mainland Chinese
phone and ID numbers, IP addresses and selected time zones and locales with
session-specific placeholders. It restores them before local tool execution
and display. Credential detection runs locally with Betterleaks and rules for
HTTP headers, URL parameters, command arguments and nested JSON string values.
Short values under six bytes are masked in credential context, not throughout
unrelated text. A scan failure or JSON nesting deeper than 64 levels stops the
request rather than sending the original content.

Detection is best effort. It does not inspect images, encrypt
local data or filter a tool's own network traffic. Turning masking off can
send earlier history in clear text. Turning it on cannot retract earlier calls.

The local SQLite database stores the original values in **plain text**,
including matches from prompts that may not appear in chat. Delete the session
to delete its mapping, or trim the session with `angela vacuum --trim-session`.
Deleting a single message or running ordinary vacuum does not remove it.
Requests without a session keep mappings in memory for that request only.

## Where config lives

Angela merges files in this order, **later files taking precedence**:

| Layer | Path |
| --- | --- |
| System | `/etc/angela/angela.json` (not used on Windows) |
| Global, shared | `<global>/angela.json` |
| Global, private | `<global>/.angela.json` |
| Project | `angela.json`, then `.angela.json` in each directory from the git root down to the working directory |
| Workspace | `<data_directory>/angela.json` (usually `.angela/angela.json`) |

`<global>` is `$ANGELA_GLOBAL_CONFIG` if set, otherwise `$XDG_CONFIG_HOME/angela`
(default `~/.config/angela`, or `%USERPROFILE%\.config\angela` on Windows).
The override is a directory, not a filename.

Project config is discovered by walking up from the working directory to the
git worktree root, or only the working directory itself outside a git
repository, so an unrelated `angela.json` above the project is never picked
up. A closer directory beats a farther one, and `.angela.json` beats
`angela.json` in the same directory. A file that several entries resolve to
(for example a symlink to the global config) is read once, at the highest
priority it was found.

Layers are merged key by key, and the higher priority wins. Exceptions:

- **Arrays are concatenated**, lowest layer first. A project's `hooks`,
  `permissions.rules` and similar lists add to the global ones instead of
  replacing them.
- **Agent permission fields are replaced.** For each agent, `allowed_tools`,
  `disabled_tools`, `allowed_mcp` and `allowed_agents` come entirely from the
  highest layer that sets them, so a project can narrow an agent's tools.
- **Agent models are selected as a unit.** A higher layer that sets a source
  in `agents.<id>.model` replaces the whole selection, even if it repeats the
  same source. That drops any lower layer's `variant` override. Setting only
  `variant` replaces the presets without changing the source. See
  [Agent models](#agent-models).

### Where changes are saved

When Angela saves a setting, it looks **only in the requested scope** (global
or workspace), not across the merged config. It updates the highest-priority
file in that scope that defines the **full key**. A new global key goes in
shared `angela.json`; a workspace write stays in `<data_directory>/angela.json`.
Removing a key through Angela removes **all** its definitions in that scope,
so a value from another scope may become visible.

For example, a private `providers.acme.base_url` does not make a new
`providers.acme.api_key` private. To keep a static key private, define
`providers.acme.api_key` in the global `.angela.json` **before** saving it in
the TUI. Prefer an environment reference such as `$ACME_API_KEY` to a literal
secret. Check shared files for secrets before committing them.

### Data directories

Angela keeps application data in two kinds of data directory:

- The global data directory is `$XDG_DATA_HOME/angela` when that variable is
  set, otherwise `~/.local/share/angela` on Unix-like systems and
  `%LOCALAPPDATA%\angela` on Windows. It holds the provider catalog cache,
  unless `ANGELA_CACHE_DIR` is set. Then the cache is
  `$ANGELA_CACHE_DIR/providers.json` instead. In the Windows sandbox, if
  neither variable is set, the catalog uses private session temp because
  redirected LocalAppData can deny atomic file replacement. This cache
  disappears at exit. The session database does not.
- The project data directory is `options.data_directory`, which `--data-dir`
  overrides. It defaults to the nearest `.angela` directory found by walking
  up from the working directory, otherwise `<working directory>/.angela`. It
  holds the session database, the logs and the workspace config layer.

## Configuration Reference

`angela.json` and `.angela.json` use the same schema. See
[`schema.json`](../../schema.json).

### Startup defaults

OS-level sandboxing is on by default. Yolo mode is off. These independent
top-level settings in your global `angela.json` or `.angela.json` show the
defaults:

```json
{
  "yolo": false,
  "sandbox": true
}
```

Only system and global files can change these defaults. Angela ignores these
booleans in project and workspace files.
Restart to pick up changed defaults. Explicit flags override one launch:

```bash
angela --yolo=false               # Restore normal prompts if yolo was enabled
angela run --sandbox=false "..."  # Skip sandboxing without changing approvals
angela --sandbox                  # Override a configured opt-out
```

- `yolo` has the same effect as `--yolo`. Model-requested reloads always need
  approval and unattended sessions refuse them. Deny rules still apply and branch
  merges still need approval unless you pass `--yolo-merge`. Use
  `--auto-accept-edits` instead of `--yolo` to override configured yolo with
  edits-only approval.
- `sandbox` has the same effect as `--sandbox`. `--sandbox-rw`, `--sandbox-ro`,
  `--sandbox-deny` and `--sandbox-no-network` require it to be enabled by
  config or flag. They are rejected with `--sandbox=false`.

**Trusted configuration.** The sandboxed worker cannot write the system or
shared and private global configuration files, even if they don't exist yet.
Angela rejects overlapping write grants, including a workspace containing
these files. Choose a narrower workspace or grant. The host can still save
settings. Model tools cannot make a host save by requesting a reload.

**Default path exclusions.** Angela denies access to the entire `~/.ssh` and
`~/.gnupg` directories, plus `~/AppData/Roaming/gnupg` on Windows. It skips
built-in paths that do not exist at startup. The sandbox adds these paths
automatically without writing them to your configuration.

**Custom exclusions.** Replace the removed `sandbox_deny` field with a
`deny` rule per path in system or global `permissions.rules`. Use `mode: "path"`
without a tool to cover all tools. For example:

```json
{
  "permissions": {
    "rules": [
      { "action": "deny", "mode": "path", "pattern": "~/.aws/**" },
      { "action": "deny", "mode": "path", "pattern": "private.key" }
    ]
  }
}
```

At startup, static filesystem `deny` rules for literal paths and trees ending
in `/**` add OS exclusions. A rule for a filesystem tool or category can use
`auto` or `path` mode. Exclusions block **all** access by sandboxed processes,
even when the rule names only one tool or action. More selective globs like
`**/.env` and patterns with substitutions remain tool rules at startup. Tool
rules still apply when sandboxing is off. For a single launch, use a literal
path with `--sandbox-deny`:

```bash
angela --sandbox-deny .env
```

- Each explicit exclusion must name an **existing** regular file or directory.
  Use an absolute local path, a path relative to the effective workspace
  (`--cwd`), or `~/` for the trusted home. Missing targets, roots, `..` and
  unsafe symlinks are errors. Flags don't accept globs or substitutions.
- Exclusions override grants. Angela rejects conflicts with the workspace
  itself, its executable, required host state (data and config directories,
  database and sidecars, log and OAuth files), or any engine socket grant.
- Only static, unconditional filesystem `allow` rules in trusted
  `permissions.rules` add OS grants at startup. A literal grants one file;
  a glob grants its literal directory prefix. `--data-dir` overrides a static
  `options.data_directory`; relative paths use the workspace.
- While sandboxing is off, `/sandbox` also pre-fills the resolved data directory,
  grants and exclusions from loaded filesystem rules. Review the draft before
  confirming: project rules and expanded patterns can add paths. Reloading
  configuration or editing an active policy does not reapply defaults.

**Interactive `angela`** uses a replaceable execution worker even with
sandboxing enabled at launch. Use `/sandbox` locally while idle to review and
confirm entry, changes or exit. First collect background job results with
`JobOutput` or discard them with `JobKill`. Each change replaces the worker
and restarts configured MCP servers and language servers. The main process
keeps the UI, model, session database and approval mode. It also keeps the
built-in VS Code connection for editor context and diff approvals. Selected
text can reach the model even when the worker cannot read the file. Use
`--no-vscode-context` to stop sharing it. Approving a diff does not grant the
worker filesystem access.

Failed checks before teardown leave the old worker in place. If cleanup
or replacement fails, or the worker dies, worker operations become unavailable.
Angela doesn't replay operations or undo writes. Check effects before retrying.

**Built-in Git commands.** Whether you select `/commit` or `/describe` in the
terminal or a paired browser, the main process runs Git outside the worker
sandbox. Anyone with a pairing link can request a commit using your signing
settings. Angela captures the Git executable and environment before loading
project settings. Signing works without giving the worker access to your
signing directory. Use these commands only in repositories whose Git
configuration you trust. The commands send the staged diff or branch
comparison to the configured model.

**User shell.** Commands submitted with `!` in the terminal or a paired browser
run in the main process, outside the worker sandbox. They use the launch
environment plus explicit session overrides, not `.env` or project config.
Only run scripts you trust. The command and output become part of session
history and can reach the model. The first command can also generate a title.

The model's Bash, Git and file tools stay in the worker, even after approval.
So do hooks, custom command discovery and the search for `#` file suggestions.
That search follows project symlinks and can reveal filenames before you
choose a file. When you select a file to attach in the terminal, the main
process reads it. Interactive exports also use the host filesystem.

**Fixed policies.** `angela run`, `angela agent create` and `angela acp` cannot
switch policies. In `angela run`, the host reads the `--attach` files you
select relative to `--cwd`. The model receives their contents, even for
files excluded from the sandbox. The host saves the successful final response
to `--output` relative to the original invocation directory. Neither flag
adds a sandbox grant for the selected path or its directory. Model tools,
hooks and automatic discovery still run under the fixed policy.

ACP gets its workspace from the editor and needs
a backend with mid-process entry. Windows and Docker/OCI detection reject
sandboxed ACP. Use `angela acp --sandbox=false` to opt out, or select Landlock
in a Linux container with `--no-docker-sandbox`.

**Linux and macOS.** Sandboxed workers can write the workspace, authorized
data directory and system temp. If temp contains global config, Angela omits
the temp grant. Set `TMPDIR` to a separate directory before launch if needed.
Linux requires Landlock ABI 3 or newer even in Docker. Exclusions also need trusted
`/usr/bin/bwrap` and user, mount, PID and IPC namespaces. On macOS,
unmanaged detached services may retain their old Seatbelt privileges.

**Windows x64.** Angela applies a Process Security Environment (PSEC) when
starting a sandboxed process or replacing a worker. It selects a 1.1 policy
when Windows supports both PSEC 1.1 and network ingress. Other PSEC 1.x
hosts use a networked 1.0 policy. If only the version query is missing,
Angela assumes 1.0. The feature query must still succeed. A failed query or
launch does not trigger a retry with a weaker policy. Windows has no system
config file.

- Both policies require native filesystem deny support for all exclusions,
  including the defaults. Without it, requests with exclusions fail before
  launch.
- Default worker writes cover the workspace, authorized data directory and
  private session temp. Reads include global config, the executable and
  eligible local tool directories. Use existing local paths.
  Writable trees are scanned for reparse points
  and multiply linked files and rejected if either is found.
- Both policies allow outbound connections to remote and localhost providers.
  With the 1.0 policy, a browser on the host may not reach a development
  server inside the sandbox. Do not rely on this to block inbound traffic.
  Private network access remains bidirectional and Windows Firewall still
  applies. Windows rejects child-only network blocking and container socket
  grants. See [Permissions](../../README.md#permissions) for limits.

### Providers

```jsonc
{
  "providers": {
    "deepseek": {
      "type": "openai-compat",        // see the list of types below
      "base_url": "https://api.deepseek.com/v1",
      "api_key": "$DEEPSEEK_API_KEY", // shell expansion works
      "disable": false,               // disable without removing
      "flat_rate": false,             // use flat-rate billing
      "discover_models": true,        // default; merge discovered models with yours (yours win)
      "system_prompt_prefix": "",     // text prepended to the system prompt
      "extra_headers": {},            // additional HTTP headers
      "extra_body": {},               // merged into request bodies
      "provider_options": {},         // provider-specific options
      "anthropic_beta": {},           // anthropic-beta values to force on or off, see below
      "models": [                     // custom models on this provider
        {
          "id": "deepseek-chat",
          "name": "DeepSeek Chat",
          "context_window": 128000,
          "max_tokens": 8192,
          "can_reason": false,
          "supports_attachments": false,
          "cost": {
            "input": 0.27,
            "output": 1.10,
            "cache_write": 0,
            "cache_read": 0.07
          },
          "reasoning_effort": "",     // low, medium, or high
          "reasoning_levels": [],     // supported effort levels
          "think": false,             // default thinking mode for this model
          "anthropic_beta": {},       // layered over the provider's anthropic_beta
          "variants": {}              // named parameter presets, see below
        }
      ]
    }
  }
}
```

`type` is one of `openai-compat` (the default), `openai`, `openrouter`,
`vercel`, `anthropic`, `google`, `azure`, `bedrock`, `google-vertex`,
`litellm`, `llamacpp`, `lmstudio`, `ollama`, `omlx` or `typesafe`. A
`typesafe` provider only offers decision models (see the `decision` slot
below), so it needs no `models` list and no `base_url`, model discovery skips
it, and it cannot be used as a chat model. To satisfy
[`schema.json`](../../schema.json), each model needs `id`, `name`,
`context_window`, `max_tokens` and `can_reason`.
[`supports_attachments`](#attachment-inputs) is optional. The schema rejects
unknown keys on providers and models. Angela ignores unrecognized keys at
load time, so a misspelled key such as `disabled` for `disable` has no effect.

Set `cost` on each model to control how Angela tracks spending. This does not
change what the provider charges.

- Omit `cost` or use `"cost": "auto"` to follow the provider's catalog prices.
  For a custom provider, Angela keeps prices returned by discovery. Otherwise
  it uses the first priced catalog entry with the exact same model ID. If no
  entry matches, the estimated cost is zero.
- Use `"cost": "free"` to count tokens without recording any cost, even when
  the provider reports a charge. `flat_rate: true` does this for the whole provider.
- Use an object to set non-negative USD rates per million tokens. The object
  replaces the entire price table. Omitted rates are zero. For example,
  `"cost": {"input": 1, "output": 5}` counts only input and output tokens.
  OpenRouter's reported charges still take precedence over estimates.

To migrate the old model fields, move `cost_per_1m_in` and `cost_per_1m_out`
into `cost` as `input` and `output`. Move `cost_per_1m_in_cached` to
`cache_write` and `cost_per_1m_out_cached` to `cache_read`. Remove the old
fields before loading the config.

A few less common fields are not in the example:

- Provider `id` and `name` set the identifier and display name.
- `use_responses` forces the OpenAI Responses API on or off. It exists on
  providers and on individual models.
- `continuation` makes follow-up calls send only their new input instead of the
  whole history. It exists on providers and on individual models, and a model's
  value overrides its provider's. `off` turns off what the provider turned on,
  and it is off unless set. It applies to models that use the Responses API on
  `openai`, `openai-compat` and local-service types such as `litellm`, and to
  every model of an `anthropic` provider. `azure`, Copilot and every other type
  ignore it, with one warning per provider. A value other than `http`,
  `websocket` or `off` fails when the config loads.
  - `http` on the Responses API keeps the responses on the server and continues
    them with `previous_response_id`. It is not available with zero data
    retention, and a full resend no longer replays the model's reasoning
    inline. Setting `provider_options.store` to `false`, on the provider or on
    the model, turns the continuation off.
  - `http` on `anthropic` uses message threads, which keep the conversation on
    the server for about five minutes and send follow-ups as new messages only.
    It needs the `message-threads-2026-08-12` beta and is not available with
    zero data retention. Turn it on only for the Anthropic API or a gateway
    that supports that beta. A gateway that ignores the thread field accepts
    the shortened requests without an error and loses the system prompt and
    the history.
  - `websocket` continues the Responses API over a WebSocket connection with
    `store` off. It does not fall back to HTTP, so the gateway has to support
    it, and `debug` logs only show the handshake. Prefer it for OpenAI itself.
    `anthropic` has no WebSocket mode and ignores it. An idle connection is
    kept for about five minutes. After that, or when the server drops it, the
    next call opens a new connection and sends the full history once.
  - Whenever the history is not a strict extension of the previous call, for
    example after compaction, undo, a model switch or a changed system prompt,
    the full history is sent instead.
  - A provider that has it set is kept between turns, so its continuation and
    connections survive. A change to the key, URL, headers or either setting
    builds a new one. A key or URL that resolves differently on every turn, for
    example a command that prints a fresh token, builds a new provider each
    turn and so never continues.
- `speed` requests a processing tier for text calls, including summaries,
  titles, commit messages, change descriptions and agent generation. A model
  overrides its provider, and the last selected variant that sets `speed` wins.
  - `openai` and `openai-compat` set `service_tier` on both HTTP and WebSocket
    requests. `standard` sends `default`, `fast` sends `priority`, and
    `ultrafast` and `flex` are sent unchanged.
  - For [OpenAI Ultrafast mode](https://developers.openai.com/api/docs/guides/ultrafast-mode),
    use an eligible model on the Responses API. Set `use_responses: true` if
    Angela does not recognize a model alias. Angela also passes `ultrafast`
    through to Chat Completions, but OpenAI does not list it for that API.
  - `anthropic` sends `speed: standard` or `speed: fast`. `fast` also requests
    the fast-mode beta unless disabled. With `ultrafast` or `flex`, Angela
    logs a warning and omits `speed`.
    Anthropic's separate capacity setting `service_tier` is not changed.
  - An explicit setting overrides the corresponding native field in
    `provider_options` or `extra_body`. `auto` clears it and lets the server
    choose. Omitting `speed` at every level preserves native settings, including
    the HTTP-only behavior of a provider's top-level `extra_body`.
  - Other provider types and OpenCode's Messages route ignore explicit tiers
    with a warning. Gateways can reject or ignore a tier. Providers may charge
    different rates; Angela does not adjust its cost estimates for speed.
- `prompt_cache_ttl` sets how long the prompt cache entries Angela writes
  live: `5m` or `1h`. It exists on providers and on individual models, and a
  model's value overrides its provider's. `5m` is the API default and leaves
  the requests as they are, and so does leaving it unset. Any other value
  fails when the config loads.
  - `1h` puts a one hour lifetime on every cache breakpoint, so coming back
    after more than five minutes still reads from the cache. Each token written
    costs twice the base input price instead of 1.25 times. Angela uses twice
    the input rate for `1h` writes and the `cache_write` rate for `5m` writes.
  - It applies to `anthropic`, `bedrock`, `google-vertex`, `openrouter` and
    `vercel` providers, and needs no beta. Every other type, and the opencode
    route to Anthropic models, ignores it with a warning.
  - A gateway that drops the `ttl` field writes five minute entries without an
    error, and Angela still prices them at the one hour rate.
  - Changing it in the middle of a session rewrites the cache once. With
    `continuation` on for `anthropic`, the next request also sends the full
    history again.
  - `ANGELA_DISABLE_ANTHROPIC_CACHE` turns off all cache breakpoints, and with
    them this setting.
- `aws_auth_refresh` is a shell command run when Bedrock credentials expire.
- For OAuth use [interactive login](#oauth-credentials-and-git), not a provider
  `oauth` field.
- `request_compression` compresses request bodies of 1 KB or more with one
  `Content-Encoding`: `{"encoding": "br", "level": "6"}`. `encoding` is `gzip`,
  `br`, `zstd` or `deflate`, and `level` is an optional string in that
  encoding's own terms. It is off unless set and only applies to `anthropic`,
  `openai`, `openai-compat`, `google` and `google-vertex` providers. Claude on
  Vertex AI accepts `extra_headers` but rejects `request_compression` and
  custom `base_url` settings. The server must accept the encoding, and an
  unsupported one usually fails with a `400`
  instead of falling back, so test it against your gateway first. The
  highest-priority config layer that names it replaces it as a whole.
- A model's `options` object sets default sampling parameters: `temperature`,
  `top_p`, `top_k`, `frequency_penalty`, `presence_penalty` and
  `provider_options`.

The old model keys `default_max_tokens` and `default_reasoning_effort` were
renamed to `max_tokens` and `reasoning_effort`. A config that still uses them
fails to load.

The `base_url` convention differs by `type`. The Anthropic SDK appends
`v1/messages` itself, so `type: "anthropic"` wants the bare host
(`https://api.anthropic.com`); a trailing `/v1` is stripped automatically.
`openai`, `openai-compat`, and `openrouter` never add a version segment,
so `base_url` must include it.

Headers whose value resolves to the empty string are dropped from the
outgoing request.

For `type: "anthropic"`, the form of `api_key` picks the header. A key that
starts with `Bearer ` is sent only as the `Authorization` header, and so is
every key of the MiniMax providers. Any other key is sent twice, as `x-api-key`
and as `Authorization: Bearer <key>`. A provider that sets `Authorization` or
`x-api-key` in `extra_headers` and has no
`api_key` sends only those headers. With neither, a trusted Anthropic
endpoint falls back to `ANTHROPIC_API_KEY` from the environment and sends
it in both `Authorization` and `x-api-key`.

For Anthropic and Google endpoints set by a project or workspace, omitting
`api_key` never sends credentials inherited from the SDK environment.
Explicit authentication headers in `extra_headers` still work.

A model's `variants` are named parameter presets layered over its own
defaults: each one overrides only the keys it names (`speed`, `think`,
`reasoning_effort`, `context_window`, `max_tokens`, `temperature`, `top_p`,
`top_k`, `frequency_penalty`, `presence_penalty`, `provider_options`,
`anthropic_beta`). Select presets with `slots.<name>.variant` for a slot or
`agents.<id>.model.variant` for one agent.
A model's own `reasoning_levels` are seeded as variants automatically.
A user-defined variant that reuses one of those names replaces its behavior
instead of adding a duplicate.

`variant` takes one name or an ordered list of names, for example
`"variant": ["high", "mcp"]`. The variants apply in list order, and a later one
overrides an earlier one on every key both set, so `["high", "fast"]` and
`["fast", "high"]` can resolve differently. A name the model does not offer is
skipped. An agent's `model.variant` replaces its source's list instead of
extending it. Picking presets for the session replaces the list again.

With `"variants": {"quick": {"speed": "fast"}, "reset": {"speed": "auto"}}`,
`"variant": ["high", "quick"]` requests fast processing alongside high reasoning
on a model that offers `high`. Adding `reset` last clears the speed request
without changing the reasoning effort.

For example, `"variants": { "short": { "context_window": 64000 } }` sets
Angela's window for usage reporting and automatic compaction. It does not
change the provider's limit or the output cap `max_tokens`. Omit the field
to inherit the window. Zero marks it as unknown and skips automatic compaction.

### Attachment inputs

Set `supports_attachments` on a model to choose exactly which files it accepts.
Omit the field to keep the catalog or discovered image capability and the
PDF and recording defaults below. An explicit value replaces those defaults.

| `supports_attachments` | Enabled inputs |
| --- | --- |
| `false` or `[]` | No attachments |
| `true` or `["image"]` | Images only, even on Gemini |
| `["pdf"]` | PDF documents only |
| `["image", "pdf"]` | Images and PDFs |
| `["audio"]` | Audio only |
| `["image", "video"]` | Images and video |
| `["image", "video", "audio"]` | Images, video and audio |

List each type at most once, in any order. If your config uses `supports_audio`
or `supports_video`, remove both keys and list all the types you want to keep
in `supports_attachments`.

A model entry still replaces catalog metadata such as token limits for the same ID.
Here is a complete audio-only entry for an OpenAI-compatible alias. Substitute
the actual model, limits and pricing:

```json
{
  "id": "voice-chat",
  "name": "Voice Chat",
  "context_window": 128000,
  "max_tokens": 8192,
  "can_reason": false,
  "supports_attachments": ["audio"],
  "cost": "free"
}
```

PDF input defaults on for the Gemini models listed below on Google, for
image-capable `claude-` models on Anthropic, and for image-capable `gpt-4o`,
`gpt-4.1` and `gpt-5` families on OpenAI. For other models, include `"pdf"`
in the list if the endpoint supports it. The OpenAI-compatible, Azure,
OpenRouter, Vercel and Bedrock adapters can also send PDFs.

Attach a local PDF with **Ctrl+F**, paste its path, select it with `#`, or
run `angela run --attach report.pdf "Summarize the tables"`. The Read tool
can also open PDFs. Angela checks the file header and sends the original
file, not extracted text or selected pages. The limit is **5 MiB per PDF**,
separate from `options.max_recording_bytes` and `tools.read.max_image_size`.

Audio and video default on for `gemini-2.5-flash`, `gemini-2.5-pro`,
`gemini-3-flash-preview`, `gemini-3-pro-preview`, `gemini-3.1-pro-preview`,
`gemini-3.1-pro-preview-customtools`, `gemini-3.5-flash` and `gemini-3.6-flash`
on the Google adapter, including Gemini on Vertex. Elsewhere they default off.
The model and endpoint must accept the recording. A setting cannot add a
format the adapter cannot send.

| Adapter | Audio | Video |
| --- | --- | --- |
| Google Gemini | WAV, MP3, M4A, Ogg, WebM | MP4, WebM |
| OpenAI, OpenAI-compatible, Azure via Responses | WAV, MP3, M4A, Ogg, WebM | None |
| OpenAI, OpenAI-compatible, Azure via Chat Completions | WAV, MP3 | None |
| OpenRouter, Vercel | WAV, MP3 | None |
| Others, including Claude on Vertex | None | None |

Use `.ogg` for Ogg audio and `.weba` for WebM audio. Angela treats `.webm`
as video even on audio-only models. It checks the container header, not the
tracks. Include `"audio"` in `supports_attachments` when audio is not enabled
by default.

A Gemini alias behind OpenRouter cannot receive MP4 video.
Angela rejects an incompatible PDF or recording before saving the prompt.
Remove it from the draft or switch models. With `angela run`, change
`--model` or remove the offending `--attach`. Angela does not transcode
files or retry without them if the endpoint rejects a codec or payload.

The Read tool can open local recordings in the same formats as prompt
attachments. It checks the file header and sends the entire recording.
Omit `offset` and `limit` when reading recordings or PDFs.

Angela stores the original files in session history. When you switch to an
incompatible model, it sees a placeholder such as `[PDF omitted: report.pdf]`.
Switching to a compatible model sends the bytes again while the message is in
active context, even if the new model uses another provider. Session exports
and debug HTTP logs can contain the files. Text masking does not redact
binary media.

Automatic and regenerated session titles can also send the opening prompt's
original attachments to the title model. Angela sends only formats supported
by that model and its provider. The title model can use a different provider
from the chat model, and its attachment inputs can incur separate charges.

### Timeouts and retries

Angela watches every streamed model response for silence. A response that
delivers no data for two minutes is canceled and retried like any other
transient failure, such as a rate limit, a `5xx` answer or a dropped
connection. The two minutes start when the request is sent, so a model that
needs longer than that before its first byte is cut off too. Keepalives from
the server, such as SSE comment lines and Anthropic pings, count as data, and
the time a tool takes to run does not.

A step of the main agent loop is retried up to five times, waiting 5, 10, 20,
40 and 80 seconds. Context compaction and the helper calls, which write session
titles, commit messages and change descriptions and answer side questions,
are retried up to three times, waiting 5, 10 and 20 seconds. When the last
retry fails, the error reaches you.

No configuration field changes these limits. A gateway that holds a response
back for more than two minutes without sending keepalives will see the
retries.

One call is not streamed: `angela agent create` waits for a single structured
answer and gives up after two minutes in total.

### Anthropic beta features

For `type: "anthropic"` providers, Angela sends the `anthropic-beta` header
itself. The final list is the values you wrote in `extra_headers`, plus the
betas the request needs, plus `anthropic_beta.enable`, minus
`anthropic_beta.disable`. Duplicates collapse and the header is omitted when
the list is empty. Bedrock and Vertex are not affected.

```jsonc
{
  "providers": {
    "anthropic": {
      "anthropic_beta": { "enable": ["advisor-tool-2026-03-01"] },
      "models": [
        {
          "id": "claude-sonnet-5",
          "anthropic_beta": { "disable": ["interleaved-thinking-2025-05-14"] },
          "variants": {
            "mcp": { "anthropic_beta": { "enable": ["mcp-client-2025-11-20"] } }
          }
        }
      ]
    }
  }
}
```

`anthropic_beta` exists on the provider, on each model and on each variant.
The layers stack in that order and the one nearest the request wins for a
given value, so a variant can enable a beta its provider disabled. Within one
layer, `disable` beats `enable`.

These betas are added automatically, only when the configuration uses the
feature they gate. The API rejects beta values it does not know, so nothing
else is added on its own. Put `extra_body` under `provider_options` for it to
reach an Anthropic request.

| Beta | Added when |
| --- | --- |
| `interleaved-thinking-2025-05-14` | thinking is on for the session, or `provider_options.thinking` is set |
| `context-management-2025-06-27` | `extra_body.context_management` is set |
| `compact-2026-01-12` | a `context_management` edit has a `type` starting with `compact_` |
| `fast-mode-2026-02-01` | Effective `speed` is `fast`, including a native `extra_body.speed` when not overridden |
| `task-budgets-2026-03-13` | `extra_body.output_config.task_budget` is set |
| `thinking-display-updates-2026-08-18` | `provider_options.thinking_display` is `updates` |
| `mcp-client-2025-11-20` | `extra_body.mcp_servers` is set |

A nested `extra_body.output_config` is merged into the request instead of
replacing it, so a reasoning effort Angela sets is kept.

Features that are generally available need no beta, and neither does the
1M-token context. Name any other beta in `enable`, for example
`advisor-tool-2026-03-01`. Angela does not imitate Claude Code, so
`claude-code-20250219` and `oauth-2025-04-20` are never added for you.

### Slots

A slot either selects a model directly or names another slot with `alias`.
Thinking mode, sampling parameters, and variant presets live on the model's
catalog entry under `providers`. A slot's `variant` names those presets.

| Field      | Type                      | Notes |
| ---------- | ------------------------- | ----- |
| `provider` | string                    | Required for a direct selection. A key in `providers`. |
| `model`    | string                    | Required for a direct selection. The provider's model ID. |
| `variant`  | string or list of strings | Optional presets applied in order. On an alias, `[]` clears inherited presets. |
| `alias`    | string                    | Another slot's name. Only `variant` may appear alongside it. |

`main` and `chore` are the standard chat slots. An agent can also name any
other key you add under `slots`. Even `inherited` is an ordinary slot name
or alias target now. To follow a host session, use
`"model": { "inherited": true }` on the agent, not a slot named `inherited`.

To switch a group of agents together, give them a shared slot:

```json
{
  "slots": { "shared": { "alias": "chore", "variant": ["low", "fast"] } },
  "agents": {
    "explore": { "model": { "slot": "shared" } },
    "general": { "model": { "slot": "shared" } }
  }
}
```

Change `slots.shared.alias` to `main` and run `/reload` to switch both agents.
The agents use the target's provider and model. Here `shared` replaces the
entire list of target presets with `low` followed by `fast`. Omit `variant`
to inherit the target's presets, or set it to `[]` to use the model without
presets. In an alias chain, the first explicit `variant` starting from the
requested slot wins, including `[]`. An agent's `model.variant` replaces
those slot defaults. Explicit user choices still take priority.

Aliases can point to slots defined later or in a higher-priority config file.
To change an alias's presets in a higher layer, repeat `alias` alongside
`variant`. Declaring just `alias` restores inheritance even if the target is
the same. To replace an alias with a direct selection, set both `provider`
and `model`. Neither switch carries over the previous slot's presets.
Empty names, missing targets, and cycles are errors.

Angela also ships a hidden `image` agent pointed at the `image` slot, which
selects the model used by the built-in `ImageGenerate`/`ImageEdit` tools; it
needs a provider of type `openai` or `openai-compat` that implements
`/images/*`, has an `api_key` and is not disabled. With no image model
configured, Angela uses the default image model from the `openai` provider,
never a chat model. By default the tools are only registered in a terminal
that supports Kitty graphics Unicode placeholders — auto-detected for kitty,
Ghostty, and Rio, but not VS Code's integrated terminal or WezTerm. Override
detection with `--kitty-placeholders`/`--kitty-placeholders=false` (per
launch) or `options.tui.kitty_placeholders` (persistent). Set
`options.enable_image_tools` to `true` (or pass `--enable-image-tools`) to
register the tools in any terminal; where inline previews are unsupported no
image is shown, and the original can be saved with the "Export Image"
command. Set it to `false` (or pass `--enable-image-tools=false`) to turn the
tools off. Each result also carries a downscaled preview image, which Angela
does not send to the model by default: the model gets only the text caption
(image ID, size and model) and can still pass the ID to `ImageEdit`. Set
`options.image_tool_context` to `true` to send the preview image as well. The
terminal preview and "Export Image" work either way. See
[Internal Agents](../agents/#internal-agents) for how hidden agents work.

```jsonc
{
  "slots": {
    "main": {
      "provider": "anthropic",
      "model": "claude-sonnet-4-20250514"
    },
    "chore": {
      "provider": "anthropic",
      "model": "claude-haiku-4-20250514",
      "variant": "fast"
    },
    "image": {
      "provider": "openai",
      "model": "gpt-image-1"
    }
  }
}
```

The `decision` slot, read by the hidden `decision` agent, names a decision
model. That is not a chat model: it answers typed questions, such as picking
one choice from a list. The slot takes a provider of type `google` (the Gemini
Developer API only, not Vertex; default model `gemini-decision-1`) or
`typesafe` (default model `jev-latest`, default base URL
`https://api.typesafe.ai`), and the provider needs an `api_key`. There is no
chat fallback: without a configured decision model, a caller that asks for
one gets an error. This is infrastructure only; nothing in Angela calls the
decision model yet.

```jsonc
{
  "providers": {
    "typesafe": {
      "type": "typesafe",
      "api_key": "$TYPESAFE_API_KEY"
    }
  },
  "slots": {
    "decision": {
      "provider": "typesafe",
      "model": "jev-latest"
    }
  }
}
```

### Agent models

Use `agents.<id>.model` to change one agent without changing a shared slot.
The same `model` object works in a markdown agent's YAML frontmatter.
To select a specific model, define `provider` and `model` in a [slot](#slots)
and reference it with `model.slot`. To follow the host instead, set
`model.inherited` to `true`. Either source can take a `variant`. Set only
`variant` to change just the presets. Use `""` or `[]` to clear them.

```json
{
  "slots": {
    "worker": { "provider": "openai", "model": "gpt-5" }
  },
  "agents": {
    "explore": { "model": { "slot": "main", "variant": "high" } },
    "general": { "model": { "slot": "worker" } },
    "plan": { "model": { "inherited": true } },
    "compact": { "model": { "variant": [] } }
  }
}
```

Only `inherited: true` follows the host's current model. Sharing its slot
is not enough. Here `plan` follows its caller and `compact` keeps its
built-in inheritance but runs without presets. Without a host, an inheriting
chat agent uses `coder`'s configured selection. `coder` cannot inherit and
falls back to `main`.

A tree-wide choice for an agent overrides its config, and a session choice
overrides both. Each follows the [same replacement rule](#where-config-lives)
as config layers. Runtime choices can still name a model directly. Moving
model IDs into slots does not change saved session choices.

> [!WARNING]
> Putting `provider` or `model` inside an agent's `model` object prevents the
> JSON config from loading. Move those IDs to a slot in every affected layer.
> Replace an agent entry like `{ "slot": "main", "variant": "high" }` with
> `{ "model": { "slot": "main", "variant": "high" } }`. Replace the old
> `{ "slot": "inherited" }` with `{ "model": { "inherited": true } }`.
> Leaving either `slot` or `variant` at agent level drops the entire JSON
> entry with a warning, including `disabled` and tool restrictions. Markdown
> rejects the file for either kind of invalid configuration.
> See [migration examples](../agents/README.md#migrating-existing-agents).

### MCP Servers

```jsonc
{
  "mcp": {
    "github": {
      "type": "http",                  // stdio, sse, or http
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer $GH_PAT" },
      "timeout": 10,                   // startup timeout in seconds
      "disabled": false,
      "disabled_tools": [],            // tools from this server to hide
      "enabled_tools": [],             // allow only these tools
      "oauth": false,                  // enable OAuth 2.1 for HTTP or SSE
      "oauth_client_id": "",           // pre-registered OAuth client ID
      "oauth_client_secret": "",       // pre-registered OAuth client secret
      "oauth_callback_port": 0         // fixed localhost port for OAuth callback
    },
    "filesystem": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@anthropic/mcp-filesystem"],
      "env": { "HOME": "/home/user" }
    }
  }
}
```

> [!NOTE]
> Angela does not support native computer use (screenshots, mouse, keyboard,
> or GUI control). If you need it, deploy an MCP server that provides these
> tools on the computer you want to operate, and connect Angela to it through
> the `mcp` section above. Use `stdio` when the server runs on the same
> machine as Angela, or `http`/`sse` when it runs on a remote machine.

#### OAuth for HTTP and SSE servers

With `"oauth": true`, Angela manages the `Authorization` header. For `http`,
Angela omits all headers from the `headers` setting. For `sse`, it keeps
all configured headers except `Authorization`.

When you need to sign in, Angela automatically opens an authentication
dialog in the terminal. Press **Enter** to open your browser and sign in.
If you skip sign-in or it fails, open `/mcp`, select the server marked
**needs authentication** or **error**, and press **Space** to restart it.
When the dialog reappears, press **Enter** to retry.

Angela can refresh a saved token in the background without opening a browser.
If the server supplies only an access token, Angela can reuse it after a
restart only if it has a known expiry time that has not passed. Without an
expiry or a refresh token, the login works for the current connection, but
you must sign in again after a restart or reconnect.

#### Container servers

A `container` server runs the MCP server in a container that Angela starts
through the Docker or Podman API socket, and speaks MCP over the container's
stdin and stdout. No `docker` or `podman` command is needed, and it keeps
working inside `--sandbox` once the socket is allowed (see below).

```jsonc
{
  "mcp": {
    "time": {
      "type": "container",
      "image": "mcp/time",
      "args": ["--local-timezone=UTC"],       // arguments for the image
      "env": { "TOKEN": "$TOKEN" },           // never inherited from the host
      "volumes": ["./data:/data:ro"],         // source:target[:ro,rw,z,Z]
      "network": "none",                      // bridge (default), none or host
      "workdir": "/data"
    },
    "stack": {
      "type": "container",
      "compose": "./docker-compose.yaml",     // relative to the project directory
      "service": "mcp"                        // its depends_on services start first
    }
  }
}
```

- **Engine.** One engine serves every container server. Angela uses `DOCKER_HOST`,
  then `CONTAINER_HOST`, then the first Docker or Podman socket found on the
  machine. Rootless Podman needs its socket running:
  `systemctl --user start podman.socket`.

  ```sh
  export DOCKER_HOST=unix:///run/user/1000/podman/podman.sock
  ```

  There is no config setting for the engine address. A project config could use
  one to reach another host and send your volumes and environment with it.
  Set the variable in your shell, or in the `env` map of the system or global
  config. A project `env` cannot set `DOCKER_HOST`, `CONTAINER_HOST`,
  `XDG_RUNTIME_DIR`, `HOME`, `USERPROFILE`, `ANGELA_GLOBAL_CONFIG` or
  `XDG_CONFIG_HOME`, because they decide where the engine and the global config
  are found. A change applies to servers that start afterwards, not to running
  ones.
- **Sandbox.** A container server connects to the engine socket from the Angela
  process, so under `--sandbox` it fails to start unless the socket is allowed
  with `--sandbox-allow-docker-socket` (detected Unix sockets) or `/sandbox`
  (individual sockets). In the TUI, the worker makes this connection and
  restarts MCP on policy changes. Review preselected sockets before entry.
  **An engine can mount host paths**, so socket grants conflict with any
  path exclusion. Below Landlock ABI 9, Angela's MCP check cannot prevent
  other programs from connecting to an ungranted pathname socket.
- **Expansion.** `args` and `env` expand `$VAR` and `$(cmd)` like a `stdio`
  server. Every other field expands only `$VAR`, in every config layer.
- **Images.** Angela never pulls an image and does not read registry
  credentials. Pull the image with `docker` or `podman` first. If it is not
  present locally, the server refuses to start and the error says so. The
  default startup timeout stays 10 seconds.
- **Cleanup.** The container is removed when the server stops. After a crash,
  the next start removes the leftover dependency containers and networks of the
  same server.
- **Rootful Docker.** The container runs as root by default, so it writes root
  owned files into writable mounts. Set `user` in a compose file, or mount
  read-only.

With `compose`, set `service` and nothing about the image itself: `args`,
`env`, `volumes`, `network` and `workdir` belong in the compose file, and
`timeout` still applies. The file is read the way
`docker compose` reads it, including `.env`, host environment interpolation,
`include` and `extends`. Angela starts the
service and the services it needs with `depends_on`, waits for `service_healthy`
and `service_completed_successfully`, and puts them on one private network where
each service answers to its name. Naming a service enables its own `profiles`,
as `docker compose run` does. A required dependency that belongs to another
profile is an error. Editing the compose file does not restart a
running server; disable and enable the server, or restart Angela.

These compose fields are used: `image`, `command`, `entrypoint`,
`environment`, `env_file`, `volumes` (bind, named volume and tmpfs),
`working_dir`, `user`, `depends_on`, `healthcheck`, `labels`, `networks`
(aliases only), `network_mode` (`none`, `host`, `bridge`), `pull_policy`
(`missing`, `if_not_present` and `never` only, since nothing is pulled),
`profiles`, `init`, `shm_size`, `extra_hosts` and `tty` (dependencies only).
These only narrow the container or set its own identity, so they are used
too: `cap_drop`, `read_only`, `tmpfs`, `security_opt` (only
`no-new-privileges`), `mem_limit`, `mem_reservation`, `memswap_limit`, `cpus`,
`cpu_shares`, `cpu_period`, `cpu_quota`, `cpuset`, `pids_limit`, `hostname`,
`domainname`, `dns`, `dns_search`, `dns_opt` and `stop_signal`. A negative
limit is an error because it would lift the limit. `deploy.resources.limits`
(`cpus`, `memory`, `pids`) and `deploy.resources.reservations.memory` mean the
same as `cpus`, `mem_limit`, `pids_limit` and `mem_reservation`, and must agree
with them when both are set. `mem_swappiness` is used too, but an engine on
cgroup v2 cannot apply it (Podman cannot start the container and Docker would
drop it), so Angela stops with an error before it creates anything; this is the
case on most current hosts. A tmpfs takes `size`,
`mode`, `uid`, `gid`, `nr_inodes`, `rw`, `ro`, `exec`, `noexec`, `nosuid` and
`nodev`; `suid` and `dev` are errors. These are ignored with a warning:
`restart`, the rest of `deploy` (swarm scheduling such as `replicas`,
`restart_policy` and `placement`), `logging`, `ports`, `expose`,
`container_name`, `stdin_open`, `attach`, `develop`, `scale` and `build` next
to an `image`. Everything else is an error that names the service and the
field, including `privileged`, `cap_add`, `devices`, any `security_opt` other
than `no-new-privileges`, `volumes_from`, `sysctls`, `ulimits`, `group_add`,
`deploy.resources.reservations.devices` (GPUs), `deploy.resources.reservations.cpus`,
host namespaces and a service without an `image`. Angela never builds images.

### LSP Servers

```jsonc
{
  "lsp": {
    "go": {
      "command": "gopls",
      "args": [],
      "env": { "GOPATH": "$HOME/go" },
      "filetypes": ["go", "mod"],
      "root_markers": ["go.mod"],
      "timeout": 30,                   // startup timeout in seconds
      "disabled": false,
      "init_options": {},              // initialization options
      "options": {}                    // server-specific settings
    }
  }
}
```

### Hooks

**Experimental** — no compatibility guarantee; may change or be removed in a
future release. See the [hooks docs](../hooks/) for the full guide.

```jsonc
{
  "hooks": {
    "PreToolUse": [
      {
        "name": "no-rm-rf",           // friendly name shown in the TUI
        "matcher": "^Bash$",          // regex tested against the tool name
        "command": "./hooks/no-rm-rf.sh",
        "timeout": 10                 // seconds; default 30
      }
    ]
  }
}
```

### Permissions

```jsonc
{
  "permissions": {
    // Tools that don't require permission prompts.
    "allowed_tools": ["Read", "LS", "Grep"],

    // Declarative permission rules. Precedence: deny > ask > allow. An
    // "ask" rule always reaches a real prompt, even where auto-accept
    // edits, a PreToolUse hook, or an earlier grant in the same session
    // would otherwise skip it.
    "rules": [
      { "action": "deny",  "tool": "read",    "pattern": "**/.env", "mode": "path" },
      { "action": "ask",   "tool": "Bash",    "pattern": "git push*" },
      { "action": "allow", "tool": "Bash",    "pattern": "git status*" },
      { "action": "allow", "tool": "network", "pattern": "docs.example.com", "mode": "domain" }
    ],

    // What to do when no rule matches: "ask" (default) or "deny".
    "prompt": "ask"
  }
}
```

**Deny always wins** regardless of rule order. Commands are judged link
by link — allowing `ls*` does not let `ls && rm -rf /` through. Some
verbs (`rm`, `kill`, `git push`, ...) always prompt.

A rule's `tool` is either an exact tool name or an access category. Tool
names are case-sensitive, so `"bash"` matches nothing and `"Bash"` matches
the Bash tool. The categories are `read`, `list`, `edit`, `execute`,
`network`, `mcp` and `merge`. Leave `tool` empty or `"*"` to match any tool.
The older names `download`, `fetch`, `search` and `write` still work as
aliases for `network` and `edit`.

A rule's `mode` chooses how `pattern` is compared:

| Mode     | Meaning                                                                       |
| -------- | ----------------------------------------------------------------------------- |
| `auto`   | The default. `path` for read, list and edit rules, otherwise `free`.          |
| `path`   | A filesystem path, where `*` stops at a separator and `**` crosses it.         |
| `free`   | Free text, where `*` crosses anything. Used for commands and URLs.             |
| `domain` | The host of a URL, matching the host itself and any subdomain of it.          |

### Options

```jsonc
{
  "options": {
    // Paths and directories
    "context_paths": [".cursorrules", "ANGELA.md"],
    "global_context_paths": ["~/.config/angela/ANGELA.md"], // see the note below
    "skills_paths": ["./skills"],
    "agent_paths": ["~/.config/angela/agents"],
    "data_directory": ".angela",
    "initialize_as": "AGENTS.md",
    "disabled_skills": [],
    "disabled_tools": [],

    // Reminders injected at the end of every turn (unlike context files,
    // these stay in view as the conversation grows).
    "reminders": ["Always run gofumpt before you finish a change"],

    // Behavior
    "max_parallel_tool_calls": 0,
    "max_recording_bytes": 12582912,
    "debug": false,
    "debug_lsp": false,
    "auto_lsp": false,
    "progress": true,
    "disable_metrics": false,
    "disable_provider_auto_update": false,
    "disable_default_providers": false,
    "enable_image_tools": true,         // unset = only with Kitty previews; true = any terminal; false = off
    "image_tool_context": false,        // true = also send the preview image of ImageGenerate/ImageEdit results to the model; default false = text caption only
    "notifications": "auto",          // auto, native, osc, bell, or disabled
    "subagent_depth": 2,              // max nesting for agent tool dispatches
    "commit_diff_runes": 48000,       // characters of the staged diff `angela commit` and /commit send to the model; `angela describe` and /describe apply it to the branch comparison
    "describe_language": "Simplified Chinese", // language for the text and headings of `angela describe` and /describe; omit or leave blank to keep the prompt's default

    "translation": {
      "enabled": false,
      "working_language": "English",
      "communication_language": "Simplified Chinese"
    },

    // Attribution
    "attribution": {
      "trailer_style": "assisted-by", // none, co-authored-by, or assisted-by
      "generated_with": true
    },

    // Compaction (auto-summarize long conversations)
    "compaction": {
      "auto": true,
      "large_context_threshold": 200000,
      "reserved": 20000,
      "small_context_ratio": 0.2
    },

    "remote": {
      "tailscale_auth_key": "$FUNNEL_KEY"
    },

    // Terminal UI
    "tui": {
      "compact_mode": false,
      "diff_mode": "split",           // unified or split
      "transparent": false,
      "scrollbar": "default",         // default, always, or never
      "kitty_placeholders": true,     // unset = auto-detect Kitty Unicode placeholders
      "show_summary": false,          // false (default) folds conversation summaries and the automatic resume prompt after them to one line
      "completions": {
        "max_depth": 0,              // 0 = no limit
        "max_items": 0               // 0 = no limit
      }
    }
  }
}
```

`options.max_recording_bytes` is a positive integer. It limits the combined
raw audio and video bytes in each new prompt. The same limit applies
separately to each Read tool call. It does not limit historical replay.
The default is 12 MiB, about 16 MiB after base64 encoding. The separate 5 MiB
image limit is unchanged. Larger values increase memory, session storage and
request sizes. See [Attachment inputs](#attachment-inputs) for model support.

`options.max_parallel_tool_calls` limits how many tool calls an agent can run
at once from one model response. Set it to `1` to run calls one at a time.
Omit it or set it to `0` to use the Fantasy default (currently `5`). Negative
values are rejected.

`options.debug`, or `--debug` for one run, writes the traffic with every
provider to the log (see `angela logs`). Each request body is logged as it is
sent and each response body once the response is closed, so a long streamed
answer shows up only when it ends or is canceled. A request body sent
compressed is logged as its size, and a WebSocket connection
(`continuation: "websocket"`) logs only the handshake status and headers.
Request headers are not logged. A response header whose name contains
`authorization`, `api-key`, `token` or `secret` is replaced with `[REDACTED]`;
every other response header, `Set-Cookie` included, is logged as it is. Bodies
are logged as they are too, so the log can hold your prompts and file
contents.

> [!IMPORTANT]
> These skill paths load by default — you do NOT need to add them to
> `skills_paths`: `.agents/skills`, `.angela/skills`, `.claude/skills`,
> `.cursor/skills`.

> [!IMPORTANT]
> `global_context_paths` already defaults to `ANGELA.md` in the global config
> directory and `AGENTS.md` one level above it, which is
> `~/.config/angela/ANGELA.md` and `~/.config/AGENTS.md` unless
> `XDG_CONFIG_HOME` or `ANGELA_GLOBAL_CONFIG` moves the config directory.
> Create either file and Angela loads it into every project's system prompt
> with no config change. Only set `global_context_paths` yourself to point at
> a different location.

Angela adds these default locations on top of any paths you list. Later
layers add to the lists instead of replacing them.

| Setting         | Always searched                                                                                  |
| --------------- | ------------------------------------------------------------------------------------------------ |
| `skills_paths`  | Global: `~/.config/angela/skills`, `~/.config/agents/skills`, `~/.agents/skills`, `~/.claude/skills`. Project: `.agents/skills`, `.angela/skills`, `.claude/skills`, `.cursor/skills`. `ANGELA_SKILLS_DIR` replaces the global list. |
| `agent_paths`   | See [Agents](../agents/). `ANGELA_AGENTS_DIR` replaces the global list.                           |

Two defaults depend on the environment. Outside a git repository, `ls` and
the file completions are capped at depth 2 and 100 items unless you set
`tools.ls` or `options.tui.completions` yourself. In Apple Terminal,
`options.tui.transparent` defaults to `true`.

Some older options were renamed. `options.attribution.co_authored_by` is
deprecated in favor of `trailer_style`. `options.disable_notifications` and
`options.notification_style` are read as `notifications` without rewriting
your files on startup.

#### Funnel authentication

`options.remote.tailscale_auth_key` registers the local Tailscale node when
starting **Tailscale Funnel** in `/remote`. It does not replace Angela's
pairing links or grant permission to use Funnel. Angela ignores project and
workspace values and logs a warning without the key.

Prefer `$FUNNEL_KEY` or `${FUNNEL_KEY}` and export that variable before
starting Angela. A literal key also works, but then restrict access to the
config file. Angela reads variables from its startup environment, not from
`env` in any config file. It never runs `$(cmd)` here. Restart Angela after
changing the environment. After editing the file, use **Reload Config & Skills**
and start sharing again.

A nonempty key takes precedence over `TS_AUTHKEY` and `TS_AUTH_KEY`. If
Tailscale rejects it, registration fails instead of retrying interactively.
If the field is missing or expands to an empty string, tsnet checks those
process variables in order. Without other login settings, it then offers
browser login. An empty string in the global config clears a system key.

Only system and global `env` settings can override the startup values of:

- `XDG_DATA_HOME`, `LOCALAPPDATA` and their home directory fallbacks `HOME`
  and `USERPROFILE`, which locate the directory holding node credentials.
- `TS_AUTHKEY`, `TS_AUTH_KEY` and `TSNET_FORCE_LOGIN`, which control node login.
- `TS_CLIENT_SECRET`, `TS_CLIENT_ID`, `TS_ID_TOKEN` and `TS_AUDIENCE`, which
  tsnet consults when no auth key is set.

Angela ignores project and workspace overrides for these variables. References
in their values use the startup environment, even on reload.

- **Existing nodes:** Changing the auth key does not switch accounts. To use
  a new account, stop sharing and remove the relevant `funnel/node-N` directory
  under Angela's global data directory before starting again. This removes
  that node's local credentials.
- **Multiple processes:** Each concurrent Funnel instance needs its own node.
  A one-off key registers only one node. Use a reusable key to register several.
  Auth keys expire after at most 90 days. Expiry does not log out registered
  nodes, which have their own node key lifetimes.
- **Tagged nodes:** Grant the tag the `funnel` attribute in your tailnet
  policy's `nodeAttrs`. The default `autogroup:member` excludes tagged nodes.
  Use an auth key, not an OAuth client secret. The latter requires advertised
  tags, which Angela does not set.

### Built-in tools

`tools` tunes the built-in tools. Every key is optional.

```jsonc
{
  "tools": {
    "ls":    { "max_depth": 0, "max_items": 1000 },
    "grep":  { "timeout": 5000000000 },
    "glob":  { "timeout": 30000000000 },
    "read":  { "max_image_size": 204800 },
    "image": { "timeout": 600000000000 }
  }
}
```

| Key                     | Default             | Notes                                              |
| ----------------------- | ------------------- | -------------------------------------------------- |
| `ls.max_depth`          | 0 (no limit)        | Maximum directory depth.                           |
| `ls.max_items`          | 1000                | Maximum entries returned.                          |
| `grep.timeout`          | 5 seconds           | In nanoseconds.                                    |
| `glob.timeout`          | 30 seconds          | In nanoseconds.                                    |
| `read.max_image_size`   | 204800 bytes        | Largest image file the Read tool returns.          |
| `image.timeout`         | 10 minutes          | In nanoseconds. For ImageGenerate and ImageEdit.   |

Timeouts are plain JSON numbers of nanoseconds, not strings such as `"5s"`.
See [Web fetch](#web-fetch) and [Web search](#web-search) for their settings.

### Environment and agents

`env` sets environment variables for Angela and the commands it starts. Values
use the same shell expansion as other credential fields, and a value that
fails to resolve is skipped with a warning.

```json
{
  "env": { "GOPATH": "$HOME/go" }
}
```

To set a variable for the current run only, open the command palette and
choose **Set Environment Variable**. The dialog lists the variables set this
way, and the first row adds another. Pick a row and press `enter` to give it a
new value. The value is typed masked, applies to Angela and the commands it
starts from then on, and is never written to disk. Programs that are already
running, such as MCP and LSP servers, keep the environment they started with.
Pressing `ctrl+r` on a listed variable puts it back to what it held before.

`agents` configures or overrides agents. An unrecognized key such as
`allowed_tool` drops the whole override with a warning. See
[Agent models](#agent-models) for model selection and [Agents](../agents/)
for every field.

### Web fetch

`WebFetch` fetches pages directly by default. To use [DeepSeek Fetch](https://api-docs.deepseek.com/zh-cn/api/fetch/)
for Markdown extraction, set `tools.web_fetch.engine` to `deepseek` in the
system config or either global file. Setting environment variables alone does not
turn it on. No search is needed first. `Fetch` still requests text, HTML,
Markdown or raw API responses directly.

```json
{
  "tools": {
    "web_fetch": {
      "engine": "deepseek",
      "base_url": "$DEEPSEEK_FETCH_BASE_URL",
      "api_key": "$DEEPSEEK_FETCH_API_KEY"
    }
  }
}
```

- **Official service:** omit `base_url` to use `https://api.deepseek.com`.
  For a proxy, supply a trusted HTTP or HTTPS base URL with an optional path
  prefix. Prefer HTTPS. Angela appends `/v1/tools/fetch`. Credentials, query
  strings and fragments are not allowed in the base URL. An empty, invalid
  or unresolved address fails configuration loading.
- **Key:** omit `api_key` to use `DEEPSEEK_FETCH_API_KEY`. An explicit key
  wins even if it expands to an empty string. Missing keys fail remote calls
  without contacting either host. Angela never takes a key or base URL from
  the search engine or chat provider.
- **Trust:** global settings override system settings field by field. Angela
  ignores project and workspace overrides with a warning. Use `$VAR` or
  `${VAR}` for the key or the entire base URL. Angela reads the startup
  environment, not config `env`, even on reload. Restart after changing
  those variables. Set `engine` to `direct` to disable remote fetching.

> [!WARNING]
> The service receives the full target URL including the query, which may
> contain tokens or signatures. Angela strips the fragment. Successful
> fetches with content can [incur charges](https://api-docs.deepseek.com/zh-cn/guides/search/).
> A direct fallback exposes your network address to the target site.

With `deepseek` enabled, targets must be HTTP(S) URLs with a host and at most
8,192 characters after removing the fragment. Angela fetches URLs with user
information, non-public IP literals, `localhost`, single-label hosts and
local-looking names such as `printer.local` directly. It does not resolve
DNS to choose the route, so a public-looking name for a private host can
still be sent to the service.

A single prompt covers the target and the service. A deny rule on either
blocks the request. An ask rule on either takes precedence over allow rules.
Rule-based approval requires both. A session grant pairs the target host
with the exact service endpoint, including its path. It does not grant
standalone direct requests.

| Service result | What Angela does |
| --- | --- |
| HTTP 200 with nonblank `content` in valid UTF-8 JSON up to 5 MiB | Uses the Markdown as returned. Pages over 50,000 bytes go to a per-session file containing only the body. |
| Request timeout, HTTP 408, 429 or 5xx while the call is still active | Tries the target directly once without the service key and reports the fallback. |
| Anything else, including cancellation, redirects, HTTP 401–404, other network errors or invalid responses | No fallback. |

Angela never retries the service or follows redirects on the service request
or the fallback. The response size cap is Angela's own limit.

### Web search

`tools.web_search` configures the engines behind the `WebSearch` and
`MultiSearch` tools. Every key is optional; with no config at all, searching
works without any API key.

```jsonc
{
  "tools": {
    "web_search": {
      "engine": "bing",                 // engine WebSearch tries first
      "timeout": 30000000000,           // fallback chain budget, in nanoseconds
      "api_keys": {
        "tavily": "$TAVILY_API_KEY",    // only $VAR and ${VAR} are expanded
        "exa": "$EXA_API_KEY"
      },
      "bing_market": "en-US",           // locale for Bing results
      "searxng_instances": ["https://searx.example.org"]
    }
  }
}
```

The built-in engines, in the fixed order Angela registers them:

| Engine      | Notes                                                        |
| ----------- | ------------------------------------------------------------ |
| `bing`      | No key needed. Honors `bing_market`.                         |
| `ddg`       | DuckDuckGo HTML endpoint. No key needed. SafeSearch is off.  |
| `exa`       | Keyless through Exa's MCP endpoint. A key adds date filters. |
| `ddg-lite`  | DuckDuckGo Lite endpoint. No key needed.                     |
| `anysearch` | Anonymous tier without a key.                                |
| `tavily`    | Sends a keyless access header when no key is set.            |
| `firecrawl` | Tried without a key first. Skipped if Firecrawl rejects it.  |
| `searxng`   | Public instances, or the ones in `searxng_instances`.        |
| `deepseek`  | Skipped without a search key. No anonymous requests.         |

**`WebSearch`** tries `engine` first, then the rest in the order above, and
returns the first engine that produces results. With `time_range`, engines
that support filtering come first. DeepSeek appends `after:YYYY-MM-DD` to its
own query, using the UTC date for relative ranges. When the fallback engine was
not the preferred one, or ignored a `time_range`, the result carries a note
saying so. `timeout` caps the whole chain; a single engine attempt is capped
at 15 seconds within it.

> [!WARNING]
> `engine` only chooses which engine goes first. If it returns nothing,
> `WebSearch` sends the same query to the next engines in the list, which
> are third-party services. Fallback searches can incur charges, including
> DeepSeek searches whenever a search key is available. There is no setting
> to restrict the fallback list. Avoid searching for proprietary
> identifiers if that matters to you. The `ddg` engine also turns DuckDuckGo
> SafeSearch off, and there is no setting to change that.

**`MultiSearch`** queries several engines at once and merges the results by
URL, ranking sources that more engines returned above the rest. Without an
`engines` argument it queries the first three engines in the order above:
`bing`, `ddg` and `exa`. This default ignores `engine`, so changing the
preferred engine only affects `WebSearch`. The model can pass an explicit
`engines` list to choose others; unknown ids are dropped and repeated ids
are queried once. Each queried engine receives the query at the same time.

**API keys.** A key in `api_keys` wins. Only plain `$VAR` and `${VAR}` are
expanded, in the global and project configs alike. `$(cmd)` and
`${VAR:-default}` are not supported: `$(cmd)` is left as literal text, which
Angela warns about in its log, and `${VAR:-default}` expands to an empty
string. Without a key in `api_keys`, these environment variables are read for
the engines that use one:

| Engine      | Environment variable |
| ----------- | -------------------- |
| `exa`       | `EXA_API_KEY`        |
| `tavily`    | `TAVILY_API_KEY`     |
| `firecrawl` | `FIRECRAWL_API_KEY`  |
| `anysearch` | `ANYSEARCH_API_KEY`  |
| `deepseek`  | `DEEPSEEK_SEARCH_API_KEY` |

**DeepSeek Search** is independent of the chat provider. Angela never falls
back to `DEEPSEEK_API_KEY` or `providers.deepseek` for search. To prefer DeepSeek,
set `DEEPSEEK_SEARCH_API_KEY` and use the following global `angela.json`.
Omit `base_urls` for the official service. To select DeepSeek in `MultiSearch`,
pass `"engines": ["deepseek"]` to the tool.

```json
{
  "tools": {
    "web_search": {
      "engine": "deepseek",
      "base_urls": { "deepseek": "$DEEPSEEK_SEARCH_BASE_URL" },
      "api_keys": { "deepseek": "$DEEPSEEK_SEARCH_API_KEY" }
    }
  }
}
```

**Custom search endpoints.** Set `base_urls` only in the system or global
config. The global entry wins per engine. Angela ignores project and workspace
entries with a warning so a repository cannot redirect a search key. Use a
trusted HTTPS proxy that accepts the engine's authentication and response
format. Angela does not follow redirects from custom endpoints.

Supply only the base URL and optional path prefix. Angela appends these paths:

| Engine | Path |
| ------ | ---- |
| `deepseek` | `/v1/tools/search` |
| `exa` | `/search` with a key. Keyless MCP requests keep their original endpoint. |
| `tavily` | `/search` |
| `anysearch` | `/v1/search` |
| `firecrawl` | `/v2/search` |

For example, `https://proxy.example/ds/` becomes
`https://proxy.example/ds/v1/tools/search` for DeepSeek. Each value must be an
absolute HTTP or HTTPS URL without user information, query or fragment, or a
whole `$VAR` or `${VAR}` reference to one. Variables must be referenced
explicitly. They come from the process environment before any config `env`
entries apply. Restart Angela to pick up changes to those variables. An empty,
unresolved or invalid base URL fails configuration loading rather than sending
requests to the official endpoint.

> [!NOTE]
> `timeout` is parsed as a plain JSON number of nanoseconds, so a string such
> as `"45s"` is rejected when the config loads. `45000000000` is 45 seconds.

### Translation

`options.translation.enabled` defaults to `false`. Set `communication_language`
to the language you read and write. `working_language` defaults to `English`.
Both take language names as free text. `--translate` or `--translate=false`
overrides the config for the TUI or `angela run`. An explicit request to enable
translation without a communication language fails. An incomplete config alone
leaves translation off and issues a warning. ACP never enables translation.

The **Enable Translation** and **Disable Translation** commands apply to all
sessions in this process without writing the config. They switch both sides of
the conversation between the saved texts. Old messages are never translated
retroactively. Changing languages does not replace earlier translations.
Undo and prompt history use what you actually typed.

Session titles follow the same toggle. Angela generates a title from the
working-language prompt and translates the result for display. When you rename
a session in the terminal, Angela keeps what you typed for display and translates
it for the model. A branch receives only the working-language parent title.
If an older title needs translation and that fails, the branch omits the title.

The hidden `translate` agent uses the `chore` slot by default. It rebuilds its
conversation from completed translations in the current session or branch,
including messages inherited at the fork. Each original prompt or reply is
paired with its translation. Pending and failed translations are omitted.

History starts at the session's latest accepted summary. If the translator's
context fills first, it summarizes the oldest completed pairs into a bilingual
glossary in the background. It stops at pending replies and resumes when they
settle. Each translation uses only the most recent complete pairs that fit,
without waiting for the glossary. Background calls count toward session cost.

The glossary and its last covered message are saved together in SQLite for
each session or branch. They never replace messages or the session summary.
Undoing a covered message or accepting a new session summary resets the glossary.
Even with `continuation` enabled, the translator sends its reconstructed history.
On supported providers it uses a separate session cache key. The log entry
`Translation response received` reports input, output, cache read and cache
creation tokens separately from the main model's usage.

Translation adds model calls, latency and potentially cost. The main model
receives the translated prompt. Replies stream in the working language and are
replaced in place by plain-language translations. A follow-up does not wait
for earlier replies to finish translating. On failure Angela warns and keeps
the original text. Reasoning, attachments, summaries and raw tool output are
not translated. Question forms translate in both directions. Todo descriptions
and in-progress text translate for display only. Changing a task's status
reuses its saved translation for the same language pair. Titles, Todos,
questions, `Merge` and `/btw` use the same translation history without adding
turns to it.

For `Merge` approval, the terminal shows the original proposal immediately.
You can answer while it translates. Once the translation appears, press `o`
to switch between versions. VS Code waits for the same translation before
opening the review tab. If translation fails, both views show the original.
Approving sends the original proposal to the parent conversation. If you deny
with a reason, Angela translates it into the working language for the branch.

`angela run` prints translated replies in order, not token by token. `--output`
saves the final reply. With both piped input and a prompt argument, the piped
content is a text attachment. With no argument, stdin is the prompt.

## Environment variables and flags

Some settings can also come from the environment or the command line.

| Variable                              | Effect                                                                   |
| ------------------------------------- | ------------------------------------------------------------------------ |
| `ANGELA_GLOBAL_CONFIG`                | Directory for both global configs and `.oauth.json`                      |
| `XDG_CONFIG_HOME`                     | Base of the default global config directory                              |
| `XDG_DATA_HOME`                       | Base of the global data directory                                        |
| `ANGELA_CACHE_DIR`                    | Directory for the provider catalog cache, instead of the data directory  |
| `ANGELA_SKILLS_DIR`                   | Replaces the default global skills directories                           |
| `ANGELA_AGENTS_DIR`                   | Replaces the default global agent directories                            |
| `ANGELA_DISABLE_PROVIDER_AUTO_UPDATE` | Overrides `options.disable_provider_auto_update` when set                |
| `ANGELA_DISABLE_DEFAULT_PROVIDERS`    | Overrides `options.disable_default_providers` when set                   |
| `ANGELA_DISABLE_METRICS`, `DO_NOT_TRACK` | Turn metrics off when set to a true value                             |
| `ANGELA_DISABLE_ANTHROPIC_CACHE`      | Stops Angela from sending Anthropic cache-control markers                |
| `CATWALK_URL`                         | Provider catalog source used instead of the default Catwalk server       |

| Flag                                  | Effect                                                                   |
| ------------------------------------- | ------------------------------------------------------------------------ |
| `-c, --cwd <dir>`                     | Run as if started in this directory                                      |
| `-D, --data-dir <dir>`                | Overrides `options.data_directory`                                       |
| `-d, --debug`                         | Turns on debug logging                                                   |
| `-y, --yolo[=false]`                  | Overrides `yolo` for this launch. Skips ordinary permission prompts. |
| `--yolo-merge`                        | Lets yolo mode also approve the branch merge tool                        |
| `--auto-accept-edits`                 | Accepts file edits and still asks about everything else                  |
| `--data-masking[=false]`              | Force text masking on or off for all model requests                      |
| `--enable-image-tools[=false]`        | Same as `options.enable_image_tools`                                     |
| `--kitty-placeholders[=false]`        | Same as `options.tui.kitty_placeholders`                                 |
| `--translate[=false]`                 | Override translation for this TUI or `angela run` invocation            |
| `--show-summary[=false]`              | Same as `options.tui.show_summary`                                       |
| `--sandbox[=false]`                   | Override the startup sandbox setting, not the approval mode              |
| `--sandbox-rw`, `--sandbox-ro`        | Add read-write or read-only directories (repeatable)                     |
| `--sandbox-deny <path>`               | Exclude one existing literal file or directory tree (repeatable)         |
| `--sandbox-no-network`                | Block network access for sandboxed Linux shell children, not `!`         |
| `--no-docker-sandbox`                 | Skip Docker/OCI detection for in-place Landlock; workers don't need it   |
| `--sandbox-allow-docker-socket`       | Grant detected Docker/Podman Unix sockets; not with exclusions or PSEC   |

Run `angela dirs` to list system, global and project paths in merge order.
`angela config validate` lists the files actually loaded (including workspace
config), reports `warning:` lines on stderr and fails on errors. To refresh
the provider catalog, run `angela update-providers`. See the
[README](../../README.md) for the details.

## Composing configs

A shared base config is just another layer: put the team's settings in the
global config and let each project's `angela.json` override what it needs.
See [Where config lives](#where-config-lives) for the merge rules.

```json
{
  "$schema": "https://raw.githubusercontent.com/NaturalSelect/angela/main/schema.json",
  "providers": {
    "anthropic": { "api_key": "$ANTHROPIC_API_KEY" }
  },
  "slots": {
    "main": { "provider": "anthropic", "model": "claude-sonnet-4-20250514" }
  },
  "permissions": { "allowed_tools": ["Read", "LS", "Grep"] }
}
```

Save this as `~/.config/angela/angela.json` on Unix-like systems or
`%USERPROFILE%\.config\angela\angela.json` on Windows.

For a full reference, see the [JSON schema](../../schema.json).

Only selected string fields (API keys, URLs, MCP/LSP commands and args,
headers) are shell-expanded at load time, and how much power that expansion
has depends on which layer set the field — see [Security](#security).

Config is still not something to load blindly: MCP/LSP `command`, `args`, and
`env` always run with full shell privileges regardless of which layer sets
them, and the global/system layers get full `$(cmd)` expansion everywhere.
Don't launch Angela in a directory whose config you haven't read.

---

## Whatcha think?

We'd love to hear your thoughts on this project. Need help? We gotchu. You can
find us on:

- [Twitter](https://twitter.com/charmcli)
- [Slack](https://charm.land/slack)
- [Discord](https://charm.land/discord)
- [The Fediverse](https://mastodon.social/@charmcli)
- [Bluesky](https://bsky.app/profile/charm.land)
