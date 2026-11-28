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
| `FARSTAR_DATABASE_URL` | control, egress, relay | none, required (control, egress) | Postgres connection string. A relay without a control plane in its process reads it, read only, to resolve [public ports](public-ports.md); without it public ports are off on that relay |
| `FARSTAR_SIGNING_KEY` | control | none, required | Base64 Ed25519 private key seed (32 bytes) used to sign sandbox tokens |
| `FARSTAR_VERIFY_KEY` | relay, egress | derived from the signing key when both run together | Base64 Ed25519 public key used to verify sandbox tokens |
| `FARSTAR_ENCRYPTION_KEYS` | control, egress | none | Comma-separated `id:base64key` entries (32-byte keys) that encrypt stored provider credentials, secrets and grant CA keys. The first is the primary and encrypts every new value; the others only decrypt. See [secrets.md](secrets.md#the-keyring) for rotation. This or `FARSTAR_ENCRYPTION_KEY` is required |
| `FARSTAR_ENCRYPTION_KEY` | control, egress | none | The single base64 32-byte key of earlier releases. Alone, it keeps working as before; next to `FARSTAR_ENCRYPTION_KEYS` it only decrypts values written before key IDs existed |
| `FARSTAR_SECRET_STORE_ALLOW_PRIVATE` | control, egress | `false` | Allow external secret stores (Vault) on loopback and private networks, and plain `http://` for them. Link-local addresses stay blocked. Set it the same on control and egress. See [secrets.md](secrets.md#store-addresses-and-the-servers-network) |
| `FARSTAR_RELAY_PUBLIC_URL` | control | none, required | URL agents and clients use to reach the relay, such as `https://relay.example.com` |
| `FARSTAR_EGRESS_PUBLIC_URL` | control | none | URL sandboxes use to reach the egress proxy |
| `FARSTAR_PREVIEW_DOMAIN` | relay, control | none | Wildcard domain for preview URLs, such as `preview.example.com`; a sandbox port is served at `<port>-<sandbox>.<domain>` |
| `FARSTAR_RELAY_PEER_DNS` | relay | none | DNS name that resolves to every relay replica, such as a Kubernetes headless Service or `<app>.internal` on Fly. Required when more than one relay replica runs: a request for a sandbox whose agent is connected to another replica is forwarded there |
| `FARSTAR_BOOTSTRAP_API_KEY` | control | none | When set, a default tenant is created with this API key on first start, so a new install is usable without a separate setup step |
| `FARSTAR_MACHINE_PROVIDERS` | control | none | Comma-separated list of `docker` and `host`: the providers that run sandboxes on the server's own machine. Anyone who may create connections can then reach that machine, so enable them only on a single-user server. `farstar local` enables both |
| `FARSTAR_AGENT_DIR` | control | `/usr/local/share/farstar/agents` | Directory holding `farstar-agent-linux-amd64` and `farstar-agent-linux-arm64` |
| `FARSTAR_CLICKHOUSE_URL` | control | none | Optional ClickHouse for usage and probe data; Postgres is used when unset |
| `FARSTAR_LOG_LEVEL` | all | `info` | `debug`, `info`, `warn` or `error` |

Each `*_ADDR` may be a comma-separated list, such as `127.0.0.1:8081,172.17.0.1:8081`: the mode then listens on every address. Local mode uses this to put the relay on loopback and the Docker bridge only.

Every listener answers `GET /healthz` with `200` when it is ready. `farstar healthcheck` probes the modes enabled in its environment and exits non-zero when one is not ready, so container health checks need no other tool.

`farstar keygen` prints a fresh `FARSTAR_SIGNING_KEY`, `FARSTAR_VERIFY_KEY` and `FARSTAR_ENCRYPTION_KEYS` (one key with a dated ID) as `NAME=value` lines, ready to paste into an env file.

`farstar server rekey` re-encrypts every stored value under the primary key of `FARSTAR_ENCRYPTION_KEYS` (safe while servers run, safe to rerun), and `farstar server keys` shows how many stored values each key ID still encrypts, so you know when an old key can be removed. Both read the same variables as the server. See [secrets.md](secrets.md) for secret versions, key rotation and external secret stores.

The control plane applies its database migrations on start, under a lock, so replicas can start together and there is no separate migration step.

On `SIGTERM` the server stops accepting requests, lets in-flight ones finish for up to 20 seconds, then closes agent tunnels. Agents reconnect on their own within a few seconds, to another relay replica when there is one. Anything in flight through the stopped replica is interrupted: open terminals, port forwards, and commands still running through the exec API, which are killed when their connection drops.

## Network requirements

- **Relay:** must be reachable from sandboxes and from clients over HTTPS (WebSocket upgrades must pass). Preview URLs need a wildcard DNS record and certificate for `*.<FARSTAR_PREVIEW_DOMAIN>`.
- **Egress proxy:** must be reachable from sandboxes. It is a forward proxy (HTTP `CONNECT`), so it needs a plain TCP or TLS-passthrough load balancer, not an HTTP ingress.
- **Control plane:** must be reachable from clients, and needs outbound access to the sandbox providers' APIs.
- **Sandboxes:** only need outbound HTTPS to the relay and the egress proxy. Nothing connects in.

## The agent

The control plane installs and starts the agent in every sandbox it creates. It is configured through environment variables set at start:

| Variable | Meaning |
|---|---|
| `FARSTAR_RELAY_URL` | Relay to dial |
| `FARSTAR_TOKEN` | Sandbox token with the `agent` scope |
