Field reference. The procedure lives in `angela://skills/angela-config/SKILL.md`.

# options

| Field                          | Type   | Default            | Notes                                                          |
| ------------------------------ | ------ | ------------------ | ---------------------------------------------------------------- |
| `context_paths`                | array  | —                  | Extra project context files                                     |
| `reminders`                    | array  | —                  | Short notices re-injected as a system reminder at the end of every turn, unlike context files which are sent once and fade as the conversation grows |
| `global_context_paths`         | array  | `~/.config/angela/ANGELA.md`, `~/.config/AGENTS.md` | Global context files, loaded into every project's prompt already — set this only to use a different location, not to turn the feature on |
| `skills_paths`                 | array  | —                  | Extra Agent Skills directories                                  |
| `agent_paths`                  | array  | —                  | Directories holding agent markdown files                        |
| `disabled_skills`              | array  | —                  | Skill names to hide from the agent                              |
| `disabled_tools`               | array  | —                  | Built-in tools to disable and hide from the agent               |
| `max_recording_bytes`          | int    | `12582912`         | Positive raw audio and video byte limit, combined per new prompt and applied separately to each Read tool call. Defaults to 12 MiB. Does not limit replay or change the 5 MiB image limit. |
| `max_parallel_tool_calls`      | int    | `0`                | Maximum tool calls an agent can run at once from one model response. `0` or unset uses the Fantasy default (currently `5`); `1` runs them serially. Negative values are rejected. |
| `data_directory`               | string | `.angela`          | Per-project state, including the workspace config layer (`<data_directory>/angela.json`). Relative paths resolve against the working directory |
| `initialize_as`                | string | `AGENTS.md`        | Context file created/updated by project initialization          |
| `debug`                        | bool   | `false`            | Debug logging, same as `--debug`. Logs the request and response bodies of every model call to `logs/angela.log` (`angela logs`), so the log can hold prompts and file contents. A response body is logged once the response closes. Response headers named like `authorization`, `api-key`, `token` or `secret` are redacted. Other headers, such as `Set-Cookie`, and bodies are not |
| `debug_lsp`                    | bool   | `false`            | Debug logging for LSP servers                                   |
| `auto_lsp`                     | bool   | `false`            | Auto-configure LSPs from root markers; off means only servers under `lsp` start |
| `progress`                     | bool   | `true`             | Indeterminate progress updates during long operations           |
| `notifications`                | string | `auto`             | `auto` (native locally, an OSC escape sequence over SSH), `native`, `osc`, `bell`, `disabled` |
| `subagent_depth`               | int    | `2`                | Levels of subagent nesting via the Agent tool, counting a branch hop the same as a subagent hop. `0` disables delegation; must be non-negative. Raising it multiplies token and time cost per dispatch chain |
| `commit_diff_runes`            | int    | `48000`            | Characters (runes) of the staged diff sent to the model when generating a commit message, or of the commit list, diffstat and diff when `angela describe` describes a branch; longer input is cut and marked truncated. Must be positive. The `--max-diff-runes` flag of `angela commit` and `angela describe` overrides it for one run |
| `describe_language`            | string | unset              | Language for branch descriptions and section headings from `angela describe` and `/describe`, e.g. `Simplified Chinese`. Blank keeps the prompt's default. Independent of `options.translation` and commit messages. |
| `disable_metrics`              | bool   | `false`            | Stop sending metrics                                            |
| `disable_provider_auto_update` | bool   | `false`            | Stop auto-updating the provider catalog                         |
| `disable_default_providers`    | bool   | `false`            | Ignore all embedded providers. Every provider must then be fully specified with `base_url`, `models`, and `api_key` — no merging with defaults |
| `data_masking`                 | bool   | `false`            | Mask recognized sensitive text before model calls. Model overrides provider, then global. `--data-masking[=false]` overrides all file settings. The Data Masking command lets you select Inherit, Force on or Force off for future turns and tasks in this workspace. Forced modes override the flag until you select Inherit or exit. Local SQLite mappings contain plaintext until session deletion. Disabling can send original history. |
| `enable_image_tools`           | bool   | auto               | Built-in `ImageGenerate`/`ImageEdit` tools. Unset: offered only when the terminal supports Kitty graphics Unicode placeholders (auto-detected for kitty, Ghostty, Rio; not VS Code's terminal or WezTerm) — see `tui.kitty_placeholders`. `true`: offered in any terminal; where inline previews are unsupported no image is drawn and the original can be saved with the "Export Image" command. `false`: disabled. The `--enable-image-tools[=false]` flag does the same for one launch |
| `vscode_context`               | bool   | `true`             | In VS Code's integrated terminal with the Copilot Chat extension active, send the active file, the selected lines and up to five recently active files with your messages. A selection is cut to 50 lines or 2000 characters and may come from outside the project. `false` turns it off, as does `--no-vscode-context` for one launch |
| `image_tool_context`           | bool   | `false`            | Whether the preview image that `ImageGenerate`/`ImageEdit` return is sent to the model. Off by default: the model gets only the text caption (image id, size, model) and can still pass the id to `ImageEdit`. `true` sends the image too, which costs tokens on every later request. The terminal preview and "Export Image" work either way |
| `attribution`                  | object | —                  | See below                                                       |
| `compaction`                   | object | —                  | See below                                                       |
| `remote`                       | object | —                  | Tailscale Funnel authentication, system or global config only    |
| `tui`                          | object | —                  | See below                                                       |

Note the negative phrasing: `disable_metrics: true` turns metrics **off**.

## `options.attribution`

| Field            | Type   | Default        | Notes                                                |
| ---------------- | ------ | -------------- | ---------------------------------------------------- |
| `trailer_style`  | string | `assisted-by`  | `none`, `co-authored-by`, `assisted-by`               |
| `generated_with` | bool   | `true`         | Add a "Generated with Angela" line to commits, issues, and PRs |
| `co_authored_by` | bool   | —              | **Deprecated**; use `trailer_style`                   |

## `options.compaction`

| Field                     | Type   | Default   | Notes                                                        |
| ------------------------- | ------ | --------- | -------------------------------------------------------------- |
| `auto`                    | bool   | `true`    | Summarize automatically when the context fills up             |
| `large_context_threshold` | int    | `200000`  | Above this window size, `reserved` is used                    |
| `reserved`                | int    | `20000`   | Tokens kept free for the next turn on a large window          |
| `small_context_ratio`     | number | `0.2`     | Proportion of a small window kept free — a fixed 20k reserve would swallow most of a 32k window |

## `options.translation`

| Field | Type | Default | Notes |
| --- | --- | --- | --- |
| `enabled` | bool | `false` | Translate user prompts and model replies through the hidden `translate` agent (`chore` slot by default). Extra calls add latency and may incur charges. |
| `working_language` | string | `English` | Language used by the main model. |
| `communication_language` | string | unset | Required to enable translation. Use a language name such as `Simplified Chinese`. |

`Merge` approvals also translate the proposal for review and any denial
reason for the branch. Press `o` to switch between versions in the terminal.
The parent conversation always receives the original proposal on approval.

`--translate[=false]` overrides the config for the TUI and `angela run`.
Enable Translation and Disable Translation switch the entire TUI process
without writing to disk. Existing messages never get retranslated. ACP ignores this setting.

## `options.remote`

Set `tailscale_auth_key` in system config or either global file. Angela ignores
project and workspace values with a warning. Prefer a startup environment
reference to a literal key:

```json
{ "options": { "remote": { "tailscale_auth_key": "$FUNNEL_KEY" } } }
```

Only `$VAR` and `${VAR}` expand, not `$(cmd)` or config `env` values. Restart
Angela after changing the environment. For file changes use **Reload Config &
Skills** before starting `/remote` again. An empty or missing key leaves tsnet
to check `TS_AUTHKEY`, then `TS_AUTH_KEY`, then offer interactive login. A
rejected key fails registration.

Use a Tailscale auth key, not an OAuth client secret. The key registers new
Funnel nodes only. It cannot switch an existing node's account or replace
Angela's pairing links. Keep auth keys, sign-in URLs, pairing links and QR
codes private. A pairing link grants control of the running Angela instance.

### Troubleshoot `/remote` by startup stage

Angela runs its own Tailscale node via `tsnet`. Check that node in the right
**tailnet**, not the host's Tailscale client. **Connected** in Machines does
not mean the local node is ready or that Funnel is enabled. Use the last
message before a timeout. Startup has a three-minute budget. `Esc` cancels.

1. **`NeedsLogin` or `Connecting to Tailscale`** can be transient even with
   an auth key. When a sign-in URL appears, press `Enter` to open it or `c`
   to copy it. For **Waiting for Tailscale device approval**, have a tailnet
   admin approve that device in Machines. Don't rotate a working key.
2. **Connected but stuck joining the network.** If diagnostics show
   `PollNetMap` with ``SessionDuration has unsupported `format` tag option``,
   an older embedded client cannot decode the network map's SSH policy.
   Update or rebuild **Angela** with a compatible `tailscale.com` dependency
   (v1.106.8 fixes this with Go 1.27), then restart. Updating the host client
   or disabling the SSH policy is not the fix.
3. **`missing Tailscale Funnel hostname`** means Tailscale returned no usable
   certificate domain. Ask the admin to enable **MagicDNS** and **HTTPS
   Certificates** on the tailnet's **DNS** page. See https://tailscale.com/s/https.
   Don't enter a custom hostname or change the auth key.
4. **`prewarm Tailscale certificate`** means a domain was found but certificate
   retrieval failed. Check the underlying error for DNS, proxy or issuance
   limits. This step has a one-minute timeout. Respect any retry time instead
   of repeatedly registering fresh nodes.
5. **`"funnel" node attribute not set`** means the certificate step succeeded
   but the node lacks permission to publish a service to the internet. See
   the policy example below.

After the admin saves DNS or policy changes, retry **Tailscale Funnel** in
`/remote`. Success shows Angela's pairing links and QR code.

### Grant Funnel access only to the intended nodes

In **Access controls**, have the tailnet admin add a matching entry to the
`nodeAttrs` array, creating it if absent. Preserve existing rules. For
example, use this entry only if `tag:angela` is defined and assigned to the
Angela nodes:

```json
{ "target": ["tag:angela"], "attr": ["funnel"] }
```

For untagged devices, target the intended owner or group. `autogroup:member`
covers all member-owned devices, not tagged devices. Don't suggest that broad
grant by default. Both ephemeral and persistent nodes need permission.
See https://tailscale.com/s/no-funnel.

### Concurrent instances and ephemeral nodes

Each concurrent Funnel instance locks a separate `funnel/node-N` directory
under Angela's global data directory. Stopping sharing releases the lock but
keeps credentials for reuse. Don't delete node state to fix DNS or policy.

- **Reusable** controls how many registrations a key can authorize. A one-off
  key can't register a second node. Use a reusable key for unattended parallel
  registrations, or sign in to each new node separately.
- **Ephemeral** controls node lifetime. Tailscale can remove an offline
  ephemeral node even though its local directory remains. A later start may
  need fresh registration. Prefer persistent nodes for repeated local use
  and ephemeral nodes for disposable environments. Changing the key doesn't
  convert an existing node.

### Outbound proxies

**Custom WSS proxy** is a separate inbound reverse-proxy mode, not a proxy
setting for Funnel. Check `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` and their
lowercase forms in Angela's environment without printing credentials. Control
requests, certificate requests and DERP relay connections can use a proxy.
For DERP, check that the HTTPS proxy allows `CONNECT`; a failed proxy dial
doesn't automatically fall back to direct. `ALL_PROXY` can affect some TCP
connections via SOCKS5, but UDP hole punching doesn't use these proxies.
If direct access is allowed, compare with a fresh Angela process without
those proxy variables. Don't change system-wide settings.

## `options.tui`

| Field                    | Type   | Default   | Notes                            |
| ------------------------ | ------ | --------- | --------------------------------- |
| `compact_mode`           | bool   | `false`   |                                  |
| `diff_mode`              | string | —         | `unified` or `split`             |
| `transparent`            | bool   | `false`   | Transparent background (switched on automatically in Apple Terminal when unset) |
| `scrollbar`              | string | `default` | `default` (auto-hide), `always`, `never` |
| `kitty_placeholders`     | bool   | auto      | Force Kitty graphics Unicode placeholder support on (`true`) or off (`false`); unset auto-detects. Gates inline image previews and, unless `enable_image_tools` is `true`, the `ImageGenerate`/`ImageEdit` tools. The `--kitty-placeholders[=false]` CLI flag overrides it for one launch — handy when you use several terminals |
| `show_summary`           | bool   | `false`   | Show conversation summaries expanded in the chat. By default a summary, and the automatic "The previous session was interrupted…" prompt that resumes the turn after it, are each folded to one line (click or press space to expand). The `--show-summary[=false]` CLI flag overrides it for one launch, and the "Toggle Summary Display" command switches it and saves the choice |
| `completions.max_depth`  | int    | `0`       | Depth limit for completions      |
| `completions.max_items`  | int    | `1000`    | Item limit for completions       |

```json
{
  "options": {
    "progress": false,
    "skills_paths": ["./skills"],
    "disabled_skills": ["angela-config"],
    "disabled_tools": ["Sourcegraph"],
    "subagent_depth": 2,
    "attribution": { "trailer_style": "assisted-by", "generated_with": true },
    "tui": { "compact_mode": true, "diff_mode": "unified" }
  }
}
```

> [!IMPORTANT]
> These project skill directories are scanned by default and do **not** need
> `skills_paths`: `.agents/skills`, `.angela/skills`, `.claude/skills`,
> `.cursor/skills` — both in the working directory and at the git repository
> root.

## env

`env` sets environment variables for the Angela process at startup. Values are
shell-expanded, and keys are applied in sorted order, so a later key may refer
to an earlier one. A value that fails to resolve is skipped with a warning
rather than aborting the load.

```json
{
  "env": {
    "AWS_PROFILE": "work",
    "HTTPS_PROXY": "$CORP_PROXY"
  }
}
```

## tools

`tools` tunes individual built-in tools.

| Field           | Type | Default | Notes                                    |
| --------------- | ---- | ------- | ------------------------------------------ |
| `ls.max_depth`  | int  | `0`     | Directory-walk depth for the `ls` tool    |
| `ls.max_items`  | int  | `1000`  | Entry cap for the `ls` tool               |
| `grep.timeout`  | int  | 5s      | Timeout for a `grep` tool call            |
| `glob.timeout`  | int  | 30s     | Timeout for a `glob` tool call            |
| `read.max_image_size` | int | `204800` | Largest image file in bytes the `read` tool returns (200KB) |
| `image.timeout` | int  | 10m     | Timeout for an `ImageGenerate`/`ImageEdit` call |
| `web_fetch.engine` | string | `direct` | `direct` or `deepseek` for `WebFetch` only. All `web_fetch` fields are system or global only |
| `web_fetch.base_url` | string | `https://api.deepseek.com` | Trusted HTTP(S) base URL with optional path prefix, or a whole `$VAR`/`${VAR}` reference. Angela appends `/v1/tools/fetch` |
| `web_fetch.api_key` | string | `DEEPSEEK_FETCH_API_KEY` | An explicit key wins even when empty. Never inferred from search or chat |
| `web_search.engine` | string | `bing` | Preferred `WebSearch` engine. Fallback order: `bing`, `ddg`, `exa`, `ddg-lite`, `anysearch`, `tavily`, `firecrawl`, `searxng`, `deepseek`. Time filters prioritize engines that support them. Unknown ids fall back to `bing`. `MultiSearch` uses the first three unless given explicit `engines` |
| `web_search.timeout` | int | 30s | Total time budget for the whole fallback chain |
| `web_search.api_keys` | object | — | Map of engine id to API key; `$VAR`/`${VAR}` expand but `$(cmd)` does not. Unset keys fall back to `EXA_API_KEY`, `TAVILY_API_KEY`, `FIRECRAWL_API_KEY`, `ANYSEARCH_API_KEY`, `DEEPSEEK_SEARCH_API_KEY` |
| `web_search.base_urls` | object | official endpoints | System or global only. Map an engine id to an HTTP(S) base URL with optional path prefix, or a whole `$VAR`/`${VAR}` reference. Project and workspace overrides are ignored |
| `web_search.bing_market` | string | `en-US` | Market/locale for Bing results |
| `web_search.searxng_instances` | array | built-in public list | SearXNG instance URLs tried in order |

**DeepSeek Fetch** is opt-in and can incur charges. Set this in the global
`angela.json` only when the user wants to forward URLs. Omit `base_url` for
the official service and `api_key` to use the default key variable.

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

Project and workspace settings are ignored. Both variables come from the
startup environment, not config `env`. Restart to change them. No command
substitution. Prefer HTTPS. An invalid or empty base URL fails loading, as
do credentials, queries and fragments in the base URL. A missing key fails
remote requests without trying the site directly.

`WebFetch` sends the full public-looking URL including query tokens, but not
the fragment. A prompt covers the target host and service together. Rules
must allow both for automatic policy approval. Local-looking names, non-public
IP literals and URLs with user information stay direct. This check does not
resolve DNS. Only a timeout or HTTP 408, 429 or 5xx can trigger one direct
fallback while the call is active. This exposes the local network address to
the site. Neither request follows redirects. `Fetch` always stays direct.

**DeepSeek Search** requires a search key, independent of `DEEPSEEK_API_KEY` and the
chat provider. Without one Angela skips the engine. With a key even fallback
queries can reach the service and incur charges. `MultiSearch` can select it
with `"engines": ["deepseek"]`.

For a proxy, prefer trusted HTTPS and set only the prefix in `base_urls`.
Omit the entry for the official service. No user information, query, fragment
or `$(cmd)` is allowed. URL variables must be referenced explicitly and come
from the environment before config `env` is applied, including on reload.
Restart to change that environment. Missing variables and invalid URLs fail
configuration loading. Custom endpoints do not follow redirects.

| Engine | Appended path |
| ------ | ------------- |
| `deepseek` | `/v1/tools/search` |
| `exa` | `/search` with a key only. Keyless MCP is unchanged |
| `tavily` | `/search` |
| `anysearch` | `/v1/search` |
| `firecrawl` | `/v2/search` |

The four timeouts are Go durations serialized as **integer nanoseconds** in
JSON: `10000000000` is 10 seconds. `read.max_image_size` is a plain byte count:
`1048576` is 1MB. It only raises Angela's own cap; the model provider can still
reject an image it considers too large.

Outside a git repository, unset `ls.max_depth`/`ls.max_items` (and the TUI's
completion limits) default to `2`/`100` instead of unlimited, to avoid an
unbounded walk of a non-project directory.

```json
{
  "tools": {
    "ls": { "max_depth": 10, "max_items": 500 },
    "grep": { "timeout": 10000000000 },
    "read": { "max_image_size": 1048576 },
    "image": { "timeout": 900000000000 },
    "web_search": {
      "engine": "deepseek",
      "api_keys": { "deepseek": "$DEEPSEEK_SEARCH_API_KEY" },
      "base_urls": { "deepseek": "$DEEPSEEK_SEARCH_BASE_URL" }
    }
  }
}
```

## User-invocable skills

Skills can be invoked as commands. Add `user-invocable: true` to the skill's
YAML frontmatter:

```yaml
---
name: my-skill
description: A skill that can be invoked as a command.
user-invocable: true
---
```

- Global skills appear as `user:skill-name`; project skills as
  `project:skill-name`; builtin skills (like this one) as `system:skill-name`.
- Add `disable-model-invocation: true` to keep a skill user-only — hidden from
  the model's available-skills list, but still manually invocable.
