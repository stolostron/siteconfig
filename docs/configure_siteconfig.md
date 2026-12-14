# Configuring SiteConfig Operator

This guide provides instructions for configuring the SiteConfig Operator.
The SiteConfig Operator relies on a ConfigMap to define key parameters that influence its behavior,
such as whether reinstallation operations are allowed and the the maximum number of ClusterInstance resources
that can be reconciled concurrently.

## Configuration overview

The SiteConfig Operator configuration is stored in a ConfigMap named **`siteconfig-operator-configuration`**.
This ConfigMap must reside in the same namespace where the SiteConfig Operator is running.

Key configuration options include:
- **`allowReinstalls`**: Specifies whether reinstallation operations are permitted.
- **`maxConcurrentReconciles`**: Determines the maximum number of concurrent reconcile operations.

**Note**: Changing `maxConcurrentReconciles` requires restarting the SiteConfig manager pod.

---

## Creating the configuration ConfigMap

If the configuration ConfigMap does not already exist, follow these steps to create it:

1. **Ensure you are targeting the correct namespace:**
   ```sh
   NAMESPACE=<siteconfig-operator-namespace>
   ```

2. **Create the ConfigMap with desired values:**
   ```sh
   cat <<EOF | oc apply -f -
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: siteconfig-operator-configuration
     namespace: $NAMESPACE
   data:
     allowReinstalls: "false"
     maxConcurrentReconciles: "1"
   EOF
   ```

This will create the ConfigMap with reinstall disabled.

---

## Updating the configuration

To modify the configuration, use the `oc patch` command to update the ConfigMap:

1. **Update the `allowReinstalls` setting:**
   ```sh
   oc patch configmap siteconfig-operator-configuration \
     -n $NAMESPACE \
     --type=json \
     -p '[{"op": "replace", "path": "/data/allowReinstalls", "value": "true"}]'
   ```

2. **Update the `maxConcurrentReconciles` setting:**
   ```sh
   oc patch configmap siteconfig-operator-configuration \
     -n $NAMESPACE \
     --type=json \
     -p '[{"op": "replace", "path": "/data/maxConcurrentReconciles", "value": "10"}]'
   ```

   **Important**: If you modify `maxConcurrentReconciles`, you must restart the SiteConfig manager pod for the
   changes to take effect.

---

## Restarting the SiteConfig manager pod

To apply a `maxConcurrentReconciles` change, restart the SiteConfig Operator pod:

```sh
oc rollout restart deployment -n $NAMESPACE siteconfig-controller-manager
```

   The Operator's deployment will automatically recreate the pod.

---

## Verifying the Configuration

After updating the ConfigMap or restarting the pod:
1. **Check the ConfigMap data:**
   ```sh
   oc get configmap siteconfig-operator-configuration -n $NAMESPACE -o yaml
   ```

2. **Ensure the Operator is using the new configuration:**
   Review the Operator logs to confirm the updated configuration:
   ```sh
   oc logs -n $NAMESPACE --selector app.kubernetes.io/name=siteconfig-controller --follow
   ```

---

## Troubleshooting

- If the ConfigMap is missing, the SiteConfig Operator will recreate it with default values.
Check the Operator logs for relevant messages.
- Ensure the ConfigMap name is **`siteconfig-operator-configuration`** and is located in the correct namespace.

## Shared extra-manifest ConfigMaps (proposal implementation)

The operator creates `siteconfig-shared-resources` for extra-manifest ConfigMaps
shared by multiple ClusterInstances. The namespace is created even when no
ClusterInstance uses it; users create the shared ConfigMaps themselves. See the
[two-cluster sample](../config/samples/shared-extra-manifests/README.md) for YAML,
verification commands, and the distinction between hub copies and spoke resources.
Create the source ConfigMaps there and refer to them explicitly:

```yaml
spec:
  extraManifestsRefs:
    - name: common-manifests-v1
      namespace: siteconfig-shared-resources
    - name: cluster-specific-manifests
```

A reference without a namespace remains local to the ClusterInstance namespace.
Shared references require `spec.clusterName` to equal the ClusterInstance namespace.
Shared references support ConfigMaps only. Sharing Secret objects, including hub
pull secrets or Secrets destined for spokes, is outside this feature's scope.
The operator creates an owned copy of each shared ConfigMap in that namespace;
installer templates consume the local copy. Existing user-owned ConfigMaps with
the same name are rejected rather than overwritten.

The `SharedManifestSync` controller propagates source `data` and `binaryData`
changes to existing managed copies, including after provisioning. It does not
change ClusterInstance generation or render/apply installer resources. A write
happens when that content differs. `resourceVersion` is not compared to decide
whether a copy is current, and a conflicting update retries after reading the
source again. Metadata-only source edits do not rewrite identical copies. The
`source-resource-version` annotation records the source resourceVersion observed
at the last content copy or synchronization; metadata-only source edits do not
advance it. `initial-resource-version` records copy creation and is preserved by
sync. A copy first created after installation does not describe what was
installed originally.

Sync updates a copy that has the managed-copy label and this ClusterInstance as
its controller owner. The `source-namespace` annotation is not required for that
update. Deleting an obsolete copy still requires the managed-copy label, that
controller owner reference, and `source-namespace: siteconfig-shared-resources`.

Only the source name, data, and binaryData are copied. Source labels and annotations,
including GitOps tracking metadata, are never propagated during creation, sync, or
reinstall. The operator adds its own ownership and provenance metadata to each copy.

Content propagation continues during provisioning and while installation is held.
If the source changes after the copy is created, the installer may consume newer
content than `initial-resource-version` records. This is expected behavior; that
annotation is not proof of the content installed on the spoke.

After successful installation, users can add, replace, remove, or reorder
`extraManifestsRefs` without reinstalling. The operator creates and synchronizes the
selected shared copies, then deletes obsolete managed copies only after successful
reconciliation. Ownership and deletion preconditions protect unrelated ConfigMaps.
A managed shared copy cannot be reused as a local reference; create a distinct
user-owned local ConfigMap for that transition. Spec changes remain blocked during
active provisioning.

Reference changes flow through normal template rendering and dry-run validation.
SiteConfig does not special-case installer fields. If an installer webhook rejects
a change, the ClusterInstance update persists, but reconciliation reports
`RenderedTemplatesValidated=False`. Selected shared copies are created before
this validation; obsolete copies are only removed after successful reconciliation.
Users can choose to:

- Revert the reference changes.
- Keep the changes and accept the dry-run error, while day-N policy consumes the
  current ClusterInstance references and synchronized copies.
- Suppress the rejecting manifest using `spec.suppressedManifests`, for example:

  ```yaml
  spec:
    suppressedManifests:
      - AgentClusterInstall
  ```

Use `ImageClusterInstall` for the image-based installer if that resource rejects
the change. Preserve any existing suppression entries. Suppression skips validation
and apply of the entire selected manifest, leaving the existing resource in place.
**Remove the installer suppression before reinstalling** so the installer resource
can be reconciled using the current references.
Also ensure `ManagedCluster` is not suppressed: reimport requires a successfully
rendered ManagedCluster entry in ClusterInstance status, and can stall without it.

Both Assisted Installer and IBI reject rendered reference changes after installation.
Suppressing the rejecting installer manifest allows ClusterInstance reconciliation
and shared-copy synchronization to continue; it does not change the installer's
own update rules.

Sync stops at the hub copy: ACM policy/TALM must drive changes to an already-installed
spoke. Policies must follow the current ClusterInstance references, rather than the
installer references. In the intended workflow, policy runs in inform mode
and TALM controls progressive enforcement. Configure the extra-manifests policy
and TALM on the hub before relying on day-2 propagation.

A missing shared source leaves existing copies intact and emits warning events.
Manual edits, updates, or deletions of copied ConfigMaps are unsupported. Edit the
shared source instead. Managed content is overwritten on a subsequent source
reconciliation, and obsolete managed copies can be removed during normal cleanup.
There is no watch on the copies, so manual edits do not trigger prompt repair.

Automatic recovery of missing copies, including on operator startup or hub restore,
is outside this enhancement's scope. Source synchronization only updates existing
managed copies; it does not recreate missing ones. The controller-runtime cache
resync (10 hours by default) is not a recovery pass: `SharedManifestSync` skips
missing copies, and the `ClusterInstance` controller pre-empts when
`observedGeneration` matches `generation`. Normal `ClusterInstance` reconciliation
can create copies when it proceeds past the generation/restore guards. Use the
manual procedure below to restore a copy without changing the `ClusterInstance`
spec.

An existing copy that carries the `managed-copy` label but no owner references is
adopted automatically on the next `ClusterInstance` reconciliation that proceeds
past the generation/restore guards. Adoption sets the controller owner reference
and rewrites content and all three provenance annotations from the current shared
source; `initial-resource-version` is reset to the target source version, treating
adoption like creation. `SharedManifestSync` never adopts an ownerless copy; it
skips it until reconciliation adopts it. Use the manual procedure below when
reconciliation cannot proceed or the copy is missing; that procedure preserves
the historical `initial-resource-version`.

Referenced shared sources receive `cluster.open-cluster-management.io/backup`.
Copies do not inherit that label. Backup selection must be verified with the
deployed ACM configuration; automatic reconstruction of missing copies after
restore is not provided by this feature.

### Restore a missing or deleted managed copy

Automatic recovery of missing copies remains out of scope. For an installed
`ClusterInstance`, an administrator can restore a managed copy without changing
the `ClusterInstance` spec or triggering a Day-1 re-render.

1. Confirm the shared source exists and is current:

   ```bash
   oc get configmap <source-name> -n siteconfig-shared-resources
   ```

2. Capture the source content and resourceVersion, and the target
   `ClusterInstance` UID:

   ```bash
   oc get configmap <source-name> -n siteconfig-shared-resources -o yaml
   oc get configmap <source-name> -n siteconfig-shared-resources \
     -o jsonpath='{.metadata.resourceVersion}'
   oc get clusterinstance <cluster-instance> -n <namespace> \
     -o jsonpath='{.metadata.uid}'
   ```

3. For an existing migrated copy that was not adopted automatically (for example,
   reconciliation is pre-empted by `observedGeneration`), first verify that the
   target ClusterInstance references this shared source, the copy has the
   managed-copy label and correct source namespace, and it has **no owner
   references**. Stop if another object owns it or its provenance is uncertain.
   Do not adopt a user-owned ConfigMap.

   Restore content and provenance from one target-source snapshot together with
   ownership. Synchronization compares content, so an old-hub
   `source-resource-version` does not block a later content update. Setting the
   target content and `source-resource-version` together makes the copy current
   immediately and preserves `initial-resource-version`.
   With `jq` installed, substitute the names below:

   ```bash
   recovery_dir=$(mktemp -d)
   oc get configmap <source-name> -n siteconfig-shared-resources -o json > "$recovery_dir/source.json"
   oc get clusterinstance <cluster-instance> -n <namespace> -o json > "$recovery_dir/ci.json"
   oc get configmap <source-name> -n <namespace> -o json > "$recovery_dir/copy.json"
   jq --slurpfile source "$recovery_dir/source.json" --slurpfile ci "$recovery_dir/ci.json" '
     if .metadata.labels["siteconfig.open-cluster-management.io/managed-copy"] != "true"
       or .metadata.annotations["siteconfig.open-cluster-management.io/source-namespace"] != "siteconfig-shared-resources"
       or ((.metadata.ownerReferences // []) | length) != 0
       or .metadata.name != $source[0].metadata.name
       or .metadata.namespace != $ci[0].metadata.namespace
       or ([ $ci[0].spec.extraManifestsRefs[]? |
             select(.name == $source[0].metadata.name and .namespace == "siteconfig-shared-resources") ] | length) == 0
     then error("copy is not eligible for manual adoption") else . end |
     .data = ($source[0].data // {}) |
     .binaryData = ($source[0].binaryData // {}) |
     .metadata.annotations["siteconfig.open-cluster-management.io/source-resource-version"] = $source[0].metadata.resourceVersion |
     .metadata.ownerReferences = [{apiVersion: $ci[0].apiVersion, kind: "ClusterInstance",
       name: $ci[0].metadata.name, uid: $ci[0].metadata.uid,
       controller: true, blockOwnerDeletion: true}]
   ' "$recovery_dir/copy.json" > "$recovery_dir/restored.json" &&
     oc replace -f "$recovery_dir/restored.json"
   ```

   The replacement retains the copy's resourceVersion, so a concurrent copy update
   produces a conflict; inspect and repeat from fresh snapshots instead of forcing
   the update. It preserves `initial-resource-version` as historical provenance,
   not as a target-hub version. Verify a subsequent target source update propagates.

4. If the copy is missing, create it from one source snapshot's `data`, `binaryData`,
   and resourceVersion:

   ```yaml
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: <source-name>
     namespace: <namespace>
     labels:
       siteconfig.open-cluster-management.io/managed-copy: "true"
     annotations:
       siteconfig.open-cluster-management.io/source-namespace: siteconfig-shared-resources
       siteconfig.open-cluster-management.io/source-resource-version: "<source-resourceVersion>"
       siteconfig.open-cluster-management.io/initial-resource-version: "<source-resourceVersion>"
     ownerReferences:
       - apiVersion: siteconfig.open-cluster-management.io/v1alpha1
         kind: ClusterInstance
         name: <cluster-instance>
         uid: <cluster-instance-uid>
         controller: true
         blockOwnerDeletion: true
   data:
     # copy the source data verbatim
   binaryData:
     # copy the source binaryData verbatim
   ```

   Create it (an existing object causes a conflict instead of being overwritten):

   ```bash
   oc create -f <copy>.yaml
   ```

5. Verify the copy and its ownership:

   ```bash
   oc get configmap <source-name> -n <namespace> -o yaml
   oc get clusterinstance <cluster-instance> -n <namespace> -o yaml
   ```

   Confirm the `managed-copy` label, source namespace/version annotations, target
   `ClusterInstance` UID in the controller owner reference, and matching
   `data`/`binaryData`. Do not change the `ClusterInstance` spec.

6. Source changes continue through normal synchronization; manual edits to the
   copy remain unsupported and may be overwritten.

Do not use a user-owned ConfigMap for this procedure. If the copy has a different
controller owner or is not a SiteConfig-managed copy, stop and investigate rather
than overwriting it.

The shared namespace receives `pod-security.kubernetes.io/enforce: restricted`
and the operator managed-by label on creation and startup. An existing namespace
with this name is managed only when it already carries
`app.kubernetes.io/managed-by: siteconfig-operator`; otherwise the operator refuses
to adopt it and reports an error. A shared reference also fails validation, and
synchronization stops with a warning event, while the namespace exists without
that label, so a self-provisioned namespace with this name cannot supply manifests
to spokes. Runtime label edits are not watched; startup restores these labels.
Namespace recreation waits for a terminating namespace to disappear.

Sync uses a fixed concurrency of `4` source reconciliations.

The operator recognizes only `siteconfig-shared-resources`;
`openshift-siteconfig-resources` is not an alias. Objects in that namespace are
not migrated, moved, or deleted by the operator.

### Upgrade, downgrade, and uninstall

Install the matching operator and CRD before using namespaced references. Existing
local references with non-empty names continue to work; empty or omitted names
must be corrected before upgrading to the stricter schema.

Downgrading stops shared-content synchronization. Before removing
namespace support, preserve source inputs and migrate references to explicitly
user-owned local ConfigMaps compatible with the older operator. Do not just remove
`namespace` from a reference to an operator-managed copy: the current validator
rejects that ambiguous transition. Post-install reference changes can also be
rejected by the downstream installer. Validate the migration on the target installer
or use its supported reinstall workflow before downgrading; this feature does not
provide an automatic in-place downgrade for installed shared-reference users.

`make undeploy` removes the operator but keeps the CRDs, ClusterInstances, the
shared namespace, and its user-created ConfigMaps. Administrators may remove the
namespace and sources manually after confirming no remaining consumers need them.
Copies remain owned by their ClusterInstances and are garbage-collected only when
those owners are removed.

`make uninstall` also deletes the SiteConfig CRDs, which deletes every
ClusterInstance of that kind; their owned copies are then garbage-collected. The
shared namespace and its ConfigMaps are not owned by a CRD and remain until
removed manually.

### Manual cleanup after ACM/MCE uninstall

`siteconfig-shared-resources` is a shared, operator-managed namespace, not a
per-cluster namespace. It intentionally survives ClusterInstance deletion and
ACM/MCE uninstall because it may contain user-created source ConfigMaps, and
ClusterInstance custom resources may still reference it. While the operator is
running, `NamespaceMonitor` recreates the namespace if it is deleted.

To remove the shared namespace as part of a complete teardown:

1. Back up any source ConfigMaps that you need to keep:

   ```sh
   oc get configmap -n siteconfig-shared-resources -o yaml > siteconfig-shared-resources-backup.yaml
   ```

2. Delete the ClusterInstances, or the SiteConfig CRD, while the SiteConfig
   operator is still running so their finalizers clean up owned resources and
   per-cluster copies:

   ```sh
   oc delete clusterinstance -A --all
   # or:
   oc delete crd clusterinstances.siteconfig.open-cluster-management.io
   ```

3. Uninstall ACM/MCE: delete the MCH/MCE resource first, then the operator/CSV.

4. Confirm the SiteConfig operator/CSV is gone. If it is still running,
   `NamespaceMonitor` can recreate the namespace after deletion.

5. Delete the shared namespace:

   ```sh
   oc delete namespace siteconfig-shared-resources
   ```

6. Verify that the namespace and its ConfigMaps are gone:

   ```sh
   oc get namespace siteconfig-shared-resources
   oc get configmap -n siteconfig-shared-resources
   ```

Deleting the namespace deletes the user-created source ConfigMaps in it. If
ClusterInstances remain, they lose the shared sources used for future
reconciliation; keep or back up the source ConfigMaps first.
