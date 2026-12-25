-- +goose Up
ALTER TABLE sessions ADD COLUMN translation_cost REAL NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE sessions DROP COLUMN translation_cost;
