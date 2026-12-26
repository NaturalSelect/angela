-- name: GetTranslationSummary :one
SELECT t.through_id, t.summary, t.working_language, t.communication_language, t.context_window,
       CAST(COALESCE(r.revision, 0) AS INTEGER) AS revision,
       CAST(COALESCE((SELECT m.id FROM messages m WHERE m.session_id = s.id
                      ORDER BY m.rowid DESC LIMIT 1), '') AS TEXT) AS last_message_id
FROM sessions s
LEFT JOIN translation_summaries t ON t.session_id = s.id AND t.owner_summary_id = COALESCE(s.summary_message_id, '')
LEFT JOIN translation_revisions r ON r.session_id = s.id
WHERE s.id = sqlc.arg(session_id) AND COALESCE(s.summary_message_id, '') = CAST(sqlc.arg(owner_summary_id) AS TEXT);

-- name: ListTranslationPrefix :many
SELECT m.*
FROM translation_messages m JOIN messages p ON p.rowid = m.position
WHERE m.session_id = sqlc.arg(session_id) AND m.is_summary_message = 0
  AND p.translation_working = sqlc.arg(working_language)
  AND p.translation_communication = sqlc.arg(communication_language)
  AND m.position > COALESCE((SELECT a.rowid FROM messages a WHERE a.id = sqlc.arg(after_id)),
      CASE WHEN sqlc.arg(after_id) = '' THEN 0 ELSE 9223372036854775807 END)
  AND m.position < COALESCE((SELECT b.rowid FROM messages b WHERE b.id = sqlc.arg(before_id)),
      CASE WHEN sqlc.arg(before_id) = '' THEN 9223372036854775807 ELSE 0 END)
ORDER BY m.position ASC
LIMIT sqlc.arg(lim);

-- name: AdvanceTranslationSummary :execrows
INSERT INTO translation_summaries (
    session_id, owner_summary_id, through_id, working_language, communication_language, context_window, summary
)
SELECT s.id, sqlc.arg(owner_summary_id), last.id, sqlc.arg(working_language),
       sqlc.arg(communication_language), sqlc.arg(context_window), sqlc.arg(summary)
FROM sessions s JOIN messages last ON last.session_id = s.id AND last.id = sqlc.arg(through_id)
WHERE s.id = sqlc.arg(session_id) AND COALESCE(s.summary_message_id, '') = sqlc.arg(owner_summary_id)
  AND COALESCE((SELECT t.through_id FROM translation_summaries t WHERE t.session_id = s.id), '') = sqlc.arg(previous_id)
  AND COALESCE((SELECT revision FROM translation_revisions r WHERE r.session_id = s.id), 0) = CAST(sqlc.arg(revision) AS INTEGER)
  AND last.translation_working = sqlc.arg(working_language)
  AND last.translation_communication = sqlc.arg(communication_language)
  AND (SELECT COUNT(*) FROM translation_messages m JOIN messages p ON p.rowid = m.position
       WHERE m.session_id = s.id AND m.is_summary_message = 0 AND m.position <= last.rowid
         AND p.translation_working = sqlc.arg(working_language)
         AND p.translation_communication = sqlc.arg(communication_language)
         AND m.position > COALESCE((SELECT a.rowid FROM messages a WHERE a.id = sqlc.arg(after_id)), 0)) = CAST(sqlc.arg(pair_count) AS INTEGER)
ON CONFLICT(session_id) DO UPDATE SET
    owner_summary_id = excluded.owner_summary_id,
    through_id = excluded.through_id,
    working_language = excluded.working_language,
    communication_language = excluded.communication_language,
    context_window = excluded.context_window,
    summary = excluded.summary;
