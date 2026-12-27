-- +goose Up
-- Revisions outlive glossary invalidation. Existing sessions start at zero
-- and need no row until their first translation edit.
CREATE TABLE translation_revisions (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL
);

-- +goose StatementBegin
CREATE TRIGGER revise_translation_history
AFTER UPDATE OF translation, translation_working, translation_communication, parts ON messages
WHEN NEW.translation IS NOT OLD.translation
  OR NEW.translation_working IS NOT OLD.translation_working
  OR NEW.translation_communication IS NOT OLD.translation_communication
  OR ((NEW.translation IS NOT NULL OR NEW.is_summary_message = 1) AND NEW.parts IS NOT OLD.parts)
BEGIN
    INSERT INTO translation_revisions (session_id, revision) VALUES (NEW.session_id, 1)
    ON CONFLICT(session_id) DO UPDATE SET revision = revision + 1;

    -- The existing triggers cover translation and language edits. An edit
    -- to the source text or owner context also invalidates a saved glossary.
    DELETE FROM translation_summaries
    WHERE NEW.parts IS NOT OLD.parts AND session_id = NEW.session_id
      AND NEW.rowid >= COALESCE((SELECT rowid FROM messages WHERE id = owner_summary_id), 0)
      AND NEW.rowid <= (SELECT rowid FROM messages WHERE id = through_id);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER revise_translation_history;
DROP TABLE translation_revisions;
