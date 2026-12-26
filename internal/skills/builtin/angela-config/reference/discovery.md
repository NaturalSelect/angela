Field reference. The procedure lives in `angela://skills/angela-config/SKILL.md`.

# Config file, discovery, and shell expansion

Angela is configured with **`angela.json`** — a single JSON format, used at
every layer. Several files are discovered and deep-merged into one effective
config at startup.

Add `$schema` for IDE autocomplete (optional):

```json
{
  "$schema": "https://raw.githubusercontent.com/NaturalSelect/angela/main/schema.json"
}
```

## Config discovery and precedence

Files are loaded in this order and merged, with **later files winning** on
conflict. Missing or empty files are skipped; a file with invalid JSON is a
hard error.

1. `/etc/angela/angela.json` — system-wide (Unix only; not read on Windows).
2. **Shared global config** — `angela.json` in `$ANGELA_GLOBAL_CONFIG` if
   set, otherwise `$XDG_CONFIG_HOME/angela` (default `~/.config/angela` or
   `%USERPROFILE%\.config\angela` on Windows).
3. **Private global config** — `.angela.json` in that same directory. Both
   global files are trusted; a project `.angela.json` is not a global file.
4. **Project configs** — Angela walks up from the working directory looking
   for `.angela.json` and `angela.json` in each directory.
5. **Workspace config** — `<data_directory>/angela.json` (default
   `.angela/angela.json`; see `options.data_directory`). Loaded last, so it
   outranks every layer above, including the closest project config.

If a setting seems to override your project config for no visible reason,
check `.angela/angela.json` first.

The upward walk in step 4 stops at the **git working tree root** when one can be
detected, otherwise at the working directory itself. An unrelated
`angela.json` sitting above the project is therefore never picked up.

Within the project layer:

- A directory **closer to the working directory wins** over one further up.
- In the same directory, **`.angela.json` wins over `angela.json`**.
- A file reached by two paths (a project `angela.json` symlinked to the
  global config, or a working directory inside the global config directory)
  is loaded once, at its highest-priority position, so its arrays aren't
  doubled.

By default, objects merge key by key, scalars are replaced by the
higher-priority layer, and **arrays are concatenated**. For agents:

- `allowed_tools`, `allowed_mcp`, `disabled_tools` and `allowed_agents` each
  come whole from the highest-priority layer that mentions them.
- Setting `slot` or `inherited: true` in `agents.<id>.model` replaces the
  entire earlier selection, even if the source is the same. This drops
  any earlier agent `variant` override. Inline model IDs fail validation
  even if a higher-priority layer would replace them. A
  `model` containing only `variant` keeps the source and replaces the presets
  instead of appending; `""` and `[]` clear them. The same rule applies from
  config to tree-wide agent choice to session choice. See `reference/agents.md`.

`angela dirs` lists candidate paths through the project layer. Run
`angela config validate` for the files actually loaded (including workspace),
errors and `warning:` lines on stderr. It checks `.gitignore` without editing it.

### Writes and credentials

A write looks only in the requested scope, global or workspace. Angela updates
its highest-priority definition of the full key and removes all definitions
in that scope on deletion. New global keys go to shared `angela.json`. Define
`providers.<id>.api_key` in private `.angela.json` **before** saving a private
static key through Angela. A private `base_url` alone won't redirect the key.
Use `$VAR` references, not literal secrets.

OAuth tokens are stored only in `.oauth.json` beside the global files. Never
inspect it for troubleshooting. Inline `providers.<id>.oauth`, an `api_key`
matching its access token and `mcp.<name>.oauth_token` are ignored, not migrated.
Have the user remove those entries manually, rotate exposed secrets and sign
in again. Keep distinct static keys and the MCP `oauth` boolean.

Normal startup maintains the global directory's `.gitignore` for private config,
credentials, state, locks and temporary files. It respects negations (`!`).
If OAuth files or their temporary files aren't protected, new authorization
and refresh are blocked, not valid tokens or logout. Check for conflicting
rules or filesystem permissions. Git already tracking a file? The user must
untrack it separately; ignores cannot remove it from Git.

## Shell expansion

Selected string fields run through Angela's embedded shell at load time, so
secrets never have to be written into the file. How much of that expansion a
field gets can depend on which layer set it — system/global config is always
user- or admin-authored, while a project-level `angela.json` loads
automatically just by being there, even in a repository you haven't read yet.

| Surface                                                        | Expanded                                                          |
| ---------------------------------------------------------------- | -------------------------------------------------------------------- |
| Provider `api_key`, `base_url`, `extra_headers`                   | full in system/global; `$VAR`/`${VAR}` only from a project layer   |
| Provider `extra_body`                                             | **no** (JSON passthrough)                                          |
| MCP `command`, `args`, `env`                                      | full, every layer                                                   |
| MCP `url`, `headers`, `oauth_client_id`, `oauth_client_secret`    | full in system/global; `$VAR`/`${VAR}` only from a project layer   |
| MCP container `image`, `compose`, `service`, `volumes`, `network`, `workdir` | `$VAR`/`${VAR}` only, every layer (`args` and `env` stay full) |
| LSP `command`, `args`, `env`                                      | full, every layer                                                   |
| Permission rule `pattern`                                         | `$VAR`/`${VAR}` and a leading `~`, every layer; `$(cmd)` only from system/global |
| Top-level `env` values                                             | full, every layer; a project layer cannot set `DOCKER_HOST`, `CONTAINER_HOST`, `XDG_RUNTIME_DIR`, `HOME`, `USERPROFILE`, `ANGELA_GLOBAL_CONFIG` or `XDG_CONFIG_HOME` |
| `options.remote.tailscale_auth_key`                               | `$VAR`/`${VAR}` from the startup environment only; only system/global config may set this field |
| Hook `command`                                                     | full, runs via the shell at fire time                               |

Supported constructs where a field gets full expansion: `$VAR`, `${VAR}`,
`${VAR:-default}`, `${VAR:+alt}`, `${VAR:?message}`, `$(command)`. An unset
variable expands to empty; a failing `$(command)` is an error. A **header
that resolves to empty is dropped** from the request rather than sent as
`Header:`. A literal `$` in a URL (e.g. OData `$filter`) must be escaped as
`\$`.

An `ANGELA_`-prefixed variable shadows its bare name in every expansion here,
restricted or not — set `ANGELA_OPENAI_API_KEY` to override `$OPENAI_API_KEY`
for Angela alone, leaving the plain variable untouched for your shell and
other programs. A `$(command)` has a 5-minute timeout; a slower command
fails config loading instead of hanging.

### Project config gets less than system/global

For the fields marked "only from a project layer" above, a project-level
`angela.json` can read an existing environment variable but can't run a
command: `$(cmd)` is left as a literal, unexecuted string rather than being
run or erroring. The bash-only defaulting forms `${VAR:-default}`,
`${VAR:+alt}`, `${VAR:?message}` aren't special-cased either in this
restricted mode — the expander looks up a variable literally named e.g.
`VAR:?message`, finds nothing, and silently substitutes empty. A "required"
check written with `:?` in a project config therefore won't fail loudly, it
just goes blank. Use the global config for anything that needs `$(command)`
or those bash defaulting forms.

Trust is decided per field, after all layers merge: whichever layer supplies
a field's final value determines that field's expansion power, even if a
lower-priority layer also set it. `<data_directory>/angela.json` (the
workspace layer Angela writes itself, e.g. from a TUI model switch) counts
as trusted too, since that file is Angela's own output, not something a
cloned repository can plant.

MCP/LSP `command`, `args`, and `env` are deliberately excluded from this
split and keep full expansion in every layer, project config included —
those fields already run an arbitrary program, so restricting `$(cmd)`
inside them would add no safety. A project config can still point an MCP or
LSP server's `command` at anything.

> [!WARNING]
> `angela.json` is trusted code: any `$(...)` in the system or global config,
> or in an MCP/LSP `command`, `args`, or `env` from *any* layer, runs at load
> time with your shell privileges, before the UI appears. Don't launch
> Angela in a directory whose config you haven't reviewed.

## Environment variables

These affect Angela itself; they're separate from the `env` config key, which
sets variables for the Angela *process* (see `reference/options.md`).

| Variable                               | Effect                                               |
| --------------------------------------- | ----------------------------------------------------- |
| `ANGELA_GLOBAL_CONFIG`                | Directory for both global configs and `.oauth.json`   |
| `ANGELA_CACHE_DIR`                    | Directory for the provider catalog cache              |
| `ANGELA_SKILLS_DIR`                   | Replace the default global skills directories         |
| `ANGELA_AGENTS_DIR`                   | Replace the default global agent-markdown directory   |
| `ANGELA_DISABLE_METRICS`              | Same as `options.disable_metrics`                      |
| `ANGELA_DISABLE_PROVIDER_AUTO_UPDATE` | Same as `options.disable_provider_auto_update`         |
| `ANGELA_DISABLE_DEFAULT_PROVIDERS`    | Same as `options.disable_default_providers`            |
