package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"farstar.sh/farstar/internal/agentapi"
)

// opencodeVersion is the opencode release installed in sandboxes. Everything
// that depends on opencode's command line or HTTP API was written against
// this version: "opencode serve --hostname --port", the OPENCODE_PASSWORD
// variable, "opencode --server URL" and GET /api/info.
//
// When changing it, replace opencodeSHA256 with the SHA256SUMS of the new
// release and check those four things still hold.
const opencodeVersion = "2.4.1"

// opencodeSHA256 holds the checksums of the release archives of
// opencodeVersion, from the release's SHA256SUMS file.
var opencodeSHA256 = map[string]string{
	"opencode-linux-x64.tar.gz":        "9ddd18e3faf64eaeccf6a0fcbc96a5c7a14520ae5fd5b61e5be51d894f478b47",
	"opencode-linux-x64-musl.tar.gz":   "3d8d0ba66d33e1631ebe61b5539cd2ef971a724ff68eb286554093bf55ba5c9f",
	"opencode-linux-arm64.tar.gz":      "cb28cf94541aeb62a4b2ea5997a99b5dd6bae595a772f36fbe279299f2032a4f",
	"opencode-linux-arm64-musl.tar.gz": "814d92dc6ce172a382090797df7072b7fe0f2840f2440838228196789c0e352f",
}

// opencodeReleaseURL is where release archives are downloaded from, by the
// sandbox or, when it cannot reach the host, by this machine. Tests replace
// it.
var opencodeReleaseURL = "https://github.com/anomalyco/opencode/releases/download"

const (
	// opencodeDefaultImage has git, curl, tar and CA certificates, which is
	// all the setup needs.
	opencodeDefaultImage = "buildpack-deps:stable-scm"
	// opencodeDefaultPort is the port opencode's server listens on inside
	// the sandbox. It is opencode's own default.
	opencodeDefaultPort = 4096
	// opencodeUser is the fixed HTTP Basic user name of an opencode server.
	opencodeUser = "opencode"
)

// Exit codes of the sandbox scripts that the client reacts to.
const (
	scriptExitNoDownload = 3
	scriptExitNotLinux   = 8
)

// scriptError is a sandbox script that ran and failed.
type scriptError struct {
	code   int
	stdout string
	stderr string
}

func (e *scriptError) Error() string {
	msg := lastLines(e.stderr, 4)
	if msg == "" {
		msg = lastLines(e.stdout, 4)
	}
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", e.code)
	}
	return msg
}

// sandboxScript runs a POSIX shell script in the sandbox with args as its
// positional parameters and returns its standard output. Arguments are never
// spliced into the script text, so they need no quoting.
func (s *session) sandboxScript(ctx context.Context, script string, env map[string]string, args ...string) (string, error) {
	client, err := s.client(ctx)
	if err != nil {
		return "", err
	}
	cmd := append([]string{"sh", "-c", script, "farstar"}, args...)
	res, err := client.Exec(ctx, agentapi.ExecRequest{Cmd: cmd, Env: env, TimeoutSeconds: 900})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return string(res.Stdout), &scriptError{code: res.ExitCode, stdout: string(res.Stdout), stderr: string(res.Stderr)}
	}
	return string(res.Stdout), nil
}

func scriptExit(err error) int {
	var se *scriptError
	if errors.As(err, &se) {
		return se.code
	}
	return 0
}

// sandboxFacts describes the inside of a sandbox.
type sandboxFacts struct {
	home    string
	dataDir string // where opencode keeps its data
	os      string // uname -s
	arch    string // uname -m
	musl    bool
}

const probeScript = `
echo "home=${HOME:-/root}"
echo "data=${XDG_DATA_HOME:-${HOME:-/root}/.local/share}"
echo "os=$(uname -s)"
echo "arch=$(uname -m)"
if (ldd --version 2>&1 || true) | grep -qi musl || ls /lib/ld-musl-* >/dev/null 2>&1; then echo "libc=musl"; fi
`

func (s *session) probeSandbox(ctx context.Context) (sandboxFacts, error) {
	out, err := s.sandboxScript(ctx, probeScript, nil)
	if err != nil {
		return sandboxFacts{}, fmt.Errorf("cannot run commands in sandbox %s (the image needs /bin/sh): %w", s.id(), err)
	}
	kv := keyValueLines(out)
	f := sandboxFacts{home: kv["home"], dataDir: kv["data"], os: kv["os"], arch: kv["arch"], musl: kv["libc"] == "musl"}
	if !cleanAbsPath(f.home) {
		return sandboxFacts{}, failf("failed_precondition", "sandbox %s reports no usable home directory", s.id())
	}
	// The data directory decides where credentials are uploaded; it comes
	// from the sandbox, so only a plain absolute path is used.
	if !cleanAbsPath(f.dataDir) {
		return sandboxFacts{}, failf("failed_precondition", "sandbox %s reports an unusable data directory %q", s.id(), truncate(f.dataDir, 80))
	}
	return f, nil
}

// cleanAbsPath reports whether p is an absolute, clean path (no "..", no
// "." or doubled slashes) without control characters.
func cleanAbsPath(p string) bool {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return false
		}
	}
	return true
}

// ensureToolsScript makes sure git is present, and installs curl, tar and CA
// certificates alongside when a package manager has to run anyway.
const ensureToolsScript = `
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

func (s *session) ensureTools(ctx context.Context) error {
	if _, err := s.sandboxScript(ctx, ensureToolsScript, nil); err != nil {
		return &cliError{
			code: "failed_precondition",
			msg:  fmt.Sprintf("sandbox %s: %v", s.id(), err),
			hint: "use an image that has git, tar and curl, such as " + opencodeDefaultImage + " (see docs/opencode.md)",
			exit: exitError,
		}
	}
	return nil
}

// prepareDirScript reports the state of the checkout directory and creates
// it when missing. Outside the home directory that can need root.
const prepareDirScript = `
d=$1
if [ -e "$d/.git" ]; then echo "state=repo"; exit 0; fi
if [ -d "$d" ] && [ -n "$(ls -A "$d" 2>/dev/null)" ]; then echo "state=occupied"; exit 0; fi
if ! mkdir -p "$d" 2>/dev/null; then
  sudo -n mkdir -p "$d" 2>/dev/null && sudo -n chown "$(id -u):$(id -g)" "$d" 2>/dev/null || { echo "state=denied"; exit 0; }
fi
[ -w "$d" ] || { echo "state=denied"; exit 0; }
echo "state=created"
`

// importScript turns an uploaded bundle into a checkout. $1 directory,
// $2 bundle, $3 branch, $4 temporary ref namespace, $5 "wip" when the bundle
// carries uncommitted changes, $6 and $7 the committer identity.
const importScript = `
set -eu
cd "$1"
git init -q .
git config user.name "$6"
git config user.email "$7"
git fetch -q --no-tags "$2" "$4*:refs/farstar/*"
git checkout -q -b "$3" ` + sandboxRefBase + `
if [ "$5" = wip ]; then
  git read-tree -u -m HEAD ` + sandboxRefWIP + `
  git reset -q
fi
rm -f "$2"
`

// adoptScript marks an existing checkout that farstar did not create as
// based on the local HEAD, when it holds that commit. $1 directory, $2 commit.
const adoptScript = `
cd "$1" || exit 1
if git rev-parse -q --verify ` + sandboxRefBase + `'^{commit}' >/dev/null 2>&1; then echo "state=known"; exit 0; fi
if git cat-file -e "$2^{commit}" 2>/dev/null; then
  git update-ref ` + sandboxRefBase + ` "$2" && echo "state=adopted"
  exit 0
fi
echo "state=foreign"
`

// collectScript commits whatever is uncommitted in the sandbox checkout and
// reports what there is to bring back. $1 directory, $2 commit message, $3
// and $4 the committer identity to use when the checkout has none (one that
// farstar did not create). Commit signing is turned off for this commit:
// the sandbox has no signing key, and a configured gpgsign would fail it.
//
// The uploaded uncommitted changes alone are not new work: when nothing was
// committed and the working tree is exactly what was uploaded, nothing is
// committed here either.
const collectScript = `
set -eu
cd "$1"
base=$(git rev-parse -q --verify '` + sandboxRefBase + `^{commit}')
wiptree=$(git rev-parse -q --verify '` + sandboxRefWIP + `^{tree}' 2>/dev/null || true)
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

// bundleOutScript writes the bundle that goes back. $1 directory, $2 bundle,
// $3 "full" to include all history instead of only what is new since the
// upload.
const bundleOutScript = `
set -eu
cd "$1"
git update-ref ` + sandboxRefOut + ` HEAD
mkdir -p "$(dirname "$2")"
if [ "$3" = full ]; then
  git bundle create "$2" ` + sandboxRefOut + ` >/dev/null
else
  git bundle create "$2" ` + sandboxRefOut + ` ^` + sandboxRefBase + ` >/dev/null
fi
`

// findOpencodeScript prints the path of an opencode at the wanted version:
// the one on PATH, else the one farstar installed. $1 version, $2 install
// directory.
const findOpencodeScript = `
for c in "$(command -v opencode 2>/dev/null || true)" "$2/opencode"; do
  [ -n "$c" ] && [ -x "$c" ] || continue
  v=$("$c" --version 2>/dev/null | head -n 1 | tr -d '\r')
  v=${v##* }
  v=${v#v}
  if [ "$v" = "$1" ]; then echo "$c"; exit 0; fi
done
exit 1
`

// installOpencodeScript installs a release archive. $1 version, $2 archive
// name, $3 SHA-256, $4 install directory, $5 archive path, $6 release URL.
// The archive is downloaded unless it was already uploaded to $5; exit code
// 3 means the sandbox could not download it.
const installOpencodeScript = `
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

// opencodeAsset names the release archive for a sandbox.
func opencodeAsset(f sandboxFacts) (string, error) {
	var arch string
	switch f.arch {
	case "x86_64", "amd64":
		arch = "x64"
	case "aarch64", "arm64":
		arch = "arm64"
	default:
		return "", failf("failed_precondition", "opencode has no build for the sandbox's architecture %q", f.arch)
	}
	name := "opencode-linux-" + arch
	if f.musl {
		name += "-musl"
	}
	return name + ".tar.gz", nil
}

// ensureOpencode returns the path of opencode at opencodeVersion inside the
// sandbox, installing it when it is missing. With upload set, or when the
// sandbox cannot download the release itself, the archive is downloaded on
// this machine and uploaded.
func (s *session) ensureOpencode(ctx context.Context, f sandboxFacts, upload bool, say func(string, ...any)) (bin string, installed bool, err error) {
	installDir := path.Join(f.home, ".farstar", "opencode", opencodeVersion)
	if out, err := s.sandboxScript(ctx, findOpencodeScript, nil, opencodeVersion, installDir); err == nil {
		if p := strings.TrimSpace(out); p != "" {
			return p, false, nil
		}
	} else if scriptExit(err) == 0 {
		return "", false, err
	}

	if f.os != "Linux" {
		return "", false, failf("failed_precondition", "opencode %s is not installed in sandbox %s, and it can only be installed in a Linux sandbox (this one runs %s)", opencodeVersion, s.id(), f.os)
	}
	asset, err := opencodeAsset(f)
	if err != nil {
		return "", false, err
	}
	sum := opencodeSHA256[asset]
	archive := path.Join(f.home, ".farstar", "opencode", asset)
	install := func() (string, error) {
		out, err := s.sandboxScript(ctx, installOpencodeScript, nil, opencodeVersion, asset, sum, installDir, archive, opencodeReleaseURL)
		return strings.TrimSpace(out), err
	}

	if !upload {
		say("Installing opencode %s in the sandbox...", opencodeVersion)
		bin, err = install()
		if err == nil {
			return bin, true, nil
		}
		if scriptExit(err) != scriptExitNoDownload {
			return "", false, fmt.Errorf("installing opencode in the sandbox: %w", err)
		}
		say("The sandbox cannot download opencode; downloading it here and uploading it instead...")
	} else {
		say("Downloading opencode %s here and uploading it to the sandbox...", opencodeVersion)
	}
	local, err := s.a.cachedOpencodeArchive(ctx, asset, sum)
	if err != nil {
		return "", false, err
	}
	file, err := os.Open(local)
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	client, err := s.client(ctx)
	if err != nil {
		return "", false, err
	}
	if err := client.WriteFile(ctx, archive, file, 0o600); err != nil {
		return "", false, fmt.Errorf("uploading opencode to the sandbox: %w", err)
	}
	if bin, err = install(); err != nil {
		return "", false, fmt.Errorf("installing opencode in the sandbox: %w", err)
	}
	return bin, true, nil
}

// cachedOpencodeArchive returns a local copy of a release archive, verified
// against its checksum, downloading it into the user cache directory when it
// is not there yet.
func (a *app) cachedOpencodeArchive(ctx context.Context, asset, sum string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "farstar", "opencode", opencodeVersion)
	target := filepath.Join(dir, asset)
	if got, err := fileSHA256(target); err == nil && got == sum {
		return target, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	url := opencodeReleaseURL + "/v" + opencodeVersion + "/" + asset
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return "", fmt.Errorf("checksum mismatch for %s: got %s, want %s", asset, got, sum)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return "", err
	}
	return target, nil
}

func fileSHA256(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// startServerScript starts opencode's server in the background, detached
// from the request that started it: detached from the terminal session where
// setsid exists, immune to hangups, and with no pipe back to the caller. $1
// directory, $2 opencode, $3 port, $4 state directory. The password arrives
// in the environment, never on the command line.
//
// "farstar opencode" now runs its server under the agent's supervisor (see
// ensureServer); the script is kept for callers that start a server
// themselves.
const startServerScript = `
set -eu
mkdir -p "$4"
cd "$1"
if command -v setsid >/dev/null 2>&1; then
  nohup setsid "$2" serve --hostname 127.0.0.1 --port "$3" >"$4/serve.log" 2>&1 </dev/null &
else
  nohup "$2" serve --hostname 127.0.0.1 --port "$3" >"$4/serve.log" 2>&1 </dev/null &
fi
echo $! >"$4/serve.pid"
`

// serverAliveScript exits 0 while the started server process exists. $1
// state directory.
const serverAliveScript = `
pid=$(cat "$1/serve.pid" 2>/dev/null) || exit 1
kill -0 "$pid" 2>/dev/null
`

// serverLogScript prints the end of the server's log. $1 state directory.
const serverLogScript = `tail -n 15 "$1/serve.log" 2>/dev/null || true`
