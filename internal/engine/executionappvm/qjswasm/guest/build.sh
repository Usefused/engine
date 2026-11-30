#!/usr/bin/env bash
set -euo pipefail

# Build quickjs_worker.wasm reproducibly with pinned WASI SDK and quickjs-ng sources.
DIR="$(cd "$(dirname "$0")" && pwd)"
OUT_DIR="$(cd "$DIR/.." && pwd)"
docker buildx build \
  --file "$DIR/Dockerfile.wasm" \
  --target export \
  --output "type=local,dest=$OUT_DIR" \
  "$DIR"
ls -lh "$OUT_DIR/quickjs_worker.wasm"
