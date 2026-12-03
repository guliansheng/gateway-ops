-- Explicit complete hostnames used for strict channel/account attribution.
-- Values are canonicalized and checked for ownership by the configuration API.
ALTER TABLE channels
    ADD COLUMN IF NOT EXISTS site_aliases jsonb NOT NULL DEFAULT '[]'::jsonb;
