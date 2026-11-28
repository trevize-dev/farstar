-- Ports published on a public hostname: https://<label>.<preview domain>.
-- The relay looks a label up here and asks for no token. A label belongs to
-- one port of one sandbox for as long as the sandbox exists; rows of deleted
-- sandboxes are never resolved and are removed with the sandbox row.
CREATE TABLE public_ports (
    label      text PRIMARY KEY,
    tenant_id  text NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    sandbox_id text NOT NULL REFERENCES sandboxes (id) ON DELETE CASCADE,
    port       integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (sandbox_id, port)
);

CREATE INDEX public_ports_tenant ON public_ports (tenant_id, sandbox_id);
