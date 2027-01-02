# Agents

Angela uses a multi-agent system where the main **coder** agent can delegate
tasks to specialized sub-agents via the `agent` tool.

## Built-in Agents

| ID        | Mode      | Description                                                            |
|-----------|-----------|------------------------------------------------------------------------|
| `coder`   | primary   | Main agent for executing coding tasks. Has access to every tool except the dedicated `Git` tool. |
| `co-design` | branch | Designs a whole solution with you, mechanism by mechanism, and hands back a design document to export and build through plans. No edit, write or shell tools; it reads git history through the read-only `Git` tool. Only forked when you ask. |
| `deep-research` | branch | Settles a question ordinary investigation could not: a stubborn root cause, or a hard-to-reverse design choice. No edit or write tools, plus `Bash`. |
| `explore` | subagent  | Fast codebase explorer. Tools: Glob, Grep, LS, Read, Fetch, Sourcegraph, AngelaInfo, Git (read-only), LSPCallHierarchy, LSPDefinition, LSPSymbols. |
| `general` | subagent  | General-purpose agent for multi-step tasks. Inherits the coder's tools, minus `Todos`. |
| `plan`    | branch    | Turns a request into an ordered implementation plan, agreed with you first. No edit, write or shell tools; it reads git history through the read-only `Git` tool. |
| `web-fetch` | subagent | Fetches and analyzes web pages, or searches the web. Tools: Fetch, WebFetch, WebSearch, MultiSearch, Glob, Grep, Read, Sourcegraph. |

Every sub-agent additionally loses the interactive `Question` tool at run
time, whatever its configuration says — it has no user to ask, only the agent
that dispatched it. Branch agents keep it, because a branch hands the
conversation to you and asking is the point. It also loses the `agent` tool
once its dispatch depth reaches the `options.subagent_depth` budget — 2 by
default, which means a sub-agent one level down can still dispatch one
further sub-agent (`web-fetch` included; dispatching it is just another
`agent` call), but that one cannot delegate again unless the budget is
raised. A branch hop counts against the same budget as a sub-agent hop, so
forking a branch from deep in a dispatch chain leaves it — and anything it
forks in turn — with that much less room to delegate further.
See [Configuring `subagent_depth`](#configuring-subagent_depth)
below.

No agent has the `Question` tool in a non-interactive run (`angela run`).
The built-in `explore`, `plan`, `co-design`, `deep-research` and
`web-fetch` agents get no MCP tools, whatever servers you have connected.
`explore` and `web-fetch` run on the `chore` slot by default. The other
built-in agents you can dispatch default to `main`. Angela also ships
hidden agents that back its own model calls. See [Internal Agents](#internal-agents).

### Agent Modes

- **primary** — Top-level agent that can drive a session. `coder` is the
  built-in primary; custom agents may also declare `mode: primary` and will
  keep that mode — multiple primary agents are supported.
- **subagent** — Only launched via the `agent` tool. Whether it can dispatch
  further sub-agents depends on `options.subagent_depth`; by default the
  budget is 2, so a sub-agent can delegate one further level before running
  out of room. It can only dispatch sub-agents, never branches.
- **branch** — Launched via the `agent` tool like a sub-agent, but instead of
  working on its own it forks the conversation and hands it to you. A branch
  can itself dispatch branches and sub-agents. See
  [Branch Agents](#branch-agents).
- **compact** — Never dispatched via the `agent` tool and never drives a
  session; only used to generate a session summary. An agent picks its own
  by setting `compact_agent`; the built-in `compact` agent is the default.
  See [Custom Compact Agents](#custom-compact-agents-compact_agent).

## Using the `agent` Tool

The `agent` tool accepts these parameters:

```json
{
  "description": "A short (3-5 words) description of the task",
  "prompt": "The detailed task for the agent to perform",
  "subagent_type": "explore"
}
```

- `subagent_type` is required and selects which agent to use.
- `run_in_background` defaults to `true` where [background agents](#background-agents)
  are available. Set it to `false` to wait for the result in the same call.
- The tool description dynamically lists all available sub-agents.
- Sub-agents can dispatch further sub-agents only while their dispatch depth
  is still under the configured `options.subagent_depth` budget.

## Configuring `subagent_depth`

`options.subagent_depth` caps how many levels deep the `agent` tool may
recursively dispatch, counting a branch hop the same as a sub-agent hop: `2`
(the default) lets a primary agent dispatch a sub-agent or branch that may
itself dispatch one further level, `0` disables delegation entirely, and
higher values allow deeper dispatch chains. Raising it multiplies token and
time cost per chain, since each additional level is a full agent turn.

```json
{
  "options": { "subagent_depth": 3 }
}
```

A PreToolUse hook can read the current nesting level from the `depth` field
in its JSON payload or the `ANGELA_AGENT_DEPTH` environment variable — see
[Hooks](../hooks/README.md) (experimental feature).

A negative `subagent_depth` is rejected when the config loads.

### Adjusting limits in the TUI

Open `/subagents` (**Subagent Limits**) from the landing screen or chat.
Edit the nesting depth and maximum concurrent sub-agents. Press Tab to move
between fields, Enter on the last field to apply both, or Esc to cancel.
Changes apply across sessions in this workspace and survive config reloads.
They do not change `angela.json`. Restarting restores the configured depth
and the TUI default of 8 concurrent children per parent.

The maximum must be at least 1. Each parent counts only its direct children,
including foreground and background agents and branches awaiting a decision.
For example, with a maximum of 2, a foreground agent and a background branch
fill the parent's slots. The branch can still launch its own children if depth
allows. This cap does not apply to `angela run` or `angela acp`.

Lowering either limit never stops running work. New launches are refused
while the parent is at or above its maximum. Raising the maximum frees
capacity immediately. If depth prevented a turn from receiving the `Agent`
tool, increasing depth restores it when the next turn's tools are built.

## Background Agents

Sub-agents and branches run in the background by default. The `agent` call
returns a launch receipt so the caller can continue independent work. The
result arrives as a notification during the current turn or starts a new
turn if the caller has already finished.

- **Where it is offered.** In the top-level conversation and inside a branch
  of an interactive session. Sub-agents cannot start background agents, and
  neither can `angela run` or `angela acp`, because nobody would be there to
  receive the result.
- **Foreground calls.** With `run_in_background: false`, or when background
  execution is unavailable, the caller waits and gets the result directly.
- **Limit.** Background agents share the [TUI concurrency limit](#adjusting-limits-in-the-tui)
  with foreground agents. They keep their slot until they finish, not just
  until the launch receipt arrives.
- **Checking and stopping.** An agent that can start background agents also
  gets `AgentStatus` and `AgentStop`, whatever its `allowed_tools` says. You
  can look inside a running one, or stop it, from the **Sub-sessions** entry
  in the command palette.
- **Merging.** A branch cannot merge while a background agent it launched is
  still running, and ending a branch stops the ones it launched.

## Branch Agents

A **branch** agent turns a delegation into a conversation you take part in.
Angela forks the current session so you can talk to the branch directly.
By default the coder can keep working while you do. When you merge or
abandon the branch, the coder gets the proposal or a notice that the branch
ended unmerged. With `run_in_background: false`, the coder's turn waits for
that outcome instead.

Use it for work the model cannot finish alone: a design decision only you
can make, an exploration whose direction you have to steer, a discussion
that has to happen before the task is even well-defined.

Angela ships three branch agents, `plan`, `co-design` and `deep-research`,
and you can configure your own with your own system prompt.

`plan` and `co-design` hold no `Bash`, `JobOutput` or `JobKill`, and none of
the three holds `Edit` or `Write`. Instead they get the read-only `Git` tool
that `explore` uses, so they can run `git log` or `git blame` but nothing
else. Neither can write to your working tree, because no tool in their set
does. `deep-research` also holds `Bash`, `JobOutput` and `JobKill`, because a
root cause usually needs a reproduction. Its document stays the only thing it
is meant to produce, but that is a rule in its prompt, not a structural limit:
a command can still change your working tree. Its commands go through the
normal permission checks, so anything your rules do not already allow asks
first. Yolo skips that prompt, but deny rules still apply. Changing the
sandbox never changes the approval mode, and the OS can still block an
approved command.

### `plan`

The coder forks `plan` before non-trivial work — a new feature, a refactor, a
change with several viable designs, or a request whose scope has to be pinned
down first. You settle the approach together, and `plan` hands back an ordered,
step-by-step plan for the coder to execute.

`plan` has no `Edit`, no `Write` and no `Bash`. It reads, searches, reads git
history, and asks you questions, and the plan is the only thing it can
produce. Merging it only brings the finished plan back into the conversation.

If you want it to run commands too, override it like any other agent.
`allowed_tools` replaces the built-in list instead of adding to it, so write out
the whole list, or `plan` loses `Agent`, `Question` and the LSP tools:

```json
{
  "agents": {
    "plan": {
      "allowed_tools": ["Agent", "Question", "Glob", "Grep", "LS", "Read", "Fetch", "Sourcegraph", "AngelaInfo", "LSPCallHierarchy", "LSPDefinition", "LSPDiagnostics", "LSPReferences", "LSPSymbols", "Git", "Bash", "JobOutput", "JobKill"]
    }
  }
}
```

With `Bash` added back, the guarantee that `plan` cannot write is only the
prompt, and yolo mode approves whatever `Bash` runs, git included, without
distinction.

### `co-design`

`co-design` is for the times you want to understand and shape the design of a
whole solution, not only approve it. It works in four steps:

1. **Align on the requirement.** You settle the problem with the concrete
   cases that show it, what makes it hard, what "solved" looks like, and what
   is out of scope. No solution is proposed yet.
2. **Choose the direction.** If you bring a direction, it verifies that the
   direction fits the code and solves the problem, by tracing a problem case
   through the code and checking it against every challenge. If you bring
   none, or yours does not hold, it proposes two or three directions it has
   verified the same way and recommends one. If no direction can work, it
   tells you the problem has no solution under its constraints, and which
   constraint rules out each direction. You settle the idea the solution
   rests on, in a sentence or two.
3. **Refine the direction into mechanisms.** Step 3 adds no new idea. The
   outline comes from the direction you settled: one section per mechanism
   it rests on, such as a lock protocol or a commit protocol, with the
   boundaries between them. Then it designs each mechanism on its own, in
   dependency order: the part of the direction it realizes and why the
   obvious ways fall short, its core idea, its data structures and rules,
   its flows on the normal and failure paths, what it guarantees, and the
   edge cases it handles or knowingly leaves open. If a mechanism cannot be
   designed without departing from the direction, the direction goes back
   to step 2.
4. **Write the document.** It walks the whole design through the code once
   more, checks that every challenge is met, traces a worked example through
   it, and writes the trade-offs, risks, and follow-up work.

For each mechanism in step 3, you either state your decisions in plain
words, or ask it to draft the section and then accept, change, or reject each
numbered item. It gives each idea the form that makes it checkable: types
for data, tables for rules, sequence diagrams for interactions, and a worked
example with real values. It leaves how the code realizes the design, such
as files, function bodies, names, and tests, to the plans that build it. It
may suggest design of its own, but a suggestion enters the design only after
you accept it. It checks each section against the repository and raises
only the conflicts that change the design.

It hands back a design document: background with the problem and its
challenges, the design by mechanism with a worked example, trade-offs, risks
and preconditions, and follow-up work. A contract at
its end says that any plan or implementation built from it must stop and
tell you before deviating from the design you accepted, and that what the
design leaves unsaid is the plan's to decide. The coder does not implement
the document. The intended flow is co-design, then several plans, then each
plan executed on its own: save the document with the
"Export Report" command, then plan and build one part at a time. Each plan
stays bound by the contract.

Unlike `plan`, which works out the implementation approach for one part,
`co-design` settles the design of the whole solution with you. That is
slower, and it is the point: signing a design does not repay the
understanding you skip. The coder never forks `co-design` on its own. Ask for
it when you want to shape the design yourself.

Like `plan`, `co-design` has `Git` but no `Bash`, `Edit` or `Write`, and can only
delegate to `explore` and `web-fetch`.

### `deep-research`

The coder forks `deep-research` for a question ordinary investigation could not
settle: a bug whose symptoms contradict the code, a fix that failed for reasons
nobody can explain, an intermittent or timing-dependent failure, or an
architectural choice that is hard to reverse. You argue it through together, and
it hands back a conclusion with the evidence behind it.

The split with `plan` is what the question is about. `plan` decides what should
be built; `deep-research` establishes what is already true. Ask for a plan when
you know the problem and need a route through it, and for research when you do
not yet trust your account of the problem.

Unlike `plan` and `co-design`, `deep-research` has `Bash`, and it leans on it
most — a root cause usually cannot be reached by reading alone, and it needs
to reproduce the failure, read the history, or run the one test that separates
two hypotheses. Its commands go through the normal permission checks, so
anything your rules do not already allow asks first, except under yolo mode,
which asks about nothing. It still holds no `Edit` or `Write`: the finding is
its only product, and acting on it is the coder's job.

### Configuring one

Add a branch agent in `angela.json` or as a markdown file in an agent
directory:

```json
{
  "agents": {
    "pairing": {
      "mode": "branch",
      "description": "Work through a problem together before committing to an approach",
      "prompt": "You are exploring a problem with the user. Ask before assuming."
    }
  }
}
```

Angela prepends a short fixed preamble to whatever prompt you write, so the
agent knows it is a branch, that it is talking to you directly, and that
only you can end it. The fork message tells it if the parent can keep
working. Your prompt follows and decides everything else.

### The lifecycle

1. **Fork.** The branch starts with a copy of the conversation up to the
   point of the call, then a message stating the task the coder gave it.
2. **Talk.** You drive it. Everything works as usual — tools, permissions,
   `/` commands.
3. **Merge.** While you talk, the branch drafts a proposal document in
   memory. When the work is settled, it calls the `Merge` tool, which takes
   no arguments and hands that proposal back. Merging always asks for your
   approval, even under an allow-list, because the proposal is what the
   coder will believe. With translation enabled, you can review the original
   immediately. The terminal switches to the translation when it is ready.
   Press `o` to switch back and forth.
   - **Approve** — the branch ends and the coder receives the original
     proposal in a notification, or as the `agent` tool's result for a
     foreground branch.
   - **Deny** — the parent receives nothing. The branch stays open and
     keeps the proposal for revision. With translation enabled, Angela
     translates any reason you give into the branch's working language.
   - Under yolo mode (`--yolo`, or permissions set to skip requests), merge
     still asks for approval by default. Pass `--yolo-merge` at startup or
     use the "Enable Yolo Skip Merge" command to auto-approve merges too.
     Individual agents can also opt out with `"allow_yolo_merge": false` in
     their config, which forces merge to prompt even when `--yolo-merge` is
     on.
4. **Abandon.** Dropping a background branch notifies the parent without
   sending a proposal. Dropping a foreground branch returns an error to the
   waiting `Agent` call and ends the parent's current turn.

### Ending a branch without merging

- **`/abort`** — abandons the branch outright, whether or not a turn is
  running, and returns you to the parent conversation. The command only
  appears while you are inside a branch.
- **Escape** — stops a turn that is running, the same as on any other
  session. It never abandons the branch: once idle, escape does nothing
  branch-specific, so `/abort` is the only way to give one up.

Escape does not walk back out of a branch either, since idle presses do
nothing here — the same as for a finished branch or an ordinary sub-agent
transcript, where pressing up twice at the top of the view goes back
instead. To look at the parent without giving up the branch, use the
session switcher (`Ctrl+S`) — branches are not listed there, so the parent
is the one you pick. The **Go to Parent** command (`/parent`, <kbd>Ctrl+Up</kbd>)
in the command palette takes you there directly.

### Several branches at once

One turn can fork more than one branch, and that is the point when a question
has several answers worth trying: one branch per direction lets you weigh
them side by side instead of in sequence, and you can just as well carry
unrelated questions in parallel.

Each branch is a conversation of its own. You enter one from its `agent` call
in the parent transcript, leave it through the session switcher to pick up
another, and merge or abandon each on its own terms — resolving one does not
touch the rest. Each background branch notifies the coder separately. Only
foreground branches must all be resolved before the coder's turn resumes.

### Limits

- Dispatch runs one way: the top-level conversation can dispatch a branch
  or a sub-agent, a branch can dispatch both again, and a sub-agent can only
  dispatch sub-agents. A sub-agent never sees branch agents in its `agent`
  tool, and asking for one anyway is refused. The reason is that a branch
  hands the conversation to you, and a sub-agent's turn usually runs where a
  forked branch would go unnoticed. A branch forked by a branch continues
  that session's own transcript, and you get a toast plus a desktop
  notification when one is forked from a session you are not currently
  looking at.
- Branches are unavailable in non-interactive runs (`angela run`), where there
  is nobody to hand the conversation to, and under `angela acp`.
- A branch consumes a `subagent_depth` hop exactly like a sub-agent dispatch
  does. Once a session is out of budget, its `agent` tool disappears
  entirely — there is no branch-only fallback — so it can neither dispatch a
  further sub-agent nor fork a branch of its own. With the default budget of
  2, a branch forked by a branch has no room left to delegate; raise
  `options.subagent_depth` to 3 for that.
- The built-in `plan`, `co-design` and `deep-research` branches are limited
  to dispatching `explore` and `web-fetch`, so nested branches only arise from
  custom branch agents.

## Configuration

Agents can be configured through three layers (later layers override earlier ones):

1. **Built-in defaults** — The agents above.
2. **Markdown files** — `*.md` files in agent directories.
3. **JSON config** — The `agents` section in `angela.json`.

### Permission Inheritance

`allowed_tools` and `allowed_mcp` each take one of three forms:

- an explicit scope — an array of tool names, or an object of MCP servers;
- `"all"` — everything available;
- `"inherited"` — whatever `coder` ended up with.

`"inherited"` is the default for any agent that does not state a value,
including custom agents. It is resolved after `coder`, against `coder`'s
**final** set — so narrowing `coder` narrows every inheriting sub-agent with
it. The agent's own `disabled_tools` still applies on top of what it
inherited.

`coder` is the root of that chain and therefore cannot inherit: its
`allowed_tools` and `allowed_mcp` must be `"all"` (the default) or an
explicit scope. An `"inherited"` written there is normalized to `"all"`
with a warning.

```json
{
  "agents": {
    "coder": { "allowed_tools": ["Read", "Grep", "Edit"] },
    "my-reviewer": { "description": "Reviews code" }
  }
}
```

Above, `my-reviewer` says nothing about tools and so gets exactly
`Read`, `Grep`, `Edit`.

### Tools Added Regardless of `allowed_tools`

A few tools are added after the allow-list is applied, so a narrow
`allowed_tools` cannot strand a session:

- `LoadReport` for primary and branch agents, to load the full text of a report
  from earlier in the session.
- `AgentStatus` and `AgentStop` for an agent that has the `agent` tool and can
  start [background agents](#background-agents).
- `Merge`, `ProposalWrite`, `ProposalEdit` and `ProposalRead` for branch
  agents. They are the only way a branch drafts its result and ends.

### Agent Models

Set `agents.<id>.model` in `angela.json` or `model` in a markdown agent's
YAML frontmatter. Both take the same object. To select a specific model,
define its `provider` and `model` under `slots.<name>` in `angela.json` and
reference that slot from the agent. Choose **one** source:

| Source | `model` value | What the agent uses |
|--------|---------------|---------------------|
| Named slot | `{ "slot": "main" }` | The model configured in [slots](../config/README.md#slots). New agents default to `main`. |
| Host | `{ "inherited": true }` | The current model of the session that dispatched the agent or requested the work. |

You can add `variant` to any source or give just `variant` to keep the
existing source. It takes a preset name or a list of names applied in order,
with later presets winning. It replaces the source's presets rather than
adding to them. Use `""` or `[]` to clear them.

```json
{
  "slots": {
    "worker": { "provider": "openai", "model": "gpt-5" }
  },
  "agents": {
    "explore": { "model": { "slot": "chore", "variant": "fast" } },
    "general": { "model": { "slot": "worker" } },
    "reviewer": { "mode": "branch", "model": { "inherited": true } },
    "plan": { "model": { "variant": ["high", "fast"] } }
  }
}
```

#### Following the host

Only `inherited: true` follows the host. If `coder` switches models in a
session, `reviewer` above follows that choice, but `plan` stays on `main`
even though it shares `coder`'s default slot. Resuming an inherited agent
uses the host's current selection, not a snapshot from dispatch time. The
built-in `compact` agent inherits from the session it summarizes by default.

With no host, an inheriting chat agent uses `coder`'s configured selection.
`coder` itself cannot inherit: Angela warns and uses `main`. An unknown chat
slot also falls back to `main` with a warning.

Neither `image` nor `decision` inherits or falls back to a chat model. With
`inherited: true`, `image` uses the default image model (`gpt-image-1` on
`openai`), and `decision` has no model. See [Slots](../config/README.md#slots).

#### Which choice wins?

Angela starts with the configuration layers, then applies **Switch Agent
Model** (one agent across the session tree), then **Switch Model** (the
current session). Both commands can still select a specific model directly.
These choices survive a restart without editing the agent definition. At
each step:

- Setting a source replaces the whole earlier selection, **even for the same
  source**. For example, setting `agents.explore.model` to `{ "slot": "chore" }`
  drops the `fast` override above and uses the slot's own defaults.
- Setting only `variant` replaces just the presets. For example, setting
  `agents.explore.model` to `{ "variant": [] }` keeps `explore` on `chore`
  but clears even the slot's default presets.

#### Migrating existing agents

If an agent's `model` object contains `provider` or `model`, Angela fails to
load the JSON config or skips the markdown file. Move the IDs to a new slot
or reuse a matching one. For the `worker` slot above, use
`"model": { "slot": "worker" }` in JSON or `model: { slot: worker }` in YAML.
Keep any agent-specific `variant` alongside `slot`.

| Before (no longer accepted) | After |
|-----------------------------|-------|
| `{ "slot": "main", "variant": "high" }` | `{ "model": { "slot": "main", "variant": "high" } }` |
| `{ "variant": "fast" }` | `{ "model": { "variant": "fast" } }` |
| `{ "slot": "inherited" }` | `{ "model": { "inherited": true } }` |
| YAML `slot: inherited` | YAML `model: { inherited: true }` |

> [!WARNING]
> Remove both old top-level agent fields, `slot` and `variant`. Either one
> makes Angela ignore the **entire JSON agent entry** with a warning,
> including `disabled` and any tool restrictions. In markdown it rejects the
> file. Run `angela config validate` and check the warnings.

`inherited` is no longer reserved: `model: { slot: inherited }` names a
literal slot, not the host. The format of slot and provider definitions is
unchanged.

Angela automatically migrates session and tree-wide model choices from the
previous storage format, including inheritance and explicitly cleared presets.
You don't need to define slots for those saved choices. Older sessions that
predate the split between session and tree-wide choices keep their agent and
`think` setting but use the configured model.

### Restricting Delegation (`allowed_agents`)

`allowed_agents` narrows which agents an agent may reach through its own
`agent` tool, independently of `allowed_tools`: having the `agent` tool at
all still depends on `allowed_tools` and the `subagent_depth` budget, and
`allowed_agents` only filters which `subagent_type` values are valid once it
does.

- Unset (the default) — every agent that dispatch depth and the caller's
  type would otherwise allow is reachable. A sub-agent never reaches branch
  agents.
- A list of agent IDs — the `agent` tool's description and its dispatch are
  both narrowed to exactly those IDs; asking for anything else is refused
  with the list of what is actually available. An empty list removes the
  `agent` tool entirely, the same as having no dispatchable agents at all.
- The literal `"all"` — explicitly unrestricted, the same as leaving the
  field unset. A higher-priority layer sets this to restore full dispatch
  after a lower-priority layer narrowed it, since an unset field only ever
  keeps whatever a lower layer decided rather than clearing it.

The built-in `plan`, `co-design` and `deep-research` agents all set
`"allowed_agents": ["explore", "web-fetch"]`: a plan or a root-cause finding
is only as trustworthy as the read-only legwork behind it, so none of them can
hand the decision off to `general` or to each other — they can only delegate
the read-only code search `explore` provides and the web lookups `web-fetch`
provides.

```json
{
  "agents": {
    "my-reviewer": {
      "description": "Reviews code for bugs",
      "allowed_agents": ["explore"]
    }
  }
}
```

### Custom Compact Agents (`compact_agent`)

Every agent's session is summarized by a compact-mode agent, either when
context fills up or on an explicit `/compact`. By default that is the
built-in `compact` agent, but an agent can name its own summarizer via
`compact_agent`, pointing at another agent whose `mode` is `compact`.

A `compact`-mode agent is always hidden and stripped of tools, MCP access,
and delegation — regardless of what its own config says — since it exists
only to produce a summary, never to be dispatched or to drive a session.

```json
{
  "agents": {
    "reviewer-compact": {
      "mode": "compact",
      "model": { "slot": "chore" },
      "prompt": "Summarize the review discussion as a checklist of open and resolved issues."
    },
    "reviewer": {
      "mode": "primary",
      "compact_agent": "reviewer-compact"
    }
  }
}
```

An unset, unknown, or non-`compact`-mode `compact_agent` all fall back to
the built-in `compact` agent; an unknown or invalid reference also logs a
warning at startup so the typo doesn't go unnoticed.

#### Prompt cache reuse

The built-in `compact` agent defaults to `"model": { "inherited": true }`.
When the summarizer and the session use the same model, the summary request
is sent as a continuation of the conversation, so the provider can serve most
of it from the prompt cache the conversation already wrote:

- The request carries the session agent's system prompt, tool definitions and
  cache key unchanged. The tools are only advertised and are never run while
  summarizing.
- The compact agent's own prompt is sent as the last user message instead of
  as the system prompt.

If the summarizer uses a different model, it keeps its own system prompt and
no tools, and gives up the cache reuse. In the example above,
`reviewer-compact` uses `chore` even if you switch models in `reviewer`.

### Internal Agents

These agents back Angela's own model calls. They are hidden, so they never
appear in the `agent` tool's dispatch list or in completion, and they have no
tools and no MCP access. You can still override one by ID, for example to give
it a different model or prompt, or set `"hidden": false` to show it.

| ID               | Default model source | What it does                                          |
|------------------|----------------------|-------------------------------------------------------|
| `title`          | `chore` | Names a session from its first prompt. Output is capped at 40 tokens. |
| `translate`      | `chore` | Translates prompts and replies when [translation](../config/README.md#translation) is enabled. Reuses conversation text without a separate session or tools. |
| `compact`        | `inherited: true` | Summarizes a conversation on the model of the agent it summarizes. Mode `compact`; see above. |
| `generate-agent` | `main`  | Writes the definition for `angela agent create`.               |
| `initialize`     | none    | Makes no model call of its own. Its prompt is injected into an ordinary session when you run `/init`. |
| `commit`         | `chore` | Writes the commit message for `angela commit` and `/commit`. Output is capped at 150 tokens. |
| `describe`       | `chore` | Writes the branch description printed by `angela describe` and `/describe`. Output is capped at 1500 tokens. |
| `image`          | `image` | Selects the model the built-in image tools use.                |
| `decision`       | `decision` | Selects the decision model (Gemini or TypeSafe), which answers typed questions rather than chatting. There is no chat fallback if no decision model is configured. Nothing calls it yet. |

Use `append` to keep the built-in `translate` rules. If you replace them,
translate only the `<input>` text in the final `<request>`. Its `speaker`, `source` and
`target` attributes identify the speaker and languages. Previous turns pair a
user-role `<request>` with an assistant-role `<translation>`. Use these pairs
and any `<context>` summary for terminology, not as new requests. The context
can contain the session summary or a saved glossary of older translation pairs.
Angela appends the output format to your prompt. Text translations require a
single `<translation>...</translation>` block. Question forms and Todo fields
use structured JSON.

### JSON Configuration (`angela.json`)

```json
{
  "agents": {
    "explore": {
      "model": { "slot": "chore" },
      "description": "Custom description",
      "prompt": { "action": "append", "content": "Include line numbers in your findings." }
    },
    "my-reviewer": {
      "description": "Reviews code for bugs",
      "mode": "subagent",
      "prompt": "You are a code reviewer..."
    }
  }
}
```

Use `"action": "append"` to add instructions after the existing prompt, separated
by a blank line. This keeps the built-in template, Markdown body, or prompt from
an earlier config file. Multiple appends apply in configuration order.

Use `"action": "replace"` to discard the earlier prompt. A string is shorthand
for `{ "action": "replace", "content": "..." }`. Both forms support Go templates.

An empty replacement, including `"prompt": ""`, clears earlier JSON overrides
and restores the Markdown or built-in prompt. An empty append does nothing.

Setting `"disabled": true` suppresses an agent wherever it was defined —
including the built-in defaults and markdown files — rather than only
overriding one defined in a lower layer. Setting it on `coder` is ignored: the
primary agent cannot be turned off.

A config entry for `sketch`, the former name of `co-design`, is ignored with a
warning. Move its settings to `co-design`.

Agent keys follow the same naming rule as markdown files: lowercase letters
and digits in segments separated by single hyphens. An entry with any other
key is skipped with a warning.

### Markdown Agent Files

Place `*.md` files in any of these directories. Directories are listed in
priority-ascending order: a later directory's file overrides an earlier
directory's file with the same ID.

**Global** (skipped entirely in favor of `$ANGELA_AGENTS_DIR` alone, if set):
- `~/.claude/agents`
- `~/.agents/agents`
- `~/.config/angela/agents`

On Windows, two more follow these and so take priority over them:
`%LOCALAPPDATA%\agents\agents` and `%LOCALAPPDATA%\angela\agents`.

Paths configured via `agent_paths` (in `angela.json`) come next.
They support `~`, `$VAR` expansion, and paths relative to the working
directory, and sit between the global and project-level default directories.

**Project-level** (relative to the working directory, and to the git
worktree root when different; files under the working directory win over
those under the worktree root):
- `.claude/agents/`
- `.agents/agents/`
- `.angela/agents/` (also where `angela agent create` writes)

Each file's name (without `.md`) becomes the agent ID. It must be lowercase
letters and digits in segments separated by single hyphens, such as
`my-reviewer`. A file with any other name is skipped with a warning. Files
support optional YAML frontmatter:

```markdown
---
description: Reviews Go code for concurrency bugs
mode: subagent
model:
  slot: main
  variant: high
temperature: 0.3
---

You are an expert Go concurrency reviewer...
```

The body becomes the agent's system prompt. An agent with no prompt of its own
gets the `general` agent's prompt, or the summarizer prompt if its mode is
`compact`. Frontmatter fields:

| Field           | Type       | Description                      |
|-----------------|------------|----------------------------------|
| `name`          | string     | Display name                     |
| `description`   | string     | What the agent does              |
| `mode`          | string     | `primary`, `subagent`, `branch`, or `compact` (see Agent Modes) |
| `model`         | object     | `slot` or `inherited: true`, with optional `variant`; or just `variant` (see [Agent Models](#agent-models)) |
| `max_tokens`    | integer    | Cap on the agent's output tokens; zero means the model default |
| `temperature`   | float      | Sampling temperature (0-1)       |
| `allowed_tools` | []string, `"all"`, or `"inherited"` | Tool whitelist (see Permission Inheritance) |
| `disabled_tools`| []string   | Tools to remove                  |
| `allowed_mcp`   | object, `"all"`, or `"inherited"` | MCP server access (see Permission Inheritance) |
| `allowed_agents`| []string, or `"all"` | Agent IDs this agent may dispatch (see Restricting Delegation) |
| `compact_agent` | string     | ID of the compact-mode agent that summarizes this agent's sessions (see Custom Compact Agents) |
| `disabled`      | bool       | Disable this agent               |
| `hidden`        | bool       | Keep the agent out of the `agent` tool's dispatch list and UI completion |

`prompt`, `context_paths` and `allow_yolo_merge` are not frontmatter fields. The
body is the prompt, and the other two can only be set in `angela.json`.

Unknown frontmatter fields are a hard error and the file is skipped with a
warning. A typo such as `allowed_tool:` used to be ignored in silence, which
left the agent running with a wider tool set than the file appeared to grant.

Symlinked agent files and symlinked agent directories are skipped. An agent
file supplies a system prompt and a tool whitelist, so following a link would
let anything with write access to a scanned directory feed the model
instructions from outside it.

### Priority Order

When the same agent ID appears in multiple layers:

1. Built-in defaults (lowest priority)
2. Markdown files override built-in fields
3. JSON config overrides both (highest priority)

Omitted fields keep their earlier values. For `model`, see
[Which choice wins?](#which-choice-wins). `allowed_tools`, `disabled_tools`,
`allowed_mcp`, `allowed_agents` and `context_paths` replace the lower layer's
value wholesale instead of adding to it. The `coder` agent cannot be disabled.

## Agent Generation

Generate new agents using the LLM:

```bash
angela agent create "Reviews Go code for concurrency bugs"
```

This runs locally (it needs an already configured provider) and uses
structured output to generate an agent definition, writing it as a markdown
file under `.angela/agents/` (see `config.GeneratedAgentDir`). The generated
identifier must be lowercase alphanumeric segments separated by single
hyphens, and must not collide with an existing agent ID. The description and
system prompt must be non-empty, and the prompt must parse as a Go template.
Any of those failures aborts before anything is written to disk, and the file
is published atomically so a failed write cannot leave a partial agent behind.
The generated agent always has mode `subagent`; edit the file to change that.
The model call is not streamed, so it gives up after two minutes in total and
nothing is written.

## Agent Configuration Fields

| Field           | Type            | Default      | Description                                      |
|-----------------|-----------------|--------------|--------------------------------------------------|
| `id`            | string          | (map key)    | Unique identifier                                |
| `name`          | string          | ""           | Display name                                     |
| `description`   | string          | ""           | What the agent does                               |
| `mode`          | string          | `subagent`   | How the agent can be used                        |
| `model`         | object          | `{ "slot": "main" }` | Model source and/or variant presets (see [Agent Models](#agent-models) for built-in defaults and inheritance). |
| `prompt`        | object or string | inherited   | Replace or append to the system prompt (Go template). A string replaces it. |
| `temperature`   | *float64        | nil          | Sampling temperature override                    |
| `allowed_tools` | array, `"all"`, or `"inherited"` | `"inherited"` | Tool whitelist. `"inherited"` takes the coder's resolved set; `"all"` grants every tool; `[]` denies all tools; an array grants exactly those names. `coder` itself cannot inherit. |
| `disabled_tools`| []string        | nil          | Tools to remove from the allowed set             |
| `allowed_mcp`   | object, `"all"`, or `"inherited"` | `"inherited"` | MCP server access. `{}` denies every MCP tool; a server mapped to `[]` grants all of that server's tools. |
| `allowed_agents`| []string, or `"all"` | nil (unrestricted) | Agent IDs this agent may reach through the `agent` tool. Unset or `"all"` means every dispatchable agent is available; a list — including an empty one — narrows the tool's description and its dispatch to exactly those IDs. |
| `compact_agent` | string          | ""           | ID of the compact-mode agent that summarizes this agent's sessions. Unset, unknown, or non-`compact`-mode IDs fall back to the built-in `compact` agent. |
| `max_tokens`    | *int64          | nil          | Cap on the agent's output tokens; zero means the model default |
| `hidden`        | *bool           | unset        | Keep the agent out of the `agent` tool's dispatch list and UI completion, while leaving it resolvable by ID. `false` shows a built-in hidden agent. |
| `allow_yolo_merge` | *bool        | true         | Whether yolo mode may auto-approve `Merge` for this agent. `false` makes it always prompt. JSON only. |
| `context_paths` | []string        | nil          | Context file paths. JSON only.                   |
| `disabled`      | bool            | unset        | Unset inherits from lower layers; `true` disables the agent; an explicit `false` re-enables it even over a lower layer's `true`. |

## CLI Commands

```bash
# List all configured agents
angela agent list

# Generate a new agent from a description (runs locally)
angela agent create "Reviews Go code for concurrency bugs"

# Use a fixed sandbox policy for this invocation (no interactive switching)
angela agent create --sandbox "Reviews Go code for concurrency bugs"
```
