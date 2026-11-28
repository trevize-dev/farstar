# boat driver

Farstar provider driver for [boat](https://boat.dev), registered as `boat`.

It uses boat's REST API directly (`net/http`, no SDK): `https://boat.dev/api/v1`
([overview](https://docs.boat.dev/api/v1.md), [OpenAPI](https://docs.boat.dev/openapi/boat-v1.yaml)).

## Credentials

| Key       | Required | Meaning                                                                 |
| --------- | -------- | ----------------------------------------------------------------------- |
| `api_key` | yes, without a token source | A boat API key (`boat_...`), sent as a bearer token |
| `api_url` | no       | API base URL. Default `https://boat.dev/api/v1`                         |
| `org`     | no       | Organization id or name whose wallet pays, sent as `X-Boat-Org`         |

For "Sign in with boat" the control plane builds the driver with
`provider.NewWithTokenSource`. The driver then asks the source for a token
before each request. On a 401 it asks once more, passing the rejected token,
and retries the request once. A second 401 is `auth`. The driver never
refreshes a token itself, so the one-refresher rule of boat OAuth stays with
the token source.

`boat.RequiredScopes` lists the scopes the driver uses:
`sandbox.create`, `sandbox.read`, `sandbox.stop`, `sandbox.resume`,
`sandbox.delete-own`, `exec`, `file.write`, `snapshot.read`, `snapshot.write`.
Sign-in asks for these plus `account.read`. A 403 `api_key_action_forbidden`
is `auth`, and the message names the scope: the one boat puts in the error
details, else the one the operation needs.

The HTTP client follows a redirect only on the same origin, so the token
never leaves boat. Signed upload URLs must be `https` (plain `http` only when
`api_url` is `http`) without user info; no token is sent to them and they
never appear in an error.

## Supported features

| Contract         | Status | How |
| ---------------- | ------ | --- |
| `Create`         | yes    | `POST /sandboxes` with `Idempotency-Key`, poll `GET /sandboxes/{id}` until `ready`/`idle`/`running`, then run `true` until it works |
| `Get`            | yes    | `GET /sandboxes/{id}`. `cancelled` is not found |
| `Delete`         | yes    | `DELETE /sandboxes/{id}` with `X-Ascii-Confirm-Delete: <id>`. Missing is fine. Returns when boat accepts it |
| `Exec`           | yes    | `POST /sandboxes/{id}/commands`. Detached commands use `detached: true` and return at once |
| `WriteFile`      | yes    | `PUT /files` (base64) up to 4 MiB, else a signed upload URL; then `/files/permissions` |
| `Stopper`        | yes    | `POST /stop`, poll until `archived`; `POST /resume`, poll, probe |
| `Snapshotter`    | yes    | Saved snapshots: `POST /saved-snapshots`, poll until `ready`; `DELETE /saved-snapshots/{name}` |
| `Forker`         | no     | See below |
| `CustomImage`    | no     | boat starts from its Ubuntu base or a saved snapshot |
| `MemorySnapshot` | no     | Saved snapshots hold the disk only |
| `GPU`            | no     | boat has no GPUs |
| `NativeEgressPolicy` | no | boat has host-enforced network policies, but `Spec` has no rules to pass |
| `MaxLifetime`    | 0      | Auto-stop can be turned off |
| `Regions`        | none   | boat picks the machine |

### Spec mapping

- `Image` is the name of a saved snapshot (or a `bsh_` share code), sent as
  `from`. An OCI reference such as `ubuntu:24.04` is refused as `invalid`.
  Empty means boat's base image (Ubuntu with Docker, root through
  passwordless `sudo`).
- `Snapshot` is a ref from `Snapshot` and wins over `Image`.
- `CPU`, `MemoryMB`, `DiskGB` pick the smallest size that fits: `small`
  (2 vCPU, 4 GB, 51 GB), `default` (4, 8, 51), `large` (8, 16, 111), `xlarge`
  (16, 32, 251). GB is read as GiB. More than `xlarge` is `invalid`. No
  resources leave boat's choice (`default`, or the snapshot's size).
- `Lifetime` becomes `ttlSeconds`, rounded up. Zero, or more than boat's 30
  days, sends `ttlSeconds: null`: no auto-stop. Such a sandbox runs (and
  bills) until Farstar stops or deletes it.
- The free trial refuses sandboxes without auto-stop
  (`400 trial_auto_stop_required`). Then a create with no lifetime is sent
  again with 2 hours, under a derived idempotency key. A longer lifetime on a
  trial is `invalid`.
- `AutoStopAfter` is ignored. boat's auto-stop is a deadline from create or
  resume, not idle time, so it cannot express "stop when idle".
- `Region` is ignored: boat has no regions.
- `Labels` are passed on. boat allows 20 labels, keys
  `[A-Za-z0-9][A-Za-z0-9._/-]{0,62}`, values up to 256 bytes. The driver adds
  `managed-by: farstar` and names the sandbox `farstar <farstar-sandbox-id>`.
- `Env` becomes the sandbox's `env`. boat allows 100 variables and 64 KB, and
  reserves some names (`BOAT_ID`, `ASCII_TOKEN`, ...); those are `invalid`.
- Every sandbox is created with `noEnv: true`. The account's environment
  (repositories, secrets, AI logins, the in-sandbox boat API key) never
  reaches it, so code in the sandbox cannot act on the boat account. The
  driver does not use boat environments or boat's AI proxy. Outbound traffic
  goes straight to the internet, or through Farstar's egress proxy when the
  bootstrap sets the proxy variables.

### Idempotent create

boat makes `POST /sandboxes` idempotent with the `Idempotency-Key` header: the
same account, key and body return the first sandbox, for 24 hours. The driver
sends `farstar-<key>` (a SHA-256 when the key is long). A lost answer, a 5xx
or `409 idempotency_in_progress` is retried with the same key. Without a key
nothing is retried. When `Create` fails after boat made the sandbox, the
driver deletes it again (best effort).

### Exec

Commands run as the user `user` in `/home/user`. `sudo` needs no password.
The argv is quoted and run through `sh -c 'exec "$@"'`, never as shell text.
`ExecOptions.Env` becomes assignment prefixes, because the commands API has
no environment field.

boat keeps every command string and its output for 7 days in the command
history. Do not put secrets in argv or `ExecOptions.Env`. Farstar's bootstrap
does not: the agent token goes in a file.

A synchronous command runs for at most 600 s (boat's limit), less when the
context ends sooner. A command that hits it is `unavailable`. A detached
command has no limit and runs under the sandbox user's systemd manager.

A command sent while the sandbox starts waits up to 60 s on boat's side. The
driver also retries `409 sandbox_starting` and `502 sandbox_direct_failed`
with message `sandbox_restoring`, which prove the command did not run. Any
other 502 is returned: the command may have run.

### WriteFile

boat's files API writes only under `/home/user` and `/tmp`, as `user`.

- Up to 4 MiB: `PUT /files` with base64 content. On `413 file_too_large`
  the driver falls back to an upload URL.
- Larger: the data is spooled to a temporary file on the control plane, then
  `POST /files/upload-url` and a `PUT` of the bytes with a known length.
- A mode is set with `POST /files/permissions`.
- A private mode (one that keeps group or others from reading, such as
  `0600`) is written into a fresh `0700` directory under `/tmp`, chmodded
  there, and moved into place with `POST /files/move`.
- A path outside the two roots (such as `/dev/shm/.farstar/...`) is staged
  the same way and moved with `mkdir -p` and `mv` as `user`. If `user` cannot
  write there, the error is `invalid`.

So on boat the agent token file always touches the disk under `/tmp` for a
moment, even when bootstrap puts it in `/dev/shm`.

### Stop, start and snapshots

- Stop saves the disk and then removes the machine. Stopping a stopped
  sandbox is fine. boat keeps the machine about 10 minutes; a resume in that
  window often keeps memory and processes. After that, processes end and
  `/tmp` is empty (snapshots never save `/tmp`, `~/.cache` and a few system
  folders). The Farstar agent lives in `/tmp/.farstar`, so it must be
  installed again after a start.
- A stopped sandbox's disk is kept at least 14 days. After that a resume can
  fail with `409 snapshot_data_expired`, which is `not_found`.
- Start retries `409 sandbox_stopping` after `Retry-After`.
- Snapshots are boat **saved snapshots**: a named, frozen copy of the disk.
  Unlike Docker snapshots (an image of the container filesystem) they hold the
  whole VM disk minus `/tmp` and caches, but no memory and no processes. They
  never expire and survive the source sandbox. Above the plan's included
  count (10 per $20 of plan) each costs $0.056 a day; an empty wallet gives
  `402 credit_required`, which is `capacity`. The ref is
  `farstar-<name>-<random>`, because saving under an existing name replaces
  that snapshot.

### Why no Forker

boat's fork copies the source's newest background snapshot. Files written
since then can be missing, processes are not copied, and `/tmp` (with the
agent) never is. That is not a clone of a running sandbox, so the driver
does not offer it.

## Error kinds

| boat answer | Kind |
| ----------- | ---- |
| `429 rate_limited`, `429 IP_RATE_LIMIT_EXCEEDED` | waited out (Retry-After up to 60 s, 3 times), then `rate_limited` |
| `429 limit_reached`, `member_limit_reached`, `trial_compute_limit_reached` | `capacity` |
| 402 (`billing_required`, `credit_required`, ...) | `capacity` |
| `403 trial_machine_class_not_allowed`, `machine_class_plan_required`, `org_suspended` | `capacity` |
| `503 no_ready_machine` | `capacity` |
| A create that boat cancels, or that disappears while it starts | `capacity` |
| 401, other 403 (scope errors name the scope) | `auth` |
| 404, `snapshot_data_expired` | `not_found` |
| 400, `409 idempotency_key_reused` | `invalid` |
| `409 sandbox_starting`, `machine_not_running`, `sandbox_not_ready`, `sandbox_stopping`, other 409, 5xx | `unavailable` |
| Network errors, timeouts | `unavailable` |

The token never appears in an error.

## Not verified against the live service

The tests run against an in-process fake built from boat's OpenAPI file and
docs. No boat account was used. The open checks are in
[`docs/verification-checklist.md`](../../../docs/verification-checklist.md)
under "boat".
