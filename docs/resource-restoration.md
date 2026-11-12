# Restoring pre-existing rendered resources

SiteConfig adopts a rendered resource if it already exists and is not claimed by
another ClusterInstance. When the ClusterInstance is deleted, or the resource is
pruned or cleaned up for reinstall, SiteConfig restores its own changes instead
of deleting the resource. This applies to eligible rendered resources, including
a BareMetalHost selected through `hostRef` in an inventory namespace.

Resources created by SiteConfig are still deleted normally. Resources already
carrying the same ClusterInstance ownership label without recovery annotations
retain their existing lifecycle behavior: there is no reliable original state to
recover for resources managed before this feature was installed. A resource
claimed by a different ClusterInstance is rejected before applying any changes.
Merely referencing a resource does not adopt it; SiteConfig must render it.

## Restoration exclusions

Configure the optional cluster-level `spec.restorationExclusions` list on the
ClusterInstance. Rules apply to both cluster-level and node-level rendered
resources, matching API group and Kind independently of API version:

```yaml
spec:
  restorationExclusions:
    - group: example.org
      kind: ExampleResource
    - group: metal3.io
      kind: BareMetalHost
      paths:
        - /spec/someField
        - /metadata/annotations/example.org~1*
```

Use `group: ""` for core resources. Omitting `paths` excludes the whole Kind:
SiteConfig applies and claims the resource without recovery annotations, then
deletes it during cleanup, retaining the existing behavior. A pre-existing
resource is not protected from deletion by opting out of restoration.

A nonempty `paths` list keeps adoption enabled but omits matching paths from
recovery tracking. Excluded values are applied normally and are not restored;
SSA omission can remove or default them. Other tracked values are restored and
the resource is released during cleanup. An explicitly empty `paths` list is
invalid. Rules are additive, and whole-Kind exclusions take precedence.

Filters use JSON Pointer escaping (`~0` for `~`, `~1` for `/`). Within a segment,
`*` matches zero or more characters; a complete `**` segment matches zero or more
path segments. Excluding a parent excludes its descendants. A filter matching
part of a list or atomic map excludes that entire tracked value.

**Core Secrets are never adopted**, regardless of user rules. They retain the
existing apply-and-delete behavior, preventing original Secret data from being
copied into recovery annotations exposed by diagnostic tools. Newly created
Secrets retain their normal lifecycle as well.

**Immutable core ConfigMaps use the normal apply-and-delete lifecycle too.**
If a ConfigMap is already immutable or its template sets `immutable: true`,
SiteConfig applies it using the normal lifecycle.
Existing recovery annotations may remain; cleanup skips restoration, logs a
warning, and deletes the ConfigMap after verifying ownership. This also applies
if admission makes an adopted ConfigMap immutable. Kubernetes still rejects
attempts to change the data of an already-immutable ConfigMap.

Adding a path exclusion drops matching saved baselines on the next apply or
cleanup. This is permanent: removing the rule later does not recover them.

Removing a path exclusion does not recover the value from before adoption. A
field gets a new baseline only when SiteConfig next changes it, and that
baseline is the live value immediately before that change: the value SiteConfig
had set, unless another writer changed it while it was excluded. Until then,
cleanup leaves the current value in place.

Whole-Kind exclusions govern new adoptions. An already-adopted resource keeps
its existing recovery lifecycle until released, even if a Kind exclusion is
added later, so a configuration change cannot unexpectedly authorize deletion.
Removing a whole-Kind exclusion does not adopt resources SiteConfig already
manages; they keep the apply-and-delete lifecycle.

## What is restored

SiteConfig records a field's value immediately before its first actual change,
including whether the field was absent. Subsequent reconciliation still uses
forced server-side apply (SSA): rendered values win while the ClusterInstance is
active, and the original baseline remains unchanged. A field first changed by a
later reconciliation gets its baseline at that time.

Removing a field from a template restores its baseline immediately and releases
it from recovery tracking. If a later template changes that field again,
SiteConfig captures a new baseline. BareMetalHost `spec.online` is the
exception: after power initialization SiteConfig omits it from later applies so
that the installer can manage power (see [BareMetalHost power
management](baremetalhost_power_management.md)). That omission neither restores
nor releases the field; its original value stays tracked and is restored during
cleanup. Values introduced by the API server rather than the template, such as
defaults inside an object the template added, are restored with the rest of the
resource during cleanup but are not restored on their own while the template is
unchanged. An initially equal value also remains intact if template omission
would otherwise remove it after another SSA manager relinquishes ownership.

Restoring a field whose original value was absent deletes it. If its map must
stay, because the template or another writer still uses it, the API server may
add a value straight back, such as a schema default. SiteConfig accepts that
value as restored. For example, removing a defaulted field from a template
leaves the default in place. Retiring a field removes a map SiteConfig
introduced only if the map held that field, is now empty, and is no longer
rendered; maps the template still renders are left alone.

Granular map entries, labels, and annotations are compared individually. Lists
and schema-defined atomic maps are restored as whole values. Changes to an
unrelated map entry survive restoration. Later changes within a tracked list or
atomic map are overwritten when that whole value is restored.
Status, finalizers, owner references, and other system metadata are not restored.
Templates adopting existing resources must not explicitly manage status,
finalizers, or owner references.

For example, if an inventory BMH has `spec.online: false` and SiteConfig renders
`true`, deletion restores `false`. BMO status updates and unrelated annotations
survive. Restoration overwrites later changes to tracked fields, including
expected changes made by collaborating controllers. There is no strict policy
or comparison with SiteConfig's last-applied values.

## Recovery annotations and verification

Two reserved annotations are stored on the adopted resource:

* `siteconfig.open-cluster-management.io/revert-patch` contains a versioned JSON
  recovery record: the ClusterInstance identity, API version, and original values.
  Despite its name, it is not an executable JSON Patch.
* `siteconfig.open-cluster-management.io/adopted` distinguishes adopted resources
  from created or legacy resources if their recovery record is lost.

Templates cannot set these annotations. The data has the resource's existing
access controls and backup lifecycle. It can contain original field values,
including credentials for resource kinds that carry them.

The record format is version 1. Field paths and parent-map paths are JSON
Pointer strings, with `~` and `/` in keys escaped as `~0` and `~1`. Original
values are stored directly. An omitted `original` means the field was absent;
explicit `null`, `false`, `0`, empty strings, objects, and
arrays remain present values. Optional `retiring` marks a field whose template
omission is being restored, and optional `implicit` marks a change introduced by
the API server rather than the template. Optional `parents` lists maps
introduced by SiteConfig, which are removed only if they end up empty. For
example:

```json
{
  "version": 1,
  "owner": "inventory_cluster",
  "apiVersion": "metal3.io/v1alpha1",
  "fields": [
    {"path": "/spec/online", "original": false},
    {"path": "/metadata/annotations/example.org~1added"}
  ]
}
```

The example illustrates field encoding; an actual adoption also tracks its
ownership label and any other modified fields. No applied values are stored.

Unsupported record versions are rejected rather than silently discarding recovery
data or permitting deletion.

An SSA dry-run computes schema-aware merging, defaults, and normalization. The
real SSA request stores the recovery record and rendered changes together, using
the observed resource version. A concurrent write makes the request fail and
retry with a fresh observation. Kubernetes annotation-size limits apply; an
oversized record rejects the apply atomically without changing the resource.
If the dry-run preview or the committed response is missing the ownership label,
adoption marker, or recovery record that was sent, for example because an
admission policy removed it, adoption reports a conflict instead of succeeding
without recovery data.

Restoration builds the baseline from the saved original values, regardless of
the tracked fields' current values. It first commits a conditional JSON Patch
that restores the fields while retaining the claim and full recovery record.
SiteConfig checks both the dry-run preview and the actual write response. If
admission changes the committed restoration differently from its preview, the
operation reports a conflict with the original baselines still available.

After verifying the committed values, a second conditional patch releases field
ownership and removes the `owned-by` label, `adopted` annotation, and
`revert-patch` annotation together. That patch uses the verified response's
resource version and the resource UID, so a concurrent write blocks release.
It is also previewed and its actual response checked. A failed or interrupted
release leaves the original record available for retry. If admission changes
that committed release differently from its preview, SiteConfig reports a
conflict, but the release is already persisted: the resource keeps the value
admission changed and no longer has a recovery record, so cleanup treats it as
released and that baseline cannot be restored.

The release is a separate write because the API server records the manager of
every write as the owner of the fields it changes; a single patch would leave
SiteConfig owning the restored values. Each adopted resource therefore costs up
to two dry-run and two committed patches at cleanup. Removing a field from a
template uses the same verified two-step write. Cleanup across multiple
resources is not a single transaction; normal sync-wave ordering still applies.

An adopted core ConfigMap that becomes immutable cannot have its data restored.
During cleanup, SiteConfig logs a warning and deletes it after verifying the
ClusterInstance ownership label, even if recovery annotations remain.

A field removed from a template is first marked for restoration while its current
value remains in the SSA request, keeping required fields valid. Field retirement
also verifies the committed baseline before releasing SSA ownership and dropping
that field's recovery tracking, including when the value is already restored.
An interrupted reconciliation finishes that retirement before applying further
changes. This partial restoration retains the claim, adoption marker, and
remaining recovery data while the CI manages the resource.

Final restoration leaves no ownership label or recovery annotations. If saving
ClusterInstance status subsequently fails, cleanup retries encounter an unowned
resource and remove it from the CI's tracking without deleting it. This uses the
existing ownership check; no completion record is needed. A subsequent adoption
starts a fresh baseline from the resource's then-current state.

Removing the ownership label hands an adopted resource back as it is. During
cleanup, SiteConfig then leaves its field values unchanged and only removes its
recovery annotations and SSA field ownership; it does not restore or delete the
resource. Invalid recovery data blocks this release. The label only has this
effect at cleanup: while the ClusterInstance is active, the next reconciliation
reapplies it. Remove it immediately before deleting the ClusterInstance to keep
SiteConfig's values on the resource. This is timing-dependent: a reconciliation that runs
between removing the label and deleting the ClusterInstance puts the label back,
and cleanup then restores the baseline instead. While deletion cleanup is
running, reconciliation does not reapply the label. Check the resource after
cleanup to confirm that SiteConfig's values were kept.

Full release also removes SiteConfig's SSA Apply ownership, including unchanged
and excluded fields that have no saved baseline, as well as ownership acquired
by the restoration writes. Other managers keep ownership of fields that
restoration does not change. A field restored to its baseline loses its previous
owner, including a manager that wrote it after adoption, so no manager owns it
after release. The recovery record stores the applying manager; older records
use the existing `siteconfig-controller` manager.

Recovery records identify the ClusterInstance by namespace/name, using the same
`namespace_name` encoding as its ownership label. A recreated CI with the same
namespace and name can resume applying and restoring the recorded changes even
if its UID changes. No backup-tool labels are required. This intentionally also
allows a newly created CI with that identity to continue the previous CI's work;
a different name or namespace is rejected.
The resource's current UID remains a per-request concurrency guard, rather than
a permanent recovery-record binding.

## Resolving a conflict

A restoration conflict preserves the resource and recovery record, retains the
ClusterInstance finalizer during deletion, reports the manifest as
`restoration-failed`, and pauses ClusterInstance reconciliation. Reinstall reports
`RestorationFailed` and retries cleanup after correction and unpause. Other API
errors, such as concurrent writes, permission errors, or an unavailable API
server, retry normally without this pause.

A conflict detected in the committed release write is the exception: the
release has already removed the `owned-by` label and recovery annotations. If
they are absent, the baseline cannot be restored and the repair steps below do
not apply; unpausing completes cleanup without restoring the changed value.
Compensating for admission that changes a committed write is a non-goal of the
[restoration proposal](enhancements/revert-patch-restoration.md).

For restoration-triggered pauses, `status.paused.reason` identifies the affected
resource and explains why restoration failed.

Pausing applies only to cleanup: CI deletion, pruning, and reinstall. A
restoration conflict while validating or applying rendered manifests, such as a
damaged recovery record, is reported through the rendered-templates condition
and the manifest's status message and retried with normal backoff, like any
other apply failure.

1. Inspect the ClusterInstance's manifest messages and paused status for the
   failed recovery validation or API operation.
2. Repair invalid or missing records from trusted data, or resolve schema,
   admission, or ownership problems that prevent restoring the baseline. Keep
   the recovery annotations intact; SiteConfig will not guess a baseline or
   delete the object. Later changes to tracked values do not require correction.
3. Remove the pause annotation to retry:

   ```sh
   oc annotate clusterinstance <name> -n <namespace> \
     clusterinstance.siteconfig.open-cluster-management.io/paused-
   ```

## API version changes

A version change within the same API group does not by itself block restoration
or reconciliation. For example, a resource adopted through `metal3.io/v1alpha1`
can continue through `metal3.io/v1beta1` when its tracked fields remain compatible.
SiteConfig relies on the API's compatibility guarantees; it does not require
a version-pair allowlist or attempt to translate renamed fields.

When a rendered manifest switches versions, SiteConfig keeps the original values
and stores the new API version with the apply. CI manifest tracking identifies
the resource by API group, kind, namespace, and name, so another version does
not create a second tracking entry. Fields omitted during the transition are
restored normally. SiteConfig does not check restorability when the version
changes: an original value the new version cannot accept is detected when it is
restored, which then fails as a restoration conflict without changing the
resource.

The record's `apiVersion` identifies the representation most recently accepted
during reconciliation; it is not a permanent restriction on restoration.

Cleanup uses the API version recorded in the CI's manifest status and requires
that version to remain served. It does not discover or fall back to another
version if the recorded endpoint is removed. Removing that endpoint before
cleanup is unsupported. Templates must also target a served API version for
normal apply; compatible transitions between served versions remain supported.

Changing CRD schemas or admission behavior while recovery is pending can still
prevent restoration, even without changing the API version. These failures need
resolution against the current API; SiteConfig does not force an invalid original
value back into it. Restoration checks the committed response as well as the
dry-run preview before releasing the saved baselines.

Do not downgrade to a controller without restoration support while adopted
resources remain active: older controllers treat their ownership label as
permission to delete them. Preservation also depends on the surrounding
resource lifecycle; deleting a parent namespace or an external owner can still
delete the resource independently of SiteConfig. If another actor has already
started deleting an adopted resource, cleanup does not restore it and instead
waits for the deletion to finish, as it does for created resources, before
moving on to the next sync wave.
