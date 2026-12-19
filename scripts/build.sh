#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${VERSION:-0.1.0}"
export MEBOT_VERSION="$VERSION"

if ! command -v cargo >/dev/null 2>&1; then
  echo "cargo not found; install Rust from https://rustup.rs/ first" >&2
  exit 1
fi

cargo build --release
mkdir -p bin
cp target/release/mebot bin/mebot
echo "built bin/mebot ($VERSION)"
