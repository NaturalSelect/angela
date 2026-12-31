Update the todo list for the current session.

- Use it for several distinct requests or longer work with meaningful milestones. Skip it for conversation and straightforward tasks. Investigating, fixing, and testing a small bug is one task.
- Each call sends the complete list and replaces the previous one.
- Every task needs both `content` (imperative, e.g. "Fix authentication bug") and `active_form` (present continuous, e.g. "Fixing authentication bug").
- Keep exactly one task `in_progress` at a time, and mark it in_progress before you start working on it.
- Mark a task `completed` as soon as it is done. Do not batch completions.
- ONLY mark a task completed when it is fully accomplished. If tests are failing, the implementation is partial, you hit an unresolved error, or you could not find a needed file or dependency, leave it in_progress and add a new task describing what must be resolved.
- Remove tasks that are no longer relevant from the list entirely.
