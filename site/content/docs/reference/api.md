---
title: API reference
linkTitle: API reference
weight: 10
description: Types and fields for the resource.nvidia.com/v1beta1 API group.
---

All types belong to API group `resource.nvidia.com/v1beta1`.

## GPU opaque configuration types

These types are set as opaque configuration in `ResourceClaim` and `ResourceClaimTemplate` specs to configure GPU resources. They are optional; omit them to use driver defaults. Some fields require feature gates to be enabled.

### GpuConfig

Configures a full GPU device. 
Target DeviceClass: `gpu.nvidia.com`.

With time-slicing:

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: GpuConfig
sharing:
  strategy: TimeSlicing
  timeSlicingConfig:
    interval: Default       # Default | Short | Medium | Long
```

With MPS (Multi-Process Service):

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: GpuConfig
sharing:
  strategy: MPS
  mpsConfig:
    defaultActiveThreadPercentage: 50             # optional, integer
    defaultPinnedDeviceMemoryLimit: "4Gi"         # optional, quantity
    multiUser: true                               # optional, default false
    defaultPerDevicePinnedMemoryLimit:            # optional, map
      "0": "2Gi"
```

#### Fields

| Field | Type | Description |
|---|---|---|
| `sharing` | object | Optional. Sharing strategy and its configuration. Omit to use the device exclusively. |
| `sharing.strategy` | string | `TimeSlicing` or `MPS` (Multi-Process Service). |
| `sharing.timeSlicingConfig.interval` | string | Time-slice duration: `Default`, `Short`, `Medium`, or `Long`. Requires the [`TimeSlicingSettings`](feature-gates.md) feature gate. |
| `sharing.mpsConfig.defaultActiveThreadPercentage` | integer | Thread percentage limit applied to all processes sharing the GPU. Requires the [`MPSSupport`](feature-gates.md) feature gate. |
| `sharing.mpsConfig.defaultPinnedDeviceMemoryLimit` | quantity | Pinned memory limit applied to all devices. |
| `sharing.mpsConfig.defaultPerDevicePinnedMemoryLimit` | map | Per-device override of `defaultPinnedDeviceMemoryLimit`. Keys are device index (integer) or UUID string. |
| `sharing.mpsConfig.multiUser` | bool | Starts the MPS control daemon in multi-user mode so processes with different user IDs can share the device, defaults to `false` when omitted, and requires a Volta or newer GPU. |


### MigDeviceConfig

Configures a MIG device slice. Target DeviceClass: `mig.nvidia.com`.

With time-slicing:

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: MigDeviceConfig
sharing:
  strategy: TimeSlicing
```

With MPS:

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: MigDeviceConfig
sharing:
  strategy: MPS
  mpsConfig:
    defaultActiveThreadPercentage: 50
    multiUser: true
```

#### Fields

| Field | Type | Description |
|---|---|---|
| `sharing` | object | Optional. Supports `TimeSlicing` and `MPS` strategies. |
| `sharing.strategy` | string | `TimeSlicing` or `MPS`. |
| `sharing.mpsConfig` | object | Supports the same MPS fields, defaults, and Volta-or-newer `multiUser` requirement as `GpuConfig.sharing.mpsConfig` and requires [`MPSSupport`](feature-gates.md). |

{{% alert title="Note" %}}
`timeSlicingConfig` is not available for MIG devices. Time-slicing on MIG slices does not support interval configuration.
{{% /alert %}}


### VfioDeviceConfig

Configures a VFIO passthrough device. Target DeviceClass: `vfio.gpu.nvidia.com`.

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: VfioDeviceConfig
driverOverride: null          # optional
iommu:
  backendPolicy: LegacyOnly   # LegacyOnly | PreferIommuFD
  enableAPIDevice: true       # optional, defaults to true
```

#### Fields

| Field | Type | Description |
|---|---|---|
| `driverOverride` | string | Optional. Override the GPU's default passthrough driver that it binds to. Supported Values:<br>- `vfio-pci` |
| `iommu` | object | Optional. IOMMU backend configuration. Omit to use defaults (`LegacyOnly`, API device enabled). |
| `iommu.backendPolicy` | string | `LegacyOnly` (default) or `PreferIommuFD`. Selects the IOMMU backend used for device passthrough. |
| `iommu.enableAPIDevice` | bool | Optional. Expose `/dev/iommu` or `/dev/vfio/vfio` to the workload. Defaults to `true`; set to `false` to opt out (for example, for Kata). Requires the [`DeviceMetadata`](feature-gates.md) feature gate. |

{{% alert title="Note" %}}
Requires [`PassthroughSupport`](feature-gates.md) (Alpha, default: false). `iommu.enableAPIDevice` additionally requires [`DeviceMetadata`](feature-gates.md) (Alpha, default: false).
{{% /alert %}}

### LocalIPCConfig

Exposes a writable directory for same-node IPC, such as UNIX domain sockets, shared by every container that consumes a GPU device from the ResourceClaim. It must not specify `requests`. For cross-Pod IPC, all Pods must reference the same ResourceClaim; a ResourceClaimTemplate creates a separate claim and directory for each Pod.

The directory is backed by a per-claim tmpfs limited to 64 KiB and 1024 inodes. It is created when the claim is prepared and removed when the claim is unprepared. Use it for sockets and other small rendezvous files, not for bulk data.

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: LocalIPCConfig
enabled: true
```

#### Fields

| Field | Type | Description |
|---|---|---|
| `enabled` | bool | When `true`, mounts the directory at `/run/nvidia-dra/local-ipc` and sets `NVIDIA_DRA_LOCAL_IPC_DIR` to that path. Defaults to `false`. |

{{% alert title="Note" %}}
Requires [`LocalIPCDirectory`](feature-gates.md) (Alpha, default: false).
{{% /alert %}}

#### Trust boundary

The ResourceClaim is the trust boundary. Any container that consumes the claim can create entries in the directory. The sticky bit prevents a container from removing entries it does not own, but it does not prevent a container from binding the expected socket name before the real server does. A client that connects by name alone may then pass its memory handles to the wrong process.

The driver only provides the directory. Applications are responsible for their socket protocol and file permissions, and must authenticate the peer before passing file descriptors or other handles. For example, check the peer's credentials with `SO_PEERCRED`, or have both sides prove they hold a secret mounted from the same Kubernetes Secret.

A client finds the directory through `NVIDIA_DRA_LOCAL_IPC_DIR`:

```python
import os
import socket

path = os.path.join(os.environ["NVIDIA_DRA_LOCAL_IPC_DIR"], "server.sock")
sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
sock.connect(path)
# Authenticate the server before sending any handles over sock.
```

## ComputeDomain CRDs

ComputeDomains use two Custom Resource Definitions. Unlike the GPU opaque types above, these are concrete Kubernetes resources that exist independently of `ResourceClaim` specs.

### ComputeDomain

A user-created resource that provisions an ephemeral multi-node NVLink fabric.
With the default `perComputeDomain` daemon lifecycle, creating one triggers the controller to deploy a per-domain IMEX daemon fleet (with `static` or `hostManaged`, no per-domain daemons are created).
In all modes, the controller generates `ResourceClaimTemplate` objects that workload pods reference to claim IMEX channels.
The spec is immutable after creation.

With a single channel:

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: ComputeDomain
metadata:
  name: my-compute-domain
spec:
  numNodes: 0
  channel:
    resourceClaimTemplate:
      name: my-channel
    allocationMode: Single        # Single (default) | All
```

With reserved channels (requires [`ComputeDomainChannelReservations`](feature-gates.md)):

```yaml
apiVersion: resource.nvidia.com/v1beta1
kind: ComputeDomain
metadata:
  name: my-compute-domain
spec:
  numNodes: 0
  channels:
  - resourceClaimTemplate:
      name: worker-a
  - resourceClaimTemplate:
      name: worker-b
```

#### Spec fields

| Field | Type | Default | Description |
|---|---|---|---|
| `spec.numNodes` | integer | — | Deprecated. Set to `0` when using the default [`IMEXDaemonsWithDNSNames`](feature-gates.md) feature gate. Formerly used to gate workload startup until a specific number of IMEX daemons joined. |
| `spec.channel.resourceClaimTemplate.name` | string | — | Name of the `ResourceClaimTemplate` the controller creates for workload pods to claim a channel from (DNS-1123 subdomain, max 253 characters). |
| `spec.channel.allocationMode` | string | `Single` | `Single` allocates one IMEX channel per claim. `All` allocates the maximum number of channels available in the IMEX domain. |
| `spec.channels[].resourceClaimTemplate.name` | string | — | Name of one workload `ResourceClaimTemplate` the controller creates (1 to 32 unique DNS-1123 subdomain names, max 253 characters). Each entry uses `Single` allocation mode. Requires [`ComputeDomainChannelReservations`](feature-gates.md). |

Set exactly one of `spec.channel` and `spec.channels`.
The API server rejects a `ComputeDomain` that sets both or neither.

#### Status fields

| Field | Type | Description |
|---|---|---|
| `status.status` | string | `Ready` when all expected IMEX daemons have joined; `NotReady` otherwise. |
| `status.nodes[].name` | string | Node name. |
| `status.nodes[].ipAddress` | string | Node IP used by the IMEX daemon. |
| `status.nodes[].cliqueID` | string | NVLink clique identifier for the node. |
| `status.nodes[].index` | integer | Deterministic index for the node within its clique. Used to map IPs to DNS names. |
| `status.nodes[].status` | string | Per-node daemon readiness: `Ready` or `NotReady`. |

{{% alert title="Note" %}}
Do not gate workload startup on `status.status`. The status field is informational. IMEX daemons start as soon as their local node joins without waiting for all peers.
{{% /alert %}}


### ComputeDomainClique

A `ComputeDomainClique` is a driver-managed resource created automatically by the IMEX daemon on each node. You do not create or modify these directly.

Each `ComputeDomainClique` is namespaced to the driver namespace and named as `<computeDomainUID>.<cliqueID>`. It tracks which nodes have joined a specific NVLink clique within a `ComputeDomain` and their daemon readiness.

The ComputeDomain plugin reads these objects to verify that the local IMEX daemon is ready before allowing a workload container to start.

{{% alert title="Note" %}}
Requires [`ComputeDomainCliques`](feature-gates.md) (Beta, default: true), which depends on [`IMEXDaemonsWithDNSNames`](feature-gates.md).
{{% /alert %}}

#### Fields

| Field | Type | Description |
|---|---|---|
| `daemons[].nodeName` | string | Node name. |
| `daemons[].ipAddress` | string | Node IP used by the IMEX daemon. |
| `daemons[].cliqueID` | string | NVLink clique identifier. |
| `daemons[].index` | integer | Deterministic index for the node within its clique. Maps to a DNS name. |
| `daemons[].status` | string | Daemon readiness: `Ready` or `NotReady`. Defaults to `NotReady`. |


### ComputeDomainDaemonSet

A cluster-scoped resource, named `default`, that describes the static IMEX daemons used with `resources.computeDomains.imex.daemonLifecycle=static`. You create and update it, Helm does not. See [Static IMEX daemons](../guides/static-imex-daemons.md).

{{% alert title="Note" %}}
Requires [`ComputeDomainDaemonSet`](feature-gates.md) (Alpha, default: false).
{{% /alert %}}

#### Fields

| Field | Type | Default | Description |
|---|---|---|---|
| `spec.image` | string | | Daemon image. When empty, the driver image at creation is kept. |
| `spec.imagePullSecrets` | list | | Pull secrets in the driver namespace. |
| `spec.nodeSelector` | map | | Restricts daemons to matching nodes of a clique. |
| `spec.priorityClassName` | string | | Priority class of the daemon pods. |
| `spec.resources` | object | | Requests and limits of the daemon container. |
| `spec.maxNodesPerClique` | integer | `18` | Maximum daemons per clique. Immutable. |
| `spec.imexConfig` | map | | `nvidia-imex` config file settings to override or add. |
| `spec.logVerbosity` | integer | `1` | Daemon log verbosity. |
| `spec.updateStrategy.type` | string | `OnDelete` | `OnDelete` or `RollingUpdate`. |
| `spec.updateStrategy.rollingUpdate.maxUnavailableCliques` | int or string | `1` | Cliques restarted at a time, a number or a percentage. `"100%"` restarts all cliques at once. |
| `spec.updateStrategy.rollingUpdate.minReadySeconds` | integer | `30` | How long updated daemons must be ready before the next batch. |
| `spec.updateStrategy.rollingUpdate.paused` | boolean | `false` | Stops new batches. |
| `spec.updateStrategy.rollingUpdate.progressDeadlineSeconds` | integer | `1200` | How long the daemons of a clique may take to become available before the clique is reported as stalled. Must be greater than `minReadySeconds`. |
| `status.cliques[]` | list | | Nodes, ready daemons, updated daemons and `state` (`Ready`, `NotReady` or `Stalled`) per clique, for up to 1024 cliques. |
| `status.conditions[]` | list | | `Ready`, `RolloutInProgress`, `TemplateOutdated`, `UpdateBlocked`, `DeletionBlocked` and `Degraded`. See [Conditions](../guides/static-imex-daemons.md#conditions). |

## ComputeDomain opaque configuration types

The following opaque types are set in the `ResourceClaim` specs generated by the ComputeDomain controller. They are managed automatically, you do not set these directly. They are documented here for reference and debugging.

### ComputeDomainChannelConfig

Opaque configuration for IMEX channel `ResourceClaim` objects. Set by the controller in the `ResourceClaimTemplate` it generates from `spec.channel.resourceClaimTemplate` or `spec.channels[].resourceClaimTemplate`.

| Field | Type | Description |
|---|---|---|
| `domainID` | string | UID of the parent `ComputeDomain` resource. |
| `allocationMode` | string | Inherited from `spec.channel.allocationMode`. `Single` or `All`. May be absent when `Single` (the default). |
| `channelRef` | string | Identifies the channel of the claim. With channel reservations, the controller sets it to the name of the workload `ResourceClaimTemplate`, so that claims from one template share a channel in each NVLink clique. Must be a DNS-1123 subdomain when set. |

### ComputeDomainDaemonConfig

Opaque configuration for IMEX daemon `ResourceClaim` objects. Set by the controller in the daemon DaemonSet.

| Field | Type | Description |
|---|---|---|
| `domainID` | string | UID of the parent `ComputeDomain` resource. |
