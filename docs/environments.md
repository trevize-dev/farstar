# Environments

A VPS keeps your repository's dependencies and tools between sessions. A
Farstar **environment** does the same for sandboxes: a snapshot of a sandbox
with the repository's dependencies and tools already installed, plus the
recipe that produced it. Sessions start from the snapshot and only your
current changes are sent on top, so starting one takes seconds instead of a
fresh install.

```sh
farstar env build              # build from .farstar/environment.toml
farstar env list               # NAME REPO CONNECTION PROVIDER BUILT TOOLS RECIPE (up to date | stale)
farstar opencode               # starts from the environment when there is one
farstar create --environment NAME  # a plain sandbox from it
farstar env show NAME          # details and the recipe it was built from
farstar env rm NAME            # deletes the environment and its snapshot
```

## The recipe

The recipe is a checked-in file, `.farstar/environment.toml`:

```toml
# Default environment name (else the repository's directory name).
name = "app"
# Image the build starts from. Default: buildpack-deps:stable-scm.
image = "node:22-bookworm"
# Run in the checkout, in order, with sh -c. A failing command fails the build.
setup = [
  "npm ci",
  "npx playwright install --with-deps chromium",
]
# Farstar secrets the build may use through the egress proxy (placeholders only).
secrets = ["npm"]
# Other hosts the build may reach when it uses secrets.
allow_hosts = ["registry.npmjs.org", "*.playwright.dev"]
# Default idle time before a session's sandbox is stopped.
auto_stop = "45m"
# Ports the project's services use (recorded for clients).
ports = [5173]

[tools]
# Tools installed into the snapshot. opencode is installed by default.
opencode = "2.4.1"

[env]
# Non-secret variables for the setup commands. Stored in the snapshot.
NODE_ENV = "development"

[resources]
cpu = 2
memory_mb = 4096
```

The format is a strict TOML subset: tables, `key = value`, comments, basic,
literal and multi-line strings, numbers, booleans and arrays of those.
Unknown keys and tables are errors, so a typo does not silently do nothing.

## What `farstar env build` does

1. Creates a sandbox from `image`, with the recipe's secrets and allowed
   hosts and a 3-hour lifetime as a safety net.
2. Sends the repository: the commit `HEAD` points at, committed state only.
   The checkout is at the local repository's path, which opencode needs.
3. Runs the `setup` commands in the checkout with `[env]` set, streaming
   their output.
4. Installs the tools (opencode at the pinned version). The Farstar agent is
   in the sandbox already, so a sandbox restored from the snapshot needs no
   agent upload.
5. Removes opencode's downloaded release archive, snapshots the sandbox and
   records the environment: name, repository, connection and provider,
   snapshot, recipe, recipe hash (SHA-256 of the file), base commit, tools,
   ports, auto-stop default, build time.
6. Deletes the build sandbox (`--keep` keeps it to look at a failure).

It prints the time each phase took. Building again replaces the environment
and deletes its old snapshot.

**Staleness.** An environment remembers the hash of the recipe it was built
from. When `.farstar/environment.toml` changes, `farstar env list` shows it
as `stale` and `farstar opencode` says so in one line, but still uses it:
run `farstar env build` to update it.

## Starting from an environment

`farstar opencode` looks for an environment of the repository (matched by
repository identity: the origin remote's `host/path`, or the first commit when
there is none), preferring the recipe's `name`, else the most recently built.
`--environment NAME` picks one, `--no-environment` (or `--image`) starts without.

The sandbox is created from the snapshot. The checkout in it is then updated
to your current state: only the commits the snapshot lacks and your
uncommitted changes are sent, then `git checkout -f` and `git clean -fd`
bring the tracked files to that state. Ignored files, which is where
installed dependencies live (`node_modules/`, `.venv/`, build caches), are
left alone. A checkout built at another path is moved to yours first.

Measured on local Docker with the real stack (a small repository, setup that
installs one Debian package): `farstar env build` took 47.6 s, 43 s of them
downloading opencode; a session from the environment was ready in 1.35 s,
against about 100 s for the first session from the plain image.

## Snapshots belong to one connection

A snapshot is stored by the provider and can only be restored on the
connection, and so the driver, it was built on. `farstar env list` and
`env show` say where. When an environment cannot be used, because it was
built on another connection than the one `--connection` asks for or its
connection is gone, `farstar opencode` and `farstar create --environment` print one
line and start normally from the image. Build one environment per connection
(`farstar env build --name app-daytona --connection daytona`) if you use
several.

## No secrets in a snapshot

Secrets never enter a sandbox: the sandbox only holds placeholders, which the
egress proxy swaps for the real value on requests to the secret's hosts. A
build that uses a secret (`npm ci` with a private registry) therefore writes
only the placeholder into whatever it stores, `.npmrc` included, and the
snapshot cannot contain the value. This is tested: an environment build with
a secret leaves no real secret value in the snapshot's files, in the
environment the snapshot carries, in anything the provider was handed, or in
the environment record.

Two things to know:

- `[env]` values are stored in the snapshot (and in the recipe, which is in
  your repository). Put no secret values there.
- A Docker snapshot carries the build sandbox's environment, but not the
  values Farstar set for that sandbox: the proxy variables (with the build
  sandbox's egress token), `FARSTAR_*` variables and secret placeholders are
  emptied when the snapshot is taken. A sandbox restored from it without
  secrets also gets `HTTPS_PROXY` and `https_proxy` set to empty; with
  secrets it gets its own.

## Through the API

Environments are recorded by the client that built them:

```
farstar.v1.EnvironmentService
  PutEnvironment     name, repo, snapshot_id, recipe, recipe_path, recipe_hash, image,
                     base_commit, tools, ports, auto_stop_after, directory, build_duration
  GetEnvironment     name (or ID)
  ListEnvironments   repo
  DeleteEnvironment  name   (deletes the snapshot too)
```

The connection and provider come from the snapshot. A snapshot that belongs
to an environment cannot be deleted on its own (`farstar snapshots rm` says
which environment to delete instead). The SDKs expose this as
`farstar.environments` (`put`, `get`, `list`, `delete`).
