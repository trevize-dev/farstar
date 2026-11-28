# Egress secret proxy

Package `egress` is the proxy that keeps real secrets out of sandboxes.

A sandbox workload holds **placeholders** (`fst_ph_…`) where it would normally hold API keys. Its outbound HTTPS goes through this proxy, which checks who is calling, checks that the destination is allowed, and replaces each placeholder with the real value on the way out. The real value is put back to its placeholder in anything that comes back. The sandbox never sees a real secret, on any sandbox provider.

```
sandbox process ──HTTPS_PROXY──▶ egress proxy ──TLS, public roots──▶ upstream
   holds fst_ph_…                 │ 1. verify the Farstar token (Ed25519 public key only)
   trusts the grant CA            │ 2. resolve the sandbox's grant
                                  │ 3. refuse hosts that are not on the allowlist
                                  │ 4. terminate TLS with a leaf from the grant's CA
                                  │ 5. placeholders → secrets in request headers
                                  │ 6. secrets → placeholders in the response
                                  └ 7. audit record
```

## Using it

```go
p := egress.New(egress.Config{
    PublicKeys: []ed25519.PublicKey{verifyKey},
    Resolver:   egress.NewCachedResolver(myResolver, 10*time.Second),
})
defer p.Close()
log.Fatal(p.Serve(tls.NewListener(ln, tlsConfig)))
```

`Proxy` is an `http.Handler`, so it can also be mounted in your own server. That server must speak HTTP/1.1 on the proxy listener, because CONNECT takes over the connection. `Serve` runs such a server with a 5 s limit and a 16 KiB cap on the request head. `GET /healthz` answers `200` (`503` while draining).

`New` panics on a config without keys or a resolver; call `Config.Validate` first if you want an error.

## How a sandbox authenticates

Every proxy request carries a Farstar token (`internal/token`) with the `egress` scope. The proxy verifies the signature and expiry with the public key alone, so it needs no call to the control plane to authenticate. Several public keys can be configured for rotation: list the new key next to the old one, switch the signer, then drop the old key.

The token travels in `Proxy-Authorization`, in either form:

```
Proxy-Authorization: Bearer <token>
Proxy-Authorization: Basic base64("<anything>:<token>")
```

The Basic form is what every HTTP client sends for a proxy URL with credentials. A sandbox therefore needs no helper process, only environment variables:

```
HTTPS_PROXY=https://farstar:<token>@egress.example.com
NO_PROXY=localhost,127.0.0.1,::1,<relay host>
SSL_CERT_FILE=/path/to/bundle.crt        # system roots + the grant CA
NODE_EXTRA_CA_CERTS=/path/to/ca.crt      # and REQUESTS_CA_BUNDLE, CURL_CA_BUNDLE, GIT_SSL_CAINFO, …
```

Token facts that matter here:

- The token is a bearer credential. The hop from sandbox to proxy must be TLS (`https://` proxy URL), or the token is readable on the path.
- Token contents are the sandbox ID, the tenant ID, scopes and an expiry. The proxy takes the sandbox identity only from these verified claims.
- A wrong, expired or wrong-scope token gets `407`. The token is never forwarded upstream.

## Grants

A `GrantResolver` turns the authenticated sandbox into its `Grant`:

```go
type GrantResolver interface {
    Resolve(ctx context.Context, sandbox Sandbox) (*Grant, error)
}
```

| Field | Meaning |
|---|---|
| `ID` | Names the grant in audit records. |
| `AllowedHosts` | Hosts the sandbox may reach without any secret being sent. Exact names or `*.domain` (strict subdomains only). |
| `Secrets` | `Name`, `Placeholder`, `Value`, `Hosts` and an optional `Header` rule. A secret's hosts are allowed too. `Version` labels the value in audit records. `Retired` are earlier values that are scrubbed from responses but never sent (the grace period after a rotation). `Unavailable`, with an empty `Value`, marks a value that could not be fetched: requests carrying its placeholder are refused with `secret_unavailable`, the grant's other secrets keep working. |
| `CA` | The grant's own certificate authority (`Authority`). |

Contract for implementers (the Postgres-backed resolver comes with the control plane):

- Return `ErrNoGrant` when the sandbox has no grant, or it was revoked or has expired. The proxy answers `403`.
- Any other error means "could not tell". The proxy fails closed: `503`, nothing is forwarded.
- `Resolve` runs for every CONNECT and again for every request inside an open tunnel. That is how revocation reaches kept-alive connections. Make it cheap, or wrap it in `NewCachedResolver`; the cache TTL is then the revocation delay. The cache makes one lookup for concurrent misses of a sandbox, and `Forget` is never undone by a lookup that was already running.
- The proxy validates every grant (`Grant.Validate`) and refuses to use an invalid one.
- Return the same `*Authority` for the same CA across calls to keep its leaf cache warm. `NewCachedResolver` does this for you.

`MemoryResolver` is the in-memory implementation for tests and local use.

### The grant CA

Each grant has its own CA, made with `GenerateCA(grant.Hosts(), validity)`: ECDSA P-256, path length 0, and **critical X.509 name constraints** limited to the grant's hosts. The sandbox trusts the CA certificate; the key stays with the control plane and the proxy.

- The proxy only issues a leaf for the CONNECT target, and only when the target is on the allowlist and inside the CA's constraints. A leaf never outlives its CA, and an expired CA signs nothing: the sandbox's TLS handshake then fails.
- `ParseAuthority` refuses a CA without critical name constraints.
- If the CA key leaks, a verifier that enforces name constraints still rejects certificates for other hosts. Go, OpenSSL and the browsers enforce them; do not assume every TLS library does.
- Adding a host to a grant means issuing a new CA (or creating the CA for a superset of hosts up front). An allowed host outside the CA's constraints gets `502 host_outside_ca_constraints`.

## What the proxy does with a request

1. **Authenticate** (`407` on failure) and **resolve the grant** (`403` without one).
2. **Route.**
   - `CONNECT host:443` for an allowed host: accepted. Any other host, any other port, and any IP literal: `403 host_not_allowed`. The proxy never tunnels bytes it does not terminate, so it is not an open proxy for allowed hosts either.
   - The CONNECT host must be a concrete DNS name: a wildcard (`*.example.com`), a name in brackets, empty labels or other characters are refused with `400`, so no wildcard certificate is ever signed.
   - A sandbox has at most `MaxTunnelsPerSandbox` tunnels open at once (256 by default); more are refused with `429 too_many_tunnels`.
   - Plain HTTP (`GET http://…`): never forwarded. `502 plain_http_not_forwarded` for an allowed host, `403` otherwise. Secrets only travel over TLS.
3. **Terminate TLS** with a leaf for the CONNECT host, signed by the grant CA. The SNI must match the CONNECT target. HTTP/1.1 and HTTP/2 are offered inside the tunnel.
4. **Per request in the tunnel:**
   - the token must not have expired and the grant must still allow the host, else `502` and the connection is closed (HTTP/1.1 with `Connection: close`; an HTTP/2 tunnel is closed right after the answer);
   - `Host` must equal the CONNECT target (`421 misdirected_request`);
   - headers the proxy does not forward (`Proxy-Authorization`, `Keep-Alive`, and those named in `Connection`) are dropped first, so nothing is swapped into them;
   - a placeholder in the URL query is refused (`502 placeholder_in_query`): queries end up in logs;
   - every `fst_ph_…` in a header must be a placeholder of this grant whose secret is meant for this host. Unknown ones, and known ones on the wrong host, are refused before anything is sent;
   - placeholders are replaced. Without a header rule: a substring replace in every header value, and inside a decoded `Authorization: Basic` credential (which covers `https://user:<placeholder>@host` URLs, since clients turn those into Basic). With a `HeaderRule`: only in that one header, in that one form (`bearer`, `basic` or `raw`), refused anywhere else;
   - `Accept-Encoding` is narrowed to `gzip`, `deflate`, `identity`, and `Range` is removed, so the response can be scrubbed as a whole;
   - only WebSocket upgrades are allowed;
   - the request goes upstream with normal certificate verification, through a dialer that refuses loopback, private, link-local and other non-public addresses, including names that resolve to them and zoned IPv6 addresses. The dial, lookup included, gets 15 seconds and tries at most four addresses; the upstream's response headers must arrive within `UpstreamResponseTimeout` (10 minutes by default). Streaming bodies are not limited.
5. **Response.** Real values of all the grant's secrets, current and retired, are replaced by their placeholders in header names and values, bodies (streaming; gzip and deflate are decoded first), trailers and `1xx` responses. Values that contain or overlap one another are replaced as one span, so no part of a longer value survives, also across read boundaries. A content coding the proxy cannot decode, and a `206`, fail closed with `502`.
6. **Audit.** One `Record` per proxy request and one per request in a tunnel: sandbox, tenant, grant, host, port, method, path without the query, status, the **names** of the secrets sent and their version labels, an error code, duration. Never values, placeholders, tokens, queries or bodies. Implement `Auditor` to store them; the default writes `slog` lines.

Refusals carry a fixed code in the `X-Farstar-Egress-Error` header and a one-line reason in the body, so a failing tool in the sandbox says why. The codes are the `Code…` constants in `audit.go`.

## Threat model

**What the proxy is for.** Code running in a sandbox is not trusted with long-lived credentials: it may be an AI agent following injected instructions, a compromised dependency, or a curious user. The goal is that such code can *use* a credential for its intended API and can never *read* it, so it cannot carry it out of the sandbox, and that access ends when the grant ends.

**What it holds against:**

- Reading secrets from the sandbox's environment, files, process memory or snapshots: only placeholders are there.
- Sending a secret to a host it was not issued for: a placeholder is only replaced for its secret's hosts and is refused elsewhere.
- Using the proxy to reach arbitrary hosts or the proxy's own network: allowlist, port 443 only, dial guard.
- Using another sandbox's grant: identity comes from the signed token.
- A response that echoes the credential back in plain form: scrubbed.
- Continued use after revocation: checked on every request, bounded by the resolver cache TTL.

**What it trusts.** The proxy sees the plaintext of every request and response on allowed hosts and holds the secrets and CA keys in memory. Whoever runs the proxy, the resolver and the control plane's signing key is fully trusted.

## Limits

These are real. Plan around them.

1. **The proxy is not a firewall.** A workload that ignores the proxy environment variables, or opens its own sockets, bypasses the proxy completely. It gains no secret by doing so (it still only holds placeholders), but the host allowlist does not apply to that traffic. Only the provider's network policy can enforce where a sandbox may connect. See the next section.
2. **A leaked token works from anywhere until it expires.** The proxy does not bind a token to a source address. Whoever holds the token can make requests to the grant's hosts with the grant's secrets from outside the sandbox. They still cannot read the values. Keep token lifetimes short and revoke the *grant* when a sandbox ends: revoking the grant stops the token being useful at once (after the resolver cache TTL), while the token itself stays valid until its expiry.
3. **Code in the sandbox can use the secrets while the grant lives.** That is the purpose. It can do anything the credential permits on the allowed hosts, including sending the sandbox's data to them. Scope credentials narrowly.
4. **Only request headers are rewritten.**
   - Request bodies pass through byte for byte. A placeholder in a JSON body or a form reaches the upstream as a placeholder.
   - Placeholders in the URL query are refused; in the URL path they are passed on unreplaced.
   - After a WebSocket upgrade, frames are piped both ways unseen: no replacement, no scrubbing.
5. **Scrubbing matches literal values.** An upstream that returns the credential base64-encoded, JSON-escaped, compressed without `Content-Encoding`, or split across WebSocket frames returns it unrecognised. Values shorter than 8 bytes are not scrubbed at all. This needs an upstream on an allowed host that reflects request data; a `HeaderRule` narrows which header a reflector could be made to echo. Give secrets a header rule whenever the API has one fixed header.
6. **An established stream outlives revocation.** Token expiry and grant revocation are checked per request. A WebSocket or a long response already in flight continues until it ends.
7. **HTTPS on port 443 only.** No plain HTTP, no other ports, no raw TCP, no database protocols.
8. **Clients must trust the grant CA.** Tools with pinned certificates or their own trust store fail until they are configured. Name constraints limit a leaked CA key only for verifiers that enforce them.
9. **No rate limiting.** Signature checks are cheap and unauthenticated callers never reach the resolver, but the proxy does not limit authenticated sandboxes. Put a limit in front if you need one.

Tests pin limits 4, 5 and the plain-HTTP rule (`TestRequestBodyIsNotRewritten`, `TestWebSocketFramesAreNotRewritten`, `TestPlaceholderInPathIsNotReplaced`, `TestEncodedEchoIsNotScrubbed`, `TestPlainHTTPIsNeverForwarded`), so changing them is a deliberate act.

## What the provider's egress policy must add

The proxy protects secrets. The provider's network controls restrict the network. Use both:

- **Default-deny outbound**, then allow only the egress proxy and the relay. This turns the proxy's allowlist into the sandbox's real allowlist and closes limit 1.
- If the provider can only allow by domain or CIDR, allow the proxy's address and nothing else on 443. If it cannot restrict egress at all, say so to your users: the proxy still keeps secrets out of the sandbox, but the allowlist is advisory.
- **Block the metadata service and the provider's internal ranges** from the sandbox. The proxy's dial guard protects the proxy's own network, not the sandbox's.
- **Do not also inject the same credentials** through the provider's native secret store or environment. One real copy in the sandbox defeats the design.
- Where the provider can report or pin a sandbox's source address, restricting the proxy listener to those addresses narrows limit 2.
