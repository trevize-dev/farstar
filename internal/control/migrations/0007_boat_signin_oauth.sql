-- Sign in with boat, and provider connections backed by OAuth tokens.

-- Where an API key came from, so keys can be listed and revoked by source.
-- '' is a key made by an operator (CreateTenant, the bootstrap key).
ALTER TABLE api_keys ADD COLUMN label text NOT NULL DEFAULT '';

-- A connection either holds static credentials (the sealed map in
-- connections.credentials) or OAuth tokens (connection_oauth below; the
-- static map then holds only non-secret settings such as api_url).
-- needs_sign_in is set when the provider refused the refresh token: the
-- account has to be signed in again.
ALTER TABLE connections
    ADD COLUMN auth_kind text NOT NULL DEFAULT 'static' CHECK (auth_kind IN ('static', 'oauth')),
    ADD COLUMN needs_sign_in boolean NOT NULL DEFAULT false;

-- The OAuth tokens of a connection. tokens is AES-256-GCM over a JSON
-- object with the access and refresh token, bound to the connection ID.
-- The row is locked (FOR UPDATE) while a refresh runs, so exactly one
-- refresh per connection is in flight across all replicas.
CREATE TABLE connection_oauth (
    connection_id text PRIMARY KEY REFERENCES connections (id) ON DELETE CASCADE,
    tenant_id     text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    tokens        bytea NOT NULL,
    expires_at    timestamptz NOT NULL,
    scopes        text NOT NULL DEFAULT '',
    client_id     text NOT NULL DEFAULT '',
    refreshed_at  timestamptz,
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- The external account a tenant was created for. The account ID is what
-- the identity provider returns over TLS (boat: GET /me user.id), never
-- an e-mail address or anything the caller sends.
CREATE TABLE tenant_identities (
    issuer        text NOT NULL,
    account_id    text NOT NULL,
    tenant_id     text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    display_name  text NOT NULL DEFAULT '',
    connection_id text REFERENCES connections (id) ON DELETE SET NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (issuer, account_id)
);

CREATE INDEX tenant_identities_tenant ON tenant_identities (tenant_id);

-- A sign-in between /auth/boat/start and /auth/boat/callback. state_hash is
-- the SHA-256 of the state Farstar sent to boat; browser_hash that of the
-- cookie set on the browser that started it. verifier is the PKCE verifier
-- towards boat, sealed and bound to the row.
CREATE TABLE auth_pending (
    id                  text PRIMARY KEY,
    state_hash          bytea NOT NULL UNIQUE,
    browser_hash        bytea NOT NULL,
    verifier            bytea NOT NULL,
    caller_redirect_uri text NOT NULL,
    caller_state        text NOT NULL,
    caller_challenge    text NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    expires_at          timestamptz NOT NULL
);

CREATE INDEX auth_pending_expires ON auth_pending (expires_at);

-- A single-use Farstar authorization code handed to the caller after a
-- sign-in. Only its SHA-256 is stored.
CREATE TABLE auth_codes (
    code_hash           bytea PRIMARY KEY,
    tenant_id           text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    display_name        text NOT NULL DEFAULT '',
    caller_redirect_uri text NOT NULL,
    caller_challenge    text NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    expires_at          timestamptz NOT NULL
);

CREATE INDEX auth_codes_expires ON auth_codes (expires_at);
