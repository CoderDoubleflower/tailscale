#!/usr/bin/env bash
# SPDX-License-Identifier: BSD-3-Clause
# Build a native Linux distribution using the repository-pinned Go toolchain.
set -euo pipefail

version=${1:?Usage: build-linux.sh VERSION amd64\|arm64 OUTPUT_DIRECTORY}
arch=${2:?Missing architecture}
output=${3:?Missing output directory}
[[ "$version" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]
[[ "$arch" == amd64 || "$arch" == arm64 ]]
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$repo"
commit=$(git rev-parse HEAD)
[[ "${EXPECTED_COMMIT:-$commit}" == "$commit" ]]
[[ -z "$(git status --porcelain)" ]] || { echo 'A clean source checkout is required.' >&2; exit 1; }
[[ ! -e "$output" ]] || { echo 'Use a new output directory.' >&2; exit 1; }
mkdir -p "$output/assets"
output=$(cd "$output" && pwd)
package="mytailscale-v${version}-linux-${arch}"
payload="$output/$package"
mkdir -p "$payload/systemd" "$payload/docs" "$payload/licenses"

unset TS_VERSION_LONG TS_VERSION_GIT_HASH TS_VERSION_EXTRA_GIT_HASH TS_VERSION_OVERRIDE TS_GO_NEXT
export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly
export CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOAMD64=v1 GOARM64=v8.0
export TAGS=ts_omit_clientupdate TS_USE_TOOLCHAIN=1 TS_USE_GOCROSS=0
[[ "$(./tool/go env GOHOSTOS)" == linux && "$(./tool/go env GOHOSTARCH)" == "$arch" ]] || {
  echo 'Build and smoke tests must run on the target architecture.' >&2
  exit 1
}

# These use local proxy fixtures; no tailnet, login, or host service is changed.
./tool/go test -tags="$TAGS" -count=1 -timeout=5m ./net/socks5client
./tool/go test -tags="$TAGS" -count=1 -timeout=5m -run '^TestUpstreamSOCKS' \
  ./net/netns ./wgengine/magicsock ./control/controlclient ./derp/derphttp ./logpolicy

for name in tailscale tailscaled; do
  ./build_dist.sh --strip -buildvcs=true -o "$payload/$name" "./cmd/$name"
  ./tool/go version -m "$payload/$name" > "$output/$name.buildinfo"
  grep -Fq "vcs.revision=$commit" "$output/$name.buildinfo"
  grep -Fq 'vcs.modified=false' "$output/$name.buildinfo"
  grep -Fq 'CGO_ENABLED=0' "$output/$name.buildinfo"
  grep -Fq "GOARCH=$arch" "$output/$name.buildinfo"
  if readelf -l "$payload/$name" | grep -q INTERP; then
    echo "$name unexpectedly requires a dynamic linker." >&2
    exit 1
  fi
done
"$payload/tailscale" version > "$output/tailscale.version"
"$payload/tailscaled" --version > "$output/tailscaled.version"
"$payload/tailscale" --help > /dev/null 2>&1
"$payload/tailscaled" --help > /dev/null 2>&1
cmp "$output/tailscale.version" "$output/tailscaled.version"

install -m 0644 cmd/tailscaled/tailscaled.service "$payload/systemd/tailscaled.service"
install -m 0644 cmd/tailscaled/tailscaled.defaults "$payload/systemd/tailscaled.defaults"
install -m 0644 README.md "$payload/README.md"
install -m 0644 docs/linux-install.md "$payload/INSTALL.md"
install -m 0644 LICENSE "$payload/LICENSE"
install -m 0644 docs/linux-install.md docs/upstream-socks5.md docs/commit-messages.md "$payload/docs/"
install -m 0644 licenses/README.md licenses/tailscale.md "$payload/licenses/"

info="$output/assets/BUILD-INFO-linux-$arch.txt"
{
  printf 'Community bundle: mytailscale-v%s\nPlatform: linux/%s\nSource commit: %s\n' "$version" "$arch" "$commit"
  printf 'Go version: %s\nGo toolchain revision: %s\n' "$(./tool/go env GOVERSION)" "$(cat go.toolchain.rev)"
  printf 'Build: CGO_ENABLED=0; -trimpath; -buildvcs=true; -s -w; tags=%s\n' "$TAGS"
  printf 'Validation: native %s; proxy unit/integration tests; version/help; static ELF; embedded source revision\n' "$arch"
  printf 'Tailscale version output:\n'
  cat "$output/tailscale.version"
  printf 'Payload SHA-256:\n'
  (cd "$payload" && sha256sum tailscale tailscaled)
} > "$info"
cp "$info" "$payload/BUILD-INFO.txt"

epoch=$(git show -s --format=%ct HEAD)
tar --sort=name --mtime="@$epoch" --owner=0 --group=0 --numeric-owner \
  -C "$output" -cf - "$package" | gzip -n > "$output/assets/$package.tar.gz"
(cd "$output/assets" && sha256sum "$package.tar.gz" "BUILD-INFO-linux-$arch.txt" > "SHA256SUMS-linux-$arch")
