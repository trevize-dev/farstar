# Docker provider driver

The `docker` driver runs Farstar sandboxes as containers on a Docker daemon,
usually the one on your own machine. It exists so you can run Farstar end to
end, control plane, relay, agent and sandbox, on a laptop or in CI without a
cloud account.

## It is not an isolation boundary

Do not run code you do not trust in it. A sandbox from this driver is an
ordinary container:

- It shares the host kernel and runs as root unless the image says otherwise.
- It can reach the host (see below), your local network and the internet.
  There is no egress policy; `NativeEgressPolicy` is false.
- Anyone who can talk to the Docker daemon can read its environment
  (`docker inspect`), its files, and its snapshots. Values in `Spec.Env` are
  also visible in the host's process list while the `docker` command runs.
- CPU and memory limits are resource limits, not a security control.

Use a real sandbox provider (Daytona, E2B, ...) for untrusted workloads.

## Using it

The driver registers as `docker` and shells out to the `docker` CLI, which
must be on `PATH`. Credentials, all optional:

| Key       | Meaning                                                                                       |
| --------- | --------------------------------------------------------------------------------------------- |
| `host`    | Daemon to use, in `DOCKER_HOST` form. Empty uses the CLI default and current docker context.   |
| `network` | Docker network to attach every sandbox to. Empty uses the default bridge network.             |
| `pids_limit` | Most processes one container may run (`--pids-limit`). Default 4096; `0` means no limit.   |

```go
import (
	"farstar.sh/farstar/internal/provider"
	_ "farstar.sh/farstar/internal/provider/docker"
)

drv, err := provider.New("docker", provider.Credentials{})
```

## How the agent reaches the relay

The agent inside the sandbox dials out to the Farstar relay. With this driver
the relay normally runs on the host, so every container is started with

```
--add-host host.docker.internal:host-gateway
```

which makes `host.docker.internal` resolve to the host on Linux as well as on
Docker Desktop and OrbStack. Point the agent at
`host.docker.internal:<relay port>`, not at `localhost`: inside the container
`localhost` is the container itself.

Two things to check when the agent cannot connect:

- On Linux the relay must listen on an address the container can route to:
  `0.0.0.0` or the Docker bridge address, not only `127.0.0.1`. Docker Desktop
  and OrbStack forward to the host's loopback, so `127.0.0.1` works there.
- With a remote daemon (`host` set to another machine),
  `host.docker.internal` is that machine, not yours. Run the relay there or
  give the agent an address it can reach.

If the relay itself runs in a container, put it and the sandboxes on one
user-defined network with the `network` credential and use the relay's
container name instead.

## What a sandbox is

- **Create** runs `docker create` + `docker start` with `--init` and an
  entrypoint that only keeps the container alive: `sleep infinity`, or a
  `/bin/sh` loop when the image's `sleep` rejects `infinity`. The image's own
  `ENTRYPOINT` and `CMD` never run. The image needs `sleep` or `/bin/sh`, so
  distroless and scratch images do not work. Create returns once a command
  can be executed in the container.
- The provider sandbox ID is the full container ID.
- **Labels**: everything in `Spec.Labels`, plus `farstar.managed=true` and
  `farstar.idempotency-key=<key>`. Find everything the driver made with
  `docker ps -a --filter label=farstar.managed=true`.
- **Idempotency**: Create first looks for a container with the key's label and
  returns it. The container is also named after a hash of the key, so two
  concurrent Creates with one key cannot both succeed.
- **Limits**: `Spec.CPU` becomes `--cpus`, `Spec.MemoryMB` becomes `--memory`
  and `--memory-swap` with the same value, so no swap comes on top. Every
  container gets `--pids-limit` (see `pids_limit`). `DiskGB`, `Region` and
  `AutoStopAfter` are ignored. `GPU` is rejected.
- **Exec** is `docker exec`; with `Detach` it is `docker exec --detach`.
  A command that runs and fails is reported through `ExitCode`, not as an
  error. Cancelling the context stops the CLI, but Docker leaves the process
  in the container running.
- **WriteFile** streams a one-file tar archive to `docker cp`. Missing parent
  directories are created; the file is owned by root. No data is an empty
  file.
- **Stop / Start** are `docker stop` and `docker start`. The disk survives,
  processes do not: the agent has to be started again after Start.
- **Snapshot** is `docker commit` to a local image named
  `farstar-snapshot/<name>:<random>`. It captures the disk only, never memory.
  The image also keeps the labels and environment of the sandbox it was taken
  from, so a sandbox restored from it inherits them unless the new Spec sets
  the same keys. The variables Farstar set for that one sandbox are emptied
  first: the proxy variables (whose URL holds the sandbox's egress token),
  `FARSTAR_*` variables, and any variable holding a secret placeholder
  (`fst_ph_...`). Docker cannot remove a variable from an image, so they stay
  set to the empty string, which clients treat like an unset proxy. The CA
  bundle variables are kept; they name files inside the snapshot. Snapshots
  live in the daemon's image store and are not pushed anywhere.
- **Delete** is `docker rm --force --volumes` and succeeds when the container
  is already gone.

The driver only ever touches containers labelled `farstar.managed=true` and
images under `farstar-snapshot/`. Given the ID of any other container it
reports not-found, and it refuses to delete it.

## Errors

| Situation                                                              | Kind          |
| ---------------------------------------------------------------------- | ------------- |
| Container or snapshot does not exist                                   | `not_found`   |
| Image cannot be pulled or parsed, bad option, missing network          | `invalid`     |
| Wrong state, e.g. Exec on a stopped sandbox, deleting a snapshot in use | `invalid`     |
| Docker Hub pull rate limit                                             | `rate_limited`|
| `Spec.GPU` set                                                         | `unsupported` |
| Daemon unreachable, `docker` not installed, deadline exceeded          | `unavailable` |

## Tests

```sh
go test -race ./internal/provider/docker/...
```

These are integration tests against the local daemon; they skip when
`docker info` fails. They pull `alpine:3` and label everything they create
with `farstar-test=docker-driver`. Cleanup removes exactly the containers,
images and networks carrying that label and nothing else. If a run is killed
half-way, the next run's cleanup picks up the leftovers, or remove them by
hand:

```sh
docker ps -aq --filter label=farstar-test=docker-driver | xargs -r docker rm -f
```
