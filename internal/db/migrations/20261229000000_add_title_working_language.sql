-- +goose Up
ALTER TABLE sessions ADD COLUMN title_working_language TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN title_working_language;
