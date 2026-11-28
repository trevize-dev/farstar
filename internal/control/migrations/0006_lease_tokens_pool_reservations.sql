-- The operation lease names its holder, so a holder that stalled past its
-- lease cannot clear the lease of the one that took over.
ALTER TABLE sandboxes ADD COLUMN lease_token text;

-- A pooled sandbox that a create is checking before it hands it out. It stays
-- unassigned (invisible to the tenant) and other claims skip it until then.
ALTER TABLE sandboxes ADD COLUMN reserved_until timestamptz;
