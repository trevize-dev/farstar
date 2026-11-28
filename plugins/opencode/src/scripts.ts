// Shell scripts that run inside the sandbox, ported verbatim from the Go CLI (internal/cli/opencode_sandbox.go and
// opencode_repo.go) so that a session the plugin starts looks exactly like one `farstar opencode` starts: the same
// refs in the checkout, the same opencode install directory, the same supervised process. `farstar sessions`,
// `farstar attach` and `farstar pull` then work on it. Keep them in step with the Go versions.

/** The opencode release installed in sandboxes, as in the CLI. */
export const OPENCODE_VERSION = '2.4.1'

/** SHA-256 of the release archives of OPENCODE_VERSION, from the release's SHA256SUMS. */
export const OPENCODE_SHA256: { readonly [asset: string]: string } = {
  'opencode-linux-x64.tar.gz':
    '9ddd18e3faf64eaeccf6a0fcbc96a5c7a14520ae5fd5b61e5be51d894f478b47',
  'opencode-linux-x64-musl.tar.gz':
    '3d8d0ba66d33e1631ebe61b5539cd2ef971a724ff68eb286554093bf55ba5c9f',
  'opencode-linux-arm64.tar.gz':
    'cb28cf94541aeb62a4b2ea5997a99b5dd6bae595a772f36fbe279299f2032a4f',
  'opencode-linux-arm64-musl.tar.gz':
    '814d92dc6ce172a382090797df7072b7fe0f2840f2440838228196789c0e352f',
}

export const OPENCODE_RELEASE_URL =
  'https://github.com/anomalyco/opencode/releases/download'
/**
 * Hosts a sandbox must reach to download the release archive itself: GitHub and where it redirects release assets.
 * The archive is checked against OPENCODE_SHA256, so the hosts are trusted for nothing. Without them the archive is
 * uploaded from the user's computer, which takes minutes instead of seconds.
 */
export const OPENCODE_RELEASE_HOSTS: readonly string[] = [
  'github.com',
  'release-assets.githubusercontent.com',
  'objects.githubusercontent.com',
]

/** opencode's own default port, and the CLI's. */
export const OPENCODE_PORT = 4096
/** The fixed HTTP Basic user of an opencode server. */
export const OPENCODE_USER = 'opencode'
/** Name of opencode's server among the agent's supervised processes (`opencodeProcess` in the CLI). */
export const OPENCODE_PROCESS = 'opencode'
/** Session.tool of opencode sessions. */
export const TOOL_OPENCODE = 'opencode'

/** Exit code of installOpencodeScript when the sandbox could not download the archive. */
export const SCRIPT_EXIT_NO_DOWNLOAD = 3

export const SANDBOX_REF_BASE = 'refs/farstar/base'
export const SANDBOX_REF_WIP = 'refs/farstar/wip'
export const SANDBOX_REF_OUT = 'refs/farstar/out'

export const probeScript = `
echo "home=\${HOME:-/root}"
echo "data=\${XDG_DATA_HOME:-\${HOME:-/root}/.local/share}"
echo "os=$(uname -s)"
echo "arch=$(uname -m)"
if (ldd --version 2>&1 || true) | grep -qi musl || ls /lib/ld-musl-* >/dev/null 2>&1; then echo "libc=musl"; fi
`

export const ensureToolsScript = `
have() { command -v "$1" >/dev/null 2>&1; }
if have git && have tar && { have curl || have wget; }; then exit 0; fi
SUDO=""
if [ "$(id -u)" != 0 ]; then SUDO="sudo -n"; fi
if have apt-get; then
  $SUDO apt-get update -qq >/dev/null 2>&1
  $SUDO env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends git curl tar gzip ca-certificates >/dev/null 2>&1
elif have apk; then
  $SUDO apk add --no-cache git curl tar gzip ca-certificates libstdc++ libgcc >/dev/null 2>&1
elif have dnf; then
  $SUDO dnf install -y git curl tar gzip ca-certificates >/dev/null 2>&1
elif have microdnf; then
  $SUDO microdnf install -y git curl tar gzip ca-certificates >/dev/null 2>&1
elif have yum; then
  $SUDO yum install -y git curl tar gzip ca-certificates >/dev/null 2>&1
fi
have git || { echo "git is not installed in the sandbox and could not be installed" >&2; exit 7; }
have tar || { echo "tar is not installed in the sandbox and could not be installed" >&2; exit 7; }
`

export const prepareDirScript = `
d=$1
if [ -e "$d/.git" ]; then echo "state=repo"; exit 0; fi
if [ -d "$d" ] && [ -n "$(ls -A "$d" 2>/dev/null)" ]; then echo "state=occupied"; exit 0; fi
if ! mkdir -p "$d" 2>/dev/null; then
  sudo -n mkdir -p "$d" 2>/dev/null && sudo -n chown "$(id -u):$(id -g)" "$d" 2>/dev/null || { echo "state=denied"; exit 0; }
fi
[ -w "$d" ] || { echo "state=denied"; exit 0; }
echo "state=created"
`

/** $1 directory, $2 bundle, $3 branch, $4 temporary ref namespace, $5 "wip", $6 and $7 the committer identity. */
export const importScript = `
set -eu
cd "$1"
git init -q .
git config user.name "$6"
git config user.email "$7"
git fetch -q --no-tags "$2" "$4*:refs/farstar/*"
git checkout -q -b "$3" ${SANDBOX_REF_BASE}
if [ "$5" = wip ]; then
  git read-tree -u -m HEAD ${SANDBOX_REF_WIP}
  git reset -q
fi
rm -f "$2"
`

/** $1 directory, $2 commit. */
export const adoptScript = `
cd "$1" || exit 1
if git rev-parse -q --verify ${SANDBOX_REF_BASE}'^{commit}' >/dev/null 2>&1; then echo "state=known"; exit 0; fi
if git cat-file -e "$2^{commit}" 2>/dev/null; then
  git update-ref ${SANDBOX_REF_BASE} "$2" && echo "state=adopted"
  exit 0
fi
echo "state=foreign"
`

/** $1 directory, $2 commit message, $3 and $4 the committer identity. */
export const collectScript = `
set -eu
cd "$1"
base=$(git rev-parse -q --verify '${SANDBOX_REF_BASE}^{commit}')
wiptree=$(git rev-parse -q --verify '${SANDBOX_REF_WIP}^{tree}' 2>/dev/null || true)
head=$(git rev-parse -q --verify 'HEAD^{commit}')
committed=0
git add -A
tree=$(git write-tree)
if [ "$tree" != "$(git rev-parse 'HEAD^{tree}')" ]; then
  if [ "$head" = "$base" ] && [ "$tree" = "$wiptree" ]; then
    git reset -q
  else
    if ! git var GIT_AUTHOR_IDENT >/dev/null 2>&1 || ! git var GIT_COMMITTER_IDENT >/dev/null 2>&1; then
      export GIT_AUTHOR_NAME="$3" GIT_AUTHOR_EMAIL="$4" GIT_COMMITTER_NAME="$3" GIT_COMMITTER_EMAIL="$4"
    fi
    git -c commit.gpgsign=false commit -q --no-verify -m "$2"
    committed=1
    head=$(git rev-parse HEAD)
  fi
fi
echo "base=$base"
echo "head=$head"
echo "count=$(git rev-list --count "$base..$head")"
echo "committed=$committed"
echo "branch=$(git symbolic-ref -q --short HEAD || true)"
`

/** $1 directory, $2 bundle, $3 "full" to include all history. */
export const bundleOutScript = `
set -eu
cd "$1"
git update-ref ${SANDBOX_REF_OUT} HEAD
mkdir -p "$(dirname "$2")"
if [ "$3" = full ]; then
  git bundle create "$2" ${SANDBOX_REF_OUT} >/dev/null
else
  git bundle create "$2" ${SANDBOX_REF_OUT} ^${SANDBOX_REF_BASE} >/dev/null
fi
`

/** $1 version, $2 install directory. */
export const findOpencodeScript = `
for c in "$(command -v opencode 2>/dev/null || true)" "$2/opencode"; do
  [ -n "$c" ] && [ -x "$c" ] || continue
  v=$("$c" --version 2>/dev/null | head -n 1 | tr -d '\\r')
  v=\${v##* }
  v=\${v#v}
  if [ "$v" = "$1" ]; then echo "$c"; exit 0; fi
done
exit 1
`

/** $1 version, $2 archive name, $3 SHA-256, $4 install directory, $5 archive path, $6 release URL. */
export const installOpencodeScript = `
set -eu
[ "$(uname -s)" = Linux ] || { echo "opencode can only be installed in a Linux sandbox, this one runs $(uname -s)" >&2; exit 8; }
mkdir -p "$4" "$(dirname "$5")"
if [ ! -s "$5" ]; then
  url="$6/v$1/$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 --connect-timeout 20 -o "$5.part" "$url" || { rm -f "$5.part"; exit 3; }
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$5.part" "$url" || { rm -f "$5.part"; exit 3; }
  else
    exit 3
  fi
  mv "$5.part" "$5"
fi
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$5" | cut -d' ' -f1)
elif command -v shasum >/dev/null 2>&1; then
  got=$(shasum -a 256 "$5" | cut -d' ' -f1)
else
  echo "neither sha256sum nor shasum is installed, so the download cannot be verified" >&2; exit 5
fi
if [ "$got" != "$3" ]; then
  rm -f "$5"
  echo "checksum mismatch for $2: got $got, want $3" >&2; exit 4
fi
tar -xzf "$5" -C "$4" opencode
chmod 755 "$4/opencode"
rm -f "$5"
"$4/opencode" --version >/dev/null
echo "$4/opencode"
`

/** Parses the `key=value` lines the scripts print. */
export function keyValueLines(text: string): { [key: string]: string } {
  const out: { [key: string]: string } = {}
  for (const raw of text.split('\n')) {
    const line = raw.trim()
    const eq = line.indexOf('=')
    if (eq > 0) out[line.slice(0, eq)] = line.slice(eq + 1)
  }
  return out
}

/** The release archive for a sandbox, or undefined for an architecture opencode has no build for. */
export function opencodeAsset(arch: string, musl: boolean): string | undefined {
  const name =
    arch === 'x86_64' || arch === 'amd64'
      ? 'x64'
      : arch === 'aarch64' || arch === 'arm64'
        ? 'arm64'
        : undefined
  if (name === undefined) return undefined
  return `opencode-linux-${name}${musl ? '-musl' : ''}.tar.gz`
}

/**
 * $1 directory. What the sandbox changed since the repository arrived, without touching its index or working tree:
 * commits on top of the base, and `git diff --stat` of the whole working tree (untracked files included, through a
 * private copy of the index) against what was sent: the base commit plus the user's uncommitted work
 * (`refs/farstar/wip`).
 */
export const changesScript = `
cd "$1" || exit 1
base=$(git rev-parse -q --verify '${SANDBOX_REF_BASE}^{commit}') || { echo "commits=?"; exit 0; }
sent=$(git rev-parse -q --verify '${SANDBOX_REF_WIP}^{commit}' 2>/dev/null || echo "$base")
echo "commits=$(git rev-list --count "$base..HEAD" 2>/dev/null || echo 0)"
tmp=$(mktemp "\${TMPDIR:-/tmp}/farstar-index.XXXXXX") || exit 1
trap 'rm -f "$tmp"' EXIT
cp "$(git rev-parse --git-path index)" "$tmp" 2>/dev/null || :
echo "--stat--"
GIT_INDEX_FILE="$tmp" git add -A >/dev/null 2>&1
GIT_INDEX_FILE="$tmp" git -c core.quotepath=off diff --cached --stat=100 "$sent" 2>/dev/null | tail -n 41
`

/** Parses the output of changesScript into one short summary for the user and the agent. */
export function changesSummary(text: string): string {
  const stat: string[] = []
  const untracked: string[] = []
  let commits = ''
  let section: 'head' | 'stat' | 'untracked' = 'head'
  for (const raw of text.split('\n')) {
    const line = raw.replace(/\s+$/, '')
    if (line === '--stat--') section = 'stat'
    else if (line === '--untracked--') section = 'untracked'
    else if (section === 'head' && line.startsWith('commits=')) commits = line.slice('commits='.length)
    else if (section === 'stat' && line.trim()) stat.push(line.trim())
    else if (section === 'untracked' && line.trim()) untracked.push(line.trim())
  }
  if (commits === '?') return 'The sandbox checkout has no Farstar base ref, so its changes cannot be listed.'
  const parts: string[] = []
  const n = Number.parseInt(commits, 10) || 0
  if (n > 0) parts.push(`${n} new commit(s).`)
  if (stat.length > 0) parts.push(`Changed files (against what was sent):\n${stat.join('\n')}`)
  if (untracked.length > 0) parts.push(`New untracked files:\n${untracked.join('\n')}`)
  return parts.length > 0 ? parts.join('\n') : 'No changes in the sandbox checkout.'
}
