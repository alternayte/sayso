-- +goose Up
-- The hypotheses of the plan stage of a round, with the outcome of each
-- probe (fast review spec).
ALTER TABLE rounds ADD COLUMN hypotheses jsonb NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE rounds DROP COLUMN hypotheses;
