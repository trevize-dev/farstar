package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// t3Version is the T3 Code release installed in sandboxes. Everything that
// depends on T3 Code's command line or HTTP API was written against this
// version:
//
//   - "t3 serve --host --port --base-dir --no-browser";
//   - "t3 project add --base-dir --title PATH";
//   - "t3 auth pairing create --base-dir --base-url --ttl --label --json",
//     printing {"credential", "expiresAt", "pairUrl"};
//   - GET /.well-known/t3/environment, unauthenticated, answering
//     {"environmentId", "serverVersion", ...};
//   - "t3 --version" printing "t3 vX.Y.Z";
//   - the release archive layout: one top-level directory holding "t3",
//     unpacked into $T3CODE_HOME/runtime/versions/<version> like T3 Code's
//     own install.sh does.
//
// When changing it, replace t3SHA256 with the new release's SHA256SUMS and
// check those things still hold.
const t3Version = "0.1.13"

// t3SHA256 holds the checksums of the Linux release archives of t3Version,
// from the release's SHA256SUMS file.
var t3SHA256 = map[string]string{
	"t3-0.1.13-linux-x64.tar.gz":   "64e0f8446d3f618b157d4e5a0a6808ab3c8bf1a1b3e44eab3100e554be05e5d7",
	"t3-0.1.13-linux-arm64.tar.gz": "c553c17db07030d032808989427db5022bf04027ebcec2218c69fb1a5fa1377f",
}

// t3ReleaseURL is where release archives are downloaded from, by the
// sandbox or, when it cannot reach the host, by this machine. Tests replace
// it.
var t3ReleaseURL = "https://github.com/pingdotgg/t3code/releases/download"

// t3Asset names the release archive for a sandbox. T3 Code publishes glibc
// builds for amd64 and arm64 only.
func t3Asset(f sandboxFacts) (string, error) {
	var arch string
	switch f.arch {
	case "x86_64", "amd64":
		arch = "x64"
	case "aarch64", "arm64":
		arch = "arm64"
	default:
		return "", failf("failed_precondition", "T3 Code has no build for the sandbox's architecture %q", f.arch)
	}
	if f.musl {
		return "", &cliError{
			code: "failed_precondition",
			msg:  "the sandbox image uses musl libc (Alpine?), and T3 Code only publishes glibc builds for Linux",
			hint: "use a glibc image such as " + opencodeDefaultImage,
			exit: exitError,
		}
	}
	return "t3-" + t3Version + "-linux-" + arch + ".tar.gz", nil
}

// findT3Script prints the path of a t3 at the wanted version: the one on
// PATH, else the one farstar installed. $1 version, $2 install directory.
const findT3Script = `
for c in "$(command -v t3 2>/dev/null || true)" "$2/t3"; do
  [ -n "$c" ] && [ -x "$c" ] || continue
  v=$("$c" --version 2>/dev/null | head -n 1 | tr -d '\r')
  v=${v##* }
  v=${v#v}
  if [ "$v" = "$1" ]; then echo "$c"; exit 0; fi
done
exit 1
`

// installT3Script installs a release archive the way T3 Code's own
// install.sh lays it out. $1 version, $2 archive name, $3 SHA-256, $4
// install directory, $5 archive path, $6 release URL. The archive is
// downloaded unless it was already uploaded to $5; exit code 3 means the
// sandbox could not download it.
const installT3Script = `
set -eu
[ "$(uname -s)" = Linux ] || { echo "T3 Code can only be installed in a Linux sandbox, this one runs $(uname -s)" >&2; exit 8; }
mkdir -p "$(dirname "$4")" "$(dirname "$5")"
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
staging="$4.staging.$$"
rm -rf "$staging"
mkdir -p "$staging"
tar -xzf "$5" -C "$staging" --strip-components=1
rm -f "$5"
"$staging/t3" --version >/dev/null || { rm -rf "$staging"; echo "the downloaded t3 does not run in this sandbox" >&2; exit 6; }
printf '%s\n' "$1" >"$staging/.install-complete"
rm -rf "$4"
mv "$staging" "$4"
echo "$4/t3"
`

// t3InstallDir is where farstar installs T3 Code: the layout of T3 Code's
// own installer, so "t3 update" and the background service recognise it.
func t3InstallDir(home string) string {
	return path.Join(home, "runtime", "versions", t3Version)
}

// ensureT3 returns the path of t3 at t3Version inside the sandbox,
// installing it when it is missing. t3Home is T3CODE_HOME in the sandbox.
// With upload set, or when the sandbox cannot download the release itself,
// the archive is downloaded on this machine and uploaded.
func (s *session) ensureT3(ctx context.Context, f sandboxFacts, t3Home string, upload bool, say func(string, ...any)) (bin string, installed bool, err error) {
	installDir := t3InstallDir(t3Home)
	if out, err := s.sandboxScript(ctx, findT3Script, nil, t3Version, installDir); err == nil {
		if p := strings.TrimSpace(out); p != "" {
			return p, false, nil
		}
	} else if scriptExit(err) == 0 {
		return "", false, err
	}

	if f.os != "Linux" {
		return "", false, failf("failed_precondition", "T3 Code %s is not installed in sandbox %s, and it can only be installed in a Linux sandbox (this one runs %s)", t3Version, s.id(), f.os)
	}
	asset, err := t3Asset(f)
	if err != nil {
		return "", false, err
	}
	sum := t3SHA256[asset]
	archive := path.Join(f.home, ".farstar", "t3", asset)
	install := func() (string, error) {
		out, err := s.sandboxScript(ctx, installT3Script, nil, t3Version, asset, sum, installDir, archive, t3ReleaseURL)
		return strings.TrimSpace(out), err
	}

	if !upload {
		say("Installing T3 Code %s in the sandbox (about 180 MB)...", t3Version)
		bin, err = install()
		if err == nil {
			return bin, true, nil
		}
		if scriptExit(err) != scriptExitNoDownload {
			return "", false, fmt.Errorf("installing T3 Code in the sandbox: %w", err)
		}
		say("The sandbox cannot download T3 Code; downloading it here and uploading it instead...")
	} else {
		say("Downloading T3 Code %s here and uploading it to the sandbox...", t3Version)
	}
	local, err := s.a.cachedT3Archive(ctx, asset, sum)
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
		return "", false, fmt.Errorf("uploading T3 Code to the sandbox: %w", err)
	}
	if bin, err = install(); err != nil {
		return "", false, fmt.Errorf("installing T3 Code in the sandbox: %w", err)
	}
	return bin, true, nil
}

// cachedT3Archive returns a local copy of a release archive, verified
// against its checksum, downloading it into the user cache directory when it
// is not there yet.
func (a *app) cachedT3Archive(ctx context.Context, asset, sum string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "farstar", "t3", t3Version)
	target := filepath.Join(dir, asset)
	if got, err := fileSHA256(target); err == nil && got == sum {
		return target, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	url := t3ReleaseURL + "/v" + t3Version + "/" + asset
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
