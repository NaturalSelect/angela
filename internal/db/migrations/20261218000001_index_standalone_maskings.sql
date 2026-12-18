-- +goose Up
ALTER TABLE session_maskings ADD COLUMN standalone BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX session_maskings_context ON session_maskings(session_id) WHERE standalone = FALSE;

-- +goose Down
DROP INDEX session_maskings_context;
ALTER TABLE session_maskings DROP COLUMN standalone;
