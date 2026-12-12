#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
version="${1:?version required}"
tag="${2:?tag required}"
outdir="${3:?output directory required}"
: "$tag"

: "${COMMIT:?COMMIT is required}"
: "${DATE:?DATE is required}"

cd "$root"
test -f internal/webui/dist/index.html || {
  echo "internal/webui/dist is missing; run scripts/release-prepare.sh first" >&2
  exit 1
}

if ! command -v fnpack >/dev/null 2>&1 && [ ! -x "$root/bin/fnpack" ]; then
  echo "fnpack CLI is required to build .fpk packages." >&2
  echo "Install fnpack on PATH or place it at $root/bin/fnpack." >&2
  exit 1
fi

make build-linux-amd64 build-linux-arm64 \
  VERSION="$version" COMMIT="$COMMIT" BUILD_TIME="$DATE"

export FNPACK_BUILD_FLAGS="--nosign"
./scripts/stage-fpk.sh x86 dist/bin/linux-amd64/opensync "$version" dist/fpk-x86
./scripts/stage-fpk.sh arm dist/bin/linux-arm64/opensync "$version" dist/fpk-arm

mkdir -p "$outdir"
cp "dist/opensync-$version-x86.fpk" "$outdir/"
cp "dist/opensync-$version-arm.fpk" "$outdir/"

echo "[release] built $(find "$outdir" -maxdepth 1 -type f | wc -l) files for $version"
