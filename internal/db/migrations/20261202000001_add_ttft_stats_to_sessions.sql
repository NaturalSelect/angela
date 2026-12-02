-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN ttft_total_ms INTEGER NOT NULL DEFAULT 0;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN ttft_step_count INTEGER NOT NULL DEFAULT 0;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN ttft_step_count;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN ttft_total_ms;
-- +goose StatementEnd
