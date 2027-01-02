# Angela

<p align="center">
    <img src="docs/assets/angela.png" width="280" alt="Angela">
</p>

<p align="center">
    <a href="https://github.com/NaturalSelect/angela/releases"><img src="https://img.shields.io/github/release/NaturalSelect/angela" alt="Latest Release"></a>
    <a href="https://github.com/NaturalSelect/angela/actions"><img src="https://github.com/NaturalSelect/angela/actions/workflows/build.yml/badge.svg" alt="Build Status"></a>
</p>

Angela is a terminal-based AI coding assistant built in Go, forked from
[Crush](https://github.com/charmbracelet/crush). It connects to LLMs and
gives them tools to read, write, and execute code in your terminal.

Key capabilities:

- **Multi-provider** — Anthropic, OpenAI, Gemini, Bedrock, GitHub Copilot, OpenRouter, Ollama, and any OpenAI-compatible API
- **Multi-agent** — built-in `coder`, `explore`, `plan`, `co-design`, `deep-research` agents with configurable dispatch, plus sub-agents that can run in the background
- **LSP integration** — uses language servers for code intelligence, just like your editor
- **MCP support** — extend with Model Context Protocol servers (`stdio`, `http`, `sse`)
- **Image input** — paste images from clipboard or attach files for vision-capable models
- **Hooks** — user-defined shell scripts that fire before tool execution for policy enforcement
- **Permissions and sandboxing** — declarative allow/ask/deny rules, plus OS-level isolation by default (Landlock, Seatbelt, PSEC)
- **Sessions** — resume, branch, list, and export conversations from the TUI or the command line
- **Agent Skills** — reusable instruction packages ([Agent Skills](https://agentskills.io) standard), with built-in skills for configuring Angela itself
- **Cross-platform** — macOS, Linux, Windows, Android, FreeBSD, OpenBSD, NetBSD

## Installation

From [GitHub Releases](https://github.com/NaturalSelect/angela/releases)
(pre-built binaries for all platforms).

To build from source, clone the repository and run `go build .` in it.
`go install github.com/NaturalSelect/angela@latest` is not supported, because
the module pins a patched fork of a dependency with a `replace` directive,
which `go install` with a version suffix rejects.

### Upgrading

```bash
angela upgrade                # latest stable release
angela upgrade --pre-release  # also consider pre-releases (release candidates)
angela upgrade --atom         # read releases from GitHub's Atom feed, not its API
```

`angela upgrade` downloads the release from GitHub and verifies the cosign
signature on the release's `checksums.txt`, which must come from the release
workflow for that tag. It then checks the download against that file and
replaces the running executable. Verification needs access to the Sigstore
trust root at `tuf-repo-cdn.sigstore.dev`, and a release without a valid
signature is refused.

- **Rate limits.** GitHub limits anonymous API requests per IP address. Set
  `GITHUB_TOKEN` or `GH_TOKEN` to authenticate them, or pass `--atom` to read
  the release list from the Atom feed and release pages on `github.com`
  instead. The feed only lists the most recent releases and `--atom` relies on
  the layout of GitHub's release pages, so it is not the default.

- **No downgrades.** Angela only moves to a strictly newer version. A
  pre-release build is never rolled back to an older stable release. It moves
  on to its own stable release once that is published, or to a newer
  pre-release when you pass `--pre-release`.
- **Package managers.** If `dpkg`, `rpm`, `apk` or `pacman` owns the
  executable, the release's package file is installed with that tool, through
  `sudo` when you are not root, so the package database stays correct.
- **Local builds.** A build without a release version, such as one from
  `go build`, cannot be compared with releases and is not upgraded. Install a
  release instead, or rebuild from source.

## Getting Started

1. Run `angela` in your project directory.
2. Press <kbd>Ctrl+L</kbd> to open the model picker.
3. Choose a provider, paste your API key, and start coding.

Press <kbd>Ctrl+P</kbd> for the command palette. Use `angela --continue` to
resume the most recent session, or `angela --session <id>` for a specific one.
To take back the last turn, choose **Undo Last Turn** in the palette once a
session has started. It restores the files the turn edited and removes its
messages, and shows a preview first.

Set API keys via environment variables to skip the manual step:

| Variable              | Provider        |
| --------------------- | --------------- |
| `ANTHROPIC_API_KEY`   | Anthropic       |
| `OPENAI_API_KEY`      | OpenAI          |
| `GEMINI_API_KEY`      | Google Gemini   |
| `OPENROUTER_API_KEY`  | OpenRouter      |
| `AWS_PROFILE`         | Amazon Bedrock  |

GitHub Copilot uses a device login instead of a key: run `angela login copilot`.

See the [full provider list](./docs/config/) for all supported variables.

## Command Line

| Command                      | Purpose                                                  |
| ---------------------------- | -------------------------------------------------------- |
| `angela`                     | Start the interactive UI                                 |
| `angela run "<prompt>"`      | Run one prompt non-interactively and exit                |
| `angela commit`              | Generate a commit message for staged changes and commit  |
| `angela describe <base> [head]` | Print a generated description of a branch's changes against a base branch |
| `angela session ...`         | `list`, `show`, `last`, `rename`, `delete`, `export`     |
| `angela agent ...`           | `list` configured agents, `create` one from a description |
| `angela config validate`     | Check the merged config and OAuth ignore rules           |
| `angela models [term]`       | List models from known providers                         |
| `angela login` / `logout`    | Sign in to or out of a platform (`copilot`)              |
| `angela logs`                | Show the log for the current project                     |
| `angela stats`               | Show token usage, cost, and activity statistics          |
| `angela vacuum` (`gc`)       | Compact the database and delete temporary files older than an hour (`--dry-run` previews, `--trim-session[=DAYS]` also deletes sessions unused for DAYS, default 30) |
| `angela dirs`                | Show config paths in merge order                         |
| `angela projects`            | List known project directories                           |
| `angela pprof ...`           | Export runtime profiles of a running Angela process      |
| `angela acp`                 | Run as an ACP agent over stdio (see [Editor integration](#editor-integration-acp)) |
| `angela update-providers`    | Refresh the provider catalog                             |
| `angela upgrade`             | Upgrade Angela to the latest release (see [Upgrading](#upgrading)) |

Run any command with `--help` for its flags. These flags work on every
command:

| Flag                | Purpose                                                  |
| ------------------- | -------------------------------------------------------- |
| `-c, --cwd <dir>`   | Run as if started in this directory (not accepted by `angela acp`) |
| `-D, --data-dir <dir>` | Use a different data directory                        |
| `-d, --debug`       | Turn on debug logging                                    |
| `-y, --yolo`        | Skip ordinary permission prompts (see [Permissions](#permissions)) |
| `--auto-accept-edits` | Accept file edits only (see [Permissions](#permissions)) |

### Running non-interactively

```bash
angela run "Explain what this package does"
cat README.md | angela run "make this more glamorous" > GLAMOROUS_README.md

# Save only the final response to a file (stdout still shows the conversation)
angela run --output answer.md "Summarize the open TODOs"

# Attach local PDFs or recordings, with or without a text prompt
angela run --attach report.pdf "Summarize the main findings"
angela run --attach "voice note.wav"
angela run --attach narration.m4a --attach demo.mp4 "Where does the demo diverge from the script?"

# Pick a model, continue a session, hide the spinner
angela run -m provider/model --continue -q "Follow up"
```

A headless run has nobody to answer a permission prompt, so it refuses
anything it cannot already settle from your rules. Pass `--yolo` or
`--auto-accept-edits` (see [Permissions](#permissions)) to let it proceed. A
cancelled run exits with an error.

### PDF, audio and video attachments

Press **Ctrl+F** in the terminal UI to pick a file, paste its local path,
or select it with `#` file completion.
In `angela run`, repeat `--attach` for each file. Angela reads these files
on the host, relative to `--cwd`, and sends their contents to the model.
Only attach files you intend to share, even if the sandbox excludes them.

On a compatible model, you can also ask Angela to read a local file directly,
for example, “Read demo.mp4 and describe where the login fails.” The Read
tool sends the whole file, just like an attachment.

PDFs can be up to **5 MiB per file**. For audio, use WAV, MP3, M4A, Ogg
(`.ogg`) or WebM audio (`.weba`). For video, use MP4 or WebM (`.webm`).
Angela uses the extension to distinguish WebM audio from video.
The default recording limit is **12 MiB** across all recordings attached to a
prompt, or per Read call. PDFs and images do not count toward that limit.

Supported Gemini models accept audio and video by default. To select inputs
explicitly, set [`supports_attachments`](docs/config/README.md#attachment-inputs)
to a list such as `["image", "pdf"]`. `true` means images only.
The adapter must support the format. Angela rejects unsupported PDFs and
recordings rather than sending just the text. Files stay in session history and may
be sent to another compatible provider if you switch models.

### Committing from the command line

`angela commit` writes a commit message for your staged changes and commits
them, without opening the interactive UI. It is the command-line counterpart
of `/commit`: the commit is signed off, repository git hooks are skipped,
and it exits with an error if nothing is staged.

```bash
git add -p
angela commit
```

Only the first 48,000 characters of the staged diff are sent to the model. Raise
or lower that budget for one run with `--max-diff-runes`, or permanently with
`options.commit_diff_runes` in `angela.json`.

```bash
angela commit --max-diff-runes 100000
```

### Describing a branch

`angela describe <base> [head]` prints a description of what a branch changed
relative to another, ready to paste into a pull request. Nothing is committed
or modified. It compares like a pull request does, with `git diff base...head`,
so only the changes `head` made since it forked from `base` are described.
`head` defaults to the commit you have checked out, and either side can be any
branch, tag or remote branch.

```bash
angela describe main
angela describe origin/main feature/login
```

The model receives the commit subjects, a diffstat and the diff, in that
order. The same `--max-diff-runes` and `options.commit_diff_runes` budget as
`angela commit` applies to all three together, and a diff that exceeds it is
cut from the end. The description defaults to English. Set
`options.describe_language` to change the language of the text and headings.
The description has no title, so it fits under the existing pull request title.

In VS Code's integrated terminal the description opens in the editor, the same
way viewing a report does, and the command prints only the file's path. It is
printed as usual when the output is redirected, or when VS Code cannot open it.

The interactive UI has the same thing as `/describe` ("Describe Branch Changes"
in the command palette). It asks for the base branch and, optionally, the head
branch, then shows the description in a viewer with a key to copy it. In VS
Code's integrated terminal it opens in the editor instead, as the command does,
and falls back to the viewer if VS Code cannot open it. It works without an open
session and shares the same budget.

### Editor integration (ACP)

`angela acp` runs Angela as an [Agent Client Protocol](https://agentclientprotocol.com)
agent over stdin and stdout, so editors such as Zed and Neovim
(CodeCompanion) can drive it. The editor starts the command itself. In Zed,
add this to `settings.json`:

```jsonc
{
  "agent_servers": {
    "Angela": { "command": "angela", "args": ["acp"] }
  }
}
```

One process serves one project, named by the first session request. Branch
agents and background agents are not available, and the question tool works
only when the editor supports forms. Permission prompts go to the editor and
offer allow and deny, each either once or for the rest of the session;
`--yolo` and `--auto-accept-edits` apply as usual. Editors can load a session
with its history or resume it without the history. Closing a session stops its
work and releases it, but keeps it on disk so it can be opened again; only
deleting it removes it.

Angela connects the MCP servers in its own `angela.json` and the ones an editor
passes when it opens a session, such as Zed's context servers. Angela declares
HTTP and SSE support, so editors send those servers as well as stdio ones. The
editor's servers last for the life of the process and are never written to
`angela.json`. Opening a session waits up to five seconds for them to connect.
A slower server keeps connecting in the background, and its tools reach the
agent in later runs, so a session never hangs on a server that is slow or
stuck. A server that failed is tried again the next time a session opens.
Their commands, arguments, URLs and headers are used exactly as the editor
sent them, without `$VAR` or `$(command)` expansion.

The editor's servers are shared by every session in the process. If
`angela.json` already has a server of the same name, its entry wins. If an
earlier session already runs a server of that name with a different config,
that one keeps running and the later one is ignored. Two names that become the
same once characters other than letters, digits and hyphens are replaced keep
only the first. Each ignored server is named in the log with the reason. If no
provider is configured, opening a session fails with a message saying so; set
one up by running `angela` in a terminal, and the editor's next attempt works
without restarting the agent.

The editor's `/` menu lists a few built-in commands, your custom commands,
user-invocable skills and MCP prompts, and updates when an MCP server connects
or changes its prompts. Start a prompt with one of them to run it, as in the
terminal UI. A command with one argument takes the rest of the line. A command
with several takes `NAME=value` pairs, and a value with spaces goes in double
quotes. A skill is attached to the prompt, and any text after its name is sent
alongside it.

The built-in commands are `/compact` to summarize the conversation, `/title [prompt]`
to generate the session title again, where the optional prompt says what the
title should focus on, `/btw <question>` to ask a side question
that stays out of the conversation, and `/init` to have Angela write the
project context file. The first three answer in the chat without starting a
model turn, and `session/cancel` stops them. Other palette entries, such as
scrolling and themes, only make sense in the terminal, and `/undo` is left out
because it reverts files without a confirmation step.

When the editor advertises compaction support, a compaction, whether started
by `/compact` or by Angela when the context fills up, shows as its own entry
that goes from in progress to completed, failed or cancelled, with the summary
attached once it is ready. Other editors see the summary as a thought.

## Remote control

Open `/remote` in the local terminal, choose a connection mode, review the
access warning and confirm **Start sharing**. No session is required. The
dialog closes and the header shows `[Sharing]`. The chat shows a QR code and
two reusable links.

- **Local only** listens on loopback and works when the browser can reach the
  same machine.
- **Custom WSS proxy** listens on loopback and expects an existing trusted
  reverse proxy to forward the public `/ws` endpoint.
- **Tailscale Funnel** embeds Tailscale in Angela and exposes the listener over
  an automatically managed HTTPS domain. On first use, open the Tailscale
  login URL locally if prompted. Login does not grant Funnel access. If the
  tailnet policy denies access, enable Funnel for this node separately and
  restart sharing. Android and NetBSD builds support **Local only** and
  **Custom WSS proxy**, but do not include Tailscale Funnel.

- Open the **Browser** link or scan the QR code with your device's camera to
  open the GitHub Pages client and connect automatically. The QR code contains
  the same URL. Use **Copy 3** if your terminal cannot open the link.
- Use **Copy 2** for the raw **WebSocket** link to pair manually or use another
  client. Both copy buttons copy the full URL even when it wraps.

**Update the terminal and browser client together.** Reload any open client
pages after upgrading. All connection modes require end-to-end hybrid TLS
inside the authenticated pairing channel. A WSS proxy can see connection
metadata but does not terminate this inner TLS connection. Older clients and
hosts cannot pair. There is no fallback to the previous protocol.

The pairing blocks stay local and out of session history and model context.
Press Esc to hide them without stopping sharing. A new authenticated connection
also hides them and takes over from the previous one. Reopen `/remote` locally
to show the blocks again (`q`), copy the browser link (`w`) or WebSocket link
(`c`), replace both links and the QR code (`r`, then Enter), or stop sharing
(`s`). Exiting Angela also stops sharing. Stopping or replacing a link does not
undo work already accepted by the TUI.

**Treat the QR code and both links like a password for this process.** Anyone
with one of them can see chats, drafts, model thinking text, tool targets and
command history across sessions. They can run `!` commands on your host
**outside Angela's sandbox**, respond to approvals and change permission
modes. They can commit staged changes with your Git signing settings using
`/commit` and compare revisions with `/describe`.
Both use host Git, so share only in repositories whose Git configuration you
trust. `/sandbox` is local. Keep secrets out of shared drafts, chats, command
lines, session titles and todos.

While the dialog or pairing blocks are visible, clients cannot observe the
screen or send input. Credential entry, environment settings, onboarding and
unrecognized dialogs also pause remote control. Bash approvals show the command,
its working directory and the description. If the command or directory cannot
be displayed in full without filtering, sharing pauses for local review.
Review diffs and other hidden tool arguments locally.

Local and Custom WSS proxy modes listen on loopback. For a Custom WSS proxy,
enter the public host and fixed local port in `/remote`, then forward only the
`/ws` upgrade to that port on `127.0.0.1`. Preserve the exact public Host and
the browser's Origin header. Angela accepts the matching origin or the official
Pages origin `https://naturalselect.github.io`, not arbitrary web origins.
Forwarded headers are ignored. Funnel mode handles the public listener inside
Angela and does not require a local `tailscale` command. The terminal does not
serve a web page or HTTP API.

To register a new Funnel node without a browser login, export `FUNNEL_KEY`
before starting Angela and add this to your **global** `angela.json`:

```json
{
  "options": {
    "remote": { "tailscale_auth_key": "$FUNNEL_KEY" }
  }
}
```

Use a Tailscale auth key, not the remote pairing link. Your tailnet must still
allow Funnel. See [Funnel authentication](docs/config/README.md#funnel-authentication)
for key selection and how to switch accounts.

Funnel state is stored below Angela's global data directory. It contains
Tailscale node credentials, so do not sync or commit it. Each concurrent Angela
process uses its own node directory. Stop sharing to close the listener; the
Tailscale device can be removed later from the Tailscale admin console.

### Browser client

Once Pages is deployed, open the **Browser** link from your own terminal for
direct access. The client reads the WebSocket address and key from the URL
fragment and removes it from the address bar before connecting. The fragment
is not sent to GitHub or the WebSocket server. GitHub Pages serves static
assets, not terminal traffic.

To check the host before connecting, open the
[Remote Control client](https://naturalselect.github.io/angela/) without a
fragment. Paste either link or use **Scan QR** to read the code with the
camera or from an image. Verify the displayed host and choose **Connect**.
Only use a client you trust. The client does not save the link or chat in
browser storage.

A browser may ask for local network access or block loopback WebSockets from
an HTTPS page. For cross-device access use a reachable trusted WSS proxy.
Disconnecting leaves sharing active. Use the same link to reconnect.

The page follows the terminal's active session, draft, dialogs and approval
summaries. **Actions** opens the session and model pickers, commands and host
details. Focus the input to send terminal keys, including `/` for commands,
Shift+Tab to cycle permissions and Shift+Enter for a newline. Open **+** for
extra terminal keys, PNG attachments and terminal browsing. In **Commands**,
use Tab to change categories or type to filter. Choose a row, check the
terminal's highlighted selection, then press Enter.

The session link shows the current title. Choose **Session details** in
**Actions** or press Ctrl+D to toggle the terminal's details view. It shows
project, version, agent and model information, plus bounded lists of todos,
changed files, language servers, MCP servers and skills. File entries show
paths and change counts, not file contents. Server entries show states and
counts, not diagnostics or sign-in links.

In **Commands**, choose **Ask Side Question** to ask about the conversation
without interrupting a turn or saving the exchange to session history. Choose
**Generate Session Title** to give optional guidance or leave the prompt blank.
For **Describe Branch Changes**, enter the base branch, then an optional head
branch. Leave the head blank to use the checked-out commit. The result opens
in a read-only browser panel, not the host's editor. None of these forms
replace your draft.

**Subagent Limits** changes the workspace's delegation depth and maximum
concurrent children per parent until restart. **Data Masking** applies to the
workspace from the next turn or task. **Notification Style** changes the
host's global notification setting, not the browser's notifications.

Open a custom command or MCP prompt in the browser to fill in its arguments.
Use **Previous field** and **Next field**, or Shift+Tab and Tab, to move
between fields. Enter advances or submits the form from the last field.
Anyone connected can see these values, so do not enter secrets.
Opening these argument forms from the terminal instead pauses sharing.
**Private setup** rows require the terminal for pairing, sandbox policy,
credentials or environment settings. **Not available in the browser** marks
other unsupported workflows, such as the host file picker.

Choose **Model** in the composer or **Models** in **Actions** to search the
host's models. Highlight a model and press Enter to use it for the next turn.
The composer shows the active model. **Actions** also shows its provider and
variant. For models marked **Set up on host**, sign in or configure the model
at the terminal. The browser never opens a sign-in screen.

If a variant picker opens, Esc keeps the new session model. Choose a preset or
open **Stack Variants** to combine presets. Use **Toggle** or Space to change
membership and **Move up** or **Move down** to reorder with touch. On a
keyboard, use Shift+Up or Shift+Down. Enter applies the stack. Esc returns to
the variant picker without applying it.

Use **Switch Agent Model** in **Commands** to set an agent's model for the
session tree. This change takes effect only after you confirm the final step.
A session override still takes precedence. Use **Reset Session Model** to
remove it or **Reset Agent Models** to clear all agent picks for the tree.

On connection, resume or session change, the browser requests the latest
shareable messages. Scroll up or choose **Load earlier messages** to read
older pages without moving the terminal. Choose **Browse terminal** to scroll
the terminal with the arrows beside **Terminal**. **Follow latest** returns to
the end. When only the visible viewport is shared, scrolling past its edge
also scrolls the terminal.

While Angela works, the chat shows the current activity and groups tool calls
with any readable thinking text the model returns. These steps collapse when
the reply starts or the turn ends. Select the summary to review them. Long
messages prioritize the reply and keep only the end of the thinking text
that fits alongside it.

The composer shows usage, cost, elapsed time, todo progress and queued prompts
when available. Its action follows the terminal's Esc key. **Restore queued
prompts to editor** puts them before the current draft without cancelling the
turn. **Stop** asks for confirmation. Choose **Press again to cancel** while
the terminal offers it to confirm. Each press sends one Esc.

The browser shows progress and short outcomes for session loads, side questions,
title generation, queue recovery, commits, branch descriptions and reloads.
Check the terminal for detailed errors, commit subjects and full reload reports.

History uses the same filtered text, attachment names and tool statuses as
the live view. Bash and shell entries show command lines, not their output.
If a hook changed the Bash input, history labels the original command.
The approval panel shows the command after the hook ran.
Anyone with the link can read shareable messages and command arguments from
before pairing. The browser keeps them in memory only and clears them on
pause, disconnect or session change. Reconnecting fetches fresh messages and
does not replay input.

To develop locally, use Go from `go.mod` and Node.js 24. Run these commands in
separate terminals from the repository root. The link-time override replaces
the Pages origin and points the browser link and QR code at the development
server's root for this build only.

```sh
npm --prefix web ci && npm --prefix web run dev
```

```sh
go run -ldflags='-X github.com/NaturalSelect/angela/internal/remote.webOrigin=http://127.0.0.1:5173' .
```

Open `http://127.0.0.1:5173` and pair with that process. To publish, set
**Settings / Pages / Source** to **GitHub Actions**. The Remote client workflow
builds the Go Noise and TLS client as WebAssembly, type-checks TypeScript, bundles
with Vite and tests the static build in Chromium. Pull requests only build and
test. Relevant pushes to `main` or a manual run on `main` publish `web/dist`
without a deployment branch.

### Wire protocol for clients

- Split `ws://host:port/ws#Token` or `wss://host/ws#Token` locally. Decode the
  fragment as an unpadded Base64URL 32-byte pre-shared key. Never send or log the
  fragment. Dial the URL **without** it. Use binary WebSocket messages only.
- Treat the binary messages as a byte stream. Limit each WebSocket message to
  65,537 bytes. Prefix every Noise handshake message and transport record with
  its byte length as an unsigned 16-bit big-endian integer, excluding the prefix.
  Noise messages can span WebSocket messages.
- Use `Noise_XXpsk0_25519_AESGCM_SHA256` with the exact UTF-8 prologue
  `angela-remote/v2 client-initiator tui-responder`. Generate fresh static and
  ephemeral keys on both sides for every connection. The client sends a 48-byte
  handshake message, reads the reply and sends a 64-byte final message. Both
  client payloads are empty. The reply payload is a fresh, self-signed ML-DSA-87
  server certificate in DER format, authenticated by the pairing key.
- Carry the TLS byte stream in ordered Noise transport records with empty
  associated data. The first split cipher sends client data and the second
  sends terminal data. Each record holds 1 to 65,519 plaintext bytes plus a
  16-byte authentication tag. Never reuse cipher state on reconnect.
- Require TLS 1.3 with `SecP384r1MLKEM1024` only, combining P-384 and ML-KEM-1024.
  Disable session tickets. Trust only the leaf received in the Noise handshake
  and verify the server name `angela-remote.invalid`, not the WSS hostname.
  The certificate is valid from one hour before to one hour after issuance.
  The terminal allows five seconds for both handshakes together. Only a client
  that completes both can take control or exchange application data.
- Inside TLS, prefix each UTF-8 JSON object with its byte length as an unsigned
  32-bit big-endian integer, excluding the prefix. Reject empty messages and
  lengths over 8 MiB per input or 4 MiB per event. Do not rely on TLS record
  boundaries. A full queue or protocol error disconnects the client. Reconnect
  for a new snapshot, never replay inputs.
- See `internal/remote/messages.go` for field types. The first event is
  `snapshot` with `seq` and `payload`. Each following event increments `seq`.
  Replace supplied screen, editor and panel sections. An empty panel ID closes
  the panel. Viewport IDs replace the visible order. Upsert supplied items by
  ID and discard items no longer visible. Never infer state by replaying keys.
  On `pause` or a paused snapshot, clear shared state and wait for a fresh
  snapshot. Drafts over 64 KiB also pause sharing.
- `session_title`, `turn`, `details` and `notice` are optional independent
  payload sections. Omission preserves a section. A supplied value replaces
  the whole section. Clear the title with `""`, turn or notice with `{}`, and
  details with `{"open":false}`. Hosts supporting details include that section
  even when closed on a snapshot. Discard previous sections on snapshots,
  session changes, pause and disconnect. A status update alone does not change
  the screen, panel or input target.
- `turn.escape` is `stop`, `confirm` or `restore` when an action is available.
  Do not infer it from the busy flag or run a client-side confirmation timer.
  Toggle details with Ctrl+D. `notice` carries public `text`, `level` and
  `pending` rather than the terminal's raw status messages.
- `payload.activity` is the current activity label, updated independently of
  the screen. Keep the previous label when omitted and clear it on an empty
  string. Assistant items may carry `thinking` alongside `text`, with
  `thinking_seconds` when thinking finishes. Tool items may include a short
  `target`. These fields are optional in both the viewport and history.
- History is optional and independent of the viewport. Only when the screen
  supplies `history_cursor`, send `{"kind":"history","payload":{"history_cursor":"…"}}`
  with that opaque value to subscribe. `payload.history` contains `mode`,
  `cursor`, ordered `ids`, optional `items` and optional `next_cursor`.
  The first `tail` is the recent page. Subsequent `tail` updates refer to the
  same screen cursor. Keep the prefix before the first overlap, replace the
  suffix in ID order and update changed items. Keep the pagination cursor.
  Request `next_cursor` to prepend an `older` page. A missing next cursor
  ends pagination. Match replies to the requested cursor and retry `error`
  only for that cursor. Discard history and outstanding requests on a new
  snapshot, screen cursor change, session change, pause or disconnect.
- The terminal pauses remote control during sandbox configuration. Only the
  local operator can review paths or confirm policy changes.
- Send inputs only after a non-paused snapshot. The limit is 120 messages per
  second, burst 60. Only the local terminal controls dimensions and focus reports.
  Keyboard and mouse payloads accept `ctrl`, `alt`, `shift`, `super`, `meta`,
  `hyper`, `caps_lock`, `num_lock` and `scroll_lock` flags.
- Use `key` for presses and `key_release` for releases. For example, send
  `{"kind":"key","payload":{"key":"tab","shift":true}}` to cycle permission
  mode. Use one printable character or a Bubble Tea key name such as `enter`,
  `esc`, `space`, `pgup` or `f1` through `f63`. Prefix keypad names with `kp`,
  as in `kpenter` or `kp7`. Optional `base_code` and `shifted_code` are Unicode
  code points. Set `repeat` for auto-repeat.
- Command rows with `unavailable_reason` still count for keyboard navigation
  but cannot be activated. Confirm `notifications` and `data-masking` choices
  with the current `request_id` and highlighted `option_id`. A row's `selected`
  flag marks the current setting, not the highlight.
- The `arguments` panel supports side questions, title prompts, branch comparisons,
  subagent limits and browser-initiated custom commands and MCP prompts. It has
  one focused field and `selected: -1`. Bind Enter to the current `request_id`
  without an `option_id`. Changing fields changes the request ID. While `loading`
  is true, the fields are hidden and the panel accepts no input.
  Custom commands and MCP prompts accept up to 64 fields with plain, single-line
  labels up to 512 bytes each. Each input must fit in 4096 bytes.
- The read-only `viewer` panel carries the generated description in `text`.
  Send Esc with its `request_id` to close.
- For permission dialogs, include the current `request_id` and selected
  `option_id` on each `key` press. Omit `option_id` in the denial reason
  field. The terminal ignores these keys if the request or selection changed.
  Wait for the terminal to show the intended option before confirming.
- Supply actual keyboard `text` for shifted symbols or non-default layouts.
  Use `{"kind":"key","payload":{"key":"extended","text":"你好"}}` for a
  multi-character input method commit. Key text is limited to 1 KiB without
  control characters. Plain printable presses infer text unless `no_text` is
  set. Releases never infer text.
- Send `{"kind":"paste","payload":{"text":"hello"}}` for clipboard text,
  including whitespace and line breaks. For an image, replace `text` with `png`
  containing a Base64-encoded PNG. The main editor accepts images when the model
  supports them. Paste content must be nonempty and at most 5 MiB before encoding.
  Ctrl+V, Super+V and Shift+Insert can also carry short `text` as a paste.
  Bare shortcuts never read the host clipboard. Paste events report the public
  state change, not the clipboard payload.
- Mouse kinds are `click`, `release`, `motion` and `wheel`. Use zero-based cell
  coordinates `x`, `y` and `button`: `left`, `middle`, `right`, `backward`,
  `forward`, `button10` or `button11`. Omit the button for unpressed motion or
  an unspecified release. Wheel directions are `up`, `down`, `left` and `right`.

## Configuration

Angela reads `angela.json` and `.angela.json`. Neither is required to get started.

To chat in a different language from the model, set
`options.translation.communication_language` to the language you use, then
start `angela --translate` or `angela run --translate`. The working language
defaults to English. Translation is off by default. When enabled, the
`translate` agent uses the `chore` slot unless you override its model.
See [translation settings](docs/config/README.md#translation) for costs and behavior.

```jsonc
{
  "$schema": "https://raw.githubusercontent.com/NaturalSelect/angela/main/schema.json",
  "providers": {
    "ollama": {
      "type": "ollama",
      "base_url": "http://localhost:11434/v1"
    }
  },
  "mcp": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer $GH_PAT" }
    }
  }
}
```

Angela merges these files in order, with later settings taking precedence:

1. System: `/etc/angela/angela.json` (Unix-like systems only).
2. Global: shared `angela.json`, then private `.angela.json` in the same
   directory (`~/.config/angela` by default, or `$ANGELA_GLOBAL_CONFIG`).
   Both are trusted: selected fields support `$VAR` and `$(cmd)` expansion.
3. Project: `angela.json`, then `.angela.json` from the git worktree root down
   to the working directory (only the working directory outside a repo).
4. Workspace: `<data_directory>/angela.json` (usually `.angela/angela.json`).

Angela updates the highest-priority definition of the full key in the selected
scope and deletes all definitions in that scope on removal. **New global keys
go in shared `angela.json`.** For a private static API key, define
`providers.<id>.api_key` in the global `.angela.json` first. Prefer `$VAR`.

OAuth tokens live only in `.oauth.json` beside the global files. Old inline
credentials are ignored, not migrated. [Remove them and sign in again](./docs/config/README.md#oauth-credentials-and-git);
rotate any exposed secrets. Angela maintains `.gitignore` in that directory
and respects negations, but cannot untrack files already in Git. Inadequate
protection blocks authorization and refresh, not valid tokens or logout.

Run `angela dirs` to see config paths and `angela config validate` to check
loaded files and `.gitignore` protection without changing the ignore rules.

An MCP server can also run in a container. Set `"type": "container"` with an
`image` (and optional `args`, `env`, `volumes`, `network`), or with a
`compose` file and a `service`, and Angela starts it through the Docker or
Podman API socket, with no `docker` or `podman` command needed. See
[docs/config/](./docs/config/) for the fields and the compose subset.

Angela also reads project instructions from `AGENTS.md`, `ANGELA.md`,
`CLAUDE.md`, `GEMINI.md`, `.cursorrules`, and
`.github/copilot-instructions.md` in the working directory (plus `*.local.md`
variants), and `~/.config/angela/ANGELA.md` or `~/.config/AGENTS.md` for
instructions that apply to every project. Change the list with
`options.context_paths` and `options.global_context_paths`.

For the full reference, see [docs/config/](./docs/config/).

## Agents

Angela uses a multi-agent system. The main `coder` agent can delegate to
specialized agents:

| Agent           | Mode     | Purpose                                      |
| --------------- | -------- | -------------------------------------------- |
| `coder`         | primary  | Primary agent with all tools                 |
| `explore`       | subagent | Fast read-only codebase search               |
| `general`       | subagent | Multi-step tasks with inherited tools        |
| `web-fetch`     | subagent | Web search and page fetching                 |
| `plan`          | branch   | Interactive implementation planning          |
| `co-design`     | branch   | Interactive design of a whole solution, section by section |
| `deep-research` | branch   | Root cause analysis and design               |

Sub-agents work independently. Branch agents fork the conversation so you
can talk to them directly, then merge their proposal or abandon the branch.

In interactive sessions, `coder` launches both in the background by default
and can keep working. The result arrives as a notification during the current
turn or starts a new turn if `coder` is idle. With `run_in_background: false`,
`coder` waits for the result instead. Abandoning a foreground branch ends
that turn.

Open **Sub-sessions** in the command palette (<kbd>Ctrl+P</kbd>) to look
inside a running sub-agent or stop it.

Custom agents can be defined in `angela.json` or as markdown files. List the
configured ones with `angela agent list`. See [docs/agents/](./docs/agents/).

> [!WARNING]
> Upgrading? Move any inline provider and model IDs out of the agent's `model`
> object into `slots.<name>`. Reference the slot with `model.slot`, or use
> `"model": { "inherited": true }` to follow the caller. Inline IDs prevent
> the JSON config from loading. Move old agent-level `slot` and `variant`
> fields into `model` too, or Angela skips the entire JSON override, including
> `disabled` and tool restrictions. Markdown rejects both old forms. See
> [Migrating existing agents](./docs/agents/README.md#migrating-existing-agents)
> for before-and-after examples.

## Hooks

> Experimental — no compatibility guarantee; may change or be removed in a
> future release.

Hooks are shell commands that fire before tool execution. Use them to block
dangerous commands, rewrite tool input, inject context, or auto-approve safe
operations.

```jsonc
{
  "hooks": {
    "PreToolUse": [
      { "matcher": "^Bash$", "command": "./hooks/no-rm-rf.sh" }
    ]
  }
}
```

See [docs/hooks/](./docs/hooks/) for the full guide.

## Permissions

Angela asks before running tools. Configure allowed tools and declarative
rules in `angela.json`:

```jsonc
{
  "permissions": {
    "allowed_tools": ["Read", "LS", "Grep"],
    "rules": [
      { "action": "deny", "tool": "read", "pattern": "**/.env", "mode": "path" },
      { "action": "allow", "tool": "Bash", "pattern": "git status*" }
    ],
    "prompt": "ask"
  }
}
```

Rules are evaluated deny, then ask, then allow. `tool` is either an access
category (`read`, `edit`, `execute`, `network`, `mcp`, `list`) or a single
tool name. `mode` says how `pattern` is compared and defaults to `auto`,
which picks by category:

| `mode`   | Compares `pattern` against                                         |
| -------- | ------------------------------------------------------------------ |
| `path`   | A filesystem path, where `*` stops at a separator and `**` crosses it |
| `free`   | Free text, where `*` matches anything                              |
| `domain` | The host of a URL, matching that host and any subdomain            |

`prompt` decides what happens when no rule matches: `ask` (default) or `deny`.

Use `--yolo` to skip ordinary prompts. Model-requested configuration reloads
still require your approval every time. Unattended runs refuse them. Use
`--auto-accept-edits` to auto-approve file edits while still being asked
about everything else; it cannot be combined with `--yolo`. Even in yolo
mode, merging a branch agent's result still asks first. Add `--yolo-merge`
to auto-approve that too.

**Sandboxing is on by default and independent of tool approvals.** Yolo
is off by default. Only system and global files can change these
[startup defaults](docs/config/README.md#startup-defaults). Set `"sandbox": false`
or `"yolo": true` at the top level of your global `angela.json` and restart.
Use `--sandbox=false` or `--yolo=false` to turn either one off for a single
launch. `--auto-accept-edits` also takes precedence over configured yolo.

The sandbox excludes `~/.ssh` and `~/.gnupg` when present at startup, plus
`~/AppData/Roaming/gnupg` on Windows. These exclusions cover the entire
directories, not just private keys. On Linux, exclusions require Bubblewrap
at `/usr/bin/bwrap`. To protect another existing path, add it to your global
config:

```json
{"permissions":{"rules":[{"action":"deny","mode":"path","pattern":"~/.aws/**"}]}}
```

Trusted filesystem `deny` rules for a literal path or a tree ending in `/**`
add sandbox exclusions, as does each `--sandbox-deny` flag. Other globs stay
tool rules. With the sandbox off, permission rules still govern tool calls.
Use an existing file or directory, absolute, workspace-relative or under `~/`.
Exclusions override broader grants but cannot cover the workspace itself,
Angela's executable or required host state such as its config or database.

```bash
angela                             # Sandbox enabled by default
angela --sandbox-deny .env
angela run --sandbox --sandbox-rw /extra/writable --sandbox-ro /extra/readable "..."
angela run --sandbox --sandbox-no-network "..."  # Linux shell children only
```

**Interactive sessions** run the model's file, Bash and Git tools, hooks and
automatic file discovery in a separate worker. The sandbox restricts that
worker, not the parent running the UI, model and session database. When idle,
open `/sandbox` locally to enter, apply changes or exit. Review and confirm
each change (the default is **Cancel**). Angela replaces the worker and
restarts configured MCP servers and language servers. The built-in VS Code
integration stays connected in the main process. Exiting starts a worker
without Angela's sandbox. Your session and approval mode stay the same.
**Host writes persist.**

**Commands you submit with `!` run on the host**, whether you use the terminal
or a paired browser. They use the launch environment plus explicit session
overrides, not project environment settings. Only run scripts you trust.
Angela saves the command and output in session history, where the model can
see them. Approving a model tool call never turns it into a host command.

Busy sessions, pending approvals, jobs and failed checks before teardown
leave the current worker in place. If cleanup or replacement fails after
teardown starts, or the worker dies, worker operations become **unavailable**.
Angela doesn't fall back to unsandboxed execution or replay interrupted
operations. Inspect files and other effects before retrying.

`angela run`, `angela agent create` and `angela acp` use a separate worker
with a fixed policy when sandboxed. In `angela run`, the
host reads `--attach` files and saves the successful final response to
`--output`. Relative output paths start in the directory where you invoked
Angela, not `--cwd`. Neither flag grants the model's tools extra access.

**Windows x64** applies Windows Process Security Environments (PSEC) at
process creation, including each new sandboxed worker. Angela automatically
selects a PSEC 1.1 policy when Windows supports both that version and network
ingress, or a networked 1.0 policy on other PSEC 1.x hosts. Both can grant
access to files and directories. If Windows lacks filesystem deny support,
Angela rejects requests with path exclusions rather than ignoring them.

```powershell
angela.exe run --sandbox --cwd C:\work\app --sandbox-ro C:\sdk --sandbox-rw C:\build "Run the tests"
```

- Workers can write to the workspace, authorized data directory and private
  session temp. Reads also cover the global config directory, executable
  and eligible installed tool directories. Angela does not
  grant the whole drive, user profile, AppData or host temp by default.
  Existing Windows AppContainer permissions can allow other reads.
- Use existing local drive paths for grants. Windows checks writable trees
  for reparse points such as junctions and files with multiple hard links.
  If a package-manager tree fails this check, choose a smaller workspace.
- Both policies allow connections to remote and localhost providers. With
  the 1.0 policy, a browser on the host may not reach a development server
  running inside the sandbox. This does not guarantee that incoming traffic
  is blocked. Private network access is bidirectional and Windows Firewall
  still applies.
  Windows rejects `--sandbox-no-network` and `--sandbox-allow-docker-socket`.
  Container MCP cannot use an engine named pipe or TCP endpoint in this
  sandbox. This is not a general block on local services or IPC.

**Sandboxed ACP** requires a backend that can enter after the editor supplies
its workspace. Windows, unsupported platforms and the Docker/OCI shortcut
reject a sandbox request, including a configured default. Use
`angela acp --sandbox=false` to opt out or, in a Linux container, select
Landlock with `--no-docker-sandbox`.

**Linux and macOS** default to read access to `/` and write access to the
workspace, Angela's data directory and system temp. If temp contains global
config, Angela omits the temp grant. Set `TMPDIR` to a separate directory
before launch if your tools need temporary files.

On all platforms, sandboxed workers cannot write system or global config files.
Angela rejects conflicting write grants, including a workspace containing
these files. Use a narrower workspace or grant. Host settings remain editable.

Only static filesystem rules from system and global `permissions.rules` change
the startup grants and exclusions. Project rules and tool approvals don't
widen the OS policy.

**Linux** sandbox workers require Landlock ABI 3 or later, even in Docker/OCI.
Landlock grants are additive: they cannot exclude a subtree. For exclusions,
Angela requires trusted Bubblewrap at `/usr/bin/bwrap` and private user,
mount, PID and IPC namespaces. It masks denied paths before applying
Landlock. If that setup fails, Angela rejects the request.

**Container sockets can bypass filesystem restrictions.** A Docker or
Podman engine can mount host paths. `--sandbox-allow-docker-socket` grants
all detected Unix sockets for these engines; `/sandbox` lets you select
individual ones. Check for a preselected container MCP socket on entry.
Angela rejects socket grants together with path exclusions. Landlock ABI
below 9 cannot filter pathname Unix socket connections: even if Angela
refuses a container MCP server, other commands may still reach the engine.

`--sandbox-no-network` targets only sandboxed Linux shell child processes.
It doesn't block `!` commands, model requests, MCP, LSP or the Git tool.

**macOS** applies a fresh Seatbelt profile to each sandboxed worker.
Unmanaged detached services can outlive a switch and retain their previous
privileges. macOS rejects `--sandbox-no-network` for shell commands instead of
silently leaving those commands' network access open. macOS enforcement
goes through `sandbox_init(3)`, the same deprecated-but-still-present API
`sandbox-exec(1)` itself is built on; if a future release removes it,
`--sandbox` fails at startup instead of silently skipping the restriction.

When Angela runs inside VS Code's integrated terminal with the GitHub
Copilot Chat extension active, an edit-shaped permission prompt also opens
a native VS Code diff tab with Accept/Reject buttons, alongside the usual
terminal dialog — whichever you answer first settles the request. Pass
`--no-vscode-diff` to always use the terminal dialog only.

In the same setup Angela also tells the model which file is active in that
VS Code window, which lines you have selected, and the last few files you
looked at. The notice goes in front of your message, and only when it differs
from the last one in the conversation. A selection is cut to 50 lines or
2000 characters. It can come from outside the project, even from a file the
sandboxed worker cannot read. VS Code gives no list of open tabs, so the
recent files are the ones you recently worked in.
The TUI header shows the active file while the window is connected. Pass
`--no-vscode-context` or set `options.vscode_context` to `false` to turn it
off.

Inline image previews need a terminal that supports Kitty graphics protocol
Unicode placeholders. Angela auto-detects kitty, Ghostty, and Rio; VS Code's
integrated terminal and WezTerm answer the basic Kitty query but don't render
placeholders correctly. Override the detection with
`--kitty-placeholders`/`--kitty-placeholders=false` (per launch) or
`options.tui.kitty_placeholders` (persistent, in `angela.json`).

The built-in `ImageGenerate`/`ImageEdit` tools follow the same detection by
default, so they stay hidden in terminals without placeholder support. Pass
`--enable-image-tools` or set `options.enable_image_tools` to `true` to use
them in any terminal. Where inline previews are unsupported, Angela shows no
image in the terminal and instead prints the image ID and size; save the
original with the "Export Image" command. Turn the tools off entirely with
`--enable-image-tools=false` or `options.enable_image_tools: false`.

Each `ImageGenerate`/`ImageEdit` result also carries a downscaled preview
image, which Angela does not send to the model by default. The model gets the
text caption instead, with the image ID, so it can still edit the image but
never sees the pixels. Set `options.image_tool_context` to `true` to send the
preview image as well. The terminal preview and "Export Image" work either way.

## Skills

Angela discovers Agent Skills (folders containing a `SKILL.md`) from these
directories:

| Scope   | Directories                                                              |
| ------- | ------------------------------------------------------------------------ |
| Project | `.agents/skills`, `.angela/skills`, `.claude/skills`, `.cursor/skills`   |
| Global  | `~/.config/angela/skills`, `~/.config/agents/skills`, `~/.agents/skills`, `~/.claude/skills` |

Add more with `options.skills_paths` and hide some with
`options.disabled_skills`.

A set of skills ships inside the binary, so Angela can help you configure
itself. Ask it to add a provider, MCP server, LSP, hook, or permission rule
and it loads the matching skill (`angela-config`, `angela-mcp`,
`angela-lsp`, `angela-hooks`, `angela-permissions`, `angela-agents`,
`angela-sandbox`, `angela-sessions`, `angela-shell`, `angela-skills`,
`angela-setup`, `angela-migrate`). General-purpose ones cover `jq`, writing
unit tests, and code walkthroughs. A skill with the same name in your own
skill directories replaces the built-in one.

## Environment Variables

| Variable                              | Effect                                              |
| ------------------------------------- | --------------------------------------------------- |
| `ANGELA_GLOBAL_CONFIG`                | Directory for both global configs and `.oauth.json` |
| `ANGELA_CACHE_DIR`                    | Directory for the provider catalog cache            |
| `ANGELA_SKILLS_DIR`                   | Replace the default global skills directories       |
| `ANGELA_AGENTS_DIR`                   | Replace the default global agent markdown directory |
| `ANGELA_DISABLE_METRICS`              | Same as `options.disable_metrics`                   |
| `ANGELA_DISABLE_PROVIDER_AUTO_UPDATE` | Same as `options.disable_provider_auto_update`      |
| `ANGELA_DISABLE_DEFAULT_PROVIDERS`    | Same as `options.disable_default_providers`         |
| `DO_NOT_TRACK`                        | Turns metrics off when set to a true value          |

## Providers

Angela keeps its provider and model list up to date from
[Catwalk](https://github.com/charmbracelet/catwalk). To stop the automatic
check, set `options.disable_provider_auto_update` or
`ANGELA_DISABLE_PROVIDER_AUTO_UPDATE`. To update by hand:

```bash
angela update-providers                              # from Catwalk
angela update-providers https://example.com/        # from a custom URL
angela update-providers /path/to/providers.json      # from a local file
angela update-providers embedded                     # reset to the bundled list
```

## Local Models

Angela auto-discovers models from Ollama, LM Studio, llama.cpp, and other
local providers:

```jsonc
{
  "providers": {
    "ollama": {
      "type": "ollama",
      "base_url": "http://localhost:11434/v1/"
    }
  }
}
```

## Logging

Logs are stored in `logs/angela.log` inside the data directory, which is
`.angela` in the project by default. Change the data directory with
`options.data_directory` or `--data-dir`.

```bash
angela logs              # last 1000 lines
angela logs --tail 200   # last 200 lines
angela logs --follow     # real-time
```

Enable debug logging with `--debug` or `"options": { "debug": true }`. Debug
logging also records the request and response bodies of every model call, so
the log can hold your prompts and file contents. Treat it as sensitive. See
[docs/config/](./docs/config/) for what is logged and what is redacted.

## Metrics

Angela sends pseudonymous usage metrics to a PostHog server run by Charm at
`data.charm.land`, unless you turn them off. The prompt and response events
record the session ID, provider, model, token counts, and cost, not the text
of your conversation. Every event also carries the operating system, CPU
architecture, `TERM` value, shell name, Angela and Go versions, and an
identifier derived from a hash of your machine ID. Errors and panics are
reported as well. The code that sends them is in
[`internal/event`](./internal/event).

To opt out, set `"options": { "disable_metrics": true }`, export
`ANGELA_DISABLE_METRICS=1`, or export `DO_NOT_TRACK=1`.

## Contributing

For pull requests from forks, the person opening the PR and every commit
author and co-author must sign the [Contributor License Agreement](./CLA.md).
Make sure GitHub links your commits to your account. Read the agreement linked
in the bot's PR comment, then post the exact signing sentence as a new comment
from your own account. You sign once per version, not once per PR. Signatures
are recorded publicly on the `cla-signatures` branch. After fixing an account
association, comment `recheck` to refresh the check.

## License

NaturalSelect's original work in Angela is licensed under **MIT + NO CLAUDE
(MITNC-1.0)**. This source-available license grants MIT-style permissions
except to Anthropic and the other parties defined in the license.

Code inherited from [charmbracelet/crush](https://github.com/charmbracelet/crush)
remains under FSL-1.1-MIT. Existing contributions from other copyright holders
and third-party components retain their original licenses. See
[LICENSE.md](./LICENSE.md) for the full terms and prior MIT notice.

### Planned switch to the GNU GPL

We will switch Angela to the GNU General Public License as soon as the
licenses of all included code permit it. Our earliest target is
**August 13, 2028**. We will use **GPLv3** or **newer**.

Crush [commit `051955a8`](https://github.com/charmbracelet/crush/commit/051955a84c14550254d7929b4f27d01b84b4fdde),
the version Angela forked from, was public on August 13, 2026. Under the
[FSL future license grant](./LICENSE.md#grant-of-future-license), we can use
that version under MIT two years later. Incorporating newer FSL-covered code
could move the date back. This announcement does not change the licenses of
existing releases.
