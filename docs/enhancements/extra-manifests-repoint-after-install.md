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

Administrators can change `ClusterInstance.spec.extraManifestsRefs` after
installation to roll out a new set of extra manifests. However, rendering that
change into the installer resource can cause its webhook to reject the update,
blocking reconciliation and later day-N changes. This proposal preserves the
live installer's manifest references when the cluster is provisioned. The
ClusterInstance continues to drive the managed ConfigMap copies and the
extra-manifests policy. Reinstall uses the current ClusterInstance references.
No API changes or installer suppression entries are required.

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
the installation image. This design assumes neither installer needs to read
those references after installation.

SiteConfig still renders and validates installer resources on later spec changes.
After a repoint from `v1` to `v2`, the rendered installer resource names `v2`, but
the live resource names `v1`. A webhook rejection during dry-run validation stops
the rendered objects from being applied and sets
`RenderedTemplatesValidated=False`. Later changes, such as adding a node or
editing `spec.extraLabels`, encounter the same rejection.

This failure and the proposed fix have been reproduced with Assisted Installer.
The implementation targets both installer kinds; IBI behavior must still be
confirmed on the supported target builds before this proposal is marked
implementable.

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
- Keep other supported day-N changes working without installer suppression.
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
install-time reference (`v1` in this example), as demonstrated in
[Prototype validation](#prototype-validation).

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

Reinstall deletes the installer resource before rendering its replacement. With
no live reference to preserve, the new resource uses the current ClusterInstance
references. After a successful reconcile, cleanup can remove the old copy if
neither the ClusterInstance nor the new installer resource references it.

Teardown normally deletes the installer, but it decides what to delete from
`status.manifestsRendered`. A restore that omits status can leave that list
empty, and `DeleteRenderedObjects` then reports success even though the old
installer still exists. Reinstall must therefore confirm that the previous
installer is gone before rendering its replacement. When the rendered list is
empty, teardown must locate and delete the installer by its API group, kind, name,
and namespace instead of relying only on the list. Applying the current
references to a surviving installer would trigger the same webhook rejection as a
day-N repoint. Preservation is disabled while a reinstall request is pending, so a
surviving installer is never used as a source for retained references.

**Hub restore:**

The existing Velero restore path skips rendering and aligns the
ClusterInstance's observed generation. This proposal does not change that path.
Preservation matters on a later spec change that triggers rendering.

Global Hub migration re-creates objects on the target hub and is out of scope for
this proposal. After migration, the same rule applies once the ClusterInstance
reports `ClusterProvisioned=True` and the installer resource exists. Migration
behavior itself is not validated here.

If the restored ClusterInstance has `ClusterProvisioned=True` and the installer
resource exists, SiteConfig preserves the live references as usual. If
provisioning status was not restored, that condition may be missing even though
the cluster is installed. The implementation must verify how provisioning status
is recovered before claiming support for this case. The required behavior and
coverage are listed under Open Questions and Test Plan.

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
- **Reinstall:** Teardown must delete a surviving installer when
  `status.manifestsRendered` is empty, and must finish before rendering resumes.
  Preservation is skipped while a reinstall request is pending.
- **Templates:** No changes. Templates continue to use `ExtraManifestsRefs`.
- **API fields:** No changes.
- **Validation:** No changes to ClusterInstance validation. The day-N allow-list
  already permits `/extraManifestsRefs`.
- **Policy and source sync:** No changes. Both continue to use the current
  ClusterInstance references.

### Implementation Details

#### Preserving the live field

Preservation applies only during day-N reconciliation and only when
`ClusterProvisioned=True`. Skip it while a reinstall request is pending. A
request is pending when `spec.reinstall` is set and either `status.reinstall` is
absent or its `inProgressGeneration` differs from `spec.reinstall.generation`,
which is the existing `isNewRequest` check. The reinstall handler records the
generation before rendering resumes, so a pending request does not reach the
preservation step.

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

Other fields continue through normal validation and apply. Suppressed installer
resources remain suppressed; this feature does not remove user configuration.

#### Keeping and removing copies

The copy step continues to use the current ClusterInstance references. Cleanup
must also inspect live installer references, including references on a suppressed
installer, before deleting an obsolete managed copy. If that lookup fails for a
reason other than `NotFound`, cleanup must return an error without deleting
potentially referenced copies.

The cleanup implemented for CNF-30288 retains managed copies named by the
ClusterInstance. After a repoint to `v2`, that rule allows cleanup to delete
`v1` even though the installer still references it. CNF-30289 extends the rule
to retain `v1` while that reference exists. This deliberately revises the current
`cleanupSharedExtraManifests` decision, which rejects live-spec retention because
neither installer is believed to read its references after provisioning, and
because live-spec retention would stop the ClusterInstance from deciding which
copies exist. The ClusterInstance continues to determine which copies receive
source updates; retention only prevents a dangling installer reference. Because
the "no reads after installation" assumption is not yet verified for IBI, a
dangling reference is treated as unsafe. See
[PR #1391](https://github.com/stolostron/siteconfig/pull/1391).

Retention does not make the old copy an immutable snapshot of installation
content. It only keeps an existing copy while the installer references it.
Source synchronization continues to follow the current ClusterInstance spec.
Existing ownership and provenance checks must still protect unrelated ConfigMaps.

An old copy may already be missing, for example after use of the suppression
workaround on an earlier build. This proposal does not recreate it. Preserving
its name is acceptable under the assumption that the installer no longer reads
it after installation; that assumption must be checked for supported installers.

#### Status and troubleshooting

After a successful apply, the existing rendered-manifest conditions report
success. Other webhook failures still use the existing failure handling.
Preservation does not add a condition. When it replaces a rendered reference, the
controller logs the installer kind and the retained and desired references so
support can explain a divergence without inspecting the object.

For troubleshooting, compare `ClusterInstance.spec.extraManifestsRefs` with the
installer field listed above. A difference is expected after a repoint. The
installer records its retained references; it is not a history of the ConfigMap
contents used during installation.

#### Prototype validation

**Assisted Installer:** A prototype was tested on a live ACM hub with an installed
OCP 4.22 spoke. Changing from a local ConfigMap to a shared one reproduced the
webhook rejection (`ManifestsConfigMapRefs.Name: old => new`). The
ClusterInstance reported `RenderedTemplatesValidated=False`, and its observed
generation did not advance.

With preservation enabled, the same repoint succeeded:

- `RenderedTemplatesValidated` became `True`, and observed generation advanced.
- The live `AgentClusterInstall` kept its old reference.
- The new shared copy existed in the ClusterInstance namespace.
- A subsequent `extraLabels` edit reached the ManagedCluster without suppression.

**Policy:** The `extra-manifests-policy` from `openshift-kni/telco-reference` was
tested in inform mode on the same hub. Adding a MachineConfig to the new shared
copy reported that the MachineConfig was missing on the spoke. This confirmed
that the policy read the current ClusterInstance reference and the new copy.
The ClusterInstance stayed healthy, and the installer reference stayed unchanged.

This test verified compliance reporting only. Enforcement on the spoke, IBI,
reinstall, and restore still need the coverage described in the Test Plan.

**Implementation:** The controller preserves the installer field before
validation and apply, and cleanup keeps any copy the live installer still
references, including a suppressed installer. Unit tests cover both installer
kinds, missing and empty fields, pending reinstalls, terminating installers,
lookup failures, and copy retention. A fake-client test runs the render and
apply path end to end.

The change was also exercised on the ACM hub with the installed OCP 4.22 spoke:

- Repointing the ClusterInstance from its local ConfigMap to a shared `v2`
  reconciled cleanly. All conditions stayed `True`, the `AgentClusterInstall`
  kept its original reference, and the `v2` copy appeared in the ClusterInstance
  namespace.
- To check retention, the installer was pinned to the `v2` copy, as a cluster
  installed with shared manifests would be, and the ClusterInstance was
  repointed to `v3`. Both copies remained: `v2` for the installer and `v3` for
  the ClusterInstance.
- Restoring both references to the original local ConfigMap removed the `v2`
  and `v3` copies.

The hub ran a SiteConfig build that still rejects the day-N reference change, so
the test used the patched reconciler directly and temporarily relaxed the
admission webhooks. The allow-list change itself is covered by unit tests. The
lab's agent-install webhooks were not available and had to be relaxed too.
Policy enforcement on the spoke, IBI, reinstall teardown, and restore were not
tested.

### Risks and Mitigations

| Risk | Mitigation |
|------|------------|
| The installer references differ from the ClusterInstance spec | Document which reference drives installation and which drives policy. Limit preservation to the two installer fields. |
| Old copies remain in the cluster namespace | Retain only copies still referenced, and reclaim obsolete copies after a successful reconcile. |
| A restored cluster has no provisioning condition | Verify status recovery and the first subsequent spec change before declaring restore support. |
| An installer reads extra manifests after installation | Verify supported versions. Revisit the design if an installer requires current content or a missing copy prevents updates. |
| Reinstall accidentally preserves the previous reference | Test the full reinstall path, including deletion and recreation of the installer resource. |

### Drawbacks

The installer resource deliberately differs from the rendered ClusterInstance
spec. The reconciler gains knowledge of two installer fields, and support teams
must understand why those references can differ. Retaining old copies also adds
objects that are no longer used by the day-N policy.

## Design Details

### Open Questions

Resolve these before marking the proposal implementable:

1. Confirm IBI's post-install reference validation and whether either supported
   installer reads the referenced ConfigMaps after installation. Record the
   tested versions and results. This assumption determines whether retaining the
   old copy is required or merely defensive; if an installer can read the
   reference, the missing-copy case in "Keeping and removing copies" must be
   revisited before the proposal is implementable.
2. Confirm how `ClusterProvisioned` is recovered when a restore omits status.
   If a spec change can reach rendering before recovery, decide whether to wait
   for status or use an additional installation-completion signal. Do not assume
   that a missing condition means the cluster has never been installed.
3. Confirm that falling back to the current references is appropriate when an
   installed cluster's installer resource is missing outside reinstall, or
   whether that case should require administrator action.
4. Confirm that reinstall teardown can reliably locate and delete a surviving
   installer when `status.manifestsRendered` is empty, including after a restore
   that omits status.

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
- Skip preservation while a reinstall request is pending and when the live
  installer has a non-empty `deletionTimestamp`.
- During reinstall, verify that an empty rendered list and a surviving installer
  keep teardown pending until the previous installer is gone.
- Retain copies referenced by the live installer, including a suppressed one.
  Delete obsolete copies only when no longer referenced, with ownership and
  provenance checks intact.
- Do not delete copies when reading installer references fails.

**Integration tests:**

- Repoint an installed cluster from `v1` to `v2`. Verify successful reconciliation,
  an unchanged installer reference, and retention of both copies.
- After the repoint, exercise supported node additions and removals and changes
  to `spec.extraLabels` and `spec.extraAnnotations` without suppression.
- Run reinstall after a repoint and verify the new installer references `v2`.
  Verify the `v1` copy is removed once neither the ClusterInstance nor the new
  installer references it.
- Update the `v2` source and verify propagation without changing the
  ClusterInstance generation.
- Upgrade from the suppression workaround with `v1` already deleted. Remove
  suppression and verify reconciliation succeeds without recreating `v1`.
- Restore with and without ClusterInstance status, then change the spec. Verify
  preservation or the agreed recovery behavior before rendering.
- After a restore without status, run reinstall with an empty rendered list and a
  surviving installer resource. Verify teardown removes the old installer and the
  replacement is created with the current references.

**Live tests:**

On supported Assisted Installer and IBI builds, verify the rejection before the
fix and a successful repoint after it. Confirm that the installer keeps its
reference, the policy reads the new copy, and supported scale and metadata
changes succeed without suppression. Test policy enforcement on the spoke as
well as compliance reporting in inform mode. Record installer versions and
results separately.

Verify the managed-copy lifecycle on the same environment: the old copy is
retained while the live installer references it, and it is deleted after
reinstall once neither the ClusterInstance nor the installer references it.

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
behavior, provided the installer does not require updated references or content
after installation. A change to that assumption requires a design review.
Older SiteConfig versions continue to need the suppression workaround when the
installer rejects reference updates.

### Operational Aspects of API Extensions

Not applicable; this proposal adds no API extensions.

## Implementation History

The controller changes and tests are in place. Assisted Installer behavior was
verified on an installed OCP 4.22 spoke, including copy retention and cleanup.
IBI, the reinstall teardown path when `status.manifestsRendered` is empty, and
restore behavior still need validation. See
[Prototype validation](#prototype-validation).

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

We prefer option 1 because it is simpler, works for existing clusters, and has
been tested successfully with Assisted Installer. Option 2 remains a fallback
if retaining historical installer references and content is not acceptable.

A fixed reference from installation time would be cleaner long term, but existing
clusters cannot be migrated to it because the installer webhook rejects the
reference change. Changing the installer webhooks would also solve the problem, but that
depends on other projects and is not available for this cycle.

## Infrastructure Needed

None.
