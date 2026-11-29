#!/bin/sh
# Install agentproxy from GitHub Releases.
#   curl -fsSL https://raw.githubusercontent.com/MikeChongCan/agent-proxy/main/install.sh | sh
# Options (environment):
#   AGENTPROXY_VERSION=v0.2.0          a release tag (default: latest)
#   AGENTPROXY_INSTALL_DIR=/usr/local/bin   target folder (default: ~/.local/bin)
set -eu

REPO="MikeChongCan/agent-proxy"
VERSION="${AGENTPROXY_VERSION:-latest}"
DIR="${AGENTPROXY_INSTALL_DIR:-$HOME/.local/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "agentproxy: unsupported OS $(uname -s) (macOS and Linux only)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  arm64 | aarch64) arch=arm64 ;;
  x86_64 | amd64) arch=amd64 ;;
  *) echo "agentproxy: unsupported CPU $(uname -m)" >&2; exit 1 ;;
esac

name="agentproxy_${os}_${arch}"
if [ "$VERSION" = latest ]; then
  base="https://github.com/$REPO/releases/latest/download"
else
  base="https://github.com/$REPO/releases/download/$VERSION"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
echo "agentproxy: downloading $name ($VERSION)"
curl -fsSL "$base/$name.tar.gz" -o "$tmp/$name.tar.gz"
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"

want="$(grep " $name.tar.gz\$" "$tmp/checksums.txt" | cut -d' ' -f1)"
if command -v sha256sum >/dev/null 2>&1; then
  got="$(sha256sum "$tmp/$name.tar.gz" | cut -d' ' -f1)"
else
  got="$(shasum -a 256 "$tmp/$name.tar.gz" | cut -d' ' -f1)"
fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "agentproxy: checksum mismatch, nothing installed" >&2
  exit 1
fi

tar -C "$tmp" -xzf "$tmp/$name.tar.gz"
mkdir -p "$DIR"
install -m 0755 "$tmp/$name/agentproxy" "$DIR/agentproxy"
echo "agentproxy: installed $("$DIR/agentproxy" version 2>/dev/null || echo "$VERSION") to $DIR/agentproxy"
case ":$PATH:" in
  *":$DIR:"*) ;;
  *) echo "agentproxy: add $DIR to your PATH" ;;
esac
