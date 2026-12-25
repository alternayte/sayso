-- +goose Up
-- description is what the program says about the change: the goal and the
-- requirements. The agent reads it as data, as the body of a pull request.
ALTER TABLE early_reviews ADD COLUMN description text NOT NULL DEFAULT '';
-- published_at is the time when GitHub had every part of a posted early
-- review. The reconciler starts the post again while it is NULL.
ALTER TABLE early_reviews ADD COLUMN published_at timestamptz;
UPDATE early_reviews SET published_at = posted_at;
-- answer is the reason and the code lines with which a program contests a
-- finding, and the decision of the next round on it.
ALTER TABLE findings ADD COLUMN answer jsonb;
-- blocked_*: the rule that stopped the round of a head, for the service API.
ALTER TABLE reviews ADD COLUMN blocked_by text NOT NULL DEFAULT '';
ALTER TABLE reviews ADD COLUMN blocked_reason text NOT NULL DEFAULT '';
ALTER TABLE reviews ADD COLUMN blocked_head text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE reviews DROP COLUMN blocked_head;
ALTER TABLE reviews DROP COLUMN blocked_reason;
ALTER TABLE reviews DROP COLUMN blocked_by;
ALTER TABLE findings DROP COLUMN answer;
ALTER TABLE early_reviews DROP COLUMN published_at;
ALTER TABLE early_reviews DROP COLUMN description;
