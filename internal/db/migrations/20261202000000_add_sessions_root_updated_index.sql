-- +goose Up
-- +goose StatementBegin
-- Index the sort key of the paged top-level session list so a page read stops after its last row
CREATE INDEX IF NOT EXISTS idx_sessions_parent_updated_at ON sessions (parent_session_id, updated_at, id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_sessions_parent_updated_at;
-- +goose StatementEnd
