---
name: angela-sandbox
description: Use when the user wants to restrict Angela or the commands it runs using OS-level sandboxing — configuring --sandbox, --sandbox-rw, --sandbox-ro, --sandbox-no-network flags, the /sandbox TUI command, understanding Landlock/Seatbelt/Docker enforcement, or troubleshooting a sandbox permission error.
---

# Angela Sandbox

Angela can restrict its own process (and everything it spawns) to a set of
filesystem paths using OS-level isolation, instead of relying only on
permission prompts. An approved tool call can still fail if the OS denies
access. Restrictions and default grants differ by platform.

## How It Differs From Permissions

Permission rules (see `angela-permissions`) decide whether a call is
*approved*. The sandbox decides whether a call can *physically succeed* at
the OS level, regardless of approval. Use both together. Inspect the
`sandbox` section of `angela_info` for the active backend and explicit grants.

## Enabling the Sandbox

```bash
angela --sandbox
angela run --sandbox "..."

# Add extra directories on top of the defaults (repeatable)
angela run --sandbox --sandbox-rw /extra/writable --sandbox-ro /extra/readable "..."

# On Linux, block networking for commands the shell runs
# (Angela's own provider requests are unaffected)
angela run --sandbox --sandbox-no-network "..."
```

**Enter Sandbox** in the command palette (Ctrl+P or `/`, then `sandbox`)
appears only when the backend supports mid-process entry and is not active.
Landlock and Seatbelt support it. Windows PSEC, the Docker shortcut and
unsupported platforms do not. The dialog asks for confirmation and switches
to yolo mode. Startup sandboxing leaves permission mode unchanged.

## CLI Flags

| Flag | Notes |
|---|---|
| `--sandbox[=false]` | Enables or disables startup sandboxing for one launch, overriding the `sandbox` setting. |
| `--sandbox-rw <dir>` | Additional read-write directory. Repeatable. |
| `--sandbox-ro <dir>` | Additional read-only directory. Repeatable. |
| `--sandbox-no-network` | Blocks outbound network for spawned commands. Linux shell only. Rejected on macOS and Windows. |
| `--no-docker-sandbox` | Ignore an auto-detected Docker/OCI container as "already sandboxed" and apply Landlock on top of it anyway. Also governs the **Enter Sandbox** dialog, so it is legal without `--sandbox`. |
| `--sandbox-allow-docker-socket` | Grant detected Docker/Podman daemon sockets on Unix. Also sets dialog defaults. Rejected by the Windows sandbox. |

The flags are registered on `angela`, `angela run`, `angela agent create` and
`angela acp`. To enable sandboxing by default, set top-level `"sandbox": true`
in your global `angela.json` or `.angela.json` and restart. Only system and
global config can set this default. This does not enable yolo mode.
`--sandbox-rw`, `--sandbox-ro` and `--sandbox-no-network` require sandboxing
to be enabled by config or flag. They fail with `--sandbox=false`. The other
sandbox flags have no config equivalents.

**Agent Client Protocol (ACP)** receives the workspace after startup.
`angela acp` rejects a sandbox request, including a global default, unless
the backend supports mid-process entry. This includes rejection on Windows
and with Docker detection. Use `angela acp --sandbox=false` to opt out, or
select Landlock in a Linux container with `--no-docker-sandbox`.

## Windows x64 startup profile

On supported hosts, `angela`, `angela run` and `angela agent create` launch
one confined copy of the same executable under Windows Process Security
Environments (PSEC). There is no VM, service or persistent ACL change. A
failed launch never falls back to an unrestricted command.

- Writes cover the effective workspace, global Angela config directory,
  authorized data directory and private session temp. Reads also include
  the executable, exact `--attach` paths and eligible local tool directories
  from the original `PATH` and `%LOCALAPPDATA%\Programs`. No automatic
  grant covers the whole drive, profile, AppData or host temp. Existing
  Windows AppContainer permissions may allow other reads.
- Only static, unconditional global filesystem allow rules add grants.
  Global `.angela.json` follows global `angela.json`. Literal paths grant
  one file, not siblings. Globs grant their literal directory prefix.
  Project settings, substitutions, `.env` and later reloads cannot add
  access. Use `--sandbox-ro` for outside tools or parent repository files
  and `--sandbox-rw` for build outputs. These are additive, not exclusions.
- Use local drives for Angela, the workspace and grants. Create extra paths
  first. Relative grants, attachments and `--data-dir` use the workspace.
  `--output` uses the original directory and grants no extra access.
- Public, localhost and LAN provider access stays enabled. Private network
  access is bidirectional, subject to Windows Firewall. Container MCP cannot
  use named pipe or TCP engines. This does not block all local IPC.

## Linux and macOS default profile

Without `--sandbox-rw`/`--sandbox-ro`, the default profile:

- Makes the working directory, Angela's data directory, the global config
  directory, and the system temp directory **read-write**.
- Makes the rest of the filesystem (`/`) **read-only** — so everything on
  the machine stays readable. `--sandbox-rw`/`--sandbox-ro` only add to the
  defaults and cannot remove `/`; only the **Enter Sandbox** dialog can drop
  that row.
- Leaves outbound network **unrestricted**.
- Always keeps `/dev/null` writable and `/dev/zero`, `/dev/full`,
  `/dev/random` and `/dev/urandom` readable.

This default set is automatically widened with any directory or single file
an unconditional filesystem allow rule under `permissions.rules` already
covers, so an edit the permission policy already approves without a prompt
doesn't turn into a confusing sandbox I/O error.

No container directory is ever granted. Podman and Buildah keep their image
storage, the overlay filesystem with the image layers, under
`~/.local/share/containers/storage` and, as root, `/var/lib/containers/storage`.
It stays as read-only as the rest of `/`: a sandboxed command that could write
there could edit image layers, and a later `podman run` outside the sandbox
would then execute the edited content. Configuration and credential locations
such as `~/.docker`, `$DOCKER_CONFIG`, `$XDG_CONFIG_HOME/containers` and
`$XDG_RUNTIME_DIR/containers` are read-only too. Container tooling reaches the
images through a daemon socket instead, and the daemon, which runs outside the
sandbox, owns the storage.

The daemon sockets are **not** granted by default. When the `docker` or
`podman` CLI is on `PATH`, Angela detects the ones that exist:
`/var/run/docker.sock`, `/run/docker.sock`, `$XDG_RUNTIME_DIR/docker.sock`, the
Docker Desktop sockets under `~/.docker`, any `unix://` path in `$DOCKER_HOST`,
`$XDG_RUNTIME_DIR/podman/podman.sock`, `/run/podman/podman.sock` and any
`unix://` path in `$CONTAINER_HOST`. Buildah alone grants nothing, since it has
no daemon. **A container daemon socket is an escape hatch:** whoever can use it
can start a container that mounts any host path, bypassing the filesystem
rules. Two ways to grant them:

- Pass `--sandbox-allow-docker-socket` to grant every detected socket at startup.
- In the **Enter Sandbox** dialog, each detected socket is a toggle that starts
  off (or on, when the flag was passed, or when it is the socket a configured
  container MCP server uses); the confirmation step lists the ones that were
  turned on.

On Landlock ABI 9 or newer, connecting to any pathname Unix socket is denied
unless it is listed, so granted sockets show up individually as `unix_sockets`
in `angela_info`.

MCP servers with `"type": "container"` connect to the engine socket from the
Angela process itself, so they need the socket granted too. The grant also
covers the socket such a server will use (`DOCKER_HOST`, `CONTAINER_HOST` or a
socket found on the machine) when no `docker` or `podman` CLI is installed.
Without the grant the server shows an error that names the socket and
`--sandbox-allow-docker-socket`.

A container server that is already running when the sandbox is entered from the
dialog, and whose socket the sandbox does not grant, is stopped first. Its
container, dependency containers and network are removed before the sandbox
closes, because afterwards Angela could no longer reach the engine to remove
them. The server then shows the same error as above until the socket is
granted. Entering the sandbox can therefore take a few seconds. If a container
does not go within 30 seconds, the sandbox is not entered, the error lists the
servers, and they are started again so you can retry. See the `angela-mcp` skill
for the config.

## Platform Backends

| Platform | Mechanism | Notes |
|---|---|---|
| Linux (bare) | Landlock (best-effort) | If the kernel doesn't support Landlock, it silently does nothing (no error, no log) — it fails open, so don't assume enforcement on an old kernel. |
| Linux (Docker/OCI container) | Treated as already sandboxed | Detected via `/.dockerenv` or `docker`/`containerd`/`kubepods` in `/proc/1/cgroup`. `--sandbox` (including `-rw`, `-ro` and `-no-network`) is a silent no-op unless `--no-docker-sandbox` is passed, in which case Landlock applies on top. |
| macOS | Seatbelt (`sandbox_init(3)`) | Filesystem only. `--sandbox-no-network` is refused — an already-sandboxed macOS process can't apply a second, tighter profile to only its own children. |
| Windows x64 | PSEC 1.1 with ingress support | Startup only. Checks runtime support and fails closed. No child-only network blocking or daemon socket grants. |
| Other, including Windows ARM64 and x86 | None | Sandbox requests fail at startup. |

### Network Blocking (Linux)

`--sandbox-no-network` doesn't use Landlock's network rules. Commands run by
the embedded shell (the Bash tool, hooks, shebang scripts) are started through
a launcher that installs a seccomp filter returning `EPERM` for `connect`,
`bind`, `listen`, `accept`, `sendto`, `sendmsg` and `sendmmsg`. That also
blocks loopback, Unix sockets and DNS for those commands. It does **not**
cover Angela's own provider requests, MCP stdio servers, LSP servers or the
Git tool, and it doesn't depend on Landlock kernel support.

## Irreversibility

Entering the sandbox is **irreversible for the life of the process**: once
applied, access can only be narrowed further, never widened, and a second
`EnterSandbox` call is a no-op. The CLI `--sandbox` is
independent of `--yolo` — it protects against mistakes yolo mode would
otherwise allow straight through. The filesystem restriction is applied
before the database, LSP and MCP servers start, so it covers all of them.
Exiting ends confinement. It does not undo writes to allowed host paths.

## Recipes

### Start with the platform defaults

```bash
angela run --sandbox "refactor this module"
```

### Allow writing to a build output directory outside the working directory

```bash
angela run --sandbox --sandbox-rw /var/build-output "run the build"
```

On Windows, use an existing local directory and private session temp:

```powershell
angela.exe run --sandbox --cwd C:\work\app --sandbox-rw C:\build --output C:\build\report.txt "Run the build"
```

### Block network access for Linux shell commands

```bash
angela run --sandbox --sandbox-no-network "run the test suite"
```

Angela's own provider requests still work; only commands the agent runs
through its shell lose network access.

### Force Landlock even inside a container

```bash
angela --sandbox --no-docker-sandbox
```

## Troubleshooting

**Windows startup refuses a path**: Check for missing paths, UNC shares,
mapped drives, drive-relative names or alternate data streams. Windows scans
writable trees before launch. Junctions, other reparse points and files with
multiple hard links are refused because they can expose outside files. Large
or package-manager trees can be slow to check. Use a smaller link-free
workspace, not a broader writable grant.

**Windows data directory is outside the sandbox**: Use `--data-dir` to
select a store explicitly, or `--sandbox-rw` to authorize the existing one.
A static global `options.data_directory` also authorizes that location.

**On Linux or macOS a `--sandbox-rw`/`--sandbox-ro` path (or a permission
rule's implied path) doesn't exist** — Angela logs "Sandbox path does not exist, restriction will
not apply to it", but that happens before log setup, so it normally never
reaches `angela logs`. Both backends silently drop rules for missing paths,
so create the directory first if you need it enforced.

**`--sandbox-no-network` fails on macOS or Windows**: Neither can apply a
separate network restriction to just the shell commands. Drop the flag only
if network access is acceptable. Windows also rejects
`--sandbox-allow-docker-socket` when sandboxing is requested.

**`--sandbox` fails with `unsupported operation`**: Check platform, CPU and
runtime support. A Windows version number alone does not guarantee PSEC.
Use `--sandbox=false` only if willing to run without Angela's sandbox.
On Linux a kernel without Landlock does not fail; it silently enforces nothing.

**`podman run` or `podman build` fails inside the sandbox** — Landlock forbids
`mount(2)` and `pivot_root(2)` and sets no-new-privileges, so a rootless
Podman cannot start containers in-process however many paths are granted. Use
`podman --remote` against a running `podman.socket`, or use Docker, whose CLI
only talks to a daemon outside the sandbox.

**On Unix, `docker ps` fails with `permission denied` on the socket** — the daemon
sockets are blocked by default. Launch with `--sandbox-allow-docker-socket`, or
turn the socket on in the **Enter Sandbox** dialog. If it still fails, the
socket lives at a
path that is not detected. Add a non-default socket with `DOCKER_HOST=unix://...`
before launching, or confirm what was granted in the `unix_sockets` line of
`angela_info`.

**On Unix, a container MCP server fails with `needs the container engine socket ...,
which this sandbox does not allow`** — grant the socket the same way as above:
launch with `--sandbox-allow-docker-socket`, or turn it on in the **Enter
Sandbox** dialog. Set `DOCKER_HOST` or `CONTAINER_HOST` in the environment if
the servers should use a different socket than the one Angela picks. A project
config cannot set them.

**A tool call that should be scoped in still fails with an I/O error** — the
path may fall outside the granted set. Check `angela_info` and the resolved
path. Restart with the narrowest applicable `--sandbox-ro` or `--sandbox-rw`
directory. A tool approval does not change the OS policy.
