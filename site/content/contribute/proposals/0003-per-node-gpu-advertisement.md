---
title: 0003 — Per-node GPU advertisement
linkTitle: 0003 Per-node GPU advertisement
weight: 4
description: Release-wide and per-node selection of the GPU device types the GPU kubelet plugin publishes.
---

| Field          | Value |
|----------------|-------|
| Status         | provisional |
| Authors        | @guptaNswati |
| Created        | 2026-09-30 |
| Related issues | [#1067](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1067), [#1543](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/pull/1543) |

## Summary

Administrators can choose which GPU device types (full GPUs, MIG devices, and
VFIO passthrough devices) the GPU kubelet plugin publishes. A release-wide
`resources.gpus.advertisement` Helm value sets the default for every node, and
an optional `KubeletPluginConfig` profile, selected through the
`resource.nvidia.com/kubelet-plugin.config` node label, overrides it on
individual nodes. Without either, the plugin keeps publishing every type that
its feature gates allow. The selection is applied once at plugin startup.

## Motivation

### Who is asking for this, and why?

Cluster administrators running standard containers next to KubeVirt or Kata
passthrough workloads need to dedicate nodes to one workload type. With
`PassthroughSupport` enabled, a node advertises both full-GPU and VFIO
representations of the same hardware, so the scheduler can allocate either.
Administrators also want to publish only full GPUs or only VFIO devices after
the implementing features graduate, so the selection must be configuration,
not a feature gate.

### Goals

- Select the published device types release-wide, and override them per node.
- Keep the current publication when nothing is configured.
- Fail plugin startup for a missing, malformed, or invalid selection instead of
  publishing more than intended.
- Keep the internal state that Prepare, Unprepare, and checkpoint recovery need
  for full GPU devices that a profile filters out, and for static MIG devices
  while static MIG or VFIO is still published.

### Non-goals

- Live reload or automatic rollout on label or ConfigMap changes.
- Persisting the applied profile, or rejecting a change while claims are
  prepared.
- Exposing the applied profile name or content hash as node annotations.
- A `computeDomain:` section or other per-node settings such as sharing.
- Per-GPU rules or feature-gate overrides.

## Why this belongs in the NVIDIA DRA driver

The GPU kubelet plugin owns discovery and ResourceSlice publication for its
device types. DRA core and CEL selectors filter allocation, but cannot stop the
driver from publishing conflicting representations of one GPU. The GPU Operator
may express workload intent, but only the driver can decide which of its own
devices to publish while keeping its local claim state consistent.

## Proposal

### User-facing example

```yaml
resources:
  gpus:
    advertisement:
      gpu:
        enabled: true
      mig:
        mode: none        # none | static | dynamic
      vfio:
        enabled: false

gpuDriverConfig:
  map:
    passthrough: |-
      apiVersion: config.resource.nvidia.com/v1alpha1
      kind: KubeletPluginConfig
      gpu:
        resources:
          vfio:
            enabled: true
```

After draining a node, select a profile and restart its plugin pod:

```bash
kubectl label node <node> --overwrite \
    resource.nvidia.com/kubelet-plugin.config=passthrough
kubectl -n <driver-namespace> delete pod <kubelet-plugin-pod-on-node>
```

### Affected components

- [x] `api/` — new `config.resource.nvidia.com/v1alpha1` node-local file API
- [x] `gpu-kubelet-plugin`
- [ ] `compute-domain-kubelet-plugin`
- [ ] `compute-domain-controller`
- [ ] `compute-domain-daemon`
- [ ] admission webhook
- [x] Helm chart (`deployments/helm`)
- [ ] CDI spec generation
- [ ] Metrics
- [ ] Kubelet-plugin checkpoint schema
- [x] Documentation
- [x] CI / testing

### Authoritative state owner

The Helm release owns the release-wide advertisement. The profile ConfigMap
owns the available profiles; it is either rendered by the chart from
`gpuDriverConfig.map` or owned by another tool and named by
`gpuDriverConfig.existingConfigMap`. The node label owns explicit selection. The
GPU kubelet plugin reads all three once at startup and owns only the effective
in-memory selection; it writes none of them.

### Smallest valuable slice

The release-wide advertisement alone already lets a cluster publish only full
GPUs or only VFIO devices. Per-node profiles build on the same validation and
filtering. Both ship together here because the filtering, Prepare checks, and
docs are shared.

## Design

### API changes

User-facing:

- Helm value `resources.gpus.advertisement`, with `gpu.enabled`, `mig.mode`
  (`none`, `static`, or `dynamic`), and `vfio.enabled`. Empty (`{}`) keeps the
  feature-gate-derived publication; once set, omitted types are not published.
- Plugin flags `--full-gpu`, `--mig-mode` (`none`, `static`, or `dynamic`), and
  `--vfio` (environment `FULL_GPU`, `MIG_MODE`, `VFIO`). Setting any of them,
  even to `false` or `none`, selects the release-wide advertisement, and the
  unset ones then disable their device type. The chart renders the environment
  variables only when `resources.gpus.advertisement` is non-empty.
- Helm values `gpuDriverConfig.map`, `gpuDriverConfig.existingConfigMap`
  (mutually exclusive) and `gpuDriverConfig.default`.
- Node label `resource.nvidia.com/kubelet-plugin.config`.
- File API `config.resource.nvidia.com/v1alpha1` `KubeletPluginConfig`. Its
  `gpu.resources` uses the same object-shaped resources as the Helm value,
  except that the full-GPU entry is named `fullGpu` instead of `gpu`.
  It has its own strict decoder and is not accepted as opaque claim
  configuration.

Implementation details: the mount path `/available-configs` and the chart's
ConfigMap name.

### Selection and validation

At startup the plugin selects, in order:

1. if a profile ConfigMap is mounted, the profile selected by the node label or
   else `gpuDriverConfig.default`; a node that selects none fails startup
   rather than falling back;
2. otherwise the release-wide advertisement;
3. otherwise every type the feature gates allow, with dynamic MIG if
   `DynamicMIG` is enabled and static MIG otherwise.

A mounted ConfigMap is authoritative: if it is missing the pod does not start,
and if it is empty, the node selects no profile, it lacks the selected profile,
or the profile does not decode (strictly, including duplicate keys), startup
fails. Profiles without a default therefore suit clusters that label every GPU
node. Without a mounted ConfigMap or a default, the plugin does not
read the Node. A label on a node without profiles is ignored, so stale labels
do not block the plugin.

Only the effective selection is validated, so a node profile can override a
release-wide default that is invalid on that node. It must enable at least one
type with a known `mig.mode`, VFIO requires `PassthroughSupport`, and
`mig.mode: dynamic` cannot be combined with VFIO.

The effective `mig.mode` is authoritative for the MIG implementation on the
node: discovery, ResourceSlice publication, Prepare and its rollback, Unprepare,
health-event resolution, and shutdown all follow it, whatever `DynamicMIG` is
set to. An omitted `mig` in a profile or in the release-wide advertisement is
`none`, which publishes no MIG devices and uses the static code paths for full
GPUs and VFIO. `DynamicMIG` only supplies the mode when neither a profile nor
the release-wide advertisement is configured; if it then selects dynamic MIG
while `PassthroughSupport` is enabled, startup fails and asks for an explicit
mode. The single enum keeps static and dynamic MIG mutually exclusive on a
node, and because every plugin pod resolves its own mode, one cluster can run
static and dynamic MIG nodes side by side. MPS claims are rejected at Prepare
on dynamic MIG nodes.

The checkpoint does not record which MIG implementation prepared a device, so
Unprepare uses the node's current mode. Changing a node's MIG mode, including
through a change of the `DynamicMIG` default on a node without an explicit
mode, while claims are prepared can tear down an admin-owned static device or
leak a driver-created dynamic device. Drain and fully unprepare claims before
the change. A process restart re-resolves the new mode and does not make an
undrained transition safe.

The selection filters the allocatable inventory. Full GPU devices that a
profile filters out keep their metadata for Unprepare, and Prepare rejects a
stale allocation of a filtered type. Excluded VFIO and dynamic MIG devices are
not discovered at all. Static MIG devices are discovered only when static MIG
or VFIO is published, because passthrough eligibility depends on them; a
full-GPU-only selection skips that discovery so its failures cannot block
startup, and a GPU with MIG mode enabled is then not published. Static MIG
teardown needs only the checkpoint.

### Feature gate & graduation

None. The release-wide advertisement and the per-node profiles are guarded by
configuration: the default chart renders no `FULL_GPU`, `MIG_MODE`, or `VFIO` variables, no profile
ConfigMap, and no mount, and the plugin then publishes what it publishes today.
This mirrors the device plugin's `config.name` pattern. `PassthroughSupport`
keeps gating VFIO. `DynamicMIG` no longer gates dynamic MIG on a node with an
explicit mode; it only selects the default mode. Its former global exclusions
with `PassthroughSupport` and `MPSSupport` become per-node checks, so a static
MIG node keeps VFIO and MPS when the gate is enabled. Changing a feature-gate
default, such as enabling `DynamicMIG` by default, is out of scope for this
proposal and lands separately; the upgrade guard below exists so that such a
change cannot silently alter what an upgraded cluster publishes.

### Upgrade & downgrade

- Every upgrade of a release that was installed by chart 0.5 or older
  requires `gpuDriverConfig.map` or `gpuDriverConfig.existingConfigMap`, so
  that the published device types and MIG mode are chosen explicitly instead
  of derived from feature-gate defaults; `resources.gpus.advertisement` does
  not satisfy this, and there is no opt-out value. Fresh installs, and
  upgrades of releases installed fresh by 0.6 or later, need no profiles.
- A regular release marker ConfigMap,
  `<release>-dra-driver-nvidia-gpu-release` in the release namespace, records
  that a release was installed fresh by 0.6 or later. The chart renders it only
  when a lookup of the preexisting cluster-scoped `Namespace/default` sentinel
  proves that `lookup` is live: on install, or on upgrade if the marker already
  exists. The sentinel remains available for a fresh `--create-namespace`
  install. Install evaluates only this sentinel; upgrade looks up the release
  marker only after the sentinel succeeds. True offline and GitOps client
  rendering returns empty and never emits the marker, so a later live upgrade
  cannot mistake such a release for a fresh live install. A forbidden lookup
  or API error fails live rendering instead of being treated as empty. A
  migrated release also never gets the marker, even after an upgrade that
  failed partway, and every later upgrade still requires profiles.
  Its name depends only on the release name and namespace, not on
  `nameOverride`, `fullnameOverride`, or `namespaceOverride`.
- The guard runs at render time with `lookup`, only while GPU resources are
  enabled, only on upgrade or with an `existingConfigMap`, so a fresh install
  without one needs no read access, and only when lookup works, probed by
  reading `Namespace/default`. With working lookup, the chart also verifies
  that an `existingConfigMap` exists, holds at least one profile, and contains
  the default profile.
- The marker is not a hook and is not kept on uninstall: rollbacks keep it on
  a fresh-0.6 release because every revision rendered it, and an uninstall
  removes it, so a reinstall is a fresh install. A rejected upgrade applies
  nothing.
- `lookup` returns nothing under `helm template` (including `--is-upgrade`),
  `helm lint`, client-side `--dry-run`, `helm diff`, and Argo CD, so the guard
  and the `existingConfigMap` checks are skipped there, and both install and
  upgrade renders omit the marker. Releases installed that way must configure
  profiles before a later live upgrade; the conservative missing marker makes
  that upgrade follow the pre-0.6 migration path.
  `helm install`/`upgrade`, `--dry-run=server`, and Flux require lookup RBAC and
  enforce the guard; forbidden lookups or API errors fail rendering.
- Changing the selection changes ResourceSlices, so nodes must be drained
  before a label, profile, or advertisement change, and before an upgrade,
  rollback, or downgrade.
- Profiles are decoded strictly, so an older plugin rejects fields that a newer
  release added. Profiles must be returned to content that the older release
  accepts before rolling back; an `existingConfigMap` must be reverted by its
  owner.
- If a selection changed while claims were prepared, recovery is to restore
  the previous selection, restart the plugin, drain, and reapply. Restarting
  with the new selection is not recovery: the checkpoint does not record which
  MIG implementation prepared a device, so teardown would use the new mode.

### Environment floor

Same as the chart. VFIO requires `PassthroughSupport` and IOMMU-capable hosts;
dynamic MIG requires MIG-capable GPUs and the Kubernetes partitionable devices
feature, and is selected explicitly or through `DynamicMIG`.

### Test plan

- Unit:
  - API validation and strict decoding in
    `api/nvidia.com/resource/config/v1alpha1/kubeletpluginconfig_test.go`;
  - selection, precedence, effective-only validation, the lookup-free default
    path, and `FULL_GPU`/`MIG_MODE`/`VFIO` handling in
    `cmd/gpu-kubelet-plugin/driverconfig_test.go`;
  - filtering and Prepare/Unprepare behavior in `allocatable_test.go`,
    `device_state_test.go`, and `driver_test.go`;
  - the authoritative MIG mode in `driverconfig_test.go` and
    `migmode_test.go`: explicit static with `DynamicMIG` enabled, explicit
    dynamic with it disabled, an unset mode following the gate, nodes with
    different profiles under one gate setting, and discovery, Prepare rollback,
    Unprepare, health-event resolution, and MPS rejection per mode.
- Chart: `hack/test-helm-policy-service-account.sh` (`make helm-lint`) covers
  the unconfigured, inline, existing, conflicting, and advertisement
  renderings, release-marker absence from offline install and upgrade renders,
  the `Namespace/default` sentinel in both live-lookup paths, and the offline
  skip of the upgrade guard. It also statically checks that install evaluates
  no release ConfigMap lookup and that upgrade nests that lookup after the
  sentinel. Successful lookup, marker creation, and permission-denial behavior
  are genuinely API-server-only cases covered by the live upgrade tests below.
- Installed configuration: the read-only, parameterized
  `hack/validate-gpu-driver-config.sh` requires explicit per-node profile and
  device-type expectations, requires a fully observed and updated DaemonSet,
  selects a non-terminating Ready pod from its single current revision, checks
  running pod logs and exact ResourceSlice types, and fails on ResourceSlice
  API/access errors or any missing, malformed, conflicting, or unknown type
  attribute without modifying cluster objects.
  `hack/test-validate-gpu-driver-config.sh` covers success, stale rollout,
  access denial, type mismatch, log mismatch, and invalid type attributes.
- Live upgrade guard: against an API server, upgrade a 0.5 release with and
  without profiles, with only `resources.gpus.advertisement`, with missing,
  empty, and default-lacking `existingConfigMap`s, and with profiles in an
  upgrade that fails partway; confirm the migrated release never gets the
  marker and keeps requiring profiles; roll back to 0.5 and upgrade again;
  install fresh, upgrade, and roll back with the marker kept; uninstall and
  reinstall.
- Mock NVML CI: the full-GPU selection can be exercised on CPU-only runners;
  VFIO and MIG need real hardware.
- Real GPUs: a mixed cluster with one node labeled for passthrough and one for
  containers, checking ResourceSlices and a claim on each.

## Risks

- A selection change while claims are prepared can strand Unprepare for
  excluded VFIO or dynamic MIG devices until the previous selection is restored.
  A MIG mode change can also tear down MIG devices with the wrong
  implementation, because the checkpoint does not record it. Mitigated by the
  mandatory drain and the documented recovery.
- A strict profile and an older plugin can crash-loop after a rollback if the
  ConfigMap is not rolled back with it.
- Whether profiles are configured is inferred from the mount, which couples the
  plugin to the chart's mount layout.
- The upgrade guard depends on `lookup`, so it does not protect Argo CD or
  other client-side rendering, and it treats a release whose marker was deleted
  by hand as pre-0.6. Offline and GitOps installs deliberately omit the marker,
  so a later live upgrade conservatively requires migration profiles.
- An explicit `mig.mode: dynamic` enables the alpha dynamic MIG implementation
  without `DynamicMIG`.
- With profiles and no default, a GPU node added without the label does not
  start its plugin until it is labeled. This is intentional: the release-wide
  advertisement may publish more than the cluster's profiles allow.

## Alternatives

- A `PerNodeGPUConfig` feature gate around the per-node path. Earlier revisions
  of #1543 used one. It was dropped because the path is already opt-in through
  configuration, and users need the selection after GA as well.
- Profiles as a kind in `resource.nvidia.com/v1beta1`. That group holds opaque
  claim configuration, so claim decoders would have to reject node-local
  configuration explicitly, and `v1beta1` would suggest a compatibility promise
  that an alpha feature does not make.
- A list of advertised types or scalar booleans. Objects leave room for
  per-type settings without changing the shape.
- A dedicated VFIO-only mode (#1610) covers one selection; this proposal covers
  any combination.

## Drawbacks

- New user-facing surface (flags, Helm values, a label, and a file API) without
  a transition guard; correctness relies on operators draining.
- Two configuration sources (the release-wide value and per-node profiles) to
  reason about.

## Open questions

- Should the label/profile resolver move to `pkg/` once the ComputeDomain plugin
  needs per-node settings?
- Persisting the applied profile and exposing it as node annotations, as a
  prerequisite for safe automatic rollout.
