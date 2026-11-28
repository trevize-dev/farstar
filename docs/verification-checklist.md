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
- [ ] `farstar create --snapshot ""` reports `invalid image ""` instead of a
      usage error; `farstar snapshot ID` without `--name` could pick a default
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
- [ ] Docker snapshots copy the build sandbox's environment variables,
      including its (dead) egress token: strip it at snapshot time, then check
      an image for leftovers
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
      on each start: clean it up
- [ ] `go mod tidy` (embedded-postgres and `x/sys` are still marked indirect)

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
- [ ] The `t3` exit event carries empty `session` and `detached` fields from
      the shared opencode event type: remove or fill them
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
- [ ] Add `FARSTAR_ENCRYPTION_KEYS` to Helm, Compose and the Alchemy stack
      (they still use the single legacy key, which keeps working)

## Providers and deployment

- [ ] Daytona live: create, exec, files, stop/start, snapshot, failover
- [ ] E2B live: the same
- [ ] `docker` and `host` are refused on a server without
      `FARSTAR_MACHINE_PROVIDERS`
- [ ] Any cloud deploy (Alchemy stack was only type-checked, Helm only linted)
- [ ] `farstar forward` and `farstar opencode` against a TLS relay behind a
      proxy that offers HTTP/2 (the HTTP/1.1 fix was tested without TLS)
- [ ] Desktop stream viewed in a real browser
- [ ] The site on the live domain, including `go get farstar.sh/farstar`

## Known gaps to fix before or during the run

- [ ] `REVIEW.md`: CRIT-4 (agent token readable in `/proc/<pid>/environ`) and
      the remaining high findings
- [ ] The egress token lasts the sandbox's life and cannot be rotated
- [ ] Desktop scopes cannot be minted through `CreateSandboxToken`
- [ ] CLI `exec` parses the stream itself for `reason`; move it into
      `agentapi.Client`
- [ ] `exec` buffers stdin; `cp` handles single files only
- [ ] `TestAgentReconnects` does not actually close the connection
- [ ] `FARSTAR_CLICKHOUSE_URL` is documented but unused
- [ ] `preview` does not work over an SSH login
- [ ] `openLocalRepo` and the `sendRepo` hint name `farstar opencode` even
      when called from `farstar t3`
