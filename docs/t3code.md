# T3 Code in a sandbox

`farstar t3` gives a [T3 Code](https://github.com/pingdotgg/t3code) user a
fresh remote environment on demand, instead of a VPS they rent and maintain.
T3 Code is built around running its server on another machine and adding
that machine to the app as an *environment*. Farstar makes the sandbox that
machine: on your own provider account (local Docker, Daytona, E2B or your own
host), one per project or per piece of work if you like.

```
T3 Code app (desktop, or a browser on this machine)
   │  http://127.0.0.1:PORT   (HTTP + WebSocket, T3 Code's own pairing and sessions)
   ▼
farstar t3 ── local port forward ──▶ relay ──▶ agent ──▶ t3 serve --host 127.0.0.1 --port 3773
                                                         (in your checkout, ~/.t3 in the sandbox)
```

Run it from inside a git repository:

```sh
farstar secrets put anthropic --host api.anthropic.com --env ANTHROPIC_API_KEY
farstar t3 --secret anthropic --keep --lifetime 8h
```

What happens, in order:

1. A sandbox is created (or the one named by `--sandbox` is used).
2. Your repository is sent to it exactly as `farstar opencode` does it (same
   code): the commit `HEAD` points at plus uncommitted and untracked changes,
   never ignored files, nothing pushed anywhere. See
   [What is synced](opencode.md#what-is-synced); `--clean` sends committed
   state only.
3. T3 Code's server, pinned to **0.1.13**, is installed if it is not there,
   and started in the checkout: `t3 serve --host 127.0.0.1 --port 3773
   --base-dir ~/.t3 --no-browser --auto-bootstrap-project-from-cwd`. The
   checkout appears in the app as a project.
4. A local port is forwarded to it, the way `farstar forward` does.
5. A one-time pairing link is printed. You add the environment to your app
   with it (Farstar never does this for you).
6. When you press Ctrl-C, the sandbox's work is fetched into a local branch
   `farstar/<your-branch>-<sandbox>` and the sandbox is deleted, unless
   `--keep` or `--sandbox` was given. With `--keep`, T3 Code keeps running in
   the sandbox, with its threads.

## Linking the app

The output looks like this:

```
Sandbox:      sbxk3v…
Directory:    /root/myapp (opened as a T3 Code project)
Environment:  http://127.0.0.1:37412 (T3 Code 0.1.13, environment 7f1c…)
Pairing URL:  http://127.0.0.1:37412/pair#token=…
App link:     t3code://pair?pairingUrl=http%3A%2F%2F127.0.0.1%3A37412%2Fpair%23token%3D…
Expires:      2026-11-28T10:40:00Z (one use; 'farstar t3 pair sbxk3v…' prints a new one)
```

In the **T3 Code desktop app on the same machine**, either:

- open the app link (`open 't3code://pair?…'` on macOS, or click it), or
- go to **Settings → Environments → Add environment** and paste the pairing
  URL; it fills in the host and the pairing code.

Or open the pairing URL in a **browser on this machine**: the server serves
T3 Code's web interface itself.

The pairing code works once and expires (15 minutes by default,
`--pair-ttl`). After pairing, the app holds its own session with the
environment (T3 Code renews it while used, for up to 30 days idle); no Farstar
credential is involved.

**Reconnecting.** The app saves the route `http://127.0.0.1:PORT`. The port is
derived from the sandbox ID (37000–38999) and recorded in the sandbox, so
`farstar t3 --sandbox ID` forwards the same port again and the app reconnects
by itself. If that port is taken, another one is used and a warning says so:
change the environment's route in the app, or free the port and pass
`--local-port`. While no forward runs, the environment shows as offline in the
app; the server and agents keep running in the sandbox.

### Other devices: a public port (`--public`)

```sh
farstar t3 --public --keep
```

publishes T3 Code's server port as a Farstar [public port](public-ports.md):
`https://pp<random>.<preview domain>`, which needs no Farstar token. The relay
passes T3 Code's own `Authorization` headers, cookies and WebSockets through,
so every T3 Code client pairs with it as it would with a VPS that has an HTTPS
name, unmodified. The output adds:

```
Public route (any device, no Farstar token; T3 Code's pairing is the only lock):
  URL:          https://pp….preview.example.com
  Hosted app:   https://app.t3.codes/pair?host=https%3A%2F%2Fpp….preview.example.com&label=Farstar+sbx…#token=…
  Pairing URL:  https://pp….preview.example.com/pair#token=…
  App link:     t3code://pair?pairingUrl=https%3A%2F%2Fpp…%2Fpair%23token%3D…
```

- **Phone or any browser:** open the *Hosted app* link (it is T3 Code's own
  hosted-pairing format, `https://app.t3.codes/pair?host=<origin>#token=<code>`),
  or scan it as a QR code.
- **Desktop or mobile app:** open the *App link*, or *Add environment* and
  paste the pairing URL.

No T3 account is signed in in the sandbox and no T3 Connect host limit
applies. In return the server is on the public internet: anyone with the URL
reaches T3 Code's pairing page and API, and T3 Code's one-time pairing codes
and its sessions are what keep them out, exactly as on a VPS with an open
HTTPS port. Treat pairing links as passwords. T3 Code needs no extra CORS
setting for `app.t3.codes`: its API answers any origin for bearer-token
requests. The apps and `app.t3.codes` need the relay to serve the preview
domain over **HTTPS**; on a plain-HTTP relay only a browser on the same network
can use the link.

The hostname stays the same for the sandbox's life, also across stop and
start, so paired clients reconnect by themselves. `farstar t3 pair ID` prints
fresh links for it; `farstar ports unpublish ID 3773` revokes it (paired clients
are cut off at once); `farstar t3` unpublishes it when it deletes the sandbox.

### Other devices: T3 Connect

The forwarded port listens on `127.0.0.1` of your machine only, so it serves
the desktop app and a browser on this machine. For **the mobile app,
`app.t3.codes` and other machines**, use **T3 Connect**, T3 Code's own route:
the environment signs in to your T3 account and runs Cloudflare's tunnel
client (`cloudflared`), which dials out; your other devices sign in to the
same account and pick the environment. Nothing connects into the sandbox.

```sh
farstar t3 --connect --keep            # a new sandbox, signed in to T3 Connect
farstar t3 connect ID                  # sign in an environment that is already running
farstar t3 disconnect ID               # sign it out again and free the host slot
```

What `--connect` (and `farstar t3 connect`) does, once the server runs:

1. Installs T3 Code's pinned relay client, cloudflared **2026.10.4**, checked
   against the SHA-256 that T3 Code 0.1.13 pins, at the path where T3 Code
   looks for its own managed copy
   (`~/.t3/tools/cloudflared/2026.10.4/linux-<arch>/cloudflared`). T3 Code
   would otherwise ask on a terminal whether to download it.
2. Runs `t3 connect link --headless --base-dir ~/.t3` in the sandbox and shows
   its sign-in prompt on your terminal:

   ```
   Sign in to T3 Connect. Open on any device:
     https://…
   Code: XXXX-XXXX
   Waiting for approval. Expires in N min. Ctrl+C cancels.
   ```

   Open the URL on any device (with 0.1.13 it is on `accounts.t3.codes`,
   which only your device opens, not the sandbox), sign in to your T3
   account and approve the code. (`t3 connect link` is used rather than plain `t3 connect`, which is
   `t3 up --connect` and installs a background service; the server here is
   supervised by Farstar's agent.)
3. Restarts the server, which then links the environment and starts the
   tunnel, and prints what `t3 connect status` reports (`reachable` once the
   tunnel is up).

With `--json` the prompt is an event before `ready`, and the result another:

```json
{"event":"connect_sign_in","sandbox_id":"sbx…","verification_url":"https://…","user_code":"XXXX-XXXX","expires_in_minutes":10,"notice":"The T3 account sign-in is stored in the sandbox (/root/.t3/userdata) and …"}
{"event":"connected","sandbox_id":"sbx…","identity":"you@example.com","reachability":"reachable"}
```

**Know this before you use it:**

- **Your T3 account sign-in is stored in the sandbox**, in
  `~/.t3/userdata`. Everything that runs there (agents included) can use it,
  and snapshots of the sandbox contain it.
- **The sandbox counts against your account's T3 Connect host limit** (3 on a
  free account; more with a linked T3 Chat plan) for as long as it is linked.
- **Disconnect before deleting.** `farstar t3 disconnect ID` runs
  `t3 connect logout` in the sandbox: T3 Connect off, the environment's record
  on T3's relay revoked (which frees the host slot), the stored sign-in
  deleted. When `farstar t3` itself deletes a connected sandbox it does this
  first. It is best effort: if it fails (relay unreachable, sandbox already
  gone), the message says so, and you remove the host on the T3 Connect page
  of your T3 account. `farstar delete` does **not** know about T3 Connect, so
  run `farstar t3 disconnect ID` before it.
- **Network.** The sign-in and the link use HTTPS to `relay.t3.codes` (T3's
  relay) and `clerk.t3.codes` (the Clerk OAuth device-authorization and token
  endpoints). Those names are the build-time configuration of the T3 Code
  0.1.13 release (its relay URL and the host encoded in its Clerk publishable
  key). When the new sandbox has an egress allowlist anyway (`--secret` or
  `--allow-host`), `--connect` adds both hosts and prints that it did; without
  one it adds nothing, because adding hosts would put all of the sandbox's
  HTTPS behind the allowlist. `farstar t3 connect ID` cannot add hosts (they
  are fixed at creation) and refuses a proxied sandbox that lacks them. The
  **tunnel itself** is not HTTPS: cloudflared connects to Cloudflare on
  **TCP and UDP port 7844**, which Farstar's egress proxy (HTTPS on 443 only)
  cannot carry. It works where the sandbox can reach port 7844 directly, which
  is the case for sandboxes without an egress allowlist on providers that do
  not restrict egress (local Docker, for example).

`--preview` additionally prints a **browser link** through a token-protected preview:
`https://3773-<sandbox>.<preview domain>/pair?farstar_token=…#token=…`. The
relay turns the Farstar token into a cookie for that hostname and redirects to
`/pair`; the browser keeps the `#token=` fragment, so T3 Code's web interface
pairs. It works for one browser and T3 Code's web interface served from the
sandbox only; the apps cannot use it (see [Choosing a route](#choosing-a-route)).

## Requirements

**On your machine:** `git`, a Farstar login and a provider connection. The T3
Code desktop app or a browser, to use the environment.

**The sandbox image:** Linux on amd64 or arm64 with **glibc** (T3 Code
publishes no musl build), `/bin/sh`, `tar`, `curl` or `wget`, `sha256sum` or
`shasum`, and `git` or a package manager to install it. The default is
`buildpack-deps:stable-scm`.

**Install.** Unless `t3 --version` on `PATH`, or Farstar's earlier install,
reports 0.1.13, the sandbox downloads `t3-0.1.13-linux-<arch>.tar.gz` (about
180 MB) from GitHub releases, checks it against the SHA-256 from the release's
`SHA256SUMS` built into Farstar, and unpacks it the way T3 Code's own
`install.sh` does, to `~/.t3/runtime/versions/0.1.13/t3`. A sandbox that
cannot reach GitHub gets it from your machine instead (downloaded once into
your user cache directory, then uploaded); `--upload-t3` does that from the
start. A prebuilt image skips all of it:

```dockerfile
FROM buildpack-deps:stable-scm
RUN curl -fsSL https://t3.codes/install.sh | T3CODE_VERSION=0.1.13 T3CODE_INSTALL_BIN_DIR=/usr/local/bin sh
```

## Flags

| Flag | Meaning |
|---|---|
| `--sandbox ID` | Use an existing sandbox; not deleted on exit. Cannot be combined with the flags that describe a new sandbox. |
| `--image`, `--connection`, `--cpu`, `--memory`, `--disk`, `--gpu`, `--lifetime` | As for `farstar create`. |
| `--secret NAME`, `--allow-host HOST` | Egress proxy secrets and extra hosts. See [Credentials](#agent-credentials). |
| `--env KEY=VALUE` | Environment of T3 Code's server, inherited by the agents it starts. Readable in the sandbox and stored with the supervised process: no secrets. |
| `--agent opencode` | Install opencode (pinned, checksummed, the same install as `farstar opencode`) and put it on the server's `PATH`. |
| `--keep` | Do not delete the sandbox on exit. |
| `--clean` | Send committed state only. |
| `--dir PATH` | Checkout directory in the sandbox (default `~/<repository name>`). Unlike opencode, T3 Code does not need the local path. |
| `--port N` | Server port inside the sandbox (default 3773). |
| `--local-port N` | Local port to forward (default: derived from the sandbox ID). |
| `--pair-ttl D` | Lifetime of the printed pairing link (default 15m). |
| `--public` | Publish the server port on a public HTTPS hostname, for the apps and `app.t3.codes` on any device. See [Other devices](#other-devices-a-public-port---public). |
| `--connect` | Sign the environment in to T3 Connect, for other devices. See [Other devices](#other-devices-t3-connect). |
| `--preview` | Also print the browser link through the relay. |
| `--upload-t3` | Download T3 Code here and upload it. |
| `--json` | Machine-readable events, see below. |

Related commands:

- `farstar t3 pair ID [--ttl D] [--preview] [--json]` prints a new pairing link
  for the local port the environment is forwarded on.
- `farstar t3 connect ID` and `farstar t3 disconnect ID [--json]` sign a
  running environment in to T3 Connect and out again.
- `farstar t3 pull ID [--json]` brings the sandbox's work back now, into the
  same `farstar/…` branch, without stopping anything. Run it from the
  repository.

### `--json`

stdout carries two objects, one per line:

```json
{"event":"ready","sandbox_id":"sbx…","url":"http://127.0.0.1:37412","local_port":37412,"pairing_url":"http://127.0.0.1:37412/pair#token=…","app_link":"t3code://pair?pairingUrl=…","pairing_code":"…","pairing_expires_at":"…","environment_id":"…","directory":"/root/myapp","branch":"farstar/main-sbx…","t3_version":"0.1.13","process_mode":"supervised"}
{"event":"exit","sandbox_id":"sbx…","branch":"farstar/main-sbx…","commits":2,"committed_uncommitted":true,"deleted":false}
```

`process_mode` is `supervised` when the Farstar agent runs the server as a
supervised process (restarted when it fails, and after the agent restarts),
and `detached` with an older agent, where it is started with `nohup setsid`
and does not come back after the sandbox restarts. The command never prompts.
Progress goes to stderr (silent with `--json`), results to stdout.

## Agent credentials

T3 Code drives agent CLIs installed **in the environment** (Claude Code, Codex,
opencode, Cursor, Grok, Kiro, Pi and others) and signs in to them there. In a
Farstar sandbox the agents' model traffic leaves the sandbox, so credentials
have to work from there.

### The safe default: Farstar secrets

A secret is stored encrypted by the control plane; the sandbox gets a
placeholder (`fst_ph_…`) in an environment variable and its HTTPS goes
through the egress proxy, which swaps in the real value on requests to the
secret's host and nowhere else. The server and every agent it starts inherit
the placeholders and the proxy settings (`HTTPS_PROXY`, `NODE_USE_ENV_PROXY`,
`NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, …).

A sandbox with secrets reaches only the secrets' hosts and `--allow-host`
hosts. Allow what the agents and T3 Code need besides the model API, for
example the npm registry or GitHub. T3 Code's own background calls (update
checks) are refused unless allowed; that is harmless. `--connect` adds T3
Connect's hosts itself.

**Claude Code** reads `ANTHROPIC_API_KEY` and sends it in the `x-api-key`
header to `api.anthropic.com`. Install it in the image or the sandbox, then:

```sh
farstar secrets put anthropic --host api.anthropic.com --env ANTHROPIC_API_KEY
farstar t3 --secret anthropic --allow-host claude.ai --allow-host downloads.claude.ai --keep
farstar exec ID -- sh -c 'curl -fsSL https://claude.ai/install.sh | bash'   # or bake it into the image
```

In T3 Code, enable Claude under **Settings → Providers** for the environment.
API-key use needs no `claude auth login`.

**Codex** reads `OPENAI_API_KEY`, sent as `Authorization: Bearer` to
`api.openai.com`:

```sh
farstar secrets put openai --host api.openai.com --env OPENAI_API_KEY
farstar t3 --secret openai --allow-host registry.npmjs.org --keep
farstar exec ID -- sh -c 'npm install -g @openai/codex'   # needs Node in the image
```

Then add a Codex instance in **Settings → Providers → Configure manually**.

**opencode** reads the provider's key variable, for example `ANTHROPIC_API_KEY`
as above. Farstar installs it with `--agent opencode`:

```sh
farstar t3 --secret anthropic --agent opencode --keep
```

### What cannot go through the secret proxy

- **Subscription logins** (`claude auth login` with a Claude plan, `codex
  login` / T3 Code's *Connect with ChatGPT*, `opencode auth login` with OAuth,
  Cursor, Grok and other sign-ins). They are OAuth tokens that the CLI
  refreshes itself: the refresh token travels in a request **body**, which the
  proxy does not rewrite, and the CLI stores the new tokens in the sandbox.
  Signing in from T3 Code's provider settings works, but the tokens then
  **live in the sandbox**: readable there, kept in snapshots, gone only when
  the sandbox is deleted. Prefer API keys, or use a sandbox per trusted
  project and delete it.
- Anything signed per request (AWS Bedrock SigV4), and secrets placed in
  request bodies or URL queries.
- Clients that ignore `HTTPS_PROXY` or do not trust the grant CA bypass the
  proxy and hold only a placeholder, so they fail.
- `--env KEY=VALUE` with a real key works, but the key is then readable in the
  sandbox and stored in the supervised process's spec.

None of the agent examples above was run end to end with a real provider key
when this command was written.

## Bringing work back

Exactly as for `farstar opencode` ([Coming back](opencode.md#coming-back)):
uncommitted sandbox changes are committed, the new commits land in
`farstar/<branch>-<sandbox>`, nothing of yours is touched, and a failure keeps
the sandbox. With `farstar t3 pull ID` it happens on demand; on Ctrl-C it
happens at the end. Only the branch checked out in the checkout comes back:
worktrees and branches T3 Code creates for threads stay in the sandbox until
you check them out or merge them there.

## Where state lives in the sandbox

| Path | What |
|---|---|
| `~/.t3/runtime/versions/0.1.13/` | T3 Code, as its installer lays it out |
| `~/.t3/userdata/` | T3 Code's state: SQLite database (projects, threads, sessions, pairing grants), settings, secrets T3 stores (with `--connect`: your T3 Connect sign-in), logs |
| `~/.t3/tools/cloudflared/` | T3 Connect's relay client, with `--connect` |
| `~/<repository>` | The checkout |
| `~/.farstar/t3/session.json` | What Farstar recorded: ports, directory, process mode, environment ID |
| `~/.farstar/t3/serve.log` | Server output in `detached` mode (in `supervised` mode: `GET /agent/v1/processes/t3/logs`) |

Deleting the sandbox deletes all of it (disconnect from T3 Connect first). A
snapshot keeps all of it, including paired sessions, any subscription logins
and the T3 Connect sign-in.

## Troubleshooting

**`T3 Code's server … did not answer` or `exited`** — the end of the server's
log is printed with the error. Keep the sandbox (`--keep`) and read the rest:
`farstar exec ID -- sh -c 'tail -n 100 ~/.farstar/t3/serve.log'`.

**`something that is not T3 Code answers on port 3773`** — pass `--port`.

**`uses musl libc`** — use a glibc image.

**The app shows the environment offline** — no forward is running: run
`farstar t3 --sandbox ID`. If it says the local port is taken, see
[Reconnecting](#linking-the-app).

**The pairing link expired or was used** — `farstar t3 pair ID`.

**Providers show as not installed** — the CLI is not on the server's `PATH`.
Install it in the image, or set **Binary path** in the provider's settings.
Restart the server after installing (`farstar exec ID -- …` the agent's
supervised process can be restarted with `POST /agent/v1/processes/t3/restart`,
or end and rerun `farstar t3 --sandbox ID` after killing it).

**T3 Connect: the sign-in did not complete** — the code expired or was not
approved; run `farstar t3 connect ID` again. **`… may not reach relay.t3.codes`**
— the sandbox has an egress allowlist without T3 Connect's hosts; create a new
one with `farstar t3 --connect`. **Linked but not reachable** — the tunnel
cannot reach Cloudflare on port 7844; check
`farstar exec ID -- ~/.t3/runtime/versions/0.1.13/t3 connect status --base-dir ~/.t3`
and T3's [troubleshooting](https://github.com/pingdotgg/t3code/blob/v0.1.13/docs/user/t3-connect-troubleshooting.md).
**`environment_link_limit_exceeded`** — the account's host limit is reached;
disconnect or deregister another host.

**Requests fail with a proxy error** — with `--secret`, only the secrets'
hosts and `--allow-host` hosts are reachable.

## Choosing a route

| Route | Reaches | Needs | Trust |
|---|---|---|---|
| **Local forward** (always) | The desktop app and a browser on the machine running `farstar t3` | `farstar t3 --sandbox ID` running | Nothing is exposed; the port listens on `127.0.0.1` only |
| **Public port** (`--public`) | Every T3 Code client on any device, including `app.t3.codes` and the mobile app | A preview domain served over HTTPS | The server is reachable by anyone with the URL; T3 Code's pairing and sessions protect it |
| **T3 Connect** (`--connect`) | Every T3 Code client signed in to the same T3 account | A T3 account; outbound TCP/UDP 7844 from the sandbox | Your T3 sign-in lives in the sandbox; the sandbox uses a host slot of the account |

Use the local forward when you work from one machine. Use a public port to
reach the environment from your phone or another computer without putting
your T3 account into the sandbox. Use T3 Connect when the preview domain is not
reachable over HTTPS, or when you want the environment listed in your T3
account next to your other machines. The routes combine: one environment can
have all three.

`--preview` is not a route for the apps: a token-protected preview expects a
Farstar token in `Authorization` or the `farstar_preview` cookie, while T3
Code's clients send their own bearer tokens there. It is kept for opening T3
Code's web interface in one browser.

## Background: how T3 Code's remote model works

Read from [pingdotgg/t3code](https://github.com/pingdotgg/t3code) at commit
`b927b1fd` (2026-11-28, `apps/server` version 0.1.13) and checked against the
real 0.1.13 Linux build; the `t3` CLI help of 0.1.7 was compared too. Sources:
[remote access](https://github.com/pingdotgg/t3code/blob/main/docs/user/remote-access.md),
[install](https://github.com/pingdotgg/t3code/blob/main/docs/user/install.md),
[CLI](https://github.com/pingdotgg/t3code/blob/main/docs/user/cli.md),
[remote architecture](https://github.com/pingdotgg/t3code/blob/main/docs/internals/05_remote.md),
[environment auth](https://github.com/pingdotgg/t3code/blob/main/docs/internals/04_environment-auth.md),
[T3 Connect](https://github.com/pingdotgg/t3code/blob/main/docs/internals/06_t3-connect.md),
`packages/ssh/src/tunnel.ts`, `apps/server/src/cli/{pair,auth}.ts`,
`scripts/install.sh`.

- **Install, headless Linux.** `curl -fsSL https://t3.codes/install.sh | sh`
  downloads `t3-<version>-linux-{x64,arm64}.tar.gz` from GitHub releases,
  verifies it against the release's `SHA256SUMS` and unpacks it to
  `~/.t3/runtime/versions/<version>`; `T3CODE_VERSION` pins. The archive is
  self-contained (its own runtime, web client, `node_modules`), about 180 MB,
  glibc only. `t3 serve` runs the server without a browser; `t3 up` /
  `t3 service install` add a background service (systemd/launchd), which a
  container does not have.
- **State.** `T3CODE_HOME` (`--base-dir`, default `~/.t3`):
  `userdata/` holds a SQLite database (projects, threads, sessions, pairing
  grants), settings, signing keys and logs; `runtime/` the installed versions.
- **One protocol, many routes.** A client talks to one environment over HTTP
  and a WebSocket (`/ws?wsTicket=…&orchestrationProtocol=2`). Direct
  LAN/Tailscale, desktop-managed SSH and T3 Connect only change how the client
  reaches that origin. `GET /.well-known/t3/environment` (no auth) returns the
  environment ID and version.
- **Pairing.** The server mints one-time pairing credentials (`t3 pair`, or
  non-interactively `t3 auth pairing create --base-url URL --ttl --label
  --json`). The pairing URL is `<origin>/pair#token=<credential>` (the secret
  in the fragment); `t3code://pair?pairingUrl=…` opens it in the apps; the
  desktop's *Add environment* dialog takes the URL or host + code. The client
  exchanges the credential at `POST /oauth/token` (or
  `POST /api/auth/browser-session` for a cookie) for a session, then mints
  short-lived WebSocket tickets. A server bound to loopback runs the
  `loopback-browser` policy, which still requires a pairing credential.
- **Who dials whom.** Direct and SSH: the app dials in. T3's own SSH
  integration does exactly what `farstar t3` does: start `t3 serve --host
  127.0.0.1 --port P --base-dir ~/.t3` on the remote, forward a local port,
  pair with `t3 auth pairing create --json`. T3 Connect: the environment
  dials out to T3's relay with the owner's T3 account (Clerk OAuth, device
  code with `--headless`) and gets a managed tunnel hostname that clients
  reach directly; host limits apply per account. The tunnel is cloudflared
  (pinned 2026.10.4 with SHA-256s in `packages/shared/src/relayClient.ts`),
  outbound on TCP/UDP 7844. `t3 connect link` records the link for the next
  server start; `t3 connect logout` disables it, revokes the relay record and
  deletes the sign-in (`unlink` keeps the sign-in). At v0.1.13 the release's
  relay is `https://relay.t3.codes` and its Clerk frontend API
  `clerk.t3.codes` (build-time values, read from the released binary).
- **Hostnames.** Environment identity does not depend on the route, but the
  app saves the route URL, so the URL must stay stable (hence the stable
  local port). The hosted web app and full device video need HTTPS;
  T3 never downgrades a token paired over HTTPS to HTTP.
- **Agents.** T3 Code drives CLIs installed on the environment (Claude Code,
  Codex, Cursor, Grok, opencode, Kiro, Pi, Muse, fx, ACP agents) and finds them
  on the server's `PATH` or a configured binary path. None is bundled in the
  0.1.13 archive. Sign-in happens on the environment: `claude auth login`,
  `codex login` or *Connect with ChatGPT*, or API keys in a provider
  instance's environment variables.
- **Linking environments to each other** (`t3 environment link <address>
  --pairing-code … --access …`, Labs) lets agents on one T3 environment work on
  another. It is server-to-server and needs the same reachable address; it is
  not how the app adds an environment.
