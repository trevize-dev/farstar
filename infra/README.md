# Infrastructure

The hosted Farstar deployment, written with [Alchemy](https://alchemy.run) v2.

One container image (the repository-root `Dockerfile`) runs in three roles, chosen by `FARSTAR_MODES`. [`docs/configuration.md`](../docs/configuration.md) is the contract for environment variables, ports and health checks.

| Role | Runs on | Hostnames | `prod` |
|---|---|---|---|
| control | Fly Machines | `api.farstar.sh` | 1 Machine in `iad` |
| relay | Fly Machines | `relay.farstar.sh`, `*.farstar.run` | 1 Machine in `iad` |
| egress | Fly Machines | `egress.farstar.sh`, TLS passed through as plain TCP | 1 Machine in `iad` |
| database | Neon Postgres | | one project, `aws-us-east-1` |
| snapshots | Cloudflare R2 | | one bucket |
| DNS | Cloudflare, zone `farstar.sh` | | |
| state | Cloudflare (Alchemy state store) | | shared by all stages |

## Layout

```
alchemy.run.ts        the stack: composes the units below
src/config.ts         what a stage looks like: domain, regions, counts, sizes
src/secrets.ts        the secrets a deploy reads from its environment
src/control.ts        control plane
src/relay.ts          relay
src/egress.ts         egress proxy
src/role.ts           what the three roles share: App, addresses, certificates, DNS, secrets, Machines
src/image.ts          builds the server image and pushes it to Fly's registry
src/database.ts       Neon Postgres
src/snapshots.ts      R2 bucket
ci/deploy.yml.example GitHub Actions workflow, to copy into .github/workflows/
```

## Stages

A stage is an isolated copy of the whole stack with its own state, Fly Apps, database and hostnames.

| Stage | Hostnames | Shape |
|---|---|---|
| `prod` | `api.farstar.sh`, `relay.farstar.sh`, `egress.farstar.sh`, `*.farstar.run` | as in the table above; database and bucket are kept on destroy |
| `pr-<number>` | `api.pr-<number>.stage.farstar.sh` and so on | one region, one small Machine per role, disposable data |
| any other name | `api.<stage>.stage.farstar.sh` and so on | same as a pull-request stage |

Without `--stage`, the CLI uses `live_<your user name>`, so `bun alchemy deploy` gives you a personal stage at `*.live-<user>.stage.farstar.sh`.

## Prerequisites

- [Bun](https://bun.sh).
- A Docker engine with Buildx. Every plan and deploy builds the image locally.
- A Cloudflare account that holds the `farstar.sh` and `farstar.run` zones. Sandbox ports are served under `farstar.run`, a separate domain, so sandbox code cannot touch cookies of the site or the API. The stack looks the zone up; it never creates or deletes it.
- A Fly.io organization.
- A Neon account.

Install from the repository root:

```sh
bun install
```

## Credentials and environment variables

Names only. Values go in your shell, a git-ignored `infra/.env`, or CI secrets; never in the repository.

| Variable | Used for |
|---|---|
| `CLOUDFLARE_API_TOKEN` | DNS records, R2, the state store |
| `CLOUDFLARE_ACCOUNT_ID` | the Cloudflare account |
| `FLY_API_TOKEN` | an organization token: Apps, Machines, addresses, certificates, secrets, and pushing the image to `registry.fly.io` |
| `NEON_API_KEY` | the Neon project |
| `NEON_ORG_ID` | optional, not a secret: the Neon organization to create the project in, when the key can reach more than one |
| `FARSTAR_SIGNING_KEY` | stored as a secret on the control plane |
| `FARSTAR_VERIFY_KEY` | stored as a secret on the relay and the egress proxy |
| `FARSTAR_ENCRYPTION_KEYS` | `id:base64key,...`, the primary first ([docs/secrets.md](../docs/secrets.md#the-keyring)); stored as a secret on the control plane and the egress proxy |
| `FARSTAR_ENCRYPTION_KEY` | the single key of earlier releases; stored the same way. Set this or `FARSTAR_ENCRYPTION_KEYS`, or both while you move to the keyring |
| `FARSTAR_RELAY_PEER_KEY` | base64, at least 32 bytes (`openssl rand -base64 32`); stored as a secret on the relay. Needed only by a stage with more than one relay Machine, such as `prod` |
| `FARSTAR_BOAT_CLIENT_ID`, `FARSTAR_BOAT_CLIENT_SECRET` | optional: the boat OAuth app for sign-in ([docs/cloud-auth.md](../docs/cloud-auth.md)); stored as secrets on the control plane. The app's redirect URI must be `https://api.<domain>/auth/boat/callback` |
| `FARSTAR_VERSION` | optional, not a secret: the version the binaries report (`farstar version`). Defaults to `dev`. A new value is a new image, so it restarts every Machine |
| `ALCHEMY_STAGE` | optional, instead of `--stage` |

`FARSTAR_DATABASE_URL` is optional. When it is set (the direct, not pooled, connection string of a database you made yourself), the stack uses it and needs no `NEON_API_KEY`; `prod` runs this way, so no deploy credential can reach other projects of the Neon organization. Either way the connection string is stored as the `FARSTAR_DATABASE_URL` secret on the control plane, the relay and the egress proxy. It is never printed, and never appears in a Machine's configuration.

`farstar keygen` prints the signing key, the verify key and a `FARSTAR_ENCRYPTION_KEYS` entry as `NAME=value` lines. Use different keys for `prod` and for other stages.

An encryption variable that is left out of a deploy's environment is removed from the Fly Apps by that deploy. Keep `FARSTAR_ENCRYPTION_KEY` next to `FARSTAR_ENCRYPTION_KEYS` until `farstar server keys` shows that no stored value still needs it.

The stack sets the remaining variables itself: `FARSTAR_MODES`, `FARSTAR_LOG_LEVEL`, `FARSTAR_RELAY_PUBLIC_URL`, `FARSTAR_EGRESS_PUBLIC_URL`, `FARSTAR_PREVIEW_DOMAIN`, and `FARSTAR_RELAY_PEER_DNS` (the relay App's `<app>.internal` name, whenever more than one relay Machine runs, together with `FARSTAR_RELAY_PEER_KEY`). `FARSTAR_BOOTSTRAP_API_KEY` is not set. Neither are `FARSTAR_MACHINE_PROVIDERS` (the hosted deployment serves many tenants, so sandboxes never run on its own Machines) nor `FARSTAR_SECRET_STORE_ALLOW_PRIVATE` (a tenant's Vault must be on the public internet).

On your own machine you can store the cloud credentials in an Alchemy profile instead of the environment:

```sh
bun alchemy profile edit --add Cloudflare
bun alchemy profile edit --add Fly
bun alchemy profile edit --add Neon
```

`FLY_API_TOKEN` must still be in the environment, because the image push reads it from there. With `CI=true`, Alchemy ignores profiles and reads everything from the environment.

Check what is missing, without deploying anything:

```sh
cd infra
bun alchemy provider check-env
```

The Cloudflare token needs to edit DNS in the `farstar.sh` zone, manage R2 buckets, and manage Workers, Durable Objects and the Secrets Store for the state store. `bun alchemy provider cloudflare token` creates one.

## First-time bootstrap

Do this once per Cloudflare account, from a maintainer's machine, before CI runs for the first time.

1. Create the state store. State is kept in a Worker with a Durable Object in the Cloudflare account, encrypted at rest, and shared by every maintainer and by CI. In CI a missing store fails the run instead of being created.

   ```sh
   cd infra
   bun alchemy state bootstrap
   ```

2. Make sure `farstar.sh` is an active zone in the same Cloudflare account.

3. Generate the production keys and put the values from the table above into the GitHub repository as **environment** secrets, not repository secrets:

   - `production`: allow deployments from `main` only.
   - `production-plan`: the same values, with required reviewers. Pull-request plans run here: a plan executes the pull request's own `alchemy.run.ts`, `bun install` and `Dockerfile` with these credentials, so a reviewer approves each plan after reading the change.
   - `preview` (optional, for pull-request previews): a second set of `FARSTAR_*` keys, with required reviewers for the same reason.

   The workflow passes the secrets only to the steps that call Alchemy; `bun install` and the type-check never see them.

4. Copy `ci/deploy.yml.example` to `.github/workflows/deploy.yml`.

5. Run the first production deploy by hand, so you can read the plan before approving it:

   ```sh
   bun alchemy deploy --stage prod
   ```

   The first deploy creates the certificates and DNS records together. Fly issues the certificates once the records resolve, which can take a few minutes after the deploy finishes.

## Deploy

```sh
cd infra
bun alchemy plan   --stage prod      # show what would change
bun alchemy deploy --stage prod      # plan, ask, apply
bun alchemy deploy                   # your own stage, live_<user>
```

In CI, pull requests that touch the stack, the server code or the `Dockerfile` get a plan against `prod` once a reviewer approves it, and a push to `main` deploys `prod`. A pull request with the `preview` label also gets its own `pr-<number>` stage, destroyed when it closes or when the label is removed. The workflow's actions are pinned to commit SHAs; update them together with the release named in the comment next to each.

How a deploy rolls out:

- The image is rebuilt on every plan. If the result is the same image, nothing restarts.
- Machines restart one at a time: within a region one after another, each waiting for `GET /healthz`, and one region after another.
- On SIGTERM the server finishes in-flight requests for up to 20 seconds, then closes its agent tunnels. Machines get 30 seconds before SIGKILL, relay Machines 60.
- With two relay Machines per region, at most one Machine's tunnels close at a time, and agents reconnect to a replica that is up. Open terminals, port forwards and running exec commands on the restarted Machine are still interrupted; a deploy cannot avoid that.
- Rotating a secret is a normal deploy with the new value in the environment. The Machines that read it restart.
- Run one deploy per stage at a time. The workflow enforces this with a concurrency group.

If a deploy is interrupted, run it again; it continues where it stopped.

## Destroy

```sh
cd infra
bun alchemy destroy --stage pr-123
```

Destroying `prod` removes the Fly Apps, certificates and DNS records, but keeps the Neon project and the R2 bucket. Delete those by hand if you mean to. Other stages delete their database and empty their bucket.

## Add a relay region

1. In `src/config.ts`, append the Fly region code to `EDGE_REGIONS`:

   ```ts
   const EDGE_REGIONS: readonly [Fly.Region, ...Fly.Region[]] = [HOME_REGION, "ams", "sin"];
   ```

   The egress proxy uses the same list, so it follows the relay. To move only the relay, give `relay` its own list in `stageConfig`.

2. `bun alchemy plan --stage prod`. Expect two new resources, `RelayMachineSin` and `EgressMachineSin`, and nothing replaced.

3. Deploy. The addresses are anycast, so no DNS or certificate changes: clients and sandboxes reach the nearest region as soon as its Machines pass their health check.

Append rather than insert. Each region waits for the one before it during a rollout, so inserting a region in the middle restarts the regions after it once. Removing a region deletes its Machines; agents connected there reconnect elsewhere.

To change instance counts or sizes, edit `stageConfig` in the same file.

## Why Neon and not Fly Postgres

Both have an Alchemy provider. Neon's is the better documented and the more complete one: projects, branches, roles and connections are all resources, changes apply in place, and there is a documented path to a branch per pull request. `Fly.Postgres` is a single resource whose plan, disk size and extensions are create-only ("Fly has no cluster update API"), changing its region deletes the data, and it has no branching. Fly Managed Postgres also starts at about $38 a month per cluster, which rules out a database per preview stage.

The cost is one network hop from Fly `iad` to AWS `us-east-1`. Both are in Northern Virginia.

Neon suspends the database after five minutes without a query and bills nothing while it is suspended. The control plane stops querying while it has no work ([configuration.md](../docs/configuration.md)), so without sandboxes the database mostly sleeps. Leave scale to zero on, and keep the compute's minimum size at 0.25 CU: a few background queries never need more.

## Not verified

No cloud credentials were available when this was written. The stack type-checks against the installed `alchemy` packages (`bun run typecheck`). **`alchemy plan` and `alchemy deploy` have never been run**, so everything below is taken from the documentation and the provider source, not from a real deploy.

1. **The stack as a whole.** No plan has been computed, so a mistake that only shows at plan time (a provider rejecting a value, a missing dependency edge) would not have been caught.
2. **Pushing to `registry.fly.io` with `FLY_API_TOKEN`.** `src/image.ts` logs in with username `x` and the organization token. Alchemy's own Fly Services mint a per-App deploy token for this; whether an organization token is accepted by the registry is assumed.
3. **Machines running an image by digest** (`registry.fly.io/<app>@sha256:…`). If the registry reports no digest the tag is used instead, and then an image change would not restart the Machines.
4. **Wildcard certificate.** `*.preview.<domain>` uses Fly's own Let's Encrypt integration, validated through the `_acme-challenge` CNAME that Fly lists in the certificate's DNS requirements. If Fly returns no challenge, the deploy fails on purpose rather than publishing a wrong record. Fly may also ask for an ownership TXT record for some hostnames; the stack does not publish one.
5. **Rollout order across regions.** Regions are chained by putting the previous region's Machine id in the next one's metadata. That Alchemy applies them strictly in that order during an update is inferred from how it orders dependencies.
6. **Secret rotation restarting Machines.** This relies on a metadata change causing a rolling update, and on Fly injecting App secrets into Machines created by `Fly.Machine`.
7. **Relay tunnels through Fly's HTTP proxy.** The relay is published with the `tls` and `http` handlers. Fly's proxy closes idle connections, so tunnels need keep-alives.
8. **Egress as a forward proxy.** Port 443 is published with the `tls` handler only: Fly terminates TLS and passes the bytes to port 8082, so `CONNECT` reaches the server untouched. This assumes sandboxes use `https://egress.<domain>` as a proxy over TLS. If they must speak plain HTTP to the proxy, or the server should terminate TLS itself, publish the port with no handlers and give the App a dedicated IPv4, because the shared one only routes TLS and HTTP.
9. **Relay peer discovery.** `FARSTAR_RELAY_PEER_DNS` is set to `<app>.internal`, and `FARSTAR_RELAY_PEER_KEY` is stored next to it. That the name resolves to every relay Machine in every region, and that peers can reach each other on port 8081 over Fly's private IPv6 network, is taken from Fly's documentation, not tested. Developer and preview stages run one relay Machine and do not set it.
10. **Cloudflare token permissions**, the exact set needed for the state store, DNS and R2.
11. **Neon limits.** `prod` asks for seven days of history, which needs a paid plan. One project per stage may hit the project limit of a free account.
12. **Let's Encrypt rate limits.** Every stage requests four certificates under `farstar.sh`. Many preview stages in one week can reach the limit of 50.
13. **The snapshot bucket is not wired to the server.** `docs/configuration.md` defines no variable for it, so the bucket is created and its name is a stack output, nothing more. R2 credentials for the server are not created.
14. **The CI workflow** has not been run, including the `production-plan` approval gate and the pinned action SHAs. In particular the Buildx cache in the Actions cache (`type=gha`) and `alchemy provider check-env` are used as documented, untested.
15. **`FARSTAR_AGENT_DIR`** is left at its default: the image sets it.
