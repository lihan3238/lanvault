#!/usr/bin/env bash
# Build, sign and publish a release:  tools/release.sh v1.2.0 [extra gh release flags]
# Needs Go, a logged-in gh, and the signing key (LANVAULT_SIGNING_KEY,
# default ~/.config/lanvault/release-ed25519.key). Running servers install
# only releases signed with that key.
set -euo pipefail
tag=${1:?usage: tools/release.sh vX.Y.Z}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "tag must look like v1.2.3" >&2; exit 1; }
key=${LANVAULT_SIGNING_KEY:-$HOME/.config/lanvault/release-ed25519.key}
[[ -f $key ]] || { echo "signing key not found: $key" >&2; exit 1; }
cd "$(dirname "$0")/.."
go vet ./... && go test ./...
mkdir -p dist && rm -f dist/lanvault-* dist/SHA256SUMS dist/SHA256SUMS.sig
for t in windows/amd64 linux/amd64 linux/arm64 darwin/arm64 darwin/amd64; do
  os=${t%/*} arch=${t#*/}
  name=lanvault-${os/darwin/macos}-$arch
  [[ $os == windows ]] && name+=.exe
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=${tag#v}" -o "dist/$name" .
done
go run ./tools/sign -key "$key" -tag "$tag" dist
gh release create "$tag" dist/lanvault-* dist/SHA256SUMS dist/SHA256SUMS.sig --title "LanVault ${tag#v}" "${@:2}"
