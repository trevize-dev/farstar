# farstar

The TypeScript SDK for [Farstar](https://farstar.sh), the session layer for any sandbox.

You bring your own sandbox-provider accounts. Farstar creates sandboxes there and gives you one API for commands, files, terminals, ports and previews, whichever provider a sandbox landed on.

Works in Node.js 20+, Bun, Deno, browsers and edge runtimes. It uses `fetch` and the global `WebSocket` (terminals need Node.js 22+).

## Install

```sh
npm install farstar     # or: bun add farstar, pnpm add farstar
```

## Quickstart

```ts
import { Farstar } from "farstar";

const farstar = new Farstar(); // reads FARSTAR_API_KEY

const sandbox = await farstar.sandboxes.create({
  image: "node:22",
  resources: { cpu: 2, memoryMb: 4096 },
  lifetime: "30m",
});

const result = await sandbox.exec("node --version");
console.log(result.stdout, result.exitCode);

await sandbox.files.write("/work/hello.txt", "hello\n");
console.log(await sandbox.files.readText("/work/hello.txt"));

await sandbox.delete();
```

## Client

```ts
const farstar = new Farstar({
  apiKey: "...",                      // default: FARSTAR_API_KEY
  baseUrl: "https://api.farstar.sh",  // default: FARSTAR_API_URL, then https://api.farstar.sh
  fetch,                              // optional custom fetch
  timeout: "15m",                     // per control-plane call; the default
});
```

A control-plane call that takes longer than `timeout` fails with code `deadline_exceeded`. Relay calls (commands, files, terminals) have no default limit; use their `timeout` or `signal`.

Durations are a number of seconds or a string such as `"90s"`, `"30m"`, `"1h30m"` or `"2d"`.

## Sandboxes

```ts
const sandbox = await farstar.sandboxes.create({
  image: "node:22",            // or snapshot: "<snapshot id>"
  resources: { cpu: 2, memoryMb: 4096, diskGb: 10 },
  env: { NODE_ENV: "test" },
  labels: { team: "web" },
  connections: ["main", "backup"], // tried in order; default is all, by priority
  region: "us",
  lifetime: "1h",              // delete after this long
  autoStopAfter: "10m",        // stop when idle
  secrets: ["GITHUB_TOKEN"],   // usable through the egress proxy
  allowedHosts: ["registry.npmjs.org", "*.example.com"], // extra hosts reachable without a secret
  pool: "warm",                // take a pre-warmed sandbox when one is ready
  idempotencyKey: "job-42",    // safe to retry
  wait: true,                  // false returns before the sandbox is running
});

// With wait: false, poll until the sandbox can be used:
const info = await sandbox.waitUntilRunning({ timeout: "5m" }); // the default; interval and signal are optional

await farstar.sandboxes.get(id);
await farstar.sandboxes.list({ labels: { team: "web" }, includeTerminated: false, limit: 100 });
await farstar.sandboxes.delete(id);

sandbox.id; sandbox.state; sandbox.info;  // info is what the control plane last reported
await sandbox.refresh();                  // fetch it again
await sandbox.stop();
await sandbox.start();
const snapshot = await sandbox.snapshot("before-deploy");
await sandbox.delete();

await farstar.snapshots.list();
await farstar.snapshots.delete(snapshot.id);
```

`waitUntilRunning` throws a `WaitTimeoutError` when the sandbox is still not running after `timeout`, and a `FarstarError` with code `failed_precondition` when it failed or was deleted.

A sandbox created with `secrets` can reach only its secrets' hosts over HTTPS. List every other host it needs in `allowedHosts`; no secret is sent to those. `sandbox.info.allowedHosts` shows what a sandbox was created with.

### Commands

A string runs through `sh -c`. An array runs as given, without a shell. A non-zero exit code is returned, not thrown.

```ts
const { stdout, stderr, exitCode } = await sandbox.exec("npm test", {
  cwd: "/work",
  env: { CI: "1" },
  stdin: "input",
  timeout: "5m",   // throws CommandTimeoutError
  signal,          // aborting kills the command
});

for await (const ev of sandbox.execStream(["make", "-j4"])) {
  if (ev.type === "exit") console.log("exit", ev.exitCode);
  else process[ev.type].write(ev.data); // ev.text is the same chunk as a string
}
```

Leaving the loop early also kills the command.

### Files

Paths are absolute.

```ts
await sandbox.files.write("/work/a.txt", "text", { mode: 0o644 }); // string, Uint8Array, ArrayBuffer or Blob
const bytes = await sandbox.files.read("/work/a.txt");   // Uint8Array
const text = await sandbox.files.readText("/work/a.txt");
const entries = await sandbox.files.list("/work");       // { name, size, mode, isDir, modifiedAt }[]
await sandbox.files.remove("/work");                     // file or whole directory
```

### Terminals

```ts
const term = await sandbox.terminal({ cols: 120, rows: 40 }); // cmd, cwd, env are optional
term.onData((bytes) => xterm.write(bytes));
term.onExit((exitCode) => console.log("exited", exitCode));   // null if the connection dropped
xterm.onData((input) => term.write(input));
term.resize(100, 30);
term.close();
```

Large input is split into 256 KiB frames. Output that arrives before the first `onData` listener is kept for it, up to the last 1 MiB. `cols` and `rows` must be whole numbers from 1 to 65535. Browsers cannot set headers on a WebSocket, so the terminal sends the sandbox token as a `token` query parameter; the relay removes it before the request reaches the sandbox. When the relay refuses the token and the client can mint a new one, the terminal retries once.

### Ports and previews

Every port of a sandbox is served at `<previewScheme>://<port>-<id>.<previewDomain>`. The scheme is `https`, or `http` on an installation that serves previews without TLS; `previewUrl` uses the one the sandbox reports in `sandbox.info.previewScheme`.

```ts
sandbox.previewUrl(3000);                          // needs "Authorization: Bearer <sandbox token>"
await sandbox.previewUrl(3000, { token: true });   // shareable link carrying a ports-only token
await sandbox.previewUrl(3000, { token: true, ttl: "10m" });
```

The preview domain must be a plain hostname, optionally with a port and a scheme (`http://preview.localhost:8080`). A domain with a path, a query, a fragment or user info is refused, so a link and its token cannot be sent to another host.

### Public ports

A public port is reachable on a hostname of its own **without any Farstar token**: anyone with the URL reaches it. Only publish a port whose application authenticates its users itself. See [docs/public-ports.md](../../docs/public-ports.md).

```ts
const port = await farstar.publicPorts.publish(sandbox.id, 3000); // again: the same hostname
port.url;                                                         // use as given; do not build it from port.label
await farstar.publicPorts.list();                                 // the tenant's; or { sandboxId }
await farstar.publicPorts.unpublish(sandbox.id, 3000);            // revokes the hostname
```

### Status

```ts
await sandbox.status();     // { connected, classes }: is the agent connected to the relay?
await sandbox.agentInfo();  // { version, hostname, os, arch }
```

### Supervised processes and keep-alive holds

```ts
// A long-running process the sandbox agent supervises (restarted on exit and after a stop and start).
await sandbox.processes.put("web", { cmd: ["npm", "run", "dev"], cwd: "/work", restart: "always", keepAwake: true });
await sandbox.processes.get("web");                 // { state, pid, restarts, exitCode, log, ... }
await sandbox.processes.logs("web", { tail: 50 });
await sandbox.processes.remove("web");

await sandbox.activity.get();                       // { busy, reasons, lastActiveAt, idleSeconds }
await sandbox.activity.hold("build", 600);          // keep a session's sandbox awake for 10 minutes
await sandbox.activity.release("build");

await sandbox.relayToken();                         // a valid sandbox token, for raw relay calls
```

## Using a sandbox from a browser

Never ship your API key to a browser. Create the sandbox on your server, mint a sandbox token, and attach to it in the page:

```ts
// server
const sandbox = await farstar.sandboxes.create({ image: "node:22" });
const { token } = await sandbox.createToken({ scopes: ["exec", "files"], ttl: "1h" });
// send { id: sandbox.id, relayUrl: sandbox.relayUrl, token } to the page

// browser
const sandbox = Farstar.connect({
  id, relayUrl, token,
  refreshToken: async () => (await fetch("/api/sandbox-token")).text(), // optional
});
await sandbox.exec("ls");
```

A sandbox attached this way can run commands, use files, terminals and `previewUrl(port)`. For preview URLs, also pass `previewDomain` and, when it is not `https`, `previewScheme` from `sandbox.info`. Lifecycle calls need an API key and throw a `FarstarError` with code `api_key_required`.

## Sandbox tokens

Everything inside a sandbox is authorized by a sandbox token that lasts one hour. With an API key the SDK mints and renews tokens for you. With `Farstar.connect` it calls your `refreshToken` callback; without one, calls made after the token expires throw `TokenExpiredError`.

## Sessions and environments

A session is a named, long-lived unit of work in a sandbox that any client
can list, resume and end; its sandbox stops when idle. An environment is a
snapshot with a repository's dependencies. See docs/sessions.md and
docs/environments.md.

```ts
const { session, token } = await farstar.sessions.create({
  name: "fix-login",
  tool: "my-agent",
  sandbox: { image: "node:22", secrets: ["anthropic"] },
  source: { repo: "github.com/acme/app" },
  autoStopAfter: "20m", // default 30m; 0 means never
});
await farstar.sessions.list({ repo: "github.com/acme/app" });
const { started, token: fresh } = await farstar.sessions.resume("fix-login"); // starts a stopped sandbox
await farstar.sessions.update("fix-login", { toolConfig: { port: "4096" } });
await farstar.sessions.end("fix-login"); // deletes the sandbox

const [env] = await farstar.environments.list({ repo: "github.com/acme/app" });
await farstar.sessions.create({ name: "from-env", sandbox: { snapshot: env.snapshotId }, environment: env.name });
```

## Connections, secrets, pools and usage

```ts
await farstar.connections.providers();   // providers and the credential keys each reads
await farstar.connections.create({ name: "main", provider: "e2b", credentials: { api_key: "..." }, priority: 0 });
await farstar.connections.create({ name: "local", provider: "docker" }); // a provider that reads no credentials
await farstar.connections.list();
await farstar.connections.update(id, { priority: 1 });
await farstar.connections.test(id);      // conformance probe: { ok, steps }
await farstar.connections.delete(id);

await farstar.secrets.put("GITHUB_TOKEN", { value: "ghp_...", hosts: ["api.github.com"], env: "GITHUB_TOKEN" });
await farstar.secrets.list();
await farstar.secrets.delete("GITHUB_TOKEN");

await farstar.pools.put("warm", { connection: "main", image: "node:22", size: 3, maxAge: "30m" });
await farstar.pools.list();
await farstar.pools.delete("warm");

// Sandbox time used: in total and per connection. Without options, the last 30 days.
const usage = await farstar.usage.get({ start: new Date("2026-01-01"), end: new Date("2026-02-01") });
usage.sandboxSeconds;  // seconds sandboxes spent started within the period
usage.sandboxes;       // sandboxes started at any point within it
usage.connections;     // { connectionId, provider, sandboxSeconds, sandboxes }[]
```

## Errors

Every error the SDK raises is a `FarstarError` with a `code` and, when it came from an HTTP response, a `status`.

| Class | `code` | When |
| --- | --- | --- |
| `AuthenticationError` | `unauthenticated` | Missing or invalid API key or sandbox token |
| `TokenExpiredError` (an `AuthenticationError`) | `token_expired` | The sandbox token expired and cannot be renewed |
| `PermissionDeniedError` | `permission_denied` | The token lacks a scope, or is for another sandbox |
| `NotFoundError` | `not_found` | No such sandbox, file or other resource |
| `SandboxNotConnectedError` | `sandbox_not_connected` | The sandbox is stopped, still starting, or gone |
| `CommandTimeoutError` | `command_timeout` | A command ran past its `timeout` |
| `WaitTimeoutError` | `wait_timeout` | `waitUntilRunning` gave up |
| `FarstarError` | `command_failed`, `failed_precondition`, `invalid_argument`, `network_error`, ... | Everything else |

Aborting a call with your own `AbortSignal` rejects with the signal's reason, not a `FarstarError`.

```ts
import { FarstarError, SandboxNotConnectedError } from "farstar";

try {
  await sandbox.exec("npm test");
} catch (err) {
  if (err instanceof SandboxNotConnectedError) await sandbox.start();
  else if (err instanceof FarstarError) console.error(err.code, err.message);
  else throw err;
}
```

## Development

```sh
bun install
bun run generate    # regenerate src/gen from ../../proto with buf
bun run typecheck
bun run test
bun run build       # emits dist/
```

The end-to-end test runs against a real relay when `FARSTAR_E2E_RELAY_URL`, `FARSTAR_E2E_SANDBOX` and `FARSTAR_E2E_TOKEN` are set, and is skipped otherwise.

## License

Apache-2.0
