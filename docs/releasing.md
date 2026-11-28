# Releasing

A release is a GitHub release of `trevize-dev/farstar` whose assets are what
[`scripts/install.sh`](../scripts/install.sh) (served at
`https://farstar.sh/install`) downloads. No release exists yet; this is the
layout the installer expects.

## Assets

Every release has these files, all at the top level of the release:

| File | Contents |
|---|---|
| `farstar_linux_amd64.tar.gz` | The CLI and server for Linux on x86-64, plus both agents |
| `farstar_linux_arm64.tar.gz` | The same for Linux on ARM64 |
| `farstar_darwin_amd64.tar.gz` | The same for macOS on Intel |
| `farstar_darwin_arm64.tar.gz` | The same for macOS on Apple silicon |
| `SHA256SUMS` | One `sha256sum` line per tarball: `<hex>  <file name>` |

Each tarball holds one directory named like the file without `.tar.gz`:

```
farstar_linux_amd64/
  bin/farstar
  share/farstar/agents/farstar-agent-linux-amd64
  share/farstar/agents/farstar-agent-linux-amd64.gz
  share/farstar/agents/farstar-agent-linux-arm64
  share/farstar/agents/farstar-agent-linux-arm64.gz
  LICENSE
  README.md
```

Both agents are in every tarball, macOS ones included: the control plane
uploads the agent into sandboxes, which are Linux on either architecture
whatever machine the server runs on. The installer copies `bin/farstar` to
`~/.local/bin` (or `/usr/local/bin` with `--system`) and the agents to
`~/.local/share/farstar/agents` (or `/usr/local/share/farstar/agents`). That is
the layout `farstar local` looks for: `../share/farstar/agents` next to the
executable (see `FindAgents` in `internal/local/agents.go`).

## Building

```
scripts/build-release.sh v0.1.0 dist
```

builds all four tarballs and `SHA256SUMS` into `dist/` with `CGO_ENABLED=0`,
`-trimpath` and the version stamped into both binaries (`farstar version`).
Set `PLATFORMS="linux/arm64"` to build a subset.

## Where the installer downloads from

| Setting | URL used |
|---|---|
| default | `https://github.com/trevize-dev/farstar/releases/latest/download/<file>` |
| `--version v0.1.0` or `FARSTAR_VERSION=v0.1.0` | `https://github.com/trevize-dev/farstar/releases/download/v0.1.0/<file>` |
| `FARSTAR_INSTALL_BASE_URL=https://mirror.example.com/farstar/v0.1.0` | `https://mirror.example.com/farstar/v0.1.0/<file>` |

The installer always fetches `SHA256SUMS` from the same place as the tarball
and refuses a tarball whose checksum does not match. That protects against a
corrupted or truncated download and a tampered mirror that is not also
serving a tampered `SHA256SUMS`; it is not a signature. Signing the checksum
file (for example with minisign or Sigstore) is future work.

## Testing the installer without a release

```
scripts/build-release.sh dev /tmp/farstar-dist
python3 -m http.server -d /tmp/farstar-dist 8000 &
FARSTAR_INSTALL_BASE_URL=http://127.0.0.1:8000 sh scripts/install.sh
```

## Checklist

1. `go build ./... && go vet ./... && go test -race ./...`
2. `scripts/build-release.sh vX.Y.Z dist`
3. Create the GitHub release `vX.Y.Z` and upload everything in `dist/`.
4. Check `curl -fsSL https://farstar.sh/install | sh` on a clean Linux and
   macOS machine, and `--serve` on a clean Linux VM.
