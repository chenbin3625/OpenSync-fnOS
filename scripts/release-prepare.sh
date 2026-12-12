#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
version="${1:?version required}"
cd "$root/web"

echo "[release] installing frontend dependencies"
npm ci
echo "[release] building frontend for $version"
npm run build

test -f "$root/internal/webui/dist/index.html"
