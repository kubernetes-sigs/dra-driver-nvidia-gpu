---
title: 0003 — ComputeDomain claims
linkTitle: ComputeDomain claims
weight: 4
description: Replace per-workload ComputeDomain CRs with cluster-scoped per-clique DRA ResourceSlices and shared ResourceClaims on top of static IMEX daemons.
---

| Field          | Value                                                                                                                                                     |
|----------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------|
| Status         | provisional                                                                                                                                               |
| Authors        | @mortent                                                                                                                                                  |
| Created        | 2026-12-08                                                                                                                                                |
| Depends on     | [0001 — ComputeDomain IMEX channel reservations](0001-computedomain-channel-reservations.md), [0002 — Static IMEX daemons](0002-static-imex-daemons.md) |

## Summary

Add a cluster-wide `claim` mode (`resources.computeDomains.mode: claim`, behind the alpha `ComputeDomainClaims` feature gate) that replaces per-workload `ComputeDomain` CRs with cluster-scoped `ResourceSlice`s and shared `ResourceClaim`s on top of static IMEX daemons (`ComputeDomainDaemonSet`).
Workloads request the `compute-domain.nvidia.com` `DeviceClass` through a `PodGroup`-owned or standalone shared `ResourceClaim`, without any opaque device configuration.
The scheduler allocates a clique's `domain` device and sets `ResourceClaim.status.allocation.nodeSelector`, which keeps all pods sharing the claim (including replacement pods) in that NVLink clique.
The controller assigns one IMEX channel per claim from `[1, imex.maxChannels)` in `ResourceClaim.status.devices`, and the kubelet plugin injects that channel using the node's static IMEX daemon.

## Motivation

Distributed AI workloads on Multi-Node NVLink (MNNVL) clusters (such as GB200/GB300 NVL72 and multi-rack NVL576) are moving toward the native Kubernetes `Workload` and `PodGroup` APIs through controllers like JobSet and LeaderWorkerSet (LWS).
[Static IMEX daemons (proposal 0002)](0002-static-imex-daemons.md) and [IMEX channel reservations (proposal 0001)](0001-computedomain-channel-reservations.md) already decouple the IMEX daemons from individual workloads, but each workload still needs a `ComputeDomain` CR to create a per-workload `ResourceClaimTemplate`.
This means workload controllers have to integrate with a driver-specific CRD and create, track, and delete a `ComputeDomain` CR separately from their pods.

Representing each NVLink clique as a cluster-scoped `ResourceSlice` lets workloads request a ComputeDomain through standard `DRAWorkloadResourceClaims` instead.
This ties the lifecycle of the ComputeDomain directly to the `PodGroup`: Kubernetes creates one shared `ResourceClaim` from a reusable template and deletes it (which also frees the IMEX channel) when the `PodGroup` is deleted.

### Goals

- Replace per-workload `ComputeDomain` CRs and generated `ResourceClaimTemplate`s with shared `ResourceClaim`s so the lifecycle of a ComputeDomain follows the `PodGroup` (or claim) without driver-specific CRD management.
- Represent each NVLink clique as a cluster-scoped DRA resource so pods sharing a `ResourceClaim` stay in one clique and get a unique IMEX channel without opaque device configuration.
- Support both `PodGroup`-owned `ResourceClaim`s and standalone `ResourceClaim`s shared via `resourceClaimName`, without watching or depending on `PodGroup` APIs.
- Keep `mode: crd` unchanged when `mode: claim` is not enabled.

### Non-goals

- Supporting `imex.daemonLifecycle: perComputeDomain` or `hostManaged` in `mode: claim`.
- Running `mode: crd` and `mode: claim` side by side in the same cluster, or migrating active `ComputeDomain` CR workloads in place.
- Making the `ResourceSlice` grouping label configurable (slices map 1:1 to `nvidia.com/gpu.clique`).
- Mirroring static IMEX daemon health into `ResourceClaim.status.devices`, or rejecting `ResourceClaim`s that are not owned by a `PodGroup`.

## Example

The Helm values below enable `mode: claim` on top of static IMEX daemons, assuming a `ComputeDomainDaemonSet` already exists (`ComputeDomainCliques` and `IMEXDaemonsWithDNSNames` are Beta and enabled by default):

```yaml
resources:
  computeDomains:
    mode: claim
    imex:
      daemonLifecycle: static
featureGates:
  ComputeDomainClaims: true
  ComputeDomainDaemonSet: true
  ComputeDomainChannelReservations: true
```

On Kubernetes `1.34` and later, pods can share a standalone `ResourceClaim` via `resourceClaimName` with no opaque device configuration.
Every pod in the workload needs to reference the same `ResourceClaim`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: train-job-domain
spec:
  devices:
    requests:
    - name: domain
      exactly:
        deviceClassName: compute-domain.nvidia.com
---
# In each Pod spec:
spec:
  containers:
  - name: worker
    resources:
      claims:
      - name: nvlink-domain
  resourceClaims:
  - name: nvlink-domain
    resourceClaimName: train-job-domain
```

On Kubernetes `1.37` and later with `DRAWorkloadResourceClaims`, a `PodGroup` can reference a reusable `ResourceClaimTemplate` so all member and replacement pods share one `ResourceClaim`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: compute-domain
spec:
  spec:
    devices:
      requests:
      - name: domain
        exactly:
          deviceClassName: compute-domain.nvidia.com
---
apiVersion: scheduling.k8s.io/v1beta1
kind: PodGroup
metadata:
  name: train-job-workers-0
spec:
  resourceClaims:
  - name: nvlink-domain
    resourceClaimTemplateName: compute-domain
```

Once `kube-scheduler` allocates the `ResourceClaim` from a clique's `ResourceSlice`, the controller writes the assigned IMEX channel to `ResourceClaim.status.devices` using the same `ChannelAdmitted` condition and `{channel, imexDomain}` format as in CRD mode.

## Design

### API

- The alpha `ComputeDomainClaims` feature gate (default `false`) on the controller and kubelet plugin enables `resources.computeDomains.mode: claim` (`--compute-domain-mode=claim`).
  The default mode stays `crd`.
- `mode: claim` requires `imex.daemonLifecycle: static` (along with its required feature gates) and rejects `perComputeDomain`, `hostManaged`, and the deprecated `imex.mode` and `imex.isolation` values.
- The `compute-domain.nvidia.com` `DeviceClass` selects the `domain` device (`type: domain`) with no opaque device configuration.
  It is rendered only in `mode: claim`, replacing `compute-domain-channel.nvidia.com` and `compute-domain-default-channel.nvidia.com`.
- A `ResourceClaim` must request exactly one `domain` device, have no `compute-domain.nvidia.com` opaque device configuration, and not combine `domain` with other `compute-domain.nvidia.com` devices.
  After allocation, the controller rejects claims that break these rules with `ChannelRejected` (`InvalidClaim`) without consuming a channel, and the kubelet plugin rejects them permanently in `Prepare`.
- Existing CRDs, opaque configs, webhook rules, the IMEX daemon, and the kubelet-plugin checkpoint format do not change.
- Standalone shared `ResourceClaim`s require Kubernetes `1.34+` (`DRAConsumableCapacity` and `DRAResourceClaimDeviceStatus`).
  `PodGroup`-owned claims require Kubernetes `1.37+` (`GenericWorkload` and `DRAWorkloadResourceClaims`).

### Controller

- Publishes one cluster-scoped `ResourceSlice` for each `nvidia.com/gpu.clique` value seen on nodes.
  Each slice sets a `nodeSelector` for that clique and exposes one multi-allocatable `domain` device with no capacity and the attributes `type: domain` and `cliqueID`.
- Assigns one unique IMEX channel in `[1, imex.maxChannels)` per `(clique, claim)` (never channel `0`) in `ResourceClaim.status.devices`, using the same assignment, restart recovery, and release rules as [IMEX channel reservations (proposal 0001)](0001-computedomain-channel-reservations.md).
  Each `ResourceClaim` maps to one NVLink clique, so multi-clique workloads use one claim per clique.
- Omits `BindingConditions` so pods bind right away and `Prepare` waits for channel assignment, matching static CRD mode.
  When a clique has no free channels, the claim is rejected permanently for that allocation (`NoFreeChannel`) rather than leaving bound pods holding GPUs in `ContainerCreating` (retrying before binding would require `DRADeviceBindingConditions`).
- Treats standalone and `PodGroup`-owned claims identically.
  Standalone claims are subject to Kubernetes's `256`-entry `status.reservedFor` limit and deallocate if all pods terminate, whereas `PodGroup`-owned claims take one `reservedFor` entry and stay allocated across pod restarts.
- Reports the nodes of active (allocated and not rejected) `domain` claims to `ComputeDomainDaemonSet` so `DeletionBlocked` and `UpdateBlocked` protect running workloads.

### Kubelet plugin

- Keeps the `nvidia.com/gpu.clique` node label across restarts, skips watching `ComputeDomain` CRs, and publishes only `daemon-0` per node (no per-node `channel` or `channel-0` devices).
- `Prepare` checks the mode and claim shape, waits until the controller writes `ChannelAdmitted` and the node's static IMEX daemon is ready, checks that no other prepared claim on the node uses the same channel (while allowing multiple `domain` claims on one node), and injects the channel via CDI.
- `Prepare` fails permanently on `ChannelRejected`, invalid or out-of-range channel data, or if the assigned `imexDomain` does not match the node's clique.
- `Unprepare` removes the transient CDI spec and checkpoint entry without touching the static IMEX daemon.

## Alternatives

- **Manage `ComputeDomain` CRs from `PodGroup`s:** A controller could watch `PodGroup`s and create or delete a `ComputeDomain` CR for each one.
  That couples the driver to evolving `scheduling.k8s.io` APIs and still requires per-`PodGroup` generated `ResourceClaimTemplate`s, whereas cluster-scoped `ResourceSlice`s work directly with `DRAWorkloadResourceClaims` and one reusable template.
- **One `ResourceSlice` device per IMEX channel:** Publishing `imex.maxChannels - 1` devices per clique would let `kube-scheduler` assign channels directly without controller admission or `NoFreeChannel` rejections.
  Because `ResourceSlice`s are capped at `128` devices (`ResourceSliceMaxDevices`), `2047` channels per clique would require `16` slices per clique and add substantial API and scheduler overhead.
- **Use `DRADeviceBindingConditions` for channel admission:** Holding pod binding until the controller admits a channel would let `kube-scheduler` try another clique on `NoFreeChannel`.
  That adds binding latency, requires `DRADeviceBindingConditions`, and diverges from static CRD mode where pods bind right away and `Prepare` waits for the channel.
- **Run `crd` and `claim` modes side by side on static IMEX daemons:** Letting one cluster accept both `ComputeDomain` CRs and `domain` `ResourceClaim`s would avoid a cluster-wide switch, but requires publishing two slice models, sharing channel and daemon-protection accounting across both claim types, and maintaining both paths together during alpha.

## Risks

- **Controller `resourceslices` RBAC:** In `mode: claim`, the controller `ClusterRole` gets `create`, `update`, and `delete` on `resourceslices`.
  The chart pairs this with a `ValidatingAdmissionPolicy` so the controller can only modify `ResourceSlice`s with `spec.driver == "compute-domain.nvidia.com"` and no `spec.nodeName` (similar to the existing policy for the kubelet plugin).
- **Mode switching and uninstall:** Switching between `mode: crd` and `mode: claim` with running workloads is not supported.
  Drain workloads and delete leftover `ComputeDomain` CRs, or delete domain claims and the controller's cluster-scoped `ResourceSlice`s when switching back or uninstalling (Helm does not remove cluster-scoped slices).
- **Using `ResourceClaimTemplate` directly on pods:** If a user references the `ResourceClaimTemplate` from individual pods instead of a `PodGroup`, Kubernetes creates a separate `ResourceClaim` per pod and each pod gets its own isolated channel without any error.
- **Clique-wide `UpdateBlocked`:** An active `domain` claim blocks `ComputeDomainDaemonSet.spec.nodeSelector` updates from removing daemons on any node in that clique, including nodes that are not currently running pods of that claim.

## Test plan

Unit tests cover feature gate and mode validation, per-clique `ResourceSlice` publication and restarts, channel assignment, exhaustion, recovery, and cleanup, `ComputeDomainDaemonSet` deletion and update protection, and kubelet `Prepare`/`Unprepare` (including multiple `domain` claims on one node).
Helm template tests cover `mode: claim` `DeviceClass` rendering, controller `resourceslices` RBAC, and the controller `ValidatingAdmissionPolicy`.
Before graduation, MNNVL BATS tests will cover `mode: claim` with standalone shared `ResourceClaim`s: multi-node IMEX traffic, isolated workloads on one node, cleanup, and `ComputeDomainDaemonSet` protection, plus `PodGroup`-owned claims (allocation, pod restarts, and deletion) on a Kubernetes `1.37+` cluster with `DRAWorkloadResourceClaims`.

## Graduation

Graduating `ComputeDomainClaims` to Beta keeps `resources.computeDomains.mode` defaulting to `crd` so existing clusters do not switch on upgrade.
Beta requires the BATS and `PodGroup` validation above and production feedback from clusters running `mode: claim`.
