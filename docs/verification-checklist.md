# Verification checklist

Everything that was built but not yet proven for real, collected for one full
test run. Tick an item only after seeing it work; note the date and the setup.

Last updated: 2026-11-28.

## What the full run needs

- [ ] A model API key (Anthropic or OpenAI) for real agent turns
- [ ] `DAYTONA_API_KEY` and `E2B_API_KEY` for the live provider runs
- [ ] A T3 account and the T3 Code desktop and mobile apps (owner only)
- [ ] A real VPS (amd64 if possible) for the installer
- [ ] A Linux machine with native Docker, and one with Docker Desktop
- [ ] A Postgres for the control-plane tests (`FARSTAR_TEST_DATABASE_URL`)

## Baseline

- [x] `go build ./... && go vet ./... && go test -race ./...` with
      `FARSTAR_TEST_DATABASE_URL` set (the database tests are skipped without it)
- [x] Both SDK checks (`sdk/typescript`, `sdk/python`)
- [ ] Full end-to-end pass on local Docker through the real binary: probe,
      create, exec, stdin, cp, secret through the proxy, non-allowed host
      refused, forward, preview, expose, stop/start, snapshot, both SDKs. Last
      full pass was before allowed hosts, token refresh, the gzipped agent,
      usage, sessions, environments, local mode and the secrets rework.

Baseline run on 2026-11-28 (macOS, OrbStack, `farstar local`, real binary):
suite and SDK checks green with a real Postgres. Worked: local auto-start,
create, exec, stdin, cp both ways, secret through the proxy, header rule
refusal, non-allowed host refused, secret rotation and rollback on a running
sandbox, forward, stop/start, snapshot and restore, usage, and a detached
opencode session (start, detach, idle stop after 1m, pull, end). Not in that
run: preview, expose, public ports (local mode has no preview domain), pools,
both SDKs against the live server, environments, T3 Code, Vault.

- [ ] Rerun the items listed as "not in that run"
- [ ] `farstar exec` reads all of stdin before starting, so it waits on an
      open pipe that never closes; scripts need `--no-stdin` or `</dev/null`
      (documented). Streaming stdin is the real fix
- [x] `farstar create --snapshot ""` reports `invalid image ""` instead of a
      usage error; `farstar snapshot ID` without `--name` could pick a default
      (fixed 2026-11-28: an empty `--image`, `--snapshot`, `--environment`,
      `--pool` or `--region` is a usage error; without `--name` the server
      names the snapshot after its ID. Checked with the CLI test harness)
- [ ] Rollback through the CLI was run; delete-version was not

## Sessions and idle stop

- [ ] **opencode reports "busy" during a real model turn**, and the sandbox is
      not stopped while it works (never observed; only the idle answer was
      checked against opencode 2.4.1)
- [ ] A session waiting on a permission prompt: does it count as busy? Decide
      what it should do, then check it
- [ ] Interactive attach in the real opencode TUI (only `--no-attach` plus the
      API was run)
- [ ] An open port forward with no traffic keeps the sandbox awake only through
      the client's hold, which lapses about 3 minutes after the client dies:
      confirm this is the behaviour we want
- [ ] Sessions on Daytona and E2B, including the "cannot stop, costs money
      while idle" path (tested with a fake driver only)
- [ ] The opencode password sits in the process record in the sandbox (mode
      0600): confirm that is acceptable

## Environments

- [ ] Environment build with a secret through the real egress proxy (covered
      by control-plane and CLI tests only)
- [x] Docker snapshots copy the build sandbox's environment variables,
      including its (dead) egress token: strip it at snapshot time, then check
      an image for leftovers (fixed 2026-11-28: proxy variables, `FARSTAR_*`
      and secret placeholders are emptied with `docker commit --change`;
      `TestSnapshotStripsSandboxEnv` inspects a real snapshot image, run on
      macOS with OrbStack)
- [ ] An environment build on Docker with a secret, then a session from it:
      the snapshot's `docker image inspect` shows no egress token, and the
      new sandbox reaches the secret's host through its own grant
- [ ] The environment flag is now `--environment NAME` (and
      `--no-environment`); `--env` only sets a variable. Recheck `create` and
      `opencode` against a real environment
- [ ] Warm `farstar opencode` start time from an environment on a second
      machine (was 1.35 s on the test Mac)

## Local mode and your own machine

- [ ] Linux with native Docker: relay and egress listen on the bridge address;
      check what is reachable from outside the machine
- [ ] Docker Desktop on macOS (only OrbStack was tested)
- [ ] `scripts/install.sh` on a real VPS, amd64, including `--system`
- [ ] A real reboot of the VPS: the service comes back and sessions resume
- [ ] `farstar login --ssh` from a second machine
- [ ] Host sandboxes are not isolated: on macOS a process that starts its own
      session and is orphaned can survive delete (documented gap)
- [ ] The embedded Postgres leaves an `embedded_postgres_log*` file in `/tmp`
      on each start: clean it up (2026-11-28: the temp directory points at
      `<state>/postgres/tmp` while Postgres starts, and that directory is
      cleared on start and stop; only unit-tested. Check that a real
      `farstar local` start and stop leaves nothing in `/tmp`)
- [x] `go mod tidy` (embedded-postgres and `x/sys` are still marked indirect)
      (done 2026-11-28: both are direct now; `go build ./...` passes)

## T3 Code

- [ ] Link the real desktop app through the local forward
- [ ] `--connect` (T3 Connect): complete a real sign-in (verified only up to
      the sign-in URL and code), the restart links the environment, the tunnel
      is reachable from a phone and from `app.t3.codes`
- [ ] `farstar t3 disconnect ID` frees the host slot (`t3 connect logout` was
      never run against T3's relay; success is detected by a message taken
      from the source)
- [ ] `farstar delete` on a connected T3 sandbox disconnects from T3 Connect
      first (built, never run against T3's relay); a stopped sandbox only gets
      a reminder
- [ ] `--connect` on a sandbox with an egress allowlist: cloudflared needs
      TCP/UDP 7844 to Cloudflare, which the HTTPS-only proxy does not carry;
      confirm what happens on Daytona and E2B
- [x] The `t3` exit event carries empty `session` and `detached` fields from
      the shared opencode event type: remove or fill them (fixed 2026-11-28:
      the `t3` exit and pull events have their own type without them; CLI
      test)
- [ ] `--public` (public port): pair the desktop app, the mobile app and
      `app.t3.codes`; revoke the port and confirm access stops
- [ ] A real agent run inside T3 Code with a provider key through the secret
      proxy
- [ ] `--agent opencode` against a real T3 server
- [ ] WebSocket through the preview hostname
- [ ] The `nohup` fallback for agents without supervised processes

## Secrets

Run once by the building agent on 2026-11-28 (real binary, Vault dev
container, Docker sandbox); repeat in the full run:

- [ ] Key rotation on a database with real rows: add a key, `server rekey`,
      `server keys` shows the old key unused, remove it, everything still
      decrypts
- [ ] Vault (dev server, token auth): referenced secret reaches the upstream,
      a change in Vault takes effect on a running sandbox, Vault paused means
      502 `secret_unavailable`, recovery after

Never run for real:

- [x] Inline secret versions: update a secret while a sandbox runs; the new
      value is used, and the old one is scrubbed for the 10-minute grace period
- [ ] Rollback and delete-version through the CLI against a running sandbox
- [x] Header rule: placeholder refused outside its header, through the real
      proxy
- [ ] Vault with AppRole against a real Vault, including token renewal over a
      long-lived sandbox
- [ ] Vault namespace and custom CA options against a real Vault
- [ ] A separate egress process (`FARSTAR_MODES=egress`): picks up a changed
      secret within its 5-second cache
- [ ] Private store addresses refused unless
      `FARSTAR_SECRET_STORE_ALLOW_PRIVATE` is set; link-local always refused
- [ ] Upgrade an existing database through migration 0004: every old secret
      becomes version 1 and still works
- [x] Add `FARSTAR_ENCRYPTION_KEYS` to Helm, Compose and the Alchemy stack
      (done 2026-11-28; the legacy key still works next to it or alone.
      Compose was started for real with only `FARSTAR_ENCRYPTION_KEYS`; Helm
      was only templated and the Alchemy stack only type-checked, see below)

## Providers and deployment

- [ ] Daytona live: create, exec, files, stop/start, snapshot, failover
- [ ] E2B live: the same
- [ ] Private-mode `WriteFile` (0600) on Daytona live: the toolbox calls
      `POST /files/folder` with `mode`, `POST /files/move` and `DELETE /files`
      behave as the fake assumes; on E2B live the staged `mkdir`/`chmod`/`mv`
      runs as the configured user (both only tested against fakes)
- [ ] Daytona `start` resumes a `paused` sandbox (fake only)
- [ ] The driver dial guard on a real server without
      `FARSTAR_PROVIDER_ALLOW_PRIVATE`: Daytona cloud and E2B cloud still
      work, including through an `HTTPS_PROXY`; a connection whose name
      resolves to a private address is refused at dial time (unit test only)
- [ ] Agent token file on Daytona and E2B: the token lands in
      `/dev/shm/.farstar` (mode `0600`, directory `0700`), the agent deletes
      it, `FARSTAR_TOKEN` is in no process environment. Only tested with the
      docker driver (Alpine and Debian) and a fake driver
- [ ] Agent token file with the `host` driver (`farstar local`): the token
      file under the mapped `/tmp/.farstar/run` is read and deleted
- [ ] An agent started by an older control plane (token in `FARSTAR_TOKEN`)
      keeps working after the agent binary is upgraded; only tested in unit
      tests
- [ ] Desktop on Linux with real voxl, Xvfb and xfce: voxl becomes ready
      (the socket owner check finds voxl), `stop` leaves no xfce daemon that
      called `setsid`, and an Xvfb killed with `SIGKILL` comes back on the
      same display. Only tested with the stand-in programs
- [ ] `docker` and `host` are refused on a server without
      `FARSTAR_MACHINE_PROVIDERS`
- [ ] Any cloud deploy (Alchemy stack was only type-checked, Helm only linted)
- [ ] `farstar forward` and `farstar opencode` against a TLS relay behind a
      proxy that offers HTTP/2 (the HTTP/1.1 fix was tested without TLS)
- [ ] Desktop stream viewed in a real browser
- [ ] Previews and the desktop stream over real HTTPS in a real browser: the
      `__Host-` cookies are set and sent, a preview app's own POSTs and
      WebSockets (same origin) work, a page on another preview host is
      refused. Only tested with `X-Forwarded-Proto` in Go tests
- [ ] Two or more relay replicas with `FARSTAR_RELAY_PEER_DNS` and
      `FARSTAR_RELAY_PEER_KEY` on a real network (Fly or Kubernetes):
      forwarding, signed discovery, a rolling restart. The Alchemy stack in
      `infra/` and the Helm chart now set both (2026-11-28); neither was run
- [ ] Egress: an HTTP/2 client (Node, curl) sees its tunnel closed after the
      token expires or the grant is revoked; the tunnel cap and upstream
      header timeout under a real client
- [ ] Helm chart on a real cluster (2026-11-28 rework, only linted, templated
      and schema-checked with kubeconform): the per-mode Secrets and
      ServiceAccounts, a database-URL change restarting control and egress but
      not the relay, the headless `relay-peers` Service resolving to every
      relay pod during a rolling update (`publishNotReadyAddresses`), the
      NetworkPolicies with a real CNI, `tmpVolume.sizeLimit`, the control and
      egress PodDisruptionBudgets, and the egress proxy behind a LoadBalancer
      Service carrying `CONNECT`. Upgrading an install from the single shared
      Secret replaces it with three; check that nothing else used it
- [ ] The CI workflow example (2026-11-28 rework): secrets only in the Alchemy
      steps, the `production-plan` approval gate, the pinned action SHAs, the
      `paths` filter, and the preview stage destroyed when the `preview` label
      is removed. Needs a repository with the three environments
- [ ] `FARSTAR_VERSION` in the Alchemy stack: the image is rebuilt and the
      Machines restart once per new value, and `farstar version` on a Machine
      reports it (the Dockerfile stamping was checked with a local build)
- [ ] Both SDKs' public-port wrappers (`publicPorts` / `public_ports`) against
      a real server with a preview domain; only tested against fakes
- [ ] TypeScript SDK: a terminal opened with an expired token on a sandbox
      with a refresher retries once through a real relay; the 15-minute
      default control-plane timeout (`timeout` option) does not cut off a real
      snapshot or connection test
- [ ] Python SDK: `terminal(ssl=...)` against a relay behind TLS with a
      private CA; terminals do not go through `http_client`
- [ ] The site's new `Strict-Transport-Security` (with `includeSubDomains`)
      and `Permissions-Policy` headers on the live domain, and the bridge tour
      still going fullscreen and copying to the clipboard under them
- [ ] The site on the live domain, including `go get farstar.sh/farstar`
- [ ] Provider addresses: a Daytona or E2B connection whose `api_url` is on a
      private network is refused, and accepted with
      `FARSTAR_PROVIDER_ALLOW_PRIVATE=true`; `farstar local` against a
      self-hosted Daytona on the LAN. Only tested with a fake resolver
- [ ] `SIGTERM` on a busy all-in-one server (live agents, open egress
      tunnels, a create in flight): it drains within 20 seconds, logs no
      database errors from the reconciler or egress, and the in-flight create
      ends FAILED with kind `shutdown` or is failed by another replica
- [ ] Rolling upgrade through migration 0006 while sandboxes are being
      stopped, started and snapshotted: a lease taken by an old replica (no
      holder token) runs out on its own; pool claims keep working across
      old and new replicas

## boat

The `boat` driver was built from boat's docs and OpenAPI file and tested
only against a fake. Each check needs a boat account; use a scoped API key
(`boat api-key create farstar-check --preset ci`) unless it says OAuth.

### Driver

- [ ] Happy path: a `boat` connection with `api_key`, create a sandbox,
      `farstar exec` in it, write a file, delete it. The create sends
      `noEnv: true` and `ttlSeconds: null`; `boat info <id>` shows no
      auto-stop and no environment
- [ ] `POST /sandboxes` with `Idempotency-Key`: the same key and body twice
      returns the same sandbox id; `boat list` shows one sandbox
- [ ] `ttlSeconds` from a lifetime: create with `--lifetime 90m`;
      `archiveAfter` is about 90 minutes after create
- [ ] Free trial account: a create without lifetime gets
      `400 trial_auto_stop_required` and the driver's retry with 7200 s
      works; check the exact code and status
- [ ] Sizes: `--cpu 3` gives type `default`; `--cpu 8 --memory 16384` gives
      `large`; on a trial, `large` fails with `403
      trial_machine_class_not_allowed` and placement fails over
- [ ] `Spec.Env` reaches a synchronous and a detached command:
      `farstar exec <id> -- sh -c 'echo $HTTPS_PROXY'` prints the egress
      proxy URL, and so does `/proc/<agent pid>/environ`
- [ ] Commands run as `user` with `HOME=/home/user`; `/tmp` and `/dev/shm`
      are writable by `user` (`test -w`); `/dev/shm` is a tmpfs
- [ ] Bootstrap end to end: the agent binary (several MB, over the 4 MiB
      inline limit) goes through `POST /files/upload-url` and the `PUT`
      needs no `Content-Type` other than `application/octet-stream`; the
      binary's SHA-256 matches; the agent connects to the relay
- [ ] Agent token on boat: bootstrap writes it to `/dev/shm/.farstar`
      through the `/tmp/.farstar-write-*` staging directory and `mv`; the
      file is `0600`, owned by `user`, and no staging directory is left in
      `/tmp`
- [ ] `PUT /files` with `encoding: base64` and a 4 MiB file works (the
      documented limit is 5 MiB after decoding)
- [ ] `POST /files/folder` with `mode: "700"`, `POST /files/permissions`
      with `mode: "600"` and `POST /files/move` with `overwrite: true` take
      these exact bodies (the docs do not show examples)
- [ ] The upload URL host passes the driver dial guard on a real server
      without `FARSTAR_PROVIDER_ALLOW_PRIVATE`
- [ ] A detached start returns at once and the agent keeps running after
      the call, for longer than 10 minutes
- [ ] A synchronous command over 600 s answers `timedOut: true`; a command
      killed by a signal has `exitCode: null`
- [ ] Stop and start: `farstar stop`, `boat info` shows `archived`;
      `farstar start` resumes, the agent is installed again (its files in
      `/tmp` are gone after more than 10 minutes) and reconnects
- [ ] Resume right after a stop: `409 sandbox_stopping` carries
      `Retry-After` and the driver waits it out
- [ ] Delete: `DELETE` with `X-Ascii-Confirm-Delete` answers `202`; a second
      delete of the same id answers `404` (or something the driver treats as
      done: check the code and add it if needed)
- [ ] Snapshot: `farstar` snapshot of a sandbox creates a saved snapshot
      `farstar-<name>-<hex>` that turns `ready`; a create from it works;
      deleting it works; deleting it again answers `404`
- [ ] Error codes: `429 limit_reached` at the concurrency cap (fails over
      as capacity); `429 rate_limited` past the start limit per minute has
      `Retry-After` of at most 60 s; check whether `IP_RATE_LIMIT_EXCEEDED`
      carries `code` at the top level of the body
- [ ] A scope error: an API key without `sandbox.stop` gets `403
      api_key_action_forbidden`; note whether `error.details` names the
      action (the driver reads `scope`, `requiredScope`, `action`)
- [ ] `api_key_sandbox_forbidden` for a sandbox the key cannot see: the
      driver reports `auth`, not `not_found`, so a delete of such a sandbox
      stays queued; decide whether that is right

### OAuth tokens in the driver

- [ ] With an OAuth access token instead of an API key: every driver call
      works with exactly `boat.RequiredScopes` granted
- [ ] An expired access token gets `401 unauthorized` (not 403), so the
      driver asks the token source again
- [ ] `sandbox.delete-own` lets the OAuth app delete the sandboxes it
      created, and `snapshot.read` is enough to create from a saved
      snapshot the app saved
- [ ] A grant that ticks only an organization (no Personal): does a create
      with `noEnv: true` work without naming an environment, or does it need
      `environment`? Does it need `org` (`X-Boat-Org`) when several places
      are ticked (`400 org_required`)?

### Sign in with boat

Needs a boat OAuth app (`boat app create "Farstar check" --redirect-uri
https://<control>/auth/boat/callback`, with and without `--no-secret`) and a
control plane with `FARSTAR_PUBLIC_URL` and `FARSTAR_BOAT_CLIENT_ID` set.
See [cloud-auth.md](cloud-auth.md).

- [ ] Endpoints: the docs name `/api/boat/oauth2/...`, but
      `https://boat.dev/.well-known/oauth-authorization-server` lists
      `/api/box/oauth2/...` and issuer `https://boat.dev`. Check which
      ones work; set `FARSTAR_BOAT_*_URL` or change the defaults
- [ ] `farstar login --boat --api-url https://<control>`: the browser goes
      to boat, the consent screen lists exactly `account.read` and
      `boat.RequiredScopes` (no `host`, `billing.write` or environment
      scope), and after Allow the CLI prints the boat display name and
      saves a key; `farstar whoami` works and `farstar connections list`
      shows a healthy `boat` connection
- [ ] boat's redirect carries `iss=https://boat.dev` (what Farstar
      expects from the authorize URL's origin), or no `iss` at all
- [ ] The token answer lists the granted scopes in `scope` with spaces, and
      `expires_in` is 3600
- [ ] `GET /me` returns `user.id`, stable across sign-ins and logins with
      another method (GitHub, Google, e-mail) of the same account
- [ ] Untick `exec` on the consent screen: the CLI fails with a message
      that names `exec`, and `boat app list` shows the app not connected
      (Farstar revoked the grant)
- [ ] Cancel on the consent screen: the CLI says the sign-in was cancelled
- [ ] Wait over an hour (or set `connection_oauth.expires_at` to now) and
      create a sandbox: Farstar refreshes once, `refreshed_at` is set, and
      boat keeps the app connected
- [ ] Two control replicas, token expired, many creates at once on both:
      exactly one refresh (count `refreshed_at` changes and boat's app
      log), and the app stays connected
- [ ] `boat app disconnect "Farstar check"`, then any call: the error says
      "sign in with boat again", the connection shows `NEEDS_SIGN_IN`, and
      `farstar login --boat` heals it in place
- [ ] Revoke: `POST /auth/revoke` with the token form Farstar sends
      (`token`, `token_type_hint=refresh_token`, `client_id`,
      `client_secret`) ends the grant; `POST /auth/boat/disconnect`
      shows the app disconnected in `boat app list`
- [ ] A lost refresh answer: re-sending the same refresh request within a
      minute returns the same pair (hard to force; at least confirm with
      two identical `curl` refreshes a few seconds apart)
- [ ] A no-secret app: sign-in and refresh work with `client_id` only

## Known gaps to fix before or during the run

- [ ] `REVIEW.md`: the remaining high findings (CRIT-4, the agent token
      readable in `/proc/<pid>/environ`, fixed 2026-11-28: the token goes in
      a file the agent deletes)
- [ ] The egress token lasts the sandbox's life and cannot be rotated
- [x] Desktop scopes cannot be minted through `CreateSandboxToken` (fixed
      2026-11-28: `desktop` and `desktop:view` are allowed)
- [ ] CLI `exec` parses the stream itself for `reason`; move it into
      `agentapi.Client` (2026-11-28: `agentapi.Client.ExecStream` now returns
      an `*agentapi.ExecError` with `Reason` and `TimedOut()`; the CLI's
      `execStream` still has to switch to it)
- [ ] `exec` buffers stdin; `cp` handles single files only (2026-11-28: `cp`
      copies directories both ways, as a tar stream through the files and
      exec APIs; tested against the in-process agent on macOS. `exec` stdin
      is unchanged)
- [ ] `cp` of a directory on Daytona and E2B images (needs `tar` in the
      image), and a download on Windows (symbolic links need the right to
      create them there)
- [ ] `TestAgentReconnects` does not actually close the connection
- [ ] `FARSTAR_CLICKHOUSE_URL` is documented but unused (2026-11-28: removed
      from `docs/configuration.md` and `farstar local`; Go never parsed it.
      Still wired in Helm, Compose and `infra/README.md`)
- [ ] `preview` does not work over an SSH login
- [x] `openLocalRepo` and the `sendRepo` hint name `farstar opencode` even
      when called from `farstar t3` (fixed 2026-11-28: the repository message
      names no command, and from `t3` the directory hint leaves out
      `--no-attach` and the opencode docs)
- [ ] `preview --open` on Linux: the link opens through a 0600 redirect page
      in `~/.cache/farstar/open`, so the token is not in the browser's
      arguments. Check that `xdg-open` opens the page in a browser (not an
      editor) on a common desktop
- [ ] A preview page on one port calling another port of the same sandbox
      with the preview cookie (allowed since 2026-11-28; unit test only):
      check it in a real browser over HTTPS, including that the app's own
      CORS headers are still needed
- [ ] The relay logs "agent tunnel replaced" on every reconnect; decide
      whether an unexpected replacement should raise an alert
- [ ] `farstar create` without `--image` fails with `invalid image ""` on
      Docker: pick a default image or make it a usage error
- [ ] The CLI still parses the exec stream itself; switch it to
      `agentapi.Client.ExecStream` and its `ExecError`
- [ ] `GOOS=windows go build ./...` fails in `internal/agent`

Integration run on 2026-11-28 after the review fixes (macOS, OrbStack,
`farstar local`, real binary): full Go suite with a real Postgres, both SDK
checks and `helm lint` green. Worked for real: create, exec, the agent token
file gone after start, secret through the proxy, non-allowed host refused,
directory `cp` both ways, stop/start, snapshot, delete.

Real boat run on 2026-11-28 (local server, the FarStar OAuth app, the
owner's boat account): `farstar login --boat` signed in through the browser,
the tenant and its `boat` connection were created, and the conformance probe
passed create (1.9 s), exec, write_file and delete on a real sandbox. The
agent step failed as expected, because a boat sandbox cannot reach a relay
on a laptop. `/auth/boat/disconnect` revoked the grant (boat showed 0
connected accounts after). Still to run on a deployed server: the agent
connecting, a token refresh after an hour, stop and resume, snapshots.

- [ ] A sign-in started on another host name than `FARSTAR_PUBLIC_URL` is
      now redirected to the public origin first (found in the run above;
      fixed, no test yet)

## Operating a public server

Tenant limits, suspension, deletion, takedowns, the audit trail and the
trusted proxy header ([operating.md](operating.md)) were added on
2026-11-28 and tested with the fake provider, the in-process agent and
relay, the egress proxy's test harness and a real Postgres (`go test -race`
for `internal/control`, `internal/relay`, `internal/egress` and
`cmd/farstar`). Not yet verified for real:

- [ ] Suspension against a real provider: the reconciler stops Daytona and
      E2B sandboxes and deletes boat sandboxes (boat cannot stop), and the
      relay closes the agent tunnels of a suspended tenant in a deployment
      with separate relay replicas (relay mode with its own
      `FARSTAR_DATABASE_URL`)
- [ ] Deletion against real providers and a real boat.dev account: every
      provider sandbox gone, snapshots deleted at the provider, the boat
      grant revoked (`/oauth/revoke`), and a retry after a provider outage
- [ ] `--force` deletion of a tenant whose boat grant was revoked by the
      user (the provider deletes then fail with an auth error)
- [ ] Traffic counting and the allowance with several relay and egress
      replicas behind a load balancer: totals in `tenant_traffic` match what
      a client moved within a few percent, and the overshoot stays within
      about 10 seconds of traffic
- [ ] The API rate limit with two or more control-plane replicas under
      load (unit-tested with two limiters on one database only)
- [ ] `FARSTAR_TRUSTED_PROXY_HEADER=Fly-Client-IP` on Fly.io, and
      `X-Forwarded-For` with the right hop count behind a Kubernetes ingress:
      the audit trail shows the real client addresses
- [ ] `POST /auth/account/delete` from the editor plugins and the CLI (no
      client calls it yet)
- [ ] Limits on a long-lived database with many tenants: `tenants list`
      runs one query per tenant for the 30-day usage, which is slow with
      thousands of tenants; `tenant_traffic` and `audit_events` are never
      pruned
- [ ] The defaults suggested for a public server in operating.md, against
      real usage

Gaps to close before sign-in is open to everyone (not needed for a demo
with a few users):

- [ ] Snapshots have no per-tenant limit
- [ ] Nothing alerts when a tenant deletion is stuck (the error only shows
      in `farstar server tenants show`)
- [ ] A new sign-up can hold as many warm-pool sandboxes as its
      running-sandbox limit allows: cap pools for signed-in tenants
- [ ] Prune `tenant_traffic` and `audit_events`
- [ ] Make `tenants list` fast with thousands of tenants

## opencode plugin

What `plugins/opencode` was not verified against for real (see
[opencode-plugin.md](opencode-plugin.md)). Its unit tests use fakes; the local
end-to-end run used `farstar local` with Docker and a sandbox opencode whose
providers were all denied by policy.

- [ ] Sign in with boat through the real Farstar Cloud (`https://api.farstar.sh`)
      from `/connect` → Farstar → "Sign in with boat": the browser opens, boat's
      consent screen, the loopback page says "Signed in", and the credential is
      listed as "Farstar (<name>)"
- [ ] Removing the Farstar credential in opencode calls `/auth/revoke` and the
      key stops working
- [ ] After `/auth/boat/disconnect` (or revoking the app at boat), the next task
      says "sign in with boat again" and a new sign-in heals it
- [ ] A boat trial or empty wallet: the quota/credit message appears as one
      sentence and no session is left behind
- [ ] A real model turn in the sandbox with an Anthropic API key stored as
      secret `opencode-anthropic` (header `x-api-key`, raw): the request goes
      through the egress proxy and succeeds; repeat for OpenAI and OpenRouter
      (bearer)
- [ ] The sandbox opencode lists models for the provider with only the
      provider host allowed (no models.dev access); if not, add the catalog host
      to `allowHosts` or set `OPENCODE_DISABLE_MODELS_FETCH`
- [ ] The sandbox opencode never runs the signed-out free model
      (`OPENCODE_DISABLE_FREE_MODELS=1` plus the `provider.use opencode deny`
      policy in `OPENCODE_CONFIG_CONTENT`), also when the repository's own
      `opencode.json` allows providers
- [ ] The parent agent (a real model) chooses the `cloud` subagent by itself for
      a delegated task, and opencode reports the child's result to the parent
- [ ] A long sandbox turn (over 10 minutes) through the bridge: the SSE
      keepalive comments keep opencode's openai-compatible client from timing out
- [ ] A remote permission prompt during a real turn shows in the child; `allow`,
      `always` and `deny reason` reach the remote; the TUI toast and sound fire
- [ ] A remote question (form) is answered from the child
- [ ] Esc on the local child interrupts the remote turn; the next message starts
      a new remote turn and nothing is sent twice
- [ ] Opencode retrying a model call after a dropped network stream (kill the
      connection mid-turn): one remote prompt, one answer
- [ ] Compaction of a long cloud child: answered by the plugin, the remote keeps
      its history
- [ ] The consent dialog in the TUI (`farstar.consent` event) appears and its
      answer is remembered across restarts
- [ ] `/farstar-runs` in the TUI: open, bring back, stop and end
- [ ] OpenCode Desktop: the plugin's GUI part loads from the global config
- [ ] Desktop: "New Farstar sandbox" is listed as stopped, picking it creates
      the sandbox, then opens an empty session on it; nothing is created before
- [ ] Desktop: a run's server entry connects lazily, its sessions are listed,
      and `reconnect()` works after an idle stop
- [ ] Desktop: toasts and system notifications for needs-input, finished and
      failed; whether Desktop lists server-part commands (`/farstar`)
- [ ] Desktop: whether the mirrored path (the local repository's absolute path)
      is what Desktop's UI needs to open a session on the sandbox server
- [ ] On boat: the mirrored path (`/Users/...`) is created with `sudo -n` as
      user `user`; opencode installs into `/home/user/.farstar/opencode/2.4.1`
- [ ] On boat: after an idle stop (`/tmp` emptied), continuing in the child
      resumes the session, the agent restarts `opencode serve` with the same
      password, and the remote session is still there
- [ ] On boat: `/farstar stop all` and `/farstar end all` against real sandboxes;
      `/farstar status` shows state and age
- [ ] `farstar attach NAME` and `farstar pull NAME` from the CLI on a session the
      plugin started (same conventions; not run)
- [ ] A Farstar server that is down at opencode startup does not delay startup,
      and the first task says it cannot reach it
- [ ] A local opencode that is not in a git repository, or has no commits: the
      task answers with the git message
- [ ] A subscription (OAuth) Anthropic or OpenAI login in opencode: the task
      answers that it is not supported and names the API-key alternative
- [ ] Windows: the plugin refuses with its message

First production deploy on 2026-11-28 (Alchemy stage `prod`: Fly `iad`, one
Machine per role, Neon, Cloudflare DNS; commit c1132c4 plus the registry
fix in `infra/src/image.ts`). Worked for real against boat with the owner's
account: sign-in at `https://api.farstar.sh`, the conformance probe including
the agent connecting through `relay.farstar.sh` (2.4 s), create in 5 s, exec,
a secret through `egress.farstar.sh` (200), a non-allowed host refused, stop
and start (the agent is reinstalled), delete. Not yet run on production: a
session from the opencode plugin, a real model turn through the secret
proxy, a token refresh after an hour, snapshots and environments on boat,
public ports under `farstar.run`, the limits and operator commands.

- [ ] The Alchemy-created Neon project runs at a fixed 1 compute unit; the
      project resource has no setting for it
- [ ] An empty hand-made Neon project named `farstar` is left over from
      before the deploy; delete it, then give the managed one that name

## opencode plugin 0.2.0

0.2.0 replaced the bridge model, the `cloud` subagent and child-session
prompts with real remote sessions (see [opencode-plugin.md](opencode-plugin.md));
the 0.1.0 items above about the bridge, the child session, compaction,
`/farstar-runs` and the TUI consent dialog no longer apply. Ran on 2026-11-28
against `farstar local` (Docker) and isolated `opencode serve` 2.4.1 and
2.4.2, without a model and without Desktop. Still to check for real:

- [ ] OpenCode Desktop 2.4.2: the checklist at the end of
      [opencode-plugin.md](opencode-plugin.md#checking-it-in-opencode-desktop-242)
- [ ] Desktop: what the host does when `connect()` resolves false for "New
      Farstar sandbox" after the sandbox was made (the new entry's tab should
      open; no error for the "New" entry)
- [ ] Desktop: what the host does when `reconnect()` rejects for a stopped
      sandbox (the entry should turn `stopped`, not loop or stay `failed`)
- [ ] Desktop: the entry's `cover` (state and reason) renders in a routed tab
- [ ] Desktop: a 2.4.1 sandbox server is not shown as "incompatible" by Desktop
      2.4.2
- [ ] Desktop: the consent and "Start a Farstar sandbox?" dialogs, and a
      notification click opening the remote session
- [ ] A real model turn in a remote session opened from Desktop, with a key
      stored as secret `opencode-anthropic` (and OpenAI, OpenRouter)
- [ ] The local agent (a real model) choosing `farstar_delegate` by itself;
      the tool's progress lines in the TUI and Desktop
- [ ] A remote permission prompt during a delegated task: the tool result says
      the agent waits; the user answers in the remote session; the later
      report arrives in the local session
- [ ] A delegated task longer than `wait_minutes`: "still running", then the
      report and notification when it finishes
- [ ] The opencode permission prompt for `farstar_share_api_key` in the TUI and
      in Desktop: its wording, "always" remembered
- [ ] The TUI: `/farstar open NAME`'s command in a second terminal opens the
      remote session interactively (only its `api` form was run)
- [ ] Idle stop for real: after `autoStopMinutes` with Desktop connected, the
      sandbox stops (Desktop's open event stream does not keep it awake), the
      entry turns stopped, and picking it resumes
- [ ] On boat: the mirrored path, opencode install, and resume after an idle
      stop, as in the 0.1.0 items above

## opencode plugin 0.3.0: ChatGPT subscription and model choice

Ran on 2026-11-28 without a real subscription and without any request to
OpenAI's hosts: an isolated opencode 2.4.1 (Linux, Docker) behind the real
`internal/egress` proxy code in a harness whose dialer sent every upstream to
a scripted fake of the Codex API; and `farstar local` (Docker) with an
isolated macOS opencode 2.4.1 running the plugin with a made-up ChatGPT
login, sending no prompt. Still to check for real:

- [ ] A real ChatGPT "Codex browser" login: a remote turn answers through
      `chatgpt.com`, and the egress audit shows `opencode-openai-subscription`
      swapped
- [ ] The same with "Sign in with ChatGPT" (`chatgpt-token-sharing`, host
      `api.openai.com`)
- [ ] The real access token's lifetime, and what the real API answers for an
      expired token (the fake answered 401 with an "expired" message)
- [ ] A rotation by opencode's own refresh reaching a running sandbox within
      a minute, on Farstar Cloud (separate egress process: plus 5 s cache)
- [ ] The expired-login sentence after the machine slept past the expiry,
      in the delegate result, the local session and the remote session
- [ ] Desktop: the model list (`dialogs.select`), the subscription consent
      dialog, and the confirmation naming the model and the subscription
- [ ] A delegated task (`farstar_delegate` with and without `model`) and
      `/farstar --model … <task>` on the subscription end to end (only the
      refusals and argument parsing were run)
- [ ] Desktop: the open session's model is used when its picker shows one
      the session has not sent with yet (`composer.model()`)
- [ ] OpenAI's terms for using a ChatGPT plan from a cloud sandbox

