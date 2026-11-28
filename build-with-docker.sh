#!/usr/bin/env bash
set -euo pipefail

# Builds plugin.wasm with TinyGo inside Docker, then packages the .ndp on the host.
# Requires: Docker and `zip` on the host.

docker run --rm \
  -v "$PWD:/src" \
  -w /src \
  tinygo/tinygo:latest \
  sh -lc 'go mod download && tinygo build -o plugin.wasm -target wasip1 -buildmode=c-shared .'

zip -j navidrome-meh-playlist.ndp manifest.json plugin.wasm
echo "Built: navidrome-meh-playlist.ndp"
