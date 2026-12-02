# Configuration

Farstar ships as one binary, `farstar`, which is both the command-line client and the server (`farstar server`), plus the in-sandbox `farstar-agent`. The server runs one or more modes in a single process, so a small install is one container and a large one runs each mode separately.

## Running the server

For one machine, `farstar local start` (or just any command, with no login saved) runs everything below with generated settings and an embedded PostgreSQL; see [local.md](local.md). This page is for running the server yourself.

```
farstar server
```

All settings are environment variables.

| Variable | Used by | Default | Meaning |
|---|---|---|---|
| `FARSTAR_MODES` | all | `control,relay,egress` | Comma-separated modes to run in this process |
| `FARSTAR_CONTROL_ADDR` | control | `:8080` | Listen address of the control-plane API |
| `FARSTAR_RELAY_ADDR` | relay | `:8081` | Listen address for agent tunnels, sandbox API calls and previews |
| `FARSTAR_EGRESS_ADDR` | egress | `:8082` | Listen address of the egress secret proxy |
| `FARSTAR_DATABASE_URL` | control, egress, relay | none, required (control, egress) | Postgres connection string. A relay without a control plane in its process uses it to resolve [public ports](public-ports.md), to refuse suspended tenants and to count and limit each tenant's traffic ([operating.md](operating.md)); it only writes the traffic counts. Without it public ports and tenant limits are off on that relay |
| `FARSTAR_SIGNING_KEY` | control | none, required | Base64 Ed25519 private key seed (32 bytes) used to sign sandbox tokens |
| `FARSTAR_VERIFY_KEY` | relay, egress | derived from the signing key when both run together | Base64 Ed25519 public key used to verify sandbox tokens |
| `FARSTAR_ENCRYPTION_KEYS` | control, egress | none | Comma-separated `id:base64key` entries (32-byte keys) that encrypt stored provider credentials, secrets and grant CA keys. The first is the primary and encrypts every new value; the others only decrypt. See [secrets.md](secrets.md#the-keyring) for rotation. This or `FARSTAR_ENCRYPTION_KEY` is required |
| `FARSTAR_ENCRYPTION_KEY` | control, egress | none | The single base64 32-byte key of earlier releases. Alone, it keeps working as before; next to `FARSTAR_ENCRYPTION_KEYS` it only decrypts values written before key IDs existed |
| `FARSTAR_SECRET_STORE_ALLOW_PRIVATE` | control, egress | `false` | Allow external secret stores (Vault) on loopback and private networks, and plain `http://` for them. Link-local addresses stay blocked. Set it the same on control and egress. See [secrets.md](secrets.md#store-addresses-and-the-servers-network) |
| `FARSTAR_PROVIDER_ALLOW_PRIVATE` | control | `false` (`true` in `farstar local`) | Allow provider connections whose `api_url` or `domain` is on loopback or a private network, and plain `http://` for them, such as a self-hosted Daytona on your own network. Link-local addresses (the cloud metadata service) stay blocked. See [Provider addresses](#provider-addresses) |
| `FARSTAR_RELAY_PUBLIC_URL` | control | none, required | URL agents and clients use to reach the relay, such as `https://relay.example.com` |
| `FARSTAR_EGRESS_PUBLIC_URL` | control | none | URL sandboxes use to reach the egress proxy |
| `FARSTAR_PREVIEW_DOMAIN` | relay, control | none | Wildcard domain for preview URLs, such as `preview.example.com`; a sandbox port is served at `<port>-<sandbox>.<domain>` |
| `FARSTAR_RELAY_PEER_DNS` | relay | none | DNS name that resolves to every relay replica, such as a Kubernetes headless Service or `<app>.internal` on Fly. Required when more than one relay replica runs: a request for a sandbox whose agent is connected to another replica is forwarded there |
| `FARSTAR_RELAY_PEER_KEY` | relay | none, required with `FARSTAR_RELAY_PEER_DNS` | Key the relay replicas share, base64, at least 32 bytes (`openssl rand -base64 32`). Replicas sign the requests they forward to each other and their lookups with it, and refuse a forwarded request without a valid signature. Use the same value on every replica |
| `FARSTAR_BOOTSTRAP_API_KEY` | control | none | When set, a default tenant is created with this API key on first start, so a new install is usable without a separate setup step |
| `FARSTAR_PUBLIC_URL` | control | none, required with `FARSTAR_BOAT_CLIENT_ID` | The control plane's public origin, such as `https://api.example.com` (no path; `https`, or plain `http` on loopback). Sign-in with boat uses `<FARSTAR_PUBLIC_URL>/auth/boat/callback` as its redirect URI. See [cloud-auth.md](cloud-auth.md) |
| `FARSTAR_BOAT_CLIENT_ID` | control | none | Client ID of your boat OAuth app. Turns on sign-in with boat; without it the `/auth/...` endpoints answer `404` |
| `FARSTAR_BOAT_CLIENT_SECRET` | control | none | Client secret of the boat OAuth app. Leave it out for an app made with `--no-secret` |
| `FARSTAR_BOAT_AUTHORIZE_URL`, `FARSTAR_BOAT_TOKEN_URL`, `FARSTAR_BOAT_REVOKE_URL`, `FARSTAR_BOAT_API_URL` | control | boat.dev | Replace boat's OAuth and API endpoints, for tests against a fake |
| `FARSTAR_MACHINE_PROVIDERS` | control | none | Comma-separated list of `docker` and `host`: the providers that run sandboxes on the server's own machine. Anyone who may create connections can then reach that machine, so enable them only on a single-user server. `farstar local` enables both |
| `FARSTAR_AGENT_DIR` | control | `/usr/local/share/farstar/agents` | Directory holding `farstar-agent-linux-amd64` and `farstar-agent-linux-arm64` |
| `FARSTAR_LIMIT_<NAME>` | control, relay, egress | see [operating.md](operating.md#limits) | Server-wide default of a per-tenant limit, such as `FARSTAR_LIMIT_RUNNING_SANDBOXES=5` or `FARSTAR_LIMIT_RELAY_BYTES_PER_MONTH=50GB`; `0` or `unlimited` turns it off. The defaults never get in the way of a server with one tenant. Set the same values on every process |
| `FARSTAR_TRUSTED_PROXY_HEADER` | control | none | Header a load balancer in front of the control plane puts the client address in, such as `Fly-Client-IP` or `X-Forwarded-For`, used for the sign-in rate limit and the audit trail. Unset: the socket address, and no header is trusted. See [operating.md](operating.md#client-addresses-behind-a-proxy) |
| `FARSTAR_TRUSTED_PROXY_HOPS` | control | `1` | With `X-Forwarded-For`: how many proxies append to it; the client is that many entries from the right |
| `FARSTAR_LOG_LEVEL` | all | `info` | `debug`, `info`, `warn` or `error` |

Each `*_ADDR` may be a comma-separated list, such as `127.0.0.1:8081,172.17.0.1:8081`: the mode then listens on every address. Local mode uses this to put the relay on loopback and the Docker bridge only.

Every listener answers `GET /healthz` with `200` when it is ready. `farstar healthcheck` probes the modes enabled in its environment and exits non-zero when one is not ready, or when `FARSTAR_MODES` is not valid, so container health checks need no other tool.

The control plane goes dormant when the database holds nothing for its background loops to do (no sandbox being created or running, no warm pool, no tenant being deleted) and no request came in for a minute. The loops then stop and `GET /healthz` answers without asking the database, so a database that scales to zero, such as Neon's, can suspend. The next request wakes it, as does the earliest due work the database names (a stopped sandbox that expires, a provider delete to retry). Work written to the database by another process, such as `farstar server tenants delete`, is picked up within an hour at the latest.

On `SIGTERM` the server stops accepting on every listener at once and gives in-flight requests and egress tunnels up to 20 seconds. It then waits for the control plane's background loops, closes the egress proxy, then the control plane and its database pool, then the relay's agent tunnels.

## Provider addresses

Some connections name the address the driver sends the tenant's API key to: `api_url` for `boat`, `daytona` and `e2b`, and `domain` for `e2b`. The control plane checks them when a connection is created or updated, and again before it uses a stored one:

- `api_url` must use `https`. It must not carry user info, a query or a fragment.
- `domain` must be a plain host name, not an IP address.
- An address on loopback or a private network is refused, and so is a name that resolves to one. Set `FARSTAR_PROVIDER_ALLOW_PRIVATE=true` to allow them and plain `http`. `farstar local` sets it.
- Link-local addresses, such as the cloud metadata service at `169.254.169.254`, are always refused.

Drivers do not follow a redirect to another origin, so the key does not leave the checked address. Unless `FARSTAR_PROVIDER_ALLOW_PRIVATE` is set, the `boat`, `daytona` and `e2b` drivers also check each address when they connect, so a name that starts resolving to a private address after it was saved is refused too; a proxy set in `HTTPS_PROXY` is exempt. They also check the addresses the provider API hands back: Daytona's toolbox URL must be `https` without user info, query or fragment, E2B's sandbox domain and sandbox ID must form a plain host name, and boat's signed upload URLs must be `https` without user info (no credential is sent to them).

`farstar keygen` prints a fresh `FARSTAR_SIGNING_KEY`, `FARSTAR_VERIFY_KEY` and `FARSTAR_ENCRYPTION_KEYS` (one key with a dated ID) as `NAME=value` lines, ready to paste into an env file.

`farstar server tenants`, `farstar server takedown` and `farstar server audit` list, limit, suspend and delete tenants, take public ports and sandboxes down, and show the audit trail of operator and account actions; see [operating.md](operating.md).

`farstar server rekey` re-encrypts every stored value under the primary key of `FARSTAR_ENCRYPTION_KEYS` (safe while servers run, safe to rerun), and `farstar server keys` shows how many stored values each key ID still encrypts, so you know when an old key can be removed. Both read the same variables as the server. See [secrets.md](secrets.md) for secret versions, key rotation and external secret stores.

The control plane applies its database migrations on start, under a lock, so replicas can start together and there is no separate migration step.

On `SIGTERM` the server stops accepting requests, lets in-flight ones finish for up to 20 seconds, then closes agent tunnels. Agents reconnect on their own within a few seconds, to another relay replica when there is one. Anything in flight through the stopped replica is interrupted: open terminals, port forwards, and commands still running through the exec API, which are killed when their connection drops.

## Network requirements

- **Relay:** must be reachable from sandboxes and from clients over HTTPS (WebSocket upgrades must pass). Preview URLs need a wildcard DNS record and certificate for `*.<FARSTAR_PREVIEW_DOMAIN>`.
- **Preview domain:** use a domain of its own for previews, not a subdomain of the domain that serves the control plane, the relay API or your own site. All preview hosts share it, so browsers treat previews of different sandboxes as the same site. The relay defends against that (on HTTPS its cookies use the `__Host-` prefix, a cookie-authenticated WebSocket or state-changing request must come from the preview's own origin, and a sandbox cannot set the relay's cookies or cookies for a wider domain), but serve previews over HTTPS and, ideally, register the preview domain on the [Public Suffix List](https://publicsuffix.org/) so browsers keep every preview host apart. Over plain HTTP the cookies have no prefix and a sibling host can overwrite them.
- **Relay replicas:** replicas talk to each other over plain HTTP on their relay port, with requests signed by `FARSTAR_RELAY_PEER_KEY`. Forwarded requests carry the caller's token, so this traffic must stay inside a private network and never cross an untrusted one. TLS between replicas is not supported yet. During a rolling upgrade from a release without the peer key, replicas of the two versions do not forward to each other; a request that reaches the wrong one answers `503` until the upgrade is done.
- **Egress proxy:** must be reachable from sandboxes. It is a forward proxy (HTTP `CONNECT`), so it needs a plain TCP or TLS-passthrough load balancer, not an HTTP ingress.
- **Control plane:** must be reachable from clients, and needs outbound access to the sandbox providers' APIs.
- **Sandboxes:** only need outbound HTTPS to the relay and the egress proxy. Nothing connects in.

## The agent

The control plane installs and starts the agent in every sandbox it creates. It is configured through environment variables set at start:

| Variable | Meaning |
|---|---|
| `FARSTAR_RELAY_URL` | Relay to dial |
| `FARSTAR_TOKEN_FILE` | File holding the sandbox token with the `agent` scope. The agent reads it and deletes it at start. See [tokens.md](tokens.md#the-token-stays-out-of-your-processes) |
| `FARSTAR_TOKEN` | The token itself. Only agents started by older control planes get it; the current bootstrap never sets it. It is still read when `FARSTAR_TOKEN_FILE` is not set |
| `FARSTAR_AGENT_MAX_UPLOAD_BYTES` | Largest file `PUT /v1/files` accepts, in bytes; larger uploads get `413`. Default `2147483648` (2 GiB). Set it in the sandbox's environment. An invalid value is logged and the default is used |

Inside the sandbox, Farstar keeps its files in `/tmp/.farstar`. Bootstrap creates that directory as the sandbox user with mode `0755`, and the token directory `/tmp/.farstar/run` with mode `0700`. It refuses to go on when either is a symbolic link or belongs to another user. On providers that upload files through a service inside the sandbox (Daytona, E2B), the token file goes to `/dev/shm/.farstar` instead when `/dev/shm` is writable, so it never reaches a disk. On boat it goes there too, but boat's files API only writes under `/home/user` and `/tmp`, so the driver stages the file in a `0700` directory under `/tmp` and moves it: the token is on disk for a moment.
