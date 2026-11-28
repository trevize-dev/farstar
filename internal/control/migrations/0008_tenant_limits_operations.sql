-- Running a public, multi-tenant server: per-tenant limits, suspension,
-- deletion, shared traffic accounting, a distributed API rate limit and an
-- audit trail. See docs/operating.md.

-- limits holds the tenant's overrides of the server-wide defaults, as
-- {"<limit name>": <value>}; 0 means unlimited, a missing name the default.
-- A suspended tenant (suspended_at set) keeps every row but can use
-- nothing. A tenant with deletion_requested_at set is being deleted by the
-- reconciler; deletion_lease_until keeps two replicas from working on it at
-- once and deletion_error is the last failure, for operators. With
-- deletion_force an operator lets the rows go even when provider deletes
-- keep failing (a provider account that no longer accepts the tenant's
-- credentials).
ALTER TABLE tenants
    ADD COLUMN limits                jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN suspended_at          timestamptz,
    ADD COLUMN suspended_reason      text NOT NULL DEFAULT '',
    ADD COLUMN deletion_requested_at timestamptz,
    ADD COLUMN deletion_lease_until  timestamptz,
    ADD COLUMN deletion_error        text NOT NULL DEFAULT '',
    ADD COLUMN deletion_force        boolean NOT NULL DEFAULT false;

CREATE INDEX tenants_suspended ON tenants (id) WHERE suspended_at IS NOT NULL;
CREATE INDEX tenants_deleting ON tenants (deletion_requested_at) WHERE deletion_requested_at IS NOT NULL;

-- Bytes moved through the relay and the egress proxy, per tenant and UTC
-- day. Every relay and egress replica adds what it measured since its last
-- flush, so the rows are the sum over replicas and survive reconnects. No
-- foreign key: a replica may still flush a few bytes of a tenant that is
-- being deleted; deletion removes the rows itself.
CREATE TABLE tenant_traffic (
    tenant_id text NOT NULL,
    kind      text NOT NULL CHECK (kind IN ('relay', 'egress')),
    day       date NOT NULL,
    bytes     bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, kind, day)
);

-- The API rate limit across control-plane replicas: each replica publishes
-- how many requests of a tenant it admitted (a counter that only grows) and
-- debits what the other replicas admitted from its own token bucket.
CREATE TABLE api_rate_counts (
    tenant_id  text NOT NULL,
    replica    text NOT NULL,
    admitted   bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, replica)
);

CREATE INDEX api_rate_counts_updated ON api_rate_counts (updated_at);

-- Operator and account actions. Never holds a secret, a key or a token.
-- tenant_id is plain text so the trail outlives the tenant.
CREATE TABLE audit_events (
    id        bigserial PRIMARY KEY,
    at        timestamptz NOT NULL DEFAULT now(),
    actor     text NOT NULL,
    action    text NOT NULL,
    tenant_id text NOT NULL DEFAULT '',
    target    text NOT NULL DEFAULT '',
    detail    jsonb NOT NULL DEFAULT '{}'
);

CREATE INDEX audit_events_at ON audit_events (at DESC, id DESC);
CREATE INDEX audit_events_tenant ON audit_events (tenant_id, at DESC);
