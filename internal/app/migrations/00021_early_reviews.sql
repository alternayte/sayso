-- +goose Up
-- Early review: a round on a patch that has no pull request yet (issue
-- #40). Its round and ledger live in a review of kind early, with no pull
-- request number, until Sayso posts it on a pull request head with the same
-- merge base and tree.
ALTER TABLE reviews ALTER COLUMN pr_number DROP NOT NULL;
ALTER TABLE reviews ADD COLUMN kind text NOT NULL DEFAULT 'pull' CHECK (kind IN ('pull', 'early'));
ALTER TABLE reviews ADD CONSTRAINT reviews_pull_number CHECK ((kind = 'pull') = (pr_number IS NOT NULL));
-- seq_reserved is the highest finding number that an early review of this
-- pull request took from its counter.
ALTER TABLE reviews ADD COLUMN seq_reserved integer NOT NULL DEFAULT 0;

ALTER TABLE rounds DROP CONSTRAINT rounds_trigger_check;
ALTER TABLE rounds ADD CONSTRAINT rounds_trigger_check
    CHECK (trigger IN ('opened', 'ready', 'push', 'command', 'check_rerequest', 'reconcile', 'base_changed', 'early'));

-- source_id is the finding that an early review copied into its ledger.
ALTER TABLE findings ADD COLUMN source_id uuid REFERENCES findings (id);

CREATE TABLE early_reviews (
    id               uuid PRIMARY KEY,
    repository_id    uuid NOT NULL REFERENCES repositories (id),
    review_id        uuid NOT NULL REFERENCES reviews (id),
    round_id         uuid NOT NULL REFERENCES rounds (id),
    idempotency_key  text NOT NULL UNIQUE,
    request_sha256   text NOT NULL,
    base_sha         text NOT NULL,
    tree_sha         text NOT NULL,
    patch_sha256     text NOT NULL,
    patch_bytes      integer NOT NULL,
    patch_store_id   uuid REFERENCES stores (id),
    patch_key        text,
    title            text NOT NULL,
    run_url          text NOT NULL DEFAULT '',
    previous_id      uuid REFERENCES early_reviews (id),
    pr_number        integer,
    -- pull_review_id is the review of the pull request whose ledger this
    -- early review started from, directly or through previous_id.
    pull_review_id   uuid REFERENCES reviews (id),
    requested_by     text NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    -- claim_*: a pull request head with the same content that waits for
    -- this early review while it runs.
    claim_review_id  uuid REFERENCES reviews (id),
    claim_head_sha   text,
    claim_check_id   bigint,
    posted_review_id uuid REFERENCES reviews (id),
    posted_head_sha  text,
    posted_at        timestamptz
);
CREATE INDEX early_reviews_match ON early_reviews (repository_id, base_sha, tree_sha) WHERE posted_at IS NULL;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM reviews WHERE kind = 'early') THEN
        RAISE EXCEPTION 'early reviews exist; a downgrade would lose their rounds and findings';
    END IF;
END $$;
-- +goose StatementEnd
DROP TABLE early_reviews;
ALTER TABLE findings DROP COLUMN source_id;
ALTER TABLE rounds DROP CONSTRAINT rounds_trigger_check;
ALTER TABLE rounds ADD CONSTRAINT rounds_trigger_check
    CHECK (trigger IN ('opened', 'ready', 'push', 'command', 'check_rerequest', 'reconcile', 'base_changed'));
ALTER TABLE reviews DROP COLUMN seq_reserved;
ALTER TABLE reviews DROP CONSTRAINT reviews_pull_number;
ALTER TABLE reviews DROP COLUMN kind;
ALTER TABLE reviews ALTER COLUMN pr_number SET NOT NULL;
