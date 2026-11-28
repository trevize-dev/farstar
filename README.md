# Farstar

The session layer for any sandbox: one agent, relay and secret proxy that give you
exec, files, previews, tunnels, desktop streaming and safe credentials on whichever
sandbox provider you already use, with your own provider keys.

Farstar is by [Trevize](https://trevize.dev) and is in early development.

## Quickstart

On a laptop with Docker, nothing needs to be set up:

```
curl -fsSL https://farstar.sh/install | sh
farstar create --image debian:stable-slim      # prints a sandbox ID
farstar exec ID -- uname -a
farstar opencode                               # from inside a git repository
```

The first command starts a Farstar server on your machine in the background
(control plane, relay, egress proxy and an embedded PostgreSQL), adds your
Docker as a provider and logs you in to it. See [docs/local.md](docs/local.md).
From a source checkout, `go run ./cmd/farstar create --image debian:stable-slim`
does the same and builds the agents for you.

On a VPS of your own, without Docker, a domain or open ports:

```
# on the VPS, as a normal user
curl -fsSL https://farstar.sh/install | sh -s -- --serve

# on your laptop
farstar login --ssh you@your-vps
farstar create
```

Sandboxes then run on the VPS itself through the `host` provider, which is
**not isolated**: read [docs/your-own-machine.md](docs/your-own-machine.md)
first.

Remote development without running a server: `farstar opencode` starts a
**session** that keeps working when you close the laptop, stops its sandbox
by itself when idle and resumes when you come back, and an **environment**
keeps your repository's dependencies and tools between sessions:

```
farstar env build                     # snapshot with deps and opencode, from .farstar/environment.toml
farstar opencode --name fix-login     # quit opencode: the session keeps running
farstar sessions                      # state and last activity
farstar attach fix-login              # come back (starts a stopped sandbox)
farstar pull fix-login                # the work as branch farstar/fix-login
farstar end fix-login                 # pull, then delete the sandbox
```

See [docs/sessions.md](docs/sessions.md) and
[docs/environments.md](docs/environments.md).

Running a shared server with cloud providers: [docs/configuration.md](docs/configuration.md).

(Releases are not published yet; until they are, build from source or see
[docs/releasing.md](docs/releasing.md).)

## Layout

| Path | Contents |
|---|---|
| `cmd/farstar` | The `farstar` binary: command-line client, and the server (`farstar server`) with control plane, relay and egress proxy modes |
| `cmd/farstar-agent` | In-sandbox agent |
| `internal/local` | Local mode: `farstar local`, the zero-setup server on this machine |
| `internal/provider/host` | The `host` provider: sandboxes on the server machine itself (not isolated) |
| `scripts/install.sh` | The installer served at `https://farstar.sh/install` |
| `proto/` | API definition |
| `sdk/typescript`, `sdk/python` | SDKs |
| `infra/` | Alchemy stack for the hosted deployment |
| `deploy/` | Helm chart and Compose file for self-hosting |

## Licence

Apache-2.0. See [LICENSE](LICENSE).
