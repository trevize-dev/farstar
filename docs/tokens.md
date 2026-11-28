# Sandbox tokens

Every credential a sandbox or a client holds is a signed Farstar token (`internal/token`): a sandbox ID, a tenant ID, scopes and an expiry, signed by the control plane with Ed25519. The relay and the egress proxy verify tokens with the public key alone.

| Token | Scope | Held by | Lifetime | Renewed |
|---|---|---|---|---|
| User token | `exec`, `files`, `ports`, `desktop`, `desktop:view` | Your client or SDK | 1 hour by default, 24 hours at most, never past the sandbox's expiry | Call `CreateSandboxToken` again |
| Agent token | `agent` | The agent process in the sandbox | 24 hours, or until the sandbox expires if that is sooner | Automatically, about every 12 hours |
| Egress token | `egress` | The sandbox environment (`HTTPS_PROXY`) | The whole life of the sandbox | Never; revoked through the grant |

## Agent token

The agent uses its token to open its two tunnels to the relay. The relay closes a tunnel when the token it was opened with expires, so a token that was never replaced would cut a sandbox off after a day.

The control plane therefore replaces it while the sandbox runs:

1. A reconciler loop (`renewTokens`) picks every `RUNNING` sandbox whose agent token expires within 12 hours. The expiry is stored on the sandbox row (`agent_token_expires_at`), and rows are claimed with `FOR UPDATE SKIP LOCKED`, so any number of control-plane replicas can run the loop.
2. It signs a new 24-hour agent token and sends it to the agent through the relay: `PUT /v1/sandboxes/{id}/agent/v1/token`. The relay only forwards this request for a caller that itself holds a valid `agent`-scope token for that sandbox. A user token cannot replace the agent's token.
3. The agent re-authenticates each open tunnel: it opens a stream on the tunnel and sends `POST /v1/reauth` with the new token. The relay verifies the token (signature, expiry, `agent` scope, same sandbox) and moves that tunnel's deadline to the new expiry. Nothing reconnects, so commands, terminals and port forwards in flight are not interrupted.
4. The agent keeps the token, in memory, for every later reconnect only when at least one relay accepted it and none refused it. The agent has no key and cannot verify a token itself; the relay does that for it in step 3. A refused token gets `403`. When no relay gave an answer either way, the agent keeps its old token and answers `503`; the loop tries again later.

Why re-authenticate instead of reconnecting: a reconnect would end every stream on the tunnel, which means killing running commands and terminals twice a day.

If a tunnel is down at that moment, it simply dials again with the new token. A tunnel that was being dialed with the old token while the token was replaced is re-authenticated with the new one as soon as it is up. A relay that is an older build without re-authentication never accepts the new token, so the push fails with `503` and the agent is restarted with a fresh token once the old one is close to its expiry (see below).

### When the agent cannot be reached

A push can fail: the agent crashed, the sandbox is unreachable, the relay is down. The loop retries every 5 minutes.

Once less than 2 hours are left (or the token has already expired, at which point the agent is locked out of the relay and can never be handed a token again), the control plane stops waiting and starts the agent again through the provider driver, with a fresh token. This is the same bootstrap as at creation. It does not upload the agent binary again when the sandbox still has the right one, and it replaces the running agent process. Commands started through the old agent process may be killed by that restart, which is why it is the last resort and not the normal path.

Sandboxes created before token renewal existed have no recorded expiry and are renewed on the first pass. Their agents are older builds without the token endpoint, so that first renewal is a restart with the current agent binary.

### Stop and start

A stopped sandbox is not renewed. `StartSandbox` always starts the agent with a fresh token, however long the sandbox was stopped.

### The token stays out of your processes

The agent token never goes into an environment or onto a command line. Any process of the sandbox user can read another process's initial environment from `/proc`, even after the process changed its own, and the docker driver passes the environment on the `docker exec` command line of the server's machine.

Bootstrap writes the token to a fresh file with mode `0600`, in a directory only the sandbox user can enter: `/tmp/.farstar/run`, or `/dev/shm/.farstar` on Daytona and E2B when `/dev/shm` is writable. It starts the agent with the file's path in `FARSTAR_TOKEN_FILE`. The agent reads the file and deletes it before it does anything else. Token files that an earlier start left behind are deleted at the next start. A replaced token is only ever in the agent's memory.

Agents started by older control planes got the token in `FARSTAR_TOKEN`. The agent still reads it when there is no token file, and removes both variables from its environment, so commands and terminals do not inherit them.

This keeps the token out of reach of processes that only read files and process listings. It is not a wall between the agent and code that runs as the same user: such code can read the agent's memory, or the token file in the moment before the agent deletes it. Running the agent as a user of its own would be the next step.

The egress token stays in the sandbox's environment on purpose, as the password in `HTTPS_PROXY` (see below), and so do the CA paths. They give no access to the relay.

## Egress token

The egress token is what a sandbox presents to the egress secret proxy. It reaches the sandbox as the password in `HTTPS_PROXY=https://farstar:<token>@<egress host>`, set in the environment when the provider creates the sandbox.

That placement decides the design. **The environment of a running process cannot be changed from outside.** Any scheme that rotates this token would work for processes started after the rotation and break every process started before it: your long-running dev server, agent loop or shell would start getting `407` from the proxy at some arbitrary moment, with no way to fix it short of a restart. Rewriting a file in the sandbox does not help either, because HTTP clients read the proxy from the environment, not from a file.

So the egress token is issued once and is valid for the whole life of the sandbox: until `expires_at` when the sandbox has a lifetime, and for 10 years otherwise. What every process in the sandbox sees, at any age, is the same `HTTPS_PROXY` value, and it keeps working for as long as the sandbox runs.

The token's own expiry is therefore not what limits it. The grant is:

- The proxy resolves the sandbox's grant from the database for **every** request, including each request inside an open tunnel. There is no grant for a sandbox that is stopped, failed or deleted, and the proxy then answers `403`. With the default resolver cache this takes effect within 5 seconds.
- Deleting a secret removes it from every grant at once.
- The token carries no secret. It only lets its holder send requests through the proxy to the grant's hosts, where the proxy adds the credentials. Nobody can read a secret value with it.

What this does not protect against: an egress token copied out of a sandbox works from anywhere for as long as that sandbox is running. To cut it off, stop or delete the sandbox. Where the provider can restrict a sandbox's outbound network to the proxy, or the proxy listener can be restricted to the provider's addresses, do that as well (see `internal/egress/README.md`, "What the provider's egress policy must add").

The grant's certificate authority, which the sandbox trusts for the proxy's TLS, is valid for the same period as the egress token plus a day. It is fixed at creation too: hosts added to a secret afterwards are not covered by the CA of sandboxes that already exist.

After a stop and start the sandbox has the same environment the provider created it with, so the same egress token. It works again because the sandbox is `RUNNING` again and so has a grant.

## User tokens

What a scope allows:

- `files` reads, writes and deletes any path the sandbox user can reach. It is not limited to a directory. Because it can overwrite programs and shell profiles that later run, treat a `files` token as worth as much as an `exec` token. The agent refuses to delete `/` and the top-level system directories such as `/etc` and `/usr`, as a guard against mistakes, not as a boundary. Uploads larger than `FARSTAR_AGENT_MAX_UPLOAD_BYTES` (2 GiB by default) get `413`.
- `exec` runs commands and terminals as the sandbox user.
- `ports` reaches ports inside the sandbox, and exposes local ports into it.
- `desktop` controls the desktop; `desktop:view` only watches it.

`CreateSandbox` returns a one-hour token with the `exec`, `files` and `ports` scopes. Mint more with `CreateSandboxToken`, for example a `ports`-only token for a preview link or a `desktop:view` token for a watch-only desktop link. A user token never outlives its sandbox, and an expired or deleted sandbox gets none. They are not renewed in place; ask for a new one. An API key is what proves you may.
