#!/usr/bin/env bash
# Verify deploy/aligner's generated hash locks are exactly what their sources
# resolve to. Kept as a stable entry point for ci.yml and local checks; the
# per-lock resolution recipes live in scripts/regenerate-sidecar-locks.sh.
#
# Usage: scripts/check-aligner-locks-fresh.sh [aligner-dir]
#   UV=/path/to/uv overrides the uv binary (must match the uv pin in
#   .github/aligner-lock-tools.txt).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd -P)"
if [ "$#" -ge 1 ]; then
  target="$1"
else
  target="$(cd "$DIR/.." && pwd -P)/deploy/aligner"
fi
exec "$DIR/regenerate-sidecar-locks.sh" --check "$target"
