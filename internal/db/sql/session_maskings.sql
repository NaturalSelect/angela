-- name: ListSessionMaskings :many
SELECT * FROM session_maskings WHERE session_id = ?;

-- name: RequestMaskings :many
SELECT * FROM session_maskings
WHERE session_maskings.session_id = sqlc.arg(session_id) AND session_maskings.standalone = FALSE
UNION ALL
SELECT * FROM session_maskings
WHERE session_maskings.session_id = sqlc.arg(session_id) AND session_maskings.standalone = TRUE
  AND original IN (SELECT value FROM json_each(CAST(sqlc.arg(originals) AS TEXT)));

-- name: InsertSessionMasking :execrows
INSERT INTO session_maskings (session_id, placeholder, original, standalone)
VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING;

-- name: GetSessionPlaceholder :one
SELECT placeholder FROM session_maskings WHERE session_id = ? AND original = ?;
