// Package docker is the local Docker provider driver.
//
// It exists so developers and CI can run Farstar end to end on one machine
// with no cloud account. A sandbox is a plain container on a Docker daemon,
// driven through the docker CLI with os/exec; there is no Docker SDK
// dependency.
//
// It is NOT a security boundary. Containers share the host kernel, run as
// root by default, can reach the host and the local network, and anyone with
// access to the Docker daemon can read their environment and files. Never use
// this driver to run code you do not trust; see README.md.
//
// # Credentials
//
// The driver reads these provider.Credentials keys, all optional:
//
//   - "host": the Docker daemon to talk to, in DOCKER_HOST form (for example
//     "unix:///var/run/docker.sock" or "ssh://user@machine"). Empty uses the
//     docker CLI default, including the current docker context.
//   - "network": a Docker network every sandbox is attached to (docker run
//     --network). Empty uses the daemon's default bridge network.
//
// # Mapping
//
// The provider sandbox ID is the full container ID. Every container carries
// the labels in Spec.Labels plus "farstar.managed=true" and
// "farstar.idempotency-key=<key>". The driver refuses to stop, start,
// snapshot or delete a container without the managed label, and treats it as
// missing in Get, so a wrong ID can never touch a container Farstar did not
// create.
//
// Containers are started with docker's --init and an overridden entrypoint
// that only keeps the container alive ("sleep infinity", or a shell loop for
// images whose sleep does not understand "infinity"). The image's own
// ENTRYPOINT and CMD never run. The image therefore needs a sleep binary or
// /bin/sh; distroless and scratch images cannot be sandboxes.
//
// A snapshot is a local image made with docker commit, named
// "farstar-snapshot/<name>:<random>". It holds the container's disk, not its
// processes or memory. It also holds the container's labels and environment,
// so a sandbox created from a snapshot inherits both unless Spec overrides
// them.
//
// # Spec fields
//
// Image, Snapshot, CPU, MemoryMB, Env, Labels and IdempotencyKey are
// honoured. DiskGB, Region and AutoStopAfter are ignored: Docker has no
// portable disk quota, no regions, and no idle detection. A non-empty GPU is
// rejected with provider.KindUnsupported.
//
// # Errors
//
// Failures are returned as *provider.Error. A missing container or snapshot is
// KindNotFound; an image that cannot be pulled or parsed, a bad option, or an
// operation on a sandbox in the wrong state (Exec on a stopped sandbox) is
// KindInvalid; an unreachable daemon, a missing docker binary, and a call that
// ran out of time are KindUnavailable.
//
// Every call honours ctx. When ctx has no deadline the driver applies its own
// so a hung daemon cannot block a caller forever. Cancelling an Exec stops the
// docker CLI, but Docker does not kill the process inside the container.
package docker
