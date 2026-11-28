# Daytona driver

Farstar provider driver for [Daytona](https://www.daytona.io), registered as `daytona`.

It uses Daytona's REST API directly (`net/http`, no SDK):

- the control API, `https://app.daytona.io/api` ([OpenAPI](https://www.daytona.io/docs/openapi.json)), for the sandbox lifecycle;
- the toolbox API, `{toolboxProxyUrl}/{sandboxId}` ([OpenAPI](https://www.daytona.io/docs/toolbox-openapi.json)), for `Exec` and `WriteFile`.

This is Daytona's classic API (called "v0" in Daytona's unified SDK). The newer "Daytona 2.0" API at `api.daytona.com` is a different API and is not used.

## Credentials

| Key               | Required | Meaning                                                                                  |
| ----------------- | -------- | ---------------------------------------------------------------------------------------- |
| `api_key`         | yes      | Daytona API key, sent as a bearer token to the control API and the toolbox proxy          |
| `api_url`         | no       | Control API base URL. Default `https://app.daytona.io/api`                                |
| `organization_id` | no       | Sent as `X-Daytona-Organization-ID`. API keys are already bound to one organization       |
| `target`          | no       | Region used when `Spec.Region` is empty (`us`, `eu`, or a dedicated region). Alias: `region` |

The HTTP client follows a redirect only on the same origin, so the API key and
the organization header never go to another host. The toolbox URL the control
API returns is used only when it is an `https` URL (plain `http` only when
`api_url` is `http` too) without user info, query or fragment. Image references
must be plain OCI references (`[registry[:port]/]path[:tag][@digest]`); a
digest must be full length. Timeouts the driver applies (create, state
changes, snapshot, exec, upload) are defaults for a context without a
deadline; a caller's own deadline wins.

## Supported features

| Contract                | Status | How                                                                                      |
| ----------------------- | ------ | ---------------------------------------------------------------------------------------- |
| `Create`                | yes    | `POST /sandbox`, poll `GET /sandbox/{id}` until `started`, then run `true` until it works |
| `Get`                   | yes    | `GET /sandbox/{id}`. A sandbox still listed as `destroyed` is not found                   |
| `Delete`                | yes    | `DELETE /sandbox/{id}`. Missing is fine. Returns when Daytona accepts the delete          |
| `Exec`                  | yes    | One toolbox session per call: create session, exec, delete session                        |
| `WriteFile`             | yes    | Streamed multipart `POST /files/upload-v2`, then `POST /files/permissions` for the mode; a private mode (0600, 0700, 0640) is staged in a 0700 folder (`POST /files/folder`) and moved into place (`POST /files/move`) |
| `Stopper`               | yes    | `POST /sandbox/{id}/stop` and `/start`, polled to completion. Disk is kept                |
| `Snapshotter`           | yes    | `POST /sandbox/{id}/snapshot`, polled until the snapshot is `active`. Filesystem only     |
| `Forker`                | no     | Fork answers 422 on the container sandbox class                                           |
| `CustomImage`           | yes    | `Spec.Image` becomes a declarative build (`FROM <image>`)                                 |
| `MemorySnapshot`        | no     | Memory snapshots and pause are VM-class only (422 on containers)                          |
| `GPU`                   | no     | Daytona wants a GPU count and type list; `Spec.GPU` is refused as unsupported             |
| `NativeEgressPolicy`    | no     | Daytona can enforce network rules on the runner, but `Spec` has no rules to pass          |
| `MaxLifetime`           | 0      | No limit; idle sandboxes are stopped (see auto-stop below)                                |
| `Regions`               | `us`, `eu`, plus the configured `target` | Daytona's shared regions                                |

### Spec mapping

- `Snapshot` is a Daytona snapshot name and wins over `Image`. With neither, Daytona's default snapshot is used (1 vCPU, 1 GiB, 3 GiB).
- `CPU`, `MemoryMB`, `DiskGB` are sent only with `Image`, rounded up to whole cores and GiB. A snapshot fixes its own resources, so they are ignored for `Snapshot` and for the default.
- `Labels` are set as given. The driver adds `managedBy: farstar` (unless the caller set it) and, with an idempotency key, `farstarIdempotencyKey: <hash>`.
- `AutoStopAfter` is rounded up to minutes. Zero leaves Daytona's default of **15 minutes**.
- `Env` and `Region` map to `env` and `target`.

### Idempotent create

With `Spec.IdempotencyKey` the sandbox gets the label `farstarIdempotencyKey` (a hash of the key) and the name `farstar-<hash>`. A retry:

1. lists sandboxes with that label and returns the oldest one that is not destroyed;
2. if the listing shows none, looks the sandbox up by name (the listing is documented as eventually consistent, the name lookup is not);
3. if both miss and the create is refused because the name is taken, returns the sandbox holding the name.

A found sandbox that auto-stopped is started again. A found sandbox is never deleted by `Create`.

### Failed creates leave nothing behind

When `Create` returns an error, a sandbox this call created is deleted again (best effort, 20 s). The contract gives a failed `Create` no way to return an ID, so this is what prevents orphans. Exception: with an idempotency key, when the `POST` itself fails at the network level, nothing is deleted, because a sandbox with that name may belong to a concurrent call. A retry with the same key picks it up.

## Error kinds

| Daytona answer                                                                 | Kind           |
| ------------------------------------------------------------------------------ | -------------- |
| 429                                                                            | `rate_limited` |
| 402, or any status whose message mentions quota, capacity, "limit exceeded", no available runner, insufficient | `capacity` |
| Create accepted, then the sandbox is destroyed with `queueTimedOutAt`/`spotEvictedAt`, or errors with such a reason | `capacity` |
| Create still `pending_build`/`pulling_snapshot` with no runner at the deadline | `capacity`     |
| 401, 403                                                                       | `auth`         |
| 404, 410                                                                       | `not_found`    |
| 400, 422, other 4xx                                                            | `invalid`      |
| 400/422 saying "not supported"; 405, 501                                       | `unsupported`  |
| 400/422 saying the sandbox is not running; 409; 408; 5xx                       | `unavailable`  |
| `build_failed`                                                                 | `invalid`      |
| Network errors, timeouts, cancelled contexts                                   | `unavailable`  |

The wrapped error keeps the HTTP status and Daytona's message. The API key is never part of an error.

## Quirks handled

These come from running Daytona in production and are encoded in the code with comments.

1. **A session exec with top-level `set -e`, `exit` or `return` never returns.** Daytona evaluates the command in a long-lived session shell; changing or ending that shell hangs the call with no error. The driver never hands caller text to the session shell: the argv is quoted and passed to a child `sh -c 'exec "$@"'`. Every `Exec` also has a deadline (the context's, or 10 minutes), and the session is deleted afterwards, which kills a command that is still running. A program name starting with `-` is refused: `exec` would read it as an option, and dash's `exec` has no `--`.
2. **An image ENTRYPOINT without CMD hangs creates.** Daytona runs only the ENTRYPOINT and drops CMD. An entrypoint that exits (such as `tini --` relying on CMD) left creates in `creating` until Daytona's 30 minute job timeout, on some runners only. For `Spec.Image` the driver appends `ENTRYPOINT ["sleep", "infinity"]` to the build. For snapshots it cannot change the entrypoint, so a create is bounded at 10 minutes and the error for a sandbox stuck in `creating` names this cause.
3. **Fork and pause return 422 on the container class.** `Forker` is not implemented and `Fork` / `MemorySnapshot` are false.
4. **Snapshots drop env vars and the entrypoint.** `Snapshot` captures the filesystem only. Pass `Spec.Env` again when creating from a snapshot (the contract already does).
5. **"Started" does not mean the toolbox answers.** `Create` and `Start` run `true` through `Exec` until it succeeds (up to 90 s) before returning.
6. **Quota errors have no fixed status code.** Classification reads the message, and also the sandbox's `errorReason` after an accepted create.
7. **`latest`, `lts`, `stable` and untagged images are refused by Daytona.** They are rejected as `invalid` before anything is created.
8. **409 "state change in progress".** `Delete` retries it, `Stop` and `Start` treat it as "already happening" and keep polling.
9. **A stopped sandbox answers toolbox calls with 400.** That maps to `unavailable`, not `invalid`.
10. **The exec response omits `exitCode` when it is 0**, and older daemons only fill `output`. Both are handled.
11. **Auto-stop ignores work inside the sandbox.** Only toolbox, preview and SSH traffic count as activity. An agent that dials out does not keep the sandbox alive: set `Spec.AutoStopAfter` high enough, or the sandbox stops 15 minutes after the last `Exec`/`WriteFile`. The driver does not send keep-alives.

## Not verified against the live service

The unit tests run against an in-process fake built from the OpenAPI specs. The live test (`TestLive`) was not run when this was written, because no `DAYTONA_API_KEY` was available. Until it has passed, treat these as unverified:

- The whole happy path end to end: create, exec, write file, delete.
- The exact status and message of a duplicate sandbox name (assumed 409, or 400 with "already exists").
- The exact messages of quota and capacity errors. The phrase list in `client.go` is a best guess.
- Whether `runnerId` is visible to a normal API key. If it is not, a slow image build that passes the 10 minute bound is reported as `capacity` instead of `unavailable` (both fail over).
- That a detached command (`runAsync: true`) keeps running after the HTTP call returns, for as long as its session exists.
- That `ENTRYPOINT ["sleep", "infinity"]` in a declarative build is honoured the way it is for pre-built snapshots.
- `upload-v2` on old sandbox daemons. Sandboxes whose daemon predates it would need the older `/files/upload`.
- Whether the toolbox reports stdout and stderr separately on every daemon version. When it does not, everything is in `Stdout`.
- Label key and value limits. The driver's own labels are short and alphanumeric; caller labels are passed through.
- `Snapshot` on a running container (reported to work in 14 to 23 s) and the `includeMemory: false` field on older API versions.
- Rate-limit `Retry-After-*` headers are not read; the control plane decides when to retry.
- The toolbox `POST /files/folder` (with `mode`), `POST /files/move` and `DELETE /files` calls a private-mode `WriteFile` uses.
- That `start` resumes a `paused` sandbox.

Run the live test with:

```sh
DAYTONA_API_KEY=... go test -race -run TestLive -v ./internal/provider/daytona/...
```

Optional: `DAYTONA_API_URL`, `DAYTONA_ORGANIZATION_ID`, `DAYTONA_TARGET`, and `DAYTONA_TEST_SNAPSHOT` or `DAYTONA_TEST_IMAGE`. It deletes the sandbox it creates, also when it fails.
