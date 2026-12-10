#!/bin/bash

set -euo pipefail

NAMESPACE="${SHARED_RESOURCES_NAMESPACE:-siteconfig-shared-resources}"
KUBECTL="${KUBECTL:-kubectl}"
FORCE="${FORCE:-false}"
CLUSTERINSTANCE_CRD="${CLUSTERINSTANCE_CRD:-clusterinstances.siteconfig.open-cluster-management.io}"

for arg in "$@"; do
    case "${arg}" in
        --force)
            FORCE=true
            ;;
        *)
            echo "unknown argument: ${arg}" >&2
            exit 2
            ;;
    esac
done

namespace_info=$("${KUBECTL}" get namespace "${NAMESPACE}" --ignore-not-found \
    -o jsonpath='{.metadata.name}{"|"}{.metadata.labels.app\.kubernetes\.io/managed-by}' 2>/dev/null) || {
    echo "Refusing to continue: failed to read namespace ${NAMESPACE}." >&2
    exit 1
}
if [ -z "${namespace_info}" ]; then
    echo "Namespace ${NAMESPACE} does not exist; nothing to clean up."
    exit 0
fi

managed_by=${namespace_info#*|}
if [ "${managed_by}" != "siteconfig-operator" ]; then
    echo "Refusing to delete ${NAMESPACE}: it is not managed by the SiteConfig operator." >&2
    exit 1
fi

if [ "${FORCE}" != "true" ]; then
    operator_deployments=$("${KUBECTL}" get deployments --all-namespaces \
        -l app.kubernetes.io/name=siteconfig-controller --ignore-not-found -o name 2>/dev/null) || {
        echo "Refusing to continue: failed to check for running SiteConfig operator deployments." >&2
        exit 1
    }
    if [ -n "${operator_deployments}" ]; then
        echo "Refusing to delete ${NAMESPACE}: the SiteConfig operator is still running." >&2
        echo "Uninstall the operator first, or re-run with --force (or FORCE=true with make) after confirming it is gone." >&2
        exit 1
    fi

    clusterinstance_crd=$("${KUBECTL}" get crd "${CLUSTERINSTANCE_CRD}" --ignore-not-found -o name 2>/dev/null) || {
        echo "Refusing to continue: failed to check for the ClusterInstance CRD." >&2
        exit 1
    }
    if [ -n "${clusterinstance_crd}" ]; then
        cluster_instances=$("${KUBECTL}" get "${CLUSTERINSTANCE_CRD}" --all-namespaces --ignore-not-found -o name 2>/dev/null) || {
            echo "Refusing to continue: failed to list ClusterInstances." >&2
            exit 1
        }
        if [ -n "${cluster_instances}" ]; then
            echo "Refusing to delete ${NAMESPACE}: ClusterInstances still reference shared sources." >&2
            echo "Remove the ClusterInstances first, or re-run with --force (or FORCE=true with make) after confirming they are gone." >&2
            exit 1
        fi
    fi
fi

echo "Deleting namespace ${NAMESPACE} and every ConfigMap in it."
"${KUBECTL}" delete namespace "${NAMESPACE}" --ignore-not-found
