# Farstar Python SDK

[Farstar](https://farstar.sh) is the session layer for any sandbox. You bring your own
sandbox-provider accounts; Farstar creates sandboxes there and gives you one API for
commands, files, terminals, ports and previews.

```bash
pip install farstar                # or: uv add farstar
pip install "farstar[terminal]"    # adds interactive terminals (WebSocket)
```

Python 3.9+. Fully typed (`py.typed`). The only runtime dependency is `httpx`;
`websockets` is needed for terminals only.

## Quickstart

```python
from farstar import Farstar, Resources

farstar = Farstar()  # reads FARSTAR_API_KEY (and FARSTAR_API_URL, default https://api.farstar.sh)

with farstar.sandboxes.create(
    image="python:3.12",
    resources=Resources(cpu=2, memory_mb=4096),
    lifetime="2h",
) as sandbox:  # deleted when the block exits
    sandbox.files.write("/work/hello.py", "print('hello from the sandbox')")

    result = sandbox.exec("python /work/hello.py", cwd="/work")
    print(result.stdout, result.exit_code)

    for event in sandbox.exec_stream(["pip", "install", "requests"]):
        if event.type in ("stdout", "stderr"):
            print(event.text, end="")

    print(sandbox.preview_url(3000, token=True))  # a link that opens in a browser
```

Everything exists in an async form with the same names:

```python
import asyncio
from farstar import AsyncFarstar


async def main() -> None:
    async with AsyncFarstar() as farstar:
        async with await farstar.sandboxes.create(image="python:3.12") as sandbox:
            result = await sandbox.exec("python -V")
            async for event in sandbox.exec_stream("pip list"):
                ...
            url = await sandbox.preview_url(3000, token=True)


asyncio.run(main())
```

## Sandboxes

```python
sandbox = farstar.sandboxes.create(
    image="python:3.12",  # OCI image, or a provider template name
    resources=Resources(cpu=2, memory_mb=4096, disk_gb=10),
    env={"STAGE": "ci"},
    labels={"team": "platform"},
    connections=["e2b-main", "daytona"],  # tried in order; default: all, by priority
    region="eu",
    lifetime="2h",  # delete this long after creation
    auto_stop_after="15m",  # stop after this much idle time
    secrets=["github"],  # usable through the egress proxy
    allowed_hosts=["registry.npmjs.org", "*.example.com"],  # extra hosts, without a secret
    pool=None,  # take a pre-warmed sandbox from a pool
    snapshot="",  # restore a snapshot instead of an image
    idempotency_key=None,  # makes the call safe to retry
    wait=True,  # False: return once accepted, then wait_until_running()
)

farstar.sandboxes.get("sbx...")  # -> Sandbox
farstar.sandboxes.list(labels={"team": "platform"}, include_terminated=False)

sandbox.id, sandbox.state, sandbox.info  # info: SandboxInfo (provider, region, attempts, ...)
sandbox.refresh()  # re-read the record
sandbox.stop()
sandbox.start()
snapshot = sandbox.snapshot("after-install")  # restore with create(snapshot=snapshot.id)
sandbox.delete()
```

A sandbox created with `secrets` can reach only its secrets' hosts over HTTPS. List every
other host it needs in `allowed_hosts`; no secret is sent to those.
`sandbox.info.allowed_hosts` shows what a sandbox was created with.

Durations (`lifetime`, `timeout`, `ttl`, ...) accept seconds, a `timedelta`, or a string
such as `"90s"`, `"30m"` or `"1h30m"`.

### Commands

```python
result = sandbox.exec("pytest -q", cwd="/work", env={"CI": "1"}, timeout="10m")
result.stdout, result.stderr, result.exit_code, result.ok  # also stdout_bytes / stderr_bytes

sandbox.exec(["git", "status"])  # a list runs as-is, without a shell
sandbox.exec("cat", stdin="input")  # str or bytes
sandbox.exec("make", check=True)  # raise CommandError on a non-zero exit
```

A string runs through `sh -c`. A non-zero exit code is a normal result unless
`check=True`. `timeout` kills the command and raises `CommandTimeoutError`.

`exec_stream` yields `ExecEvent`s as output is produced: `type` is `"stdout"` or `"stderr"`
(with `data` bytes and `text`), and the last event is `"exit"` with `exit_code`. Leaving the
loop early kills the command.

### Files

Paths are absolute. Writes are atomic and create parent directories.

```python
sandbox.files.write("/work/config.json", '{"debug": true}')
sandbox.files.write("/work/run.sh", script_bytes, mode=0o755)
data: bytes = sandbox.files.read("/work/out.bin")
text: str = sandbox.files.read_text("/work/config.json")
for entry in sandbox.files.list("/work"):  # FileEntry(name, size, mode, is_dir, modified_at)
    ...
sandbox.files.remove("/work/build")  # a file or a whole tree
```

File contents are held in memory; there is no streaming upload or download yet.

### Terminals

Needs `pip install "farstar[terminal]"`.

```python
with sandbox.terminal(cols=120, rows=40) as term:  # cmd defaults to the user's shell
    term.write("ls -la\n")
    print(term.read(timeout=5))  # next chunk of bytes; None once ended
    term.resize(100, 30)
    term.write("exit\n")
    for chunk in term:  # until the command exits
        ...
    print(term.exit_code)
```

`term.wait()` discards output and returns the exit code; `wait(timeout=...)` raises
`TimeoutError` at the deadline even while output keeps arriving. Async: `async with await
sandbox.terminal() as term`, `await term.write(...)`, `async for chunk in term`.

The terminal's WebSocket does not go through `http_client`. Pass `ssl=` (an
`ssl.SSLContext`) to trust a private CA for it; proxies come from `HTTPS_PROXY` and
`HTTP_PROXY`.

### Previews

A port is served at `<scheme>://<port>-<sandbox id>.<preview domain>`. The scheme is `https`,
or `http` on an installation that serves previews without TLS; `preview_url` uses the one the
sandbox reports (`sandbox.preview_scheme`).

```python
sandbox.preview_url(3000)  # needs "Authorization: Bearer <ports token>"
sandbox.preview_url(3000, token=True, ttl="30m")  # mints a ports-only token into the link
```

With `token=True` the link opens in a browser: the relay moves the token into a cookie and
redirects to the clean URL. Treat such a link as a credential until it expires.

The preview domain must be a plain hostname, optionally with a port and a scheme
(`http://preview.localhost:8080`). A domain with a path, a query, a fragment or user info
raises `ValueError`, so a link and its token cannot be sent to another host.

### Public ports

A public port is reachable on a hostname of its own **without any Farstar token**: anyone
with the URL reaches it. Only publish a port whose application authenticates its users
itself. See [docs/public-ports.md](../../docs/public-ports.md).

```python
port = farstar.public_ports.publish(sandbox.id, 3000)  # again: the same hostname
port.url  # use as given; do not build it from port.label
farstar.public_ports.list()  # the tenant's; or list(sandbox.id)
farstar.public_ports.unpublish(sandbox.id, 3000)  # revokes the hostname
```

### Sandbox tokens and `Sandbox.connect`

Calls into a sandbox go to the relay and are authorized by a sandbox token, which expires
(one hour after create). Sandboxes from `create`, `get` and `list` refresh it for you, using
your API key.

To hand a sandbox to a process that must not hold your API key, give it a token:

```python
token = sandbox.create_token(["exec", "files"], ttl="30m")  # any of exec, files, ports

# elsewhere, without an API key:
from farstar import Sandbox

sandbox = Sandbox.connect(id=sandbox_id, relay_url=relay_url, token=token.token)
sandbox.exec("echo hi")
```

A connected sandbox cannot refresh its token or call lifecycle methods. Once the token
expires, calls raise `TokenExpiredError`; lifecycle calls raise `APIKeyRequiredError`. Pass
`preview_domain=` to `connect` if you need `preview_url`, and `preview_scheme="http"` when
the sandbox reports that scheme.

## Sessions and environments

A session is a named, long-lived unit of work in a sandbox that any client
can list, resume and end; its sandbox stops when idle. An environment is a
snapshot with a repository's dependencies. See docs/sessions.md and
docs/environments.md.

```python
from farstar import SessionSandbox, SessionSource

created = farstar.sessions.create(
    name="fix-login",
    tool="my-agent",
    sandbox=SessionSandbox(image="node:22", secrets=["anthropic"]),
    source=SessionSource(repo="github.com/acme/app"),
    auto_stop_after="20m",  # default 30m; 0 means never
)
farstar.sessions.list(repo="github.com/acme/app")
resumed = farstar.sessions.resume("fix-login")  # starts a stopped sandbox
farstar.sessions.end("fix-login")  # deletes the sandbox

envs = farstar.environments.list(repo="github.com/acme/app")
```

The async client has the same methods as coroutines.

## Connections, secrets, pools, snapshots, usage

```python
farstar.connections.providers()  # supported providers and their credential keys
conn = farstar.connections.create(
    name="e2b-main", provider="e2b", credentials={"api_key": "..."}, priority=10
)
farstar.connections.create(name="local", provider="docker")  # a provider without credentials
farstar.connections.list()
farstar.connections.update(conn.id, priority=0, credentials={"api_key": "..."})
farstar.connections.test(conn.id)  # conformance probe -> ConnectionTestResult
farstar.connections.delete(conn.id)

# Secrets never enter the sandbox: it sees a placeholder, and the egress proxy swaps in the
# value on requests to the allowed hosts.
farstar.secrets.put("github", "ghp_...", hosts=["api.github.com"], env="GITHUB_TOKEN")
farstar.secrets.list()
farstar.secrets.delete("github")

farstar.pools.put("warm-python", connection="e2b-main", image="python:3.12", size=3, max_age="30m")
farstar.pools.list()
farstar.pools.delete("warm-python")

farstar.snapshots.list()
farstar.snapshots.delete(snapshot.id)

# Sandbox time used, in total and per connection. Without arguments: the last 30 days.
usage = farstar.usage.get(
    start=datetime(2026, 1, 1, tzinfo=timezone.utc), end=datetime(2026, 2, 1, tzinfo=timezone.utc)
)
usage.sandbox_seconds  # seconds sandboxes spent started within the period
usage.sandboxes  # sandboxes started at any point within it
usage.connections  # [ConnectionUsage(connection_id, provider, sandbox_seconds, sandboxes)]
```

## Errors

Every error derives from `FarstarError`.

| Exception | When |
| --- | --- |
| `APIError` | The control plane or relay returned an error. Has `code` (Connect code such as `not_found`, `failed_precondition`), `message` and `status`. |
| `AuthenticationError` | Invalid API key or sandbox token (`APIError`). |
| `TokenExpiredError` | The sandbox token expired and there is no API key to refresh it (`AuthenticationError`). |
| `PermissionDeniedError` | Valid credentials, but not allowed, e.g. a token without the needed scope (`APIError`). |
| `NotFoundError` | No such sandbox, file, ... (`APIError`). |
| `SandboxNotConnectedError` | The sandbox's agent is not connected to the relay: stopped or still starting (`APIError`). |
| `ExecError` | A command could not be started, or its output stream broke. |
| `CommandTimeoutError` | A command exceeded its `timeout` (`ExecError`). |
| `CommandError` | Non-zero exit with `check=True`; carries `result`. |
| `TerminalError` | A terminal could not be opened or is closed. |
| `APIKeyRequiredError` | No API key configured, or a control-plane call on a `Sandbox.connect` sandbox. |
| `WaitTimeoutError` | `wait_until_running` gave up. |
| `TransportError` | No response: DNS, connection, TLS or timeout. |

## Configuration

```python
Farstar(
    api_key="...",
    base_url="https://farstar.internal.example.com",
    http_client=httpx.Client(proxy="http://proxy:3128"),
)
```

`api_key` defaults to `FARSTAR_API_KEY`; `base_url` to `FARSTAR_API_URL`, then
`https://api.farstar.sh`. A client you pass as `http_client` (`httpx.AsyncClient` for
`AsyncFarstar`) stays yours to close. `Farstar` is a context manager, or call `close()`.

## Development

```bash
uv sync
uv run pytest
uv run mypy --strict
uv run ruff check
```

The end-to-end tests run against a real relay when `FARSTAR_E2E_RELAY_URL`,
`FARSTAR_E2E_SANDBOX` and `FARSTAR_E2E_TOKEN` (a sandbox token with the exec and files
scopes) are set; otherwise they are skipped.

## License

Apache-2.0
