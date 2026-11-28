# The opencode plugin

`plugins/opencode` (package `opencode-farstar`) runs coding tasks in Farstar
cloud sandboxes from inside opencode, in the TUI and in OpenCode Desktop. The
user never runs the `farstar` CLI. The plugin runs in opencode's own server
process (Bun) and talks to a Farstar server with the TypeScript SDK.

Written against opencode **2.4.1**. It uses experimental opencode APIs (the GUI
`Server` registry, `session.compaction`/`title` hooks); pin the opencode version
and smoke-test every bump.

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
| `model` | the parent session's model, else opencode's default | `provider/model` for the sandbox agent |
| `image` | provider default (boat's base image) | Sandbox image; Docker needs one, e.g. `buildpack-deps:stable-scm` |
| `connections` | all | Connection names to try, in order |
| `allowHosts` | none | Extra hosts the sandbox may reach (package registries) |
| `remoteConfig` | `{}` | Extra opencode config for the sandbox; its `policies` are appended |
| `logFile` | none | Debug log (never contains keys or passwords) |

## The user flow

1. **Sign in.** `/connect` → **Farstar** → **Sign in with boat**. opencode
   shows the URL; the browser goes through `<api>/auth/boat/start` (loopback
   redirect, PKCE S256, `state`), boat's consent screen, and back to the
   plugin's `127.0.0.1` callback. The plugin trades the code at `/auth/token`
   and opencode stores the returned `fsk_` API key as the integration's
   credential. Removing the credential calls `/auth/revoke`. When the browser
   cannot reach the machine, pasting the final redirect URL works too.
2. **Delegate.** The agent hands work to the `cloud` subagent, or the user types
   `/farstar <task>`. Either way there is a normal opencode child session; each
   turn of it is a turn of an opencode session in one sandbox.
3. **Once per provider: consent.** Before the first sandbox, the plugin asks
   (TUI dialog, or a reply `allow`/`deny` in the child, or `/farstar allow
   anthropic`) whether it may store the provider's API key as a Farstar secret.
   The answer is remembered. See [Model credentials](#model-credentials).
4. **Watch and steer.** The child shows progress (`- creating a sandbox`,
   `- uploading …`, `- installing opencode …`, the remote's tool names) and then
   the remote agent's answer. Typing in the child sends a follow-up to the same
   remote session. Desktop also lists the sandbox's own opencode server.
5. **Needs input.** A permission prompt or question in the sandbox ends the
   child's turn with the question. The user answers in the child: `allow`,
   `always`, `deny [reason]` (anything else is a refusal with those words); for
   a question, the reply is the answer. A toast and a system notification say
   that input is needed.
6. **Done.** A toast and notification say it finished. opencode reports the
   child's answer to the parent as a subagent result, for `/farstar` tasks too
   (seen in the local run), and the parent continues.
7. **Bring back.** `/farstar bring-back NAME` (or `/farstar-runs` in the TUI)
   creates or fast-forwards the local branch `farstar/NAME` without touching
   the working tree, index or current branch.

### Commands

| Command | Does |
|---|---|
| `/farstar <task>` | Starts a cloud child session for the task |
| `/farstar status` | Lists the tenant's opencode sessions: state, age, activity |
| `/farstar bring-back NAME\|all` | Fetches the work into `farstar/NAME` (alias `pull`) |
| `/farstar stop NAME\|all` | Stops the sandbox (disk kept; continuing starts it again) |
| `/farstar end NAME\|all` | Brings the work back, then ends the session and deletes the sandbox |
| `/farstar allow\|deny PROVIDER` | Answers the consent question |
| `/farstar-runs` (TUI) | Pick a run: open its child, bring back, stop or end |

## When sandboxes stop and end

Sandboxes cost money on the user's own boat account. The rule:

- Every run is a Farstar session with idle auto-stop (`autoStopMinutes`, 30 by
  default). While a turn is followed, the plugin holds the sandbox awake
  (`hold opencode-plugin-<host>`, renewed every minute, lapses in 3 minutes if
  opencode dies); opencode's own busy probe also keeps it awake while the
  remote session runs. When the task finishes, nothing holds it, and it stops
  by itself after the idle time. A follow-up starts it again.
- `bring-back` keeps the session; `end` brings the work back and deletes the
  sandbox, and ends nothing when bringing back fails; `stop` stops it now.
- A session whose setup failed before its server ran is ended at once.
- A stopped session keeps its disk at the provider (boat: at least 14 days).
  End sessions you are done with.

## Model credentials

The sandbox's opencode makes the model calls, through Farstar's egress proxy.

- The plugin reads the provider credential opencode holds
  (`integration.connection.resolve`) only after consent, and stores it with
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

- Subscription and OAuth logins are refused with a message that says to use an
  API key: their refresh tokens rotate and are never copied.
- In the sandbox, opencode runs with `FARSTAR_SANDBOX=1` (this plugin does not
  register there), `OPENCODE_DISABLE_FREE_MODELS=1`, `OPENCODE_DISABLE_AUTOUPDATE=1`
  and `OPENCODE_CONFIG_CONTENT` carrying a policy that denies the signed-out
  `opencode` provider plus any `remoteConfig.policies`.

## What it does in the sandbox

The same as `farstar opencode`, so `farstar sessions`, `farstar attach NAME` and
`farstar pull NAME` work on sessions the plugin made:

- session `tool: opencode`, `tool_config` `port=4096`, `process=opencode`,
  `version=2.4.1`, plus `client=opencode-plugin` and `remote_session`; source
  `repo`, `repo_path`, `host`, branch and commit; name `REPO-BRANCH[-N]`;
  labels `farstar.app=opencode`, `farstar.session=NAME`;
- checkout at the local repository's absolute path, from a git bundle of HEAD
  plus the working tree (`refs/farstar/base`, `refs/farstar/wip`), never
  ignored files; the user's index and working tree are only read;
- opencode 2.4.1 at `~/.farstar/opencode/2.4.1/opencode` (downloaded and
  checked in the sandbox, or uploaded from the local cache when the sandbox
  cannot reach GitHub, which is always the case with a secret);
- supervised process `opencode`: `opencode serve --hostname 127.0.0.1 --port
  4096`, password in `~/.farstar/opencode/password`, opencode busy probe;
- bring back with the CLI's collect and bundle scripts into `farstar/NAME`.

The plugin reaches the server through a local port forward
(`127.0.0.1:<random>` → relay `agent/v1/dial?port=4096`, the `farstar-tcp`
upgrade). On a local Farstar on macOS the relay's `host.docker.internal` is
dialled on loopback, as the CLI does.

## Robustness

- **No duplicate prompts.** Each local turn (keyed by the child's last user
  message ID) gets one remote message ID, recorded in plugin storage before it
  is sent; the prompt is sent only when the remote does not have it (opencode
  also dedupes prompts by ID). A retried model call, a dropped stream or a
  plugin restart waits for the same remote turn.
- **One sandbox per child**, also under concurrent retries; the run record is
  written after every step.
- **Interrupts.** Interrupting the local child interrupts the remote turn. A
  dropped stream alone does not.
- **Compaction and titles** of the child are answered by the plugin, never sent
  to the sandbox.
- **Event streams** are re-subscribed after a drop, and the remote's state is
  read again (pending permissions, active sessions, the reply) every time.
- **Startup** makes no network call; an unreachable Farstar only shows up when a
  task starts, as one sentence.

## Errors the user can see

One sentence each (`src/errors.ts`): not signed in; Farstar refused the key;
boat grant revoked or expired ("sign in with boat again"); quota, credit or plan
limit; Farstar unreachable; not a git repository; no commits; provider not
supported; subscription login not supported (use an API key); no API key in
opencode; consent needed or denied; provider needs an image.

## Desktop

`dist/gui-experimental.cjs` (`bun run build:gui`). Kept apart: every call is
guarded, and a failure there only costs the Desktop extras.

- **New Farstar sandbox**: a server entry in state `stopped`; picking it
  (`connect()`) creates the sandbox with the repository and its server; the
  entry then points at the local forward with the server's password.
- Every run with a remote session is a server entry, connected lazily.
- Toasts and system notifications for needs-input, finished, failed.

Not verified in a real Desktop; see the checklist.

## Development

```sh
cd plugins/opencode
bun install
bun run typecheck
bun run test        # vitest
bun run build:gui
```

The plugin and the SDK are members of one Bun workspace. The plugin depends
on the SDK as `workspace:^`, so a checkout always uses the SDK next to it
(build it first with `bun run build` in `sdk/typescript`). Publishing writes
the real version range into the package.
