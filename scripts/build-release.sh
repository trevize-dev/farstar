#!/bin/sh
# Builds the release files that scripts/install.sh downloads, into OUT
# (default dist/): farstar_<os>_<arch>.tar.gz for linux and darwin on amd64
# and arm64, and SHA256SUMS. See docs/releasing.md.
#
#   scripts/build-release.sh [VERSION] [OUT]
#
# PLATFORMS="linux/arm64" limits the build, for tests.

set -eu

version="${1:-dev}"
out="${2:-dist}"
platforms="${PLATFORMS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64}"
root="$(cd "$(dirname "$0")/.." && pwd)"

command -v go >/dev/null 2>&1 || { echo "go is required" >&2; exit 1; }
mkdir -p "$out"
out="$(cd "$out" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT INT TERM

# The agents are the same in every tarball: build them once.
mkdir -p "$work/agents"
for arch in amd64 arm64; do
	(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
		-ldflags="-s -w -X main.version=$version" \
		-o "$work/agents/farstar-agent-linux-$arch" ./cmd/farstar-agent)
	gzip -9 -c "$work/agents/farstar-agent-linux-$arch" >"$work/agents/farstar-agent-linux-$arch.gz"
done

: >"$out/SHA256SUMS.tmp"
for p in $platforms; do
	os="${p%/*}"
	arch="${p#*/}"
	name="farstar_${os}_${arch}"
	dir="$work/$name"
	mkdir -p "$dir/bin" "$dir/share/farstar/agents"
	(cd "$root" && CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
		-ldflags="-s -w -X main.version=$version" \
		-o "$dir/bin/farstar" ./cmd/farstar)
	cp "$work"/agents/* "$dir/share/farstar/agents/"
	cp "$root/LICENSE" "$root/README.md" "$dir/"
	# macOS tar would add extended attributes that GNU tar warns about.
	if tar --version 2>/dev/null | grep -q bsdtar; then
		COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata -C "$work" -czf "$out/$name.tar.gz" "$name"
	else
		tar -C "$work" -czf "$out/$name.tar.gz" "$name"
	fi
	(cd "$out" && if command -v sha256sum >/dev/null 2>&1; then sha256sum "$name.tar.gz"; else shasum -a 256 "$name.tar.gz"; fi) >>"$out/SHA256SUMS.tmp"
	echo "built $out/$name.tar.gz"
done
mv "$out/SHA256SUMS.tmp" "$out/SHA256SUMS"
