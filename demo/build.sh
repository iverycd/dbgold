#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p build output
if [[ ! -d node_modules/@napi-rs/canvas || ! -x node_modules/@ffmpeg-installer/darwin-arm64/ffmpeg ]]; then
  npm ci --cache "$PWD/build/cache/npm" --no-fund --no-audit
fi
case "${1:-all}" in
  capture) for file in src/capture{A,B,C}.cjs; do node "$file"; done ;;
  voice) PY="${PYTHON:-$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python}"
         if [[ ! -x "$PY" ]]; then PY=python3; fi
         "$PY" src/narrate.py ;;
  *) node src/film.cjs "${1:-all}" ;;
esac
