# Sandbox tokens

Every credential a sandbox or a client holds is a signed Farstar token (`internal/token`): a sandbox ID, a tenant ID, scopes and an expiry, signed by the control plane with Ed25519. The relay and the egress proxy verify tokens with the public key alone.

| Token | Scope | Held by | Lifetime | Renewed |
|---|---|---|---|---|
| User token | `exec`, `files`, `ports` | Your client or SDK | 1 hour by default, 24 hours at most | Call `CreateSandboxToken` again |
| Agent token | `agent` | The agent process in the sandbox | 24 hours, or until the sandbox expires if that is sooner | Automatically, about every 12 hours |
| Egress token | `egress` | The sandbox environment (`HTTPS_PROXY`) | The whole life of the sandbox | Never; revoked through the grant |

## Agent token

The agent uses its token to open its two tunnels to the relay. The relay closes a tunnel when the token it was opened with expires, so a token that was never replaced would cut a sandbox off after a day.

The control plane therefore replaces it while the sandbox runs:

1. A reconciler loop (`renewTokens`) picks every `RUNNING` sandbox whose agent token expires within 12 hours. The expiry is stored on the sandbox row (`agent_token_expires_at`), and rows are claimed with `FOR UPDATE SKIP LOCKED`, so any number of control-plane replicas can run the loop.
2. It signs a new 24-hour agent token and sends it to the agent through the relay: `PUT /v1/sandboxes/{id}/agent/v1/token`. The relay only forwards this request for a caller that itself holds a valid `agent`-scope token for that sandbox. A user token cannot replace the agent's token.
3. The agent re-authenticates each open tunnel: it opens a stream on the tunnel and sends `POST /v1/reauth` with the new token. The relay verifies the token (signature, expiry, `agent` scope, same sandbox) and moves that tunnel's deadline to the new expiry. Nothing reconnects, so commands, terminals and port forwards in flight are not interrupted.
4. Only when no relay refused the token does the agent keep it, in memory, for every later reconnect. The agent has no key and cannot verify a token itself; the relay does that for it in step 3.

Why re-authenticate instead of reconnecting: a reconnect would end every stream on the tunnel, which means killing running commands and terminals twice a day.

If a tunnel is down at that moment, it simply dials again with the new token. If the relay is an older build without re-authentication, the agent still adopts the token; its tunnels then close at the old expiry and reconnect at once with the new one.

### When the agent cannot be reached

A push can fail: the agent crashed, the sandbox is unreachable, the relay is down. The loop retries every 5 minutes.

Once less than 2 hours are left (or the token has already expired, at which point the agent is locked out of the relay and can never be handed a token again), the control plane stops waiting and starts the agent again through the provider driver, with a fresh token. This is the same bootstrap as at creation. It does not upload the agent binary again when the sandbox still has the right one, and it replaces the running agent process. Commands started through the old agent process may be killed by that restart, which is why it is the last resort and not the normal path.

Sandboxes created before token renewal existed have no recorded expiry and are renewed on the first pass. Their agents are older builds without the token endpoint, so that first renewal is a restart with the current agent binary.

### Stop and start

A stopped sandbox is not renewed. `StartSandbox` always starts the agent with a fresh token, however long the sandbox was stopped.

### The token stays out of your processes

The agent takes `FARSTAR_TOKEN` out of its own environment at start, so commands and terminals do not inherit it. A replaced token is only ever in the agent's memory.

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

`CreateSandbox` returns a one-hour token with the `exec`, `files` and `ports` scopes. Mint more with `CreateSandboxToken`, for example a `ports`-only token for a preview link. They are not renewed in place; ask for a new one. An API key is what proves you may.
