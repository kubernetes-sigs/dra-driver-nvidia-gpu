---
title: Feature gates
linkTitle: Feature gates
weight: 20
description: Available feature gates, their stages, defaults, and constraints.
---

Feature gates control experimental and beta functionality in the DRA Driver for NVIDIA GPUs. They follow [Kubernetes feature gate conventions](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/).

## Set feature gates

Set feature gates in your Helm values file:

```yaml
featureGates:
  PassthroughSupport: true
  DeviceMetadata: false
```

Or pass them at install time:

```bash
helm install dra-driver-nvidia-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version {{< param "driver_version" >}} \
    --namespace dra-driver-nvidia-gpu \
    --set "featureGates.NodeLocalFabricIPC=true"
```

Gates that you do not set keep their default.
Because most Beta gates are enabled by default, disabling one Beta gate can conflict with another Beta gate that you did not set, such as disabling `IMEXDaemonsWithDNSNames` while `ComputeDomainCliques` keeps its default.
In that case, the driver components fail to start and log which gates conflict.
Refer to [Constraints](#constraints).

## Available feature gates

The Kubernetes column lists the oldest Kubernetes version that supports each gate beyond the baseline versions in [Prerequisites](../prerequisites.md).
That is the first release in which every Kubernetes feature gate the driver gate depends on is at least Beta.

At startup, the GPU and ComputeDomain kubelet plugins and the ComputeDomain controller read the Kubernetes version of the API server and disable each gate that is enabled by default and requires a newer Kubernetes version, logging a warning for each one.
Per-ComputeDomain IMEX daemons inherit the gates from the controller when it creates them.
They leave gates that you set explicitly unchanged, even when your Kubernetes version is older than the gate requires.
Setting `AllAlpha` or `AllBeta` counts as setting every Alpha or Beta gate explicitly.
They do not check whether the Kubernetes feature gates listed in the table are enabled.

| Feature gate | Stage | Default | Kubernetes | Description |
| --- | --- | --- | --- | --- |
| `TimeSlicingSettings` | Beta | `true` | No requirements. | Enables customization of CUDA time-slicing settings in `GpuConfig`. |
| `MPSSupport` | Beta | `true` | No requirements. | Enables Multi-Process Service (MPS) sharing strategy in `GpuConfig` and `MigDeviceConfig`. The Helm chart grants the GPU kubelet plugin permission to manage MPS control daemon Deployments unless you set this gate to `false`. |
| `IMEXDaemonsWithDNSNames` | Beta | `true` | No requirements. | IMEX daemons use DNS names instead of raw IP addresses for peer communication. Required by `ComputeDomainCliques`. |
| `PassthroughSupport` | Alpha | `false` | v1.36 or later, for [`DRAPartitionableDevices`](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/#DRAPartitionableDevices). | Enables VFIO passthrough device allocation using `VfioDeviceConfig`. See [KubeVirt VFIO GPU Passthrough](../guides/gpu-allocation/kubevirt-vfio-gpu-passthrough.md) |
| `DynamicMIG` | Beta | `false` | v1.36 or later, for [`DRAPartitionableDevices`](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/#DRAPartitionableDevices). | Enables dynamic MIG device allocation and reconfiguration. Enabling it deletes existing MIG devices that are not in use by a prepared claim. A future release will enable it by default, so set `DynamicMIG=false` explicitly on clusters that rely on static MIG. See [MIG](../guides/gpu-allocation/mig.md). |
| `NVMLDeviceHealthCheck` | Alpha | `false` | v1.36 or later, for `DRADeviceTaints`. See [GPU health checking](../guides/gpu-health-checking.md#prerequisites). | Enables GPU health checking using NVML. |
| `ComputeDomainCliques` | Beta | `true` | No requirements. | Uses `ComputeDomainClique` CRD objects to track IMEX daemon membership. Requires `IMEXDaemonsWithDNSNames`. |
| `CrashOnNVLinkFabricErrors` | Beta | `true` | No requirements. | Causes the kubelet plugin to crash rather than fall back to non-fabric mode when NVLink fabric errors are detected. |
| `DeviceMetadata` | Beta | `true` | No requirements. | Enables IOMMU API device exposure, such as `/dev/iommu` or `/dev/vfio/vfio`, for VFIO workloads with `VfioDeviceConfig`. Also mounts a read-only device metadata file into the containers of every prepared claim. The file includes device attributes only for VFIO devices; it lists other devices, such as full GPUs and MIG devices, without attributes. |
| `FabricManagerPartitioning` | Beta | `true` | No requirements. | Enables Fabric Manager partition discovery and lifecycle management for full GPUs and VFIO devices on supported HGX and single-node NVL systems. VFIO devices require `PassthroughSupport`. Requires Fabric Manager with `FABRIC_MODE=1`. On nodes where the GPU kubelet plugin cannot use Fabric Manager, it logs a warning, publishes no Fabric Manager attributes, and behaves as if the gate were disabled. Only claims with a `gpu.nvidia.com/partitionN` `matchAttribute` constraint activate a partition, and their GPUs must exactly match one published partition. See [Fabric Manager partitioning](../guides/gpu-allocation/fabric-manager-partitioning.md). |
| `HostManagedIMEXDaemon` | Alpha | `false` | No requirements. | Allows `resources.computeDomains.imex.daemonLifecycle=hostManaged`, where you manage the host `nvidia-imex` service instead of the DRA Driver creating per-ComputeDomain daemon DaemonSets. This gate only unlocks the mode. Driver-managed DNS daemon naming and `ComputeDomainClique` tracking are not used in this mode. See [Validate host-managed IMEX](../guides/compute-domain-workloads.md#validate-host-managed-imex). |
| `NodeLocalFabricIPC` | Alpha | `false` | No requirements. | Enables CUDA fabric-handle exchange across pods on supported nodes with Fabric Manager-managed NVLink hardware and no MNNVL clique. See [Node-local fabric IPC](../prerequisites.md#node-local-fabric-ipc) for IMEX modes and rollout steps. |
| `DRAListTypeAttributes` | Alpha | `false` | v1.38 or later, for the Kubernetes `DRAListTypeAttributes` feature gate. | Publishes list-valued DRA device attributes, including `resource.kubernetes.io/numaNode` as a one-element list. See [NUMA locality](resourceslice-attributes.md#numa-locality). |
| `ConsumableShares` | Alpha | `false` | v1.36 or later, for `DRAConsumableCapacity`; see [Kubernetes consumable capacity](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#consumable-capacity). | Implements Kubernetes DRA consumable capacity for full GPUs and MIG devices by publishing them as multi-allocatable and defining their capacity request policies; also set the [`consumableShares`](helm-values.md#feature-gates) Helm value to select an accounting mode; see [Consumable capacity](../guides/gpu-allocation/consumable-capacity.md). |
| `LocalIPCDirectory` | Alpha | `false` | No requirements. | Enables `LocalIPCConfig`, which provides a writable, claim-scoped directory at `/run/nvidia-dra/local-ipc` for same-node IPC. |
| `ComputeDomainDaemonSet` | Alpha | `false` | v1.36 or later, as for `ComputeDomainChannelReservations`. Requires the `ComputeDomainChannelReservations` and `ComputeDomainCliques` driver gates. | Allows `resources.computeDomains.imex.daemonLifecycle=static`: one static IMEX daemon per node, described by the `ComputeDomainDaemonSet` resource, is shared by all ComputeDomains, each with its own channels. See [Static IMEX daemons](../guides/static-imex-daemons.md). |
| `ComputeDomainChannelReservations` | Alpha | `false` | v1.36 or later, for `DRAConsumableCapacity` and `DRAResourceClaimDeviceStatus`, and with `imex.daemonLifecycle=perComputeDomain` also `DRADeviceBindingConditions` and `DRADeviceTaints`. | Assigns an IMEX channel per NVLink clique to each workload `ResourceClaimTemplate` of a ComputeDomain when its claims are admitted, and allows several templates with `spec.channels`. Pods using one template share its channel. Kubelet plugins publish one `channel` device shared by all channel claims of a node, and keep channel 0 for ComputeDomains created before the gate. Keeps ComputeDomains on separate nodes with per-ComputeDomain IMEX daemons, and lets ComputeDomains with distinct channels share nodes in a shared IMEX domain. See [Channel reservations](../concepts/compute-domains.md#channel-reservations). |

## Constraints

The driver components check these constraints at startup.
If a constraint is not met, they fail to start and log the settings that resolve it, including gates that are enabled only by default.

The following feature gate combinations are mutually exclusive and cannot be enabled together.

| Combination | Reason |
| --- | --- |
| `PassthroughSupport` + `NVMLDeviceHealthCheck` | Mutually exclusive |

The feature gates below have the following dependencies:

| Feature gate | Requires |
| --- | --- |
| `ComputeDomainCliques` | `IMEXDaemonsWithDNSNames` |
