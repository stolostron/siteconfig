---
title: node-grouping
authors:
  - "@cwilkers"
reviewers:
  - TBD
approvers:
  - TBD
api-approvers:
  - TBD
creation-date: 2026-05-11
last-updated: 2026-12-12
status: provisional
tracking-link:
  - https://redhat.atlassian.net/browse/CNF-21755
see-also:
  - "/docs/argocd.md"
replaces:
  - None
superseded-by:
  - None
---

# Node Grouping in SiteConfig

## Release Signoff Checklist

- [ ] Enhancement is `implementable`
- [ ] Design details are appropriately documented from clear requirements
- [ ] Test plan is defined
- [ ] Graduation criteria are defined
- [ ] User-facing documentation is updated

## Summary

Add node grouping to SiteConfig so that multiple nodes sharing common
configuration can be expressed once rather than repeated per node. An optional
`group` field on `NodeSpec` associates nodes with a named group. An optional
`spec.groups[]` array on `ClusterInstance` holds group-scoped settings
(pause, config refs, group template references) and a nested `nodeSpec`
for shareable NodeSpec operands (role, templateRefs, labels, and so on).
New ConfigMap families (`*-group-templates`, `*-grouped-node-templates`)
render once-per-group resources (InfraEnv, HyperShift NodePool) and
per-grouped-node resources (BareMetalHost) respectively, while existing
`*-node-templates-v1` ConfigMaps remain unchanged.

## Motivation

SiteConfig currently defines configurations on either a per-cluster or
a per-node basis, leading to duplication and scalability challenges:

- **HCP clusters:** Each node creates a separate InfraEnv and HyperShift
  NodePool with `replicas: 1`, requiring separate MachineConfig and
  PerformanceProfile ConfigMaps for each node.
- **AI/IBI clusters:** Same duplication of InfraEnv and node-level fields. 
- **Scalability:** Large clusters (50+ nodes) require hundreds of
  lines of nearly-identical nodeSpec configuration entries. ClusterInstance
  manifests may risk exceeding Kubernetes object size limits.

The fundamental issue is the lack of a grouping mechanism that allows
multiple nodes to share common configuration while maintaining individual
physical identities (BMC address, MAC address, hostname).

### User Stories

#### Story 0: Backwards Compatibility

As a cluster administrator upgrading the SiteConfig operator, I expect
existing ClusterInstance manifests with no `group` field to render the
same resources as before the upgrade.

**Requirements:**

- Stock `*-node-templates-v1` ConfigMaps MUST continue to create one
  InfraEnv (and for HCP, one NodePool with `replicas: 1`) per node,
  named by hostname.
- The operator must treat the absence of group definitions in a ClusterInstance
  as a no-op for any added group logic and rendering loops.
- Setting `node.group` while leaving `*-node-templates-v1` on the node
  is rejected by template-scope admission validation (see Field Rules),
  so the combination does not reach rendering. For ClusterInstance
  objects written before that validation existed, the operator MUST NOT
  change which resources are rendered on upgrade: rendering follows the
  node's effective `templateRefs` unchanged, the `.SpecialVars.GroupName`
  variable MAY be populated, and the original `*-node-templates-v1`
  templates MUST NOT use it for resource naming.
- The operator SHOULD surface a status condition or warning level log message
  when `group` is set but v1 node templates are still referenced (only
  possible for pre-existing objects; see above), recommending a
  switch to group/grouped-node templates.

#### Story 1: HCP Node Groups Rendered as NodePools

As a cluster administrator, I want to define one or more groups of
worker nodes so that each group renders one InfraEnv and one HyperShift
NodePool with `replicas` equal to the group's node count, instead of
one NodePool per node.

**Current state:** N workers produce N NodePools (`replicas: 1` each),
N InfraEnvs, N MachineConfig ConfigMaps, N PerformanceProfile ConfigMaps.

**Desired state:** G groups (e.g. 2 groups, 6 compute + 4 storage) produce
G NodePools, G InfraEnvs, G MachineConfig ConfigMaps, and G
PerformanceProfile ConfigMaps, each with `replicas` (where applicable) equal
to its group's member count (G ≤ N). A single homogeneous group is the same
flow with one entry.

**Requirements:**

- Documentation must explain the `spec.groups[]` entry and introduce
  the `groups[].templateRefs` field and `*-group-templates` ConfigMaps.
- Documentation must explain that grouped nodes must use
  `*-grouped-node-templates` (via `nodes[].templateRefs` or
  `groups[].nodeSpec.templateRefs`).
- Operator must create a special variable `.SpecialVars.NodeCount` during group
  template rendering loop.

#### Story 2: Configuration Deduplication Inside One ClusterInstance

As a cluster administrator with a large AI or HCP cluster, I want to
define shared NodeSpec operands (role, templateRefs, labels, boot mode,
etc.) once per group, under `nodeSpec`, instead of repeating them on every
node.

**Current state:** Every node repeats `role: worker`,
`templateRefs: [...]`, `ironicInspect: disabled`, etc.

**Desired state:** Shared node fields live under `spec.groups[].nodeSpec`;
each node supplies identity fields (hostname, BMC address, MAC address) and a
group name to associate the node with that group. Where a node's
configuration should differ, it overrides the group's `nodeSpec`.

#### Story 3: Pausing a Group's NodePool

As a HCP cluster administrator performing maintenance on a group of nodes
(e.g. firmware updates), I want to pause reconciliation of that
group's HyperShift NodePool without hand-editing the generated
NodePool. (Doing this with an AI cluster is intended as future work)

**Requirements:**

- `spec.groups[].paused` (optional, bool, default False) MUST be exposed during
  group-template rendering as `.SpecialVars.GroupPaused`, following the same
  pattern as `GroupName` and `NodeCount`.
- The built-in `hcp-group-templates-v1` NodePool template MUST create or exclude
  the NodePool's `spec.pausedUntil` field based on the value of `.SpecialVars.GroupPaused`.
- Toggling `groups[].paused` on an existing ClusterInstance MUST
  update the already-rendered group object (e.g. add or remove the NodePool's
  `spec.pausedUntil` field) on the next reconciliation.
- The operator itself SHOULD NOT special-case NodePool, or any other
  kind, to apply pause semantics. All group level objects related to a group may
  thus be rerendered during a change to pause status.

### Goals

#### General

1. Maintain backwards compatibility (Story 0).
2. Reduce configuration duplication across nodes that share common settings.
3. Support all current cluster types: AI, IBI, HCP.
4. Provide template variables (`GroupName`, `NodeCount`) for group-aware templates.
5. Support lifecycle operations (MCP/NodePool pause, scale, hardware
   maintenance) without side-effects.
6. Implement new special variables for machineconfig and performanceprofiles per group

#### Specific to HCP

1. Support HyperShift NodePool `replicas: N` from ClusterInstance definitions.
2. Implement a group-level pause capability for NodePools through group templates.
3. Use machineconfig and performanceprofiles names to link NodePool to ConfigMaps

#### Future

1. Anticipate future NMState deduplication.
2. Anticipate future late-binding scenarios, possibly with a new NodeGroup CR in
   a separate EP.
3. Anticipate ACM Unification of the NodePool/MCP Interface see [Future Work](#future-work)
4. Make machineconfig and performanceprofiles ConfigMaps or other CRs available
   to unified MCP interface

### Non-Goals

1. **NMState deduplication:** Sharing NMState configurations with per-node
   overrides (MAC, IP) is future work outside this enhancement. `groups[].nodeSpec`
   SHOULD NOT include `nodeNetwork` without a mechanism to allow templating node
   identity values.
2. **Reserved default group or auto-grouping:** There MUST NOT be a reserved
   `default` group or automatic grouping by cluster name. (See story 0)
3. **Nodes defined outside of ClusterInstance:** A separate CR to designate
   nodes for future late-binding to an arbitrary set of clusters is not part of
   this enhancement. See [Future Work](#future-work).
4. **ACM's unified NodePool/MCP interface:** This EP will anticipate, but
   not attempt to implement any part of ACM's planned cross-project work to
   unify how NodePools and MachineConfigPools are represented. MachineConfig and
   PerformanceProfile lists will be available for HCP functionality, but not yet
   implemented in templates for assisted installer clusters.

## Proposal

### Terminology

The key words "MUST", "MUST NOT", "REQUIRED", "SHALL", "SHALL NOT",
"SHOULD", "SHOULD NOT", "RECOMMENDED", "MAY", and "OPTIONAL" in this
document are to be interpreted as described in RFC 2119.

- **group:** A string `NodeSpec.group` identifying which group a
  node belongs to.
- **`spec.groups[]`:** An array on `ClusterInstance.spec` holding named
  entries. Group-only fields (`paused`, `machineConfigRefs`, `tuningConfigRefs`,
  `templateRefs`, `extraLabels`, `extraAnnotations`) sit on the
  entry. Shareable node fields sit under `nodeSpec`.
- **`spec.groups[].nodeSpec`:** The shareable subset of `NodeSpec` for
  nodes that reference the group.
- **group templates:** ConfigMaps rendered once per unique group value
  (e.g. `ai-group-templates-v1`). Contain resources like InfraEnv and
  HyperShift NodePool.
- **grouped-node templates:** ConfigMaps rendered once per node within a group
  (e.g. `ai-grouped-node-templates-v1`). Contain per-node resources like
  BareMetalHost.
- **avoid "pool":** SiteConfig types and fields SHOULD NOT use `pool` or
  `NodePool` to avoid confusion and naming conflicts with HyperShift's
  `NodePool`.

### Workflow Description

**Actors:** Cluster administrator, SiteConfig operator.

1. **Define ClusterInstance:** (Unchanged) Start with existing or create new, defining
  cluster level variables and node lists.

2. **Identify groups:** (New) Add optional `spec.groups[]` entries. Put
   group-only settings on the entry and shared node fields under
   `nodeSpec`.

3. **Assign nodes to groups:** (New) Set `node.group` on each node that
   should participate in grouping.

4. **Select templates:** (New) Point `groups[].templateRefs` at
   `*-group-templates` ConfigMaps and `groups[].nodeSpec.templateRefs`
   (or the node's `templateRefs`) at `*-grouped-node-templates`
   ConfigMaps. Ungrouped nodes keep `*-node-templates-v1`.

5. **Consolidate NodeSpec variables:** (New) Add any shared node variables like
   `role: worker` under `spec.groups[].nodeSpec`. If working from an existing
   ClusterInstance, delete the same variables from node entries.

6. **SiteConfig processes the ClusterInstance:** (New processes in operator only)
   - Renders cluster-level templates.
   - For each unique `group` value: renders `groups[].templateRefs`
     (InfraEnv, HyperShift NodePool with `replicas: NodeCount`).
     This loop applies `groups[].extraLabels` and
     `groups[].extraAnnotations` to those CRs. It MUST NOT apply
     `groups[].nodeSpec.extraLabels` or
     `groups[].nodeSpec.extraAnnotations`.
   - For each node: renders the node's `templateRefs` (inherited from
     `groups[].nodeSpec` or listed on the node) once per node, using the
     merged node fields. This loop MUST NOT apply `groups[].extraLabels`
     or `groups[].extraAnnotations`.

7. **Monitor deployment:** (Unchanged) Observe and propagate status conditions of created
   cluster CRs to `ClusterInstance.Status`.

### API Extensions

#### ClusterInstance Extensions

```yaml
apiVersion: siteconfig.open-cluster-management.io/v1alpha1
kind: ClusterInstance
spec:
  groups:                           # NEW, optional
    - name: workers                 # MUST be unique; matches node.group
      paused: false                 # optional; see Group Pause
      machineConfigRefs:           # optional; see Group Config Refs
        - worker-machineconfig
      tuningConfigRefs:             # optional; see Group Config Refs
        - worker-performanceprofile
      extraAnnotations:             # group-template CRs only
        NodePool:
          example.com/owner: platform
      extraLabels:                  # group-template CRs only
        InfraEnv:
          tier: compute
      templateRefs:                 # rendered once per this group
        - name: ai-group-templates-v1
          namespace: siteconfig-operator
      nodeSpec:                     # shareable NodeSpec operands for member nodes
        role: worker
        templateRefs:               # inherited by grouped nodes
          - name: ai-grouped-node-templates-v1
            namespace: siteconfig-operator
        # Other shareable fields: cpuArchitecture, bootMode, ironicInspect,
        # automatedCleaningMode, installerArgs, ignitionConfigOverride,
        # nodeLabels, extraAnnotations, extraLabels, suppressedManifests,
        # pruneManifests, rootDeviceHints — see the shared-field
        # table below.
  nodes:
    - hostName: worker1.example.com
      group: workers                # NEW, optional; references groups[].name
      bmcAddress: idrac-virtualmedia://192.168.1.10/redfish/v1/Systems/System.Embedded.1
      bootMACAddress: "AA:BB:CC:DD:EE:01"
      bmcCredentialsName:
        name: worker1-bmc
      # templateRefs MAY be omitted when groups[].nodeSpec.templateRefs supplies them
    - hostName: worker2.example.com
      group: workers
      bmcAddress: idrac-virtualmedia://192.168.1.11/redfish/v1/Systems/System.Embedded.1
      bootMACAddress: "AA:BB:CC:DD:EE:02"
      bmcCredentialsName:
        name: worker2-bmc
```

**Field rules:**

- `groups[].name` MUST be unique within the ClusterInstance.
- Every `groups[]` entry MUST have at least one member node (a node whose
  `group` equals its `name`), and every `nodes[].group` MUST reference a defined
  group. See Implementation Note 5 for why empty groups are rejected rather
  than skipped.
- Group-only fields (`name`, `paused`, `machineConfigRefs`, `tuningConfigRefs`,
  `templateRefs`, `extraLabels`, `extraAnnotations`) live on the
  `groups[]` entry. `extraLabels` and `extraAnnotations` here apply
  only to CRs rendered from that group's `templateRefs`, and they
  replace the `spec.extraLabels` / `spec.extraAnnotations` entry for the same
  Kind rather than merging with it (see [Extra Labels and Annotations
  Scope](#extra-labels-and-annotations-scope)).
- Fields intended for member nodes live under `groups[].nodeSpec`. The
  CRD schema for `nodeSpec` MUST be the shareable subset of `NodeSpec`.
- Identity fields MUST NOT be accepted on `groups[].nodeSpec`. The schema MUST
  omit them. A structural schema prunes keys it does not define, so an identity
  field set on `groups[].nodeSpec` is dropped by the API server rather than
  rejected, reflecting existing behavior for fields in `nodes[]`.
- `groups[].templateRefs` are rendered once for that group.
- `groups[].nodeSpec.templateRefs` are node templates inherited by
  members. A node MAY omit `templateRefs` when its group's
  `nodeSpec.templateRefs` supplies them. When both are set, they are a
  list union (see the shared-field table below).
- `templateRefs` at `.spec` remains the cluster-scoped template list.
  Group-level `templateRefs` live on the `groups[]` entry, so the two are
  distinguished by scope rather than by name. The abandoned label-only
  path would have defined group templates at cluster scope, spelled
  `.spec.groupTemplateRefs` (a distinct name, because `.spec.templateRefs`
  is the cluster template list). It is not part of this proposal
  (see [Alternatives — Label-Only
  Grouping](#label-only-grouping)).
- **Template-scope admission validation:** validating admission classifies
  the *built-in* (default) template families — `*-cluster-templates-v1`,
  `*-node-templates-v1`, `*-group-templates-v1`,
  `*-grouped-node-templates-v1` — by name and MUST reject a built-in
  template used in the wrong scope or grouped/ungrouped context:
  - a grouped node (`node.group` set) whose effective `templateRefs`
    (after union with `groups[].nodeSpec.templateRefs`) includes a
    built-in `*-node-templates-v1`,
  - a built-in grouped-node `*-grouped-node-templates-v1` on an
    ungrouped node,
  - a built-in `*-group-templates-v1` referenced from node-scope
    templateRefs.
  Users MAY substitute custom template ConfigMaps for the built-in ones.
  Admission MUST NOT reject or warn merely because a built-in template is
  absent from an expected scope: only the presence of a built-in
  template in the wrong context is an error. Custom template names are
  never classified.
- The group template render loop is a no-op when `groups` is unset.
  Group is the only scope that may be a no-op.

Fields fall into three sets: group-only, shared, and node-only.

**Group only:**

These fields live on the `groups[]` entry and are used
while rendering that group's templates.

| Field | Notes |
|---|---|
| `name` | MUST be unique; matches `node.group` |
| `paused` | Exposed as `.SpecialVars.GroupPaused` |
| `machineConfigRefs` | |
| `tuningConfigRefs` | |
| `templateRefs` | Rendered once per group |
| `extraAnnotations` | Group-template CRs only. Replaces `spec.extraAnnotations` for a Kind the group defines. |
| `extraLabels` | Group-template CRs only. Replaces `spec.extraLabels` for a Kind the group defines. |

**Shared:**

These fields may be set on `groups[].nodeSpec` and on the
node. The node value is the more specific one.

- `Scalar merge` means the `nodeSpec` value and the node value are
  merged, and the most specific case wins.
- `List union` means the `nodeSpec` list and the node list are combined
  using set union logic.
- `Map union by key` means maps on `nodeSpec` and the node are combined
  by key. On a key collision, the most specific value stands.
- `Per-Kind replacement` means a Kind the node defines replaces the
  `nodeSpec` map for that Kind; Kinds the node does not define are
  inherited from `nodeSpec`.

| Field | Conflict strategy | Notes |
|---|---|---|
| `rootDeviceHints` | Scalar merge | |
| `role` | Scalar merge | |
| `cpuArchitecture`  | Scalar merge | Selected at the group level for grouped nodes. Admission rejects a grouped node setting. `nodes[].cpuArchitecture` is retained for ClusterInstances without groups. |
| `bootMode` | Scalar merge | |
| `ironicInspect` | Scalar merge | |
| `automatedCleaningMode` | Scalar merge | |
| `installerArgs` | Scalar merge | |
| `ignitionConfigOverride` | Scalar merge | Node-level BareMetalHost override. Distinct from cluster `spec.ignitionConfigOverride`, which still targets the group's InfraEnv. |
| `suppressedManifests` | List union | Applied in the node render loop. The cluster-level list still applies to every loop. |
| `pruneManifests` | List union | Same scope rule as `suppressedManifests`. |
| `templateRefs` | List union | Union with `nodes[].templateRefs` |
| `nodeLabels` | Map union | |
| `extraAnnotations` | Per-Kind replacement | Member-node render loop only. Replaces `groups[].nodeSpec.extraAnnotations` for a Kind the node defines; see [Extra Labels and Annotations Scope](#extra-labels-and-annotations-scope). |
| `extraLabels` | Per-Kind replacement | Member-node render loop only. Replaces `groups[].nodeSpec.extraLabels` for a Kind the node defines; see [Extra Labels and Annotations Scope](#extra-labels-and-annotations-scope). |

**Node only:**

These fields may be defined only on the node. They are unsupported on
`groups[].nodeSpec`: the structural CRD schema omits them. With
`fieldValidation: Ignore` the API server silently prunes the key; with `Warn`
it prunes and returns a warning; with `Strict` (server-side validation,
`kubectl`'s default) it rejects the request.

| Field | Notes |
|---|---|
| `hostName` | |
| `bmcAddress` | |
| `bmcCredentialsName` | Credentials are not sharable because some mechanisms delete Secrets with bareMetalHost |
| `bootMACAddress` | |
| `hostRef` | |
| `nodeNetwork` | NMState dedup is future work |

#### Extra Labels and Annotations Scope

`spec.extraLabels` and `spec.extraAnnotations` are keyed by Kind. SiteConfig
resolves them per rendered object with the same scope hierarchy it uses for the
other fields, but the unit of resolution is the Kind: **a Kind defined at a more
specific scope replaces the map for that Kind instead of merging with the
less specific map.** The less specific map is only a fallback for Kinds the more
specific scope does not define.

```text
node (effective) > group > .spec
```

- Objects rendered from `groups[].templateRefs` use the group's map for a
  Kind when the group defines that Kind, and `spec`'s map otherwise. They never
  see `groups[].nodeSpec` or node values.
- Objects rendered from a node's templates use the node's effective map for a
  Kind when it defines that Kind, and `spec`'s map otherwise. For a member node
  the effective map resolves per Kind: a Kind defined in
  `nodes[].extraLabels`/`extraAnnotations` replaces
  `groups[].nodeSpec.extraLabels`/`extraAnnotations` for that Kind, and Kinds
  the node does not define come from `groups[].nodeSpec`. The result then
  replaces `spec`'s map for that Kind as a whole.
- Values already present in the template are not overwritten; the extra maps
  only supply keys the template did not set.

Ungrouped nodes are unaffected: with no group values to merge, the effective
node map is the node's own map, and the existing fallback to `spec` by Kind is
unchanged.

#### Template ConfigMap Families

Existing families (unchanged):

| Family | Cardinality | Examples |
|---|---|---|
| Cluster | Once per ClusterInstance | `hcp-cluster-templates-v1`, `ai-cluster-templates-v1`, `ibi-cluster-templates-v1` |
| Node (ungrouped) | Once per node | `hcp-node-templates-v1`, `ai-node-templates-v1`, `ibi-node-templates-v1` |

New families:

| Family | Cardinality | Examples |
|---|---|---|
| Group | Once per unique group | `hcp-group-templates-v1`, `ai-group-templates-v1` |
| Grouped node | Once per grouped node | `hcp-grouped-node-templates-v1`, `ai-grouped-node-templates-v1` |

### Siteconfig Impact

**Controllers affected:**

- **ClusterInstanceReconciler:** Modified to iterate over unique `group`
  values and render `groups[].templateRefs` once per group, in addition to
  the existing cluster and per-node loops.

**Rendering pipeline:**

```text
ClusterInstance
  |
  +-- cluster templateRefs (once)
  |
  +-- groups[].templateRefs (once per unique group)
  |
  +-- each node's templateRefs (once per node)
        |-- ungrouped: *-node-templates-v1
        +-- grouped:   *-grouped-node-templates-v1
```

**Template variables:**

| Variable | Cluster templates | Group templates | Node / grouped-node templates |
|---|---|---|---|
| `.Spec.*` | ClusterInstance.spec | same | same |
| `.SpecialVars.CurrentNode` | empty | n/a | identity + merged `groups[].nodeSpec` fields |
| `.SpecialVars.GroupName` | n/a | `node.group` value | `node.group` (unset if no group) |
| `.SpecialVars.NodeCount` | n/a | number of nodes in group | n/a |
| `.SpecialVars.GroupPaused` | n/a | `groups[].paused` (bool, default `false`) | n/a |
| `.SpecialVars.MachineConfigRefs` | n/a | `groups[].machineConfigRefs` (list of ConfigMap names) | n/a |
| `.SpecialVars.TuningConfigRefs` | n/a | `groups[].tuningConfigRefs` (list of ConfigMap names) | n/a |

- `.SpecialVars.GroupName` MUST equal `node.group` when set. When `group`
is unset, `GroupName` MUST be unset.
- Group and grouped-node templates MUST key shared resources with `GroupName` and
identity resources with `CurrentNode.HostName` respectively.
- A built-in group template in a node's effective templates (its own
`templateRefs` plus `groups[].nodeSpec.templateRefs`) MUST be rejected by
validation, as MUST a built-in grouped-node template on a node without
`node.group` set. Custom template names are not classified.
- `.SpecialVars.GroupPaused` MUST equal `groups[].paused` (default
  `false` when unset) and SHOULD NOT be exposed to node / grouped-node
  templates; see [Group Pause](#group-pause).
- `.SpecialVars.MachineConfigRefs` and `.SpecialVars.TuningConfigRefs` MUST
  equal `groups[].machineConfigRefs` and `groups[].tuningConfigRefs`
  respectively (empty list when unset) and SHOULD NOT be exposed to
  node / grouped-node templates; see
  [Group Config Refs](#group-config-refs).

**Merge and override rules:**

*Ungrouped (Story 0):*

NodeSpec fields defined only in node. Today's behavior is unchanged.

*Grouped:*

For member nodes, `nodes[]` > `groups[].nodeSpec` > post-merge default
(`master`/`UEFI`/`disabled`); `cpuArchitecture` falls back to
`.spec.cpuArchitecture`.

- **Scalars** As defined above, the definition of scalar fields override to the
most specific scope.
- **Maps** `nodeLabels` is unioned by key, with collisions resolved to the most
specific scope. `extraLabels` and `extraAnnotations` are resolved per Kind: a
Kind the node defines replaces the group's map for that Kind.
- **Lists** Simple union.

**Clearing inherited values:** a member node can override a value supplied by
its group but cannot always remove it. An empty scalar is treated as unset, so
leaving a scalar empty at the node scope inherits the group's value. The
affected scalars are `role`, `cpuArchitecture`, `bootMode`,
`automatedCleaningMode`, `ironicInspect`, `installerArgs`, and
`ignitionConfigOverride`. `rootDeviceHints` behaves the same way: an omitted
node value inherits the group's. `nodeLabels` is unioned by key, so a node can
override a group-provided key but cannot remove it. `extraLabels` and
`extraAnnotations` replace the group's map for a Kind the node defines, so a
node can drop the group's entries for that Kind but not for a Kind it does not
define. List fields (`suppressedManifests`, `pruneManifests`, `templateRefs`)
are unioned, so a node cannot remove group entries. To give a member different
behavior, set a non-empty value at the node or move the node to a group that
does not set the field. For `role`, `bootMode`, and `automatedCleaningMode`,
the post-merge rendering default (`master`, `UEFI`, `disabled`) can be
requested by setting that value explicitly.

`cpuArchitecture` is selected at the group level for grouped nodes. The group
InfraEnv is shared by all member nodes and renders
`groups[].nodeSpec.cpuArchitecture`, falling back to
`.spec.cpuArchitecture`. A per-node `cpuArchitecture` would apply only to that
node's BareMetalHost and could not be reflected in the shared InfraEnv, so it
is not supported on grouped nodes; admission rejects a member node that sets
`cpuArchitecture` whether or not its group defines one (the shared InfraEnv
resolves `groups[].nodeSpec.cpuArchitecture` falling back to
`.spec.cpuArchitecture`, and a per-node value could only mismatch it).
`nodes[].cpuArchitecture` remains available for ClusterInstances without
groups.

### Group Pause

`.SpecialVars.GroupPaused` (see Story 3) is scoped to group-template
rendering. SiteConfig passes the boolean through as-is and
SHOULD NOT interpret it for specific GVKs; mapping it onto a kind's
native pause field (e.g. NodePool `spec.pausedUntil`) is the
template's job. Because that mapping lives in the template, adapting to ACM's
eventual unified NodePool/MCP interface (see [Future Work](#future-work)) may
only require updating the shipped template.

### Group Config Refs

`.SpecialVars.MachineConfigRefs` and `.SpecialVars.TuningConfigRefs` carry
the group's `machineConfigRefs` / `tuningConfigRefs` — each a list of
names — to group-template rendering. The operator provided
`hcp-group-templates-v1` template provides a NodePool definition that
populates `spec.config` and `spec.tuningConfig` (both `[]LocalObjectReference`)
to point to ConfigMaps that must be provided by the customer.
SiteConfig treats the entries as opaque names; ACM's unified NodePool/MCP
interface (see [Future Work](#future-work)) may choose another mechanism for
providing MachineConfigs and PerformanceProfiles than encapuslating them in
ConfigMaps as HCP does.

`machineConfigRefs` and `tuningConfigRefs` follow the same day-0/day-N
contract as `.spec.extraManifestsRefs`: they are mutable at all times,
changes on a provisioned cluster are accepted by the webhook, and
validation of the rendered change is left to the installer/consumer
(for example HyperShift validates NodePool `spec.config` /
`spec.tuningConfig` updates). There is no group-level immutability rule
for them.

### Risks and Mitigations

- **Merge logic complexity:**
  Three-level merge (Node > `groups[].nodeSpec` > Cluster) may produce
  unexpected effective configurations.

  *Mitigation*: Clear documentation, validation warnings.

- **Template migration effort:** Users switching from ungrouped to
  grouped must select new ConfigMaps.

  *Mitigation*: Provide built-in `*-group-templates-v1` and
  `*-grouped-node-templates-v1` for each cluster type. Document
  migration steps.

- **HCP NodePool replica drift:** `replicas` in the NodePool may
  diverge from the actual node count if nodes are added or removed.

  *Mitigation*: Reconciler SHOULD recompute `NodeCount` on changes.

### Drawbacks

- **Increased API surface:** `spec.groups[]` and `node.group` add new
  fields to ClusterInstance.
- **Template proliferation:** Two new ConfigMap families per cluster type.
- **Testing complexity:** Merge logic, mixed grouped/ungrouped nodes,
  and per-cluster-type template variants all require dedicated test scenarios.
  Node count sanity checks will require a pass through group and node fields
  first.

## Design Details

### Implementation Notes

1. **One group per node:** A node MUST reference at most one group.

2. **Defaults are applied after the merge:** `NodeSpec.role`, `bootMode`, and
   `automatedCleaningMode` MUST NOT carry a `+kubebuilder:default`. A CRD
   default is persisted on create, so a defaulted node value cannot be
   distinguished from one the user authored, and it would shadow
   `groups[].nodeSpec` during the merge. The rendering defaults (`master`,
   `UEFI`, `disabled`) MUST instead be applied after the merge, only to
   fields left unset at both the node and group scope.

   - **Backwards compatibility (Story 0):** the post-merge defaults MUST equal
     the kubebuilder defaults they replace (`master`, `UEFI`, `disabled`).
     Every consumer of a node spec — template rendering, validation, agent
     counting — MUST read the effective (merged and defaulted) spec, so an
     ungrouped ClusterInstance renders identically whether or not the API
     server persisted the former defaults.

   - **Changing defaults on an existing cluster:** joining a group can change a
     node's effective defaults without the node itself changing, because a node
     that relied on a rendering default inherits the group's value instead.
     The webhook MUST reject a day-N update that changes an existing node's
     effective `role`, `bootMode`, or `automatedCleaningMode`. Permitted
     updates SHOULD emit an admission warning when these values change. See
     Note 4 for how post-provisioning group changes are validated.

   - **Pre-upgrade persisted defaults (upgrade residue):** nodes created under
     the pre-grouping CRD have its defaults (`role: master`, `bootMode: UEFI`,
     `automatedCleaningMode: disabled`) persisted in the stored
     ClusterInstance. Removing the `+kubebuilder:default` markers does not
     clear them, and GitOps apply cannot remove a field the manifest never
     contained — so such values outrank `groups[].nodeSpec` in the merge.
     This can only be true today for fields the user omitted from their
     manifest (in practice `automatedCleaningMode`). The webhook MUST emit an
     admission warning — not a rejection — when an update makes a node join a
     group (or a group gains a field) and the node's stored value for `role`,
     `bootMode`, or `automatedCleaningMode` matches the former CRD default
     while the group sets a different value, telling the user the stored value
     predates the upgrade and outranks the group. On a provisioned node the
     effective `role`/`bootMode`/`automatedCleaningMode` is immutable, so the
     group must not set a different value from the node's effective value;
     the stored default can only be cleared before provisioning.
     (Distinguishing an old default from user intent is heuristic, hence
     warning, not rejection.) This residue MUST also be covered in the
     release notes when this enhancement ships.

3. **IBI group templates:** IBI is currently a SNO-only case, so grouping has
   no use in the shipped IBI templates and we SHOULD NOT ship an
   `ibi-group-templates-v1` ConfigMap yet. This is a shipping convention, not an
   API restriction: the group render loop and validation MUST NOT reject
   `spec.groups` based on `clusterType`, so a user can supply custom templates
   through `groups[].templateRefs` and `groups[].nodeSpec.templateRefs` to
   explore IBI grouping. If IBI gains multi-node support, first-class IBI group
   templates can be added without an API change.

4. **Post-provisioning group changes:** Adding and removing groups on a
   ClusterInstance that has already been provisioned MUST be possible. A node
   can join or leave a group, and `groups[]` entries can be added or removed, as
   long as the change does not alter an existing node's effective configuration
   in a way that conflicts with the immutability of the manifests already
   applied to that node. Immutability barriers MUST therefore be based on the
   effective (group-merged and defaulted) node spec, not on the raw
   `nodes[].group` or `groups[]` paths: the same raw change is safe when the
   group's values match the node's current values and unsafe when they do not.

   - The webhook MUST reject an update that changes an existing node's effective
     value for a field whose rendered value is immutable on a provisioned node —
     at minimum `role`, `cpuArchitecture`, `bootMode`,
     `automatedCleaningMode`, `rootDeviceHints`, `installerArgs`, and
     `ignitionConfigOverride`. Such a change is a user error: the manifests
     already applied to the node cannot be updated to match.
   - A change that leaves every existing node's effective spec unchanged MUST
     be accepted. Examples: adding a group whose `nodeSpec` matches the values
     the nodes already have, moving nodes between groups with identical
     `nodeSpec` values, or adding a group used only for group-scoped resources,
     `extraLabels`, and `extraAnnotations`.
   - Where the webhook cannot determine from the ClusterInstance alone whether
     a rendered object will change — for example, adding `groups[].templateRefs`
     that create a new group-scoped InfraEnv or NodePool — it SHOULD accept the
     request and emit an admission warning rather than reject it. Detection
     that requires rendering belongs in reconciliation, not admission.

5. **Empty groups are rejected:** A `groups[]` entry MUST have at least one
   member node. The group render loop visits every `groups[]` entry and does not
   filter out groups without members; membership reaches the templates only as
   `.SpecialVars.NodeCount`. A group with no members would therefore render real
   objects with no backing nodes — for example an HCP `NodePool` with
   `spec.replicas: 0` and an `InfraEnv`, or an AI `InfraEnv` with no hosts —
   rather than rendering nothing. Validation MUST
   reject the entry instead of introducing a "skip when empty" rule, which would
   make a typo or an abandoned group silently render nothing. The remedy is to
   assign a node to the group, or to delete the group in the same update; the
   latter means removing a group's last member is not a standalone edit.

### Open Questions

1. **Group label key:** What label key should the group templates use
   for HyperShift NodePool `agentLabelSelector`?
   Proposal: `siteconfig.open-cluster-management.io/group`.

2. **Template Mismatch:** Should there be any kind of detection and warning if a
   user fails to change templates when adding groups?
   **Partial answer:** Some validation is performed that the default non-grouped
   node templates are not used with grouped nodes, but full enforcement that
   each Kind only shows up in one scope per CI is outside this EP.

### Test Plan

**Unit Tests:**

- Backwards compatibility: ungrouped ClusterInstance renders identically
- Merge logic for all field types (union, scalar, nested), reading
  shareable node fields from `groups[].nodeSpec`
- Validation of group references and constraints
- Post-merge defaulting of role, bootMode, and automatedCleaningMode, and
  explicit node values taking precedence over group values and defaults
- Mixed grouped/ungrouped node rendering
- `.SpecialVars.GroupPaused` correctly reflects `groups[].paused`
  during group-template rendering, and is absent/false by default
- Reconciliation re-renders and re-applies a group's rendered objects
  on every pass regardless of `GroupPaused`, i.e. a paused group is
  never skipped or short-circuited by the apply loop
- Post-provisioning group changes: adding a group whose values match the
  nodes, moving nodes between groups with identical values, and removing a
  group are accepted; a change that would alter an existing node's effective
  immutable attributes is rejected by the webhook

**Integration Tests:**

- HCP cluster with multi-replica NodePools from groups
- AI cluster with grouped nodes sharing InfraEnv
- Grouped node rejected when a built-in `*-node-templates-v1` ref
  (node's own or inherited via `groups[].nodeSpec.templateRefs`) survives
  the union; accepted when the default refs are replaced by custom ones
- Built-in `*-grouped-node-templates-v1` rejected on an ungrouped node
- Built-in `hcp-group-templates-v1` sets/clears NodePool
  `spec.pausedUntil` based on `groups[].paused`
- Toggling `groups[].paused` (`false` → `true` → `false`) on an
  existing ClusterInstance updates the already-rendered NodePool's
  `pausedUntil` in place on the next reconciliation, with no manual
  intervention

**E2E Tests:**

- Deploy HCP cluster with heterogeneous groups
- Deploy AI cluster with grouped workers
- Lifecycle: add/remove nodes from groups, verify re-reconciliation
- Pause a group's NodePool, confirm the NodePool controller halts
  node-level changes, then unpause and confirm the NodePool resumes
  reconciling and the node-level changes proceed
- Downgrade AI cluster with grouped workers using `pruneManifests` on the
  group InfraEnv: verify deletion completes, member BareMetalHosts stay
  provisioned with unchanged state/annotations, no host re-provision, and
  the per-node InfraEnvs render and take over cleanly after ungrouping
- Downgrade HCP cluster with grouped workers: per-node NodePools render
  before the group NodePool deletion; explicit group NodePool deletion
  releases Agents which are then claimed by the per-node NodePools' label
  selectors; BareMetalHosts remain provisioned; the hosted cluster retains
  every worker through the transition with no re-registration or reset;
  a deletion attempt out of order (before per-node NodePools exist) is
  documented as forbidden

### Graduation Criteria

- [ ] Design reviewed and approved by maintainers
- [ ] `group` field added to NodeSpec API
- [ ] `spec.groups[]` added to the ClusterInstance API, with shareable
      node fields nested under `groups[].nodeSpec`
- [ ] Group-level and grouped-node template rendering implemented
- [ ] Merge logic for group defaults and node overrides implemented
- [ ] Built-in `*-group-templates-v1` and `*-grouped-node-templates-v1`
      for HCP and AI
- [ ] `spec.groups[].paused` and `.SpecialVars.GroupPaused` implemented
      (see [Group Pause](#group-pause))
- [ ] Unit, integration, and E2E tests passing
- [ ] Validation webhooks for group references
- [ ] User-facing documentation and migration guide
- [ ] Released in version X.Y.Z

### Upgrade / Downgrade Strategy

**Upgrade:**

- Purely additive. Existing ClusterInstances without `group` or
  `groups[]` continue to work unchanged (Story 0).
- Users opt in by adding `spec.groups[]`, setting `node.group`, and
  switching templates.
- Nodes created before this enhancement may carry pre-upgrade CRD
  defaults (`automatedCleaningMode: disabled` in particular) persisted in
  the stored ClusterInstance. Such stored values outrank `nodeSpec` values
  on the node's group and cannot be cleared by a GitOps manifest that
  omits them; see Implementation Note 2. The webhook emits an admission
  warning when this would silently override a group's value. The group must
  not set a different effective value from the node's existing value on a
  provisioned node (see Implementation Note 4); the stored default can only
  be cleared before provisioning. Documented in the release notes.

**Downgrade (removing grouping):**

Pruning only deletes objects present in the current render that match a
`pruneManifests` kind entry (`ResourceRef` matches APIVersion + Kind only).
A group's objects leave the render the moment its nodes are ungrouped, so
they must be retired in stages while they are still rendered:

1. **Retire the group InfraEnv first (AI and HCP).** While the cluster is
   still grouped, add a temporary `pruneManifests` entry for InfraEnv at
   `.spec` (cluster-level, so it also matches the group-scope render). On
   the next reconciliation the group InfraEnv is deleted, in descending
   sync-wave order, before any new objects are applied. Deleting the
   InfraEnv does not touch the member BareMetalHosts — they are separate
   Kind objects and remain provisioned — but it removes the boot/register
   artifact source, so this step MUST NOT be performed while any group
   member is still provisioning or unregistering.
2. **Revert to per-node rendering.** In one update: copy every shared field
   each node inherits from `groups[].nodeSpec` onto the node so its effective
   spec is unchanged (see Implementation Note 4), remove `group` from each node,
   remove `spec.groups[]`, restore `*-node-templates-v1` on each node, and drop
   the temporary prune entry. Per-node InfraEnv / NodePool (`replicas:
   1`) / BareMetalHost render as before.
3. **Delete the leftover group NodePool (HCP only).** After ungrouping, the
   group NodePool is no longer rendered, so `pruneManifests` cannot reach
   it; delete it explicitly once the per-node NodePools have rendered:
   `oc -n <hosted-cluster-namespace> delete nodepool.hypershift.openshift.io <group-name>`.
   Deleting an HCP NodePool deletes its Machines/Agents: a provisioned
   BareMetalHost is not reset, but the hosted cluster loses those workers
   until a per-node NodePool's selector claims the released Agent. Deleting
   it *before* the per-node NodePools exist therefore removes the group's
   workers from the hosted cluster and can strand nodes outside any
   NodePool — order is mandatory.

**BMH safety requirements:** a deleted InfraEnv does not deprovision, reset,
or alter BareMetalHost state; a deleted NodePool releases the agent without
de-provisioning the host. Both claims, and the Agent re-claim by per-node
NodePools (selected by their per-node labels), are assumptions that
`pruneManifests`-based downgrade MUST NOT ship without — see the E2E tests
below. If testing shows the group NodePool deletion resets or strands
BMHs, the fallback is to pause the group first
(`groups[].paused`, NodePool `spec.pausedUntil`), scale the members out of
the group one at a time behind per-node NodePools, or treat ungrouping an
HCP cluster as unsupported pending a reconciler-side deletion path for
group resources (tracked as future work).

**Downgrade to an older operator version:** older operators ignore unknown
`group` and `groups[]` fields; the staged procedure above must be complete
before installing the older operator, since it cannot render or prune
group-scoped objects.

### Version Skew Strategy

**SiteConfig operator vs ClusterInstance CRs:**

- Older operator ignores unknown `group` and `groups[]` fields.
- Newer operator handles both ungrouped and grouped ClusterInstances.

**SiteConfig vs Hub/ACM:**

- Generated resources (HyperShift NodePool, InfraEnv, etc.) are
  standard upstream types. No version skew concerns.

**SiteConfig vs templates:**

- Templates that do not use `GroupName` or `NodeCount` continue to work.
- Group template variables are populated only when nodes reference groups.

## Future Work

A namespace-scoped `NodeGroup` CR that includes `spec.nodes` from day
one (same shareable fields as `spec.groups[].nodeSpec`) is planned for a
follow-on enhancement. This would support:

- **Late-binding:** Nodes discovered and bound to clusters after cluster
  creation, rather than requiring all nodes in the ClusterInstance at
  creation time.
- **Shared inventory:** Multiple ClusterInstances referencing the same
  NodeGroup; each renders its own HyperShift NodePool binding to the
  shared nodes via agent selectors.
- **`ClusterInstance.spec.nodeGroups`:** A new field referencing
  NodeGroup CR names. `spec.nodes` MAY be empty when `nodeGroups` is
  set.
- In-line `spec.groups[]` MAY remain alongside the CR.

If a NodeGroup CR is introduced, it MUST include `spec.nodes` (inventory
is the reason the CR exists). A config-only CR without `spec.nodes` is
rejected; `spec.groups[]` already serves that purpose.

BMH ownership when two ClusterInstances reference one NodeGroup is
deferred to that enhancement.

### ACM Unification of the NodePool/MCP Interface

Separately, ACM has longer-term, cross-project work (outside the
scope of this EP) to unify how NodePools and MachineConfigPools are
represented and configured for assisted-installer-based clusters. This EP is
deliberately designed not to block that path:

- `spec.groups[]` and the group/grouped-node template ConfigMap
  families introduced here are additive and do not assume or encode a
  particular future NodePool/MCP interface.
- The [Group Pause](#group-pause) mechanism introduced by this EP
  (`spec.groups[].paused` exposed as `.SpecialVars.GroupPaused`) is
  deliberately kind-agnostic at the API/operator level.  When ACM's unified
  interface lands, only those templates would need to change, not the SiteConfig
  API or operator.
- Likewise, [Group Config Refs](#group-config-refs) exposes
  `machineConfigRefs` / `tuningConfigRefs` as plain ConfigMap name lists
  rather than typed NodePool or MachineConfigPool references, so they
  stay usable if ACM's unified interface changes how those configs
  are targeted.
- Designing or implementing ACM's unified NodePool/MCP interface
  itself is out of scope for this EP and is expected to be tracked as
  separate, follow-on work.

## Implementation History

- 2026-05-11: Initial proposal created
- 2026-06-01: Enhanced with requirements, design details, and examples
- 2026-06-10: Human review completed and pushed
- 2026-09-16: Refactored: ClusterInstance-only scope with `spec.groups[]`,
  NodeGroup CR moved to Future Work, rejected approaches consolidated
  under Alternatives, RFC 2119 normative language throughout
- 2026-09-25: Met with stakeholders and interested engineers to discuss EP.
  Multiple feedback items were provided.
- 2026-10-09: Implementing feedback from 9/25 meeting:
  - Added an exhaustive table of which `NodeSpec` fields are available on
  `groups[]` vs. node-only
  - Documented ACM's future unified NodePool/MCP interface as Future Work and a
  Non-Goal
  - Added `spec.groups[].paused` exposed to group templates
  as `.SpecialVars.GroupPaused` to be implemented purely as a group template
  special variable.
- 2026-10-15: Nested shareable node fields under `spec.groups[].nodeSpec`.
  Flat node fields on `groups[]` would make `extraLabels` and
  `extraAnnotations` ambiguous between group-rendered objects and member
  nodes.
  - Added `groups[].extraLabels` and `groups[].extraAnnotations` for
  CRs rendered from group templates, distinct from the `nodeSpec` copies.
- 2026-11-10: Documented that a member node cannot unset a value supplied by
  its group (empty scalars are treated as unset; maps and lists are unioned)
  and listed the affected fields with their workarounds.
- 2026-11-10: Implemented post-provisioning group changes (Note 4): day-N
  validation follows the effective node spec, so group additions, removals,
  and membership changes are accepted when existing nodes' effective immutable
  attributes are unchanged, and rejected when they are not. Group
  `machineConfigRefs` and `tuningConfigRefs` are mutable at all times,
  consistent with the `.spec.extraManifestsRefs` contract (see [Group Config
  Refs](#group-config-refs)), and `templateRefs` changes on a provisioned
  cluster emit a warning.
- 2026-11-11: Documented why a group with no member nodes is rejected (Note 5)
  rather than skipped: the group render loop visits every `groups[]` entry, so an
  empty group would still render group-scoped resources with no backing nodes.
- 2026-11-12: Resolved the `extraLabels`/`extraAnnotations` merge for member
  nodes: like the cluster-to-group rule, resolution is per Kind, so a Kind the
  node defines replaces the group `nodeSpec` map for that Kind instead of
  unioning by key. This keeps one rule for all extra-map scopes.
- 2026-12-01: Specified that `cpuArchitecture` is selected at the group level
  for grouped nodes. The shared group InfraEnv now renders
  `groups[].nodeSpec.cpuArchitecture`, falling back to
  `.spec.cpuArchitecture`; per-node `cpuArchitecture` is retained only for
  ClusterInstances without groups and is not supported on grouped nodes.
  Validation rejects a grouped node that sets `cpuArchitecture` (whether or
  not its group defines one).
- 2026-12-02: Implemented template-scope validation: built-in group templates
  referenced from a node's effective templates, and built-in grouped-node
  templates on nodes without `node.group`, are rejected at admission. Custom
  template names remain unclassified.
- 2026-12-08: Renamed the group-level template list from
  `groups[].groupTemplateRefs` to `groups[].templateRefs`. The distinct name
  was needed only while shareable node fields were flat on the `groups[]`
  entry and `templateRefs` was ambiguous; with those fields nested under
  `groups[].nodeSpec`, scope alone distinguishes group-level `templateRefs`
  from grouped-node `groups[].nodeSpec.templateRefs`.
- 2026-12-12: Abandoned label-only grouping: `nodes[].group` MUST
  reference a defined `spec.groups[]` entry; no cluster-scoped
  `.spec.groupTemplateRefs` catch-all (Open Question 3 resolved "no").
  The former user story was moved to [Alternatives](#alternatives) and the
  pausing story renumbered.
- 2026-12-12: Clarified that identity fields on `groups[].nodeSpec` are
  silently pruned by the structural schema (like unknown keys on `nodes[]`),
  not rejected; Story 1 now uses G for group counts; and group
  `machineConfigRefs`/`tuningConfigRefs` follow the `.spec.extraManifestsRefs`
  mutability contract (mutable at all times, consumer validates rendered
  changes) — see [Group Config Refs](#group-config-refs).
- 2026-12-12: Extended template-scope admission validation to reject built-in
  `*-node-templates-v1` on grouped nodes (after union with
  `groups[].nodeSpec.templateRefs`), enabled by dropping label-only grouping
  (Story 3 removed; templates MUST be declared via `spec.groups[]`). The
  rejection applies only to built-in template names used in the wrong scope
  or grouped/ungrouped context: custom template names replace the defaults
  without rejection or warning, and absence of a built-in template is never
  an error. Render-unchanged guarantee and the mismatch warning now apply
  only to pre-validation stored objects.
- 2026-12-12: Added the pre-upgrade persisted-defaults webhook warning (Note 2)
  and an Upgrade-section note: a warning — not a rejection — is emitted when a
  stored node value matching the former CRD default (`role`/`bootMode`/
  `automatedCleaningMode`, in practice the omitted-field default
  `automatedCleaningMode: disabled`) would override a group's value; the
  residue is also called out for the release notes.
- 2026-12-12: Rewrote the Downgrade procedure as a staged
  `pruneManifests`-based retirement of group objects (group InfraEnv pruned
  while still rendered; per-node render restored in one update; leftover
  HCP group NodePool deleted explicitly *after* the per-node NodePools
  exist, necessitated by kind-granular, current-render-only pruning), with
  BMH-safety requirements and downgrade E2E tests gating the assumption
  that InfraEnv deletion never resets BareMetalHosts and that released
  Agents are claimed by per-node NodePools.

## Alternatives

### Label-Only Grouping

Consolidate per-node InfraEnvs into one InfraEnv per group by setting only
a bare `group` value (or label) on `nodes[]`, without a matching
`spec.groups[]` entry. A cluster-scoped `.spec.groupTemplateRefs` field
(a distinct name, because `.spec.templateRefs` is the cluster template
list) would supply templates for undeclared groups.

**Rejected.** A nice-to-have that is inelegant to implement: it requires a
second cluster-scoped template path that exists only to satisfy the group
render loop for groups that are not declared in the spec, and it weakens
the "every `nodes[].group` MUST reference a defined group" validation.
Nodes are grouped only through an explicit `spec.groups[]` entry.

### Use "Pool" Terminology

Use `nodePool`, `pool`, or `nodePoolName` instead of `group`.

**Rejected.** "Pool" implies fungibility, which does not apply beyond
HCP. Overloading `NodePool` between a SiteConfig construct and the
HyperShift resource (`nodepools.hypershift.openshift.io`) causes
confusion. "Group" accurately conveys shared configuration while
maintaining individual node identities.

### Default GroupName to HostName When group Is Unset

Populate `.SpecialVars.GroupName` with the node's hostname so one
template family could name both per-node and grouped resources.

**Rejected.** Though this default could help a single template family serve
both cases, it could lead to confusion and produce side-effects if an existing 
ZTP installation mixes default and customized templates that assume the current
node name behavior. This is a strong argument for Story 0.

### Silent Template Substitution

Have the operator automatically swap `*-node-templates-v1` for
`*-grouped-node-templates-v1` when `group` is set to aid migration.

**Rejected.** This would create unexpected side-effects without user consent.
The operator MUST NOT change which ConfigMaps it renders. Story 0 documents
the recommended template switch for migrating nodes to groups.

## Infrastructure Needed

- No new infrastructure required.
- Existing test infrastructure (unit, integration, e2e) is sufficient.
- Scale testing (50+ nodes) may require additional test clusters.
