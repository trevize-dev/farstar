# opencode in a sandbox

`farstar opencode` runs an [opencode](https://opencode.ai) session in a cloud
sandbox while you drive it from your own terminal. The agent, its tools and
your code run in the sandbox, on your own provider account. Your machine runs
only opencode's terminal interface.

```
your terminal                                   sandbox
opencode --server http://127.0.0.1:PORT ──▶ farstar forward ──▶ relay ──▶ agent ──▶ opencode serve
                                                                                    (127.0.0.1:4096, in your checkout)
```

Run it from inside a git repository:

```sh
farstar secrets put anthropic --host api.anthropic.com --env ANTHROPIC_API_KEY
farstar opencode --secret anthropic --lifetime 4h
```

What happens, in order:

1. A session is created with its sandbox (or on the one named by
   `--sandbox`), or the session named by `--name` is resumed.
2. Your repository is sent to it: the commit `HEAD` points at, plus your
   uncommitted and untracked changes. Nothing is pushed to a git host.
   What was sent is printed.
3. opencode is installed in the sandbox if it is not there, and
   `opencode serve` is started in the checkout, bound to `127.0.0.1`, with a
   generated password, as a process supervised by the sandbox agent: it is
   restarted when it exits and after the sandbox was stopped and started.
4. A free local port is forwarded to it, the same way `farstar forward` does,
   and your local `opencode` is opened on that port.
5. When opencode exits, the session **keeps running**: the sandbox, the
   checkout and opencode's server stay up, and the agent can keep working
   with nobody attached. `farstar attach NAME` comes back to it,
   `farstar pull NAME` brings the work back as the local branch
   `farstar/NAME`, and `farstar end NAME` does that and deletes the sandbox.
   With `--rm` the work is brought back and the sandbox deleted at once, as
   before. See [sessions.md](sessions.md).

A session's sandbox stops by itself after 30 minutes with nothing going on
(`--auto-stop`), and `farstar attach` starts it again with the same opencode
server and sessions. Several sessions of one repository are one `--name`
apart, each in its own sandbox. When the repository has an
[environment](environments.md), the sandbox starts from its snapshot with
dependencies and opencode already installed, and only your changes are sent.

## Requirements

**On your machine**

- `git`.
- opencode 2.x, to attach. Farstar is written against opencode **2.4.1** and
  installs that version in the sandbox. Without a local opencode, or with
  opencode 1.x (a different protocol), the command says what to install,
  prints the URL and keeps the port forwarded, as `--no-attach` does.
  A different 2.x version is used with a warning.
- A Farstar login (`farstar login`) and at least one provider connection.

**The sandbox image**

The default image is `buildpack-deps:stable-scm` (Debian with git, curl, tar
and CA certificates). Any image works that has:

- `/bin/sh` and the usual POSIX tools;
- `git` and `tar`, or a package manager Farstar can use to install them
  (`apt-get`, `apk`, `dnf`, `microdnf` or `yum`, as root or with passwordless
  `sudo`);
- `sha256sum` or `shasum`;
- Linux on amd64 or arm64. glibc images are tested. musl (Alpine) images get
  opencode's musl build, which is not tested.

On providers without custom images (E2B), pass the template name as `--image`.

**A prebuilt image** skips the install. The install is skipped whenever
`opencode --version` on `PATH` reports the pinned version:

```dockerfile
FROM buildpack-deps:stable-scm
ARG TARGETARCH
RUN arch=$([ "$TARGETARCH" = arm64 ] && echo arm64 || echo x64) \
 && curl -fsSL "https://github.com/anomalyco/opencode/releases/download/v2.4.1/opencode-linux-$arch.tar.gz" \
    | tar -xz -C /usr/local/bin opencode \
 && opencode --version
```

Otherwise the sandbox downloads the release archive from GitHub (about
130 MB), checks it against the SHA-256 built into Farstar, and installs it to
`~/.farstar/opencode/2.4.1/opencode`. A sandbox that cannot reach github.com
gets the archive from your machine instead: Farstar downloads it once into
your user cache directory and uploads it. `--upload-opencode` does that from
the start.

## Flags

| Flag | Meaning |
|---|---|
| `--sandbox ID` | Use an existing sandbox. It is not deleted on exit. Cannot be combined with the flags that describe a new sandbox. |
| `--image`, `--connection`, `--cpu`, `--memory`, `--disk`, `--gpu`, `--lifetime` | As for `farstar create`. |
| `--secret NAME` | Secret the sandbox may use through the egress proxy (repeatable). See [Credentials](#model-credentials). |
| `--allow-host HOST` | Extra host the sandbox may reach through the egress proxy without a secret, such as `registry.npmjs.org` or `*.example.com` (repeatable). See [Credentials](#model-credentials). |
| `--environment NAME` | Environment to start from (default: the repository's, if one is built). See [Environments](environments.md). |
| `--no-environment` | Start without an environment. |
| `--env KEY=VALUE` | Environment variable for opencode's server (repeatable). The value is readable in the sandbox; do not put secrets here. |
| `--keep` | Do not delete the sandbox on exit. |
| `--clean` | Send committed state only. |
| `--copy-auth` | Upload your local opencode `auth.json`. See [Credentials](#model-credentials). |
| `--no-attach` | Do not open opencode. Print the URL and password and keep forwarding until interrupted. |
| `--json` | With `--no-attach`: print machine-readable events. |
| `--dir PATH` | Checkout directory in the sandbox. See [Paths](#paths). |
| `--port N` | Port of opencode's server inside the sandbox (default 4096). |
| `--local-port N` | Local port to forward (default: a free one). |
| `--upload-opencode` | Download opencode on this machine and upload it. |
| `-- ARGS...` | Passed to the local opencode after `--server URL`, such as `-- --continue`. |

The command exits with opencode's exit code when it was attached. Progress
goes to stderr, results to stdout.

### `--no-attach` and `--json`

`--no-attach` prints how to reach the server and then waits:

```
Sandbox:    sbxucpywsroadqgfiocbbbc
Directory:  /home/me/project
URL:        http://127.0.0.1:57565
Username:   opencode
Password:   …
Attach:     OPENCODE_PASSWORD=… opencode --server http://127.0.0.1:57565
Branch:     farstar/main-sbxucpywsroa (created on exit when the sandbox has new work)
```

Press Ctrl-C to stop: the work is brought back and the sandbox deleted, as
after an attached session. A second Ctrl-C aborts that; the sandbox is then
kept and the message says how to try again.

With `--json`, stdout carries two objects, one per line:

```json
{"event":"ready","sandbox_id":"sbx…","url":"http://127.0.0.1:57565","username":"opencode","password":"…","local_port":57565,"directory":"/home/me/project","branch":"farstar/main-sbx…","opencode_version":"2.4.1"}
{"event":"exit","sandbox_id":"sbx…","branch":"farstar/main-sbx…","commits":2,"committed_uncommitted":true,"deleted":true}
```

`branch` in the `exit` event is empty when the sandbox had no new work. It can
differ from the one in `ready` (see [Coming back](#coming-back)). `--json`
without `--no-attach` is a usage error: an attached opencode owns the
terminal.

The URL only listens on `127.0.0.1` of your machine, and the server asks for
the password (HTTP Basic, user `opencode`). The password is generated per
sandbox, stored in the sandbox at `~/.farstar/opencode/password`, and passed
to the local opencode in `OPENCODE_PASSWORD`, not on its command line.

## Paths

opencode's client tells the server to work in the client's own working
directory. So the checkout in the sandbox is created at **the same absolute
path as your local repository**, and opencode is started locally in the
directory you ran `farstar opencode` from. A repository at
`/Users/me/code/app` is checked out at `/Users/me/code/app` in the sandbox.

Creating that path needs root or passwordless `sudo` in the sandbox, which is
the usual case. Where it is refused, pass `--dir` with a directory the sandbox
user owns. Attaching then only works if `--dir` is also the path of a
directory on your machine; otherwise the URL is printed. opencode's server
also serves its web interface there, which a browser can open with the user
name and password that are printed.

## What is synced

### Going in

| | Sent? |
|---|---|
| The commit `HEAD` points at, with its full history | yes |
| Modified, staged, deleted and untracked files | yes, unless `--clean` |
| Files ignored by `.gitignore`, `.git/info/exclude` or your global excludes, such as `.env`, `node_modules`, build output | **never** |
| Other branches, tags, stashes | no |
| Submodule contents, Git LFS file contents | no (only the pointers) |
| Your git hooks and git configuration | no (only `user.name` and `user.email`) |

Details:

- The sandbox branch has the name of your local branch. With a detached
  `HEAD` it is called `detached-<commit>`.
- Your changes arrive as uncommitted changes. The difference between staged
  and unstaged is lost: everything shows as unstaged or untracked.
- The transfer is a git bundle uploaded over the files API. There is no
  shallow mode: the history reachable from `HEAD` is sent in full.
- Your working tree, index and branches are only read. The upload creates git
  objects and, for its duration, two refs under `refs/farstar/tmp/` in your
  repository.
- A file that is not ignored is sent. If a secret lives in an untracked file
  that is not ignored, it goes to the sandbox. Ignore it or use `--clean`.
- A sandbox directory that already holds a checkout is used as it is, and
  nothing is sent. That is how `--sandbox` continues an earlier session. To
  start over, use a new sandbox.

### Coming back

When the session ends:

1. If the sandbox checkout has uncommitted changes, they are committed there,
   on the branch that is checked out, with the message
   `farstar: uncommitted changes from sandbox <id>`.
2. The commits the sandbox has on top of what was sent are fetched into the
   local branch `farstar/<your-branch>-<first 12 characters of the sandbox ID>`.
3. The branch name and how to merge it are printed:

   ```
   The sandbox's work is on branch farstar/main-sbxucpywsroa (2 new commit(s), the last one holding the sandbox's uncommitted changes).
     Review: git log --stat HEAD..farstar/main-sbxucpywsroa
     Merge:  git merge farstar/main-sbxucpywsroa
   ```

Nothing is forced and nothing of yours is touched: not the working tree, not
the index, not the current branch.

- If the branch exists from an earlier run with the same sandbox, it is
  fast-forwarded. If it cannot be (you committed on it, or it is checked
  out), the work goes to `…-2`, `…-3` and so on.
- A sandbox in which nothing was committed and whose files are exactly what
  was sent produces no branch.
- Your own uncommitted changes are part of the sandbox's work, so they are in
  the returned commits too. `git merge` then refuses to overwrite the same
  changes in your working tree: commit or stash them first.
- Only the branch checked out in the sandbox comes back. Other branches the
  agent created, tags and stashes stay in the sandbox.
- Files ignored in the sandbox (dependencies, build output) do not come back.
- If bringing the work back fails, the sandbox is **not** deleted.

## Model credentials

opencode's server makes the model requests, so the credentials have to work
from the sandbox.

### The safe path: Farstar secrets

Store the provider's API key as a Farstar secret. The sandbox then holds a
placeholder; the egress proxy replaces it with the real key on requests to the
provider's host and nowhere else (see `internal/egress/README.md`).

A complete example for Anthropic. opencode reads `ANTHROPIC_API_KEY` from its
server's environment, and Anthropic's API host is `api.anthropic.com`:

```sh
# Once. The value is read from stdin or prompted for, and stored encrypted.
farstar secrets put anthropic --host api.anthropic.com --env ANTHROPIC_API_KEY

# Every session.
farstar opencode --secret anthropic
```

In the sandbox, `ANTHROPIC_API_KEY` is a placeholder (`fst_ph_…`). opencode
sends it in a request header to `api.anthropic.com` through the proxy, which
swaps in the real key. In opencode the provider shows up as connected through
the environment (`opencode auth list`), without `/connect`.

Other providers work the same way with their variable and host, for example
`OPENAI_API_KEY` with `api.openai.com`, or `OPENROUTER_API_KEY` with
`openrouter.ai`.

Limits you should know:

- **A sandbox with secrets can only reach the secrets' hosts over HTTPS.**
  Everything that honours the proxy variables is refused elsewhere: package
  registries, GitHub, opencode's own model catalog and update check. Farstar
  works around this for installing opencode by uploading it. For every other
  host the agent needs, pass `--allow-host HOST` (repeatable; `*.example.com`
  matches subdomains). No secret is sent to an allowed host:

  ```sh
  farstar opencode --secret anthropic \
    --allow-host registry.npmjs.org --allow-host github.com
  ```

  `farstar get ID` shows the hosts a sandbox was created with. They are fixed
  at creation, so `--allow-host` cannot be combined with `--sandbox`.
- The secret must be sent in a request **header**. That is what API keys do.
  Providers that sign requests (AWS Bedrock) or use OAuth tokens that are
  refreshed (subscription logins) cannot be used this way.
- The egress proxy must be configured on the Farstar server
  (`FARSTAR_EGRESS_PUBLIC_URL`).
- Code in the sandbox can *use* the key for as long as the sandbox lives; it
  cannot read it. Scope the key accordingly.
- This path was not exercised end to end with a real provider key when the
  command was written. The secret injection itself is covered by the egress
  proxy's tests.

### `--env`

`--env ANTHROPIC_API_KEY=sk-…` also works, and puts the real key in the
sandbox: in the server's environment, readable by everything that runs there.
Use it for settings, not for secrets.

### `--copy-auth`

Nothing of your local opencode data is uploaded unless you pass `--copy-auth`.
With it, Farstar uploads `auth.json` from opencode's data directory
(`$XDG_DATA_HOME/opencode/auth.json`, normally
`~/.local/share/opencode/auth.json`) to the same place in the sandbox, with
mode `0600`, and prints a warning. opencode imports it into its database when
it first starts.

- The credentials are then **in the sandbox**: readable by every process
  there, included in any snapshot taken of it, and present until the sandbox
  is deleted. Deleting the sandbox does not delete snapshots.
- `auth.json` is opencode 1's credential file. opencode 2 keeps credentials in
  its SQLite database, which Farstar does not copy. If you only ever logged in
  with opencode 2, there is no `auth.json` and `--copy-auth` fails saying so.
  A file left over from opencode 1 may hold expired tokens.
- The import was checked with opencode 2.4.1 and an API-key entry. The file
  format and the import belong to opencode and can change with its version.
- It only has an effect before opencode's server first starts in a sandbox.

## Troubleshooting

**`must be run inside a git repository` / `has no commits yet`**
Run the command from your project. A new repository needs one commit.

**`cannot create /path in sandbox …`**
The sandbox user may not create the mirrored path. See [Paths](#paths).

**`git is not installed in the sandbox and could not be installed`**
The image has no git and no usable package manager, or cannot reach its
package mirrors. Use `buildpack-deps:stable-scm` or a prebuilt image.

**Installing opencode fails or is slow**
The sandbox downloads about 130 MB from github.com. If that is blocked,
Farstar falls back to uploading the archive from your machine, which takes as
long as your uplink needs. A prebuilt image avoids both. `checksum mismatch`
means the download was not the release Farstar expects.

**`opencode's server … did not answer` or `exited`**
The end of the server's log is printed with the error, and a session that
could not be set up is ended. The server runs as the agent's supervised
process `opencode`; its full log is at `/tmp/.farstar/processes/opencode.log`
in the sandbox:

```sh
farstar exec ID -- sh -c 'tail -n 100 /tmp/.farstar/processes/opencode.log'
```

If another program uses port 4096 in the sandbox, pass `--port`.

**opencode opens but shows no models, or requests fail with a proxy error**
With `--secret`, the sandbox can only reach the secrets' hosts. Check that the
secret's `--host` is the host opencode calls and that `--env` is the variable
opencode reads for that provider. opencode's model catalog comes from a host
of its own; if models are missing, pass that host with `--allow-host`. Without
`--secret` and without `--copy-auth` the sandbox has no credentials at all:
use `/connect` in opencode, which stores them in the sandbox.

**`the local opencode … cannot talk to the opencode 2.4.1 server`**
Your local opencode is version 1.x. Install opencode 2:
`curl -fsSL https://opencode.ai/v2/install | bash -s -- --version 2.4.1`.

**The session ended but there is no branch**
The sandbox had no commits and no file changes beyond what was sent.

**`could not bring the sandbox's work back`**
The session was kept. Run `farstar pull NAME` to try again, copy things out
with `farstar cp` and `farstar exec`, or `farstar end NAME --discard`.

**Continuing a session**
`farstar attach NAME` (or `farstar opencode --name NAME`). The server keeps
running in the sandbox between the two and opencode's sessions are still
there (`-- --continue` reopens the last one). A sandbox that was stopped,
for being idle or by you, is started again and the agent restarts the server
with the same password; opencode's sessions are on the sandbox's disk.

**The sandbox stopped while I was away**
That is the idle stop (`--auto-stop`, default 30 minutes). It never happens
while an opencode session is running, a command or terminal is open, or a
client is attached; see [When is a session idle?](sessions.md#when-is-a-session-idle).
`farstar sessions` shows why a session is busy or how long it has been idle.

## Not supported

- Windows as the local machine: the repository path cannot exist in a Linux
  sandbox.
- Shallow transfers, submodules and Git LFS contents.
- Pushing from the sandbox to your git host. The sandbox has no credentials
  for it unless you provide them as a secret.
- Updating the checkout of a running session with newer local changes (a
  session's checkout is never overwritten; start another session). A session
  started from an environment does get your current changes.
