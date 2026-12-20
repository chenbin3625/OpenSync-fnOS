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

fnpack_cmd="${FNPACK_BIN:-}"
if [ -z "$fnpack_cmd" ]; then
  if command -v fnpack >/dev/null 2>&1; then
    fnpack_cmd="$(command -v fnpack)"
  elif [ -x "$root/bin/fnpack" ]; then
    fnpack_cmd="$root/bin/fnpack"
  fi
fi
if [ -z "$fnpack_cmd" ] || { [ ! -x "$fnpack_cmd" ] && ! command -v "$fnpack_cmd" >/dev/null 2>&1; }; then
  echo "fnpack CLI is required to build .fpk packages." >&2
  echo "Set FNPACK_BIN, install fnpack on PATH, or place it at $root/bin/fnpack." >&2
  exit 1
fi

FNPACK_BIN="$fnpack_cmd" FNPACK_REQUIRE_SIGN=1 \
  make -j2 fpk-stage \
  VERSION="$version" FPK_VERSION="$version" COMMIT="$COMMIT" BUILD_TIME="$DATE"

mkdir -p "$outdir"
cp "dist/opensync-$version-x86.fpk" "$outdir/"
cp "dist/opensync-$version-arm.fpk" "$outdir/"

echo "[release] built $(find "$outdir" -maxdepth 1 -type f | wc -l) files for $version"
