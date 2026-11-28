# Sign in with boat

A control plane can let developers sign in with their boat account. Each
boat account gets its own tenant. Its sandboxes run in that boat account,
through a `boat` connection that holds boat OAuth tokens instead of an API
key. API keys keep working as before.

## Set it up

1. Create a boat OAuth app with the control plane's callback as redirect URI:

   ```bash
   boat app create "Farstar" --redirect-uri https://api.example.com/auth/boat/callback
   ```

2. Configure the control plane:

   | Variable | Value |
   | - | - |
   | `FARSTAR_PUBLIC_URL` | `https://api.example.com`, the origin the browser reaches the control plane at |
   | `FARSTAR_BOAT_CLIENT_ID` | the app's client ID |
   | `FARSTAR_BOAT_CLIENT_SECRET` | the app's secret; leave it out for a `--no-secret` app |

   `FARSTAR_BOAT_AUTHORIZE_URL`, `FARSTAR_BOAT_TOKEN_URL`,
   `FARSTAR_BOAT_REVOKE_URL` and `FARSTAR_BOAT_API_URL` replace boat's
   endpoints. Use them for tests.

Without a client ID, the `/auth/...` endpoints answer `404`.

3. Sign in from the CLI:

   ```bash
   farstar login --boat --api-url https://api.example.com
   ```

## What boat is asked for

`account.read` (for `GET /me`) and the scopes of the boat driver
(`boat.RequiredScopes`): sandbox create, read, stop, resume and
`sandbox.delete-own`, `exec`, `file.write`, and snapshot read and write.
Never `host`, `billing.write` or an environment scope.

The person can untick scopes on boat's screen. Farstar needs all of them.
If one is missing, the sign-in fails with a message that names it, and
Farstar revokes the grant at once.

## The flow

The caller is a program on the developer's machine: the CLI or an editor
plugin. It listens on a loopback port.

1. The caller makes a PKCE verifier and a `state`, and opens the browser at

   ```text
   GET /auth/boat/start?redirect_uri=http://127.0.0.1:PORT/callback
       &state=STATE&code_challenge=CHALLENGE&code_challenge_method=S256
   ```

   `redirect_uri` must be `http://localhost[:port]/...` or
   `http://127.0.0.1[:port]/...`. Anything else gets an error page and no
   redirect. Other bad parameters go back to `redirect_uri` as
   `error=invalid_request`.

2. Farstar stores a pending sign-in (10 minutes), sets a cookie on the
   browser, and sends it to boat with its own `state` and PKCE verifier.

3. boat sends the browser to `/auth/boat/callback`. Farstar checks the
   state and the cookie, exchanges boat's code, checks the scopes, and reads
   `GET /me`. It finds or creates the tenant of that boat account, keyed by
   boat's account ID. It stores the tokens on the tenant's `boat`
   connection, creating it if needed.

4. The browser goes back to the caller's `redirect_uri` with `code` (a
   single-use Farstar code, 5 minutes) and the caller's `state`. On an error
   it gets `error`, `error_description` and `state` instead. A cancel on
   boat's screen arrives as `error=access_denied`; missing scopes as
   `error=insufficient_scope`.

5. The caller checks `state` and trades the code:

   ```text
   POST /auth/token
   grant_type=authorization_code&code=CODE&code_verifier=VERIFIER&redirect_uri=REDIRECT_URI
   ```

   `redirect_uri` must be exactly the one from step 1. The code works once,
   also when the request fails. The answer:

   ```json
   {"api_key": "fsk_...", "token_type": "Bearer", "tenant_id": "tnt...", "display_name": "Octo Cat"}
   ```

   Errors are `{"error": "invalid_grant", "error_description": "..."}`.

The API key is an ordinary `fsk_` key, labelled `boat-signin` in the
database.

## Revoke and disconnect

- `POST /auth/revoke` with `Authorization: Bearer fsk_...` deletes that key.
- `POST /auth/boat/disconnect` with a key of the tenant revokes the grant at
  boat, deletes the stored boat tokens and deletes every key sign-in made
  for the tenant. Keys made by an operator stay. The connection stays too,
  marked as needing sign-in, because sandboxes may still use it. A new
  sign-in heals it.

## Tokens and refresh

The tokens are sealed with the server's encryption keys, like other
credentials, and no API returns them. `farstar server rekey` covers them.

boat access tokens last an hour. Refresh tokens rotate on every refresh,
and boat ends the connection when it sees two refreshes in parallel or an
old refresh token after a minute. So Farstar refreshes in one place at a
time:

- A token with less than two minutes left, or one the driver reports as
  rejected, is refreshed.
- The refresh holds a row lock on the connection's token row, across all
  replicas. After it gets the lock it reads the row again. If the replica
  before it already refreshed, it uses that token.
- The new pair is stored before it is used.
- When no answer comes back, the identical request is sent again, for up
  to 50 seconds. boat answers a repeated request the same way within a
  minute.
- When boat answers `invalid_grant`, the connection is marked as needing
  sign-in. It shows as `CONNECTION_HEALTH_NEEDS_SIGN_IN` in
  `ListConnections`, calls fail with kind `auth` and the message "sign in
  with boat again", and Farstar stops refreshing.

The driver reads the token from the database on each call, so a cached
driver never holds a stale one.

## Other connection changes

`UpdateConnection` with credentials turns an OAuth connection into a static
one and drops its tokens. A later sign-in then creates a new connection
(`boat-2`) and leaves the static one alone. Static `boat` connections with
an `api_key` work like any other provider.

## Security notes

- Only loopback redirect URIs, compared exactly at the token step.
- `state` is checked on both legs. The callback also needs the cookie set
  at the start, so a sign-in cannot be finished in another browser.
- PKCE binds the Farstar code to the caller's verifier.
- The tenant is keyed by the account ID boat returns, never by input from
  the caller.
- Comparisons of secrets are constant time. Codes, tokens and keys are
  never logged and never put in URLs, except the single-use code.
- Each client IP may make 30 requests a minute to these endpoints, per
  replica. Behind a proxy that is the proxy's address.
- Expired pending sign-ins and codes are deleted by a background loop.
