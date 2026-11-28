# Secrets

A Farstar secret is a credential a sandbox can **use** but never **read**. The sandbox holds a placeholder (`fst_ph_…`) in an environment variable; the egress proxy swaps the placeholder for the real value on requests to the secret's hosts and swaps the value back out of anything that returns. How the proxy does that, and its limits, is in [`internal/egress/README.md`](../internal/egress/README.md). This page covers where values live, how they are encrypted, how to rotate them, and how to keep them in HashiCorp Vault instead of in Farstar.

## A secret

| Field | Meaning |
|---|---|
| `name` | 1-255 characters of `A-Z a-z 0-9 . _ -`, unique per tenant |
| `hosts` | 1-20 hosts the value may be sent to: exact names (`api.github.com`) or `*.` wildcards (`*.example.com`, strict subdomains only). IP addresses are refused. A secret is never sent to any other host. |
| `env` | Environment variable that holds the placeholder in sandboxes created with the secret |
| `description` | Free text, optional |
| header rule | Optional. `header_format` is `bearer`, `basic` or `raw`, and `header_name` defaults to `Authorization`. With a rule, the placeholder is only replaced in that one header, in that form, and a request that carries it anywhere else is refused. Without one, it is replaced in any request header, including inside a decoded `Authorization: Basic` credential. Give a secret a rule whenever its API uses one fixed header. |
| value | Either an **inline value** (stored encrypted, versioned) or a **reference** to a secret store (never stored). |

```
farstar secrets put github --host api.github.com --env GITHUB_TOKEN --value-file ~/.secrets/github
farstar secrets put openai --host api.openai.com --env OPENAI_API_KEY --header-format bearer --value-file key.txt
farstar secrets put stripe --host api.stripe.com --env STRIPE_KEY --ref vault:payments/stripe#secret_key
```

The placeholder is made once and never changes, whatever happens to the value. That is what lets a running sandbox pick up a new value without a restart.

## Versions

Every new inline value is a new version: 1, 2, 3, … per secret, only ever increasing. Putting the same value again changes only the metadata and makes no version. The newest 10 versions are kept (`maxSecretVersions`); older ones are deleted when a new one is written.

```
farstar secrets versions github           # VERSION, CREATED, current
farstar secrets rollback github 3         # the value of version 3 becomes current, as a new version
farstar secrets remove-version github 2   # delete one old version (never the current one)
```

A rollback copies the old value into a new version rather than moving a pointer back, so history only moves forward and a rollback is itself a rotation (see below). Values are never returned by any call.

### What a running sandbox sees after a rotation

- The proxy resolves the sandbox's grant at request time, through a cache of 5 seconds. When the control plane and the proxy run in one process, a change clears that cache at once; a separate egress process sees it within the 5 seconds.
- For **10 minutes after a rotation** (`rotationGrace`) the previous value is still **scrubbed** from responses, because an upstream may echo the old credential for a while. It is never **sent**: requests always carry the current value. Deleting the previous version ends its grace period early.
- Audit records name the version used: `versions` in the egress log line, next to `swapped`. Inline values are labelled with their number (`"3"`), values from a store with the store's version (`"store:7"`).

## Encryption at rest

Provider credentials, inline secret values and their versions, secret store credentials and each sandbox's grant CA key are encrypted with AES-256-GCM before they reach Postgres. Each ciphertext is bound to its row (the row's identity is authenticated data), so a ciphertext copied onto another row does not decrypt.

### The keyring

| Variable | Meaning |
|---|---|
| `FARSTAR_ENCRYPTION_KEYS` | Comma-separated `id:base64key` entries. The **first is the primary**: every new value is sealed with it. The others only decrypt. IDs are 1-64 characters of `A-Z a-z 0-9 . _ -`, such as `k20261128-ab3x` or `default`. |
| `FARSTAR_ENCRYPTION_KEY` | The single key of earlier releases. It still works alone. Next to `FARSTAR_ENCRYPTION_KEYS` it decrypts values written before key IDs existed. |

`farstar keygen` prints a new entry, with a dated ID:

```
FARSTAR_ENCRYPTION_KEYS=k20261128-q2mf:3n0Vb…=
```

Both the control plane and the egress proxy need the full keyring: the proxy decrypts secret values and CA keys. The key material is never logged; errors name key IDs only.

### Ciphertext format

```
0x02 | len(id) | id | nonce (12 bytes) | ciphertext | tag (16 bytes)      keyed
0x01 | nonce (12 bytes) | ciphertext | tag (16 bytes)                    legacy
```

The keyed header is part of the authenticated data, so a value whose key ID was rewritten does not decrypt under any key. Values without a header (`0x01`) are the format of earlier releases and decrypt with `FARSTAR_ENCRYPTION_KEY`. While that is the only key configured, new values are still written in the legacy format, so a server can be rolled back to an older release. The cipher sits behind a small interface (`keyring.Cipher`) so that a KMS-held key can be added without changing the format.

### Rotating the key

1. Generate a key: `farstar keygen` and take the `FARSTAR_ENCRYPTION_KEYS` line.
2. Put it **first**, keep the old key: `FARSTAR_ENCRYPTION_KEYS=<new>,<old id>:<old key>`. If the old key is the legacy `FARSTAR_ENCRYPTION_KEY`, keep that variable as it is.
3. Roll this out to **every** control-plane and egress process. From now on every write uses the new key and every old value still decrypts.
4. Re-encrypt what is already stored:

   ```
   farstar server rekey             # --dry-run to count first, --batch N to change the batch size
   ```

   It goes through every encrypted column in batches and replaces each value with a compare-and-swap on the old ciphertext, so it is safe to run while servers are running and safe to rerun after an interruption. It applies pending migrations first. Values that do not decrypt with any configured key are reported and logged by row, never by value, and the command exits non-zero.
5. Check that nothing uses the old key:

   ```
   farstar server keys
   ```

   It prints the number of rows per column and key ID, then per configured key either `no rows; it can be removed` or how many rows still use it.
6. Remove the old key from the configuration and roll out again.

Both commands read `FARSTAR_DATABASE_URL`, `FARSTAR_ENCRYPTION_KEYS` and `FARSTAR_ENCRYPTION_KEY`, like the server.

## External secret stores

A secret can refer to a value kept in a secret store instead of holding one. The value is read when the egress proxy needs it, kept in the proxy process's memory only, and never written to Postgres. The first supported store is **HashiCorp Vault**, KV secrets engine version 2. Adding AWS Secrets Manager, GCP Secret Manager or 1Password means one more driver behind `secretstore.Store`; nothing else changes.

### Setting up Vault

A policy that can read the paths Farstar refers to:

```hcl
path "secret/data/ci/*" {
  capabilities = ["read"]
}
```

Token auth:

```
vault policy write farstar farstar.hcl
vault token create -policy=farstar -period=768h -field=token > farstar.token
farstar stores put vault --address https://vault.example.com:8200 --token-file farstar.token
```

AppRole auth (Farstar logs in, renews the login token while it is renewable, and logs in again when it expires or Vault refuses it):

```
vault auth enable approle
vault write auth/approle/role/farstar token_policies=farstar token_ttl=1h token_max_ttl=24h
vault read -field=role_id auth/approle/role/farstar/role-id
vault write -f -field=secret_id auth/approle/role/farstar/secret-id > farstar.secret-id
farstar stores put vault --address https://vault.example.com:8200 --auth approle --role-id <role id> --secret-id-file farstar.secret-id
```

Other options: `--mount` (KV v2 mount, default `secret`), `--namespace` (Vault Enterprise), `--ca-file` (PEM bundle trusted for Vault's certificate, in addition to the system roots), `--approle-mount` (default `approle`), `--cache-ttl`. When replacing a store, leave out the credentials to keep the stored ones. Credentials are encrypted at rest and never returned.

Check it, optionally with a read whose value is discarded:

```
farstar stores test vault --path ci/github --key token
```

Then refer to a value as `STORE:PATH#KEY`, with `@VERSION` to pin a KV version:

```
farstar secrets put github --host api.github.com --env GITHUB_TOKEN --ref vault:ci/github#token
```

A store cannot be removed while secrets refer to it.

### Caching and rotation in the store

- A value is read at most once per **cache TTL**: 60 seconds by default, 1 second to 1 hour per store (`--cache-ttl`). A change in Vault reaches running sandboxes within the TTL plus the proxy's 5-second grant cache. The cache is per egress process.
- When a read returns a different value than before, the old one is scrubbed from responses for the same 10-minute grace period as an inline rotation.
- **Fail closed.** If the store cannot be read and the cached value has expired, the secret is unavailable: a request that carries its placeholder is refused before anything is sent, with `502` and `X-Farstar-Egress-Error: secret_unavailable`, and a one-line reason such as `secret store vault: timed out`. The sandbox's other secrets keep working. An expired value is never used, even if the store is down for only a moment; pick the TTL accordingly.

### Store addresses and the server's network

The store address is chosen by the tenant, so on a shared deployment it could otherwise be pointed at the server's own network. Farstar therefore:

- requires `https://`, refuses credentials, queries and fragments in the address, and never follows redirects;
- refuses loopback, private (RFC 1918, `fc00::/7`), carrier-grade NAT and other non-public addresses, checked after DNS resolution and again on the socket, so a DNS change cannot get around it;
- always refuses link-local addresses, which include the cloud metadata service at `169.254.169.254`;
- shows the tenant only short, fixed messages (`vault: permission denied reading ci/github`), never Vault's response body, and never logs tokens, values or responses.

Self-hosters usually run Vault on a private network. Set `FARSTAR_SECRET_STORE_ALLOW_PRIVATE=true` on the control plane **and** the egress proxy to allow loopback and private addresses, and plain `http://` for them. Link-local stays blocked.
