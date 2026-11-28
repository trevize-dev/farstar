# Desktop streaming

Farstar can show and drive a graphical desktop inside a sandbox, in a browser
tab, with the same API on every sandbox provider. The stream runs through the
agent and the relay like commands and terminals do, so the sandbox needs no
inbound port and no provider-specific desktop feature.

The streamer is [voxl](https://github.com/tembo/voxl): it captures an X11
display, encodes H.264 on the CPU and sends it over one WebSocket to a web
client that decodes with WebCodecs. Farstar starts voxl; it does not contain
it (see [License](#license)).

## How it works

```
browser ──HTTPS/WSS──▶ relay ──data tunnel──▶ agent ──loopback──▶ voxl ──▶ Xvfb
          sandbox token        (never the           adds voxl's
          or cookie            control tunnel)      password
```

1. `POST /v1/desktop/start` makes the agent start, in one process group:
   - **Xvfb** on a free display (`Xvfb -displayfd`), at the requested size;
   - a **window manager**, if one is installed (`startxfce4`, `openbox`,
     `fluxbox`, `icewm` or `twm`, in that order);
   - **voxl**, bound to `127.0.0.1` on a free port, with a password the agent
     generated.
2. The agent supervises them. A process that exits is started again with
   backoff (0.5 s doubling to 15 s); voxl keeps its password and display
   across restarts. Its last output is kept and reported in `error`.
3. The relay serves voxl's page at

   ```
   {relay}/v1/sandboxes/{id}/agent/v1/desktop/stream/
   ```

   and forwards everything below it, HTTP and WebSocket, to the agent over the
   **data** tunnel, so video never delays commands and terminals. The agent
   forwards it to voxl. voxl's page loads its scripts and its socket by
   relative URL, so it works under that prefix unchanged; the relay redirects
   `…/stream` to `…/stream/` to keep it that way.
4. `POST /v1/desktop/stop` ends the whole process group. The group also ends
   when the agent exits for any reason, including `SIGKILL`: a watchdog in the
   group holds a pipe to the agent and kills the group when it closes. On
   Linux, `stop` also kills processes of the desktop that left the group
   with `setsid`, such as daemons a window manager starts; it finds them by a
   marker in their environment. The watchdog does the same when the agent
   exits.
5. When Xvfb crashes and is started again on the same display, the lock file
   and socket it left in `/tmp` are removed first.

voxl's port is free when the agent picks it, but another process could take
it before voxl does. On Linux the agent only sends traffic, and voxl's
password, to the port once the socket that answers belongs to a process of
the desktop.

Programs you want on the desktop are started with `DISPLAY` set to the
`display` that `start` and `status` return, for example through `/v1/exec`.

## API

All paths are below `{relay}/v1/sandboxes/{id}/agent`.

| Request                   | Scope                       |                                                        |
| ------------------------- | --------------------------- | ------------------------------------------------------ |
| `POST /v1/desktop/start`  | `desktop`                   | start the desktop; returns once it can be streamed     |
| `POST /v1/desktop/stop`   | `desktop`                   | stop it                                                |
| `GET /v1/desktop/status`  | `desktop` or `desktop:view` | state, display, size, restarts, last error             |
| `/v1/desktop/stream/...`  | `desktop` or `desktop:view` | voxl's page, socket and HTTP endpoints                 |

`start` takes an optional JSON body:

```json
{ "width": 1280, "height": 800, "fps": 30, "read_only": false }
```

Those are the defaults. Width is 320–3840, height 240–2160, fps 1–60.
`start` is idempotent: when a desktop is already running, fields left out
accept it as it is and the call returns its status. Asking for a different
size, frame rate or `read_only` than what runs is `409`; stop it first. On an
existing display (`FARSTAR_DESKTOP_DISPLAY`) the size is not Farstar's to
set, so it is ignored and never a conflict.
`read_only` starts voxl with `--read-only`, which makes the desktop watch-only
for everyone, `desktop` scope included.

Errors: `400` for options out of range, `409` for a conflict, `501` when the
sandbox image lacks voxl or Xvfb (the message names what is missing), `500`
when the stack does not come up (the message carries the failed program's
output), and `503` on the stream while the desktop is not running.

Below the stream, voxl's own endpoints are available to programs with an
`Authorization: Bearer <sandbox token>` header: `screenshot` (PNG), `wait`
(returns when the screen settles or changes), `stats`, and `record`,
`record/start`, `record/stop` (MP4). See voxl's README for their parameters.

The Go client in `internal/agentapi` has `DesktopStart`, `DesktopStop`,
`DesktopStatus`, `DesktopStreamURL` and `DesktopViewerLink`.

## Viewer links

A browser cannot send an `Authorization` header when it opens a page or a
WebSocket. Give it a link with a sandbox token instead:

```
{relay}/v1/sandboxes/{id}/agent/v1/desktop/stream/?token=<sandbox token>
```

The relay checks the token, stores it in a cookie and redirects to the same
URL without it, so the token does not stay in the address bar, the history or
`Referer` headers. The cookie is `HttpOnly`, `SameSite=Lax` and expires with
the token. On HTTPS it is `__Host-farstar_desktop_{id}`: `Secure`, for the
relay's host only and path `/`, so no other host, such as a sandbox preview,
can set or replace it. On plain HTTP it is `farstar_desktop`, scoped to
`/v1/sandboxes/{id}/agent/v1/desktop/stream/`. Either way the relay accepts
it on this sandbox's stream only.

What the link allows is what its token allows:

- a token with the **`desktop`** scope opens a desktop the viewer can drive;
- a token with only **`desktop:view`** opens a watch-only desktop.

Sign a token for each link, with only the scope it needs and a short expiry.
`CreateSandboxToken` mints both scopes, for example `scopes: ["desktop:view"]`
with `ttl: 15m`. Whoever has the link has that access until the token expires.

The cookie is first-party. Embedding the stream in an `<iframe>` works on a
page of the same site as the relay; on another site browsers withhold the
cookie.

## Security model

**The relay's token check is the boundary.** Every request to the desktop
needs a sandbox token for that sandbox with the `desktop` or `desktop:view`
scope, as a bearer header, as `?token=` on a WebSocket, or as the cookie
above. Nothing else grants access.

**voxl's own login is not exposed and not relied on.** voxl is started with a
256-bit password that the agent generates per desktop and keeps in memory. It
goes to voxl in its environment, not on its command line, and it is removed
from any process output the API reports. The agent adds it as an
`Authorization` header when it proxies a request. Callers never see it: it is
in no response, no URL and no status. Its only job is to make sure the stream
is reachable through the agent and by no other path into the sandbox, such as
a port forward or a preview URL to voxl's port:

- voxl binds `127.0.0.1` only;
- voxl answers only for an IP address or `localhost` as host, which is how
  the agent addresses it, and never for the relay's host name;
- without the password voxl answers `401`, which the agent turns into a `502`
  rather than passing voxl's password prompt to a browser.

Code running inside the sandbox as the same user can read the password from
voxl's environment and reach voxl on loopback. That is not a boundary Farstar
draws: such code can already drive the display directly through X11.

**What is stripped.** The relay removes the caller's `Authorization` header,
all cookies and the `token` query parameter before a request enters the
tunnel. The agent also removes `Origin`, `Referer` and any `token` parameter
before voxl sees the request, so a caller can neither learn nor guess at
voxl's password through the proxy.

**View-only is enforced by the agent, per connection.** The relay tells the
agent what the caller's token allows in a `Farstar-Desktop-Access` header
(`control` or `view`); it removes any such header a caller sent, and the
agent treats a missing one as `view`. For a viewer the agent:

- forwards only `GET`/`HEAD` of the page and its assets, the socket,
  `screenshot`, `stats` and `wait`; files and recordings are `403`;
- relays the socket message by message and forwards only the commands
  watching needs (frame acks, video and audio on/off, keyframe requests, ping
  replies). Pointer, keyboard, scroll, clipboard, microphone and resize
  messages, and every binary message, are dropped. This is the same list voxl
  applies to `--read-only` viewers;
- marks voxl's hello message read-only so the page hides its input controls.

So one desktop can have drivers and viewers at the same time, with one
encoder. A viewer still sees everything on the screen, including what a
driver types.

**Cross-site requests.** The cookie is `SameSite=Lax`, and for requests
authenticated by it the relay also checks the `Origin` header: when present
it must be the relay's own scheme and host, and a WebSocket or a method other
than `GET`/`HEAD` must have it. A page on a sibling host, such as another
sandbox's preview, therefore cannot open the stream's WebSocket with a
visitor's cookie.

**The `desktop` scope is powerful.** Driving a desktop means being able to
open a terminal on it. Treat `desktop` like `exec`. voxl's file transfer
panel is turned off (`--file-transfers=none`); files have their own scope.

## Image requirements

The agent launches programs the sandbox image provides. It looks them up on
`PATH` and says clearly what is missing (`501` from `start`).

Required:

- **`voxl`** 0.4.0 or later, a Linux build, on `PATH`;
- **`Xvfb`** (Debian/Ubuntu: `xvfb`);
- `/bin/sh`.

voxl's shared libraries (Debian 12 names): `libx264-164`, `libyuv0`,
`libopus0`, `libx11-6`, `libxext6`, `libxfixes3`, `libxrandr2`, `libxrender1`,
`libxtst6`, `libxi6`, `libxss1`, `libxcb1`, `libxcb-shm0`, `libxcb-shape0`,
`libxcb-xfixes0`. A voxl built with PulseAudio also needs `libpulse0`.

Optional:

- a window manager. Without one, windows have no title bars and cannot be
  moved. For a full desktop: `xfce4`, `xfce4-terminal` and `dbus-x11` (the
  agent runs `dbus-launch --exit-with-session startxfce4`). `openbox` is a
  light alternative.
- fonts, and a browser if agents or people will use one.

Example for a Debian-based image:

```dockerfile
RUN apt-get update && apt-get install -y --no-install-recommends \
      xvfb xfce4 xfce4-terminal dbus-x11 \
      libx264-164 libyuv0 libopus0 libx11-6 libxext6 libxfixes3 libxrandr2 \
      libxrender1 libxtst6 libxi6 libxss1 libxcb1 libxcb-shm0 libxcb-shape0 \
      libxcb-xfixes0 \
 && rm -rf /var/lib/apt/lists/*
# Install a voxl release binary as /usr/local/bin/voxl. Pin the version and
# verify its checksum. Mind the license note below when you distribute the image.
```

Configuration, as environment variables of the agent:

| Variable                  | Default            |                                                                              |
| ------------------------- | ------------------ | ---------------------------------------------------------------------------- |
| `FARSTAR_VOXL_PATH`       | `voxl` on `PATH`   | the voxl binary                                                              |
| `FARSTAR_XVFB_PATH`       | `Xvfb` on `PATH`   | the Xvfb binary                                                              |
| `FARSTAR_DESKTOP_DISPLAY` | none               | stream this existing display (`:0`); no Xvfb or window manager is started    |
| `FARSTAR_DESKTOP_WM`      | first one found    | window manager command line, or `none`                                       |
| `FARSTAR_VOXL_ARGS`       | none               | extra voxl flags, space separated; they override the agent's                 |

The agent starts voxl with `--addr=127.0.0.1 --port=<free> --framerate=<fps>
--max-kbps=8000 --enable-clipboard=true --file-transfers=none
--enable-resize=false`. `FARSTAR_VOXL_ARGS` can change the tuning, for example
`--max-kbps=20000 --encoder-threads=2`. Do not use it to change `--addr`, or
to turn the login off.

## License

Farstar is Apache-2.0. voxl's source is MIT, but a voxl binary links x264 and
is therefore distributed under the **GPL-2.0**.

Farstar keeps the two apart. voxl runs as a separate process that the agent
starts and talks to over HTTP; Farstar does not link, vendor or copy voxl's
code, and neither this repository nor Farstar's release artifacts contain a
voxl binary. The tests use a stand-in written for Farstar.

If you build a sandbox image that contains voxl, you distribute a GPL binary
in that image and the GPL's terms apply to it (offer its source). That does
not change the license of Farstar or of your own code in the image.

## Limits

- **X11 only.** voxl captures X11 displays; there is no Wayland support. On
  Linux only: the agent's desktop support is for Linux sandboxes.
- **Software encoding.** x264 runs on the CPU. A still screen costs nothing,
  but a busy one takes one to two cores at 2560x1600, less at the default
  size. Give desktop sandboxes CPU headroom, or lower `fps` and the size, or
  the stream and the workload will slow each other down.
- **Memory.** Xvfb, a window manager and a browser add several hundred MB.
- **One desktop per sandbox**, with one size and frame rate. The size is
  fixed at start; the desktop does not follow the viewer's window.
- **No audio by default.** Audio needs PulseAudio in the image and a voxl
  built with it.
- **TCP.** The stream is a WebSocket inside the agent's tunnel. On links that
  lose packets it stalls where a UDP protocol would skip ahead. The bitrate
  ceiling defaults to 8 Mbit/s.
- **Browsers.** WebCodecs is required: Chromium 94+, Firefox 130+, Safari
  16.4+, on HTTPS or localhost.
- **No state across restarts.** Stopping the desktop, or the agent exiting,
  ends every program on it.
- **Cross-site embedding** of the stream is blocked by the cookie's
  `SameSite` policy.

## Testing

`go test ./internal/desktop/... ./internal/agent/... ./internal/relay/...`
covers the manager, the agent's routes and the relay with stand-ins for voxl
and Xvfb.

A test against the real programs is opt-in. It needs `voxl` and `Xvfb` on
`PATH` (and checks pointer input when `xdotool` is installed):

```sh
FARSTAR_DESKTOP_INTEGRATION=1 go test ./internal/agent -run RealVoxl -v
```
