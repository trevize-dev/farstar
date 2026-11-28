/**
 * Per-tenant limits of the hosted deployment (docs/operating.md). Anyone
 * can sign in, and the relay, the egress proxy and the database are shared,
 * so these are far below the server's defaults, which suit a self-hoster
 * with one tenant. An operator raises them for one tenant with
 * `farstar server tenants limits set`.
 *
 * Set on every role: the control plane enforces the counts and the API
 * rate, the relay and the egress proxy enforce the traffic allowances.
 */
export const LIMIT_ENV: Readonly<Record<string, string>> = {
  FARSTAR_LIMIT_RUNNING_SANDBOXES: '5',
  FARSTAR_LIMIT_SANDBOXES_PER_HOUR: '30',
  FARSTAR_LIMIT_SESSIONS: '20',
  FARSTAR_LIMIT_ENVIRONMENTS: '20',
  FARSTAR_LIMIT_SECRETS: '50',
  FARSTAR_LIMIT_SECRET_STORES: '2',
  FARSTAR_LIMIT_CONNECTIONS: '5',
  FARSTAR_LIMIT_API_KEYS: '20',
  FARSTAR_LIMIT_PUBLIC_PORTS: '10',
  FARSTAR_LIMIT_API_REQUESTS_PER_SECOND: '10',
  FARSTAR_LIMIT_API_BURST: '50',
  FARSTAR_LIMIT_RELAY_BYTES_PER_DAY: '5GB',
  FARSTAR_LIMIT_RELAY_BYTES_PER_MONTH: '50GB',
  FARSTAR_LIMIT_EGRESS_BYTES_PER_DAY: '5GB',
  FARSTAR_LIMIT_EGRESS_BYTES_PER_MONTH: '50GB',
}
