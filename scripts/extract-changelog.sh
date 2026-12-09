#!/bin/bash
set -euo pipefail

usage() {
    cat <<EOF >&2
Usage: $0 <tag> [changelog-path]

Extract the changelog section for a release tag from CHANGELOG.md.
Tags with an fnOS revision suffix (e.g. v0.13.0-1) fall back to the base
version section (v0.13.0) when no exact section exists.
EOF
    exit 1
}

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
    usage
fi

RAW_TAG="$1"
CHANGELOG_PATH="${2:-CHANGELOG.md}"

if [ ! -f "${CHANGELOG_PATH}" ]; then
    echo "Error: changelog not found: ${CHANGELOG_PATH}" >&2
    exit 1
fi

if [[ "${RAW_TAG}" == v* ]]; then
    TAG="${RAW_TAG}"
else
    TAG="v${RAW_TAG}"
fi

VERSION="${TAG#v}"
BASE_TAG="v${VERSION%%-*}"

extract_section() {
    local target="$1"
    awk -v target="${target}" '
        index($0, "## [" target "]") == 1 { found = 1; next }
        index($0, "## " target) == 1 && (length($0) == length("## " target) || substr($0, length("## " target) + 1, 1) ~ /[[:space:]]/) {
            found = 1
            next
        }
        found && /^## / { exit }
        found { print }
    ' "${CHANGELOG_PATH}"
}

NOTES="$(extract_section "${TAG}")"
if [ -z "$(printf '%s' "${NOTES}" | tr -d '[:space:]')" ] && [ "${TAG}" != "${BASE_TAG}" ]; then
    NOTES="$(extract_section "${BASE_TAG}")"
fi

if [ -z "$(printf '%s' "${NOTES}" | tr -d '[:space:]')" ]; then
    if [ "${TAG}" = "${BASE_TAG}" ]; then
        echo "Error: no changelog section found for ${TAG}" >&2
    else
        echo "Error: no changelog section found for ${TAG} or ${BASE_TAG}" >&2
    fi
    exit 1
fi

printf '%s\n' "${NOTES}" | awk '
    { lines[NR] = $0 }
    END {
        first = 1
        while (first <= NR && lines[first] ~ /^[[:space:]]*$/) first++
        last = NR
        while (last >= first && (lines[last] ~ /^[[:space:]]*$/ || lines[last] == "---")) last--
        for (i = first; i <= last; i++) print lines[i]
    }
'
