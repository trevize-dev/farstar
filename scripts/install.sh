#!/bin/sh
# Farstar installer, served at https://farstar.sh/install.
#
#   curl -fsSL https://farstar.sh/install | sh                  # this machine
#   curl -fsSL https://farstar.sh/install | sh -s -- --serve     # a VPS of yours
#
# Installs the farstar binary and the in-sandbox agents from a release
# tarball (layout: docs/releasing.md), after checking its SHA-256 against the
# release's SHA256SUMS. With --serve it also sets this machine up as a
# Farstar host: a local server under a systemd user unit, plus a "host"
# connection, so you can log in from your laptop with
# "farstar login --ssh user@this-machine". See docs/your-own-machine.md.
#
# Options:
#   --system      install to /usr/local instead of ~/.local (needs root)
#   --serve       set this machine up as a Farstar host (Linux, not as root)
#   --version V   install release V (default: the latest release)
#   --help        show this help
#
# Environment:
#   FARSTAR_INSTALL_BASE_URL  directory holding the release files, overriding
#                             the GitHub release URL (mirrors, testing)
#   FARSTAR_VERSION           same as --version

set -eu

repo_url="https://github.com/trevize-dev/farstar/releases"
version="${FARSTAR_VERSION:-latest}"
system=0
serve=0

say() { printf '%s\n' "$*"; }
info() { printf 'farstar-install: %s\n' "$*" >&2; }
die() {
	printf 'farstar-install: error: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'USAGE'
Usage: install.sh [--system] [--serve] [--version V]

  --system      install to /usr/local instead of ~/.local (needs root)
  --serve       set this machine up as a Farstar host (Linux, not as root)
  --version V   install release V (default: the latest release)

Environment: FARSTAR_INSTALL_BASE_URL (directory with the release files),
FARSTAR_VERSION (same as --version). See https://farstar.sh.
USAGE
}

while [ $# -gt 0 ]; do
	case "$1" in
	--system) system=1 ;;
	--serve) serve=1 ;;
	--version)
		[ $# -ge 2 ] || die "--version needs a value"
		version="$2"
		shift
		;;
	--version=*) version="${1#--version=}" ;;
	-h | --help)
		usage
		exit 0
		;;
	*) die "unknown option: $1 (see --help)" ;;
	esac
	shift
done

have() { command -v "$1" >/dev/null 2>&1; }

# Platform.
case "$(uname -s)" in
Linux) os=linux ;;
Darwin) os=darwin ;;
*) die "unsupported operating system: $(uname -s) (Linux and macOS are supported)" ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture: $(uname -m) (amd64 and arm64 are supported)" ;;
esac

# Where the release files are.
if [ -n "${FARSTAR_INSTALL_BASE_URL:-}" ]; then
	base="${FARSTAR_INSTALL_BASE_URL%/}"
elif [ "$version" = latest ]; then
	base="$repo_url/latest/download"
else
	base="$repo_url/download/$version"
fi

# Where to install.
if [ "$system" = 1 ]; then
	prefix=/usr/local
	if [ "$(id -u)" != 0 ]; then
		have sudo || die "--system needs root; run as root or install sudo"
		SUDO="sudo"
	else
		SUDO=""
	fi
else
	[ -n "${HOME:-}" ] || die "HOME is not set"
	prefix="$HOME/.local"
	SUDO=""
fi
bindir="$prefix/bin"
agentdir="$prefix/share/farstar/agents"

fetch() { # url dest
	if have curl; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif have wget; then
		wget -q -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

sha256() { # file -> hex
	if have sha256sum; then
		sha256sum "$1" | cut -d' ' -f1
	elif have shasum; then
		shasum -a 256 "$1" | cut -d' ' -f1
	elif have openssl; then
		openssl dgst -sha256 -r "$1" | cut -d' ' -f1
	else
		die "sha256sum, shasum or openssl is required to verify the download"
	fi
}

have tar || die "tar is required"
have gzip || die "gzip is required"

tmp="$(mktemp -d 2>/dev/null || mktemp -d -t farstar)"
trap 'rm -rf "$tmp"' EXIT INT TERM

name="farstar_${os}_${arch}"
info "downloading $name.tar.gz from $base"
fetch "$base/$name.tar.gz" "$tmp/$name.tar.gz" || die "could not download $base/$name.tar.gz"
fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "could not download $base/SHA256SUMS"

want="$(awk -v f="$name.tar.gz" '$2 == f || $2 == "*" f { print $1; exit }' "$tmp/SHA256SUMS")"
[ -n "$want" ] || die "SHA256SUMS has no entry for $name.tar.gz"
got="$(sha256 "$tmp/$name.tar.gz")"
[ "$got" = "$want" ] || die "checksum mismatch for $name.tar.gz: expected $want, got $got"
info "checksum OK"

mkdir "$tmp/x"
tar -xzf "$tmp/$name.tar.gz" -C "$tmp/x"
src="$tmp/x/$name"
[ -x "$src/bin/farstar" ] || die "the archive has no $name/bin/farstar"
[ -f "$src/share/farstar/agents/farstar-agent-linux-amd64" ] || [ -f "$src/share/farstar/agents/farstar-agent-linux-amd64.gz" ] ||
	die "the archive has no agent binaries"

$SUDO mkdir -p "$bindir" "$agentdir"
# Replace atomically: a running server keeps its old binary.
$SUDO cp "$src/bin/farstar" "$bindir/.farstar.new"
$SUDO chmod 755 "$bindir/.farstar.new"
$SUDO mv -f "$bindir/.farstar.new" "$bindir/farstar"
for f in "$src"/share/farstar/agents/*; do
	b="$(basename "$f")"
	$SUDO cp "$f" "$agentdir/.$b.new"
	$SUDO chmod 755 "$agentdir/.$b.new"
	$SUDO mv -f "$agentdir/.$b.new" "$agentdir/$b"
done
farstar="$bindir/farstar"
info "installed $("$farstar" version 2>/dev/null || echo farstar) to $farstar"

case ":${PATH:-}:" in
*":$bindir:"*) ;;
*) info "note: $bindir is not on your PATH; add it, for example: echo 'export PATH=\"$bindir:\$PATH\"' >> ~/.profile" ;;
esac

if [ "$serve" = 0 ]; then
	say ""
	say "Farstar is installed. Try:"
	say "  farstar create --image debian:stable-slim"
	say "(the first command starts a local server on this machine; see 'farstar local --help')"
	exit 0
fi

# ---------------------------------------------------------------------------
# --serve: make this machine a Farstar host.
# ---------------------------------------------------------------------------

[ "$os" = linux ] || die "--serve sets up a Linux server; on macOS run 'farstar local start' instead"
if [ "$(id -u)" = 0 ]; then
	die "--serve must run as the user that will own the sandboxes, not root (PostgreSQL refuses to run as root). Create one, for example: adduser farstar && su - farstar, then run the installer again"
fi

user="$(id -un)"
manual=""
started=0
if have systemctl && systemctl --user show-environment >/dev/null 2>&1; then
	unitdir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
	mkdir -p "$unitdir"
	cat >"$unitdir/farstar.service" <<EOF
[Unit]
Description=Farstar server (control plane, relay, egress proxy) for $user
Documentation=https://farstar.sh
After=network-online.target

[Service]
ExecStart=$farstar local serve
Restart=on-failure
RestartSec=5
Environment=PATH=$bindir:/usr/local/bin:/usr/bin:/bin

[Install]
WantedBy=default.target
EOF
	systemctl --user daemon-reload
	systemctl --user enable farstar.service >/dev/null 2>&1 || true
	systemctl --user restart farstar.service
	started=1
	info "started the systemd user unit farstar.service"
	# Without lingering, user units stop when you log out.
	if have loginctl; then
		if [ "$(loginctl show-user "$user" -p Linger --value 2>/dev/null || true)" != yes ]; then
			if loginctl enable-linger "$user" 2>/dev/null || { have sudo && sudo -n loginctl enable-linger "$user" 2>/dev/null; }; then
				info "enabled lingering for $user, so Farstar keeps running after you log out"
			else
				manual="Run 'sudo loginctl enable-linger $user' so Farstar keeps running after you log out and after a reboot."
			fi
		fi
	fi
else
	info "systemd user services are not available here; starting Farstar in the background"
	FARSTAR_NO_AUTOSTART=1 "$farstar" local start >/dev/null
	started=1
	manual="systemd is not available, so Farstar will not start again after a reboot. Run '$farstar local start' at boot, for example with the crontab line: @reboot $farstar local start"
fi

# Wait for the server, then save a login for this machine's own CLI.
if [ "$started" = 1 ]; then
	i=0
	until "$farstar" local status --json 2>/dev/null | grep -q '"ready": *true'; do
		i=$((i + 1))
		[ "$i" -le 600 ] || die "the server did not become ready; see '$farstar local logs'"
		sleep 1
	done
fi
FARSTAR_NO_AUTOSTART=1 "$farstar" local start >/dev/null

if FARSTAR_NO_AUTOSTART=1 "$farstar" connections list 2>/dev/null | awk 'NR > 1 { print $1 }' | grep -qx host; then
	info "the host connection already exists"
else
	FARSTAR_NO_AUTOSTART=1 "$farstar" connections add host --provider host >/dev/null
	info "added the connection 'host': sandboxes run on this machine"
fi

host="$(hostname -f 2>/dev/null || hostname)"
say ""
say "This machine is a Farstar host. Nothing listens beyond 127.0.0.1 except as"
say "described in docs/your-own-machine.md; you connect through SSH."
say ""
say "WARNING: host sandboxes are NOT isolated. They run as $user, on this kernel"
say "and network, and can read each other's files. Only run code you trust."
if [ -n "$manual" ]; then
	say ""
	say "$manual"
fi
say ""
say "On your laptop, run:"
say ""
say "  curl -fsSL https://farstar.sh/install | sh"
say "  farstar login --ssh $user@$host"
say "  farstar create"
say ""
say "Use the address you normally ssh to instead of $host if it differs."
