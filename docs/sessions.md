# Sessions

## The session API (for tool integrations)

A **session** is a named, long-lived unit of work in a sandbox. It is stored
by the control plane, so every client can list, resume and end it. It is
tool-neutral: opencode is one tool, T3 Code another.

```
farstar.v1.SessionService
  CreateSession   name, sandbox_id | sandbox (a CreateSandboxRequest), tool, tool_config,
                  source, directory, branch, environment, auto_stop_after
                  -> session, created_sandbox, token, token_expires_at
  GetSession      id (an ID, or the name of a session that has not ended) -> session
  ListSessions    include_ended, repo, tool -> sessions
  UpdateSession   id, tool_config (merged; "" deletes a key), branch?, directory?,
                  auto_stop_after?, base_commit? -> session
  ResumeSession   id -> session, token, token_expires_at, started
                  (starts a stopped sandbox and waits for its agent)
  EndSession      id, keep_sandbox -> session (deletes the sandbox unless keep_sandbox)

Session
  id, name, state (STARTING | RUNNING | STOPPED | LOST | ENDED), sandbox_id, sandbox_state,
  tool, tool_config map<string,string>, directory, branch, environment,
  source { repo, repo_path, host, base_branch, base_commit },
  auto_stop_after (unset on create = 30m; 0 = never),
  activity { busy, reasons[], last_active_at, checked_at },
  stop_reason ("idle" | "user"), can_stop, connection_id, provider,
  created_at, updated_at, ended_at
```

- `source.repo` identifies a repository across clones: the normalized origin
  URL (`github.com/acme/app`), or `root:<sha of the first commit>` when there
  is no remote. Environments match on the same value.
- `tool_config` is opaque to the server. The opencode integration keeps
  `port`, `process` (the supervised process name), `version` there, and
  `owns_sandbox: "false"` when the session runs on a sandbox it did not
  create (`--sandbox`), which `end` then keeps.
- `can_stop=false` means the sandbox's provider cannot stop sandboxes: an
  idle session keeps running and keeps costing money.

The agent's side of a session (all through the relay with a sandbox token):

```
GET    /agent/v1/activity                          any token for the sandbox
PUT    /agent/v1/activity/holds/{name}             exec    {"ttl_seconds": N}
DELETE /agent/v1/activity/holds/{name}             exec
GET    /agent/v1/processes                         exec    -> [ProcessStatus]
PUT    /agent/v1/processes/{name}                  exec    ProcessSpec -> ProcessStatus
GET    /agent/v1/processes/{name}                  exec    -> ProcessStatus
POST   /agent/v1/processes/{name}/restart          exec    -> ProcessStatus
GET    /agent/v1/processes/{name}/logs?tail=N      exec    -> text
DELETE /agent/v1/processes/{name}                  exec    stops it and forgets it
```

`ProcessSpec` is `{cmd, cwd, env, restart: "always"|"on-failure"|"never",
keep_awake, activity: {kind: "opencode"|"http", url, username, password}}`.
The Go client is `agentapi.Client` (`Activity`, `Hold`, `Release`,
`StartProcess`, `Processes`, `Process`, `RestartProcess`, `ProcessLogs`,
`StopProcess`).

## What a session is

On a rented VPS you start a coding agent, close the laptop, and come back to
find it still working, with your repository, dependencies and tools where you
left them. A Farstar session gives you the same without a server to manage:

- **It keeps running when you leave.** Quitting the local client detaches;
  the sandbox and the tool's server stay up, supervised by the sandbox agent.
- **It stops when nobody needs it.** Sandboxes bill by the second, so a
  session's sandbox is stopped after `auto_stop_after` of idle time (30
  minutes by default) and started again when you come back. Its disk, so the
  checkout and everything installed, survives the stop.
- **It is one unit per thread of work.** A session is a sandbox, so several
  sessions of one repository (`--name fix-login`, `--name add-tests`) never
  step on each other.

```
farstar opencode --name fix-login      # start; quit opencode to detach
farstar sessions                       # list, with state and last activity
farstar attach fix-login               # come back (starts a stopped sandbox)
farstar pull fix-login                 # bring the work back as branch farstar/fix-login
farstar end fix-login                  # pull, then delete the sandbox
```

## Commands

| Command | What it does |
|---|---|
| `farstar opencode [--name N]` | Starts a session, or resumes the one called N. Detaches when opencode exits; `--rm` ends the session instead (pull, then delete). `--auto-stop D` sets the idle time (`0` = never). |
| `farstar sessions [--all] [--here] [--tool T] [--json]` | Lists sessions: state, tool, sandbox, where it came from, what keeps it busy or how long it has been idle, auto-stop. |
| `farstar attach NAME\|ID [--no-attach]` | Starts the sandbox when it is stopped, makes sure the tool's server runs, forwards its port again and opens the local client. |
| `farstar pull NAME\|ID` | Commits what is uncommitted in the session's checkout and fetches the new commits into `farstar/NAME` (fast-forwarded on later pulls). The session keeps running. |
| `farstar end NAME\|ID [--discard]` | Pulls, then ends the session and deletes its sandbox. Nothing is ended when the pull fails; `--discard` ends without pulling. |

`pull` and `end` need the repository the session came from (its path is
recorded) or another clone of it in the current directory.

## States

| State | Meaning |
|---|---|
| `starting` | The sandbox is being created or started. |
| `running` | The sandbox runs. |
| `stopped (idle)` / `stopped (user)` | The sandbox is stopped, for being idle or by `farstar stop`. `attach`, `pull` and `end` start it. |
| `lost` | The sandbox failed or was deleted behind the session's back. `farstar end NAME --discard` removes the session. |
| `ended` | Listed with `--all` only. Its name is free again. |

## When is a session idle?

Client traffic alone is the wrong signal: an agent can work for an hour with
nobody attached, and a stop in the middle loses that work. So the sandbox
agent decides, from what it can see inside the sandbox, and errs on the side
of busy. The sandbox is busy while any of these holds:

- a command (`exec`), a terminal, a port-forward connection (also a preview
  request), a reverse listener (`expose`), a desktop stream or a file transfer
  is in flight through the agent;
- a **keep-alive hold** is active (see below). `farstar opencode` and
  `farstar attach` hold the sandbox while they run, so an attached client
  counts even when no connection is open through the forward;
- a **supervised process reports itself busy**. For opencode the agent asks
  opencode's own server, `GET /api/session/active` (opencode 2.4): busy while
  any opencode session runs. When that probe cannot be answered, the agent
  falls back to the CPU time of the server and all its children (busy above
  1% of wall time between two samples), and when even that cannot be read it
  counts as busy.

A supervised process without a probe, such as a dev server waiting for
requests, does not keep the sandbox awake; set `keep_awake` for one that
should. Whether opencode lists a session that waits for a permission answer
as running has not been checked; if it does, such a session keeps the
sandbox awake until it is answered or the session ends.

The control plane asks the agent every 30 seconds (`GET /v1/activity`
through the relay; the relay has no database), records what it said on the
sandbox, and stops the sandbox when it has been idle longer than
`auto_stop_after`. An idle stop therefore happens between `auto_stop_after`
and `auto_stop_after` + 30 s after the last activity. Idle time is counted by
the agent, so clocks do not matter, and starts over when the agent restarts.

Nothing is ever deleted for being idle. Only sessions stop: a sandbox created
with `farstar create` is never stopped by this (its `--auto-stop` is a hint
passed to the provider). When several open sessions share a sandbox it is
stopped only when none of them says never, after the longest of their
timeouts.

**Providers that cannot stop.** On a connection whose driver cannot stop
sandboxes, an idle session keeps running. `farstar sessions` marks it
"costs money while idle", the detach message says so, and the API reports
`can_stop: false`.

### Keep-alive holds

A workload can keep its sandbox awake for a while, for example a long build
that prints nothing:

- through the API: `PUT /agent/v1/activity/holds/NAME` with
  `{"ttl_seconds": 600}`, `DELETE` to release (exec scope), or
  `agentapi.Client.Hold` / `Release`;
- from inside the sandbox, without credentials: write a file
  `/tmp/.farstar/holds/NAME`. It holds until the Unix time written in it, or
  for two minutes after its last modification when it is empty:

  ```sh
  echo $(( $(date +%s) + 3600 )) > /tmp/.farstar/holds/migration
  ...
  rm /tmp/.farstar/holds/migration
  ```

Holds are capped at 24 hours.

## Resuming

`farstar attach` (and `pull`, `end`, `opencode --name`) call
`ResumeSession`, which starts a stopped sandbox, starts the agent again with
a fresh token and waits until it is connected. The agent then restarts the
supervised processes it had: opencode's server comes back on its own with the
same password and the same opencode sessions, because opencode keeps them on
the sandbox's disk. `attach` only forwards the port again and opens the local
client. On local Docker the whole resume took about a second.

## Supervised processes

The agent runs named long-running processes independently of the request
that started them. A process

- runs in its own session (`setsid`), so neither the end of the request nor
  an agent restart stops it;
- is restarted according to its policy (`always`, the default,
  `on-failure` or `never`), with back-off from 1 s to 30 s;
- is recorded under `/tmp/.farstar/processes`, so an agent that starts again
  adopts it when it still runs (PID and start time must match) and starts it
  again when it does not, as after a sandbox stop and start;
- writes stdout and stderr to `/tmp/.farstar/processes/NAME.log`, rotated at
  8 MiB.

```
PUT /agent/v1/processes/opencode
{"cmd": ["/root/.farstar/opencode/2.4.1/opencode", "serve", "--hostname", "127.0.0.1", "--port", "4096"],
 "cwd": "/home/me/app", "env": {"OPENCODE_PASSWORD": "…"}, "restart": "always",
 "activity": {"kind": "opencode", "url": "http://127.0.0.1:4096", "username": "opencode", "password": "…"}}
```

Putting the same spec again returns the running process; a different spec
replaces it. Status never includes environment values, only their names. The
spec is stored in the sandbox so the process can be restarted: like
everything in a sandbox it may hold placeholders, never real secret values.

## Through the SDKs

```ts
const { session, token } = await farstar.sessions.create({
  name: "fix-login", tool: "my-tool", sandbox: { image: "node:22" }, autoStopAfter: "20m",
});
const { started } = await farstar.sessions.resume("fix-login");
await farstar.sessions.end("fix-login");
```

```python
created = farstar.sessions.create(name="fix-login", tool="my-tool",
                                  sandbox=SessionSandbox(image="node:22"))
farstar.sessions.resume("fix-login")
farstar.sessions.end("fix-login")
```

## Limits

- Sessions are tenant-wide: a name is unique among a tenant's open sessions,
  not per user.
- `pull` commits uncommitted work in the sandbox checkout as it pulls, also
  while the agent is working there.
- A resumed session's checkout is used as it is: local changes made after the
  session started are not sent again. Start another session for them.
- The opencode busy probe is written against opencode 2.4.1's API; it was
  checked against a real 2.4.1 server for the idle answer. A server that
  stops answering falls back to CPU time, which can keep a sandbox up longer.
