#!/bin/bash
# Runs markdownlint-cli2 on enhancement proposal docs.
#
# Follows the same pattern as hack/bashate.sh: downloads a pinned tool version
# into a temporary directory, runs it, and cleans up on exit.  The Go CI builder
# image (stolostron/builder:go1.26-linux) does not ship Node.js, so a standalone
# Node.js binary is fetched to run markdownlint-cli2 without any global
# installation.
#
# Supported platform: Linux x86_64 only (the Prow CI builder).
# If node/npm are already on PATH (e.g. a nodejs builder or local dev with
# Node installed), the bootstrap download is skipped.

MARKDOWNLINT_CLI2_VERSION="0.17.2"

# Node.js 22 LTS (Jod).  Update the version and hash together.
# The hash is the SHA-256 of node-v${NODE_VERSION}-linux-x64.tar.xz from
# https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt, which is GPG-signed
# by the Node.js release team.  To update:
#   wget https://nodejs.org/dist/vNEW/SHASUMS256.txt
#   grep linux-x64.tar.xz SHASUMS256.txt
NODE_VERSION="22.24.0"
NODE_SHA256="d97f6cf3dcda8aac8401ffc168b0e6b6debb387a10816752e40e4bc88de33fa2"

rootdir=$(git rev-parse --show-toplevel)
if [ -z "${rootdir}" ]; then
    echo "Failed to determine top level directory" >&2
    exit 1
fi

cd "${rootdir}" || exit 1

WORKDIR=$(mktemp --tmpdir -d markdownlint.XXXXXX) || {
    echo "Failed to create working directory" >&2
    exit 1
}

function cleanup {
    rm -rf "${WORKDIR}"
}
trap cleanup EXIT

function fatal {
    echo "ERROR: $*" >&2
    exit 1
}

# --- Ensure node and npm are available ---
if command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1; then
    echo "Using node $(node --version) and npm $(npm --version) from PATH"
else
    # Bootstrap: download a verified Node.js for Linux x86_64.
    if [[ "$(uname -s)" != "Linux" ]] || [[ "$(uname -m)" != "x86_64" ]]; then
        fatal "Node.js bootstrap requires Linux x86_64; install node and npm manually on $(uname -sm)"
    fi

    tarball="node-v${NODE_VERSION}-linux-x64.tar.xz"
    url="https://nodejs.org/dist/v${NODE_VERSION}/${tarball}"
    archive="${WORKDIR}/${tarball}"

    echo "Downloading Node.js v${NODE_VERSION} for markdownlint-cli2..."
    wget -q -O "${archive}" "${url}" \
        --timeout=30 --tries=3 --waitretry=2 \
        || fatal "Failed to download Node.js from ${url}"

    # Verify integrity before extracting or executing anything.
    echo "${NODE_SHA256}  ${archive}" | sha256sum --check --strict --quiet \
        || fatal "SHA-256 checksum verification failed for ${tarball}"

    tar -xJf "${archive}" -C "${WORKDIR}" --strip-components=1 \
        || fatal "Failed to extract Node.js archive"
    rm -f "${archive}"

    export PATH="${WORKDIR}/bin:${PATH}"
fi

# Keep all npm state inside the temp directory.
export npm_config_cache="${WORKDIR}/npm-cache"

# --- Deterministic install from committed lockfile ---
# Copy the manifest and lockfile into an isolated temp directory so that
# npm ci writes node_modules there, not in the source tree.
cp hack/markdownlint-package.json "${WORKDIR}/package.json"
cp hack/markdownlint-package-lock.json "${WORKDIR}/package-lock.json"

echo "Installing markdownlint-cli2@${MARKDOWNLINT_CLI2_VERSION}..."
npm ci \
    --prefix "${WORKDIR}" \
    --ignore-scripts \
    --no-audit \
    --no-fund \
    --fetch-timeout=30000 \
    --fetch-retries=2 \
    || fatal "Failed to install markdownlint-cli2"

# --- Run the linter ---
echo "Running markdownlint-cli2 v${MARKDOWNLINT_CLI2_VERSION}..."
"${WORKDIR}/node_modules/.bin/markdownlint-cli2" 'docs/enhancements/*.md'
ret=$?

if [ $ret -eq 0 ]; then
    echo "All markdown checks passed successfully"
    exit 0
else
    echo "Markdown lint failed. See error messages above."
    exit 1
fi
