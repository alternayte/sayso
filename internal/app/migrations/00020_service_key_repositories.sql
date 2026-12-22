-- +goose Up
-- repository_ids limits a service key to a list of repositories, by ID so
-- that a rename keeps the limit. An empty list covers every repository of
-- the install (issue #38).
ALTER TABLE service_keys ADD COLUMN repository_ids uuid[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE service_keys DROP COLUMN repository_ids;
