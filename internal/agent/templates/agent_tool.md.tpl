Launch a new agent to handle complex, multi-step tasks. Each agent type has specific capabilities and tools available to it.

When using the Agent tool, you must specify a subagent_type parameter to select which agent type to use.

## When to use

Reach for this when the task matches an available agent type, when you have independent work to run in parallel, or when answering would mean reading across several files — delegate it and you keep the conclusion, not the file dumps. For a single-fact lookup where you already know the file, symbol, or value, search directly. Once you've delegated a search, don't also run it yourself — wait for the result.

When NOT to use the Agent tool:
- If you want to read a specific file path, use the Read or Glob tool instead, to find the match more quickly
- If you are searching for a specific definition like "func Foo", use the Grep tool instead, to find the match more quickly
- If you are searching for code within a specific file or set of 2-3 files, use the Read tool instead, to find the match more quickly
- If no available agent is a good fit for the task, use other tools directly

## Usage notes

- Always include a short description summarizing what the agent will do.
{{- if .Background}}
- Agents run in the background by default. The call returns a launch receipt and the result arrives later in a notification. A foreground call returns the result directly. Neither is shown to the user — relay what matters in a concise summary.
{{- else}}
- The agent's final message is returned to you as the tool result; it is not shown to the user — relay what matters in a concise summary.
{{- end}}
- Trust but verify: an agent's summary describes what it intended to do, not necessarily what it did. When an agent writes or edits code, check the actual changes before reporting the work as done.
- Each ordinary agent invocation starts with a fresh context and has no memory of prior runs, so the prompt must be self-contained and highly detailed.
{{- if .HasBranch}}
- A branch agent is the exception: it forks with this whole conversation already behind it, so keep its prompt short — state the decision or question, not background it already has.
{{- end}}
- Clearly tell the agent whether you expect it to write code or just to do research (search, file reads, web fetches), since a fresh agent is not aware of the user's intent.
- If an agent's description says it should be used proactively, try your best to use it without the user having to ask for it first.
- Each agent type's model and tool access come from its definition; you cannot override them per call.
- If the user asks you to run agents "in parallel", send a single message with multiple Agent tool use blocks.
- Once you have delegated work to an agent, do not duplicate that work yourself while it runs.
{{- if .Background}}
- **Foreground agents**: before launching, identify what work you can do without the result. If there is none, pass `run_in_background: false` to wait in the foreground.
- **Background agents**: omit `run_in_background` or set it to `true` only when you have independent work to do. If you finish that work before the agent returns, tell the user what is running and end your turn. The notification starts a new turn. Do not sleep, poll, or check progress.
- **Don't race**: after launching a background agent, you know nothing about its results. Never fabricate or predict them in any format — not as prose, summary, or structured output. The completion notification arrives as a system reminder during this turn or in a new one; it is never something you write yourself, and it is not the user speaking. If the user asks before it lands, say the agent is still running — give status, not a guess.
- Use {{.AgentStatusTool}} only to see which background agents are still running, never to wait for one. Use {{.AgentStopTool}} to end an agent the user no longer needs or whose work has been overtaken.
- Ordinary subagents cannot launch background agents of their own.
{{- end}}
{{- if .HasSubagent}}

Available agent types:
{{- range .Agents}}
{{- if not .Branch}}
- {{.ID}}: {{.Description}}
{{- end}}
{{- end}}
{{- end}}
{{- if .HasBranch}}

Branch agents:

These do not work on their own. Calling one forks the current conversation
into a side session and hands control to the user, who talks to it directly.

If you fork a branch to plan a task, **wait for the merged plan** before
starting or delegating any part of that task's implementation, including
scaffolding and tests.
{{- if .Background}}

Branches also run in the background by default. Only work you would do the
same way regardless of the outcome counts as independent. If you have none,
pass `run_in_background: false` to wait for the user in the foreground.

While a branch runs in the background, do not decide the question for the
user or act on an assumed answer. You will be notified when the user merges
the proposal or abandons the branch.
{{- else}}
Calling one suspends this call until the user finishes.
{{- end}}
A foreground call returns the merged proposal. If the user abandons the
branch, the call returns an error and ends your turn. Do not retry.

Use one only when the work genuinely needs the user in the loop: a decision
you cannot make for them, an exploration whose direction only they can set,
or a discussion that has to happen before the task is even well-defined. For
anything you can carry out yourself, use an ordinary agent instead — a
foreground branch stops all your progress until the user comes back to it.

You may fork several at once, and that is the point when the user needs to
compare: one call per direction lets them weigh alternatives on the same
question side by side, or carry several unrelated questions at the same
time. Each branch is its own conversation and comes back with its own
outcome. Only foreground branches hold up your turn, so fork per direction
the user would genuinely want to hold apart, not per thought.
{{- range .Agents}}
{{- if .Branch}}
- {{.ID}}: {{.Description}}
{{- end}}
{{- end}}
{{- end}}
