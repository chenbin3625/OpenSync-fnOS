#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
file="$root/VERSION"

command="${1:-}"
case "$command" in
  get)
    tr -d '[:space:]' < "$file"
    echo
    ;;
  set)
    [ $# -eq 2 ] || { echo "usage: $0 set <version>" >&2; exit 2; }
    printf '%s\n' "$2" > "$file"
    ;;
  *)
    echo "usage: $0 get | $0 set <version>" >&2
    exit 2
    ;;
esac
