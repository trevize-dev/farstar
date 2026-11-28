# E2B driver

Farstar provider driver for [E2B](https://e2b.dev). Registered as `e2b`.

It talks to E2B over plain `net/http`, with no SDK and no dependency outside
the standard library:

- **Control API** (`https://api.<domain>`, header `X-API-Key`) for sandbox
  lifecycle.
- **envd**, the daemon in every sandbox, at
  `https://49983-<sandboxID>.<domain>` (header `X-Access-Token`), for running a
  command and writing a file. Commands use envd's Connect RPC
  `process.Process/Start` (server streaming, JSON codec), implemented by hand
  in `envd.go`. Files use `POST /files` (multipart, streamed).

## Credentials

| Key       | Required | Default                | Meaning |
| --------- | -------- | ---------------------- | ------- |
| `api_key` | yes      |                        | E2B team API key. |
| `domain`  | no       | `e2b.app`              | E2B domain; set for self-hosted E2B. |
| `api_url` | no       | `https://api.<domain>` | Control API base URL. |
| `timeout` | no       | `1h`                   | Sandbox lifetime, a Go duration from `1m` to `24h`. |
| `user`    | no       | `root`                 | Linux user that runs commands and owns written files. |

`timeout` defaults to one hour because that is the limit of E2B's Hobby plan;
a longer value is refused by E2B with 400 (`KindInvalid`) on a plan that does
not allow it. Pro allows up to 24 hours.

## Supported features

| Feature | Supported | How |
| ------- | --------- | --- |
| Create, Get, Delete | yes | `POST /v2/sandboxes`, `GET` and `DELETE /sandboxes/{id}` |
| Exec (stdout, stderr, exit code, env, detach) | yes | envd `process.Process/Start` |
| WriteFile | yes | envd `POST /files`, then `chmod` through Exec |
| Stop / Start (`Stopper`) | yes | pause (`POST /sandboxes/{id}/pause`) and resume (`POST /v2/sandboxes/{id}/connect`); keeps disk and memory |
| Snapshot (`Snapshotter`) | yes | `POST /sandboxes/{id}/snapshots` with memory; `DELETE /templates/{snapshotID}` |
| Fork (`Forker`) | no | E2B has `POST /sandboxes/{id}/fork`; not implemented here |
| Custom OCI image | no | E2B runs templates only |
| GPU, region choice | no | E2B offers neither |
| Native egress policy | no | E2B can restrict egress, but `Spec` has no field for it, so the driver never sets it |

`Capabilities()` reports exactly this, with `MaxLifetime` equal to the
configured `timeout`: E2B kills the sandbox when it passes and the driver
never extends it.

## How Spec maps

| Spec field | E2B |
| ---------- | --- |
| `Image` | `templateID`: a template name or ID. Empty means `base`. |
| `Snapshot` | `templateID`: a snapshot is a template. Takes precedence over `Image`. |
| `CPU` | `cpuCount`. Must be a whole number of at least 1, else `KindInvalid`. E2B accepts only what the template allows (fixed-size templates accept only their own size) and answers 400 otherwise, which is `KindInvalid`. Zero leaves the template default. |
| `MemoryMB` | `memoryMB`. At least 128, else `KindInvalid`. Same template rule as `CPU`. |
| `DiskGB` | **Ignored.** Disk size is set on the template. |
| `GPU` | Refused with `KindUnsupported` when set. |
| `Region` | Refused with `KindUnsupported` when set. |
| `Env` | `envVars`: visible to every command in the sandbox. |
| `Labels` | `metadata`. |
| `IdempotencyKey` | `metadata["farstar-idempotency-key"]`, see below. |
| `AutoStopAfter` | **Ignored.** E2B has no idle detection, only the fixed lifetime. |

Other behaviour worth knowing:

- **Lifetime.** Every sandbox is created with `timeout` = the configured
  lifetime and `autoPause: false`, so it is killed, not paused, when the time
  passes. `Start` gives a resumed sandbox a fresh lifetime.
- **Idempotency.** Before creating, the driver lists running and paused
  sandboxes whose metadata carries the key and returns the oldest one,
  resuming it when paused. After creating it lists again, and if a concurrent
  caller created one too, both pick the oldest and the loser deletes its own.
  Keys outside `[A-Za-z0-9._-]{1,128}` are stored as `sha256-<hex>`. E2B's own
  `Idempotency-Key` header is deliberately not used: it replays the recorded
  response for its retention period, so a retry after the first sandbox was
  deleted would be handed a dead sandbox.
- **Readiness.** `Create` and `Start` return after `true` ran successfully in
  the sandbox (90 second limit). If a sandbox `Create` just made never gets
  there, `Create` deletes it, also when the caller's context already expired.
- **Exec.** The command is executed directly, not through a shell. A
  foreground command is bounded by the context, or by 10 minutes without a
  deadline; the same limit is sent to envd as `Connect-Timeout-Ms`, and envd
  kills the command when it passes. A detached command gets no limit and
  outlives the call. A command killed by a signal reports exit code `-1`.
  Each of stdout and stderr is capped at 16 MiB.
- **WriteFile.** envd creates parent directories and makes `user` the owner.
  envd cannot set permissions on upload, so a non-zero mode is applied with a
  following `chmod`; mode 0 leaves envd's default. Only permission bits are
  applied. A mode that keeps group or others from reading (0600, 0700,
  0640) is never exposed under the default: the file is uploaded into a
  fresh 0700 directory next to the target, given its mode there and moved
  into place (`mkdir`, `chmod`, `mv` through Exec). Paths with control
  characters are refused.
- **Timeouts.** A control API call without a context deadline is limited to
  60 seconds; a caller's own deadline, longer or shorter, wins. Nothing is
  retried inside the driver except the readiness probe.
- **Redirects and hosts.** The HTTP client follows a redirect only on the same
  origin, so the API key and envd tokens never go to another host. The
  `domain` credential, the domain the API returns for a sandbox and the
  sandbox ID must form a plain host name, or the call is refused.
- **Sessions.** The envd access token and sandbox domain are cached in memory
  per sandbox and fetched from `GET /sandboxes/{id}` when missing, so a
  restarted control plane keeps working.

## Error kinds

| Situation | Kind |
| --------- | ---- |
| 429 with a limit message ("maximum number of concurrent E2B sandboxes") | `KindCapacity` |
| `error_code` `sandbox_capacity_unavailable`, `sandbox_placement_timeout`, `sandbox_no_compatible_node` (any status) | `KindCapacity` |
| Any other 429; envd `resource_exhausted` | `KindRateLimited` |
| 401, 403; envd `unauthenticated`, `permission_denied`; missing `api_key` | `KindAuth` |
| 400, 422; 404 for a missing template on Create; envd `invalid_argument`; envd 507 (sandbox disk full) | `KindInvalid` |
| 404 for a sandbox or snapshot; proxy 502 "The sandbox was not found" once the control API confirms it is gone | `KindNotFound` |
| GPU or region requested; 501; envd `unimplemented` | `KindUnsupported` |
| 409, 5xx, network failure, timeout or cancelled context, sandbox paused, envd not reachable | `KindUnavailable` |

The E2B proxy answers "not found" both for a deleted and for a paused
sandbox. The driver asks the control API before reporting `KindNotFound`, and
reports a paused sandbox as `KindUnavailable` ("call Start first").

`Delete` and `DeleteSnapshot` treat 404 as success. `Stop` treats 409 as
success only when the sandbox really is paused.

## Tests

```sh
go test -race ./internal/provider/e2b/...
```

The unit tests run against `httptest` fakes of the control API and of envd
(`fake_test.go`). `TestLive` runs create, exec, write file, read back, detach
and delete against the real service when `E2B_API_KEY` is set (`E2B_DOMAIN`,
`E2B_API_URL` and `E2B_TEMPLATE` are optional) and always deletes its sandbox.

## Not verified against the live service

**Nothing in this driver has been run against real E2B yet.** No API key was
available when it was written, so `TestLive` has never run. Every request
shape was taken from E2B's published sources (below), and the fakes were
written from the same sources, so they cannot catch a misreading. Run
`TestLive` before relying on the driver. In particular, unverified:

1. The hand-written Connect client against a real envd: envelope framing,
   JSON field names (`exitCode`, `exited`), base64 output, the end-of-stream
   message, and that a zero exit code arrives as an absent field.
2. That a detached command keeps running after the stream is closed. The envd
   source starts the process on a background context, and E2B's SDKs rely on
   it, but it was not observed.
3. Running as `root` through `Authorization: Basic base64("root:")` and
   `username=root` on `/files`.
4. Reaching envd at `https://49983-<id>.<domain>` with the `domain` returned
   by the API, on e2b.app and on a self-hosted deployment.
5. The metadata filter on `GET /v2/sandboxes` (`metadata=key=value`,
   `state=running,paused`), and how soon a new sandbox shows up in it. The
   duplicate check after a create depends on that.
6. `cpuCount` and `memoryMB` on create: which templates accept them, and that
   a refusal is a 400.
7. The exact status and wording of quota errors. The 429 "maximum number of
   concurrent E2B sandboxes" text and the `error_code` values come from the
   API server source; other limits (for example a blocked team) may use
   wording or statuses the driver classifies as `KindRateLimited` or
   `KindAuth` instead of `KindCapacity`.
8. Pause, resume and snapshots end to end, including `DELETE /templates/` with
   a snapshot ID that contains a slash and a tag (`team/name:default`), and
   that `DELETE /sandboxes/{id}` removes a paused sandbox.
9. That `true` and `chmod` exist in every template a user picks. They do in
   E2B's `base`.
10. Behaviour over HTTP/2 through E2B's edge. The fakes speak HTTP/1.1.

## Sources

- Control API: `spec/openapi.yml` in `e2b-dev/E2B` (commit `4811446c`).
- envd: `spec/envd/process/process.proto` in `e2b-dev/E2B`, and
  `packages/envd` in `e2b-dev/infra` (commit `75d4fae5`): `internal/api/upload.go`,
  `internal/api/auth.go`, `internal/services/process/start.go`.
- Request shapes, headers and the port: `packages/js-sdk/src` in `e2b-dev/E2B`
  (`connectionConfig.ts`, `api/index.ts`, `envd/api.ts`, `envd/rpc.ts`,
  `sandbox/index.ts`, `sandbox/sandboxApi.ts`, `sandbox/commands/index.ts`,
  `sandbox/filesystem/index.ts`).
- Error statuses and messages: `packages/api/internal` in `e2b-dev/infra`
  (`orchestrator/create_join.go`, `orchestrator/placement_errors.go`,
  `handlers/timeout_helper.go`, `handlers/sandbox_kill.go`) and
  `packages/shared/pkg/proxy/template`.
- Connect protocol: https://connectrpc.com/docs/protocol
