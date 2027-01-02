---
name: angela-sessions
description: Use when the user wants to manage Angela sessions — listing, viewing, renaming, deleting, exporting, resuming, or forking a session from the CLI; understanding session data (todos, cost, token usage); running Angela headlessly with `angela run`.
---

# Angela Sessions

Angela persists each conversation as a session in a local SQLite database.
Sessions can be managed from the CLI, resumed, or run headlessly for
scripting.

## Session CLI Commands

```bash
angela session list              # or: angela session ls / angela sessions
angela session list --all        # every session, not just the recent ones
angela session show <id>
angela session last
angela session delete <id>
angela session rename <id> "New title"
angela session export <id> [-o, --output file.md]
```

`list`, `show`, `last`, `delete`, and `rename` accept `--json` for
machine-readable output; `export` does not. `export` writes the transcript as
**Markdown**; without `--output` the file is `<title-slug>.md` in the current
directory. `<id>` can be a UUID, a full hash, or a unique hash prefix (an
ambiguous prefix is rejected with the list of matches). `list` shows only
top-level sessions (sub-agent and branch sessions are hidden) and only the 50
most recently updated ones, with a note on stderr when older ones were left
out; pass `--all` to list every session. `--json` always lists every session,
so a script gets the full array without `--all`.

## Regenerating a Title

A session's title is generated automatically from its first prompt. If that
attempt fails the session keeps the placeholder "Untitled Session". In the
TUI, open the command palette and run **Generate Session Title** (alias
`title`) to ask the title model again. It first asks for an optional prompt
that says what the title should focus on or how it should read; leave it empty
for the default title. It replaces the title on success and reports errors
without changing the title. It is not available on read-only sub-agent
transcripts. In an ACP editor, type `/title` followed by the same optional
prompt.

Both title paths can use the first user prompt's images, PDFs, audio, and
video, even without typed text, if the title model supports the format.
Unsupported media is skipped. The title model may use a different provider
from the chat model, and text masking does not redact those files.

## Starting and Resuming Sessions

| Flag | Notes |
|---|---|
| `-s, --session <id>` | Resume a specific session by ID. |
| `-C, --continue` | Resume the most recent session. Mutually exclusive with `--session`. |

```bash
angela --continue                        # resume the last session, interactively
angela run --session abc123 "next step"  # resume a specific session headlessly
```

## Headless Mode (`angela run`)

```bash
angela run "implement the feature described in TICKET-123"
angela run --yolo "run the full test suite and fix failures"
angela run --output result.md "summarize the open TODOs"   # save the final response to a file
angela run --attach report.pdf "Summarize the main findings"
angela run --attach "voice note.wav"
angela run --attach narration.mp3 --attach demo.webm "Compare the audio and video"
```

Repeat `--attach` for local PDFs, audio or video. Use `.wav`, `.mp3`,
`.m4a`, `.ogg` or `.weba` for audio and `.mp4` or `.webm` for video.
Ogg and WebM audio require audio support on Google or a Responses endpoint.
The host reads attachments relative to `--cwd`, even outside the sandbox.
The model receives the contents, not extra access to the source path.
Text is optional. PDFs are sent whole, up to 5 MiB
each. Recordings have a separate default limit of 12 MiB combined per
prompt (`options.max_recording_bytes`). Use a compatible Gemini model
for video. An unsupported attachment fails the run rather than sending only
the text. Attachments stay in session history. Incompatible models see an
omission notice, but another compatible provider may receive the bytes on
replay. Exports and debug logs may contain the files. Text masking does not
redact PDFs or recordings.

The prompt can be given as arguments or piped on stdin. Other flags: `-q,
--quiet` (hide the spinner), `-v, --verbose` (logs on stderr; add `--debug`
for debug level), `-m, --model` (`model` or `provider/model`), `--small-model`.

`--output` names a host file relative to the invocation directory, not
`--cwd`. Only the final response replaces its contents on success. Stdout
still streams the conversation. Failure or cancellation preserves existing
contents, but a newly created file may remain empty.

Key differences from interactive mode:

- Branch agents are refused ("A branch hands the conversation to the user, so
  it needs an interactive session") — the model is told to dispatch a regular
  sub-agent instead.
- The session is marked unattended: a permission prompt that would need an
  answer is refused immediately rather than waiting. Pair `angela run` with
  `--yolo`, `--auto-accept-edits` (edits only), or narrow
  `permissions.rules` allow entries for anything beyond what the permission
  mode already settles.
- A cancelled run exits with an error ("request canceled by user"). A run cut
  off by the output token limit exits with an error ("output was cut off by
  the output token limit...") — raise the model's max tokens and rerun.

## Session Data

A session tracks: title, active agent + model, message count, prompt/
completion token counts, cost, cache read/creation tokens, generation
duration, and a todo list (`content`, `status`, `active_form` — mirrors the
`todos` tool state). `ParentSessionID` links a forked or branch session back
to its origin.

On upgrade, Angela automatically migrates session and tree-wide model
choices from the previous format, including inheritance and cleared presets.
Sessions that predate the split between session and tree-wide choices keep
their active agent and `think` setting but use the configured model.

## Sub-Agent and Branch Sessions

Dispatching a sub-agent or branch creates a nested session with the ID
`<messageID>$$<toolCallID>` (the message and tool call that spawned it) and
`ParentSessionID` set to the dispatching session. `angela session list` hides
these child sessions.

## Other Session-Adjacent Flags

| Flag | Notes |
|---|---|
| `-c, --cwd <dir>` | Working directory for the session. |
| `-D, --data-dir <dir>` | Override the data directory. Unset, it is the nearest `.angela` found walking up from the working directory, else `<cwd>/.angela`. |
| `-y, --yolo` | Auto-approve every prompt. |
| `--auto-accept-edits` | Auto-approve file edits only. Mutually exclusive with `--yolo`. |
| `--yolo-merge` | Under `--yolo`, also auto-approve branch merges (by default, merge still prompts). |

## Other CLI Commands

| Command | Notes |
|---|---|
| `angela commit` | Generates a commit message for the staged diff (`commit` agent, `chore` slot by default) and runs `git commit -s --no-verify`. Fails with "nothing staged to commit" when nothing is staged. |
| `angela describe <base> [head]` | Prints a generated description of what `head` (default: the checked-out commit) changed since it forked from `base`, from `git diff base...head` (`describe` agent, `chore` slot by default). Commits, stages and edits nothing. Writes no title. In VS Code's integrated terminal it opens the description in the editor (a file in the data directory's `viewer` folder) instead of printing it, unless stdout is redirected or `code` fails. Shares the `--max-diff-runes` budget with `angela commit`. The interactive UI has the same thing as the `/describe` palette command, which asks for the base and head and shows the text in a viewer. |
| `angela logs` | Prints the data directory's `logs/angela.log`; `-f, --follow`, `-t, --tail N` (default 1000). |
| `angela stats` | Usage statistics; `--all` aggregates every known project, `--crawl-dir <dir>` scans a directory for projects. |
| `angela vacuum` | Alias `gc`. Runs SQLite `VACUUM` on the project database and deletes saved tool output, fetched pages, MCP media and viewer files under the data directory. Anything modified in the last hour is kept, and sessions, messages and config are never touched unless `--trim-session[=DAYS]` is given (write the number after an equals sign; bare `--trim-session` means 30). That flag also permanently deletes every session, with its subagent and branch sessions, messages and files, that nothing in its tree has used for DAYS days. `--dry-run` only reports, including how many sessions would go. Run it while no other Angela uses the project. |
| `angela projects` | Lists known project directories; `--json`. |
| `angela dirs` | Shows the config directories. |
| `angela pprof <profile>` | Exports a runtime profile of a running angela process over a private local endpoint (no TCP port). Profiles: `goroutine`, `heap`, `allocs`, `threadcreate`, `cpu`, `trace`. `angela pprof list` shows exportable processes; flags `-p, --pid`, `-o, --output` (`-` for stdout), `--format proto\|text\|full` (`full` is goroutine-only), `--seconds` for `cpu`/`trace`. |

## Recipes

### Export a session for sharing or archival

```bash
angela session export abc123 --output session.md
```

### Resume the last session after closing the terminal

```bash
angela --continue
```

### Run a scripted task against a specific session, unattended

```bash
angela run --session abc123 --yolo "apply the suggested refactor"
```

### List sessions as JSON for scripting

```bash
angela session list --json   # every session, never truncated
```

## Troubleshooting

**`angela run` fails or does nothing where a prompt would have appeared** —
the session is unattended, so anything that needs an answer is refused. Add
`--yolo`, `--auto-accept-edits`, or specific `permissions.rules` allow
entries, or check `angela logs` for what was refused.

**`--session` and `--continue` both given** — these are mutually exclusive;
drop one.

**Can't find an older session in `angela session list`** — the list stops at
the 50 most recently updated sessions. Add `--all`, or use `--json`, which
always lists every session.

**Can't find a session created by a sub-agent** — `angela session list`
hides sub-agent and branch sessions. Their IDs have the form
`<messageID>$$<toolCallID>`; in the TUI use the **Sub-sessions** command-palette
entry to open them.
