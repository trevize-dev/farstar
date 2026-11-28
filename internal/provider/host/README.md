# host driver

The `host` driver turns the machine the Farstar server runs on into
sandboxes, without Docker or a cloud account. It is meant for a developer's
own VPS (see [docs/your-own-machine.md](../../../docs/your-own-machine.md)).

```
farstar connections add host --provider host [--credential root=/srv/farstar]
```

## It is NOT an isolation boundary

A host sandbox is a directory and some processes running **as the server's
own user**. Sandboxes share the kernel, the user, the network, and each
other's files: any sandbox can read every other sandbox, the server's state
directory (including its signing key) and everything else that user can.
`--image` is ignored. Never run code you do not trust; use `docker` or a cloud
provider for that. The CLI prints a warning when a host connection is added,
and `Capabilities` advertises nothing beyond `stop`.

## Credentials

| Key | Default | Meaning |
|---|---|---|
| `root` | `<state dir>/sandboxes` | Directory sandboxes are created in (absolute). The state dir is the one `farstar local` uses. |

## What a sandbox is

```
<root>/<id>/meta.json   state, labels, environment, idempotency key
<root>/<id>/home/       $HOME and the working directory of every command
<root>/<id>/tmp/        $TMPDIR
<root>/<id>/tmp/.farstar/   what the control plane sees as /tmp/.farstar
```

The control plane installs the agent under the fixed path `/tmp/.farstar`. The
driver maps that prefix, wherever it appears in a command's arguments, in
environment values and in WriteFile paths, to the sandbox's own
`tmp/.farstar`. Two sandboxes on one machine therefore have separate agents,
pid files and CA bundles, and the control plane needs no change. WriteFile
refuses any other path outside the sandbox directory.

Commands start in a new session, in `home/`, with an environment built from
scratch: `HOME`, `TMPDIR`, `PATH` (the server's plus the usual system
directories and `~/.local/bin`), `USER`, `LOGNAME`, `LANG`, `SHELL`, the
sandbox's environment, and the marker below. Nothing else of the server's
environment, which holds its keys, reaches a sandbox.

## Finding a sandbox's processes

Delete and Stop must kill everything a sandbox started, including processes
that detached, started their own session, or outlived their parent, and they
must do it after a server restart too. Nothing is kept in memory:

- **Linux:** every process carries `FARSTAR_HOST_SANDBOX=<sandbox dir>` in its
  environment, inherited by all its descendants however they detach. The
  driver scans `/proc/*/environ` of the server's user for it, and also takes
  every process whose working directory is inside the sandbox. A process that
  both clears its environment and leaves the sandbox directory escapes; on a
  shared kernel only cgroups or containers can prevent that.
- **macOS** (development only): a non-root process cannot read another's
  environment, so each command's session is recorded in `<dir>/sessions` with
  the leader's start time, and the sandbox's processes are the members of
  those sessions plus all their descendants. A process that starts its own
  session and is orphaned before Delete runs escapes.

The driver stops (SIGSTOP) every process it found before killing it
(SIGKILL), and repeats until none is left, so a parent cannot fork between the
scan and the kill.

## Lifecycle

| Call | What it does |
|---|---|
| Create | Makes the directory and `meta.json`. Idempotent by key. GPU and Snapshot are rejected (`unsupported`). |
| Get | Reads `meta.json`. |
| Exec | Runs the command as described above; `Detach` returns at once. Refused on a stopped sandbox. |
| WriteFile | Writes atomically (temp file and rename) to the mapped path. |
| Stop | Kills every process, keeps the directory, marks it stopped. |
| Start | Marks it running; the control plane then starts a fresh agent. |
| Delete | Kills every process and removes the directory. Idempotent. |

The agent binary is a Linux build, so host sandboxes work on Linux servers.
The driver itself runs on macOS for development and tests, but there is no
macOS agent.
