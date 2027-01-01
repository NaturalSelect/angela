---
name: angela-mcp
description: Use when the user wants to add, configure, troubleshoot, or remove an MCP (Model Context Protocol) server — connecting via stdio, SSE, or HTTP; enabling OAuth; filtering which tools a server exposes; controlling per-agent MCP access; or understanding how MCP tool names, shell expansion, Docker MCP, or channels work.
---

# Angela MCP

Angela connects to MCP servers at startup and exposes their tools to agents.
Servers are declared under the `"mcp"` key in `angela.json`. For config
edits, follow the `angela-config` skill procedure: read the file, make the
minimal edit, run `angela config validate`, report whether a restart is needed.

## Config Structure

```json
{
  "mcp": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer $GH_PAT" }
    },
    "filesystem": {
      "type": "stdio",
      "command": "node",
      "args": ["/path/to/mcp-server.js"],
      "timeout": 30
    }
  }
}
```

## Server Config Fields

| Field | Type | Notes |
|---|---|---|
| `type` | string | **Required**: `stdio`, `sse`, `http`, or `container`. The JSON schema lists `stdio` as the default, but the runtime applies none: an entry without `type` fails to start with `unsupported mcp type`, so always set it. |
| `command` | string | stdio only. Shell-expanded including `$(cmd)`. |
| `args` | array | stdio: arguments of `command`. container: arguments for the image. Shell-expanded including `$(cmd)`. |
| `env` | object | stdio and container. Shell-expanded including `$(cmd)`. A container never inherits the host environment. |
| `url` | string | http/sse only. Shell-expanded; `$(cmd)` only from system/global config. |
| `image` | string | container only. Set this or `compose`. Expands `$VAR` only. |
| `compose` | string | container only. Path of a compose file, relative to the project directory. Needs `service`. |
| `service` | string | container only. The compose service that speaks MCP over stdio. |
| `volumes` | array | container only, with `image`. `source:target[:ro,rw,z,Z]`. A source starting with `/`, `.` or `~` is a host path (a relative one is resolved against the project directory and must exist), anything else a named volume. |
| `network` | string | container only, with `image`. `bridge` (default), `none` or `host`. |
| `workdir` | string | container only, with `image`. Working directory inside the container. |
| `headers` | object | http/sse only. Shell-expanded; empty values are omitted from requests. `$(cmd)` only from system/global config. |
| `timeout` | int | Seconds. Default `10`; when unset, `oauth` servers get `30` (and up to 5 minutes while a user-initiated sign-in is waiting on the browser). |
| `disabled` | bool | Default `false`. Disables without removing the entry. |
| `enabled_tools` | array | Allow-list of tool names from this server, as the server names them (no `MCP_<server>_` prefix). |
| `disabled_tools` | array | Deny-list of tool names from this server, same naming. Applied after `enabled_tools`, so it wins on a conflict. |
| `oauth` | bool | OAuth 2.1 for `http` and `sse`. Opens a browser and saves the token. The `http` transport omits configured `headers` when OAuth is enabled. |
| `oauth_client_id` | string | Pre-registered client ID (e.g. for GitHub, Slack). Shell-expanded; `$(cmd)` only from system/global config. |
| `oauth_client_secret` | string | Secret paired with `oauth_client_id`. Same expansion rules. |
| `oauth_callback_port` | int | Pin the redirect port when the provider requires an exact-match callback URL. |

> [!NOTE]
> `command`, `args`, and `env` allow full shell expansion (`$(cmd)` included) at
> any config layer — restricting command substitution there would add no safety,
> since those fields already run an arbitrary program. `url`, `headers`, and the
> two `oauth_client_*` fields restrict `$(cmd)` to system/global config layers.
> The other container fields (`image`, `compose`, `service`, `volumes`,
> `network`, `workdir`) expand `$VAR` only, at every
> layer. The engine address of container servers is not a server field: it comes
> from `DOCKER_HOST` or `CONTAINER_HOST` in the environment, which a project
> config cannot set.

## Tool Naming

Every tool exposed by an MCP server is named `MCP_<server>_<tool>`. For
example, a server named `github` with a tool `create_pull_request` is
callable as `MCP_github_create_pull_request`. Use this full name in
permission rules. `enabled_tools`, `disabled_tools`, and `allowed_mcp` take the
bare tool name as the server reports it (`create_pull_request`), not the
prefixed one.

## Per-Agent MCP Access (`allowed_mcp`)

Control which MCP servers (and which of their tools) each agent can access:

| Value | Meaning |
|---|---|
| `"inherited"` | Take the `coder` agent's resolved `allowed_mcp`. Default for custom agents and the built-in `general`; the other built-in agents default to `{}` (no MCP). |
| `"all"` | Grant access to all servers and tools. |
| `{ "github": ["create_issue"] }` | Grant access to specific tools on specific servers. |
| `{ "github": [] }` | Grant access to all tools on `github`. |
| `{}` | Deny all MCP access. |

```json
{
  "agents": {
    "reviewer": {
      "allowed_mcp": { "github": ["create_issue", "list_issues"] }
    }
  }
}
```

`coder` cannot use `allowed_mcp: "inherited"` — it normalizes to `"all"`.

## MCP Resources and Media

When at least one MCP server is configured, agents also get two built-in tools
(not `MCP_`-prefixed): `ListMCPResources` (`mcp_name`) lists a server's resource
URIs, and `ReadMCPResource` (`mcp_name`, `uri`) returns a resource's content as
text. They are governed by `allowed_tools` and `options.disabled_tools`, not
`allowed_mcp`.

When an MCP tool returns an image or other media and the model supports
images, Angela also saves the payload under the data directory in `mcp-media/`
(Angela never deletes them on its own; `angela vacuum` removes the old ones)
and appends "The file is saved at
<path>." to the tool output. A model without image support gets an error
instead.

## Computer Use

Angela does **not** support native computer use: it has no built-in tool for
screenshots, mouse, keyboard, or GUI control. When the user wants this
capability, tell them so and tell them to deploy an MCP server that provides
it on the computer they want to operate, then connect Angela to that server
through the `mcp` config. Use a `stdio` server when it runs on the same
machine as Angela, or an `http`/`sse` server when it runs on a remote machine.
Do not suggest that a built-in tool, flag, or option enables computer use.

Screenshots returned by such a server follow the media handling described
above, and the model must support images to see them.

## Container MCP Servers

`"type": "container"` runs the server in a container that Angela starts through
the Docker or Podman API socket and talks to over stdin and stdout. It needs no
`docker` or `podman` command. Use it when a server is only published as an
image, or when the user already runs MCP servers through `docker run` or
`docker compose`.

```json
{
  "mcp": {
    "time": {
      "type": "container",
      "image": "mcp/time",
      "args": ["--local-timezone=UTC"],
      "volumes": ["./data:/data:ro"],
      "network": "none"
    },
    "stack": {
      "type": "container",
      "compose": "./docker-compose.yaml",
      "service": "mcp"
    }
  }
}
```

Things to tell the user:

- **Sandbox.** With the default sandbox grants, container MCP needs its
  engine socket explicitly allowed. `--sandbox-allow-docker-socket` grants
  detected Unix sockets. `/sandbox` may preselect the server's socket on
  entry; review it before confirming. Worker replacement restarts MCP.
  An engine can mount host paths, so socket grants conflict with all path
  exclusions. Landlock ABI < 9 cannot filter pathname socket connections:
  Angela's MCP check does not stop other commands from connecting. Windows
  PSEC rejects socket grants. See `angela-sandbox`.
- **Rootless Podman.** The API socket must be running:
  `systemctl --user start podman.socket`.
- **Images.** Angela never pulls an image and does not read registry
  credentials. Pull the image with `docker` or `podman` first; a server whose
  image is not present locally refuses to start.
- **Compose.** Use `compose` plus `service`, and leave `image`, `args`, `env`,
  `volumes`, `network` and `workdir` out; they belong in the compose file. The
  service and its `depends_on` services start together on one private network,
  and `service_healthy` and `service_completed_successfully` are honoured.
  Naming a service enables its own `profiles`; a required dependency in another
  profile is an error. `init`, `shm_size` and `extra_hosts` (including
  `host-gateway`) are applied. So are the fields that only narrow the
  container or set its own identity: `cap_drop`, `read_only`, `tmpfs`,
  `security_opt` with `no-new-privileges`, `mem_limit`, `mem_reservation`,
  `memswap_limit`, `cpus`, `cpu_shares`, `cpu_period`, `cpu_quota`, `cpuset`,
  `pids_limit`, `hostname`, `domainname`, `dns`, `dns_search`, `dns_opt` and
  `stop_signal`. `deploy.resources.limits` (`cpus`, `memory`, `pids`) and
  `deploy.resources.reservations.memory` count as their top-level twins.
  `mem_swappiness` fails before anything is created when the engine uses
  cgroup v2, which cannot apply it. A negative limit is an error, and so is a
  tmpfs option that widens it (`suid`, `dev`). Fields that widen access to the
  host (`privileged`, `cap_add`, `devices`, any other `security_opt`,
  `volumes_from`, GPU `deploy.resources.reservations.devices`, host
  namespaces) and any field Angela does not know, such as `ulimits` or
  `group_add`, are errors that name the service and the field. `restart`, the
  swarm part of `deploy` (`replicas`, `placement`), `logging`, `ports` and
  `container_name` are ignored with a warning. Angela never builds images, so
  every service needs an `image`.
- **Changes.** Editing a compose file does not restart a running server.
  Disable and enable it, or restart Angela.
- **Failures.** A container that exits during startup is reported with its exit
  code and the end of its stderr.

## Docker MCP

The server name `docker` is special-cased: the TUI shows it as "Docker MCP" and
the built-in allow rules below apply only to a server with that name. Enable it
from the command palette ("Enable Docker MCP Catalog", offered only when
`docker mcp version` succeeds and the server is not configured yet), which
writes this entry to the global config, or add it by hand:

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

"Disable Docker MCP Catalog" removes it again. The Docker
MCP gateway tools (`_mcp-find`, `_mcp-add`, `_mcp-remove`, `_mcp-config-set`,
`code-mode`) have built-in allow rules but can still be overridden by deny
rules.

## OAuth Flow

For HTTP or SSE servers that require OAuth 2.1:

```json
{
  "mcp": {
    "myserver": {
      "type": "http",
      "url": "https://myserver.example.com/mcp",
      "oauth": true
    }
  }
}
```

Without a usable saved token the server starts in a "needs authentication"
state instead of connecting, and the TUI opens an auth dialog (`enter` opens
the browser, `c` copies the URL, `s` skips). Angela stores tokens only in
`.oauth.json` beside the trusted global `angela.json` and `.angela.json`
(default `~/.config/angela`, or `$ANGELA_GLOBAL_CONFIG`). Never inspect or
edit that credential file. If a saved token is rejected (for example, an
expired refresh token), Angela clears it and returns the server to "needs
authentication". For servers without dynamic client registration (GitHub,
Slack), provide `oauth_client_id` and optionally `oauth_client_secret`.

## Channels (Hidden Feature)

The repeatable `--channels server:webhook` startup flag (a bare server name also
works) enables an MCP server as a persistent channel (push model). The server
must also advertise the `claude/channel` experimental capability; otherwise the
flag has no effect. It is hidden and not part of the stable config format.

## Recipes

### Add a stdio server

```json
{
  "mcp": {
    "context7": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@upstash/context7-mcp"]
    }
  }
}
```

### Add an HTTP server with a bearer token from the environment

```json
{
  "mcp": {
    "myapi": {
      "type": "http",
      "url": "https://api.example.com/mcp",
      "headers": { "Authorization": "Bearer $MY_API_TOKEN" }
    }
  }
}
```

### Disable a server temporarily

```json
{ "mcp": { "github": { "disabled": true } } }
```

### Restrict a server to specific tools

```json
{
  "mcp": {
    "filesystem": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/workspace"],
      "enabled_tools": ["read_file", "list_directory"]
    }
  }
}
```

### Deny a dangerous MCP tool via permissions

```json
{
  "permissions": {
    "rules": [
      { "action": "deny", "tool": "MCP_github_delete_repository" }
    ]
  }
}
```

## Troubleshooting

**Server shows `StateError` in the status card** — the server failed to
connect or initialize. Check the command path, args, and any env vars.
Run `angela --debug` to see the full error.

**Header resolves to empty string** — a header whose value is an unset env
var or empty result is silently omitted rather than sent as `"Header: "`.
Check that the env var is set in the shell Angela starts from.

**OAuth token not refreshing** — run `angela config validate`. It checks the
global `.gitignore` without editing it. Normal startup maintains the rules
but respects negations. If credentials or their temporary files aren't
protected, authorization and refresh are blocked; valid tokens and logout
still work. Check permissions and conflicting rules. Already tracked files
must be untracked separately.

**Legacy `mcp.<name>.oauth_token`** — ignored, never migrated. Have the user
manually remove it, rotate exposed credentials and sign in again. Keep the
`oauth: true` flag.

**Tool not visible to an agent** — check `allowed_mcp` on the agent and
`enabled_tools`/`disabled_tools` on the server (both use the bare tool name,
not `MCP_<server>_<tool>`). `options.disabled_tools` only hides built-in tools
(including `ListMCPResources` and `ReadMCPResource`); it does not filter a
server's tools.
