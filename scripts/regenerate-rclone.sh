#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 ]]; then
    printf 'Usage: %s NEW_OUTPUT_DIRECTORY\n' "$0" >&2
    exit 2
fi
output_dir=$1
if [[ -e $output_dir || -L $output_dir ]]; then
    printf 'Output already exists: %s\n' "$output_dir" >&2
    exit 2
fi
output_dir=$(cd "$(dirname -- "$output_dir")" && pwd)/$(basename -- "$output_dir")
repo_dir=$(cd "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo_dir"

module=github.com/rclone/rclone
version=v1.76.0
source_sum='h1:Gabl7KmhxyOXyMtFNA/s6wZ3LZ/2x0NP7xZLNEW3Guo='
mod_sum='h1:PoNZIA6Rv+01jY+WxLTz08i/QBEPz/6L5s1aD24Z5tc='
scratch=$(mktemp -d "${TMPDIR:-/tmp}/fncs-rclone.XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
cp go.mod "$scratch/upstream.mod"
cp go.sum "$scratch/upstream.sum"
go mod edit -modfile="$scratch/upstream.mod" -dropreplace="$module@$version"
metadata=$(go mod download -modfile="$scratch/upstream.mod" -json "$module@$version")
source_dir=$(jq -er --arg source_sum "$source_sum" --arg mod_sum "$mod_sum" \
    'if .Sum == $source_sum and .GoModSum == $mod_sum then .Dir else error("rclone checksums differ") end' \
    <<<"$metadata")

list_files() {
    go list -buildvcs=false -mod=readonly -modfile="$scratch/upstream.mod" -deps -test -json "$@" ./... |
        jq -r --arg module "$module" --arg source_dir "$source_dir" '
            select(.Module?.Path == $module) | .Dir as $dir |
            (.GoFiles[]?, .CgoFiles[]?, .CFiles[]?, .SFiles[]?, .CXXFiles[]?, .HFiles[]?, .SysoFiles[]?, .EmbedFiles[]?) |
            ($dir | ltrimstr($source_dir + "/")) + "/" + .'
}

{
    for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
        GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0 list_files
        GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=1 list_files -race
    done
} > "$scratch/files"

generated="$scratch/rclone"
mkdir "$generated"
install -m 0644 "$source_dir/go.mod" "$source_dir/COPYING" "$generated/"
LC_ALL=C sort -u "$scratch/files" | while IFS= read -r path; do
    mkdir -p "$generated/$(dirname -- "$path")"
    install -m 0644 "$source_dir/$path" "$generated/$path"
done

# Phase 2 storage backends must be present in the generated subset. Their
# imports live in internal/provider/rclone_backend.go; this guard catches a
# future import removal or a stale go.mod before packaging.
for backend in box azureblob seafile; do
    if [[ ! -d "$generated/backend/$backend" ]]; then
        printf 'Required rclone backend missing from generated subset: %s\n' "$backend" >&2
        exit 1
    fi
done

patch -d "$generated" -p1 -F 0 -i "$repo_dir/scripts/rclone-v1.76.0-proxy.patch"

if ! grep -Fq 'func (o *Object) RemoveIfETag' "$generated/backend/azureblob/azureblob.go"; then
    printf 'Azure conditional move patch was not applied\n' >&2
    exit 1
fi

# The upstream JWT helper logs the full token endpoint response body at debug
# level. Keep the log useful for diagnostics without exposing access tokens.
sed -i 's/fs\.Debugf(nil, "jwtutil: Response Body: %q", bodyString)/fs.Debugf(nil, "jwtutil: Response Body: %d bytes", len(bodyBytes))/' \
    "$generated/lib/jwtutil/jwtutil.go"
if grep -Fq 'jwtutil: Response Body: %q' "$generated/lib/jwtutil/jwtutil.go"; then
    printf 'Failed to redact rclone JWT token response log\n' >&2
    exit 1
fi
if ! grep -Fq 'jwtutil: Response Body: %d bytes' "$generated/lib/jwtutil/jwtutil.go"; then
    printf 'rclone JWT token log format changed; update the redaction\n' >&2
    exit 1
fi

mkdir "$output_dir"
cp -R "$generated/." "$output_dir/"
