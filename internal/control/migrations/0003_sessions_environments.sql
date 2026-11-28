-- Sessions: named, long-lived units of work in a sandbox. See
-- docs/sessions.md.
CREATE TABLE sessions (
    id                text PRIMARY KEY,
    tenant_id         text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name              text NOT NULL,
    sandbox_id        text NOT NULL REFERENCES sandboxes (id),
    tool              text NOT NULL DEFAULT '',
    tool_config       jsonb NOT NULL DEFAULT '{}',
    repo              text NOT NULL DEFAULT '',
    repo_path         text NOT NULL DEFAULT '',
    host              text NOT NULL DEFAULT '',
    base_branch       text NOT NULL DEFAULT '',
    base_commit       text NOT NULL DEFAULT '',
    directory         text NOT NULL DEFAULT '',
    branch            text NOT NULL DEFAULT '',
    environment       text NOT NULL DEFAULT '',
    -- Stop the sandbox after this much idle time; 0 means never.
    auto_stop_seconds bigint NOT NULL DEFAULT 0,
    -- 'idle' or 'user' while the sandbox is stopped.
    stop_reason       text NOT NULL DEFAULT '',
    ended_at          timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX sessions_name ON sessions (tenant_id, name) WHERE ended_at IS NULL;
CREATE INDEX sessions_tenant_created ON sessions (tenant_id, created_at DESC);
CREATE INDEX sessions_sandbox ON sessions (sandbox_id);
CREATE INDEX sessions_idle ON sessions (sandbox_id) WHERE ended_at IS NULL AND auto_stop_seconds > 0;

-- What the sandbox's agent last reported about activity, written by the idle
-- reconciler. activity_checked_at also spaces out checks across replicas.
ALTER TABLE sandboxes ADD COLUMN last_active_at timestamptz;
ALTER TABLE sandboxes ADD COLUMN activity_busy boolean NOT NULL DEFAULT false;
ALTER TABLE sandboxes ADD COLUMN activity_reasons text[] NOT NULL DEFAULT '{}';
ALTER TABLE sandboxes ADD COLUMN activity_checked_at timestamptz;

-- Environments: a snapshot with a repository's dependencies and tools, and
-- the recipe that produced it. See docs/environments.md.
CREATE TABLE environments (
    id                    text PRIMARY KEY,
    tenant_id             text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name                  text NOT NULL,
    repo                  text NOT NULL DEFAULT '',
    snapshot_id           text NOT NULL REFERENCES snapshots (id),
    connection_id         text NOT NULL REFERENCES connections (id),
    provider              text NOT NULL,
    recipe                text NOT NULL DEFAULT '',
    recipe_path           text NOT NULL DEFAULT '',
    recipe_hash           text NOT NULL DEFAULT '',
    image                 text NOT NULL DEFAULT '',
    base_commit           text NOT NULL DEFAULT '',
    tools                 jsonb NOT NULL DEFAULT '{}',
    ports                 integer[] NOT NULL DEFAULT '{}',
    auto_stop_seconds     bigint NOT NULL DEFAULT 0,
    directory             text NOT NULL DEFAULT '',
    build_seconds         double precision NOT NULL DEFAULT 0,
    built_at              timestamptz NOT NULL DEFAULT now(),
    created_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

CREATE INDEX environments_repo ON environments (tenant_id, repo);
