# Local mode

Local mode is a complete Farstar server on your own machine that you never
have to set up. On a machine with Docker:

```
farstar create --image debian:stable-slim
farstar opencode
```

work from a clean state. The first command that needs the API finds no login,
starts the local server, says so in one line on stderr, saves a login for it,
and carries on.

`farstar local start|stop|status|logs` manage the server explicitly; `farstar
local serve` runs it in the foreground (that is what systemd runs, see
[your-own-machine.md](your-own-machine.md)).

## What happens on the first start

1. **Keys.** A fresh Ed25519 signing key, a 32-byte encryption key, a
   bootstrap API key (`fsk_...`) and a database password are generated and
   written to `state.json`, mode 0600, in a directory with mode 0700.
2. **Ports.** The defaults are 47080 (control plane), 47081 (relay), 47082
   (egress proxy) and 47083 (Postgres). A port that is taken on the first start
   is replaced by a free one; the choice is kept in `state.json`.
3. **Postgres.** The control plane needs PostgreSQL (advisory locks, `SKIP
   LOCKED`), so local mode runs a real one as a child process instead of using
   a second kind of store. It is the
   [zonky.io embedded-postgres](https://github.com/zonkyio/embedded-postgres-binaries)
   build of PostgreSQL 18.3, the distribution that
   [fergusstrange/embedded-postgres](https://github.com/fergusstrange/embedded-postgres)
   uses, downloaded once from Maven Central (`repo1.maven.org`, about 14 MB on
   Linux and 33 MB on macOS). Farstar downloads it itself and checks the
   archive against SHA-256 checksums pinned in the source
   (`internal/local/postgres.go`) before using it: the library alone skips the
   check when the checksum file cannot be fetched. Builds exist for macOS and
   Linux (glibc and musl) on amd64 and arm64. Set `FARSTAR_POSTGRES_MIRROR` to
   a Maven repository URL to download from a mirror; the pinned checksums still
   apply.
4. **Agents.** The server needs `farstar-agent-linux-amd64` and `-arm64` to
   upload into sandboxes. They are looked for, in order: in
   `$FARSTAR_AGENT_DIR`; next to the `farstar` executable or in
   `../share/farstar/agents` (where the installer puts them); and when
   `farstar` runs from a source checkout (a `go.mod` of `farstar.sh/farstar`
   above the executable or the working directory), they are built with the Go
   toolchain into the state directory, so `go run ./cmd/farstar create` just
   works. Last, the state directory itself. The error says how to get them when
   none is found.
5. **Docker.** When the Docker daemon answers within 8 seconds, a `docker`
   connection named `local` is added. It is added once: if you remove it, it
   stays removed.
6. **Login.** When no login is saved, one for the local server is written to
   `~/.config/farstar/config.json` (marked `"local": true`). An existing login
   to another server is never replaced, and the CLI never starts a local server
   while a remote login is configured or `FARSTAR_API_URL` is set.

## What listens where

| Listener | Interface | Who uses it |
|---|---|---|
| Control plane (47080) | 127.0.0.1 only | The CLI on this machine |
| Postgres (47083) | 127.0.0.1 only, no Unix socket | The control plane |
| Relay (47081) | 127.0.0.1; with native Docker on Linux also the Docker bridge address (such as 172.17.0.1) | The CLI, and agents in sandboxes |
| Egress proxy (47082) | Same as the relay | Sandboxes with secrets |

Nothing listens on a public interface. In detail:

- **macOS with Docker Desktop or OrbStack.** Containers reach the host's
  loopback as `host.docker.internal`, so every listener is on 127.0.0.1 and
  sandboxes are given `http://host.docker.internal:47081` as the relay. This
  machine cannot resolve that name itself, so the server and the CLI dial it on
  127.0.0.1.
- **Linux with native Docker.** Containers cannot reach the host's loopback,
  so the relay and the egress proxy also listen on the bridge gateway address,
  and sandboxes are given `http://172.17.0.1:47081`. That address is reachable
  from containers on this machine. It is not routed from other machines, but
  Linux accepts packets for any local address on any interface, so a machine
  on the same layer-2 network that sends to 172.17.0.1 directly could reach
  it; a host firewall that drops traffic to the bridge address from outside
  closes that. Both listeners require a signed Farstar token for everything
  they do, and the control plane, which is where the API key works, is never
  on that address.
- **Without Docker.** Everything is on 127.0.0.1.

Previews (`farstar preview`) need a wildcard domain and are not set up in local
mode; use `farstar forward ID PORT`, which gives you the port on 127.0.0.1.

## Files

Everything is under `$FARSTAR_LOCAL_DIR`, else `$XDG_DATA_HOME/farstar`, else
`~/.local/share/farstar` (on macOS too, matching the CLI's `~/.config/farstar`):

| Path | Contents |
|---|---|
| `state.json` | Keys, API key, database password, ports (secret, 0600) |
| `server.json` | The addresses the running server chose (no secrets) |
| `postgres/cache/` | The downloaded PostgreSQL archive |
| `postgres/bin-18.3.0/` | The unpacked PostgreSQL binaries |
| `postgres/data/` | The database |
| `agents/` | Agents built from a source checkout |
| `sandboxes/` | Sandboxes of the `host` driver |
| `logs/server.log`, `logs/postgres.log` | Logs |
| `server.pid`, `server.ready`, `server.lock` | Process bookkeeping; the lock is an `flock` held for the server's life |

## Stopping and resetting

`farstar local stop` stops the server and its Postgres. Docker sandboxes keep
running; the server reconciles them on its next start.

To start over, delete the sandboxes, stop the server and remove its state:

```
farstar list --json   # delete what you want gone first: farstar delete ID
farstar local stop
rm -rf ~/.local/share/farstar
farstar logout        # only if the saved login is the local one
```

The next command starts a fresh server with new keys. Containers of the old
one are not deleted for you; they carry the label `farstar.managed=true`.

A server that was killed (not stopped) leaves its Postgres running; the next
start stops it first. A database made by another PostgreSQL major version is
never re-initialised: the start fails and says so.

## Settings

| Variable | Meaning |
|---|---|
| `FARSTAR_LOCAL_DIR` | State directory (absolute path) |
| `FARSTAR_NO_AUTOSTART` | When set, commands never start the local server on their own |
| `FARSTAR_POSTGRES_MIRROR` | Maven repository to download PostgreSQL from |
| `FARSTAR_AGENT_DIR` | Directory with the agent binaries |
| `FARSTAR_LOG_LEVEL` | `debug`, `info`, `warn` or `error` |

## Limits

- PostgreSQL refuses to run as root, so local mode does too.
- Local mode runs on macOS and Linux, on amd64 and arm64.
- A Docker context that points at another machine (`DOCKER_HOST=ssh://...`)
  does not work: `host.docker.internal` would be that machine.
