-- +goose Up
-- Previously deleted replies cannot be detected from the surviving boundary.
DELETE FROM translation_summaries;

-- +goose StatementBegin
CREATE TRIGGER revise_deleted_translation
BEFORE DELETE ON messages
WHEN (OLD.translation <> '' OR OLD.is_summary_message = 1)
  AND EXISTS (SELECT 1 FROM sessions WHERE id = OLD.session_id)
BEGIN
    INSERT INTO translation_revisions (session_id, revision) VALUES (OLD.session_id, 1)
    ON CONFLICT(session_id) DO UPDATE SET revision = revision + 1;

    DELETE FROM translation_summaries
    WHERE session_id = OLD.session_id
      AND OLD.rowid >= COALESCE((SELECT rowid FROM messages WHERE id = owner_summary_id), 0)
      AND OLD.rowid <= (SELECT rowid FROM messages WHERE id = through_id);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER revise_deleted_translation;
