---
title: extra-manifests-repoint-after-install
authors:
  - "@aabughosh"
reviewers:
  - "@imiller0"
  - "@pixelsoccupied"
  - "@abraham2512"
  - "@sakhoury"
approvers:
  - "@imiller0"
  - "@pixelsoccupied"
api-approvers:
  - "None"
creation-date: 2026-12-07
last-updated: 2026-12-14
status: provisional
tracking-link:
  - https://redhat.atlassian.net/browse/CNF-30289
see-also:
  - "https://github.com/stolostron/siteconfig/pull/1056"
  - "https://github.com/stolostron/siteconfig/pull/1391"
  - "https://redhat.atlassian.net/browse/CNF-30290"
replaces: []
superseded-by: []
---

# Changing Extra-Manifest References After Installation

## Release Signoff Checklist

- [ ] Enhancement is `implementable`
- [ ] Design details are appropriately documented from clear requirements
- [ ] Test plan is defined
- [ ] Graduation criteria are defined
- [ ] User-facing documentation is updated

## Summary

Administrators can repoint `ClusterInstance.spec.extraManifestsRefs` after
installation by changing which ConfigMaps it references. However, rendering
that change into the installer resource can cause its webhook to reject the
update, blocking reconciliation and subsequent day-N (post-installation)
changes.

This proposal preserves the live installer's manifest references once the
cluster is provisioned. The ClusterInstance continues to drive the managed
ConfigMap copies and the `extra-manifests-policy` from
`openshift-kni/telco-reference`. Reinstall uses the current ClusterInstance
references.

Changing only the extra-manifest references requires no API changes or
installer suppression (excluding the installer resource from reconciliation).

## Motivation

The [shared-resources proposal](https://github.com/stolostron/siteconfig/pull/1056)
introduces shared ConfigMap copies and post-install changes to
`extraManifestsRefs`. This proposal addresses the installer rejection that can
follow those changes.

Shared extra manifests let an administrator stage a fleet-wide update by creating
`common-manifests-v2` and changing ClusterInstances to reference it in batches.
The extra-manifests policy then reads the new collection for the selected spokes.

The installer has a different role. Assisted Installer uses
`AgentClusterInstall.spec.manifestsConfigMapRefs` during installation. Image Based
Installer (IBI) uses `ImageClusterInstall.spec.extraManifestsRefs` when preparing
the installation image. This design assumes that a missing historical ConfigMap
does not block subsequent day-N updates. Installers may still access the copy
after installation. For example, the [IBI controller](https://github.com/openshift/image-based-install-operator/blob/d50ab775d8c1196fd7759bb5b449387da5ffad84/controllers/imageclusterinstall_controller.go#L159-L164)
attempts to label referenced ConfigMaps for backup before checking whether
installation is complete. It logs an error if a copy is missing.

SiteConfig still renders and validates installer resources on later spec changes.
After a repoint from `v1` to `v2`, the rendered installer resource names `v2`, but
the live resource names `v1`. A webhook rejection during dry-run validation stops
the rendered objects from being applied and sets
`RenderedTemplatesValidated=False`. Later changes, such as adding a node or
editing `spec.extraLabels`, encounter the same rejection.

The proposal targets both installer kinds. Verify the rejection and the fix
on each supported installer build as described in the [Test Plan](#test-plan).

The current workaround is to add the installer kind to
`spec.suppressedManifests`. That bypasses the rejection, but also prevents all
other changes to the installer resource. Preserving only its manifest references
removes the need for that workaround.

### User Stories

**As a platform administrator**, I want to move installed clusters to a new
shared extra-manifests ConfigMap in batches so that I can stage a rollout without
suppressing installer resources.

**As a platform administrator**, I want supported scale operations and metadata
changes to continue working after a repoint so that a manifest update does not
block routine cluster maintenance.

**As a support engineer**, I want to distinguish the references retained by the
installer from those currently used by the extra-manifests policy so that I can
explain the cluster's configuration.

### Goals

- Allow post-install changes to `spec.extraManifestsRefs` without an installer
  webhook rejection caused by the reference change.
- Prevent a repoint from blocking otherwise valid day-N changes.
- Let the extra-manifests policy follow the current ClusterInstance references.
- Use the current references on reinstall.
- Make no changes to the ClusterInstance API.

### Non-Goals

- Changing installer APIs or webhooks.
- Recovering copies that were already deleted or manually edited; that work is
  tracked separately under CNF-30290.
- Introducing a fixed installer reference name for new or existing clusters.
- Changing policy selection, compliance evaluation, or enforcement behavior.
- Adding support for scale operations that an installer does not already support.

## Proposal

During day-N reconciliation, once the ClusterInstance reports
`ClusterProvisioned=True`, SiteConfig preserves
the manifest references on the live installer resource before validation and apply.
The ClusterInstance and policy move to `v2`, while the installer keeps its
install-time reference (`v1` in this example).

The tradeoff is that the installer reference remains historical and its referenced
copy can contain older content.

### Workflow Description

**Initial installation:**

The ClusterInstance references `common-manifests-v1` in
`siteconfig-shared-resources`. SiteConfig creates a copy in the cluster namespace
and renders the installer resource with that copy's name. Installation proceeds
as it does today.

**Changing references after installation:**

The administrator creates `common-manifests-v2` in the shared namespace, then
updates the selected ClusterInstances:

```yaml
spec:
  extraManifestsRefs:
    - name: common-manifests-v2
      namespace: siteconfig-shared-resources
```

On the next reconcile, SiteConfig:

1. Creates the `v2` copy in the ClusterInstance namespace.
2. Renders the resources from the current ClusterInstance spec.
3. If `ClusterProvisioned=True`, reads the live installer resource and replaces
   the rendered manifest-reference field with the live value, including an empty
   or absent field.
4. Validates and applies the resulting objects through the existing path.
5. Retains copies referenced by either the ClusterInstance or the live installer.

After a successful reconcile, the state is:

| Resource | Reference | Purpose |
|----------|-----------|---------|
| ClusterInstance | `v2` | Current desired extra manifests |
| Live installer resource | `v1` | Reference retained from installation |
| Extra-manifests policy | `v2`, through the ClusterInstance | Day-N configuration |

The policy uses the new copy according to its existing remediation mode. In
`inform` mode it reports differences; in `enforce` mode it applies the configured
resources. Preserving the installer reference does not change that behavior.

**Before installation and while installation is held:**

When `ClusterProvisioned` is not `True`, this proposal does not change rendering.
The existing ClusterInstance and installer admission rules decide which updates
are allowed. This includes reference changes made while `holdInstallation` is
set. The proposal does not relax restrictions during an active installation.

**Reinstall:**

During reinstall, teardown normally deletes the installer before rendering resumes, so the replacement
uses the current ClusterInstance references. After a successful reconcile,
cleanup can remove the old copy if neither the ClusterInstance nor the new
installer references it.

If a restore leaves `status.manifestsRendered` empty, `DeleteRenderedObjects`
reports success without deleting any resources. The installer, ClusterDeployment,
and BareMetalHosts may all survive. Applying new references to a surviving
installer can trigger the same webhook rejection as a day-N repoint. A separate
bug should cover teardown of all rendered resources eligible for deletion.

**Hub restore:**

The existing Velero restore path skips rendering and aligns the
ClusterInstance's observed generation. This proposal does not change that path.
Preservation matters on a later spec change that triggers rendering.

If restore omits status, the ClusterInstance webhook blocks spec changes
while the provisioning condition is missing, unless the existing ClusterInstance
has `spec.holdInstallation=true`. The ClusterDeployment reconciler sets
`ClusterProvisioned=True` with reason `Completed` when
`ClusterDeployment.spec.installed=true`, even if Hive status is missing.
Once the condition is restored, the next repoint preserves the live installer
references as usual.

**Global Hub migration:**

Global Hub migration re-creates objects on the target hub and is out of scope for
this proposal. After migration, the same rule applies once the ClusterInstance
reports `ClusterProvisioned=True` and the installer resource exists. Migration
behavior itself is not validated here.

**Missing installer resource:**

If the live installer resource does not exist, rendering uses the current
ClusterInstance references. This is expected during reinstall. Outside reinstall,
it allows the existing apply path to attempt creation; it does not guarantee that
creation will succeed. Read errors other than `NotFound` stop reconciliation and
are retried.

### API Extensions

None. No fields, conditions, annotations, or webhook rules are added.

### Siteconfig Impact

- **Controllers:** Add a post-render step to `ClusterInstanceReconciler`, before
  dry-run validation and apply. Update `cleanupSharedExtraManifests` to retain
  copies referenced by the live installer as well as the ClusterInstance.
- **Reinstall:** Use the existing reinstall flow before rendering. No changes to
  teardown are required.
- **Templates:** No changes. Templates continue to use `ExtraManifestsRefs`.
- **API fields:** No changes.
- **Validation:** No changes to ClusterInstance validation. The day-N allow-list
  already permits `/extraManifestsRefs`.
- **Policy and source sync:** No changes. Both continue to use the current
  ClusterInstance references.

### Implementation Details

#### Preserving the live field

Preservation applies only during day-N reconciliation and only when
`ClusterProvisioned=True`. The main reconcile loop already compares
`status.reinstall.observedGeneration` with `spec.reinstall.generation` and
processes outstanding reinstall requests before rendering. Preservation needs
no separate reinstall check. After reinstall completes, subsequent day-N
changes must still preserve the replacement installer's live references.

Match the rendered installer resource by its API group and kind, and read the live
object using its name and namespace. Skip preservation when the live object has a
non-empty `deletionTimestamp`; a terminating installer is being torn down and its
references must not be retained. Preserve these fields:

| Installer kind | Field |
|----------------|-------|
| `AgentClusterInstall` | `spec.manifestsConfigMapRefs` |
| `ImageClusterInstall` | `spec.extraManifestsRefs` |

Copy the whole field, including all entries and their order. If the live field
is absent, remove it from the rendered object. If it is an empty list, preserve
that list. This also covers a cluster installed without extra manifests that
receives its first reference after installation. Removing all current
ClusterInstance references must likewise leave the live installer field intact.

Other fields continue through normal validation and apply. For example, both
default installer templates render `spec.clusterImageSetNameRef` into
`spec.imageSetRef.name`. If an upgrade changes both the image set and the
extra-manifest references, SiteConfig preserves only the manifest references.
If the installer webhook rejects the image set change, the combined update
still requires installer suppression to proceed. Existing suppression entries
remain in effect.

#### Keeping and removing copies

The copy step continues to use the current ClusterInstance references. Cleanup
must also inspect live installer references, including references on a suppressed
installer, before deleting an obsolete managed copy. If that lookup fails for a
reason other than `NotFound`, cleanup must return an error without deleting
potentially referenced copies.

The cleanup implemented for CNF-30288 retains managed copies named by the
ClusterInstance. After a repoint to `v2`, that rule allows cleanup to delete
`v1` even though the installer still references it. CNF-30289 extends the rule
to retain `v1` while that reference exists. This changes how
`cleanupSharedExtraManifests` decides which copies to keep. The ClusterInstance
still determines which copies receive source updates. Retaining an existing
copy prevents a dangling installer reference and avoids lookup errors during
IBI backup labeling. For the original cleanup behavior, see
[PR #1391](https://github.com/stolostron/siteconfig/pull/1391).

Retention does not make the old copy an immutable snapshot of installation
content. It only keeps an existing copy while the installer references it.
Source synchronization continues to follow the current ClusterInstance spec.
Existing ownership and provenance checks must still protect unrelated ConfigMaps.

An old copy may already be missing, for example after use of the suppression
workaround on an earlier build. This proposal does not recreate it. Preserving
the reference in this case depends on the [installer assumption](#motivation).

#### Status and troubleshooting

When preservation changes the rendered references, the controller logs the
installer kind and both sets of references. After a successful apply, it also
records the difference in the existing `message` field of the installer's
entry in `ClusterInstance.status.manifestsRendered`, even if the installer
needed no update. For example, users would see this message after a repoint
from `v1` to `v2`:

> The installer kept `v1`. The ClusterInstance now references `v2`.

The entry retains its success status. Preservation adds no condition.
Validation or apply errors take precedence over the informational message.
On the next successful apply, refresh the message if the references still
differ or clear it if they match.

For troubleshooting, compare `ClusterInstance.spec.extraManifestsRefs` with the
installer field listed above. A difference is expected after a repoint. The
installer records its retained references; it is not a history of the ConfigMap
contents used during installation.

### Risks and Mitigations

| Risk | Mitigation |
|------|------------|
| The installer references differ from the ClusterInstance spec | Document which reference drives installation and which drives policy. Limit preservation to the two installer fields. |
| Old copies remain in the cluster namespace | Retain only copies still referenced, and reclaim obsolete copies after a successful reconcile. |
| A restored cluster has no provisioning condition | Verify admission during recovery, including the existing holdInstallation exception. |
| The [installer assumption](#motivation) fails | Verify supported versions. Revisit the design if an installer requires current content or a missing copy prevents updates. |
| Reinstall accidentally preserves the previous reference | Test the full reinstall path, including deletion and recreation of the installer resource. |

### Drawbacks

The installer resource deliberately differs from the rendered ClusterInstance
spec. The reconciler gains knowledge of two installer fields, and support teams
must understand why those references can differ. Retaining old copies also adds
objects that are no longer used by the day-N policy.

## Design Details

### Open Questions

Resolve these before marking the proposal implementable:

1. Can both supported installers complete subsequent day-N reconciliation
   when the [historical managed copy is missing](#keeping-and-removing-copies)?
   Verify the [installer assumption](#motivation) on each supported build.
   Record any effects on installer conditions, events, and backup labeling.
2. Confirm that falling back to the current references is appropriate when an
   installed cluster's installer resource is missing outside reinstall, or
   whether that case should require administrator action.

### Test Plan

**Unit tests:**

Cover both installer kinds:

- Preserve live references when `ClusterProvisioned=True` and desired references
  differ; leave unrelated rendered fields unchanged.
- Preserve multiple entries, entry order, absent fields, and empty lists.
- Add the first day-N reference and remove all desired references without
  changing the installer field.
- Leave rendering unchanged before installation and while installation is held.
- Use current references when the installer resource is absent; return an error
  for other read failures.
- Skip preservation when the live installer has a non-empty `deletionTimestamp`.
- After reinstall, verify that preservation still applies when
  `status.reinstall.observedGeneration` matches `spec.reinstall.generation`
  and `status.reinstall.inProgressGeneration` is empty.
- Retain copies referenced by the live installer, including a suppressed one.
  Delete obsolete copies only when no longer referenced, with ownership and
  provenance checks intact.
- Do not delete copies when reading installer references fails.
- Verify that the installer's `status.manifestsRendered` entry reports both
  sets of references on success, including when apply makes no changes.
  Repoint again and verify the message updates. Restore the original
  references and verify the message clears.
- Verify that validation and apply failures report the error in place of the
  preservation message. After recovery, verify that the message reflects the
  current references.

**Integration tests:**

- Repoint an installed cluster from `v1` to `v2`. Verify successful reconciliation,
  an unchanged installer reference, and retention of both copies.
- After the repoint, exercise supported node additions and removals and changes
  to `spec.extraLabels` and `spec.extraAnnotations` without suppression.
- Run reinstall after a repoint and verify the new installer references `v2`.
  Verify the `v1` copy is removed once neither the ClusterInstance nor the new
  installer references it. Once provisioned, repoint to `v3` and verify that
  reconciliation succeeds and the replacement installer still references `v2`.
- Update the `v2` source and verify propagation without changing the
  ClusterInstance generation.
- Upgrade from the suppression workaround with `v1` already deleted. Remove
  suppression and verify reconciliation succeeds without recreating `v1`.
- Restore with and without ClusterInstance status. With status missing and
  `holdInstallation=false`, verify the webhook rejects a repoint until the
  ClusterDeployment reconciler restores `ClusterProvisioned=True` from
  `spec.installed=true`. In both cases, verify the first repoint after recovery
  preserves the live installer references. Test the admission exception for
  an existing `holdInstallation=true` separately.

**Assisted Installer webhook tests:**

Submit paired UPDATE AdmissionReviews directly to the validator using copies of
the same AgentClusterInstall. Set the `Completed` condition reason in both the
old and new objects to `InstallationCompleted`. Verify that changing the
manifest reference is rejected and that a label update preserving the reference
is accepted. Repeat the label update with a reference to a missing ConfigMap
to check whether validation requires the copy to exist.

Repeat the reference change with only the reason changed to `NotAvailable`
and record whether the immutability check still applies. Keep the live
installer status unchanged. These checks isolate the validator and do not
exercise the full admission and reconciliation flow.

**IBI webhook tests:**

Submit paired UPDATE AdmissionReviews for an ImageClusterInstall with
`status.bareMetalHostRef` set in both objects to represent an installation
that has started. Verify that changing only `spec.extraManifestsRefs` is
rejected and that a label update preserving the references succeeds. Repeat
the label update with a missing referenced ConfigMap. As a control, omit
`status.bareMetalHostRef` from both objects and verify that the reference
change is accepted. Use test objects without modifying live installer status.

**Live tests:**

Run these checks separately for Assisted Installer and IBI. Record the
SiteConfig and installer versions, the ClusterInstance provisioning condition,
and the installer's own completion status and reason. For Assisted Installer,
verify that the live AgentClusterInstall reports `Completed=True` with reason
`InstallationCompleted` for the regression test. Keep both admission webhooks enabled
and healthy throughout the test. Do not suppress the installer.

1. On a provisioned cluster, use a server-side dry-run to change only the live
   installer's manifest reference from `v1` to `v2`. Record whether the installer
   webhook rejects the change as immutable. If it accepts the change, continue
   testing preservation and report the original rejection as unreproduced.
2. Repoint the ClusterInstance to `v2` through the normal API. Verify that the
   managed copy exists, the live installer still references `v1`, and dry-run
   validation and apply succeed. Confirm that `status.observedGeneration`
   reaches the generation of the repoint while the spec still references `v2`.
3. Verify that the policy reads the new copy. Test compliance reporting in
   inform mode and enforcement on the spoke. Confirm that subsequent supported
   scale and metadata changes succeed.
4. Verify that cleanup retains the old managed copy while the live installer
   references it and removes it after reinstall once neither the ClusterInstance
   nor the replacement installer references it.

In a separate scenario, start with a historical managed copy that is already
missing. After a repoint, apply a supported metadata change to the installer
through the ClusterInstance. Verify that reconciliation completes and inspect
installer conditions, events, and backup labeling errors.

### Graduation Criteria

- [ ] Open questions resolved and design approved by maintainers
- [ ] Implementation merged with unit and integration coverage
- [ ] Live behavior verified for Assisted Installer and IBI
- [ ] User documentation explains reference divergence, suppression removal,
      restore behavior, and downgrade steps
- [ ] No suppression is required for a day-N repoint
- [ ] Released

### Upgrade / Downgrade Strategy

**Upgrade:** No API or CRD changes are required. A ClusterInstance blocked by a reference
rejection can succeed on its next reconcile after upgrade because SiteConfig
preserves the live installer field.

Existing suppression entries remain in place. Administrators who added an
installer kind only to work around this issue can remove that entry after the
upgrade. Earlier cleanup may already have deleted the old copy; the new behavior
retains existing copies but does not recover missing ones.

**Downgrade:** Administrators should either restore the ClusterInstance
references to match the installer or suppress the installer kind. Check that the
required ConfigMaps exist before reverting references. Otherwise, a later
reconcile on the older build can fail with the same webhook rejection. Cleanup
on the older build may also remove copies retained only for the installer.

### Version Skew Strategy

Validate this behavior against supported installer versions. If an installer
starts accepting reference updates, preservation can still keep the current
behavior as long as the [installer assumption](#motivation) holds. Revisit
the design if an installer requires updated references or content.
Older SiteConfig versions continue to need the suppression workaround when the
installer rejects reference updates.

### Operational Aspects of API Extensions

Not applicable; this proposal adds no API extensions.

## Implementation History

A prototype was developed for day-N reference preservation.

## Alternatives

We considered two SiteConfig-side options:

1. **Preserve the live installer references (chosen).** The ClusterInstance and
   policy move to `v2`, while the installer keeps `v1`. This works for existing
   clusters without changing the installer webhooks. The tradeoff is that the
   installer reference stays historical and the old copy can contain older content.
2. **Keep the old copy updated from the new source.** The installer keeps the
   `v1` name, but SiteConfig updates that per-cluster copy with `v2` content and
   keeps a separate `v2` copy for policy. The shared source and other clusters
   are unaffected. This avoids stale content, but requires alias handling in
   synchronization and cleanup.

We prefer option 1 because it is simpler and supports existing clusters.
Option 2 remains a fallback
if retaining historical installer references and content is not acceptable.

A fixed reference from installation time would be cleaner long term, but existing
clusters cannot be migrated to it because the installer webhook rejects the
reference change. Changing the installer webhooks would also solve the problem, but that
depends on other projects and is not available for this cycle.

## Infrastructure Needed

None.
