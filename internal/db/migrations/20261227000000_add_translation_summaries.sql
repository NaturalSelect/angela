-- +goose Up
CREATE TABLE translation_summaries (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    owner_summary_id TEXT NOT NULL,
    through_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    working_language TEXT NOT NULL,
    communication_language TEXT NOT NULL,
    context_window INTEGER NOT NULL,
    summary TEXT NOT NULL
);

CREATE VIEW translation_messages AS
SELECT m.id, m.session_id, (m.rowid) AS position, m.role, m.is_summary_message, m.translation,
       CAST(COALESCE((
           SELECT json_extract(part.value, '$.data') FROM json_each(m.parts) AS part
           WHERE json_extract(part.value, '$.type') = 'text' LIMIT 1
       ), '') AS TEXT) AS text_part
FROM messages m
WHERE m.role IN ('user', 'assistant')
  AND (m.is_summary_message = 1 OR m.translation <> '')
  AND (m.role != 'user' OR NOT EXISTS (
      SELECT 1 FROM json_each(m.parts) AS part
      WHERE json_extract(part.value, '$.type') = 'shell_command'));

-- +goose StatementBegin
CREATE TRIGGER invalidate_translation_summary
AFTER UPDATE OF translation ON messages
WHEN NEW.translation IS NOT OLD.translation
BEGIN
    DELETE FROM translation_summaries
    WHERE session_id = NEW.session_id
      AND NEW.rowid > COALESCE((SELECT rowid FROM messages WHERE id = owner_summary_id), 0)
      AND NEW.rowid <= (SELECT rowid FROM messages WHERE id = through_id);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER reset_translation_summary
AFTER UPDATE OF summary_message_id ON sessions
WHEN NEW.summary_message_id IS NOT OLD.summary_message_id
BEGIN
    DELETE FROM translation_summaries WHERE session_id = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER reset_translation_summary;
DROP TRIGGER invalidate_translation_summary;
DROP VIEW translation_messages;
DROP TABLE translation_summaries;
