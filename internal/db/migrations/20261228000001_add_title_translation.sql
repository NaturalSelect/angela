-- +goose Up
ALTER TABLE sessions ADD COLUMN title_translation TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN title_translation;
