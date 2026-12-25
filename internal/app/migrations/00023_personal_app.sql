-- +goose Up
-- personal: a person owns the App, not an organization. org_login then
-- holds the login of that person.
ALTER TABLE github_app ADD COLUMN personal boolean NOT NULL DEFAULT false;
ALTER TABLE users DROP CONSTRAINT users_role_source_check;
ALTER TABLE users ADD CONSTRAINT users_role_source_check CHECK (role_source IN ('grant', 'team', 'default', 'owner'));

-- +goose Down
UPDATE users SET role_source = 'default' WHERE role_source = 'owner';
ALTER TABLE users DROP CONSTRAINT users_role_source_check;
ALTER TABLE users ADD CONSTRAINT users_role_source_check CHECK (role_source IN ('grant', 'team', 'default'));
ALTER TABLE github_app DROP COLUMN personal;
