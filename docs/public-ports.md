# Public ports

A public port is one port of a sandbox published on a hostname of its own,
reachable **without a Farstar token**:

```sh
farstar ports publish sbx123 3000
# https://ppk3v7w2…q5.preview.example.com
farstar ports list [sbx123]
farstar ports unpublish sbx123 3000
```

> **Anyone who has the URL reaches the port.** Farstar does not check who is
> calling. Only publish a port whose application authenticates its users
> itself (a login, an API key, a pairing code), and treat the URL like an
> address on the public internet, not like a secret link.

Use previews (`farstar preview`) instead when the people
who need the port can carry a Farstar token or follow a token link: they keep
Farstar's authentication in front of the application.

## How it behaves

- **Hostname.** `<label>.<preview domain>`, where the label is `pp` followed by
  26 random base32 characters (130 bits). It is not derived from the sandbox or
  the port, and has no hyphen, so it never collides with preview hostnames
  (`<port>-<sandbox>.<preview domain>`). It is served on the same wildcard
  DNS name and certificate as previews, with the scheme previews use.
- **Pass-through.** The relay forwards the method, path, query, body and every
  header to the port unchanged: `Authorization`, cookies, and WebSocket
  upgrades. The only exception is the relay's own cookies (names starting
  with `farstar_` or `__Host-farstar_`), which never reach an application. It adds `X-Forwarded-For`,
  `X-Forwarded-Host` and `X-Forwarded-Proto`, and drops the hop-by-hop
  headers every HTTP proxy drops. It never reads anything on a public hostname
  as a Farstar credential and never sets a cookie there. Responses, including
  the application's own `401`s and cookies, come back unchanged.
- **One port.** A hostname reaches exactly the port it was published for, in
  its sandbox. Nothing in a request selects another port or sandbox.
- **Lifetime.** Off by default and explicit per port. Publishing a port that is
  already public returns its existing hostname. The hostname stays the same
  while the sandbox exists, across stop and start (a stopped sandbox answers
  `503`). Deleting the sandbox removes its hostnames.
- **Revocation.** `farstar ports unpublish` revokes the hostname. New requests
  get `404` at once from a relay that runs in the same process as the control
  plane, and within 5 seconds from relays in other processes. Requests and
  WebSockets already open through it are closed in the same time. Publishing
  the port again gives it a new hostname.
- **Who may publish.** Any API key of the sandbox's tenant
  (`farstar.v1.PublicPortService`).

## Requirements

- The server needs a preview domain (`FARSTAR_PREVIEW_DOMAIN`), with wildcard
  DNS and, for HTTPS, a wildcard certificate in front of the relay.
- A relay looks labels up in the database. A relay running in the same
  process as the control plane uses it directly; a relay running alone needs
  `FARSTAR_DATABASE_URL` (read only) or public ports are off on it.

## Design notes

The relay verifies Farstar tokens offline and keeps no database of its own,
and a public hostname carries no token, so the relay has to ask someone. The
choices considered:

- **A signed grant in the hostname.** A DNS label holds 63 characters, too few
  for a signature, and a signed grant cannot be revoked without a revocation
  list, which is state again.
- **The agent announcing its labels to the relay.** Revocation would then be
  enforced by the sandbox, whose code is the least trusted party.
- **A lookup with a short cache (chosen).** The relay resolves a label through
  the control plane's database and caches the answer, found or not, for
  5 seconds. In one process the control plane also tells the relay about each
  revocation, so it takes effect immediately; across processes the delay is the
  cache lifetime. The cost is one indexed read per label every 5 seconds, and a
  relay that cannot reach the database answers `503` for labels it has not
  cached instead of serving them. Replicas find the one holding a sandbox's
  tunnel by asking each other about the label (`GET /v1/public-ports/<label>`),
  which reveals nothing beyond what the label already grants.

## SDKs

Both SDKs wrap `PublicPortService`: `farstar.publicPorts` in TypeScript and
`farstar.public_ports` in Python, each with `publish`, `list` and
`unpublish`. They return the `url` exactly as the server sends it; use it as
given and do not build it from the label. Without an SDK it is plain
ConnectRPC: `POST /farstar.v1.PublicPortService/PublishPort` with
`{"sandboxId": "…", "port": 3000}`.
