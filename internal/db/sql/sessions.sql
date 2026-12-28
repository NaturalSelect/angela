-- name: CreateSession :one
INSERT INTO sessions (
    id,
    parent_session_id,
    title,
    message_count,
    prompt_tokens,
    completion_tokens,
    cost,
    agent,
    active_agent,
    summary_message_id,
    updated_at,
    created_at
) VALUES (
    ?,
    ?,
    ?,
    ?,
    ?,
    ?,
    ?,
    ?,
    ?,
    null,
    strftime('%s', 'now'),
    strftime('%s', 'now')
) RETURNING *;

-- name: GetSessionByID :one
SELECT *
FROM sessions
WHERE id = ? LIMIT 1;

-- name: GetLastSession :one
SELECT *
FROM sessions
ORDER BY updated_at DESC
LIMIT 1;

-- name: ListSessions :many
SELECT *
FROM sessions
WHERE parent_session_id is NULL
ORDER BY updated_at DESC, id DESC;

-- name: ListSessionsHead :many
SELECT *
FROM sessions
WHERE parent_session_id IS NULL
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: ListSessionsAfter :many
SELECT *
FROM sessions
WHERE parent_session_id IS NULL
  AND (updated_at < sqlc.arg(after_updated_at)
       OR (updated_at = sqlc.arg(after_updated_at) AND id < sqlc.arg(after_id)))
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: ListSessionSummaries :many
-- NOTE: Split ranges let SQLite seek by ID within the cursor's second.
SELECT id, title, updated_at
FROM sessions AS tied
WHERE tied.parent_session_id IS NULL
  AND tied.updated_at = sqlc.arg(after_updated_at) AND tied.id > sqlc.arg(after_id)
UNION ALL
SELECT id, title, updated_at
FROM sessions AS older
WHERE older.parent_session_id IS NULL AND older.updated_at < sqlc.arg(after_updated_at)
ORDER BY updated_at DESC, id ASC
LIMIT sqlc.arg(lim);

-- name: ListChildSessions :many
SELECT *
FROM sessions
WHERE parent_session_id = ?
ORDER BY created_at ASC, rowid ASC;

-- name: ListSessionActivity :many
SELECT id, parent_session_id, updated_at
FROM sessions;

-- name: UpdateSession :one
UPDATE sessions
SET
    title = sqlc.arg(title),
    title_translation = sqlc.arg(title_translation),
    title_working_language = sqlc.arg(title_working_language),
    prompt_tokens = sqlc.arg(prompt_tokens),
    completion_tokens = sqlc.arg(completion_tokens),
    summary_message_id = sqlc.narg(summary_message_id),
    base_message_id = sqlc.narg(base_message_id),
    cost = sqlc.arg(cost) + translation_cost,
    gen_output_tokens = sqlc.arg(gen_output_tokens),
    gen_duration_ms = sqlc.arg(gen_duration_ms),
    ttft_total_ms = sqlc.arg(ttft_total_ms),
    ttft_step_count = sqlc.arg(ttft_step_count),
    cache_read_tokens = sqlc.arg(cache_read_tokens),
    cache_creation_tokens = sqlc.arg(cache_creation_tokens),
    uncached_input_tokens = sqlc.arg(uncached_input_tokens),
    todos = sqlc.narg(todos)
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: SaveSessionStep :one
UPDATE sessions
SET
    prompt_tokens = ?,
    completion_tokens = ?,
    summary_message_id = COALESCE(?, summary_message_id),
    cost = cost + ?,
    gen_output_tokens = gen_output_tokens + ?,
    gen_duration_ms = gen_duration_ms + ?,
    ttft_total_ms = ttft_total_ms + ?,
    ttft_step_count = ttft_step_count + ?,
    cache_read_tokens = cache_read_tokens + ?,
    cache_creation_tokens = cache_creation_tokens + ?,
    uncached_input_tokens = uncached_input_tokens + ?
WHERE id = ?
RETURNING *;

-- name: UpdateSessionTitleAndUsage :exec
UPDATE sessions
SET
    title = ?,
    title_translation = '',
    title_working_language = '',
    prompt_tokens = prompt_tokens + ?,
    completion_tokens = completion_tokens + ?,
    cost = cost + ?,
    updated_at = strftime('%s', 'now')
WHERE id = ?;


-- name: AddSessionCost :execrows
UPDATE sessions
SET
    cost = cost + ?
WHERE id = ?;


-- name: RecordTranslationCost :one
UPDATE sessions
SET cost = cost + sqlc.arg(delta),
    translation_cost = translation_cost + sqlc.arg(delta)
WHERE id = sqlc.arg(id)
RETURNING parent_session_id;

-- name: AddSessionUsage :execrows
UPDATE sessions
SET
    cost = cost + ?,
    cache_read_tokens = cache_read_tokens + ?,
    cache_creation_tokens = cache_creation_tokens + ?,
    uncached_input_tokens = uncached_input_tokens + ?,
    gen_output_tokens = gen_output_tokens + ?,
    gen_duration_ms = gen_duration_ms + ?
WHERE id = ?;


-- name: UpdateSessionActiveAgent :execrows
UPDATE sessions
SET
    agent = ?,
    active_agent = ?,
    updated_at = strftime('%s', 'now')
WHERE id = ?;


-- name: UpdateSessionTodos :execrows
UPDATE sessions
SET todos = ?
WHERE id = ?;

-- name: ClearSessionSummaryIfMatches :execrows
UPDATE sessions
SET summary_message_id = NULL
WHERE id = ? AND summary_message_id = ?;

-- name: RenameSession :execrows
UPDATE sessions
SET
    title = ?,
    title_translation = ?,
    title_working_language = ?
WHERE id = ?;

-- name: RenameProvisionalSession :execrows
UPDATE sessions
SET title = sqlc.arg(title),
    title_translation = sqlc.arg(title_translation),
    title_working_language = sqlc.arg(title_working_language)
WHERE id = sqlc.arg(id) AND title = sqlc.arg(initial_title) AND title_translation = '';

-- name: SetForkBoundary :execrows
UPDATE sessions
SET base_message_id = sqlc.arg(base_message_id),
    summary_message_id = sqlc.narg(summary_message_id)
WHERE id = sqlc.arg(id);

-- name: DeleteSession :exec
DELETE FROM sessions
WHERE id = ?;
