#!/bin/bash
set -euo pipefail

usage() {
    cat <<EOF >&2
Usage: $0 <arch> <binary-path> <version> <out-dir>

Arguments:
  arch         Target fnOS platform architecture: x86 | arm
  binary-path  Path to compiled opensync binary
  version      Package version x.y.z[-r] (e.g. 0.1.0 or v0.1.0-2)
  out-dir      Output directory to stage the fpk package tree
EOF
    exit 1
}

if [ "$#" -ne 4 ]; then
    usage
fi

ARCH="$1"
BIN_PATH="$2"
RAW_VERSION="$3"
OUT_DIR="$4"

case "${ARCH}" in
    x86|arm) ;;
    *)
        echo "Error: unsupported arch '${ARCH}' (expected 'x86' or 'arm')" >&2
        exit 1
        ;;
esac

if [ ! -f "${BIN_PATH}" ]; then
    echo "Error: binary file not found: ${BIN_PATH}" >&2
    exit 1
fi

if [ -z "${RAW_VERSION}" ]; then
    echo "Error: version must not be empty" >&2
    exit 1
fi

# Strip a leading 'v' from semver tags (e.g. v0.1.0 -> 0.1.0).
if [[ "${RAW_VERSION}" =~ ^v[0-9] ]]; then
    VERSION="${RAW_VERSION#v}"
else
    VERSION="${RAW_VERSION}"
fi
if [[ ! "${VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+)?$ ]]; then
    echo "Error: invalid fnOS package version '${VERSION}'; expected x.y.z[-r]" >&2
    exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
TEMPLATE_DIR="${REPO_ROOT}/fpk"

if [ -z "${OUT_DIR}" ]; then
    echo "Error: refusing empty output directory" >&2
    exit 1
fi
case "${OUT_DIR}" in
    "/"|"."|".."|"./"|"../")
        echo "Error: refusing unsafe output directory: '${OUT_DIR}'" >&2
        exit 1
        ;;
esac
OUT_DIR_PARENT="$(dirname -- "${OUT_DIR}")"
OUT_DIR_BASE="$(basename -- "${OUT_DIR}")"
case "${OUT_DIR_BASE}" in
    "."|".."|"")
        echo "Error: refusing unsafe output directory: '${OUT_DIR}'" >&2
        exit 1
        ;;
esac
if [ -d "${OUT_DIR}" ]; then
    OUT_DIR_ABS="$(cd "${OUT_DIR}" && pwd)"
elif [ -d "${OUT_DIR_PARENT}" ]; then
    OUT_DIR_ABS="$(cd "${OUT_DIR_PARENT}" && pwd)/${OUT_DIR_BASE}"
else
    OUT_DIR_ABS="${OUT_DIR}"
fi
OUT_DIR_ABS="${OUT_DIR_ABS%/}"
[ -n "${OUT_DIR_ABS}" ] || OUT_DIR_ABS="/"
REPO_ROOT_ABS="${REPO_ROOT%/}"
HOME_ABS="${HOME:-}"
HOME_ABS="${HOME_ABS%/}"
if [ "${OUT_DIR_ABS}" = "/" ] || [ "${OUT_DIR_ABS}" = "${REPO_ROOT_ABS}" ] || { [ -n "${HOME_ABS}" ] && [ "${OUT_DIR_ABS}" = "${HOME_ABS}" ]; }; then
    echo "Error: refusing unsafe output directory: '${OUT_DIR}' (resolved: '${OUT_DIR_ABS}')" >&2
    exit 1
fi

if [ ! -d "${TEMPLATE_DIR}" ]; then
    echo "Error: fpk template directory not found: ${TEMPLATE_DIR}" >&2
    exit 1
fi

echo "==> Staging opensync fpk (arch=${ARCH}, version=${VERSION}) -> ${OUT_DIR}"

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}"
cp -R "${TEMPLATE_DIR}/." "${OUT_DIR}/"

# Render manifest from manifest.tmpl and remove the template file.
MANIFEST_TMPL="${OUT_DIR}/manifest.tmpl"
MANIFEST_OUT="${OUT_DIR}/manifest"
if [ ! -f "${MANIFEST_TMPL}" ]; then
    echo "Error: missing manifest.tmpl in ${TEMPLATE_DIR}" >&2
    exit 1
fi

ESCAPED_VERSION="$(printf '%s' "${VERSION}" | sed 's/[&|]/\\&/g')"
sed \
    -e "s|__VERSION__|${ESCAPED_VERSION}|g" \
    -e "s|__PLATFORM__|${ARCH}|g" \
    "${MANIFEST_TMPL}" > "${MANIFEST_OUT}"
rm -f "${MANIFEST_TMPL}"

if grep -Eq '__VERSION__|__PLATFORM__' "${MANIFEST_OUT}"; then
    echo "Error: unsubstituted placeholders remain in ${MANIFEST_OUT}" >&2
    exit 1
fi

# Strip macOS metadata files and ensure wizard directory exists.
find "${OUT_DIR}" -name '.DS_Store' -delete
mkdir -p "${OUT_DIR}/wizard"

# Install compiled binary.
mkdir -p "${OUT_DIR}/app/bin"
cp "${BIN_PATH}" "${OUT_DIR}/app/bin/opensync"
chmod 0755 "${OUT_DIR}/app/bin/opensync"

# Ensure lifecycle scripts are executable and pass syntax check.
for script in "${OUT_DIR}/cmd/"*; do
    if [ -f "${script}" ]; then
        chmod 0755 "${script}"
        bash -n "${script}"
    fi
done

# Verify required files exist in staged directory.
REQUIRED_FILES=(
    "manifest"
    "ICON.PNG"
    "ICON_256.PNG"
    "config/privilege"
    "config/resource"
    "cmd/main"
    "cmd/install_init"
    "cmd/install_callback"
    "cmd/uninstall_init"
    "cmd/uninstall_callback"
    "cmd/upgrade_init"
    "cmd/upgrade_callback"
    "cmd/config_init"
    "cmd/config_callback"
    "app/bin/opensync"
    "app/ui/config"
    "app/ui/images/icon_256.png"
    "app/ui/images/icon_64.png"
)

for rel in "${REQUIRED_FILES[@]}"; do
    if [ ! -f "${OUT_DIR}/${rel}" ]; then
        echo "Error: required fpk file missing: ${OUT_DIR}/${rel}" >&2
        exit 1
    fi
done

# Validate JSON configuration files.
JSON_FILES=(
    "${OUT_DIR}/config/privilege"
    "${OUT_DIR}/config/resource"
    "${OUT_DIR}/app/ui/config"
)

if command -v python3 >/dev/null 2>&1; then
    python3 -c '
import json, sys
for p in sys.argv[1:]:
    with open(p, "r", encoding="utf-8") as f:
        json.load(f)
' "${JSON_FILES[@]}"
elif command -v jq >/dev/null 2>&1; then
    jq empty "${JSON_FILES[@]}" >/dev/null
else
    echo "Error: neither python3 nor jq is available to validate JSON files" >&2
    exit 1
fi

echo "==> Staged and validated fpk directory: ${OUT_DIR}"

FNPACK_CMD="${FNPACK_BIN:-}"
if [ -z "${FNPACK_CMD}" ]; then
    if command -v fnpack >/dev/null 2>&1; then
        FNPACK_CMD="$(command -v fnpack)"
    elif [ -x "${REPO_ROOT}/bin/fnpack" ]; then
        FNPACK_CMD="${REPO_ROOT}/bin/fnpack"
    fi
fi

if [ -n "${FNPACK_CMD}" ]; then
    FNPACK_FLAGS=()
    if [ -n "${FNPACK_BUILD_FLAGS:-}" ]; then
        # shellcheck disable=SC2206
        FNPACK_FLAGS=(${FNPACK_BUILD_FLAGS})
        if [ "${FNPACK_REQUIRE_SIGN:-0}" = "1" ]; then
            for flag in "${FNPACK_FLAGS[@]}"; do
                if [ "${flag}" = "--nosign" ]; then
                    echo "Error: FNPACK_REQUIRE_SIGN=1 forbids --nosign in FNPACK_BUILD_FLAGS" >&2
                    exit 1
                fi
            done
        fi
    else
        CERT_OK=0
        CERT_STATUS=""
        if CERT_STATUS="$("${FNPACK_CMD}" cert status 2>&1)"; then
            if (printf '%s\n' "${CERT_STATUS}" | grep -qi "certificate is ready" || printf '%s\n' "${CERT_STATUS}" | grep -qiw "valid") && \
               ! printf '%s\n' "${CERT_STATUS}" | grep -qiE "not configured|invalid|not valid|not yet valid|expired"; then
                CERT_OK=1
            fi
        fi
        if [ "${CERT_OK}" = "1" ]; then
            :
        elif [ "${FNPACK_REQUIRE_SIGN:-0}" = "1" ]; then
            echo "Error: FNPACK_REQUIRE_SIGN=1 but no valid developer certificate is imported." >&2
            printf '%s\n' "${CERT_STATUS}" >&2
            exit 1
        else
            echo "==> No valid developer certificate imported; using --nosign for local debug build."
            FNPACK_FLAGS=("--nosign")
        fi
    fi
    echo "==> Building .fpk with ${FNPACK_CMD} ${FNPACK_FLAGS[*]:-}..."
    (cd "${OUT_DIR}" && "${FNPACK_CMD}" build ${FNPACK_FLAGS[@]+"${FNPACK_FLAGS[@]}"})
    BUILT_FPK="$(find "${OUT_DIR}" -maxdepth 1 -name '*.fpk' | head -n 1 || true)"
    if [ -z "${BUILT_FPK}" ] || [ ! -s "${BUILT_FPK}" ]; then
        echo "Error: ${FNPACK_CMD} did not produce a package in ${OUT_DIR}" >&2
        exit 1
    fi
    FINAL_FPK="$(dirname "${OUT_DIR}")/opensync-${VERSION}-${ARCH}.fpk"
    mv "${BUILT_FPK}" "${FINAL_FPK}"
    echo "==> Created package: ${FINAL_FPK}"
else
    echo "==> fnpack CLI not found on PATH; skipped .fpk archive build."
    echo "    To package on a machine with fnpack installed, run:"
    echo "    (cd \"${OUT_DIR}\" && fnpack build --nosign)"
fi
