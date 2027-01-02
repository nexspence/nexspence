-- +goose Up
-- The remote a proxy fetched each stored copy from (#887). A proxy's stored
-- metadata from a previous remote_url must not be served as current, nor be
-- revalidated against the new remote: a 304 there would keep the old remote's
-- content. Nullable without a default, so adding it does not rewrite the
-- table.
ALTER TABLE assets ADD COLUMN source_remote TEXT;

-- The copies stored until now carry no source. Should remote_url change from
-- now on, they count as fetched from the remote_url each proxy has now:
-- recorded once per repository, not on every row, and without the
-- credentials a remote_url may carry in its userinfo. Meanwhile, as copies
-- with no source, they are revalidated without If-Modified-Since once, which
-- repairs any an earlier version kept from an even earlier remote_url.
UPDATE repositories
SET proxy_config = proxy_config || jsonb_build_object('legacy_source_remote',
    regexp_replace(proxy_config->>'remote_url', '^([A-Za-z][A-Za-z0-9+.-]*://)[^/?#]*@', '\1'))
WHERE type = 'proxy' AND jsonb_typeof(proxy_config->'remote_url') = 'string';

-- +goose Down
UPDATE repositories SET proxy_config = proxy_config - 'legacy_source_remote' WHERE proxy_config ? 'legacy_source_remote';
ALTER TABLE assets DROP COLUMN source_remote;
