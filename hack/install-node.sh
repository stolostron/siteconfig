#!/bin/bash
set -euo pipefail

version=${1:?Missing Node version}
dist=${2:?Missing Node distribution}
dest=${3:?Missing installation directory}

ready() {
    local dir="$1"
    [[ -x "$dir/bin/node" && -x "$dir/bin/npx" ]]
}

if ready "$dest"; then
    exit 0
fi

checksums="$(dirname "$0")/node-checksums.txt"
expected=$(awk -v file="$dist.tar.xz" '$2 == file {print $1}' "$checksums")
if [[ "$dist" != "node-$version-"* || ! "$expected" =~ ^[0-9a-f]{64}$ ]]; then
    echo "No unique SHA-256 pin for $dist.tar.xz ($version) in $checksums" >&2
    exit 1
fi

echo "Downloading Node $version"
parent=$(dirname "$dest")
mkdir -p "$parent"
tmp=$(mktemp -d "$parent/.node.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT

curl --proto '=https' --proto-redir '=https' -fsSL \
    "https://nodejs.org/dist/$version/$dist.tar.xz" -o "$tmp/node.tar.xz"
if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum < "$tmp/node.tar.xz")
else
    actual=$(shasum -a 256 < "$tmp/node.tar.xz")
fi
if [[ "${actual%% *}" != "$expected" ]]; then
    echo "SHA-256 mismatch for $dist.tar.xz" >&2
    exit 1
fi

staged="$tmp/$(basename "$dest")"
mkdir "$staged"
tar -xJ -C "$staged" --strip-components=1 -f "$tmp/node.tar.xz"
if ! ready "$staged"; then
    echo "Node archive missing executable node or npx" >&2
    exit 1
fi

# Rename within one filesystem. Target the parent to avoid nesting the
# staged directory inside an installation published by another build.
if ! mv "$staged" "$parent/" 2>"$tmp/mv.err"; then
    ready "$dest" || cat "$tmp/mv.err" >&2
fi
if ! ready "$dest"; then
    echo "Incomplete Node installation at $dest. Move it aside and retry." >&2
    exit 1
fi
