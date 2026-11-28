# Operating a multi-tenant server

A Farstar server can serve many tenants: with [sign-in with boat](cloud-auth.md) turned on, anyone with a boat.dev account gets a tenant of their own on first sign-in. Each tenant is one developer; there are no teams and no nested tenants. Sandboxes run in the tenant's own provider account, but the control plane's database, the relay, the egress proxy and the public port hostnames are shared by everyone. This page covers what keeps one tenant from using up what the others need, and the tools an operator has: limits, suspension, deletion, takedowns, and an audit trail.

A self-hosted server with one tenant needs none of this. The defaults are high enough that it never notices them.

## Limits

Every tenant has the same limits, set server-wide with `FARSTAR_LIMIT_*` variables. An operator can override any of them for one tenant (`farstar server tenants limits set`). A value of `0` or `unlimited` turns a limit off, both as a default and as an override.

| Limit | Variable | Default | What it bounds |
|---|---|---|---|
| `running_sandboxes` | `FARSTAR_LIMIT_RUNNING_SANDBOXES` | 100 | Sandboxes that are pending, provisioning or running, warm-pool sandboxes included |
| `sandboxes_per_hour` | `FARSTAR_LIMIT_SANDBOXES_PER_HOUR` | 1000 | Sandboxes created, or claimed from a pool, in the last hour |
| `sessions` | `FARSTAR_LIMIT_SESSIONS` | 500 | Sessions that have not ended |
| `environments` | `FARSTAR_LIMIT_ENVIRONMENTS` | 200 | Environments |
| `secrets` | `FARSTAR_LIMIT_SECRETS` | 1000 | Secrets |
| `secret_stores` | `FARSTAR_LIMIT_SECRET_STORES` | 50 | External secret stores |
| `connections` | `FARSTAR_LIMIT_CONNECTIONS` | 50 | Provider connections created through the API (sign-in reuses its one connection) |
| `api_keys` | `FARSTAR_LIMIT_API_KEYS` | 200 | API keys; sign-in refuses to hand out more |
| `public_ports` | `FARSTAR_LIMIT_PUBLIC_PORTS` | 500 | Published ports of sandboxes that are not deleted |
| `api_requests_per_second` | `FARSTAR_LIMIT_API_REQUESTS_PER_SECOND` | 100 | Sustained API request rate |
| `api_burst` | `FARSTAR_LIMIT_API_BURST` | 1000 | API requests that may arrive at once (the token bucket's size) |
| `relay_bytes_per_day` | `FARSTAR_LIMIT_RELAY_BYTES_PER_DAY` | unlimited | Bytes through the relay per UTC day |
| `relay_bytes_per_month` | `FARSTAR_LIMIT_RELAY_BYTES_PER_MONTH` | 10 TiB | Bytes through the relay per UTC calendar month |
| `egress_bytes_per_day` | `FARSTAR_LIMIT_EGRESS_BYTES_PER_DAY` | unlimited | Bytes through the egress proxy per UTC day |
| `egress_bytes_per_month` | `FARSTAR_LIMIT_EGRESS_BYTES_PER_MONTH` | 10 TiB | Bytes through the egress proxy per UTC calendar month |

Traffic limits take sizes: `500GB`, `2TiB`, `1.5 GiB` (KB, MB, GB and TB are powers of 1000; KiB, MiB, GiB and TiB of 1024), or a plain number of bytes. `farstar server tenants limits defaults` prints the defaults in effect with their variables. Set the same values on every control-plane, relay and egress process: each reads them itself.

Replacing something never counts as a new one: putting a secret, environment or store under a name that exists, or publishing a port that is already public, works at the limit.

### What a tenant sees

A call that would go over a limit fails with `RESOURCE_EXHAUSTED` and a message that names the limit and its value, such as `the running_sandboxes limit of this account (5) is reached: stop or delete a sandbox first`. Sign-in answers `429` with `"error": "limit_exceeded"` when the tenant has as many API keys as it may have. The relay answers `429` with the traffic limit in the message, and the egress proxy refuses a `CONNECT` with `429` and `X-Farstar-Egress-Error: traffic_limit`, or a request inside an open tunnel with `502` and the same code.

### How the limits are enforced

- **Counts** are checked when something is created. For sandboxes the check runs in the insert's transaction under a per-tenant lock, so concurrent creates on any number of replicas cannot go over. The other counts (and starting a stopped sandbox) are checked just before the insert, so concurrent calls of one tenant can go over by the number of calls in flight.
- **The warm pool** counts toward `running_sandboxes`. Claiming a pooled sandbox never fails on that limit, since it adds no sandbox, and the reconciler does not refill a pool past the tenant's limit. Pools of suspended tenants are not refilled.
- **The API rate** is a token bucket per tenant on every control-plane replica. Once a second each replica writes how many requests it admitted per tenant (`api_rate_counts`) and takes what the other replicas admitted out of its own bucket. Under steady load the total stays at the rate; in the first second of a burst each of N replicas may admit a full burst on its own, so the worst case is (N−1) × (burst + rate) requests over, once. When the database cannot be reached, replicas limit on their own. No request waits on the database for this.
- **Traffic** is measured where the bytes flow: the relay counts the streams of each agent tunnel (on the replica that holds the tunnel, so a request forwarded between replicas counts once), and the egress proxy counts each tunnel's bytes both ways. Every replica keeps the counts in memory and adds them to the tenant's row for the day (`tenant_traffic`) every 5 seconds; the totals live in the database, so reconnecting to another replica or restarting does not reset them. A tenant's status is cached for 5 seconds. A tenant can therefore go over by what all replicas carry for it in about 10 seconds. Once over, new relay requests and egress requests are refused, and the relay cuts the port streams (previews, public ports, port forwards) it holds for the tenant within 5 seconds; a running terminal or command stream is not cut. What the control plane needs to manage a sandbox (agent status, info, activity and token renewal) keeps working. If the database cannot be read, the relay keeps serving: it uses the last status it knew, and lets through a tenant it never saw, as it did before limits existed.

### Suggested values for a public server

The defaults are for a server you run for yourself. For a server open to anyone with a boat account, start from something like this and raise it for tenants you know:

```
FARSTAR_LIMIT_RUNNING_SANDBOXES=5
FARSTAR_LIMIT_SANDBOXES_PER_HOUR=30
FARSTAR_LIMIT_SESSIONS=20
FARSTAR_LIMIT_ENVIRONMENTS=20
FARSTAR_LIMIT_SECRETS=50
FARSTAR_LIMIT_SECRET_STORES=2
FARSTAR_LIMIT_CONNECTIONS=5
FARSTAR_LIMIT_API_KEYS=20
FARSTAR_LIMIT_PUBLIC_PORTS=10
FARSTAR_LIMIT_API_REQUESTS_PER_SECOND=10
FARSTAR_LIMIT_API_BURST=50
FARSTAR_LIMIT_RELAY_BYTES_PER_DAY=5GB
FARSTAR_LIMIT_RELAY_BYTES_PER_MONTH=50GB
FARSTAR_LIMIT_EGRESS_BYTES_PER_DAY=5GB
FARSTAR_LIMIT_EGRESS_BYTES_PER_MONTH=50GB
```

## Client addresses behind a proxy

The sign-in endpoints allow each client address 30 requests a minute, and the audit trail records the address of sign-ins and key changes. Behind a load balancer the address the server sees is the balancer's, so every client shares one allowance. Tell the control plane which header the balancer puts the client's address in:

| Variable | Meaning |
|---|---|
| `FARSTAR_TRUSTED_PROXY_HEADER` | The header, such as `Fly-Client-IP` on Fly.io, `CF-Connecting-IP` behind Cloudflare, or `X-Forwarded-For`. Unset (the default): the socket address is used and no header is trusted |
| `FARSTAR_TRUSTED_PROXY_HOPS` | For `X-Forwarded-For` only: how many proxies in front of the control plane append to it (default 1). The client is the entry that many places from the right; entries further left were written by the client and are ignored |

A header other than `X-Forwarded-For` must hold exactly one address. When it is missing, sent twice or not an address, the socket address is used. Only set this when every request reaches the control plane through that proxy: anyone who can reach the control plane directly can send the header with any address.

## Operator commands

The operator commands are `farstar server` subcommands, like `farstar server rekey`. They read `FARSTAR_DATABASE_URL` and the `FARSTAR_LIMIT_*` variables and talk to the database directly; there is no operator API. Work that needs a provider (stopping or deleting sandboxes) is recorded in the database and carried out by the running control planes within seconds, so at least one control plane must be running for it to happen. Every command that changes something is recorded in the audit trail, with `--actor <name>` as the operator (the login name by default).

A tenant is named by its ID, its name, or its sign-in identity (`boat:<account ID>`, or the account ID alone).

```
farstar server tenants list
farstar server tenants show <tenant>
farstar server tenants limits set <tenant> running_sandboxes=10 relay_bytes_per_month=200GB
farstar server tenants limits clear <tenant> [<limit>...]
farstar server tenants limits defaults
farstar server tenants suspend <tenant> --reason "abuse report 1234"
farstar server tenants unsuspend <tenant>
farstar server tenants delete <tenant> [--yes] [--force] [--no-wait]
farstar server takedown port <label | hostname | URL> [--reason "..."]
farstar server takedown sandbox <sandbox ID | public port hostname | preview hostname> [--reason "..."]
farstar server audit [--tenant <tenant>] [--since 24h] [--limit 100]
```

`list` shows every tenant with its identity, state, creation date, counts, sandbox hours of the last 30 days and this month's traffic. `show` adds each limit with what is used, the value in effect and whether it is the default or an override, the pending provider deletes, and the last audit record.

### Suspension

`suspend` takes effect at once and deletes nothing:

- the tenant's API keys are refused with `PERMISSION_DENIED` and the message `this account is suspended: <reason>; contact the operator of this server`, and sign-in hands out no new key;
- relays refuse its agents (`403`), close the tunnels they hold for it, and refuse its previews; its public ports answer `404`;
- the egress proxy refuses its sandboxes with `403` and `X-Farstar-Egress-Error: account_suspended`;
- the control planes stop its running sandboxes (their sessions show the stop reason `suspended`), delete those whose provider cannot stop sandboxes, retire its unclaimed pool sandboxes and stop refilling its pools.

Relays and egress proxies cache a tenant's status for 5 seconds. `unsuspend` lifts all of it; stopped sandboxes stay stopped until the tenant starts them.

### Deletion

`delete` asks you to type the tenant ID (or takes `--yes`), queues the deletion and, unless `--no-wait`, waits until it is done. A control plane then:

1. marks every sandbox deleted and queues its provider delete, the way `DeleteSandbox` does;
2. runs the provider deletes and waits until every one is confirmed;
3. deletes the tenant's snapshots at their providers, best effort;
4. revokes its boat grant;
5. removes every row of the tenant, its traffic and rate counts included.

From the request on, the tenant is refused everywhere as if suspended. An attempt that fails (a provider that does not answer) records its error, shown by `tenants show`, and is retried every 30 seconds; running `delete` again retries at once. Each step skips what is already done, so a deletion can be retried any number of times. When a provider keeps refusing (the tenant revoked Farstar's access), `delete --force` removes the rows anyway; the provider sandboxes may then be left in the tenant's account. The audit trail keeps its records of a deleted tenant, by tenant ID.

A tenant made by sign-in can delete its own account: `POST /auth/account/delete` with `Authorization: Bearer <API key>` queues the same deletion and answers `202` with `{"status": "deletion_queued", "tenant_id": "..."}`. The key stops working at once. It answers `403` for a tenant an operator made and for a suspended tenant. Signing in again after the deletion creates a new, empty account.

### Takedowns

For abuse reports about one hostname. `takedown port` unpublishes a public port, given its label, hostname or URL; relays stop serving it within 5 seconds. `takedown sandbox` deletes a sandbox, given its ID, one of its public port hostnames or a preview hostname (`<port>-<sandbox>.<domain>`); its previews and public ports stop at once and a control plane deletes it at the provider. Neither stops the tenant from publishing again: suspend the tenant for that.

## The audit trail

`audit_events` records, without secrets, keys or tokens:

| Action | Actor | When |
|---|---|---|
| `account.sign_in` | the tenant | a sign-in with boat finished (with the boat account and client address) |
| `api_key.created` | the tenant | sign-in handed out an API key (key ID, label, address) |
| `api_key.revoked` | the tenant | `/auth/revoke`, or `/auth/boat/disconnect` (number of keys) |
| `account.suspended`, `account.unsuspended` | an operator | with the reason |
| `limits.set`, `limits.cleared` | an operator | with the values |
| `account.deletion_requested` | an operator or the tenant | `tenants delete`, or `/auth/account/delete` |
| `account.deleted` | `system` | the deletion finished |
| `takedown.public_port`, `takedown.sandbox` | an operator | with the reason |

`farstar server audit` lists them newest first.
