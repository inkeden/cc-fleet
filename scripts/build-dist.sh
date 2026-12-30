#!/bin/sh
# Build release binaries into $1 (default ./dist):
#   cc-fleet-hub-linux-{amd64,arm64},
#   cc-fleet-agent-{linux,darwin}-{amd64,arm64}, cc-fleet-agent-android-arm64,
#   cc-fleet-agent-windows-{amd64,arm64}.exe (best-effort; see below),
#   install.sh, install.ps1, VERSION, manifest.json (signed when a key is present),
#   cc-fleet-hub-linux.tar.gz: all of the above plus install-hub.sh, the
#   package to copy to a new hub server
set -eu
cd "$(dirname "$0")/.."
out=${1:-dist}
mkdir -p "$out"
ver=$(git describe --always --dirty 2>/dev/null || echo dev)
export CGO_ENABLED=0 GOTOOLCHAIN=local

# Linux/macOS agents (fully supported).
for os in linux darwin; do
  for arch in amd64 arm64; do
    GOOS=$os GOARCH=$arch go build -trimpath \
      -ldflags "-s -w -X ccfleet/internal/agent.Version=$ver" \
      -o "$out/cc-fleet-agent-$os-$arch" ./cmd/agent
  done
done

# Android agent (terminal sessions inside Termux). GOOS=android, not linux: the
# Go runtime avoids system calls that Android kills apps for, and it knows the
# system CA directory.
GOOS=android GOARCH=arm64 go build -trimpath \
  -ldflags "-s -w -X ccfleet/internal/agent.Version=$ver" \
  -o "$out/cc-fleet-agent-android-arm64" ./cmd/agent

# Windows agents (supported platform: ConPTY managed sessions + Windows service
# + signed auto-update). These must build; a failure aborts the release like any
# other platform, so a release never ships missing its Windows .exe.
for arch in amd64 arm64; do
  GOOS=windows GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X ccfleet/internal/agent.Version=$ver" \
    -o "$out/cc-fleet-agent-windows-$arch.exe" ./cmd/agent
done

for arch in amd64 arm64; do
  GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w" \
    -o "$out/cc-fleet-hub-linux-$arch" ./cmd/hub
done
cp deploy/install.sh "$out/install.sh"
cp deploy/install.ps1 "$out/install.ps1"         # Windows agent installer, fetched from /dl/install.ps1
cp deploy/install-vnc.ps1 "$out/install-vnc.ps1" # one-click Windows VNC server installer (loopback-only), /dl/install-vnc.ps1

# VERSION: the hub reads this from --dist to decide when to notify agents.
printf '%s\n' "$ver" > "$out/VERSION"

# Release signing key: an explicit CCF_RELEASE_KEY wins, else the conventional
# location (gitignored). The key is never copied into dist.
key=${CCF_RELEASE_KEY:-.deploy-backups/release-ed25519.key}

# manifest.json: sha256 of every agent artifact, keyed by "<os>/<arch>",
# signed (Ed25519 over the Sig="" canonical JSON) when the key exists.
if [ -f "$key" ]; then
  go run ./cmd/ccf-sign -gen -dir "$out" -version "$ver" -key "$key" -out "$out/manifest.json"
  echo "manifest.json signed with $key"
else
  go run ./cmd/ccf-sign -gen -dir "$out" -version "$ver" -out "$out/manifest.json"
  echo "WARNING: release key $key not found; manifest.json is UNSIGNED (agents will refuse to auto-update)" >&2
fi

chmod 755 "$out"/* 2>/dev/null || true

# One-command hub package. Files are listed explicitly so nothing else that
# happens to be in $out (keys, certificates) can end up in it.
pkg=$(mktemp -d)
trap 'rm -rf "$pkg"' EXIT
mkdir "$pkg/cc-fleet-hub"
for f in cc-fleet-hub-linux-amd64 cc-fleet-hub-linux-arm64 \
  cc-fleet-agent-android-arm64 \
  cc-fleet-agent-linux-amd64 cc-fleet-agent-linux-arm64 \
  cc-fleet-agent-darwin-amd64 cc-fleet-agent-darwin-arm64 \
  cc-fleet-agent-windows-amd64.exe cc-fleet-agent-windows-arm64.exe \
  install.sh install.ps1 install-vnc.ps1 VERSION manifest.json; do
  cp "$out/$f" "$pkg/cc-fleet-hub/"
done
install -m 755 deploy/install-hub.sh "$pkg/cc-fleet-hub/install-hub.sh"
tar -C "$pkg" --owner=0 --group=0 -czf "$out/cc-fleet-hub-linux.tar.gz" cc-fleet-hub
echo "built $ver into $out:"
ls -l "$out"
