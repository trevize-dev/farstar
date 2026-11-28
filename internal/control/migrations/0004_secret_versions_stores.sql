-- External secret stores: where a referenced secret's value lives. The
-- configuration is not secret (address, mount, auth method); the
-- credentials are sealed. Values read from a store are never written here.
CREATE TABLE secret_stores (
    id                text PRIMARY KEY,
    tenant_id         text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name              text NOT NULL,
    kind              text NOT NULL,
    config            jsonb NOT NULL DEFAULT '{}',
    -- Sealed JSON credentials (see internal/keyring for the format).
    credentials       bytea NOT NULL,
    -- How long a value read from the store is cached in memory; 0 means
    -- the server default.
    cache_ttl_seconds integer NOT NULL DEFAULT 0,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

-- A secret is either inline (value holds the sealed current version) or a
-- reference (store_id set, value empty). Existing rows are inline secrets
-- at version 1.
ALTER TABLE secrets
    ADD COLUMN description      text NOT NULL DEFAULT '',
    -- Optional header rule: the placeholder is only replaced in this one
    -- header, in this form ('bearer', 'basic' or 'raw'). Empty: any header.
    ADD COLUMN header_name      text NOT NULL DEFAULT '',
    ADD COLUMN header_format    text NOT NULL DEFAULT '',
    -- The current version of an inline value. Only increases.
    ADD COLUMN version          integer NOT NULL DEFAULT 1,
    -- The version that was current before the last rotation, scrubbed from
    -- responses during the grace period after rotated_at; 0 when none.
    ADD COLUMN previous_version integer NOT NULL DEFAULT 0,
    ADD COLUMN rotated_at       timestamptz,
    ADD COLUMN store_id         text REFERENCES secret_stores (id),
    ADD COLUMN ref_path         text NOT NULL DEFAULT '',
    ADD COLUMN ref_key          text NOT NULL DEFAULT '',
    -- A pinned version in the store; 0 means the latest.
    ADD COLUMN ref_version      integer NOT NULL DEFAULT 0;

CREATE INDEX secrets_store ON secrets (store_id) WHERE store_id IS NOT NULL;

-- Retained versions of inline values, the current one included. Sealed
-- with the same binding as secrets.value.
CREATE TABLE secret_versions (
    secret_id  text NOT NULL REFERENCES secrets (id) ON DELETE CASCADE,
    tenant_id  text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    version    integer NOT NULL CHECK (version > 0),
    value      bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (secret_id, version)
);

INSERT INTO secret_versions (secret_id, tenant_id, version, value, created_at)
SELECT id, tenant_id, 1, value, updated_at FROM secrets;
