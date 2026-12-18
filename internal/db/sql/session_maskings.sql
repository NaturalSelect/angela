-- name: ListSessionMaskings :many
SELECT * FROM session_maskings WHERE session_id = ?;

-- name: InsertSessionMasking :execrows
INSERT INTO session_maskings (session_id, placeholder, original)
VALUES (?, ?, ?) ON CONFLICT DO NOTHING;

-- name: GetSessionPlaceholder :one
SELECT placeholder FROM session_maskings WHERE session_id = ? AND original = ?;
