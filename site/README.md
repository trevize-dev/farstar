# farstar.sh

The static site for [farstar.sh](https://farstar.sh). It does two jobs:

1. Serves the landing page at `/`.
2. Makes `farstar.sh/farstar` work as a Go import path that points at
   `github.com/trevize-dev/farstar`.

There is no build step. Everything is hand-written HTML and CSS, with no
JavaScript, no external fonts, no CDN and no tracking.

## Files

| File | Purpose |
|---|---|
| `index.html`, `styles.css` | Landing page |
| `farstar/index.html` | Go import page: `go-import` and `go-source` meta tags, and a redirect to the repository for people |
| `404.html` | Not-found page. Also carries the Go meta tags as a fallback (see below) |
| `_redirects` | Rewrite rule for the Go import path (Cloudflare Pages format) |
| `_headers` | Security and cache headers (Cloudflare Pages format): HSTS for a year including subdomains (every `farstar.sh` host is HTTPS-only), a Permissions-Policy that turns off camera, microphone, location and the like (the bridge keeps fullscreen and clipboard writes), and the Content-Security-Policy |
| `serve.json` | The same rewrite for local preview with `serve` |
| `favicon.svg`, `og.svg`, `og.png` | Icon and social card. `og.png` is rendered from `og.svg` |
| `robots.txt` | Allows all crawlers |
| `bridge/` | Proof of concept: a cinematic, playable flight through Farstar from the cockpit of the Far Star, driven from its command line: a cold open and title, exterior chase and fly-past shots, an asteroid gauntlet you steer through, a dogfight, a credits roll. Real-time 3D space with WebGPU (`space.js` camera, shots, flights and jumps; `fx.js` particles and canopy damage; `shaders.js`; `gpu.js`), a Canvas 2D fallback (`flat.js`, `?canvas2d`). Art generated with an image model (`art/space/`, `art/cine/`, prompts in each `SOURCES.md`; raw files in `/design/bridge`). Voices are pre-rendered with OpenAI TTS from `voice/lines.json`, one voice per character (`tools/voice.mjs`); the score and effects are synthesised with Web Audio (`audio.js`). `?awake` skips the intro, `?debug` exposes `window.__bridge`. It is the one page with scripts; `_headers` gives `/bridge/*` its own Content-Security-Policy |

## Preview locally

```sh
cd site
bunx serve -l 4319 .
```

Then open <http://localhost:4319/>. `serve` reads `serve.json`, so the Go
import rewrite works locally too. `python3 -m http.server` also serves the
pages, but it has no rewrites, so sub-paths of `/farstar/` return its own 404.

## Hosting

The site is meant for a static host that publishes this directory as it is,
with no build command. It is written for Cloudflare Pages: `_redirects` and
`_headers` are picked up automatically, and `404.html` is served for unknown
paths. Set the output directory to `site` and leave the build command empty.

Nothing here deploys the site. That is set up separately.

## The Go import path

The Go module path is `farstar.sh/farstar` and the code lives at
<https://github.com/trevize-dev/farstar>. When someone runs `go get`, Go
requests `https://farstar.sh/farstar?go-get=1`, and for packages inside the
module it requests the full path, such as
`https://farstar.sh/farstar/cmd/farstar?go-get=1`. Every one of those
responses must contain:

```html
<meta name="go-import" content="farstar.sh/farstar git https://github.com/trevize-dev/farstar">
```

A static host cannot vary a response on the query string, so the same page is
served to Go and to people. `farstar/index.html` carries the meta tags and a
`<meta http-equiv="refresh">` that sends a browser to the repository.

### The rewrite rule

The host must serve `farstar/index.html`, with status 200, for `/farstar/`
and for every path below it. On Cloudflare Pages that is the one line in
`_redirects`:

```
/farstar/*  /farstar/  200
```

The same rule on other hosts:

| Host | Rule |
|---|---|
| Netlify | `/farstar/*  /farstar/index.html  200` in `_redirects` |
| Vercel | `{ "rewrites": [{ "source": "/farstar/:path*", "destination": "/farstar/index.html" }] }` in `vercel.json` |
| nginx | `location /farstar/ { try_files /farstar/index.html =404; }` |
| Caddy | `rewrite /farstar/* /farstar/index.html` |

A redirect from `/farstar` to `/farstar/` is fine. Go follows redirects.

**Fallback.** Go reads the meta tags from the response body whatever the
status code is, so `404.html` carries them too. On a host with no rewrite
support, a sub-path request gets the 404 page and `go get` still resolves.
Treat that as a safety net and keep the rewrite, so that people who open a
sub-path in a browser are sent to the repository instead of a 404.

If the default branch of the repository is ever renamed, update the
`go-source` tag in `farstar/index.html` and `404.html`. It links to
`tree/main` and `blob/main`.

### Check it locally

```sh
bunx serve -l 4319 . &
curl -sL 'http://localhost:4319/farstar?go-get=1' | grep go-import
curl -sL 'http://localhost:4319/farstar/cmd/farstar?go-get=1' | grep go-import
```

Both must print the `go-import` tag.

### Check it once deployed

First the raw responses:

```sh
curl -sL 'https://farstar.sh/farstar?go-get=1' | grep -E 'go-(import|source)'
curl -sL 'https://farstar.sh/farstar/cmd/farstar?go-get=1' | grep -E 'go-(import|source)'
```

Then with Go itself, in an empty directory. `GOPROXY=direct` makes Go fetch
the meta tags from farstar.sh instead of asking the module proxy, and
`GOFLAGS=-mod=mod` keeps it away from any vendor directory:

```sh
mkdir /tmp/farstar-check && cd /tmp/farstar-check
go mod init example.com/check
GOPROXY=direct GONOSUMDB=farstar.sh GOFLAGS=-mod=mod go get -x farstar.sh/farstar@main
```

The `-x` output should show a request to `https://farstar.sh/farstar?go-get=1`
followed by a `git` fetch of `https://github.com/trevize-dev/farstar`. Check a
sub-package the same way:

```sh
GOPROXY=direct GONOSUMDB=farstar.sh go list -m farstar.sh/farstar@main
GOPROXY=direct GONOSUMDB=farstar.sh go get farstar.sh/farstar/cmd/farstar@main
```

Use `@main` until there is a tagged release. This only works while the
repository is public, or with git credentials for it.

## Regenerating the social card

`og.png` is a 1200×630 render of `og.svg`. With Chrome installed:

```sh
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --headless=new \
  --hide-scrollbars --window-size=1200,630 \
  --screenshot=og.png "file://$PWD/og.svg"
```

## Editing notes

- The quickstart on the landing page is marked illustrative, because the CLI
  is not released. Update the commands and remove the flag when it is.
- `_headers` sets a Content-Security-Policy with `style-src 'self'` and no
  `script-src`. Inline `style` attributes, `<style>` blocks and scripts will
  be blocked, so keep styles in `styles.css`.
- Colours are custom properties at the top of `styles.css`, with a light and a
  dark set chosen by `prefers-color-scheme`.
