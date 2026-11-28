# Farstar Codebase Review

Comprehensive review of the Farstar repository covering **bugs**, **security issues**, **best practices**, and **architecture** across all subsystems:

- Control plane, server entrypoints, token & tunnel (`cmd/farstar`, `internal/control`, `internal/token`, `internal/tunnel`)
- Egress secret proxy (`internal/egress`)
- Relay, in-sandbox agent, agent API & desktop streaming (`cmd/farstar-agent`, `internal/relay`, `internal/agent`, `internal/agentapi`, `internal/desktop`)
- Sandbox providers & CLI (`internal/provider/{docker,e2b,daytona}`, `internal/cli`)
- SDKs, infrastructure, deployment & site (`sdk/typescript`, `sdk/python`, `infra`, `deploy`, `Dockerfile`, `site`)

Static check run: `go vet ./...` passed cleanly.

---

## Executive Summary & Architectural Strengths

Farstar has a clean, minimal, and thoughtfully documented core design:
- Offline-verifiable Ed25519 sandbox tokens (`internal/token`) keep the relay and egress proxy decoupled from control-plane outages.
- Dual `control` / `data` yamux tunnels prevent large transfers and video streams from blocking commands and terminals.
- Per-grant name-constrained MITM CAs, `net.Dialer.Control` SSRF double-checking, `DisableCompression: true`, fail-closed `206`/encoding handling, and `Got1xxResponse` scrubbing in `internal/egress` reflect a strong security model.
- Clear threat-model and operational documentation (`docs/`, `internal/egress/README.md`).

The review identified **5 Critical** issues, **~26 High** issues, **~35 Medium** issues, and **~20 Low / Architecture** items that should be addressed before multi-tenant or production rollout.

---

## 1. Critical Findings

- [x] **[CRIT-1] (not a bug: the Alpine base image ships `/etc/ssl/certs/ca-certificates.crt`; checked 2026-11-28)**
  - Original finding: **[CRIT-1] Missing `ca-certificates` in Runtime Container Image Breaks All Outbound TLS**
  - **Category:** Bug / Operational Readiness
  - **Location:** [Dockerfile](Dockerfile#L50-L66)
  - **Mechanics:** The runtime stage uses bare `FROM alpine:${ALPINE_VERSION}` and never installs `ca-certificates` or copies `/etc/ssl/certs/ca-certificates.crt` from the `golang:...-alpine` build stage. With `CGO_ENABLED=0`, every outbound TLS connection (`control` -> provider APIs / managed Postgres / relay, `egress` -> upstream HTTPS APIs / Postgres) fails with `x509: certificate signed by unknown authority`.
  - **Fix:** Add `RUN apk add --no-cache ca-certificates` or `COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt`.

- [x] **[CRIT-2] (fixed 2026-11-28: `docker` and `host` are off unless the operator lists them in `FARSTAR_MACHINE_PROVIDERS`; `farstar local` enables both. Tenant-supplied `host`/`network` are still accepted once enabled, which is intended for a single-user server.)**
  - Original finding: **[CRIT-2] Unrestricted `docker` Provider Allows Host Daemon Access, `DOCKER_HOST` Abuse, and `--network host`**
  - **Category:** Security
  - **Location:** [cmd/farstar/wiring.go](cmd/farstar/wiring.go#L18-L21), [internal/control/services.go](internal/control/services.go#L86-L100), [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L102-L120), [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L212-L214)
  - **Mechanics:** `farstar server` unconditionally registers the `docker` driver. Any authenticated tenant can create a `docker` connection:
    1. Empty credentials `{}` target the control-plane host's own Docker daemon.
    2. `credentials["host"]` sets `DOCKER_HOST=<attacker-value>`, allowing `ssh://`, arbitrary Unix sockets, or internal TCP Docker endpoints.
    3. `credentials["network"] = "host"` passes `--network host` to `docker create`, exposing host loopback/internal services (Postgres, relay peers, cloud metadata).
  - **Fix:** Disable the `docker` provider by default in server mode behind an explicit operator flag; when enabled, disallow tenant-supplied `host` and `network` values (or restrict them to operator allowlists).

- [x] **[CRIT-3] Multi-Tenant Relay OOM & Goroutine Exhaustion DoS via Unbounded Agent Streams**
  - **Category:** Security (DoS / Tenant Isolation)
  - **Location:** [internal/relay/relay.go](internal/relay/relay.go#L270-L284), [internal/relay/relay.go](internal/relay/relay.go#L378-L398)
  - **Mechanics:** Any compromised sandbox holds a valid `agent`-scoped token on the shared relay:
    1. `acceptReauth` spawns `go r.serveReauth(...)` for every agent-opened stream with no concurrency or rate limit.
    2. `serveReauth` runs `http.ReadRequest(bufio.NewReader(st))` with **no header size limit**, enabling a single rogue stream to OOM-kill the relay for all tenants.
    3. `upgrade()` calls `http.ReadResponse(br, req)` with no header size bound and `json.NewDecoder(resp.Body).Decode(&eb)` with no `io.LimitReader`.
  - **Fix:** Wrap `st` in `io.LimitReader(st, 64<<10)` in `serveReauth`, bound concurrent/rate-limited reauth streams per tunnel (e.g., 1–2), and cap headers and error body reads (`64 KiB`) in `upgrade()`.

- [ ] **[CRIT-4] `FARSTAR_TOKEN` Remains Exposed in `/proc/<pid>/environ`, Enabling Silent Tunnel Hijacking**
  - **Category:** Security (Credential Exposure / Privilege Escalation)
  - **Location:** [cmd/farstar-agent/main.go](cmd/farstar-agent/main.go#L30-L33), [internal/relay/relay.go](internal/relay/relay.go#L430-L432)
  - **Mechanics:** `os.Unsetenv("FARSTAR_TOKEN")` only updates Go's in-process environment slice—it does **not** clear Linux's kernel `envp` backing `/proc/<pid>/environ`. Any same-UID process in the sandbox (e.g., launched with `exec` scope) can read `/proc/<agent_pid>/environ`, recover the `agent` token, connect to `/agent/connect`, and silently evict the genuine agent (`if old := classes[class]; old != nil { _ = old.Close() }`) to intercept all subsequent sandbox traffic (`exec`, `files`, `pty`, `ports`, `desktop`, `token`).
  - **Fix:** Pass the initial token via stdin pipe, inherited FD, or a `0600` tmpfs file that `farstar-agent` reads and immediately unlinks at startup (and isolate the agent UID where possible). Audit/detect unexpected tunnel replacements at the relay.

- [x] **[CRIT-5] `dialPort` Uses `http.DefaultTransport` (HTTP/2 Enabled) for HTTP/1.1 `101 Switching Protocols` Upgrades**
  - **Category:** Bug (Protocol)
  - **Location:** [internal/cli/cli.go](internal/cli/cli.go#L146), [internal/cli/cmd_forward.go](internal/cli/cmd_forward.go#L205-L232)
  - **Mechanics:** `dialPort` uses `s.a.http` (`http.DefaultTransport` with `ForceAttemptHTTP2: true`) to send `Connection: Upgrade` / `Upgrade: farstar-tcp` and expects `101 Switching Protocols`. Against any `https://` relay advertising ALPN `h2` (standard Go `http.Server`, nginx, Caddy, ALB, Cloudflare), HTTP/2 is negotiated where `101` upgrades are forbidden by RFC 9113, breaking `farstar forward` and `farstar opencode`.
  - **Fix:** Use a dedicated HTTP/1.1-only transport (`ForceAttemptHTTP2: false`, empty `TLSNextProto`) in `dialPort`.

---

## 2. High-Severity Security Findings

### Control Plane & Providers

- [ ] **[HIGH-SEC-1] SSRF & Cross-Origin Credential Exfiltration via Provider URLs and Redirects**
  - **Location:** [internal/control/services.go](internal/control/services.go#L70-L114), [internal/control/probe.go](internal/control/probe.go#L50-L53), [internal/provider/e2b/e2b.go](internal/provider/e2b/e2b.go#L98-L111), [internal/provider/e2b/e2b.go](internal/provider/e2b/e2b.go#L155), [internal/provider/e2b/api.go](internal/provider/e2b/api.go#L224-L231), [internal/provider/e2b/envd.go](internal/provider/e2b/envd.go#L118-L148), [internal/provider/daytona/daytona.go](internal/provider/daytona/daytona.go#L103-L122), [internal/provider/daytona/exec.go](internal/provider/daytona/exec.go#L20-L57), [internal/provider/daytona/client.go](internal/provider/daytona/client.go#L252-L262)
  - **Mechanics:**
    1. Tenants can supply arbitrary `http://`/`https://` `api_url` or `domain` values (including `127.0.0.1`, `169.254.169.254`, RFC1918, internal cluster services); up to 500–512 bytes of non-2xx responses are reflected back in `TestConnection`/`PlacementAttempt` errors.
    2. `daytona` stores API-returned `ToolboxProxyURL` unvalidated and sends `Authorization: Bearer <apiKey>` + `X-Daytona-Organization-ID` to it; `e2b/e2b.go:102` allows `?`, `#`, `\` in `domain`; `e2b/envd.go:121` interpolates `id` and `detail.Domain` unvalidated into `https://%d-%s.%s`.
    3. Default `http.Client` redirect handling follows cross-origin redirects without stripping `X-API-Key`, `X-Access-Token`, or `X-Daytona-Organization-ID`.
  - **Fix:** Disable redirects (`http.ErrUseLastResponse`), strictly validate `domain`/`id`/`api_url`/`ToolboxProxyURL`, require `https://` for tenant URLs (or opt-in self-hosted), and apply a `guardedDialer` blocking loopback/private/link-local IPs.

- [x] **[HIGH-SEC-2] Unauthenticated Memory Exhaustion (OOM DoS) on Control-Plane ConnectRPC Endpoints**
  - **Location:** [internal/control/control.go](internal/control/control.go#L264-L283), [cmd/farstar/server.go](cmd/farstar/server.go#L196)
  - **Mechanics:** `buildHandler()` mounts all five Connect services without `connect.WithReadMaxBytes(...)` or `http.MaxBytesHandler`. Connect reads and unmarshals request bodies *before* `authInterceptor` runs, letting unauthenticated multi-GB POSTs OOM the server.
  - **Fix:** Pass `connect.WithReadMaxBytes(1 << 20)` in `buildHandler()` and wrap the handler in `http.MaxBytesHandler`.

- [x] **[HIGH-SEC-3] Docker `Exec` and `WriteFile` Bypass the `farstar.managed=true` Container Boundary**
  - **Location:** [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L455-L493), [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L498-L573)
  - **Mechanics:** `Get`, `Delete`, `Stop`, `Start`, and `Snapshot` verify `info.managed()` via `d.inspect`, but `Exec` and `WriteFile` only run `checkID` regex validation before invoking `docker exec` and `docker cp`, allowing callers to execute commands as root and overwrite files in unmanaged containers on the Docker host.
  - **Fix:** Call `info, perr := d.inspect(ctx, op, id)` at the start of `Exec` and `WriteFile` and pass `info.ID`.

### Egress Proxy

- [x] **[HIGH-SEC-4] Secret Scrubbing Bypass for Prefix/Substring Secrets (Headers & Streaming Bodies)**
  - **Location:** [internal/egress/scrub.go](internal/egress/scrub.go#L80-L119), [internal/egress/swap.go](internal/egress/swap.go#L298-L327)
  - **Mechanics:**
    1. `scrubString` and `scrubName` iterate secrets in slice order rather than longest-first: if `Secrets[0].Value` is a prefix/substring of `Secrets[1].Value`, replacing `Secrets[0]` first mutates the string so `Secrets[1]` no longer matches, leaking the suffix.
    2. In `scrubber.process(false)`, a complete match of a shorter secret at the end of a read chunk is committed immediately without checking whether `data[pos+idx:]` is a proper prefix of a longer secret split across the chunk boundary, leaking the longer secret's remainder.
  - **Fix:** Match longest-first in `scrubString`/`scrubName`; in `scrubber.process(false)`, hold back any match whose suffix reaches the end of `data` and is a proper prefix of a longer secret until more bytes or EOF arrive.
  - **Resolved:** every occurrence of every value (current and retired) is found and overlapping matches are merged into one span, so a value contained in or overlapping another never leaves a remainder (`findSpans` in `scrub.go`, used by `scrubString`, `scrubName` and the streaming scrubber). The stream holds back any span that reaches into the tail that could still start a longer value. Tests: `internal/egress/scrub_test.go`.

- [ ] **[HIGH-SEC-5] Missing Hostname Validation in `parseConnectTarget`: Wildcard Leaf Cert Minting & Authority Bugs**
  - **Location:** [internal/egress/proxy.go](internal/egress/proxy.go#L424-L442), [internal/egress/proxy.go](internal/egress/proxy.go#L770-L795), [internal/egress/grant.go](internal/egress/grant.go#L274-L292), [internal/egress/ca.go](internal/egress/ca.go#L221-L280)
  - **Mechanics:**
    1. `parseConnectTarget` never validates DNS label characters. On any wildcard grant (`*.example.com`), `CONNECT *.example.com:443` passes `HostMatches` and `CA.Permits` and causes `ca.Leaf` to mint a **wildcard leaf cert** (`DNSNames: ["*.example.com"]`); `..example.com` and `a;b.example.com` also pass.
    2. `normalizeHost` strips one trailing dot, so `api.example.com..:443` is double-stripped across `parseConnectTarget` and `HostMatches`, leaving `info.host` with a trailing dot.
    3. `sameAuthority` calls `net.SplitHostPort`, which strips brackets from `[api.example.com]:443` and forwards malformed `Host` headers upstream.
    4. `CONNECT` reads `r.Host` without verifying agreement with `r.URL.Host`.
  - **Fix:** Validate `parseConnectTarget` host as a strict concrete DNS hostname (no `*`, no brackets, no empty labels, not an IP literal, `<= 253` chars); verify `r.URL.Host == r.Host` on `CONNECT`; reject bracketed and double-dotted `Host` headers in `sameAuthority`.

### Relay & Agent

- [ ] **[HIGH-SEC-6] Cross-Sandbox CSRF & Cross-Site WebSocket Hijacking on Preview URLs**
  - **Location:** [internal/relay/relay.go](internal/relay/relay.go#L629-L666)
  - **Mechanics:** `servePreview` performs no `Origin` check when authenticating via `farstar_preview` (`SameSite=Lax`). Unless `PreviewDomain` is on the Public Suffix List, `3000-sandboxA.<domain>` and `8080-sandboxB.<domain>` are same-site, so browsers attach `farstar_preview` to cross-sandbox `POST`/`PUT`/`DELETE` requests and WebSocket upgrades.
  - **Fix:** Enforce scheme+host `sameOrigin` on cookie-authenticated preview WebSockets and state-changing methods; recommend PSL registration for `PreviewDomain`.

- [ ] **[HIGH-SEC-7] Cross-Subdomain Cookie Tossing from Untrusted Preview Apps**
  - **Location:** [internal/relay/relay.go](internal/relay/relay.go#L156-L169), [internal/relay/relay.go](internal/relay/relay.go#L510-L518), [internal/relay/relay.go](internal/relay/relay.go#L629-L637)
  - **Mechanics:** `previewProxy` forwards `Set-Cookie` headers unmodified. A malicious preview can emit `Set-Cookie: farstar_desktop=...; Domain=.example.com; Path=/v1/sandboxes/<victim>/agent/v1/desktop/stream/` (more specific than the relay's `.../desktop/` path) or `farstar_preview=...; Domain=.<previewDomain>` to shadow/fixate cookies (Go's `req.Cookie` returns the first match).
  - **Fix:** Use `__Host-` cookie prefixes when `Secure` is true, narrow `desktopCookie`'s `Path` to `.../desktop/stream/`, and strip `Set-Cookie` headers targeting Farstar cookies or broad `Domain` attributes in `previewProxy.ModifyResponse`.

- [x] **[HIGH-SEC-8] Open Redirect in `servePreview` Token Exchange**
  - **Location:** [internal/relay/relay.go](internal/relay/relay.go#L623-L644)
  - **Mechanics:** A request to `//evil.com/phish?farstar_token=<valid>` causes `u.RequestURI()` to produce `"//evil.com/phish"`, which Go's `http.Redirect` emits verbatim as `Location: //evil.com/phish`. The exchange also runs on non-`GET`/`HEAD` methods.
  - **Fix:** Restrict `?farstar_token=` exchange to `GET`/`HEAD`, clean `u.Path`, and enforce a single leading `/` (rejecting `//` and `/\`).

- [ ] **[HIGH-SEC-9] Plaintext Sandbox Token Broadcast to Unauthenticated DNS Peers**
  - **Location:** [internal/relay/peers.go](internal/relay/peers.go#L52-L67), [internal/relay/peers.go](internal/relay/peers.go#L86-L118), [cmd/farstar/server.go](cmd/farstar/server.go#L145)
  - **Mechanics:** On a local miss, `peerFor` broadcasts the caller's live bearer token simultaneously over plaintext `http://` to every IP returned by `FARSTAR_RELAY_PEER_DNS` (cached 5s) with no mTLS or peer authentication.
  - **Fix:** Authenticate peer-to-peer links with mTLS (or TLS + dedicated peer credential) and avoid broadcasting high-privilege caller tokens during discovery.

- [ ] **[HIGH-SEC-10] Unrestricted Root Filesystem Access & Unbounded Uploads in `ScopeFiles`**
  - **Location:** [internal/agent/handler.go](internal/agent/handler.go#L71-L78), [internal/agent/handler.go](internal/agent/handler.go#L118-L175)
  - **Mechanics:** `putFile` runs `io.Copy(tmp, r.Body)` with no size cap (disk exhaustion DoS). `absPath` permits any absolute path with no root jail or symlink checks, allowing a `files`-only token to overwrite executables (`farstar-agent`, `/bin/sh`, `voxl`, shell profiles) to escalate to `exec`, or recursively delete `/etc`/`/bin`/`/usr` (`DELETE` only blocks exact `"/"`).
  - **Fix:** Enforce a configurable upload cap via `http.MaxBytesReader` (returning `413`); if `ScopeFiles` is meant to stay separate from `ScopeExec`, support `os.Root` confinement and/or unprivileged agent separation.

- [ ] **[HIGH-SEC-11] Unverified Token Adoption on `reauthUnknown` in Agent**
  - **Location:** [internal/agent/token.go](internal/agent/token.go#L148-L182)
  - **Mechanics:** If `reauth(sess, tok)` returns `reauthUnknown` on all tunnels (timeout/network error), `state.replace` still overwrites `s.token = tok` and returns `200 OK`, potentially adopting an unverified/invalid token and cutting off the sandbox on reconnect.
  - **Fix:** Require at least one `reauthAccepted` when live tunnels exist before updating `s.token` (otherwise return `502`/`503` so the control plane retries).

### CLI, SDKs, CI & Helm

- [ ] **[HIGH-SEC-12] Untrusted Sandbox Output Passed to Local `git` & Shell Copy-Paste (`farstar opencode`)**
  - **Location:** [internal/cli/cmd_opencode.go](internal/cli/cmd_opencode.go#L631-L640), [internal/cli/cmd_opencode.go](internal/cli/cmd_opencode.go#L715-L716), [internal/cli/cmd_opencode.go](internal/cli/cmd_opencode.go#L922-L960), [internal/cli/opencode_repo.go](internal/cli/opencode_repo.go#L276-L295), [internal/cli/opencode_repo.go](internal/cli/opencode_repo.go#L317), [internal/cli/opencode_sandbox.go](internal/cli/opencode_sandbox.go#L126-L131)
  - **Mechanics:**
    1. `bringBack` passes unvalidated `base`/`head` from untrusted sandbox stdout directly into local `git cat-file -e <base>^{commit}` and `git branch --list farstar/* --contains <head>` without OID validation or `--`; `fetchBundle` never verifies the fetched branch matches `want`.
    2. When reusing `--sandbox`, `ensureServer` reads `~/.farstar/opencode/password` from the sandbox and prints it verbatim into `OPENCODE_PASSWORD=%s opencode --server %s`, enabling shell metacharacter / ANSI escape injection into copy-paste output.
    3. `probeSandbox` never validates `f.dataDir` (used by `uploadAuth`).
  - **Fix:** Validate `base`/`head` against `^[0-9a-f]{40}([0-9a-f]{24})?$`, verify `r.branchCommit(ctx, name) == want`, validate `pw` against `^[0-9a-f]{48}$`, and validate `f.dataDir` as a clean absolute path without `..` or control characters.

- [ ] **[HIGH-SEC-13] Authority Injection & Token Exfiltration in SDK `previewUrl()` / `preview_url()`**
  - **Location:** [sdk/typescript/src/sandbox.ts](sdk/typescript/src/sandbox.ts#L206-L224), [sdk/python/src/farstar/_relay.py](sdk/python/src/farstar/_relay.py#L91-L110)
  - **Mechanics:** Neither SDK validates `sandboxId` or `previewDomain` before building `${scheme}${port}-${id}.${host}/?farstar_token=...`. Characters such as `@`, `/`, `?`, `#` in `id` or `previewDomain` redirect the URL—and its minted `ports` token—to an attacker host. Python also builds an invalid URL if `preview_domain` includes a scheme (`https://...`), unlike TS.
  - **Fix:** Validate `sandboxId` (`^[a-z0-9]{6,40}$`) and `previewDomain` as a strict hostname in both SDKs, normalizing schemes consistently.

- [ ] **[HIGH-SEC-14] CI Workflow Exposes Production Secrets to Untrusted PR `plan` Runs & Uses Mutable Action Tags**
  - **Location:** [infra/ci/deploy.yml.example](infra/ci/deploy.yml.example#L40-L82), [infra/ci/deploy.yml.example](infra/ci/deploy.yml.example#L134-L164)
  - **Mechanics:** All production keys (`FARSTAR_SIGNING_KEY`, `FARSTAR_ENCRYPTION_KEY`, `FLY_API_TOKEN`, `NEON_API_KEY`, `CLOUDFLARE_API_TOKEN`) are bound in top-level `env:` and available during `pull_request` `plan` (which executes PR-controlled `bun install`, `alchemy.run.ts`, and `Dockerfile`). GitHub Actions use mutable major tags (`@v4`, `@v2`, `@v3`), `pull_request` has no `paths:` filter (blocking prod deploys via shared concurrency group), and `preview-cleanup` orphans resources if the `preview` label is removed prior to close.
  - **Fix:** Move secrets to job/step-level `env:` only where required (gated by manual approval), pin actions to immutable commit SHAs, add `paths:` to `pull_request`, and handle `unlabeled` in `preview-cleanup`.

- [ ] **[HIGH-SEC-15] Single Shared Kubernetes `Secret` Violates Least Privilege & Causes Disruptive Relay Restarts**
  - **Location:** [deploy/helm/farstar/templates/secret.yaml](deploy/helm/farstar/templates/secret.yaml#L1-L23), [deploy/helm/farstar/templates/deployments.yaml](deploy/helm/farstar/templates/deployments.yaml#L31-L40)
  - **Mechanics:** All modes share one `Secret` and one `ServiceAccount`, and every Deployment hashes the entire `secret.yaml` into `checksum/secret`. Rotating `database-url` or `clickhouse-url` (unused by `relay`) forces a rolling restart of all `relay` pods, dropping all live sandbox tunnels.
  - **Fix:** Split Secrets (or per-component secret checksums) and ServiceAccounts by component.

---

## 3. High-Severity Bugs & Concurrency Findings

### Control Plane

- [ ] **[HIGH-BUG-1] Shutdown Race Closes Postgres Before Reconcilers & Egress Tunnels Finish (Potential `WaitGroup` Panic)**
  - **Location:** [cmd/farstar/server.go](cmd/farstar/server.go#L208-L235), [internal/control/control.go](internal/control/control.go#L290-L327), [cmd/farstar/wiring.go](cmd/farstar/wiring.go#L77-L110)
  - **Mechanics:** `runServer` launches `svc.run(ctx)` (`cp.Run`) untracked and calls `cp.Close()` without waiting for `cp.Run` to exit. Because `cp.Run` uses a local `sync.WaitGroup` instead of `s.wg`, `reconcilePools` can call `s.wg.Go` concurrently with `s.wg.Wait()` in `Close()` (causing a `WaitGroup` reuse panic or writing to a closed DB pool). In default `control,relay,egress` mode, `control` closes the shared Postgres pool *before* `egress` closes.
  - **Fix:** Track `svc.run` goroutines with a `WaitGroup` in `runServer` and wait before calling `svc.close()`; close `egress` (via `proxy.Shutdown`) before `control`.

- [ ] **[HIGH-BUG-2] Non-Atomic `claimFromPool` Unclaim-Then-Fail Races with Concurrent Claims and Retries**
  - **Location:** [internal/control/sandbox_service.go](internal/control/sandbox_service.go#L467-L502), [internal/control/store_sandboxes.go](internal/control/store_sandboxes.go#L570-L594)
  - **Mechanics:** When a claimed pooled sandbox has a disconnected agent, `unclaimPooled` sets `unassigned=true` while `state` is still `'running'`, and `failSandbox` runs in a separate transaction. Another concurrent `CreateSandbox` can claim that broken sandbox in between, only for the first caller to fail and delete it at the provider. Idempotent retries during the up-to-5s `agentConnected` check can also receive the broken sandbox, and a lost-race `errNotFound` at line 475 becomes `500 Internal`.
  - **Fix:** Atomically unclaim + fail + queue cleanup in a single transaction, check `agentConnected` before attaching `idempotency_key`, and retry on `errNotFound` after a unique violation.

- [ ] **[HIGH-BUG-3] `checkLiveness` Permanently Orphans Stopped Pool Sandboxes, Ignores `StateError`, and Corrupts Running Docker Sandboxes During Snapshots**
  - **Location:** [internal/control/reconcile.go](internal/control/reconcile.go#L140-L169), [internal/control/store_sandboxes.go](internal/control/store_sandboxes.go#L475-L489), [internal/control/store_sandboxes.go](internal/control/store_sandboxes.go#L667-L686), [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L620-L621), [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L708-L709)
  - **Mechanics:**
    1. Auto-stopped `unassigned` pool sandboxes transition to `state='stopped'` with `unassigned=true`, where `claimPooled`, `staleUnassigned`, `retireUnassigned`, and `DeleteSandbox` all ignore them—leaking the sandbox forever and permanently wedging `DeleteConnection`.
    2. `docker commit` pauses containers during `CreateSnapshot`, and `docker.go:708` maps `"paused"` -> `provider.StateStopped`. Because `checkLiveness` ignores active `lease_until`, it marks a live sandbox `STOPPED`, revoking its egress grant and stopping usage billing while the container resumes running.
    3. `provider.StateError` is unhandled, leaving OOMKilled/errored sandboxes `RUNNING` indefinitely.
  - **Fix:** Skip rows with `lease_until > now()` in `claimLivenessBatch`; fail+cleanup `unassigned` stopped/errored sandboxes instead of `stopSandbox`; include `'stopped'` in pool retirement; handle `provider.StateError`.

- [ ] **[HIGH-BUG-4] TOCTOU State Races & Unfenced `releaseLease` in Lifecycle RPCs**
  - **Location:** [internal/control/sandbox_service.go](internal/control/sandbox_service.go#L640-L792), [internal/control/sandbox_service.go](internal/control/sandbox_service.go#L843-L889), [internal/control/store_sandboxes.go](internal/control/store_sandboxes.go#L420-L430)
  - **Mechanics:** `StopSandbox`, `StartSandbox`, and `CreateSnapshot` check `sb.State` *before* acquiring the lease, never re-check under the lease, and ignore the `applied` boolean returned by `stopSandbox`/`restartSandbox`. `DeleteSandbox` ignores leases, so a racing `StartSandbox` can start a deleted sandbox and return `200 OK` with `state=DELETED`. `releaseLease` clears `lease_until = NULL` unconditionally without a holder token, letting a stalled holder clear another holder's active lease.
  - **Fix:** Add a `lease_token` column verified in `releaseLease`, re-read and validate state inside `withLease`, and check `applied` before returning success.

### Egress Proxy, Desktop, Relay & Agent

- [ ] **[HIGH-BUG-5] Grant CA Leaf Cache 100% Miss for `<= 24h` CAs & Invalid Certs After CA Expiry**
  - **Location:** [internal/egress/ca.go](internal/egress/ca.go#L22), [internal/egress/ca.go](internal/egress/ca.go#L253-L298)
  - **Mechanics:** `Leaf` clamps `notAfter` to `a.cert.NotAfter`, then checks `now.Add(24h).Before(c.Leaf.NotAfter)`. Any CA with `<= 24h` remaining misses on every single `CONNECT`, serializing ECDSA signing under `a.mu.Lock()`. After CA expiry, `Leaf` signs certificates with `NotBefore > NotAfter`. Also `CommonName: host` violates RFC 5280's 64-octet limit for FQDNs `> 64` chars.
  - **Fix:** Reject expired CAs in `Leaf`, reuse leaves already capped at `a.cert.NotAfter` until expiry, clamp `NotBefore >= a.cert.NotBefore`, and omit `CommonName` (or set only when `len(host) <= 64`).

- [ ] **[HIGH-BUG-6] `desktop.Manager` `teardown()` vs `startProc()` Deadlock & `freePort()` TOCTOU / `watchHealth` Leak**
  - **Location:** [internal/desktop/manager.go](internal/desktop/manager.go#L492-L514), [internal/desktop/manager.go](internal/desktop/manager.go#L550-L570), [internal/desktop/manager.go](internal/desktop/manager.go#L682-L758), [internal/desktop/manager.go](internal/desktop/manager.go#L783-L806)
  - **Mechanics:**
    1. No lock synchronizes `startProc`'s `cmd.Start()` with `teardown()`. A process spawned just after `SIGKILL` misses the signal, deadlocking `supervise` (`<-p.done`) and `teardown` (`<-stopped`) forever under `m.opMu`.
    2. `freePort()` releases the socket before `voxl` binds it, and `watchHealth` probes unauthenticated `/healthz` without verifying `voxl`'s identity (risking sending `Authorization: Bearer <VOXL_PASSWORD>` to another process). `watchHealth` is also omitted from `st.wg` and uses `hc.Get(url)` without `st.ctx`.
  - **Fix:** Guard `st.stopping` + `cmd.Start()` with a mutex; track `watchHealth` in `st.wg` using `http.NewRequestWithContext(st.ctx, ...)` and verify `voxl`'s identity before setting `st.ready = true`.

- [ ] **[HIGH-BUG-7] Multi-Replica Relay Split-Brain Across `control` / `data` Classes & Unbounded `peerCache`**
  - **Location:** [internal/relay/peers.go](internal/relay/peers.go#L37-L118), [internal/relay/relay.go](internal/relay/relay.go#L207-L220), [internal/agent/agent.go](internal/agent/agent.go#L51-L57)
  - **Mechanics:**
    1. Behind a load balancer, `ClassControl` and `ClassData` WebSockets can land on different replicas. `peerFor` returns early whenever *any* class is connected locally, forcing `data` traffic onto `control` and defeating class isolation.
    2. `peerCache` has no size limit/eviction (memory leak), no `singleflight` deduplication on misses (fan-out amplification), and `forwardToPeer` evicts cache entries on *any* `503` (including sandbox app 503s or stopped desktops).
  - **Fix:** Check for the requested class in `peerFor` (or add replica affinity on connect); replace `peerCache` with a bounded TTL/LRU cache + `singleflight`; tag relay-generated `503` misses with a dedicated header (`Farstar-Relay-Miss: 1`).

- [ ] **[HIGH-BUG-8] Agent Token Rotation Race with Reconnecting Tunnel & `pty.go` Process-Group / Close Races**
  - **Location:** [internal/agent/agent.go](internal/agent/agent.go#L93-L98), [internal/agent/token.go](internal/agent/token.go#L164-L179), [internal/agent/pty.go](internal/agent/pty.go#L68-L133)
  - **Mechanics:**
    1. If `PUT /v1/token` completes while `serveOnce` is mid-`tunnel.Dial` with `oldToken`, `addTunnel` registers the tunnel without re-authenticating, leaving it pinned to `oldToken`'s expiry.
    2. `pty.go:131` calls `cmd.Process.Kill()` (killing only the shell PID, not `-pgid`, orphaning child processes), does not call `cancel()` when `c.Write` fails, and calls `c.Close` before `cancel()` while the reader goroutine is still active.
  - **Fix:** Pass `dialedToken` to `addTunnel` and immediately `reauth` if `s.token != dialedToken`; kill `-cmd.Process.Pid` in `pty.go`, cancel on write failure, and cancel cleanly before closing.

### Providers, SDKs & Helm

- [ ] **[HIGH-BUG-9] Provider Panics, Data Races, and Docker `Exec` Daemon Misclassification**
  - **Location:** [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L482-L484), [internal/provider/docker/docker.go](internal/provider/docker/docker.go#L520), [internal/provider/docker/cli.go](internal/provider/docker/cli.go#L97-L104), [internal/provider/daytona/exec.go](internal/provider/daytona/exec.go#L54-L57), [internal/provider/daytona/exec.go](internal/provider/daytona/exec.go#L244-L265), [internal/provider/e2b/envd.go](internal/provider/e2b/envd.go#L445-L458)
  - **Mechanics:**
    1. `WriteFile` with `data == nil` panics in `docker` (`io.Copy`) and panics in an unrecovered background goroutine in `daytona`.
    2. `daytona` `toolboxURL` reloads from `sync.Map` and asserts `v.(string)` — panicking if `Delete` ran concurrently.
    3. `e2b` and `daytona` `WriteFile` return on error without waiting for the pipe-writer goroutine to stop reading caller's `data` (data race).
    4. `docker` `isDaemonError` matches `"connection refused"` in container stderr, misclassifying normal failed container commands (`curl`, `nc`, DB clients) as Docker daemon failures (`KindUnavailable`).
  - **Fix:** Guard `data == nil` in both drivers; return constructed URL directly in `rememberToolbox`; close `pr` and wait on `<-done` in `e2b`/`daytona` `WriteFile`; restrict `isDaemonError` to `exit == 125` and specific Docker CLI prefixes.

- [ ] **[HIGH-BUG-10] SDK Wire & Correctness Bugs (TS Terminal Chunking, UTF-8 `execStream`, TS `list()`)**
  - **Location:** [sdk/typescript/src/terminal.ts](sdk/typescript/src/terminal.ts#L51-L57), [sdk/python/src/farstar/types.py](sdk/python/src/farstar/types.py#L469-L472), [sdk/typescript/src/exec.ts](sdk/typescript/src/exec.ts#L151-L172), [sdk/typescript/src/client.ts](sdk/typescript/src/client.ts#L175-L194)
  - **Mechanics:**
    1. TS `Terminal.write()` sends unchunked frames, breaking on writes `> 1 MiB` against the agent's 1 MiB WebSocket frame cap ([internal/agent/pty.go:28](internal/agent/pty.go#L28)); Python chunks at 256 KiB.
    2. Python `ExecEvent.text` decodes each raw chunk independently, corrupting multi-byte UTF-8 codepoints split across chunks; TS `execStream` never flushes its streaming `TextDecoder` on `exit`, dropping trailing invalid bytes.
    3. TS `Sandboxes.list()` has no repeated-`nextPageToken` guard (infinite loop risk) and executes an RPC even when `limit === 0` (and fails to reject negative/`NaN` limits).
  - **Fix:** Chunk TS `Terminal.write()` at 256 KiB; use incremental UTF-8 decoders in Python `ExecStreamDecoder` and flush TS `TextDecoder`s on `exit`; validate `limit` and break on repeated `nextPageToken` in TS `list()`.

- [ ] **[HIGH-BUG-11] Helm Chart Breaks Egress `CONNECT` & Multi-Replica / Rolling-Update Relay**
  - **Location:** [deploy/helm/farstar/templates/ingress.yaml](deploy/helm/farstar/templates/ingress.yaml#L17-L21), [deploy/helm/farstar/templates/_helpers.tpl](deploy/helm/farstar/templates/_helpers.tpl#L105-L112), [deploy/helm/farstar/templates/services.yaml](deploy/helm/farstar/templates/services.yaml#L1-L26), [deploy/helm/farstar/values.yaml](deploy/helm/farstar/values.yaml#L111-L136)
  - **Mechanics:**
    1. `ingress.yaml` exposes `egress` through a standard HTTP `Ingress`, breaking HTTP `CONNECT` forward proxying (contradicting [docs/configuration.md](docs/configuration.md#L43)).
    2. No headless `Service` is created for `relay` and `FARSTAR_RELAY_PEER_DNS` is never injected, breaking `relay.replicaCount > 1` *and* single-replica rolling updates (`maxSurge: 1`).
  - **Fix:** Remove standard HTTP `Ingress` for `egress` (use `Service` `LoadBalancer` / Gateway API `TLSRoute`/`TCPRoute`); add a headless `Service` for `relay` and set `FARSTAR_RELAY_PEER_DNS` automatically.

---

## 4. Medium-Severity Findings

### Control Plane & Server Entrypoint

- [ ] **[MED-CP-1] `CreateSandbox` Idempotency Retry on `DELETED` Sandbox Mints Fresh User Token** — [sandbox_service.go:524-536,798-833](internal/control/sandbox_service.go#L524-L536): `finishCreate` only rejects `stateFailed` and mints a fresh 1h token on `stateDeleted`. `CreateSandboxToken` also fails to clamp expiry to `sb.ExpiresAt` or reject already-expired sandboxes.
- [ ] **[MED-CP-2] Raw Postgres Errors Leaked to Clients** — [sandbox_service.go:693,917](internal/control/sandbox_service.go#L687-L696), [probe.go:99,149](internal/control/probe.go#L99): Store errors are wrapped in `providerError(...)` or placed into `ProbeStep.Error`, bypassing `errorInterceptor` redaction.
- [ ] **[MED-CP-3] Bootstrap Script Symlink Clobbering, Stale `.gz` Overwrite, and Missing `+x` on Reuse** — [bootstrap.go:27-68,137-161,288-313](internal/control/bootstrap.go#L27-L68): Predictable redirections under `/tmp/.farstar/` follow symlinks as root; stale `farstar-agent.gz` overwrites fresh plain uploads; reused matching binaries skip `chmod 755`; missing `sha256sum` silently skips verification.
- [ ] **[MED-CP-4] Unbounded Inputs, O(N²) Dedup & NUL-Byte 500s** — [services.go:221-233](internal/control/services.go#L221-L233), [sandbox_service.go:144-157,203-258,381-394,421-443,612](internal/control/sandbox_service.go#L144-L157): `PutSecret` has no cap on `hosts`; `CreateSandbox` has no cap on `connections`/`secrets`; `ListSandboxes` skips `validateLabels`; NUL bytes in text/JSONB fields cause Postgres `500 Internal` instead of `InvalidArgument`.
- [ ] **[MED-CP-5] `provision` Aborts Failover on `KindUnsupported`, Resets Breaker Before Bootstrap, & Leaks Stuck Sandboxes on DB Errors** — [provision.go:76-89,184-269](internal/control/provision.go#L76-L89): `KindUnsupported` breaks failover instead of continuing; `breakerSuccess` runs before `bootstrap`; early returns on DB errors leave rows stuck in `PENDING`/`PROVISIONING` and make `awaitSettled` return `200 OK` with an unsettled sandbox.
- [ ] **[MED-CP-6] `PutPool` Does Not Trim Excess Warm Sandboxes on Scale-Down or Validate Capabilities** — [services.go:300-360](internal/control/services.go#L300-L360), [reconcile.go:99-136](internal/control/reconcile.go#L99-L136): Reducing `size` (including to `0`) leaves excess sandboxes running until `max_age`; unsupported `gpu`/`region` causes an infinite failure loop every 30s.
- [ ] **[MED-CP-7] `farstar healthcheck` Silently Exits `0` When `FARSTAR_MODES` Is Invalid** — [cmd/farstar/main.go:119-139](cmd/farstar/main.go#L119-L139), [cmd/farstar/server.go:45-60](cmd/farstar/server.go#L45-L60): `loadAddrs()` swallows the `modes()` error and returns `nil`.
- [ ] **[MED-CP-8] `runServer` Bypasses `egress.Proxy.Serve`/`Shutdown`, Shuts Down Sequentially & Leaks on Partial Failure** — [cmd/farstar/server.go:175-236](cmd/farstar/server.go#L175-L236), [cmd/farstar/wiring.go:97-110](cmd/farstar/wiring.go#L97-L110): Loses `egress`'s 5s `ReadHeaderTimeout` / 16 KiB `MaxHeaderBytes` / 2m `IdleTimeout`; sequential `Shutdown` exhausts shared 20s timeout; failed bind on 2nd/3rd listener leaks earlier listeners and DB pools.
- [ ] **[MED-CP-9] `renewToken` Urgent Restart False-Positive & Past-Expiry Token Signing** — [reconcile.go:194-244](internal/control/reconcile.go#L194-L244), [bootstrap.go:83-89,340-388](internal/control/bootstrap.go#L83-L89): `waitAgent` sees `Connected == true` from the old agent before the detached restart kills it; expired sandboxes sign past-expiry tokens and block 90s.
- [ ] **[MED-CP-10] `connHandle.snapshot` `late` Callback Bypasses Panic Recovery & Bulkhead** — [drivers.go:153-169,282-298](internal/control/drivers.go#L153-L169): Calls `sn.DeleteSnapshot` directly outside `safely` and `s.wg`.
- [ ] **[MED-CP-11] `reconcileBatch` (100) Exceeds Per-Connection Bulkhead (64) & Multi-Replica Duplicate Expiry Deletes** — [reconcile.go:21,44-58](internal/control/reconcile.go#L21), [control.go:129](internal/control/control.go#L129): `each()` fans out 100 items against 64 slots; `expiredSandboxes` lacks `SKIP LOCKED` and `deleteSandbox` doesn't report `applied`.

### Egress Proxy

- [ ] **[MED-EG-1] `deflate` Decompression Does Not Drain `resp.Body` (HTTP/2 Trailer Scrubbing Race & Pool Churn)** — [scrub.go:159-162,189-235](internal/egress/scrub.go#L189-L235), [proxy.go:676-719](internal/egress/proxy.go#L676-L719): `zlib`/`flate` return `io.EOF` before `d.src` hits `io.EOF`, racing with HTTP/2 trailing `HEADERS`, preventing HTTP/1.1 keep-alive reuse, and leaking decompressor `Close()`.
- [ ] **[MED-EG-2] SSRF Dial Guard IPv6 Zone-ID Bypass & Missing IANA Special Ranges** — [guard.go:21-58](internal/egress/guard.go#L21-L58): `Prefix.Contains` always returns `false` when `addr.Zone() != ""`; missing `fec0::/10`, `::ffff:0:0:0/96`, `3fff::/20`, `5f00::/16`, `192.88.99.0/24`. Reject any `addr.Zone() != ""`.
- [ ] **[MED-EG-3] `CachedResolver` Revocation Resurrection Race & Cache Stampede** — [resolver.go:81-136](internal/egress/resolver.go#L81-L136): `Forget()` during an in-flight `inner.Resolve()` can be overwritten by the stale result; concurrent misses stampede the DB; `ttl <= 0` churns the map.
- [ ] **[MED-EG-4] `closeConn` Ignored on HTTP/2 Tunnels After Token Expiry / Revocation** — [proxy.go:583-598,644-646](internal/egress/proxy.go#L644-L646): `Connection: close` only works on HTTP/1.1; revoked HTTP/2 tunnels stay open in `p.live` and `p.conns`.
- [ ] **[MED-EG-5] DoS Vectors (Quadratic `partialSuffix`, Unbounded `connectEstablished` Write, Missing Upstream Timeouts & Tunnel Caps)** — [scrub.go:123-141](internal/egress/scrub.go#L123-L141), [proxy.go:155-169,201-221,521-526](internal/egress/proxy.go#L521-L526), [guard.go:112-122](internal/egress/guard.go#L112-L122).
- [ ] **[MED-EG-6] Protocol & Audit Discrepancies (`r.URL.Opaque`, Hop-by-Hop Swap, Missing `ErrorHeader` on `421`)** — [proxy.go:523-526,571,602-608](internal/egress/proxy.go#L602-L608), [swap.go:154-175](internal/egress/swap.go#L154-L175): `r.URL.Opaque` logs empty `rec.Path`; `swapHeaders` swaps `Proxy-Authorization` that `ReverseProxy` strips (false audit records); `421` omits `X-Farstar-Egress-Error`; failed `connectEstablished` write skips auditing.

### Relay, Agent, AgentAPI & Desktop

- [ ] **[MED-RA-1] `sameOrigin` Ignores Scheme & Permits Missing `Origin` on Cookie-Authenticated Desktop GETs** — [relay.go:532-539,571-574](internal/relay/relay.go#L532-L539): Allows `http://` -> `https://` downgrade and cross-origin framing (missing `CSP: frame-ancestors 'self'` and `CORP: same-origin`).
- [ ] **[MED-RA-2] Uncleaned Path Prefix Matching in Relay Scope Enforcement** — [relay.go:464-468,542-544,591-609](internal/relay/relay.go#L591-L609): Raw `..` segments pass `desktop:view` prefix checks (currently stopped only by downstream `ServeMux` redirects). Canonicalize/reject `..` before authz.
- [ ] **[MED-RA-3] `?token=` Query Param Accepted on All Sandbox API Endpoints** — [relay.go:547-552](internal/relay/relay.go#L547-L552): Restrict `?token=` strictly to WebSocket `/v1/pty` and the desktop link exchange redirect.
- [ ] **[MED-RA-4] View-Only Desktop `/ws` Falls Through to Privileged Proxy on Multi-Value `Upgrade` & Loose `viewerCommand`** — [agent/desktop.go:176-181,204-225](internal/agent/desktop.go#L204-L225): Always route `!canControl(r)` `/ws` to `viewerSocket` (never fall through to `d.proxy`), use `httpguts.HeaderValuesContainsToken`, and validate `viewerCommand` args.
- [ ] **[MED-RA-5] Spoofable `Farstar-Relay-Hop` Header & Pre-Scope Peer Fan-Out** — [peers.go:17,38](internal/relay/peers.go#L17), [relay.go:575-608](internal/relay/relay.go#L575-L608): Validate route & scopes before `peerFor`; strip untrusted hop headers on external ingress.
- [ ] **[MED-RA-6] `getFile` Breaks on `/proc`/`/sys` (`Content-Length: 0`) & Hangs Indefinitely on FIFOs** — [agent/handler.go:91-116](internal/agent/handler.go#L91-L116).
- [ ] **[MED-RA-7] Global `Relay.mu` Held Across `yamux.Session.Close()`** — [relay.go:422-434](internal/relay/relay.go#L422-L434), [peers.go:172-180](internal/relay/peers.go#L172-L180).
- [ ] **[MED-RA-8] `viewerSocket` Calls `viewer.Close` Before `cancel()` & `desktop.Manager.Close()` Never Called on `agent.Run` Exit** — [agent/desktop.go:231-285](internal/agent/desktop.go#L284), [agent/agent.go:48-59](internal/agent/agent.go#L48-L59).
- [ ] **[MED-RA-9] `tunnel.Pipe` Terminates Both Directions on First EOF (Breaks TCP Half-Close)** — [tunnel.go:65-79](internal/tunnel/tunnel.go#L65-L79).
- [ ] **[MED-RA-10] `previewProxy` & `agentProxy` Unconditionally Rewrite Query Strings & Cookies** — [relay.go:123-125,161-168,678-686](internal/relay/relay.go#L161-L168): Corrupts non-standard query params (e.g., `;`, bare flags) and drops non-RFC6265 app cookies even when Farstar params/cookies are absent.
- [ ] **[MED-RA-11] `agentapi.Client.ExecStream` Discards `ExecEvent.Reason` & Breaks on Trailing Slash in `RelayURL`** — [agentapi/client.go:40,113-114,240](internal/agentapi/client.go#L40), [agentapi/expose.go:24](internal/agentapi/expose.go#L24).
- [ ] **[MED-RA-12] Desktop `Xvfb` Restart Leaves Stale Lock/Socket & `Display != ""` Breaks `compatible()`; `setsid` Escapes `-pgid`** — [desktop/manager.go:273-278,416-420,586-621](internal/desktop/manager.go#L416-L420).
- [ ] **[MED-RA-13] `exec.go` Overflows Huge `TimeoutSeconds`, Swallows Write Errors & `pty.go:54` Overwrites Caller `TERM`** — [agent/exec.go:25-40,64-68,91-94](internal/agent/exec.go#L64-L68), [agent/pty.go:54](internal/agent/pty.go#L54).

### Providers & CLI

- [ ] **[MED-PC-1] Daytona `validateImage` Dockerfile Injection (`\`, leading `-`, arbitrary `@`)** — [daytona.go:261-287](internal/provider/daytona/daytona.go#L261-L287).
- [ ] **[MED-PC-2] Multipart Header Injection via `\r\n` & Create-Then-`chmod` TOCTOU in E2B and Daytona `WriteFile`** — [e2b/envd.go:427,448,469-487](internal/provider/e2b/envd.go#L427), [daytona/exec.go:229,247,256-279](internal/provider/daytona/exec.go#L229).
- [ ] **[MED-PC-3] Missing `--` in Daytona `sessionCommand` `exec "$@"`** — [daytona/exec.go:115](internal/provider/daytona/exec.go#L115): `cmd[0]` starting with `-` is parsed as an option to `exec` under bash `/bin/sh`.
- [ ] **[MED-PC-4] Daytona `Start` Hangs 10m on `statePaused`, Lexicographical `CreatedAt` Comparison & Unbounded `sync.Map` Leaks (E2B/Daytona)** — [daytona.go:74,486,531-585](internal/provider/daytona/daytona.go#L486), [e2b.go:78](internal/provider/e2b/e2b.go#L78).
- [ ] **[MED-PC-5] Hardcoded Timeouts Override Longer Caller Context Deadlines (Daytona & E2B `call`)** — [daytona.go:371,699,731,777,808](internal/provider/daytona/daytona.go#L371), [e2b/api.go:205](internal/provider/e2b/api.go#L205).
- [ ] **[MED-PC-6] Docker `cli.go:60-66` Drops Successful `docker create` on Context Expiry & `adopt` Race** — [docker/cli.go:60-66](internal/provider/docker/cli.go#L60-L66), [docker/docker.go:247-265,320-333](internal/provider/docker/docker.go#L247-L265).
- [ ] **[MED-PC-7] E2B `readEnvelope` Upfront 32 MiB Allocation & Ignored `End.Error`** — [e2b/envd.go:84-89,364-374,392-403](internal/provider/e2b/envd.go#L364-L374).
- [ ] **[MED-PC-8] `NaN`/`+Inf`/int32 Overflows in Resource & Flag Conversions** — [docker.go:144,215](internal/provider/docker/docker.go#L144), [daytona.go:309,348,354](internal/provider/daytona/daytona.go#L309), [cmd_sandbox.go:118-124](internal/cli/cmd_sandbox.go#L118-L124), [cmd_usage.go:50-54](internal/cli/cmd_usage.go#L50-L54).
- [ ] **[MED-PC-9] CLI `validateAPIURL` & `openSession` Allow Plaintext `http://` & Embedded Userinfo Without Warning** — [cli/config.go:134-140](internal/cli/config.go#L134-L140), [cli/cmd_session.go:146-150](internal/cli/cmd_session.go#L146-L150).
- [ ] **[MED-PC-10] CLI `runPreview` Token in Query/Process Args & Unvalidated Domain in `openBrowser`** — [cli/cmd_session.go:605-633](internal/cli/cmd_session.go#L605-L633), [cli/cmd_forward.go:286-301](internal/cli/cmd_forward.go#L286-L301).
- [ ] **[MED-PC-11] CLI `opencode` `sendRepo` Swallows Upload Errors & `collectScript` Fails Without Git Identity / With GPG Signing** — [cli/cmd_opencode.go:508-523,925](internal/cli/cmd_opencode.go#L508-L523), [cli/opencode_sandbox.go:189-190,218-241](internal/cli/opencode_sandbox.go#L218-L241).
- [ ] **[MED-PC-12] CLI `cp` Download Path Traversal (`/..`), `forward` Unbounded Concurrency / Cancel Leak / `Accept` Deadlock, Unbounded `--json` Buffers & `list` Pagination** — [cli/cmd_session.go:260,477-481](internal/cli/cmd_session.go#L477-L481), [cli/cmd_forward.go:98-122](internal/cli/cmd_forward.go#L98-L122), [cli/cmd_opencode.go:989-1020](internal/cli/cmd_opencode.go#L989-L1020), [cli/cmd_sandbox.go:286-300](internal/cli/cmd_sandbox.go#L286-L300).
- [ ] **[MED-PC-13] Docker Driver Missing Defense-in-Depth (`--pids-limit`, `--memory-swap`)** — [docker/docker.go:200-237](internal/provider/docker/docker.go#L200-L237).

### SDKs, Infra, Deploy & Site

- [ ] **[MED-SDK-1] TS `openTerminal()`: Token in Query String, No 401 Retry, Unwrapped URL Errors, Unclosed Socket on Send Failure** — [sdk/typescript/src/terminal.ts:129-175](sdk/typescript/src/terminal.ts#L129-L175).
- [ ] **[MED-SDK-2] TS `Terminal`: Unhandled Promise Rejection Wedges `queue`/`wait()`, Unbounded `backlog` Leak, Unvalidated `cols`/`rows`** — [sdk/typescript/src/terminal.ts:29,36-48,60-63,107-125](sdk/typescript/src/terminal.ts#L36-L48).
- [ ] **[MED-SDK-3] Python `Terminal`/`AsyncTerminal`: `wait(timeout)` Deadline Bypass (`max(0.0, ...)`), Unwrapped `OSError`, Socket Left Open on Exit, Bypassed `http_client`** — [sdk/python/src/farstar/terminal.py:122-188,219-288](sdk/python/src/farstar/terminal.py#L122-L188), [sdk/python/src/farstar/sandbox.py:467-490,873-899](sdk/python/src/farstar/sandbox.py#L467-L490).
- [ ] **[MED-SDK-4] TS `toProtoDuration()` Can Emit Invalid `nanos: 1_000_000_000` & Uncaught `RangeError`** — [sdk/typescript/src/duration.ts:28-55](sdk/typescript/src/duration.ts#L28-L55).
- [ ] **[MED-SDK-5] Python `_wire.py`: `int64` Precision Loss via Float, Uncaught `OverflowError` in `get_duration`, Uncaught `ValueError` on `>= ±24:00` Offsets** — [sdk/python/src/farstar/_wire.py:68-69,106-113,119-136](sdk/python/src/farstar/_wire.py#L68-L136).
- [ ] **[MED-SDK-6] Both SDKs `waitUntilRunning`: Premature Timeout When `remaining < interval`, `interval <= 0` Busy Loop, TS Pre-Aborted `sleep()` Race** — [sdk/typescript/src/sandbox.ts:82-94,269-291](sdk/typescript/src/sandbox.ts#L269-L291), [sdk/python/src/farstar/sandbox.py:528-542,939-956](sdk/python/src/farstar/sandbox.py#L528-L542).
- [ ] **[MED-SDK-7] TS `readLines()` Uncancelled Stream on Early Exit, Base64 Error Misclassification, `timeout: 0` Divergence** — [sdk/typescript/src/exec.ts:78-99,123-127,166,183-186](sdk/typescript/src/exec.ts#L78-L99), [sdk/python/src/farstar/_relay.py:178-180](sdk/python/src/farstar/_relay.py#L178-L180).
- [ ] **[MED-SDK-8] TS `RelayClient` / `Farstar`: `tokenExpiry` `Invalid Date`, Empty `token`/`baseUrl`, Missing Timeouts, Concurrent 401 Redundant Refreshes (Both SDKs)** — [sdk/typescript/src/relay.ts:31-41,84-156](sdk/typescript/src/relay.ts#L31-L41), [sdk/typescript/src/client.ts:406,427-443](sdk/typescript/src/client.ts#L406).
- [ ] **[MED-SDK-9] Python SDK Wire/Error/Secret Gaps: Missing `Connect-Protocol-Version: 1`, Raw `JSONDecodeError` in `Files.list()`, Untruncated Relay Error Bodies, Silent Empty Response Fabrication, Missing `repr=False` on Credentials/Tokens** — [sdk/python/src/farstar/_transport.py:27-32](sdk/python/src/farstar/_transport.py#L27-L32), [sandbox.py:239,640](sdk/python/src/farstar/sandbox.py#L239), [_relay.py:113-118](sdk/python/src/farstar/_relay.py#L113-L118), [_messages.py:190-323](sdk/python/src/farstar/_messages.py#L190-L323), [types.py:221](sdk/python/src/farstar/types.py#L221).
- [ ] **[MED-OPS-1] Docker Compose Hardening Gaps (`read_only`, `cap_drop`, `no-new-privileges`, Digest Pinning, Raw `${POSTGRES_PASSWORD}` in URL, Plaintext `0.0.0.0` Bind)** — [deploy/compose/docker-compose.yml](deploy/compose/docker-compose.yml#L10-L59).
- [ ] **[MED-OPS-2] Supply-Chain Pinning, Missing `VERSION` Build Arg, Helm `emptyDir.sizeLimit`, Missing `NetworkPolicy` & `control`/`egress` PDBs** — [Dockerfile:12-17,34,50](Dockerfile#L12-L50), [infra/src/image.ts:46-64](infra/src/image.ts#L46-L64), [deploy/helm/farstar/templates/_helpers.tpl:46-49](deploy/helm/farstar/templates/_helpers.tpl#L46-L49), [deployments.yaml:100-102](deploy/helm/farstar/templates/deployments.yaml#L100-L102).
- [ ] **[MED-OPS-3] Site Missing HSTS & `Permissions-Policy` Headers** — [site/_headers](site/_headers#L1-L5).

---

## 5. Low-Severity Findings

- **Control Plane / Token / Tunnel:**
  - `FARSTAR_BOOTSTRAP_API_KEY` lacks minimum entropy check and cannot rotate old keys cleanly ([control.go:217-219](internal/control/control.go#L217-L219), [store.go:57-68](internal/control/store.go#L57-L68)).
  - `egress.go:138-142` skips tenant match when `sandbox.Tenant == ""`; `token.Sign`/`Verify` panic on wrong key length instead of returning an error, and `Verify` doesn't reject `c.Sandbox == ""` ([token.go:69-109](internal/token/token.go#L69-L109)).
  - Docker driver exposes `FARSTAR_TOKEN` in host `argv` (`docker exec --env`, [bootstrap.go:340-343](internal/control/bootstrap.go#L340-L343)).
  - `backToPending` doesn't reset `region` ([store_sandboxes.go:281-298](internal/control/store_sandboxes.go#L281-L298)); `UpdateConnection` doesn't reset breaker on credential update ([services.go:142-165](internal/control/services.go#L142-L165)); `decodeCursor` allows out-of-range Postgres timestamps ([sandbox_service.go:580-591](internal/control/sandbox_service.go#L580-L591)); `tunnel.Dial`/`Accept` leak WebSocket on yamux init error ([tunnel.go:32-50](internal/tunnel/tunnel.go#L32-L50)); `migrate.go:41-43` ignores `pg_advisory_unlock` error on pooled conn; `renewToken` 20s timeout exceeds `s.httpc.Timeout` (10s).
- **Egress Proxy:**
  - `GenerateCA` permits apex `"example.com"` for wildcard-only `"*.example.com"` grants; `ValidateHostPattern` allows `"*.com"` and single-label names ([ca.go:156,188](internal/egress/ca.go#L156), [grant.go:297-314](internal/egress/grant.go#L297-L314)).
  - `checkQuery` skipped when query has any invalid `%` escape ([swap.go:121-132](internal/egress/swap.go#L121-L132)).
  - `Grant.Validate()` allows `< 8`-byte unscrubbable secrets and duplicate `Secret.Name`, and re-runs on every cached request ([grant.go:171-214](internal/egress/grant.go#L171-L214), [proxy.go:366](internal/egress/proxy.go#L366)).
  - `Shutdown(ctx)` swallows server shutdown errors and `intercept` doesn't check `p.draining.Load()` before hijacking ([proxy.go:254-272,512](internal/egress/proxy.go#L254-L272)).
  - Audit path truncation splits multi-byte UTF-8 runes ([proxy.go:499-501](internal/egress/proxy.go#L499-L501)); root CA unnecessarily sent in TLS leaf chain ([ca.go:295](internal/egress/ca.go#L295)); `replayConn.CloseWrite` fallback bypasses `trackedConn.Close()` ([conns.go:92-98](internal/egress/conns.go#L92-L98)); `MemoryResolver` ignores `sandbox.Tenant` ([resolver.go:39-47](internal/egress/resolver.go#L39-L47)).
- **Relay / Agent / Desktop:**
  - `ScopePorts` can dial `voxl`'s loopback port ([agent/handler.go:286-302](internal/agent/handler.go#L286-L302)).
  - `agent.Run` accepts plaintext `http://`/`ws://` relay URLs without warning ([agent.go:41-44](internal/agent/agent.go#L41-L44)).
  - `serveAgentConnect` uses `time.Until` instead of `r.cfg.Now()` ([relay.go:351,363](internal/relay/relay.go#L351)); `relay.New` doesn't validate `len(PublicKey) == 32` at startup.
  - `pty.go:truncate` & `desktop/tail.go` can split multi-byte UTF-8 runes; preview routing mishandles trailing FQDN dot and leading-zero ports (`080-...`); `putFile` creates parent dirs before checking `EISDIR`; `mergeEnv` leaks `FARSTAR_*` agent config env vars to user commands.
- **Providers & CLI:**
  - Unbounded `os.ReadFile` / `cachedOpencodeArchive` download / Docker `WriteFile` spool; `cmd_session.go:533` hardcodes `0o644` ignoring `umask`.
  - Missing unary RPC timeouts and concurrent token-minting thundering herd in CLI ([cli.go:146](internal/cli/cli.go#L146), [config.go:262-278](internal/cli/config.go#L262-L278)).
  - Daytona empty `id` in `Delete`/`Snapshot`, `stateDestroying` mapped to `StateStopped`, overridable `managedBy` label; E2B `resumeTimeout` ignores `d.maxLifetime`; CLI `exec` prints `"timed out after 0s"`, `upload` maps `EACCES` to `not_found`, `opencode` `SIGINT` kills attached client.
- **SDKs, Infra & Site:**
  - Error code & HTTP status mismatches between TS and Python SDKs (`TokenExpiredError`, `SandboxNotConnectedError`, `failed_precondition` 400 vs 412, HTTP 500/504, missing fallback in TS `fromConnectError`).
  - API parity gaps (Python missing `sandboxes.delete(id)`, `list(limit=...)`, `Sandbox.connect(refresh_token=...)`; TS `stop()`/`start()` return `void`, `TokenScope` omits `desktop`/`desktop:view`, `fetchBody` copies every `Uint8Array`, `engines.node >= 20` vs `WebSocket` unflagged in Node 22).
  - `stageLabel()` collision (`live_alice` == `live-alice`) in [infra/src/config.ts:120-131](infra/src/config.ts#L120-L131); `.dockerignore` omits `site/`, `.github/`, `proto/`; stale comments in `Dockerfile` (`busybox wget`) and Helm `values.yaml` (`terminationGracePeriodSeconds: 600` vs server's hardcoded 20s drain); `site/farstar/index.html` missing `<meta name="color-scheme">`.

---

## 6. Architecture & Best-Practice Themes

### 6.1 Contract & Feature Drift
- **Desktop scopes unreachable via Control Plane:** `token` ([token.go:34-39](internal/token/token.go#L34-L39)) and `relay` ([relay.go:464-487](internal/relay/relay.go#L464-L487)) implement `desktop` and `desktop:view`, but `CreateSandboxToken` ([sandbox_service.go:795](internal/control/sandbox_service.go#L795)), [farstar.proto:194](proto/farstar/v1/farstar.proto#L194), and TS `TokenScope` only accept `exec`, `files`, `ports`.
- **Dead / drifting configuration:** `FARSTAR_CLICKHOUSE_URL` is documented in [docs/configuration.md:29](docs/configuration.md#L29) and wired in Helm, but unused in Go. `farstar.proto:136` says `allowed_hosts` only applies with `secrets`, whereas `sandbox_service.go:404` enables egress for `allowed_hosts` alone.
- **Single verify key blocks zero-downtime rotation:** `egress.Config.PublicKeys` supports multiple verify keys, but [cmd/farstar/server.go:76-102](cmd/farstar/server.go#L76-L102) and `relay.Config.PublicKey` only accept one `FARSTAR_VERIFY_KEY`.
- **Hardcoded `providerCredentialKeys` drift:** [drivers.go:28-32](internal/control/drivers.go#L28-L32) omits `docker`'s `network` and `e2b`'s `user`; credential key metadata should be registered by the drivers themselves.

### 6.2 Provider Driver Inconsistency Matrix

| Behavior | `docker` | `e2b` | `daytona` |
|---|---|---|---|
| `Exec` on stopped/paused sandbox | `KindInvalid` | `KindUnavailable` | `KindUnavailable` |
| `Create` idempotency on stopped sandbox | Returns `StateStopped` | Resumes to `StateRunning` | Starts stopped/archived; **hangs on paused** |
| Empty `id` in `Get`/`Delete`/`Exec` | `KindNotFound` (`Delete`: `nil`) | `KindInvalid` | `Get`: `KindNotFound`; `Delete`/`Snapshot`: unvalidated |
| `WriteFile` with `data == nil` | **Panics** | Empty file | **Panics in goroutine** |
| Caller `ctx` longer than default timeout | Respected | `call` capped at 60s | **Always capped** |

**Recommendation:** Document strict invariants in `internal/provider/provider.go`, add a shared conformance test suite across all drivers, and extract shared helpers (`withDefaultTimeout`, `sleep(ctx, d)`, `validateWritePath`, SSRF-guarded HTTP client).

### 6.3 Multi-Replica Scalability & Reliability
- `driverCache` in `control` ([drivers.go:57-73](internal/control/drivers.go#L57-L73)) leaks deleted connections on replicas that didn't serve `DeleteConnection`.
- `ListConnections`, `ListSecrets`, `ListPools`, and `ListSnapshots` are unpaginated (`ListConnections` opens every driver under a global mutex).
- `authInterceptor` and `errorInterceptor` ([control.go:267](internal/control/control.go#L267)) are unary-only; convert to full `connect.Interceptor` before adding any streaming RPC.
- `provider_cleanups` retries forever with no max-attempts/abandonment path, permanently blocking `DeleteConnection` via FK if a provider account is closed.
- `peerResolver` ([server.go:121-150](cmd/farstar/server.go#L121-L150)) holds a mutex across 2s DNS lookups with no failure backoff; `relay` transports lack `MaxIdleConns`/`ResponseHeaderTimeout` and reverse port forwarding has no concurrency cap; `agent.Run` reconnect backoff lacks jitter (thundering herd on relay restart).
- Mixed Go `time.Now()` vs Postgres `now()` comparisons across `control` can misfire under clock skew.

### 6.4 CLI & SDK Consolidation
- Consolidate duplicated TCP forwarding loops in [cmd_forward.go](internal/cli/cmd_forward.go) and [cmd_opencode.go](internal/cli/cmd_opencode.go), and extend `internal/agentapi.Client` with streaming file downloads and typed `ExecError` so the CLI doesn't duplicate relay HTTP logic.
- Align error codes, status mappings, and method signatures across `sdk/typescript` and `sdk/python`.

---

## 7. Prioritized Remediation Roadmap

### P0 — Blockers Before Any Deployment
1. Add `ca-certificates` to [Dockerfile](Dockerfile).
2. Gate the `docker` driver in `farstar server` and enforce `farstar.managed=true` in `docker.Exec`/`WriteFile`.
3. Add body/header/stream caps to `control` (`connect.WithReadMaxBytes`) and `relay` (`serveReauth`, `upgrade`).
4. Switch CLI `dialPort` to an HTTP/1.1-only transport.
5. Stop passing `FARSTAR_TOKEN` via environment variable (`/proc/<pid>/environ`); use pipe/FD/unlinked `0600` tmpfs file.

### P1 — Security & Correctness Hardening
1. Fix egress proxy prefix/substring scrubbing, `parseConnectTarget` DNS validation, `ca.go` leaf cache/expiry, `deflate` draining, IPv6 zone-ID guard, and `CachedResolver` `Forget` race.
2. Fix relay preview CSRF/CSWSH, cookie tossing (`__Host-`), open redirect, peer mTLS/auth, split-brain class routing, and unbounded `peerCache`.
3. Fix control-plane shutdown ordering, atomic `claimFromPool`, `checkLiveness` (lease/pool/`StateError`), fenced leases, and provider SSRF/redirect guards.
4. Fix `desktop.Manager` `teardown`/`startProc` deadlock, `pty.go` `-pgid` kill, agent token rotation race, and `farstar opencode` untrusted sandbox input validation.
5. Fix Helm egress exposure (TCP/TLS-passthrough instead of HTTP `Ingress`), add relay headless `Service` + `FARSTAR_RELAY_PEER_DNS`, and split Kubernetes `Secret`s.

### P2 — SDKs, CI & Architecture Polish
1. Fix SDK `previewUrl` validation, TS `Terminal.write` chunking + queue `.catch()`, UTF-8 `execStream`, `toProtoDuration`, Python `_wire.py` / `Terminal.read`, and `Connect-Protocol-Version: 1`.
2. Fix provider panics/races (`data == nil`, `toolboxURL`, `WriteFile` goroutine sync, Docker `isDaemonError`, Daytona `statePaused`/`validateImage`).
3. Lock down [infra/ci/deploy.yml.example](infra/ci/deploy.yml.example) PR secrets and pin SHAs/digests.
4. Expose `desktop`/`desktop:view` in `CreateSandboxToken`, support multiple `FARSTAR_VERIFY_KEY`s, and add a shared provider conformance suite.
