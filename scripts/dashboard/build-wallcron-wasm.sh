#!/bin/sh
# Builds the dashboard schedule preview WebAssembly bundle into
# dashboard/public/wasm/ (or the directory given as $1, resolved
# relative to the caller's working directory, for the dashboard
# Docker build stage).
#
# The bundle is the wallcron library compiled to WebAssembly through
# cmd/wallcron-wasm, so the dashboard preview runs the same schedule
# engine as the server. The wallcron version is read from go.mod via
# `go list -m`, never pinned here: upgrading wallcron in go.mod is
# the only step, and the next dashboard build picks it up. The
# manifest records that version alongside the content-hashed asset
# names, so a stale or mismatched bundle is identifiable from the
# served files alone.
#
# Output is generated and gitignored. Run via `make dashboard/wasm`;
# the dashboard Docker image and CI run the same script.
set -eu

# Resolve a relative output directory against the caller's working
# directory before changing to the repository root, so the script
# writes where the caller named, not where it happens to live.
if [ $# -ge 1 ] && [ -n "$1" ]; then
    case "$1" in
        /*) out_dir=$1 ;;
        *) out_dir=$PWD/$1 ;;
    esac
else
    out_dir=
fi
cd "$(dirname "$0")/../.."
out_dir=${out_dir:-dashboard/public/wasm}
mkdir -p "$out_dir"

command -v go > /dev/null 2>&1 || {
    echo "build-wallcron-wasm: go is not installed; the dashboard preview bundle needs the Go version in go.mod" >&2
    exit 1
}

version=$(go list -m -f '{{.Version}}' github.com/hitesh22rana/wallcron)
if [ -z "$version" ]; then
    echo "build-wallcron-wasm: could not read the wallcron version from go.mod" >&2
    exit 1
fi

# sha256sum on Linux, shasum on macOS.
hash_file() {
    if command -v sha256sum > /dev/null 2>&1; then
        sha256sum "$1" | cut -c1-16
    else
        shasum -a 256 "$1" | cut -c1-16
    fi
}

tmp_wasm="$out_dir/.wallcron.wasm.tmp.$$"
tmp_exec="$out_dir/.wasm_exec.js.tmp.$$"
tmp_manifest="$out_dir/.manifest.json.tmp.$$"
trap 'rm -f "$tmp_wasm" "$tmp_exec" "$tmp_manifest"' EXIT INT TERM
# -s -w keeps the download as small as a Go WebAssembly binary with
# embedded timezone data gets; it is lazy-loaded in a worker, off the
# main thread, only when a schedule form first previews.
CGO_ENABLED=0 GOOS=js GOARCH=wasm go build -trimpath -ldflags "-s -w" \
    -o "$tmp_wasm" ./cmd/wallcron-wasm
wasm_name="wallcron.$(hash_file "$tmp_wasm").wasm"
mv "$tmp_wasm" "$out_dir/$wasm_name"

# wasm_exec.js must match the Go toolchain that built the binary, so
# it is copied from GOROOT at build time, never committed or pinned.
# Copied to a temporary name and renamed, like the binary, so the
# manifest never names a partially written asset.
goroot=$(go env GOROOT)
exec_src="$goroot/lib/wasm/wasm_exec.js"
exec_name="wasm_exec.$(hash_file "$exec_src").js"
cp "$exec_src" "$tmp_exec"
mv "$tmp_exec" "$out_dir/$exec_name"

# The manifest is written to a temporary file in the same directory
# and renamed over manifest.json, so a reader never sees a partial
# manifest and a failed build leaves the previous manifest naming
# the previous, still present assets. Paths are site-root absolute:
# the worker fetches the manifest from /wasm/manifest.json.
printf '{\n  "wallcronVersion": "%s",\n  "wasm": "/wasm/%s",\n  "wasmExec": "/wasm/%s"\n}\n' \
    "$version" "$wasm_name" "$exec_name" > "$tmp_manifest"
mv "$tmp_manifest" "$out_dir/manifest.json"
trap - EXIT INT TERM

# Drop hashed assets from earlier builds only after the new manifest
# is in place, so the served directory holds exactly what the
# manifest names and a failed build never deletes the assets the
# surviving manifest still points at.
for stale in "$out_dir"/wallcron.*.wasm "$out_dir"/wasm_exec.*.js; do
    [ -e "$stale" ] || continue
    case "$stale" in
        "$out_dir/$wasm_name" | "$out_dir/$exec_name") ;;
        *) rm -f "$stale" ;;
    esac
done

echo "build-wallcron-wasm: wallcron $version -> $out_dir/$wasm_name, $out_dir/$exec_name, $out_dir/manifest.json"
