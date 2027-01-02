---
name: angela-sandbox
description: Use when the user wants to restrict Angela or the commands it runs using OS-level sandboxing — configuring --sandbox, --sandbox-rw, --sandbox-ro, --sandbox-no-network flags, the /sandbox TUI command, understanding Landlock/Seatbelt/Docker enforcement, or troubleshooting a sandbox permission error.
---

# Angela Sandbox

Sandboxing is on by default. Tool permissions decide whether to approve a call;
the OS may still refuse it. Neither `--sandbox` nor `/sandbox` changes the
approval mode, including yolo. Writes to allowed host files persist.

## Startup and path exclusions

Angela excludes `~/.ssh` and `~/.gnupg` when present at startup, plus
`~/AppData/Roaming/gnupg` on Windows. To exclude another existing path, put
this at the top level of the global `angela.json` or `.angela.json` and restart:

```json
{"permissions":{"rules":[{"action":"deny","mode":"path","pattern":"~/.aws/**"}]}}
```

Angela reads the system file, then global `angela.json` and `.angela.json`.
The last trusted `sandbox` boolean wins. Only static filesystem rules from
these files affect startup. Replace `sandbox_deny` with `permissions.rules`
as above. Turning sandboxing off does not disable tool permissions.

```bash
angela --sandbox-deny .env
angela run --sandbox --sandbox-rw /var/build-output "run the build"
angela run --sandbox --sandbox-no-network "run the tests"
```

- Use an existing regular file or directory per exclusion. Absolute local
  paths, workspace-relative paths and `~/` (trusted home) work. Directories
  include descendants. Avoid `..`, roots and symlinks. Unix workers also
  reject files with multiple hard links. `--sandbox-deny` takes literal paths.
- Exclusions take precedence over grants, even within a writable tree. They
  must not cover the workspace itself, the Angela executable or required host
  state: config and data directories, config files, the database and its
  sidecars, log or OAuth store. Engine socket grants conflict with any deny.
- Filesystem `allow` rules grant a literal file or a glob's directory prefix.
  A `deny` rule for a literal path or a tree ending in `/**` excludes it from
  all sandboxed access. Other globs and substitutions don't add exclusions
  at startup. See `angela-permissions` for supported tools and modes.

## Flags

`angela`, `angela run`, `angela agent create` and `angela acp` accept these
flags. The directory, deny and network flags require sandboxing enabled by
config or flag; they fail with `--sandbox=false`.

| Flag | Effect |
|---|---|
| `--sandbox[=false]` | Override the startup default for this launch. |
| `--sandbox-rw <dir>`, `--sandbox-ro <dir>` | Add writable or readable directories (repeatable). Read-only doesn't revoke an existing write grant. |
| `--sandbox-deny <path>` | Add one literal exclusion (repeatable). |
| `--sandbox-no-network` | Restrict sandboxed Linux shell children, not `!` commands. Rejected on macOS and Windows. |
| `--no-docker-sandbox` | Skip the Docker/OCI shortcut for in-place Landlock. Enabled workers already skip it. |
| `--sandbox-allow-docker-socket` | Grant detected Docker/Podman Unix sockets. Rejected by PSEC. |

## Interactive changes

The TUI starts an execution worker even when sandboxing is off. When enabled
at launch, the **first worker** starts sandboxed, not the parent. The parent
keeps the UI, model requests, approvals, session database and built-in VS Code
integration. The worker runs the model's file, Bash and Git tools, hooks,
configured MCP servers and language servers. Changing policy replaces the
worker and restarts its managed services, not the conversation.

Built-in `/commit` and `/describe` use host Git with the launch environment
from both the terminal and a paired browser. Trust the repository's Git
configuration before using these commands or sharing access. Paired clients
can request signed commits without giving the worker write access to
`~/.gnupg`.

Explicit `!` commands from either client run on the host outside the sandbox,
using the launch environment plus user overrides. Their output enters session
history and can reach the model. Only share access with trusted operators.
Custom command discovery and automatic `#` file suggestions stay in the worker.
Selecting an attachment in the terminal reads that file on the host.

1. Finish active turns, approvals, branches, queued prompts, background agents
   and jobs, MCP authorization and config reloads first.
2. Open `/sandbox` locally. When off, the form includes startup defaults, the
   data directory and paths from loaded filesystem `allow` and `deny` rules.
   Check project-supplied paths, shell networking and sockets before
   confirming. When on, the form shows the current policy without reapplying
   defaults. On Unix, removing all grants does
   **not** deny everything: exclusions alone leave unrelated paths unrestricted.
3. Choose **Enter sandbox**, **Apply changes** or **Leave sandbox**. Review the
   proposed policy and explicitly confirm (default **Cancel**), even to leave.
   Leaving starts a worker without Angela's sandbox. These edits don't rewrite
   startup config.

A busy workspace, stale confirmation or failed check before teardown leaves
an existing worker in place. If cleanup or replacement fails, or the worker
dies, worker operations become **unavailable**. Angela doesn't fall back to
a less restrictive policy or replay interrupted operations. Inspect files and
other effects before retrying. Review the policy again in `/sandbox`; restart
Angela if cleanup couldn't be confirmed.

Use `AngelaInfo` to check `[execution]` phase and generation and `[sandbox]`
backend, grants, `deny`, `unix_sockets`, `landlock_abi` and `child_network`.
`inactive_deny_defaults` are not active exclusions.

`angela run`, `angela agent create` and `angela acp` have fixed policies.
For `angela run`, the host reads `--attach` paths relative to `--cwd` and
saves successful `--output` results relative to the invocation directory.
The model receives attached content even if the sandbox excludes the file.
Neither flag grants the model's tools additional filesystem access.

ACP learns the workspace from the editor and requires mid-process entry.
Windows, unsupported backends and the Docker shortcut reject sandboxed ACP.
Use `--no-docker-sandbox` in a Linux container, or `--sandbox=false` only if
running without Angela's sandbox is acceptable.

## Platform limits

**Linux and macOS** default to reading `/` and writing the workspace, Angela's
data and global config directories, and system temp. Create paths before
granting access: Unix backends can drop missing grants, unlike exclusions.

- **Linux:** Sandboxed workers require Landlock, even in a container. Plain
  Landlock grants are additive. Exclusions also require trusted Bubblewrap at
  `/usr/bin/bwrap`. The executable and its parents must be root-owned, not
  symlinks or writable by group or others. Bubblewrap uses private user,
  mount, PID and IPC namespaces to mask denied paths before the worker applies
  Landlock. If the host or container disallows that setup, the request fails.
  `/dev`, `/proc` and `/sys` cannot be masked this way.
- **Fixed Linux runs without exclusions:** In-place Landlock is best-effort
  and may enforce nothing on old kernels. Docker/OCI detection trusts the
  container instead, skipping Angela's own filesystem and child network rules
  unless `--no-docker-sandbox` is set. Neither shortcut implements exclusions.
- **Linux networking:** `--sandbox-no-network` uses seccomp to block network
  calls from shell children, including loopback and Unix socket connections.
  It doesn't cover `!` commands, the worker itself, provider requests, MCP
  or LSP servers, or the Git tool.
- **macOS:** Seatbelt applies the filesystem profile to the new worker.
  Unmanaged detached services can survive replacement and retain their old
  privileges. Stop them separately before relying on a narrower policy.
- **Windows x64:** Angela applies PSEC at process creation, including worker
  replacement. It selects a 1.1 policy when the host supports both PSEC 1.1
  and network ingress, or a networked 1.0 policy on other PSEC 1.x hosts.
  Both policies reject exclusions without native filesystem deny support.
  Default writes cover the workspace, global config, authorized data and
  private temp. Reads also include Angela and eligible tool directories.
  AppContainer permissions may allow other reads. Use existing
  local drive paths; writable trees with reparse points or multiply linked
  files are rejected. PSEC rejects socket grants and container MCP cannot use
  a named pipe or TCP endpoint.
- **Windows networking:** Both policies allow connections to remote and
  localhost providers. With the 1.0 policy, a host browser may not reach a
  development server inside the sandbox. This is not an inbound traffic
  block. Private network access is bidirectional and Windows Firewall applies.

## Docker, Podman and container MCP

**An engine socket can bypass filesystem restrictions:** the daemon can mount
host paths. Don't grant one to fix a file permission error. No image storage
directory is added by socket detection. Under the default sandbox grants,
container MCP needs its engine socket allowed, not just a readable directory.

`--sandbox-allow-docker-socket` grants all detected engine sockets. For a
narrower choice, use `/sandbox`. On entry it can preselect the socket of an
enabled container MCP server, even without a CLI. Reopening an active policy
uses its current selections. Check the confirmation before proceeding.

Landlock ABI **below 9** cannot filter pathname Unix socket connections.
Angela's own container MCP check can refuse a socket while another program
can still reach it. Do not treat an empty grant list as proof of isolation.
See `angela-mcp` for engine selection.
