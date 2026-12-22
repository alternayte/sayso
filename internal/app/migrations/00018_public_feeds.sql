-- +goose Up
-- Public registries go through the package proxy by default, so later
-- rounds restore from the cache (fast review spec). Admins delete a feed to
-- turn it off. Every repository uses them, after its own feeds.
INSERT INTO package_feeds (name, kind, upstream_url, mode, match_urls, cache_max_bytes) VALUES
    ('npmjs', 'npm', 'https://registry.npmjs.org', 'proxy', '{https://registry.npmjs.org}', 2147483648),
    ('go-proxy', 'goproxy', 'https://proxy.golang.org', 'proxy', '{}', 2147483648),
    ('nuget-org', 'nuget', 'https://api.nuget.org', 'proxy', '{https://api.nuget.org}', 2147483648)
ON CONFLICT (name) DO NOTHING;
UPDATE repositories SET feeds = feeds || ARRAY(SELECT f FROM unnest(ARRAY['npmjs', 'go-proxy', 'nuget-org']) f WHERE NOT f = ANY (feeds));
ALTER TABLE repositories ALTER COLUMN feeds SET DEFAULT '{npmjs,go-proxy,nuget-org}';

-- +goose Down
ALTER TABLE repositories ALTER COLUMN feeds SET DEFAULT '{}';
UPDATE repositories SET feeds = array_remove(array_remove(array_remove(feeds, 'npmjs'), 'go-proxy'), 'nuget-org');
DELETE FROM package_feeds WHERE name IN ('npmjs', 'go-proxy', 'nuget-org');
