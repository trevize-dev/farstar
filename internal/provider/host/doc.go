// Package host is the "host" provider driver: it turns the machine the
// Farstar server runs on into sandboxes, without Docker or any cloud account.
// It is meant for a developer's own VPS or workstation.
//
// A sandbox is a private directory plus processes that run as the server's
// own user. It is NOT an isolation boundary: every sandbox shares the kernel,
// the Unix user, the network, the other sandboxes' files (they are readable
// with an absolute path) and everything else the server's user can reach.
// Only run code you would run in your own shell. See README.md.
//
// # Credentials
//
//   - "root": the directory sandboxes are created in. Default
//     "<state dir>/sandboxes", where the state dir is the one "farstar local"
//     uses (FARSTAR_LOCAL_DIR, $XDG_DATA_HOME/farstar or
//     ~/.local/share/farstar).
//
// # Layout
//
// Sandbox <id> lives in <root>/<id>:
//
//	meta.json  state, labels, environment and idempotency key
//	home/      $HOME and the working directory of every command
//	tmp/       $TMPDIR; tmp/.farstar is what the control plane sees as /tmp/.farstar
//
// The control plane writes the agent and the egress CA bundle under the fixed
// path /tmp/.farstar. Exec and WriteFile map that prefix (in command
// arguments, in environment values and in WriteFile paths) to the sandbox's
// own tmp/.farstar, so two sandboxes on one machine never share an agent, a
// pid file or a CA bundle. WriteFile refuses any other path outside the
// sandbox directory.
//
// # Processes
//
// Every process the driver starts runs in a new session with a minimal
// environment built from scratch (the server's environment, which holds its
// keys, is never passed on) and with FARSTAR_HOST_SANDBOX set to the
// sandbox directory. Children inherit that variable, including processes that
// detach, start their own session or are reparented to init. On Linux, Delete
// and Stop find every process of the server's user that carries the marker,
// or whose working directory is inside the sandbox, and kill it. The marker
// lives in the processes themselves, so tracking survives a restart of the
// server. A process that clears its own environment and leaves the sandbox
// directory escapes this; on a shared kernel nothing short of cgroups or
// containers can prevent that. macOS does not let other processes read the
// environment, so there the driver records each command's session in
// <dir>/sessions and kills the sessions' members and their descendants (see
// procs_darwin.go and README.md).
//
// # Spec fields
//
// Env, Labels and IdempotencyKey are honoured. Image is ignored: a host
// sandbox always runs this machine's userland (Capabilities.CustomImage is
// false). CPU, MemoryMB, DiskGB, Region, AutoStopAfter and Lifetime are
// ignored. GPU and Snapshot are rejected with provider.KindUnsupported.
//
// Stop kills every process and keeps the directory; Start marks the sandbox
// running again, and the control plane then starts a fresh agent in it.
package host
