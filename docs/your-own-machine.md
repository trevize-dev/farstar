# Farstar on your own machine

If you rent a VPS (or have a spare Linux box), Farstar can turn it into
sandboxes for your threads, with no domain, no open ports and no cloud
account. You connect from your laptop over SSH.

## Set up the server

On the VPS, as the user that should own the sandboxes (not root):

```
curl -fsSL https://farstar.sh/install | sh -s -- --serve
```

This:

1. Downloads the `farstar` release for the machine's OS and architecture,
   checks it against the release's `SHA256SUMS`, and installs it to
   `~/.local/bin` with the agents in `~/.local/share/farstar/agents`
   (`--system` uses `/usr/local`). The release layout is in
   [releasing.md](releasing.md).
2. Writes a systemd user unit, `~/.config/systemd/user/farstar.service`, which
   runs `farstar local serve` ([local mode](local.md): generated keys, an
   embedded PostgreSQL, the control plane, relay and egress proxy), and starts
   it. It enables lingering (`loginctl enable-linger`) so the server keeps
   running after you log out and starts at boot; when that needs root and
   `sudo` cannot do it without a password, it prints the command to run.
   Without systemd it starts the server in the background and tells you how to
   start it at boot.
3. Adds a `host` connection, so sandboxes run on this machine itself (see
   below). When Docker is installed and the user may use it, a `docker`
   connection named `local` is added as well.
4. Prints what to run on your laptop.

## Connect from your laptop

```
curl -fsSL https://farstar.sh/install | sh
farstar login --ssh you@your-vps
farstar create
farstar exec ID -- uname -a
```

`farstar login --ssh` uses your own `ssh` client and `~/.ssh/config` (keys,
agent, jump hosts, ports all work as they do for `ssh`). It runs `farstar local
credentials` on the server to read its API key and saves a login that reaches
the server through SSH. After that every command works unchanged: `create`,
`exec`, `shell`, `cp`, `forward`, `expose`, `opencode`.

How the tunnel works:

- The first command opens one background SSH connection to the host
  (`ControlMaster`, with its socket in `~/.cache/farstar/ssh/`). Later commands
  share it, so they do not pay for another SSH handshake. It closes by itself
  after 10 minutes without use; `farstar logout` closes it at once.
- Each connection the CLI makes to the control plane or the relay is an `ssh
  -W` stdio forward over that connection, opened to the server's own loopback
  address. Only those two exact addresses go through the tunnel; everything
  else your CLI connects to is dialled directly.
- Nothing is opened on your laptop either: no local port is listening for the
  tunnel.

## Security model

- **Nothing new is exposed to the internet.** The control plane, relay, egress
  proxy and PostgreSQL listen on 127.0.0.1 on the server. With Docker
  installed, the relay and the egress proxy also listen on the Docker bridge
  address (such as 172.17.0.1) so containers can reach them; see
  [local.md](local.md#what-listens-where). SSH is the only way in, and it is
  authenticated by your SSH key as it already was.
- **Whoever can log in as that user owns Farstar.** The API key is in
  `~/.local/share/farstar/state.json` (mode 0600) and anyone who can SSH in as
  that user can read it, as `farstar login --ssh` does. Use a dedicated user
  if other people share the machine.
- **The key on your laptop** is saved in `~/.config/farstar/config.json` (mode
  0600). It is only useful together with an SSH login to the server, because
  the control plane is not reachable any other way.

## The `host` provider is NOT isolated

A `host` sandbox is a private working directory plus processes that run as
the server's user. It is meant for running your own threads and agents on your
own machine. It is **not a security boundary**:

- every sandbox runs as the same Unix user as the Farstar server, on the same
  kernel and network;
- a sandbox can read and write other sandboxes' directories, the server's
  state (including its keys) and everything else that user can;
- `--image` is ignored: a host sandbox runs the machine's own userland.

Only run code you would run in your own shell there. For untrusted code use a
provider that isolates (`docker` on the same VPS is a step up; it still shares
the kernel), or a cloud provider such as E2B or Daytona.

What the host driver does provide (see `internal/provider/host/README.md`):

- each sandbox has its own `$HOME`, working directory and `$TMPDIR`, and its
  own copy of what the control plane installs under `/tmp/.farstar` (the agent,
  its pid file, the egress CA bundle), so sandboxes on one machine never share
  an agent;
- sandbox processes get a clean environment: none of the server's variables,
  which hold its keys, are passed on;
- `farstar delete` kills every process the sandbox started, including
  processes that detached or were reparented to init, and removes the
  directory. This works across server restarts. `stop` kills the processes
  and keeps the directory.

## Previews

`farstar preview` needs a wildcard domain with TLS pointing at the relay
(`FARSTAR_PREVIEW_DOMAIN`), which a server reached only over SSH does not have.
Use `farstar forward ID PORT` instead: it listens on 127.0.0.1 on your laptop
and carries the connections through the tunnel, so `http://127.0.0.1:PORT`
opens the sandbox's port in your browser.

Public previews, and logging in without SSH, need the server exposed on a
domain with TLS. That is future work: an option for `--serve` that sets up
TLS with a domain you own, and binds the relay and control plane publicly
behind it.

## Updating and removing

Run the install command again to update; the unit picks up the new binary on
`systemctl --user restart farstar`.

To remove everything:

```
farstar list                      # delete the sandboxes you want gone
systemctl --user disable --now farstar
rm ~/.config/systemd/user/farstar.service
rm -rf ~/.local/share/farstar ~/.local/bin/farstar
```
