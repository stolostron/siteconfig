---
title: shared-extra-manifest-copy-recovery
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
creation-date: 2026-12-20
last-updated: 2026-12-22
status: provisional
tracking-link:
  - https://redhat.atlassian.net/browse/CNF-30290
see-also:
  - "https://github.com/stolostron/siteconfig/pull/1056"
  - "https://github.com/stolostron/siteconfig/pull/1391"
  - "https://github.com/stolostron/siteconfig/pull/1501"
replaces: []
superseded-by: []
---

# Fast Restoration of Deleted Extra-Manifest Copies

## Release Signoff Checklist

- [ ] Enhancement is `implementable`
- [ ] Design details are appropriately documented from clear requirements
- [ ] Test plan is defined
- [ ] Graduation criteria are defined
- [ ] User-facing documentation is updated

## Summary

SiteConfig copies a shared extra-manifest ConfigMap into each referencing
ClusterInstance's namespace. If someone deletes a copy, source synchronization
skips it and an already reconciled ClusterInstance may never run the copy
step again. The extra-manifests policy can silently skip the missing data.

We propose a dedicated `SharedCopyRepair` controller in the existing operator.
It queues the owner on deletion and checks shared references at startup.
The current ClusterInstance spec determines which copies to restore.
The existing generation check, rendering pipeline and webhook remain unchanged.

## Motivation

EP #1056 (#1391) added the shared-resources namespace and managed copies. The
copy lifecycle it shipped has one hole, tracked as its Open Question 2:

- Copies are created only by `copySharedExtraManifests`
  (`internal/controller/shared_manifests.go:84`), which runs inside the
  ClusterInstance reconcile loop, after the `ObservedGeneration` pre-empt
  (`internal/controller/clusterinstance_controller.go:265`).
- The controller's event filter admits only generation changes, label changes,
  the paused annotation, and the reinstall `Provisioned` transition
  (`internal/controller/clusterinstance_controller.go:1016`). The informer
  resync (ten hours by default) redelivers an artificial update with identical
  objects, which `GenerationChangedPredicate` drops, so resync cannot reach the
  copy step.
- `SharedManifestSync` watches ConfigMaps only in the shared namespace
  (`internal/controller/shared_manifests_sync.go:238`) and explicitly skips a
  missing copy (`:173`). The behavior is asserted by the existing test
  "does not recreate a missing copy"
  (`internal/controller/shared_manifests_sync_test.go:332`).

The result: a deleted copy stays missing until an allow-listed spec edit bumps
the generation (or unhold, reinstall, or a hub restore clears the pre-empt),
and that reconcile re-renders and re-applies every manifest, not just the copy.

This was verified live on an ACM hub with an installed OCP 4.22 spoke
(2026-12-16):

- Deleting a managed copy left it missing.
- Updating the source and running the propagation path left it missing.
- Running the copy step (what a generation bump does) recreated it immediately
  from the current source content.

The default ten-hour informer resync can trigger synchronization for existing
copies. It provides no recovery deadline for a deleted copy. The reference
extra-manifests policy skips missing ConfigMaps (see CNF-30038).

### User Stories

- As a cluster admin, I want an accidentally deleted managed copy restored
  within seconds so the extra-manifests policy keeps reporting compliance
  without a manual spec edit.
- As a site reliability engineer, I want deletions that happen while the
  operator is down repaired at startup, without editing each ClusterInstance.
- As a developer of downstream consumers, I want the restore decision to be
  derived from the current ClusterInstance spec so a stale event can never
  resurrect an obsolete copy.
- Lifecycle: repair must not fight ClusterInstance deletion, reinstall
  teardown, or the cleanup of obsolete copies; a deleting ClusterInstance is
  never repaired.
- Monitoring: operators can identify successful repairs and actionable failures
  using Kubernetes Events and structured logs.
- Scale: with thousands of ClusterInstances, a startup sweep must not burst
  the API server, and a mass deletion must be coalesced by the workqueue.

### Goals

- Recreate a deleted managed copy within seconds while the operator runs.
- Repair deletions that happened during operator downtime via a one-shot
  startup sweep routed through the controller workqueue.
- Restore only copies named by the current `spec.extraManifestsRefs`
  (shared namespace); ignore stale events, including a deleted v1 copy after a
  repoint to v2.
- Leave the ClusterInstance reconcile path, the pre-empt, and the webhook
  untouched.
- Reuse the existing copy logic (ownership, provenance, adoption) through a
  single shared helper.

### Non-Goals

- Repairing drift on copies that still exist. That stays in `SharedManifestSync`
  (source events and the resync bound).
- Preventing deletion (admission webhooks, finalizers). Deletion stays
  possible; this proposal restores.
- Recovering deleted sources. Without a source there is nothing to restore;
  the controller reports and waits.
- Watching Update events (hand edits, label stripping). Documented as an open
  question; the MVP handles Delete only.
- Restoring copies that only the installer references. CNF-30289 discusses
  retention separately. Only current shared references authorize recovery.

## Proposal

### Workflow Description

1. The operator registers `SharedCopyRepair` with the existing manager.
   It reuses the ConfigMap and ClusterInstance informers.
2. A ConfigMap deletion queues the owner's namespace, name and UID when
   the owner can be identified. The initial ClusterInstance list also
   queues owners with shared references to cover downtime.
3. Each worker reads the current ClusterInstance from the cache and checks
   its UID and lifecycle state. It skips missing, replaced or deleting owners.
4. For each current reference in `siteconfig-shared-resources`, the worker
   restores a missing copy from the current source. A failed reference
   does not prevent processing the others.
5. Removing a shared reference stops recovery for that name. Deleting the
   copy alone leaves the desired state unchanged, so it will be recreated.
   GitOps configurations should manage the reference and source and exclude
   operator-generated copies from pruning.

### API Extensions

None.

### Siteconfig Impact

- Register one controller in `cmd/main.go`. No additional Pod, CRD or
  webhook is required. The existing ClusterRole already grants the
  ClusterInstance, ConfigMap and namespace permissions used by repair.
  Regenerating manifests produced no RBAC changes for the prototype.
  Before enabling Events, verify create and patch permissions in each
  ClusterInstance namespace. The leader election Role alone only covers
  the operator namespace. Add scoped Event permissions if required.
- `copySharedExtraManifest` is refactored into a package-level
  `ensureSharedManifestCopy` so the reconcile path and the repair controller
  share one implementation of the ownership, provenance, and adoption rules.
- No change to `ObservedGeneration` handling, status conditions, or render
  behavior. The repair controller never renders or applies rendered
  manifests.

### Implementation Details

#### Event source and predicates

The watch uses `Watches(&corev1.ConfigMap{}, handler, builder.WithPredicates(...))`
on a dedicated controller. It is deliberately not attached to
`ClusterInstanceReconciler`: that controller filters every source through a
controller-wide `WithEventFilter`, and only its `Update` path is filtered —
`Delete` events pass by default, which is fragile to rely on (see the
single-ownership analysis in EP #1056). A dedicated controller also keeps the
repair path out of the reconcile hot path.

The delete predicate accepts an object when either:

- it carries `siteconfig.open-cluster-management.io/managed-copy: true`, or
- it has a controller ownerReference of kind `ClusterInstance`.

The ownerReference fallback covers a copy whose label was stripped before
deletion. Ownerless copies (Global Hub migration, hub restore) have no
mapping and are not repaired by the watch; adoption remains the reconcile
path's job.

#### Mapping and identity

```go
owner := metav1.GetControllerOf(obj) // kind must be ClusterInstance
```

The mapper puts the owner's namespace, name and UID into a typed queue
request. The worker checks the UID after dequeue, including on retries.
This catches name reuse while the request was waiting. The read uses the
manager cache, so concurrent changes can still race with a write.

| Time | Event | uid | Live ClusterInstance uid | Action |
| ---- | ----- | --- | ------------------------ | ------ |
| 10:00 | copy created | owner `1111` | `1111` | — |
| 10:05 | copy deleted | owner `1111` | `1111` | repair `cnfdt7/cnfdt7` |
| 10:06 | ClusterInstance deleted and recreated | — | `2222` | — |
| 10:08 | delayed delete event processed | owner `1111` | `2222` | dropped |

Without the UID check, the delayed event would run `EnsureCopies` against the
new ClusterInstance's spec — possibly creating copies before its first
validation ever ran.

#### Desired state and repair

`EnsureCopies` iterates `spec.extraManifestsRefs` and, for shared-namespace
references, calls the shared `ensureSharedManifestCopy`. The desired set is
recomputed on every event, so duplicate requests converge on the same state:

- After a repoint from v1 to v2, a v1 delete event finds v1 absent from the
  desired set; v1 is not recreated, and v2 is ensured.
- After cleanup removes an obsolete copy, the delete event maps
  to a ClusterInstance whose spec no longer references it; nothing is
  recreated.
- A foreign ConfigMap occupying the copy name is never overwritten; the repair
  controller reports the shared helper's ownership error as a warning.

#### Missing sources and partial failures

- If the shared source is missing, leave the destination untouched and
  report a warning. Return the error to the workqueue for retry with
  backoff. This lets recovery resume after the source returns even when
  `SharedManifestSync` skips the absent destination.
- Process all shared references before returning the joined errors.
  Retries revisit the owner's current references. A persistently missing
  source therefore has a recurring cost. Aggregate repeated warnings and
  measure retry traffic during scale testing.

#### Startup recovery and scale

Use the ClusterInstance informer's initial create notifications
(`IsInInitialList`) to enqueue one request per owner with shared references.
Ignore subsequent ClusterInstance creates and updates in this controller.
The regular reconcile path handles new installations. Verify startup and
leader handover with a populated cache before relying on this mechanism.

For a single deletion, the worker examines the affected owner's R references
in O(R) time. Startup examines all ClusterInstances and their references.
Identical queued keys coalesce. Different owners can still fill the queue.
Start with four concurrent workers. This bounds concurrent reconciles,
but request throughput also depends on client throttling and the number of
reads and writes per reference. Measure queue depth, drain time, API request
rates and peak memory during startup and bulk deletion.

#### Observability

The proposed controller will use the operator's Event recorder on the
ClusterInstance. Event emission is pending in the prototype. Routine skips
such as stale UIDs should only produce debug logs.

- `SharedExtraManifestCopyRestored` (normal): a copy was recreated, with the
  copy name and the source resourceVersion it was rebuilt from.
- `SharedExtraManifestSourceMissing` (warning): a desired copy could not be
  restored because the source is gone.
- `SharedExtraManifestCopyNotManaged` (warning): a name collision blocked the
  restore, same rule as the copy step.
- Structured logs carry the ClusterInstance, copy name, owner UID, and action.

#### Provenance after recreation

A recreated copy is a new copy lifecycle: `initial-resource-version` is set
from the current source and the install-time baseline is not carried forward.
`source-resource-version` reflects the source the copy was rebuilt from. This
is stated explicitly so support is not surprised by a reset baseline after a
repair.

### Risks and Mitigations

| Risk | Mitigation |
| ---- | ---------- |
| The controller fights intentional deletion | Removal of the reference from `extraManifestsRefs` is the documented way to stop restoration. An opt-out annotation is an open question. |
| GitOps prunes copies the operator owns | Copies are operator-owned objects; GitOps must not manage them. The contract is the spec reference, and events make every restore visible. |
| Stale events after ClusterInstance name reuse | Owner UID must match the live ClusterInstance; mismatches are dropped. |
| Mass deletion floods the controller | The workqueue coalesces per ClusterInstance; `MaxConcurrentReconciles` bounds concurrency; rate limiting applies. |
| Startup sweep bursts the API server | Limit concurrency and measure API traffic under startup load. |
| Two writers repair and propagate the same copy | Reuse ownership and content checks, retry conflicts and treat `resourceVersion` as provenance only. |
| Restore surprises a user who deleted a copy on purpose | Events on every restore; documented contract; open question on an opt-out. |

### Drawbacks

- One more controller to operate and test.
- Auto-restoration changes the meaning of deleting a managed copy: it is now a
  transient state unless the reference is removed. That contract must be
  documented for support and users.

## Design Details

### Open Questions

1. Should Update events be handled (label stripped, hand-edited data)? If so,
   the predicate must accept only meaningful changes and ignore writes made by
   the sync path itself, or the controller can loop with
   `SharedManifestSync`. MVP is Delete-only.
2. Is an opt-out annotation needed for intentional deletion without removing
   the reference, or is the spec contract enough?
3. After a hub restore, a copy may carry a ClusterInstance ownerReference with
   a stale UID. `IsAdoptableManagedCopy` adopts only ownerless copies, so a
   stale-UID copy can block validation as a collision. Should a managed-copy
   labeled object with a stale ClusterInstance ownerReference be adoptable?
4. Should repairs be exposed as a metric (counter by result) in addition to
   events?

### Test Plan

- Unit (fake client):
  - predicate admits only Delete events for managed or ClusterInstance-owned
    ConfigMaps;
  - reconcile drops UID mismatches, missing and deleting ClusterInstances;
  - a delete event recreates the missing copy from the current source;
  - a v1 delete event after a repoint to v2 ensures v2 and never recreates v1;
  - missing source emits a warning event and creates nothing;
  - a foreign object with the copy name is not overwritten;
  - an ownerless delete produces no request;
  - a partial failure across several references repairs the rest and returns a
    joined error.
- Envtest (planned): start the manager with an existing ClusterInstance
  and missing copy. Verify repair through the initial list alone, restart
  after a missed deletion, test leadership handover and exercise bursts
  of duplicate deletes. Verify that removing a reference stops repair.
- Live follow-up: repeat the deletion with the integrated operator, test
  UID reuse, deletion and reinstall teardown, source loss and return,
  and check that installer resources remain unchanged. Verify that GitOps
  does not repeatedly prune generated copies.
- Scale test: compare idle and startup behavior with repair enabled and
  disabled across thousands of owners. Record median and p95 recovery
  times, queue depth, API requests per second and memory usage during
  single and simultaneous deletions. See Implementation History for the
  prototype measurements.

### Graduation Criteria

- Unit and envtest suites pass; the shared helper keeps the existing copy and
  sync tests green.
- Live verification on a lab hub for the delete, stale-event, and sweep paths.
- Events and logs documented; the intentional-deletion contract documented.
- Verify Event delivery with the operator service account in a separate
  ClusterInstance namespace and measure the scale impact before release.
- No regression in ClusterInstance reconcile behavior.

### Upgrade / Downgrade Strategy

- Upgrade: the controller starts repairing on first boot; no data migration.
  Copies created by older builds are identified by ownerReference and the
  managed-copy label; both are stable since the shared feature shipped.
- Downgrade: an older build without the controller simply does not repair.
  No labels or annotations are removed or renamed, so an older build's copy,
  cleanup, and sync behavior is unaffected.

### Version Skew Strategy

During a rolling upgrade only one manager holds the leader lease, so only one
repair controller runs. Copies written by the previous version are read by the
same ownership rules; unknown additive annotations are preserved. The
controller matches the owner by kind and UID, never by apiVersion string.

### Operational Aspects of API Extensions

Not applicable; this proposal adds no API extensions.

## Implementation History

- 2026-12-16: a prototype `SharedCopyRepair` controller was validated live on
  an ACM hub with an installed OCP 4.22 spoke. A deleted copy was restored in
  about two seconds from the Delete event; after a repoint from v1 to v2, a
  delayed v1 delete event ensured v2 and did not recreate v1; a startup sweep
  created a copy that was missing before the operator started. The prototype
  is Delete-only, maps by owner name without the UID check, and sweeps with a
  direct list-and-repair loop; this proposal replaces those gaps with the UID
  check and a queue-routed sweep.
- 2026-12-22: on the cnfdt7 lab hub, the standalone prototype recreated
  a deleted managed copy. One timed run took 1.408 seconds from starting
  the delete command to observing a new UID, including CLI and API latency.
  The installed operator and Argo CD auto-sync were paused. The test used
  a temporary shared reference. A local reference was correctly skipped.
  The prototype also ran a direct startup sweep, so this run cannot establish
  whether the informer alone recovered a missing copy. Integrated startup,
  leadership changes and fleet-scale latency remain unverified.

## Alternatives

1. **An "ensure copies" step before the pre-empt in `ClusterInstanceReconciler`.**
   Rejected: it puts a new early branch in the hot path, must return
   immediately for ClusterInstances without shared references, and the
   controller-wide `WithEventFilter` makes attaching a ConfigMap watch there
   fragile.
2. **Let `SharedManifestSync` create missing copies.** Rejected: it mixes
   source-driven propagation with copy repair, breaking the single-ownership
   rule from EP #1056, and its reconcile is keyed on the shared namespace so
   copy events never reach it.
3. **Periodic requeue of ClusterInstances with shared references.** Rejected:
   polling with O(N) API reads per interval, and restoration waits for the
   interval rather than reacting to the deletion.
4. **Shortening the informer `SyncPeriod`.** Rejected: it redelivers every
   cached object cluster-wide, is still not immediate, and the artificial
   update is filtered by the ClusterInstance predicates anyway.
5. **An admission webhook preventing deletion of managed copies.** A
   complement, not a replacement: it does not cover deletions during operator
   downtime, namespace deletion, or cluster-admin overrides, and it changes
   the failure mode of intentional cleanup.

## Infrastructure Needed

None beyond the controller itself.
