-- +goose Up
CREATE TABLE session_maskings (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    placeholder TEXT NOT NULL,
    original TEXT NOT NULL,
    PRIMARY KEY (session_id, placeholder),
    UNIQUE (session_id, original)
);

-- +goose Down
DROP TABLE session_maskings;
