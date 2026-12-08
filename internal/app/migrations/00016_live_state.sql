-- +goose Up
-- A round exists from the head update on. starts_at is the end of its
-- debounce; waits_for says what the round waits for while it is queued.
ALTER TABLE rounds ADD COLUMN starts_at timestamptz;
ALTER TABLE rounds ADD COLUMN waits_for text NOT NULL DEFAULT '';
-- commits are the commits since the last round, with their cause.
ALTER TABLE rounds ADD COLUMN commits jsonb;
ALTER TABLE rounds DROP CONSTRAINT rounds_status_check;
ALTER TABLE rounds ADD CONSTRAINT rounds_status_check
    CHECK (status IN ('queued', 'running', 'publishing', 'done', 'failed', 'cancelled', 'budget_exceeded', 'skipped'));
-- started_at is the start of the agent run of a reply or fix run.
ALTER TABLE agent_work ADD COLUMN started_at timestamptz;

-- +goose Down
ALTER TABLE agent_work DROP COLUMN started_at;
UPDATE rounds SET status = 'cancelled' WHERE status = 'skipped';
ALTER TABLE rounds DROP CONSTRAINT rounds_status_check;
ALTER TABLE rounds ADD CONSTRAINT rounds_status_check
    CHECK (status IN ('queued', 'running', 'publishing', 'done', 'failed', 'cancelled', 'budget_exceeded'));
ALTER TABLE rounds DROP COLUMN commits;
ALTER TABLE rounds DROP COLUMN waits_for;
ALTER TABLE rounds DROP COLUMN starts_at;
