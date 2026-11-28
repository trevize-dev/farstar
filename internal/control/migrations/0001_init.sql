-- Farstar control-plane schema.
--
-- Every tenant-owned table carries tenant_id and every query filters on it.

CREATE TABLE tenants (
    id         text PRIMARY KEY,
    name       text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Only the SHA-256 of an API key is stored.
CREATE TABLE api_keys (
    id         text PRIMARY KEY,
    tenant_id  text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    key_hash   bytea NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE connections (
    id                text PRIMARY KEY,
    tenant_id         text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name              text NOT NULL,
    provider          text NOT NULL,
    priority          integer NOT NULL DEFAULT 0,
    -- AES-256-GCM over the JSON credential map.
    credentials       bytea NOT NULL,
    -- Circuit breaker. Closed when breaker_opened_at is NULL; open until the
    -- cool-down after breaker_opened_at has passed; half-open after that.
    breaker_failures  integer NOT NULL DEFAULT 0,
    breaker_opened_at timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

CREATE TABLE pools (
    id              text PRIMARY KEY,
    tenant_id       text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name            text NOT NULL,
    connection_id   text NOT NULL REFERENCES connections (id),
    image           text NOT NULL DEFAULT '',
    cpu             double precision NOT NULL DEFAULT 0,
    memory_mb       integer NOT NULL DEFAULT 0,
    disk_gb         integer NOT NULL DEFAULT 0,
    gpu             text NOT NULL DEFAULT '',
    region          text NOT NULL DEFAULT '',
    size            integer NOT NULL,
    max_age_seconds bigint NOT NULL,
    -- Set after a failed warm-up so a broken provider is not hammered.
    next_refill_at  timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

CREATE TABLE sandboxes (
    id                  text PRIMARY KEY,
    tenant_id           text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    state               text NOT NULL CHECK (state IN ('pending', 'provisioning', 'running', 'stopped', 'failed', 'deleted')),
    connection_id       text NOT NULL DEFAULT '',
    provider            text NOT NULL DEFAULT '',
    provider_sandbox_id text NOT NULL DEFAULT '',
    image               text NOT NULL DEFAULT '',
    snapshot_id         text NOT NULL DEFAULT '',
    region              text NOT NULL DEFAULT '',
    cpu                 double precision NOT NULL DEFAULT 0,
    memory_mb           integer NOT NULL DEFAULT 0,
    disk_gb             integer NOT NULL DEFAULT 0,
    gpu                 text NOT NULL DEFAULT '',
    labels              jsonb NOT NULL DEFAULT '{}',
    idempotency_key     text,
    lifetime_seconds    bigint NOT NULL DEFAULT 0,
    auto_stop_seconds   bigint NOT NULL DEFAULT 0,
    pool_id             text REFERENCES pools (id) ON DELETE SET NULL,
    pool_name           text NOT NULL DEFAULT '',
    -- True while a warm-pool sandbox has not been handed out. Unassigned
    -- sandboxes are invisible to the sandbox API.
    unassigned          boolean NOT NULL DEFAULT false,
    claimed_at          timestamptz,
    error               text NOT NULL DEFAULT '',
    error_kind          text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    -- When the sandbox first became RUNNING.
    ready_at            timestamptz,
    expires_at          timestamptz,
    -- Last time the reconciler compared the row with the provider.
    checked_at          timestamptz,
    -- Held by stop, start and snapshot so they do not interleave.
    lease_until         timestamptz
);

CREATE UNIQUE INDEX sandboxes_idempotency ON sandboxes (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX sandboxes_tenant_created ON sandboxes (tenant_id, created_at DESC, id DESC);
CREATE INDEX sandboxes_labels ON sandboxes USING gin (labels);
CREATE INDEX sandboxes_pool_ready ON sandboxes (pool_id, created_at) WHERE unassigned;
CREATE INDEX sandboxes_expiry ON sandboxes (expires_at) WHERE expires_at IS NOT NULL AND state IN ('pending', 'provisioning', 'running', 'stopped');
CREATE INDEX sandboxes_inflight ON sandboxes (created_at) WHERE state IN ('pending', 'provisioning');
CREATE INDEX sandboxes_liveness ON sandboxes (checked_at NULLS FIRST) WHERE state = 'running';

CREATE TABLE placement_attempts (
    sandbox_id    text NOT NULL REFERENCES sandboxes (id) ON DELETE CASCADE,
    seq           integer NOT NULL,
    tenant_id     text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    connection_id text NOT NULL,
    provider      text NOT NULL,
    error         text NOT NULL DEFAULT '',
    error_kind    text NOT NULL DEFAULT '',
    duration_ms   bigint NOT NULL DEFAULT 0,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (sandbox_id, seq)
);

CREATE TABLE snapshots (
    id              text PRIMARY KEY,
    tenant_id       text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name            text NOT NULL,
    sandbox_id      text NOT NULL,
    connection_id   text NOT NULL REFERENCES connections (id),
    provider        text NOT NULL,
    -- The driver's snapshot reference; only valid on connection_id.
    provider_ref    text NOT NULL,
    includes_memory boolean NOT NULL DEFAULT false,
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX snapshots_tenant ON snapshots (tenant_id, created_at DESC);

CREATE TABLE secrets (
    id          text PRIMARY KEY,
    tenant_id   text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name        text NOT NULL,
    -- AES-256-GCM over the secret value.
    value       bytea NOT NULL,
    hosts       text[] NOT NULL,
    env         text NOT NULL DEFAULT '',
    -- What a sandbox holds in place of the value. Stable for the life of
    -- the secret, also when the value is replaced.
    placeholder text NOT NULL UNIQUE,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

-- Which secrets a sandbox may use through the egress proxy.
CREATE TABLE sandbox_secrets (
    sandbox_id text NOT NULL REFERENCES sandboxes (id) ON DELETE CASCADE,
    secret_id  text NOT NULL REFERENCES secrets (id) ON DELETE CASCADE,
    tenant_id  text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    PRIMARY KEY (sandbox_id, secret_id)
);

-- The egress grant of a sandbox created with secrets: its own certificate
-- authority, name-constrained to the hosts of the granted secrets. The
-- sandbox trusts the certificate; the key (AES-256-GCM) is only read by the
-- egress proxy's resolver.
CREATE TABLE sandbox_grants (
    sandbox_id text PRIMARY KEY REFERENCES sandboxes (id) ON DELETE CASCADE,
    tenant_id  text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    ca_cert    text NOT NULL,
    ca_key     bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Append-only. A sandbox accrues sandbox-seconds from each 'started' event
-- to the next 'stopped' or 'deleted' event for the same sandbox.
CREATE TABLE usage_events (
    id            bigserial PRIMARY KEY,
    tenant_id     text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    sandbox_id    text NOT NULL,
    kind          text NOT NULL CHECK (kind IN ('started', 'stopped', 'deleted')),
    at            timestamptz NOT NULL DEFAULT now(),
    connection_id text NOT NULL DEFAULT '',
    provider      text NOT NULL DEFAULT '',
    cpu           double precision NOT NULL DEFAULT 0,
    memory_mb     integer NOT NULL DEFAULT 0
);

CREATE INDEX usage_events_tenant ON usage_events (tenant_id, sandbox_id, at);

-- Provider sandboxes that must be deleted. A row is written in the same
-- transaction that stops tracking the provider sandbox and removed once the
-- provider confirms the delete, so a crash or a failed delete cannot leave an
-- orphan behind.
CREATE TABLE provider_cleanups (
    id                  bigserial PRIMARY KEY,
    tenant_id           text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    connection_id       text NOT NULL REFERENCES connections (id),
    provider_sandbox_id text NOT NULL,
    sandbox_id          text NOT NULL DEFAULT '',
    reason              text NOT NULL DEFAULT '',
    attempts            integer NOT NULL DEFAULT 0,
    next_attempt_at     timestamptz NOT NULL DEFAULT now(),
    last_error          text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (connection_id, provider_sandbox_id)
);

CREATE INDEX provider_cleanups_due ON provider_cleanups (next_attempt_at);
CREATE INDEX provider_cleanups_sandbox ON provider_cleanups (tenant_id, sandbox_id);
