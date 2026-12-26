-- name: GetMessage :one
SELECT *
FROM messages
WHERE id = ? LIMIT 1;

-- name: ListMessagesBySession :many
SELECT *
FROM messages
WHERE session_id = ?
ORDER BY rowid ASC;

-- name: ListMessagesBySessionSince :many
SELECT *
FROM messages
WHERE messages.session_id = sqlc.arg(session_id)
  AND messages.rowid >= COALESCE(
    (SELECT m.rowid FROM messages m
     WHERE m.id = sqlc.arg(since_id) AND m.session_id = sqlc.arg(session_id)),
    0)
ORDER BY rowid ASC
LIMIT sqlc.arg(lim);

-- name: GetLastMessageIDBySession :one
SELECT id
FROM messages
WHERE session_id = ?
ORDER BY rowid DESC
LIMIT 1;

-- name: ListMessagesBySessionTail :many
SELECT *
FROM messages
WHERE session_id = sqlc.arg(session_id)
ORDER BY rowid DESC
LIMIT sqlc.arg(lim);

-- name: ListMessagesBySessionBefore :many
SELECT *
FROM messages
WHERE messages.session_id = sqlc.arg(session_id)
  AND messages.rowid < (SELECT m.rowid FROM messages m
               WHERE m.id = sqlc.arg(before_id) AND m.session_id = sqlc.arg(session_id))
ORDER BY rowid DESC
LIMIT sqlc.arg(lim);

-- name: GetSessionMessageID :one
SELECT id FROM messages WHERE id = ? AND session_id = ?;

-- name: ListRunText :many
SELECT m.id, m.role, m.translation,
       CAST(COALESCE((
           SELECT json_extract(part.value, '$.data') FROM json_each(m.parts) AS part
           WHERE json_extract(part.value, '$.type') = 'text' LIMIT 1
       ), '') AS TEXT) AS text_part
FROM messages m
WHERE m.session_id = sqlc.arg(session_id)
  AND m.rowid > COALESCE((SELECT a.rowid FROM messages a
      WHERE a.id = sqlc.arg(after_id) AND a.session_id = sqlc.arg(session_id)),
      CASE WHEN sqlc.arg(after_id) = '' THEN 0 ELSE 9223372036854775807 END)
  AND m.rowid <= COALESCE((SELECT b.rowid FROM messages b
      WHERE b.id = sqlc.arg(through_id) AND b.session_id = sqlc.arg(session_id)),
      CASE WHEN sqlc.arg(through_id) = '' THEN 9223372036854775807 ELSE 0 END)
  AND m.role IN ('user', 'assistant') AND m.is_summary_message = 0
  AND (m.role != 'user' OR NOT EXISTS (
      SELECT 1 FROM json_each(m.parts) AS part
      WHERE json_extract(part.value, '$.type') = 'shell_command'))
ORDER BY m.rowid ASC;

-- name: ListTranslationPage :many
SELECT m.*
FROM translation_messages m JOIN messages p ON p.rowid = m.position
WHERE m.session_id = sqlc.arg(session_id)
  AND (m.id = sqlc.arg(summary_id) OR (m.is_summary_message = 0
       AND p.translation_working = sqlc.arg(working_language)
       AND p.translation_communication = sqlc.arg(communication_language)))
  AND m.position >= COALESCE((SELECT s.rowid FROM messages s
      WHERE s.id = sqlc.arg(summary_id) AND s.session_id = sqlc.arg(session_id)), 0)
  AND m.position < COALESCE((SELECT b.rowid FROM messages b
      WHERE b.id = sqlc.arg(before_id) AND b.session_id = sqlc.arg(session_id)),
      CASE WHEN sqlc.arg(before_id) = '' THEN 9223372036854775807 ELSE 0 END)
ORDER BY m.position DESC
LIMIT sqlc.arg(lim);

-- name: ListUserMessagesBySessionBefore :many
SELECT *
FROM messages
WHERE messages.session_id = sqlc.arg(session_id)
  AND messages.role = 'user'
  AND messages.rowid < (SELECT m.rowid FROM messages m
               WHERE m.id = sqlc.arg(before_id) AND m.session_id = sqlc.arg(session_id))
ORDER BY rowid DESC
LIMIT sqlc.arg(lim);

-- name: CreateMessage :one
INSERT INTO messages (
    id,
    session_id,
    role,
    parts,
    model,
    provider,
    agent,
    is_summary_message,
    translation,
    translation_working,
    translation_communication,
    created_at,
    updated_at
) VALUES (
    ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%s', 'now'), strftime('%s', 'now')
)
RETURNING *;

-- name: UpdateMessage :one
UPDATE messages
SET
    parts = sqlc.arg(parts),
    finished_at = sqlc.narg(finished_at),
    translation = CASE WHEN role = 'user'
        THEN COALESCE(sqlc.narg(translation), translation)
        ELSE COALESCE(translation, sqlc.narg(translation)) END,
    translation_working = CASE WHEN (role = 'user' OR translation IS NULL) AND sqlc.narg(translation) IS NOT NULL
        THEN sqlc.arg(translation_working) ELSE translation_working END,
    translation_communication = CASE WHEN (role = 'user' OR translation IS NULL) AND sqlc.narg(translation) IS NOT NULL
        THEN sqlc.arg(translation_communication) ELSE translation_communication END,
    updated_at = strftime('%s', 'now')
WHERE id = sqlc.arg(id)
RETURNING translation;

-- name: SetMessageTranslation :one
UPDATE messages
SET
    translation = ?,
    translation_working = ?,
    translation_communication = ?,
    updated_at = strftime('%s', 'now')
WHERE id = ?
RETURNING *;

-- name: DeleteMessage :exec
DELETE FROM messages
WHERE id = ?;

-- name: DeleteSessionMessages :exec
DELETE FROM messages
WHERE session_id = ?;

-- name: ListUserMessagesBySession :many
SELECT *
FROM messages
WHERE session_id = ? AND role = 'user'
ORDER BY rowid DESC;

-- name: ListAllUserMessages :many
SELECT *
FROM messages
WHERE role = 'user'
ORDER BY rowid DESC;

-- name: GetLastAssistantMessageBySession :one
SELECT *
FROM messages
WHERE session_id = ? AND role = 'assistant' AND is_summary_message = 0
ORDER BY rowid DESC
LIMIT 1;
