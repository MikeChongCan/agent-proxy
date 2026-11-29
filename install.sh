#!/bin/sh
# Install agent-proxy from GitHub Releases.
#   curl -fsSL https://raw.githubusercontent.com/MikeChongCan/fleet-central/main/install.sh | sh
# Options (environment):
#   AGENTPROXY_VERSION=v0.2.0          a release tag (default: latest)
#   AGENTPROXY_INSTALL_DIR=/usr/local/bin   target folder (default: ~/.local/bin)
set -eu

REPO="MikeChongCan/fleet-central"
VERSION="${AGENTPROXY_VERSION:-latest}"
DIR="${AGENTPROXY_INSTALL_DIR:-$HOME/.local/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "agent-proxy: unsupported OS $(uname -s) (macOS and Linux only)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  arm64 | aarch64) arch=arm64 ;;
  x86_64 | amd64) arch=amd64 ;;
  *) echo "agent-proxy: unsupported CPU $(uname -m)" >&2; exit 1 ;;
esac

name="agent-proxy_${os}_${arch}"
if [ "$VERSION" = latest ]; then
  base="https://github.com/$REPO/releases/latest/download"
else
  base="https://github.com/$REPO/releases/download/$VERSION"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
echo "agent-proxy: downloading $name ($VERSION)"
curl -fsSL "$base/$name.tar.gz" -o "$tmp/$name.tar.gz"
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"

want="$(grep " $name.tar.gz\$" "$tmp/checksums.txt" | cut -d' ' -f1)"
if command -v sha256sum >/dev/null 2>&1; then
  got="$(sha256sum "$tmp/$name.tar.gz" | cut -d' ' -f1)"
else
  got="$(shasum -a 256 "$tmp/$name.tar.gz" | cut -d' ' -f1)"
fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "agent-proxy: checksum mismatch, nothing installed" >&2
  exit 1
fi

tar -C "$tmp" -xzf "$tmp/$name.tar.gz"
mkdir -p "$DIR"
install -m 0755 "$tmp/$name/agent-proxy" "$DIR/agent-proxy"
echo "agent-proxy: installed $("$DIR/agent-proxy" version 2>/dev/null || echo "$VERSION") to $DIR/agent-proxy"
# Upgrade path: an old install used the name "agentproxy". Keep that name
# working as a link to the new binary.
if [ -e "$DIR/agentproxy" ] || [ -L "$DIR/agentproxy" ]; then
  ln -sf agent-proxy "$DIR/agentproxy"
  echo "agent-proxy: replaced the old agentproxy binary with a link to agent-proxy"
fi
case ":$PATH:" in
  *":$DIR:"*) ;;
  *) echo "agent-proxy: add $DIR to your PATH" ;;
esac