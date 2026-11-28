> **Superseded.** This is the spike's report. The plugin in `src/` is now the real one, documented in
> [docs/opencode-plugin.md](../../docs/opencode-plugin.md); `stub-backend.ts`, `backend.ts`, `oauth.ts` and the
> `farstar_delegate` tool are gone. The `spike/` scripts are kept as a record and target the old stub.

# Spike: a Farstar plugin for opencode

Question: can an opencode plugin start a coding session on a remote sandbox and show it in the same opencode app
(TUI and OpenCode Desktop), with no extra CLI?

Short answer: **yes for delegation, partly for "open the remote session"**.

- **Delegation works in both apps today, with nothing but the plugin.** The plugin registers a provider whose only
  model *is* the sandbox agent, plus a `cloud` subagent that uses it. The local agent launches it like any subagent.
  opencode then does the rest natively: a background child session, several in parallel, the result reported back to
  the parent, and the user can open the child and keep talking to it. Each turn of the child runs as a turn of the
  sandbox's own opencode. Ran it.
- **Showing the sandbox's own opencode session** is Desktop only: the GUI `Server` registry adds the sandbox server to
  the app's server list, authenticated, and `ctx.tabs.open` opens the remote session as a tab. A `stopped` entry with
  `connect()` creates the sandbox only when the user picks it. The TUI has no API to add or switch servers.
  Read in docs and types; the GUI bundle builds and the local server serves it, but Desktop was not launched.
- No plugin API in 2.4.1 lets a session *run remotely from its first message* in the app's own "new session" UI,
  apart from that Desktop `Server` entry. opencode has internal workspace drivers and an experimental "machines"
  feature, but neither is open to plugins in 2.4.1.

Evidence levels used below: **ran it** (executed against real `opencode serve` 2.4.1 processes), **read it**
(docs or the installed type definitions, quoted), **unknown**.

## Setup

- opencode **2.4.1** (`opencode --version`), with `@opencode/plugin@2.4.1` and `@opencode/client@2.4.1` from npm.
  The local `opencode` is a vite-plus shim that breaks under a different `HOME`. The spike calls the real binary
  directly (`~/.local/share/vite-plus/packages/@opencode/cli/<id>/lib/node_modules/@opencode/cli/bin/opencode.exe`).
- Two `opencode serve` processes, each with its own `HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`
  and `XDG_STATE_HOME` under the scratch directory:
  - **A** (port 47301) stands in for the user's local opencode. It runs in a test git repository (one commit, one
    modified and one untracked file) whose `opencode.json` loads this plugin from its local path.
  - **B** (port 47302, password set with `OPENCODE_PASSWORD`) stands in for the sandbox's `opencode serve`.
    `StubBackend` "creates a sandbox" by making a directory under B's root, "uploads" by cloning the bundle there
    and applying the patch, and returns B's URL and password.
- No Docker container was used. A second local process gave everything the spike needed. The one thing it cannot
  show is the mirrored absolute path (see Risks).
- **Incident, disclosed:** the first `/farstar` test ran one real model turn on B, through opencode's built-in
  signed-out free tier (`opencode/big-pickle`). No API key was needed for it, and the "no model" rule did not
  anticipate it. I interrupted it within seconds. From then on both servers have
  `"policies": [{ "action": "provider.use", "resource": "*", "effect": "deny" }]` in their isolated global config
  (A also allows only the plugin's own `farstar` provider). After that, `model.list` returned 0 models on B and only
  `farstar/sandbox` on A. Note for the product: **a fresh sandbox opencode has a working free model out of the box.**
- The TUI was driven by a small pty script that answers the terminal-capability queries, because no tmux was
  available. Desktop was not launched: it is a single-instance app with its own sidecar server and the user's global
  config, and an isolated launch could not be guaranteed.

## Answers

| # | Question | Answer | Evidence |
|---|---|---|---|
| 9 | Delegate from a normal session to a cloud sub-agent | Yes. A plugin provider plus a `cloud` subagent gives a native background child session per sandbox. A plugin tool also works. | ran it |
| 10 | "New session on a sandbox" in the app's own UI | Desktop only, through a GUI `Server` entry with lazy `connect()`. Nothing in the TUI. Worktree, workspace and machine APIs cannot do it in 2.4.1. | read it (Desktop), ran it (lazy provision, pairing) |
| 2 | Remote server's sessions in the running app | Desktop: `Server` registry plus `tabs.open`, with a Basic password or a pair token. TUI: no; the fallback is the #9 child session. | read it (Desktop), ran it (TUI fallback) |
| 1 | Slash command with free text running plugin code | Yes: `ctx.command.transform` with `execute({ sessionID, prompt })`. It shows in the TUI's `/` menu. Desktop: a GUI `Command` with `slash.arguments` (read it); whether Desktop also lists server commands is unknown. | ran it (server, TUI) |
| 3 | Browser OAuth sign-in | Yes: an `oauth` integration method whose `authorize` returns `{ url, mode: "auto", callback }`. opencode stores the credential; the plugin reads it with `connection.active` and `resolve`. | ran it |
| 4 | Read repo, run git, upload over HTTPS | Yes. The plugin runs in the server process: Bun 1.4.4 with Node 26.3 APIs (`node:child_process`, `node:fs`, `fetch`, `Bun.serve`, `Bun.file`). | ran it |
| 5 | Move the conversation to the remote | Yes. `session.get` plus `session.context`, then the remote's `experimental.session.import` with a new `location`. The session ID is kept. | ran it |
| 6 | See the model; read the stored credential | Model: yes (hooks, `session.get`, `model.default`). Credential: the types allow `integration.connection.resolve(…)` on any integration. Not tried. | read it |
| 7 | Least-effort install | One line in `opencode.json` or `opencode plugin add`. Shorter: a **well-known origin** can deliver the plugin through `/connect`. | ran it (well-known), read it (Desktop UI) |
| 8 | Notify; bring the changes back | Toast and attention in the TUI (ran it) and GUI (read it). Changes come back as a local branch built in a throwaway index. | ran it |

### 9. Delegation without a slash command

Two working mechanisms. The first one is recommended.

**A. Cloud subagent through a bridge provider (recommended, ran it).** In `setup`, the plugin:

1. starts an OpenAI-compatible endpoint on `127.0.0.1:<random>` (`src/bridge.ts`);
2. adds a provider `farstar` with `package: "@opencode/ai/providers/openai-compatible"`, `baseURL` set to that
   endpoint, and one model, `sandbox` (`ctx.provider.transform`);
3. adds an agent `cloud` whose model is `farstar/sandbox` (`ctx.agent.transform`; it should be `mode: "subagent"` in
   the product; the spike uses `all` so a test can create it directly);
4. tags every request to that provider with the session and the request kind (`ctx.session.hook("http.request", …,
   { providerID: "farstar" })`). It answers title generation itself (`ctx.session.hook("title", …)`), so only real
   agent turns reach a sandbox.

Each "model call" of a `cloud` child session lands in the bridge. The first one creates the sandbox, sends the
repository, opens a remote opencode session and gives it the task. Later ones forward the user's follow-up to the
same remote session. The bridge streams progress as text while the remote works, waits for the remote session to go
idle (`experimental.session.wait`), and returns the remote's final message as the child's reply.

What ran (`spike/subagent.ts`, `spike/followup.ts`, `spike/report.ts`):

- Two `cloud` children were prompted at the same time and got two sandboxes and two remote sessions in parallel.
  Each child's reply contained the streamed progress (`- reading repository`, `- bundle 485 bytes, patch 913 bytes`,
  `- uploading repository`, …, `Sandbox session ses_… on http://127.0.0.1:47302`) and then the remote's final text.
- A follow-up typed into the child reached the same remote session; the remote's user messages were
  `["first task", "and a follow-up from the user"]`.
- When the child went idle, opencode posted this into the **parent** and started a parent turn:

  ```json
  {"type":"synthetic","description":"Subagent",
   "metadata":{"source":"subagent","childID":"ses_…","agent":"cloud","state":"completed"},
   "text":"<background-result kind=\"subagent\" sessionID=\"ses_…\" state=\"completed\" description=\"Subagent\">\n…final text…\n</background-result>"}
  ```

  That is opencode's own subagent report path. From docs/agents: *"Subagents run with fresh context in their own
  child sessions. They always run in the background: the parent receives a report when a child goes idle, and again
  after each later round of work."*
- Not run, because it needs a real model for the parent: the parent agent choosing `cloud` through its `subagent` tool.
  That is the documented path for any `mode: "subagent"` agent (read it).

What the user sees: in the parent, the usual subagent block for "cloud". The child session opens like any subagent's,
in the TUI and in Desktop, because it is a local session. Inside it, a live log of the sandbox run, then the result.
The user can type into the child to steer the sandbox agent. The sandbox's own tool calls are not shown one by one
in the child, only as text (see Risks).

**B. A plugin tool (ran its body).** `farstar_delegate` (`ctx.tool.transform`, namespace `farstar`) takes
`{ task, wait? }`:

- `wait: true` (the default): the tool call stays open, reports `context.progress({ status, url, session })` at every
  step, and returns the remote's final message as the tool result. The runs themselves are independent; whether
  opencode executes several tool calls of one step concurrently is unknown.
- `wait: false`: returns at once with the run, URL and remote session. When the remote stops, the plugin posts a
  synthetic message with `resume: true`, which **started a parent turn** in the test (`spike/tool.ts`).

No model can call a tool without a model turn, so the spike runs the same function through a spike-only RPC method
(`delegate`). The registration itself is in `src/index.ts`. B is simpler, but the user cannot open "the sub-agent" or
talk to it: there is only a tool call with a link. A gives the native child session for free.

Other avenues checked:

- `ctx.agent.transform` alone has no execution hook: an agent is configuration, so remote execution has to come from
  its model, which is what A does.
- Commands with `subagent: true` (docs/commands) run in a background child, but only for markdown/JSON
  commands. A plugin command (`CommandDefinition`) has only `execute`.
- `experimental.model.resolve` can only switch to another model of the same provider (read it), so it cannot route
  to a sandbox.

### 10. Starting a new session directly on a sandbox

| Mechanism | Export | TUI | Desktop | Lazy | Auth | Verdict |
|---|---|---|---|---|---|---|
| GUI `Server` registry | `./gui-experimental` | no | yes | yes, `state: "stopped"` and `connect()` | `http.password` (Basic, user `opencode`) | the only real "session target" |
| `ctx.servers` / `ServerRef` | `./gui-experimental` | no | read-only list of servers | n/a | per server | not a target, a reader |
| `ctx.workspaces` | `./gui-experimental` | no | only `on("remove")` | n/a | n/a | no |
| `ctx.worktree.transform` | server `.` | – | – | – | – | local directories only |
| `location.workspaceID` | – | – | – | – | – | no public API to create one |
| `/api/pair` | HTTP | – | – | – | one-time code → 30-day token | auth building block (ran it) |
| `experimental.machines` | config flag | – | – | – | join string | no join client in 2.4.1 |

GUI `Server` registry (`@opencode/plugin/dist/gui/registries.d.ts`, 2.4.1):

```ts
/** A server a plugin contributes through a `Server` source. */
export interface ServerEntry {
    /** The entry's id; its key is `${plugin}:${id}`. */
    readonly id: string;
    readonly name: string;
    /** Short badge after the name, e.g. "SSH". */
    readonly label?: string;
    readonly state: ServerState; // "stopped" | "starting" | "auth" | "ready" | "failed" | "incompatible"
    /** False keeps the entry out of the app's server list (home, routes); settings still shows it and its tabs stay. */
    readonly listed?: boolean;
    /** The endpoint, once the server is `ready`. */
    readonly http?: {
        readonly url: string;
        /** The HTTP basic password; the user name is always `opencode`. */
        readonly password?: string;
    };
    /** Resolves the endpoint again after the connection drops, e.g. a tunnel. Such a server is managed:
     * the host probes every new endpoint and holds prompts until the event connection is up. */
    reconnect?(signal: AbortSignal): Promise<{ readonly url: string; readonly password?: string }>;
    /** Called before opening a server that is not ready. Resolves true once it is. */
    connect?(): Promise<boolean>;
    /** Runs before the host forgets the server. */
    remove?(): Promise<void>;
    row?(row: ServerRow): JSX.Element;
    /** Covers the routed session or draft while the entry is not ready; the route stays mounted underneath. */
    cover?(input: { readonly tab: string }): JSX.Element;
}
/** A source of servers, e.g. SSH hosts or WSL distributions. */
export interface Server {
    /** Startup waits until every source is ready. A ready source's entries are its complete inventory: the host
     * forgets a server, and closes its tabs, only when a ready source stops listing it. */
    readonly ready: boolean;
    readonly order?: number;
    readonly entries: readonly ServerEntry[];
}
```

`src/gui.ts` lists one entry per run, plus **"New Farstar sandbox"**, which starts as `stopped`. Its `connect()` calls
the server part's `provision` RPC. Only then are a sandbox created, the repository sent and the server started.
After that the entry is `ready` with its URL and password, and the user starts a session on it in the app's normal
UI. `provision` and the returned URL and password ran (`spike/gui.ts`). What Desktop does with the entry is read in
the docs. `reconnect()` fits the case where a sandbox stopped for idleness and came back with a new relay URL.

`ctx.servers` and `ctx.workspaces` (`gui/host-apis.d.ts`): readers, not targets.

```ts
export interface ServerRef {
    /** Host key: "sidecar", an http URL, or `${plugin}:${id}` for servers a plugin contributes. */
    readonly id: string;
    readonly url: string;
    readonly password?: string;
    readonly client: OpenCodeClient;
    readonly data: Data;
    // local, builtin, compatible, connected …
}
export interface Workspaces {
    on(event: "remove", handler: (value: { readonly server: string; readonly directory: string }) => void): Cleanup;
}
```

`ctx.tabs.open({ server: "<plugin id>:<entry id>", id: remoteSessionID }, { focus: true })` opens a remote session
as a tab (docs, GUI "Tabs"). `src/gui.ts` does that when a run starts.

Worktrees (docs, Server > Worktrees, and `WorktreeDefinition`): *"Strategies manage local directories. Remote
workspace provisioning is not part of this interface."* `create` must return a directory that exists on the local
machine:

```ts
interface WorktreeDefinition {
  readonly id: string
  create(input: { sourceDirectory: string; directory: string; branch?: string }, context: { signal: AbortSignal }): Promise<{ directory: string }>
  remove(input: { directory: string; force: boolean }, context: { signal: AbortSignal }): Promise<void>
  list(sourceDirectory: string, context: { signal: AbortSignal }): Promise<readonly { directory: string; type: "root" | "worktree" }[]>
}
```

`location.workspaceID` (`client/…/types.d.ts`): `export type LocationRef = { directory: AbsolutePath; workspaceID?: WorkspaceID }`.
The binary contains a `WorkspaceDriverRegistry` with `Workspace.provision/open/create/connect/destroy` and idle
suspension, so opencode is building remote workspaces. The 2.4.1 plugin SDK and HTTP API expose none of it.
Unknown when it opens up. This is the hook Farstar wants, so it is worth watching.

`/api/pair` (ran it, `spike/paircode.ts`): `POST /api/pair` with the server password returns
`{ code, expires_in: 300 }`. `GET /auth/connect/<code>` returns `{ token }`, and the token works as the **Basic
password** (user `opencode`). A second use is rejected ("Pairing link expired or already used"). Docs: sessions last
30 days, and changing the server password signs every session out. So the backend can hand the app a pair token
instead of the sandbox's root password.

Experimental machines (ran it up to the flag): `client.experimental.machine.list/add/remove` and
`opencode machine add <name>` exist. The answer is "Machines are disabled; enable experimental.machines", and the
binary describes them as *"Let a tool path name a machine, as in gpu:/work/train.py, and act on that machine's files
and processes."* The model and the session stay local, and the machine joins over a WebSocket
(`/api/experimental/machine/link`) with a one-time join string. 2.4.1 ships no command to join, so this is
unknown and not usable yet. It is a different shape anyway: local agent, remote tools.

### 2. Remote server sessions in the running app

- **Desktop (read it):** the `./gui-experimental` part adds a `Server` source (above). The app lists the sandbox
  under its name with a "Farstar" badge, beside the local server, and its sessions appear like any server's.
  `ctx.tabs.open` brings the run's session forward. Auth is `http.password` with user `opencode`: either the
  sandbox's password or, better, a pair token (ran it). The user pastes nothing. The GUI bundle builds with the
  `@opencode/plugin/gui/vite` preset, and the local server reports the plugin with
  `features: { server, tui, rpc, gui }` and serves the bundle from `GET /api/plugin/gui?id=farstar` (ran it).
- **TUI (read it):** the TUI is bound to one server (`--server URL`). Its plugin context has a `client` for that
  server, routes, slots, dialogs, tabs of *local* sessions, and no server registry. It cannot show another server's
  sessions.
- **TUI fallback (ran it):** the #9 `cloud` child session. It is local, so it shows in the TUI's session list and
  tabs, with the sandbox's progress and result. The TUI part adds `/farstar-runs`, which lists runs and either opens
  the run's child session as a tab or shows `opencode --server <url> --session <id>` for a second terminal.

### 1. Slash command with free text (ran it)

`ctx.command.transform(editor => editor.add({ name: "farstar", description, execute }))`.
`execute({ sessionID, prompt, delivery })` receives the free text as `prompt.text` and runs arbitrary code. It is not
a template. In the TUI, `/` completion showed `/farstar  Run a task in a Farstar cloud sandbox`. Typing
`/farstar fix the flaky tests` ran the plugin (`command {"text":"fix the flaky tests"}`), created the run, and the
TUI part toasted "Starting a sandbox for: fix the flaky tests" and then "fix the flaky tests failed" (B has no
model). Whether Desktop's `/` menu also lists server-part commands is unknown. The GUI `Command` with
`slash: { name, arguments: true }` passes the text to `run(input)` (read it), so `src/gui.ts` adds `/farstar-cloud`.

### 3. Browser OAuth (ran it)

```ts
await ctx.integration.transform((editor) => {
  editor.update("farstar", (i) => { i.name = "Farstar" })      // creates the integration
  editor.method.update({
    integrationID: "farstar",
    method: { id: "browser", type: "oauth", label: "Sign in with Farstar" },
    authorize: async () => ({ url, instructions, mode: "auto", callback /* Promise<Credential.OAuth> */ }),
    refresh: async (credential) => …,
  })
})
```

- The plugin owns the redirect: `authorize` starts a one-shot `Bun.serve` on `127.0.0.1:<random>` and puts
  `redirect_uri=http://127.0.0.1:<port>/callback` and a `state` in the authorize URL (`src/oauth.ts`). For a hosted
  backend, the URL points at `https://<farstar>/oauth/authorize` with PKCE, and the callback exchanges the code.
- The **app** opens the browser. `/connect` lists "Farstar" with method "Sign in with Farstar" and shows `url`. The
  plugin never opens it.
- The callback lands in the plugin's loopback server, which resolves `callback` with
  `{ type: "oauth", methodID, access, refresh, expires }`.
- **opencode stores it** in its own database as a credential (`connections: [{ type: "credential", label:
  "Farstar account", method: "oauth" }]`). The plugin reads it later with
  `ctx.integration.connection.active("farstar")` and `ctx.integration.connection.resolve(connection)`, and the next
  run logged `signed in`.
- When the browser cannot reach the machine (the server is remote), `mode: "auto"` also accepts a pasted redirect
  URL through `submit` (read it). `mode: "code"` takes a pasted code.

Ran: `integration.oauth.connect` gave `{ attemptID, url, mode: "auto" }`. A `fetch` that followed the URL stood in
for the browser and landed on the callback. Status went to `complete` and the credential appeared (`spike/oauth.ts`).

### 4. Repository, git and upload from the server process (ran it)

The setup log: `bun: "1.4.4", node: "26.3.0", fetch: "function", cwd: <project>`. `ctx.location.directory` is the
project. `node:child_process.spawn("git", …)` works. `src/git.ts` makes `git bundle create … HEAD <branch>` and a
binary diff of the working tree, untracked files included, built in a **throwaway index** (`GIT_INDEX_FILE`), so the
user's index is not touched. It does write blob objects into the repository, as `farstar opencode` does. Result:
`bundle 485 bytes, patch 913 bytes`. `fetch` is there for the HTTPS upload. The stub writes files instead. Loopback
servers (`Bun.serve`) work for OAuth and the bridge.

### 5. Moving the conversation (ran it)

- Over HTTP: `GET /api/experimental/session/{id}/export` from A, then `POST /api/experimental/session/import` on B
  with `{ info, messages, location: { directory: <sandbox checkout> } }`. Both shell messages arrived, the session ID
  stayed the same, and the location was the one given (`spike/transfer.ts`). Without `location`, B put the session in
  its own working directory with a new project ID.
- From the plugin: `ctx.session` has no `export`, but `ctx.session.get` and `ctx.session.context` return the same
  `SessionInfo` and `SessionMessageInfo[]`. `moveConversation` in `src/index.ts` imports those into the remote. The
  RPC `start({ task, continueSessionID })` did it, and the remote then had `shell,user,idle` with the same ID
  (`spike/continue.ts`). Unknown: whether `context` equals the full export once a session has been compacted.
  `context` sounds like the model's view.

### 6. Model credentials (read it; nothing was read or tried)

- The model: hooks carry `event.model` (`{ providerID, id, variant }`), `ctx.session.get` returns the session, and
  `ctx.model.default()` the default.
- The stored credential: `ctx.integration.connection.active(integrationID)` plus `resolve(connection)` return
  `Credential.Value` (`{ type: "key", key }` or `{ type: "oauth", access, refresh, expires }`). Nothing in the types
  limits this to the plugin's own integration, so **any plugin can read every stored provider key** (read it, not
  tried).
- Options for the sandbox to call the model without the user's key inside it:
  1. **Farstar secrets and the egress proxy** (exists today): the key lives in Farstar, and the sandbox holds a
     placeholder that the proxy swaps on requests to the provider host. The plugin could offer to upload the
     credential it can `resolve()`, with consent. The key leaves the laptop but never enters the sandbox. OAuth
     subscription tokens that rotate do not fit (`farstar` docs).
  2. **Model calls stay on the laptop:** the plugin serves an authenticated model proxy on loopback that uses the
     local opencode's own provider stack. The sandbox's opencode gets a provider whose `baseURL` reaches it through
     the Farstar relay, as a reverse tunnel. No credential leaves the machine, subscriptions work, and the laptop has
     to stay online. This is the bridge of #9 turned around.
  3. **opencode Console / Zen:** sign the sandbox opencode in to the user's Console workspace. Unknown how to hand
     that over without a browser in the sandbox.
  4. The free tier works out of the box in a sandbox (see the incident). It is not something to ship, but a policy
     must stop it if it is unwanted.

### 7. Install (ran it, partly)

- Documented: `"plugins": ["opencode-farstar"]` in `~/.config/opencode/opencode.jsonc`, or
  `opencode plugin add opencode-farstar`. Desktop loads GUI parts **only from the global config** (docs).
  **Settings > Extensions > Plugins** lists and toggles plugins; no install button is documented (unknown).
- **Shorter: a well-known origin.** opencode fetches `https://<origin>/.well-known/opencode`. The binary's schema is
  `WellKnown.Manifest = { auth?: { command: string[], env: string }, config?: <opencode config>, remote_config?: { url,
  headers } }`. Ran it against a local origin: `experimental.integration.wellknown.add({ url })` added an integration
  with a "Log in" command method. Once that method completed, the manifest's
  `config.plugins` entry **loaded a plugin** and its `commands` entry appeared. A manifest without `auth` was
  refused ("No authentication method found"). So `/connect` followed by `https://farstar.sh` could install the plugin
  in one step, in the TUI and (unknown) Desktop. Caveat: `auth` must be a **command run on the user's machine**, so
  either a trivial command (with the real sign-in through the plugin's OAuth) or a Farstar binary, which the brief
  rules out. Whether `/connect` in Desktop accepts an origin is unknown.

### 8. Finish, needs input, bring the changes back (ran it)

- The server part watches the remote's events (`session.idle`, `session.execution.failed`, `permission.asked`,
  `form.created`) and emits `rpc.farstar.updated`. The TUI part shows a toast and
  `context.attention.notify({ sound: "subagent_done" | "error" | "question" })`. The TUI toasts were seen on screen.
  The GUI part shows `ctx.toast.show` and `ctx.attention.notify({ session: { server, id } })` (read it); clicking the
  notification opens the remote session.
- With the bridge (#9 A), "finished" is opencode's own subagent completion in the parent. "Needs input" in the
  remote is the open gap: a remote permission prompt is not mirrored into the child (see Risks).
- Bringing the work back (`pull` RPC, `spike/pull.ts`): the remote's `vcs.diff({ mode: "working", untracked: "files" })`
  becomes a commit on a new branch `farstar/<run>`, built with `read-tree`, `apply --cached`, `write-tree`,
  `commit-tree` and `update-ref` in a throwaway index. Result: 4 files on the branch and the user's working tree
  unchanged. The remote's VCS view is watcher-driven: a diff taken right after files changed came back empty, and
  the same call a moment later had all 4 files. Diffs are text and can be truncated (`more: true`). The product
  should fetch a git bundle through the Farstar backend, as `farstar pull` does.

## Recommended user flow

1. **Install.** `/connect` with the origin `https://farstar.sh` (docs: a well-known config origin is something you
   connect in `/connect`; the exact screen is unknown). Fallback, and for Desktop: `opencode plugin add opencode-farstar`.
   *Sees:* "Farstar" in the integration list; after "Log in", the plugin is active. Desktop shows it under
   Settings > Extensions > Plugins.
2. **Sign in.** `/connect` → **Farstar** → **Sign in with Farstar**. On first use, the plugin prompts with the
   sign-in URL if there is no credential.
   *Sees:* the browser opens farstar.sh and asks to approve opencode. The tab then says "Signed in to Farstar. You
   can close this tab", and the app shows the account as connected.
3. **Model access, once.** The plugin asks how the sandbox should reach the model: "use my key through Farstar
   secrets" or "route model calls through this computer".
   *Sees:* a dialog (TUI `dialog.select`, Desktop dialog) and then nothing more.
4. **Delegate in a normal session.** The user asks: "run the flaky test investigation in the cloud and keep going
   with the docs here". The agent launches the `cloud` subagent, or the user types `/farstar <task>` to force it.
   *Sees:* a subagent block "cloud" in the parent. The child session's first lines are live, as in the spike:
   `- reading repository`, `- bundle … bytes, patch … bytes`, `- uploading repository`, `- sending task`,
   `Sandbox session … on <url>`. The local session stays free. Several such blocks can run at once.
5. **Watch or steer.** Open the child session (TUI tab or Desktop tab). In Desktop, also "Open in sandbox" opens the
   sandbox's own session through the `Server` entry, with the remote's full tool-by-tool timeline.
   *Sees:* streamed progress. Typing in the child sends a follow-up to the sandbox agent.
6. **Needs input.** *Sees:* a toast and a system notification "<task> needs your input". The click opens the remote
   session in Desktop, where the prompt can be answered. In the TUI there is no way to answer it yet: the bridge
   would have to surface the remote's permission or form as text in the child and map the reply (to build; Risk 2).
7. **Done.** *Sees:* "<task> finished" with a sound. The parent agent gets the result as a subagent report and
   continues. **Bring back** (the `pull` RPC; a `/farstar-runs` entry and a tool for it are still to build) creates branch `farstar/<run>`.
   *Sees:* "2 commits on farstar/<run>. Review: git log --stat HEAD..farstar/<run>". Nothing local is touched.
8. **New session on a sandbox (Desktop only).** In the server picker: **New Farstar sandbox**. The sandbox is created
   when the user picks it.
   *Sees:* a "starting" cover while it provisions, then a normal empty session on the sandbox server.

## Open risks

1. **Desktop is unverified and experimental.** The `Server` registry and `tabs.open` are read from docs and types,
   and the export is literally `gui-experimental`. A Desktop smoke test (a disposable macOS user, or a machine
   without other opencode state) is the first thing to do.
2. **The bridge is a model-protocol hack.** opencode thinks it is talking to a chat model. The sandbox's tool calls,
   permission prompts and forms are not mirrored as such into the child, only as text. Long runs hold one HTTP
   stream open (`idleTimeout: 0`), and a dropped stream means a retried "model call", so the bridge must be
   idempotent per child and turn (the spike keys runs by child session, not by turn). Opencode's own retries and
   compaction also call the "model".
3. **Recursion and the free model in the sandbox.** The sandbox's opencode loaded this plugin again from the uploaded
   `opencode.json`, and it would load it from a global config too. The spike skips setup when
   `FARSTAR_SANDBOX=1`; the sandbox must set that. A fresh sandbox opencode also has a working free model, so model
   policy must be set explicitly.
4. **Path mirroring.** The local client tells the server which directory to use. The bridge and `import` pass the
   sandbox's directory explicitly, which works. For Desktop's own UI on a sandbox server, the remote checkout should
   sit at the same absolute path as on the laptop, as `farstar opencode` does. This stub could not show that.
5. **Credential exposure.** Any plugin can `resolve()` any stored credential. Users must trust a Farstar plugin
   that could read their provider keys. It should only ever do so after explicit consent, and say so.
6. **Eventually consistent remote state.** The remote's `vcs.diff` lags file changes. Event subscriptions are
   live-only: the spike missed a fast failure until it subscribed before prompting. Use the backend's git bundle and
   re-read state after reconnecting.
7. **Version coupling.** Everything here is 2.4.1 with experimental endpoints (`experimental.session.import/export/
   wait`, machines, the well-known API). Pin the plugin to a compatible opencode range and smoke-test every bump.
8. **Not tested:** a real model turn anywhere (by rule), Desktop, the TUI's `cloud` child with a real parent agent,
   and Docker or real network latency.

Three biggest risks for shipping in four days: (1) Desktop `Server` and tab behaviour is unverified, (2) the bridge
must be robust to retries, dropped streams and remote prompts that need input, and (3) model credentials for the
sandbox need a decision (Farstar secrets vs model calls routed back to the laptop) and the free tier needs to be
switched off.

## Files

- `src/index.ts`: server part. `/farstar` command, `farstar_delegate` tool, `cloud` agent, bridge provider and
  hooks, `farstar` integration with OAuth, and the RPC (`runs`, `start`, `provision`, `pull`, plus spike-only
  `delegate`).
- `src/backend.ts`: `Backend` interface (`createSession`, `uploadRepo`, `getServer`).
- `src/stub-backend.ts`: stub against a second local `opencode serve`.
- `src/git.ts`: snapshot (bundle and patch, throwaway index) and patch-to-branch.
- `src/bridge.ts`: OpenAI-compatible loopback endpoint that turns model calls into sandbox runs.
- `src/oauth.ts`: loopback OAuth with a stub identity provider.
- `src/rpc.ts`: the `farstar` RPC contract shared by all parts.
- `src/tui.ts`: TUI part. Toasts, attention, `/farstar-runs`.
- `src/gui.ts`: Desktop part (`bun run build:gui` → `dist/gui-experimental.cjs`). `Server` entries, lazy "New
  Farstar sandbox", tabs, toasts, `/farstar-cloud`.
- `spike/*.ts`: the scripts behind each "ran it". They expect A on 47301 and B on 47302 with the spike passwords,
  and `SPIKE_PROJECT` set to the test repository.

## Reproduce

```sh
cd plugins/opencode && bun install && bun run typecheck && bun run build:gui
# Two isolated servers (set HOME and XDG_* to a temp dir for each, and deny providers in each global config):
#   A: cd <test repo with opencode.json loading this directory> && OPENCODE_PASSWORD=spike-a-password opencode serve --port 47301
#   B: cd <sandbox root> && OPENCODE_PASSWORD=spike-b-password opencode serve --port 47302
SPIKE_PROJECT=<test repo> bun spike/subagent.ts
```

Plugin options in the test repository's `opencode.json`: `stubUrl`, `stubPassword`, `stubRoot`, `logFile`.
