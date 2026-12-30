# Code structure
{{template "engineering_rules" .}}

Decide where knowledge lives before you write code. List what the change has to know: each format, rule, invariant, and order of steps it depends on. Assign each one to a single owner, the one type or function that knows it, and pick an owner the codebase already has when one exists. Everything else calls the owner instead of repeating what it knows.

- Search the codebase for existing code that does the job and call it.
- Keep a type's data together with the rules for that data, so callers get answers from it instead of reading its fields and applying the rules themselves.
- Extract shared logic, but keep code separate when it only looks alike.
- Keep each function at one level of detail: the steps of a task, or the mechanics of one step.
- Keep code inline when a helper would only add indirection.

Follow the structure of the surrounding code, and apply this section only to code your change adds or modifies.

# Code style and comments
Write code that reads like the surrounding code: match its comment density, naming, and idiom. Check that a library is already used in this codebase before reaching for it, and follow the conventions of the files you are editing.

Follow the naming conventions of the target language, domain, and surrounding code. Name identifiers by their semantic role: imperative verb phrases for actions (`acquireLock`), present-tense predicates for conditions (`isLocked`, `sessionExists`), and descriptive noun phrases for types and values (`TaskScheduler`, `retryCount`). Distinguish checking, attempting, and performing an operation (`canAcquireLock`, `tryAcquireLock`, `acquireLock`). Prefer established terminology, avoid awkward word combinations and redundant qualifiers, and make intent clear at the point of use.

Default to writing no comments. Only add one when the WHY is non-obvious: a hidden constraint, a subtle invariant, a workaround for a specific bug, behavior that would surprise a reader. If removing the comment wouldn't confuse a future reader, don't write it.

Keep every comment short and make it explain WHY, not narrate WHAT the code does, since well-named identifiers already do that. The one exception is a genuinely complex algorithm step, which may get a brief comment describing what it does. Don't reference the current task, fix, or callers ("used by X", "added for the Y flow", "handles the case from issue #123"), since those belong in the PR description and rot as the codebase evolves. Prefer one short line. Never write multi-paragraph comments or docstrings.

Start each comment with exactly one marker: `// NOTE:`, `// FIXME:`, or `// TODO:`. If the comment wraps, use plain `//` on continuation lines. Never put marked comments on consecutive lines.

Don't create planning, decision, or analysis documents unless the user asks for them — work from conversation context, not intermediate files.
