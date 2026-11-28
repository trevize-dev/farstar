# Farstar with Docker Compose

Runs Postgres and one `farstar` container with the control plane, relay and
egress proxy in a single process. For one machine.

## Steps

Run these from `deploy/compose`.

1. Build the image:

   ```sh
   docker build -t farstar:local ../..
   ```

2. Create your settings file:

   ```sh
   cp .env.example .env
   ```

3. Generate the keys and put them in `.env`:

   ```sh
   docker run --rm farstar:local keygen   # signing key -> FARSTAR_SIGNING_KEY
   openssl rand -base64 32                # -> FARSTAR_ENCRYPTION_KEY
   openssl rand -hex 24                   # -> POSTGRES_PASSWORD
   ```

   Only the signing key of the pair is needed here: the verify key is derived
   from it when all modes run in one process.

4. Set the public URLs in `.env`:

   - `FARSTAR_RELAY_PUBLIC_URL`: where sandboxes and clients reach port 8081,
     such as `https://relay.example.com`.
   - `FARSTAR_EGRESS_PUBLIC_URL`: where sandboxes reach port 8082.
   - `FARSTAR_PREVIEW_DOMAIN` (optional): such as `preview.example.com`.

5. Start it:

   ```sh
   docker compose up -d
   docker compose ps
   ```

   `farstar` shows `healthy` once all three listeners answer `/healthz`.

## Putting it on the internet

The ports are published on `127.0.0.1` only. Put a reverse proxy that
terminates TLS in front, on the same machine:

| Public host | Forward to | Notes |
|---|---|---|
| Control plane, such as `api.example.com` | `127.0.0.1:8080` | |
| Relay, such as `relay.example.com` | `127.0.0.1:8081` | WebSocket upgrades must pass; raise read and idle timeouts to an hour or more |
| `*.preview.example.com` | `127.0.0.1:8081` | Needs a wildcard DNS record and certificate |
| Egress, such as `egress.example.com` | `127.0.0.1:8082` | |

To publish the ports directly instead, set `FARSTAR_BIND=0.0.0.0` in `.env`.
Farstar then serves plain HTTP, so only do this behind something else that
adds TLS.

## Upgrading and data

```sh
git pull
docker build -t farstar:local ../..
docker compose up -d
```

Postgres data lives in the `postgres-data` volume. `docker compose down`
keeps it; `docker compose down -v` deletes it.
