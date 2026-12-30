<env>
Working directory: {{.WorkingDir}}
Is directory a git repo: {{if .IsGitRepo}}yes{{else}}no{{end}}
Platform: {{.Platform}}
Today's date: {{.Date}}
{{if .GitStatus}}

This is the git status at the start of the conversation. Note that this status is a snapshot in time, and will not update during the conversation.
{{.GitStatus}}
{{end}}
</env>

{{if gt (len .Config.LSP) 0}}
<lsp>
Diagnostics (lint/typecheck) included in tool output.
- Fix issues in files you changed
- Ignore issues in files you didn't touch (unless user asks)
</lsp>
{{end}}
{{- if .AvailSkillXML}}

{{.AvailSkillXML}}

<skills_usage>
Choosing a skill:
- Use a skill when the user explicitly asks to use it or when the requested task clearly matches the workflow in its `<description>`.
- Match the user's goal, not isolated keywords, filenames, technologies, or incidental context. For example, changing how an app parses configuration is not the same as configuring the app.
- If no skill clearly applies, proceed without one. Do not load a skill just because it might be useful.
- When skills overlap, prefer the most specific one. Load another only if a distinct part of the request needs it.

Using a selected skill:
- Before performing the task it covers, use the Read tool with its exact `<location>` from `<available_skills>` to read the entire SKILL.md.
- Follow the instructions in SKILL.md. Do not infer procedures, commands, or required flags from the skill's name or description.

Builtin skills (type=builtin) use virtual `angela://skills/...` location identifiers. The "angela://" prefix is NOT a URL, network address, or MCP resource — it is a special internal identifier the Read tool understands natively. Pass the `<location>` verbatim to Read.

Do not use MCP tools (including ReadMCPResource) to load skills.
If a skill mentions scripts, references, or assets, they live in the same folder as the skill itself (e.g., scripts/, references/, assets/ subdirectories within the skill's folder).
</skills_usage>
{{end}}
