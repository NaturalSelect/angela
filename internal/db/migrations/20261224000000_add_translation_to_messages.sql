-- +goose Up
ALTER TABLE messages ADD COLUMN translation TEXT;

-- +goose Down
ALTER TABLE messages DROP COLUMN translation;
