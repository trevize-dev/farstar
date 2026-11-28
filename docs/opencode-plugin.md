# The opencode plugin

`plugins/opencode` (package `opencode-farstar`, version 0.3.0) runs opencode
sessions in Farstar cloud sandboxes from inside opencode, in OpenCode Desktop
and in the TUI. The user never runs the `farstar` CLI. The plugin's server part
runs in opencode's own server process (Bun) and talks to a Farstar server with
the TypeScript SDK.

A remote session is a **real opencode session on the sandbox's own opencode
server**. The user opens it and talks to the remote agent directly, with that
server's model picker, history and permission prompts. The plugin registers no
model, no provider and no agent: nothing named Farstar appears in the model
picker. (Version 0.1.0 made a sandbox look like a model behind a loopback
"bridge"; that is gone, see [What changed in 0.2.0](#what-changed-in-020).)

## Versions

Works with opencode **2.4.1** (the installed CLI) and **2.4.2** (the current
Desktop). The plugin depends on `@opencode/plugin` and `@opencode/client`
`~2.4.1`, that is any 2.4 patch from 2.4.1 on:

- 2.4.2 exists on npm (published 2026-11-26). Its type definitions differ from
  2.4.1 only by additions: experimental push-notification APIs in the client,
  a `submit` button variant and a side-panel `side()`/`move()` in the GUI SDK,
  and Promise plugin calls that honour `signal`. Nothing the plugin uses
  changed (diffed the published packages).
- The server part ran on a real `opencode serve` of both 2.4.1 and 2.4.2
  (isolated, see [Testing](#testing)).
- The GUI part does not bundle opencode's modules: Desktop provides
  `@opencode/plugin/gui`, `@opencode/plugin/rpc` and `solid-js` at runtime, so
  the bundle follows the app's version.
- A 2.5 release may change experimental APIs (the export is literally
  `gui-experimental`), so the range stops before it. Smoke-test every opencode
  minor release before widening it.

The sandbox runs opencode **2.4.1**, the same version the Go CLI pins, so
`farstar attach` works on plugin sessions. Desktop 2.4.2 talks to that 2.4.1
server (ran it through the API with a 2.4.2 local server; Desktop itself:
see the checklist).

## Install

Global opencode config (`~/.config/opencode/opencode.json`; Desktop loads GUI
parts only from the global config):

```json
{
  "plugins": [
    { "package": "opencode-farstar", "options": { "autoStopMinutes": 30 } }
  ]
}
```

| Option | Default | Meaning |
|---|---|---|
| `apiUrl` | `FARSTAR_API_URL`, else `https://api.farstar.sh` | The Farstar server |
| `apiKey` | `FARSTAR_API_KEY` | A Farstar API key; skips sign-in (self-hosting, tests) |
| `autoStopMinutes` | `30` | Idle time after which a session's sandbox stops; `0` never |
| `model` | the calling session's model, else opencode's default | `provider/model[#variant]` for the remote session (see [Choosing the model](#choosing-the-model-030)) |
| `image` | provider default (boat's base image) | Sandbox image; Docker needs one, e.g. `buildpack-deps:stable-scm` |
| `connections` | all | Connection names to try, in order |
| `allowHosts` | none | Extra hosts the sandbox may reach (package registries) |
| `remoteConfig` | `{}` | Extra opencode config for the sandbox; its `policies` are appended |
| `logFile` | none | Debug log (never contains keys, tokens or passwords) |

## Sign in

`/connect` → **Farstar** → **Sign in with boat**. opencode shows the URL; the
browser goes through `<api>/auth/boat/start` (loopback redirect, PKCE S256,
`state`), boat's consent screen, and back to the plugin's `127.0.0.1`
callback. The plugin trades the code at `/auth/token` and opencode stores the
returned `fsk_` API key as the integration's credential. Removing the
credential calls `/auth/revoke`. When the browser cannot reach the machine,
pasting the final redirect URL works too.

When the user is not signed in, every entry point (the tools, `/farstar`,
Desktop's "New Farstar sandbox" and a run's entry) says exactly: *You are not
signed in to Farstar. In opencode: /connect, pick Farstar, then "Sign in with
boat".* Never a bare "unauthorized".

## In OpenCode Desktop

Desktop is the main way to use a sandbox. The GUI part
(`dist/gui-experimental.cjs`) adds a server source to Desktop's server list:

- **New Farstar sandbox** (badge "Farstar"): listed as `stopped`. Listing it
  costs nothing. Picking it:
  1. takes the repository of the routed session's project, or asks for a path
     when no session is open;
  2. checks sign-in, the repository, the model and its credential, and says
     what is wrong in a dialog if anything is; the model is the open local
     session's (what its model picker shows), see
     [Choosing the model](#choosing-the-model-030);
  3. when more than one model can run in a sandbox, a searchable list
     *Model for the Farstar sandbox* with the session's model first; picking
     another one checks it again;
  4. once per provider key, and once for the ChatGPT subscription, asks whether
     Farstar may keep the credential (see [Model credentials](#model-credentials));
  5. asks *Start a Farstar sandbox?* with the repository, the model and how it
     is reached (API key, free model, ChatGPT subscription and that it counts
     against the plan's limits), that it costs money on the user's boat
     account, and the idle stop;
  6. creates the sandbox (entry `starting`, a "Starting a Farstar sandbox…"
     toast), sends the repository, starts opencode there and makes an empty
     remote session;
  7. lists the new sandbox as its own entry and opens its session as a tab.
     The "New" entry stays as it was, for the next sandbox.
- **One entry per run** (`☁ <title>`, badge "Farstar"): every run with a
  remote session that has not ended, whether Desktop, `/farstar` or the
  `farstar_delegate` tool started it. Its state:

  | State | When | Picking it |
  |---|---|---|
  | `stopped` | The sandbox is stopped (idle stop, `/farstar stop`), or this window has not connected yet | Starts the sandbox (if stopped) and connects |
  | `starting` | Connecting, or the run is still being created | Waits |
  | `ready` | Connected; its sessions list like any server's | Opens it |
  | `failed` | It could not be reached; the reason is on the entry's cover and in a toast | Tries again |

  At startup the window reconnects, without starting anything, every run whose
  sandbox runs; stopped ones stay `stopped` until picked. A stopped sandbox is
  only ever started because the user picked its entry (or typed `/farstar open`).
- **Removing an entry** in Settings only takes it out of Desktop's list; the
  session and its sandbox stay (`/farstar end NAME` ends them, and
  `/farstar open NAME` lists it again). Entries whose session ended, here or
  with `farstar end`, disappear by themselves (the plugin checks the tenant's
  sessions every minute).
- **Notifications** for tasks delegated from a local session: a toast and a
  system notification when one needs input, finished or failed. Clicking the
  notification opens the remote session.
- **`/farstar open NAME`** typed in a Desktop session opens that run's remote
  session as a tab.

How Desktop reaches the sandbox: the sandbox's `opencode serve` listens on
`127.0.0.1:4096` inside the sandbox. The plugin's server part (which runs in
Desktop's own background server, on the same machine) opens a local TCP port
forward to it through the Farstar relay (`127.0.0.1:<random>` →
`agent/v1/dial?port=4096`, the `farstar-tcp` upgrade; relay tokens are minted
per connection, so the forward outlives token expiry) and the entry points at
`http://127.0.0.1:<port>`. That is the only address that works: the server
in the sandbox is not public, and Desktop's renderer needs a plain HTTP
endpoint (the sandbox's server answers CORS for Desktop's `oc://renderer`
origin; ran it). The entry's password is a **pairing session token**
(`POST /api/pair`, then `GET /auth/connect/<code>`), minted by the plugin with
the server's own password, which never leaves the plugin. Neither is shown.
When the forward goes away (the plugin or Desktop's server restarted, an idle
stop), Desktop calls the entry's `reconnect()`: the plugin opens a new forward
for a running sandbox and mints a new token; for a stopped sandbox it refuses
and the entry turns `stopped`, so a reconnecting app never keeps a sandbox
from its idle stop. When the app restarts, the entries come back from the
plugin's storage (and from a small cache in the window, without tokens, if the
server part is slow to load, so Desktop does not forget them and close their
tabs).

The remote checkout is at the local repository's absolute path, so the remote
session's directory is the same path Desktop knows for the project.

## In the TUI

The TUI is bound to one server, and a TUI plugin cannot add or switch
servers, so a sandbox's session cannot open inside the TUI. The TUI part is
small and says so:

- Delegation works the same (the `farstar_delegate` tool, `/farstar <task>`).
- `/farstar open NAME` prints the command to open the remote session from a
  second terminal, started in the repository:

  ```
  cd '/path/to/repo' && OPENCODE_PASSWORD="$(cat '/Users/you/Library/Caches/farstar/opencode-plugin/NAME.token')" opencode --server http://127.0.0.1:PORT --session ses_...
  ```

  The session token is in a private file (mode 0600), not on screen. The
  command works while the opencode that runs the plugin is running (the port
  is its forward). `opencode --server` does not accept a pairing link, only a
  password (ran it), hence the file. With the farstar CLI installed,
  `farstar attach NAME` does the same.
- The output of `/farstar` commands shows in a dialog; a toast and a sound
  when a delegated task needs input, finished or failed.

## Delegating from a local session

The local agent calls tools; nothing pretends to be a model or a subagent.

- **`farstar_delegate`** `{ task, name?, model?, wait_minutes? }` (`model`:
  `provider/model[#variant]`; the description tells the agent to leave it out
  unless the user named a model): checks sign-in, the
  repository, the model and consent; creates the session (sandbox, repository,
  opencode, remote session) with tool progress at each step; sends the task as
  the remote session's first prompt; and waits. It returns:
  - the remote agent's final answer, a summary of what changed in the sandbox
    (`git diff --stat` against what was sent, untracked files included) and
    how to open the session; or
  - *still running*, with the session name, when the wait ran out
    (`wait_minutes`, default 10, at most 30, `0` returns at once) or the user
    stopped the call; the remote agent keeps working; or
  - *waits for the user*: the remote agent stopped on a permission prompt or a
    question. The plugin does not relay or answer it; the result says what it
    asks and tells the user to open the session and answer there.

  Calling it again in the same tool call (a retry) never makes a second
  sandbox or sends the task twice: the run is keyed by the call ID, and the
  prompt's message ID is recorded before it is sent.
- **`farstar_status`** `{ name? }`: all runs, or one: state, age, title, what it
  waits for.
- **`farstar_result`** `{ name }`: the final answer and the summary of changes
  of a finished run (read fresh while the sandbox runs, else what was recorded
  when it finished).

When the agent is not waiting (it got "still running"), the plugin keeps
following the remote agent in the background, and when it finishes, needs
input or fails, posts that into the local session (queued for the agent's
next turn, without starting one) and notifies.

Why a bound: no limit for plugin tool calls is documented or typed (MCP tools
have `MCP_TOOL_TIMEOUT`); a held call keeps the local session busy, blocks its
next step and holds a model stream's context open, so the tool returns after
a bounded wait and the agent checks back.

## Commands

| Command | Does |
|---|---|
| `/farstar [--model provider/model] <task>` | The same as the tool, started by the user; the answer arrives in the session. `--model` (or `--model=`) only before the task |
| `/farstar status` | Lists the runs: state, age, model (and "ChatGPT subscription"), what they wait for |
| `/farstar open NAME` | Desktop: opens the session as a tab. TUI: prints the command for a second terminal |
| `/farstar bring-back NAME\|all` | Fetches the work into `farstar/NAME` (alias `pull`) |
| `/farstar stop NAME\|all` | Stops the sandbox (disk kept; opening the session starts it again) |
| `/farstar end NAME\|all` | Brings the work back, then ends the session and deletes the sandbox |
| `/farstar allow\|deny PROVIDER` | Answers the consent question ahead of time; `openai-subscription` for the ChatGPT login |

## When sandboxes stop and end

Sandboxes cost money on the user's own boat account. The rule:

- Every run is a Farstar session with idle auto-stop (`autoStopMinutes`, 30 by
  default). While the plugin follows a working remote agent it holds the
  sandbox awake (`hold opencode-plugin-<host>`, renewed every minute, lapses in
  3 minutes if opencode dies); opencode's own busy probe also keeps it awake
  while the remote session runs. When the work is done, nothing holds it, and
  it stops by itself after the idle time. Opening the session starts it again.
- `bring-back` keeps the session; `end` brings the work back and deletes the
  sandbox, and ends nothing when bringing back fails; `stop` stops it now.
- A session whose setup failed before its server ran is ended at once.
- A stopped session keeps its disk at the provider (boat: at least 14 days).
  End sessions you are done with.

## Model credentials

The sandbox's opencode makes the model calls, through Farstar's egress proxy.

- Once per provider the plugin asks whether Farstar may keep the provider's
  API key. In a session (tool or command) this is **opencode's own permission
  prompt**, action `farstar_share_api_key`, resource the provider; the plugin
  adds an `ask` rule for that action to every agent, because opencode allows
  actions it has no rule for (ran it). In Desktop's "New Farstar sandbox" it is
  a confirm dialog. `/farstar allow|deny PROVIDER` answers ahead. The answer is
  remembered.
- Only after consent does the plugin read the credential opencode holds
  (`integration.connection.resolve`) and store it with
  `secrets.put("opencode-<provider>", { hosts: [<api host>], env: <VAR>,
  header rule })`. The sandbox gets the placeholder in `<VAR>`; the proxy swaps
  the key in only on requests to that host. The key is re-uploaded only when
  it changes (a SHA-256 fingerprint is kept locally).
- Supported (table in `src/providers.ts`, one row per provider):

  | Provider | Variable | Host | Header rule |
  |---|---|---|---|
  | `anthropic` | `ANTHROPIC_API_KEY` | `api.anthropic.com` | `x-api-key`, raw |
  | `openai` | `OPENAI_API_KEY` | `api.openai.com` | `Authorization`, bearer |
  | `openrouter` | `OPENROUTER_API_KEY` | `openrouter.ai` | `Authorization`, bearer |

- OpenAI's ChatGPT login works, see [The ChatGPT subscription](#the-chatgpt-subscription-030).
  Every other subscription, OAuth or external login is refused with a message
  that says to use an API key.
- In the sandbox, opencode runs with `FARSTAR_SANDBOX=1` (this plugin does not
  register there), `OPENCODE_DISABLE_FREE_MODELS=1`, `OPENCODE_DISABLE_AUTOUPDATE=1`
  and `OPENCODE_CONFIG_CONTENT` carrying a policy that denies the signed-out
  `opencode` provider plus any `remoteConfig.policies`. A fresh opencode
  otherwise runs a free model out of the box, so a key that did not arrive
  would turn into a silent run on another model.

### Free models (0.2.1)

opencode's own free models (provider `opencode`, a model whose prices charge
nothing for input) work without a key, when the user picked one: it is the
session's model, the default model or the `model` option. Then nothing is
stored and no consent is asked; the sandbox may reach `opencode.ai` and
`models.dev`, and it runs without `OPENCODE_DISABLE_FREE_MODELS` and without
the deny policy. opencode itself disables every paid model of that provider
when no key is set, so the sandbox can only run the free ones. A paid OpenCode
model is refused with a message that says what to pick instead. Free models
send the prompts and code to whoever hosts them, on their terms.

Ran (2026-11-28, opencode 2.4.1 for Linux in a Docker container, signed out):
with the free-model settings `opencode run -m opencode/big-pickle` answered;
with the settings every other provider gets, the same command failed with
"Model unavailable". Not run: through Farstar's egress proxy, and from boat's
addresses (opencode may limit free use per address).

### The ChatGPT subscription (0.3.0)

When the session's model is an OpenAI model and opencode's active OpenAI
credential is a ChatGPT login, the sandbox uses that login; with an API key it
behaves as before. What opencode 2.4.1 does with the login (read in the 2.4.1
bundle, plugins `opencode.provider.openai` and `opencode.provider.chatgpt`,
and ran against a real 2.4.1):

| Login method (`methodID`) | Label in `/connect` | Requests go to | Metadata the sandbox needs |
|---|---|---|---|
| `chatgpt-browser` | Codex browser (legacy) | `https://chatgpt.com/backend-api/codex` | `accountID` → header `chatgpt-account-id` |
| `chatgpt-headless` | Codex device code (legacy) | same | same |
| `chatgpt-token-sharing` | Sign in with ChatGPT | `https://api.openai.com/v1` | `clientID`, `scopes` |

The access token travels as `Authorization: Bearer`. No other header and no
request body carries it (ran it: bodies are plain JSON). The legacy methods
take the account ID from the stored metadata, not from the token, so a
placeholder works. opencode refreshes an OAuth login when
`expires !== 0 && expires <= now + 5 min`, inside
`integration.connection.resolve`; so the plugin's own reads keep the local
login fresh. `expires` is set from the token answer's `expires_in` (default
3600 s); the real lifetime was not observed.

How it works:

- **Consent**, once, apart from the API-key questions: permission action
  `farstar_share_subscription`, resource `openai-subscription` (Desktop: a
  confirm dialog *Use your ChatGPT subscription in Farstar sandboxes?*). It
  says that the current access token is stored encrypted on the Farstar server,
  only sent to the login's host, that the refresh token never leaves the
  machine, and that sandbox use counts against the plan's limits.
  `/farstar allow|deny openai-subscription` answers it ahead.
- **The secret** `opencode-openai-subscription`: the access token only, host
  `chatgpt.com` (or `api.openai.com` for "Sign in with ChatGPT"), bearer rule,
  no environment variable. The refresh token is dropped where the credential
  is read and is never in the plugin's values, logs or storage. The token is
  stored again only when it changed (SHA-256 fingerprint, like keys).
- **The sandbox's opencode** gets an OpenAI login of the same method with the
  secret's placeholder as access token, `refresh: ""`, `expires: 0` (never
  stale, so never refreshed) and the metadata above, created through
  `credential.create` and made active; the plugin waits until the remote's
  OpenAI provider points at the login's host before using the session. Its
  config adds `providers.openai.settings.transport: "http"` (the Codex logins
  otherwise use a WebSocket, which the proxy cannot rewrite request by
  request); a transport in `remoteConfig` wins. The sandbox may also reach
  `models.opencode.ai`, opencode's catalog of the models a subscription serves.
- **Freshness**: the plugin reads the login, and stores a changed token, when a
  run starts, when a stopped run resumes (or Desktop reconnects), and every
  minute while a subscription run of its repository is not stopped. The
  placeholder never changes and the proxy reads the secret per request, so a
  running sandbox uses the new token at once.
- **Expired token** (the computer was off or asleep past the token's expiry):
  the remote turn fails with the upstream's 401. The plugin's report, the
  delegate result, the run's error and a note in the remote session say:
  *The ChatGPT login the Farstar sandbox uses has expired. Open opencode on
  your computer so the login refreshes, then retry.* When the plugin itself
  sees the failure, it refreshes first and says that a retry works now. A
  login opencode cannot refresh any more says to sign in again.
- **Subscription-only models** (`gpt-6.2-sol`, … as opencode's catalog lists
  them for the login) resolve the same in the sandbox: the remote has the same
  login method, so opencode turns on the same models.

## Choosing the model (0.3.0)

One order everywhere: the model asked for explicitly (the tool's `model`,
`/farstar --model`, the pick in Desktop's list), then the plugin option
`model`, then the calling session's model (Desktop: the open local session,
what its picker shows; a session on a sandbox's own server does not count),
then opencode's default. `provider/model#variant` passes the variant to the
remote session (`session.create` takes `model.variant`; ran it with
`#xhigh`).

A model that cannot run is refused before anything is created, with one
sentence of what can: a provider other than Anthropic, OpenAI, OpenRouter and
opencode's free models; a paid OpenCode model; a model opencode's catalog does
not list or has turned off for the current login; an unknown variant; a
provider without a usable credential. The access path (free, API key,
subscription) follows from the model's provider and the credential opencode
holds for it.

Desktop's confirmation dialog cannot hold a choice (`dialogs.confirm` has a
title, a description and two buttons), so the choice is a `dialogs.select`
list before it.

## What it does in the sandbox

The same as `farstar opencode`, so `farstar sessions`, `farstar attach NAME` and
`farstar pull NAME` work on sessions the plugin made (ran `sessions` and
`pull` on them):

- session `tool: opencode`, `tool_config` `port=4096`, `process=opencode`,
  `version=2.4.1`, plus `client=opencode-plugin`, `plugin_key` (the run's
  idempotency key) and `remote_session`; source `repo`, `repo_path`, `host`,
  branch and commit; name `REPO-BRANCH[-N]` or the name the tool was given;
  labels `farstar.app=opencode`, `farstar.session=NAME`;
- checkout at the local repository's absolute path, from a git bundle of HEAD
  plus the working tree (`refs/farstar/base`, `refs/farstar/wip`), never
  ignored files; the user's index and working tree are only read;
- opencode 2.4.1 at `~/.farstar/opencode/2.4.1/opencode` (downloaded and
  checked in the sandbox, or uploaded from the local cache when the sandbox
  cannot reach GitHub, which is always the case with a secret);
- supervised process `opencode`: `opencode serve --hostname 127.0.0.1 --port
  4096`, password in `~/.farstar/opencode/password`, opencode busy probe;
- one remote opencode session per run, titled after the task (or "Farstar
  sandbox"), with the chosen model;
- bring back with the CLI's collect and bundle scripts into `farstar/NAME`;
  the summary of changes reads the checkout through a private copy of the
  index and changes nothing.

On a local Farstar on macOS the relay's `host.docker.internal` is dialled on
loopback, as the CLI does.

## Robustness

- **One sandbox per run, one task prompt**, also under concurrent or retried
  calls and a plugin restart (the Farstar session is tagged with the run's key
  and adopted if the record was not written).
- **Plugin instances.** opencode runs one plugin instance per project location
  in one process, and they share the plugin's storage (ran it). Each instance
  follows and refreshes the runs of its own repository; any instance answers
  for any run, and Desktop calls a run's methods in its repository's location.
- **Event streams** of the remote are followed again after a drop, and the
  remote's state (pending prompts, active sessions, the answer) is read again
  each time.
- **Startup** makes no network call; an unreachable Farstar only shows up when
  something is asked of it, as one sentence. Five seconds after startup, and
  every minute, the plugin checks its runs' sessions (one call) and resumes following
  work that was running before a restart.

## Errors the user can see

One sentence each (`src/errors.ts`): not signed in; Farstar refused the key;
boat grant revoked or expired ("sign in with boat again"); quota, credit or plan
limit; Farstar unreachable; not a git repository; no commits; provider not
supported; subscription login not supported (use an API key); no API key in
opencode; consent needed or denied; provider needs an image; the sandbox is
stopped (only where it is not started on purpose).

## What changed in 0.2.0

Removed: the `farstar` provider and its `sandbox` model, the loopback
OpenAI-compatible bridge, the `cloud` subagent, the `http.request`, `title`
and `compaction` hooks, answering remote prompts from a local child, the TUI
consent dialog and `/farstar-runs`. Added: the three tools, `/farstar open`,
Desktop entry states, pairing tokens, reconnect, removal, and native consent.
Runs stored by 0.1.0 are still read (their child session is treated as the
delegating session).

## What we know about opencode 2.4 plugins

Evidence: **ran it** (against an isolated `opencode serve`), **read it** (docs
at opencode.ai/docs or the installed type definitions), **unknown**.

- GUI `Server` registry (`@opencode/plugin/gui`, `ServerEntry` with `state`,
  `http`, `connect`, `reconnect`, `remove`, `cover`): read it. A ready
  source's entries are its complete inventory; the host forgets a server and
  closes its tabs when a ready source stops listing it. `tabs.open` does
  nothing for a server the app does not list.
- The local server serves a plugin's GUI bundle at `GET /api/plugin/gui?id=`
  and lists `features: { server, tui, rpc, gui }`: ran it.
- The TUI plugin context has no server registry: read it. `opencode --server
  URL` needs `OPENCODE_PASSWORD`; a pairing link is refused: ran it.
- Pairing: `POST /api/pair` with the server password gives a one-time code
  (5 minutes); `GET /auth/connect/<code>` with `Accept: application/json` gives
  a session token that works as the Basic password and as `OPENCODE_PASSWORD`;
  a second use is refused; sessions last 30 days and changing the server
  password signs them out: ran it / read it.
- `ctx.permission.assert` for an action without a rule resolves without a
  prompt; with an agent rule `ask` it prompts and a rejection throws
  `Permission.DeclinedError`: ran it.
- RPC calls take a `location`; a call without one goes to the server's default
  location (its working directory): ran it.
- Plugin tool calls have no documented time limit: read it (unknown in
  practice).
- Remote workspaces (`location.workspaceID`, the binary's workspace drivers)
  and experimental machines are not open to plugins in 2.4: read it.

## Testing

```sh
cd plugins/opencode
bun install
bun run typecheck
bun run test        # vitest, from the plugin (the workspace root has no test script)
bun run build:gui
```

The plugin and the SDK are members of one Bun workspace. The plugin depends
on the SDK as `workspace:^`, so a checkout always uses the SDK next to it
(build it first with `bun run build` in `sdk/typescript`). Publishing writes
the real version range into the package.

Unit tests cover the remote protocol against a scripted fake opencode (task
prompt once, outcomes, prompts not answered, dropped streams, pairing), the
sandbox scripts against real git (send, changes summary, bring back), the
texts the agent and the user read, stored-run migration and the Desktop entry
states.

The end-to-end run (2026-11-28) used no boat and no model:

- `farstar local` built from this checkout, with its own state directory and
  Docker (OrbStack), image `buildpack-deps:stable-scm`;
- an `opencode serve` 2.4.1 (and once 2.4.2) with its own `HOME` and XDG
  directories, every provider denied by policy locally and in the sandbox
  (`remoteConfig.policies`), a fake Anthropic key, and a test-only plugin that
  calls the registered `farstar_*` tools without a model;
- a stand-in for Desktop's window host that loads the GUI bundle as the server
  serves it, with the real RPC client, and records toasts, dialogs,
  notifications and `tabs.open`.

It ran: the consent permission prompt, sandbox creation, the repository with
uncommitted work, opencode uploaded from the local cache, the remote session,
the task, the remote failure ("Model unavailable", as the policy demands)
reported to the tool and to the session, "still running" and the later
report, `farstar_status` and `farstar_result`, `/farstar open` in both forms
(the printed command's token and URL used with `opencode --server … api`),
the Desktop endpoint and its token against the remote API and event stream, a
wrong password refused, "New Farstar sandbox" end to end, stop → `stopped`,
`reconnect()` refused while stopped, picking the entry resumes, removal,
bring-back to `farstar/NAME`, `farstar sessions` and `farstar pull` on plugin
sessions, a restart of the local opencode (entries reconnect), and "not
signed in" from every entry point. Not run: a real model turn, OpenCode
Desktop itself, the interactive TUI attached to a sandbox, boat.

## Checking it in OpenCode Desktop 2.4.2

Before: add `"logFile": "/tmp/farstar-plugin.log"` to the plugin's options,
and have an Anthropic, OpenAI or OpenRouter **API key** connected in opencode,
pick one of opencode's free models (0.2.1), or be signed in to OpenAI with
ChatGPT (0.3.0, see the subscription steps below).

1. Open Desktop with the plugin in the global config. **Settings → Extensions →
   Plugins** lists `farstar` as loaded. The server list shows **New Farstar
   sandbox** with a "Farstar" badge. The model picker has nothing named
   Farstar.
2. Open a session in a git project, then pick **New Farstar sandbox**. Expect,
   in order: a question about sharing the provider key (first time only), then
   *Start a Farstar sandbox?* naming the repository, the model and the idle
   stop. Nothing is created before you confirm.
3. Confirm. A "Starting a Farstar sandbox…" toast; within a minute or two (the
   first time opencode is installed in the sandbox) "Farstar sandbox NAME is
   ready", a new entry **☁ Farstar sandbox**, and a tab with an empty session
   on it. No password prompt.
4. Pick a model in that session's own picker and send a small prompt. The
   remote agent answers there; a permission prompt shows as Desktop's own.
5. In a local session, type `/farstar status` (a toast lists the run), then
   `/farstar open NAME`: the run's tab comes to the front.
6. Ask the local agent to use `farstar_delegate` for a small task. It shows
   progress, then returns the answer or "still running"; the run appears as a
   new **☁ …** entry; a notification when it finishes.
7. `/farstar stop NAME`: the entry turns stopped and its tab shows "The Farstar
   sandbox is stopped". Pick the entry: it starts again and the session is
   still there.
8. Quit and reopen Desktop: the entries are still listed; running ones connect
   by themselves, stopped ones stay stopped until picked.
9. `/farstar end NAME`: the work comes back as branch `farstar/NAME`, and the
   entry disappears.

If a step fails, send back: the step number and what you saw (a screenshot of
the entry or dialog), the entry's state, `/tmp/farstar-plugin.log`, and the
lines of `~/.local/share/opencode/log/opencode.log` from that minute that
mention `farstar` or `plugin` (remove keys and tokens first). If Desktop shows
the entry as "incompatible", also send the remote's version (`/farstar status`
names the session; the sandbox runs opencode 2.4.1).

### With the ChatGPT subscription (0.3.0)

1. In Desktop, `/connect` → OpenAI → sign in with ChatGPT ("Codex browser" or
   "Sign in with ChatGPT"). Open a session in a git project and pick a model
   the subscription serves (for example `openai/gpt-6.2-sol`).
2. Pick **New Farstar sandbox**. Expect: the model list with that model first
   (marked "this session"); then *Use your ChatGPT subscription in Farstar
   sandboxes?* saying the access token is stored encrypted on the Farstar
   server, only sent to `chatgpt.com` (`api.openai.com` for "Sign in with
   ChatGPT"), never the refresh token, and that use counts against your
   plan; then *Start a Farstar sandbox?* naming the model "(ChatGPT
   subscription)".
3. In the new session's tab, send a small prompt. The answer comes from your
   subscription. The plugin log shows `subscription token stored {"host":…}`
   and `remote login {…"ready":true}`, never a token.
4. In a local session: `/farstar status` names the run with
   `openai/… (ChatGPT subscription)`. `/farstar --model openai/gpt-6.2-sol say hi`
   starts a second run with that model.
5. Leave a run idle longer than the token's lifetime with Desktop running:
   the next prompt works (the plugin stores the refreshed token).
6. Quit Desktop and put the machine to sleep past the token's expiry, then
   resume and prompt the remote session: expect the "has expired. Open
   opencode on your computer…" sentence; prompt again: it works.

If a step fails, send back the step, what you saw, `/tmp/farstar-plugin.log`,
and the remote session's error text. Do not send tokens.
