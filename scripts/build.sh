#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

GO="${GO:-go}"
if ! command -v "$GO" >/dev/null 2>&1; then
  GO="$PWD/.toolchain/go/bin/go"
fi
VERSION="${VERSION:-0.1.0}"
mkdir -p bin
"$GO" build -trimpath -ldflags "-X main.version=$VERSION" -o bin/mebot ./cmd/mebot
echo "built bin/mebot ($VERSION)"
