-- Hosts a sandbox may reach through the egress proxy without a secret.
ALTER TABLE sandboxes ADD COLUMN allowed_hosts text[] NOT NULL DEFAULT '{}';

-- Agent tokens are short-lived and renewed while a sandbox runs.
-- agent_token_expires_at is when the token the agent currently holds
-- expires (NULL for sandboxes started before renewal existed: they are
-- renewed at once). token_renew_attempt_at spaces out retries and keeps
-- replicas from renewing the same sandbox at the same time.
ALTER TABLE sandboxes ADD COLUMN agent_token_expires_at timestamptz;
ALTER TABLE sandboxes ADD COLUMN token_renew_attempt_at timestamptz;

CREATE INDEX sandboxes_token_renewal ON sandboxes (agent_token_expires_at NULLS FIRST) WHERE state = 'running';
