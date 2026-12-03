#!/bin/bash
# Copyright 2026 Red Hat, Inc.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
tool_test_dir=$(mktemp -d)

function cleanup {
    rm -rf "${tool_test_dir}"
}
trap cleanup EXIT

function assert_executable {
    local tool_path="$1"
    if [[ ! -x "${tool_path}" ]]; then
        echo "Expected the requested tool to be installed at ${tool_path}" >&2
        exit 1
    fi
}

# Exercise every go-get-tool caller with an overridden LOCALBIN. These installs
# must not silently reuse or overwrite the tools in the repository's bin dir.
make -C "${repo_root}" envtest controller-gen mockgen LOCALBIN="${tool_test_dir}/tools"
for tool_name in setup-envtest controller-gen mockgen; do
    assert_executable "${tool_test_dir}/tools/${tool_name}"
done

# A direct ENVTEST override must work independently of LOCALBIN.
make -C "${repo_root}" envtest ENVTEST="${tool_test_dir}/override/custom-envtest"
assert_executable "${tool_test_dir}/override/custom-envtest"

# A failed or empty asset selection must stop before go test is invoked. A
# successful selection must be exported unchanged to the test process.
real_go=$(command -v go)
export TOOL_TEST_REAL_GO="${real_go}"
export TOOL_TEST_GO_CALLED="${tool_test_dir}/go-test-called"
export TOOL_TEST_ASSETS="${tool_test_dir}/selected-assets"
mkdir -p "${tool_test_dir}/fake-bin"
cat > "${tool_test_dir}/fake-bin/go" <<'GO'
#!/bin/bash
set -euo pipefail
if [[ "$1" == test ]]; then
    printf '%s' "${KUBEBUILDER_ASSETS-unset}" > "${TOOL_TEST_GO_CALLED}"
    exit 0
fi
exec "${TOOL_TEST_REAL_GO}" "$@"
GO
cat > "${tool_test_dir}/fake-envtest" <<'ENVTEST'
#!/bin/bash
set -euo pipefail
case "${TOOL_TEST_ASSET_MODE}" in
    failure) exit 42 ;;
    empty) exit 0 ;;
    success) printf '%s\n' "${TOOL_TEST_ASSETS}" ;;
esac
ENVTEST
chmod +x "${tool_test_dir}/fake-bin/go" "${tool_test_dir}/fake-envtest"

for asset_mode in failure empty success; do
    rm -f "${TOOL_TEST_GO_CALLED}"
    export TOOL_TEST_ASSET_MODE="${asset_mode}"
    if PATH="${tool_test_dir}/fake-bin:${PATH}" make -C "${repo_root}" test-envtest \
        ENVTEST="${tool_test_dir}/fake-envtest" LOCALBIN="${tool_test_dir}/tools" \
        ENVTEST_K8S_VERSION=1.36 ENVTEST_VERSION=release-0.24; then
        if [[ "${asset_mode}" != success ]]; then
            echo "test-envtest must fail when asset selection is ${asset_mode}" >&2
            exit 1
        fi
        if [[ ! -f "${TOOL_TEST_GO_CALLED}" ]] || \
            [[ "$(cat "${TOOL_TEST_GO_CALLED}")" != "${TOOL_TEST_ASSETS}" ]]; then
            echo "go test did not receive the selected envtest assets" >&2
            exit 1
        fi
    elif [[ "${asset_mode}" == success ]]; then
        echo "test-envtest failed despite successful asset selection" >&2
        exit 1
    fi
    if [[ "${asset_mode}" != success && -e "${TOOL_TEST_GO_CALLED}" ]]; then
        echo "go test ran after unsuccessful asset selection" >&2
        exit 1
    fi
done

echo "Go tool installation and envtest asset-selection checks passed"
