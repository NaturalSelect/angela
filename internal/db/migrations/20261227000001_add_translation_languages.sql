-- +goose Up
ALTER TABLE messages ADD COLUMN translation_working TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN translation_communication TEXT NOT NULL DEFAULT '';

-- Existing translations remain displayable, but neither the pairs nor their
-- derived glossaries have trustworthy language provenance.
DELETE FROM translation_summaries;

-- +goose StatementBegin
CREATE TRIGGER invalidate_translation_languages
AFTER UPDATE OF translation_working, translation_communication ON messages
WHEN NEW.translation IS OLD.translation AND
    (NEW.translation_working IS NOT OLD.translation_working
     OR NEW.translation_communication IS NOT OLD.translation_communication)
BEGIN
    DELETE FROM translation_summaries
    WHERE session_id = NEW.session_id
      AND NEW.rowid > COALESCE((SELECT rowid FROM messages WHERE id = owner_summary_id), 0)
      AND NEW.rowid <= (SELECT rowid FROM messages WHERE id = through_id);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER invalidate_translation_languages;
ALTER TABLE messages DROP COLUMN translation_communication;
ALTER TABLE messages DROP COLUMN translation_working;
