---
title: Fabric Manager partitioning
linkTitle: Fabric Manager partitioning
weight: 48
description: Constrain full-GPU and VFIO claims to partitions managed by NVIDIA Fabric Manager.
---

Fabric Manager partitioning enables the DRA Driver for NVIDIA GPUs to activate
and deactivate NVSwitch fabric partitions for workloads on supported HGX and
single-node NVL systems.
It is an optional topology layer for full-GPU and VFIO allocations, not a
separate GPU resource type.

## Feature status

Choose a base resource type first:

| Base resource | Fabric Manager partitioning | Required feature gates |
|---|---|---|
| Full GPU (`gpu.nvidia.com`) | Supported | `FabricManagerPartitioning` |
| VFIO passthrough (`vfio.gpu.nvidia.com`) | Supported | `FabricManagerPartitioning`, `PassthroughSupport` |
| MIG slice (`mig.nvidia.com`) | Not supported | — |

`FabricManagerPartitioning` is a Beta feature gate, enabled by default.
For all other feature-gate dependencies and incompatibilities, refer to
[Feature gate constraints](../../reference/feature-gates.md#constraints).

## How partition matching works

Fabric Manager reports the valid groups of physical GPUs that it can manage as
partitions.
For example, it might report these two-GPU partitions:

| Partition | Physical GPUs |
|---|---|
| 4 | GPU modules 1 and 2 |
| 5 | GPU modules 3 and 4 |

The driver publishes the partition membership as device attributes.
Both GPUs in partition 4 receive `partition2: 4`, and both GPUs in partition 5
receive `partition2: 5`.

The driver activates a partition only for claims that request one.
A claim requests a partition with a `matchAttribute: gpu.nvidia.com/partitionN`
constraint that applies to every full-GPU and VFIO request in the claim.
Claims without such a constraint are prepared without activating a partition,
so their GPUs do not use the NVSwitch fabric.

When kubelet prepares a claim that requests a partition, the driver collects
all full-GPU and VFIO physical GPUs allocated to that claim.
Their complete set must exactly match one partition reported by Fabric Manager.
A subset of a partition, a set that crosses partition boundaries, or a set that
combines multiple partitions fails Prepare and prevents the pod from starting.
A `partitionN` constraint that applies to only some of the full-GPU and VFIO
requests in a claim also fails Prepare.

For the example topology, a claim with a `partition2` constraint succeeds or
fails as shown:

| Allocated GPU modules | Result |
|---|---|
| 1 and 2 | Succeeds: exactly matches partition 4 |
| 3 and 4 | Succeeds: exactly matches partition 5 |
| 1 and 3 | Cannot happen: the scheduler only selects GPUs with the same `partition2` value |

A claim with a `partition1` constraint and `count: 1` succeeds only if Fabric
Manager also reports a one-GPU partition containing the allocated GPU.

Use one `ResourceClaim` for one Fabric Manager partition.
Separate claims cannot use a `matchAttribute` constraint to ensure that their
combined GPUs form one partition.

## Prerequisites

Before enabling the feature:

- Meet the general driver [prerequisites](../../prerequisites.md).
- Use a supported HGX or single-node NVL system with an NVSwitch-managed
  fabric and a supported partition topology.
- Run NVIDIA Fabric Manager on each participating node with `FABRIC_MODE=1`, and
  `FM_CMD_UNIX_SOCKET_PATH=/run/nvidia-fabricmanager/socket`.
- Ensure the target GPUs are visible to NVML when the GPU kubelet plugin
  starts, so that the driver can resolve their `gpuModuleID` values.

When the GPU kubelet plugin starts, it verifies that it can find the Fabric
Manager client library, connect to Fabric Manager, read the reported topology,
and match every GPU against that topology.
If any of these checks fails, the plugin logs a warning that starts with
`Fabric Manager partitioning disabled on this node` and continues as if the
gate were disabled: it publishes no `gpuModuleID` or `partitionN` attributes
and activates no partitions.
For example, this happens on nodes where Fabric Manager is not running or runs
without `FABRIC_MODE=1`.
The plugin checks Fabric Manager only at startup; restart the GPU kubelet
plugin after fixing the Fabric Manager configuration.
The driver cannot verify that the platform is in the supported-product list or
identify how Fabric Manager was started.
Verify the platform support and the environment variables configuration before
running Fabric Manager with `FABRIC_MODE=1`.

Update the claims that need NVSwitch connectivity before you run Fabric
Manager with `FABRIC_MODE=1`.
On a participating Fabric Manager node, only claims with a
`gpu.nvidia.com/partitionN` `matchAttribute` constraint activate a partition.
Existing claims without the constraint keep running, but their GPUs do not
use the NVSwitch fabric.
Selecting GPUs with a CEL expression on `gpuModuleID` or `partitionN` does not
activate a partition.

### Special Considerations: GPU Operator deployments

If you deploy GPU Operator to manage your nodes, then use the `GPUCluster`
custom resource to deploy the DRA driver.

Using the GPU Operator `ClusterPolicy` resource, the default, with `FABRIC_MODE=1` is
unsupported. Installing the DRA driver separately with Helm does not make this
configuration supported.


## Enable Fabric Manager partitioning

`FabricManagerPartitioning` is enabled by default, so you do not need to set
any feature gate.
For VFIO allocations, enable `PassthroughSupport` and follow the
[KubeVirt VFIO GPU passthrough guide](kubevirt-vfio-gpu-passthrough.md) for
the remaining VFIO prerequisites.

On nodes where the driver does not detect an NVSwitch or an NVLink 5
switch-managed fabric, it skips Fabric Manager initialization.

To turn off Fabric Manager partitioning on every node, disable the gate on the
existing Helm release:

```bash
helm upgrade -i dra-driver-nvidia-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version {{< param "driver_version" >}} \
    --namespace dra-driver-nvidia-gpu \
    --reuse-values \
    --set featureGates.FabricManagerPartitioning=false
```

## Inspect the published partitions

Inspect the GPU ResourceSlices before creating a claim:

```bash
kubectl get resourceslice -o yaml
```

When the gate is active and Fabric Manager reports the topology, full-GPU and
VFIO devices include attributes similar to:

```yaml
attributes:
  gpuModuleID:
    int: 1
  partition1:
    int: 8
  partition2:
    int: 4
  partition4:
    int: 2
  partition8:
    int: 1
  type:
    string: gpu
```

`gpuModuleID` is the module identifier reported by NVML. It can differ from
Fabric Manager's physical GPU ID, for example on HGX A100 systems. The driver
matches GPUs to FM partition members by UUID or PCI address; it does not assume
that these two numeric identifiers are equal. When FM omits UUID and PCI
identity across the entire topology, the driver uses the documented H100-and-later
mapping where FM physical IDs equal NVML module IDs. An all-zero PCI address
with an empty UUID is treated as unavailable. Numeric matching never overrides
conflicting identity information. The driver builds UUID and PCI lookup indexes
at startup; if FM reports malformed or inconsistent identities, the driver
disables Fabric Manager partitioning on the node before serving claims.
See the [FM API data structures](https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html#data-structures).
`partitionN` is the ID of the reported N-GPU partition containing that device.
The driver publishes a `partitionN` attribute only when Fabric Manager reports
a partition of that size containing the GPU.
Do not assume that a particular size is available; inspect the ResourceSlice
first.

Partition and module IDs are local topology details.
Prefer `matchAttribute: gpu.nvidia.com/partitionN` over selecting a hardcoded
partition ID.
Refer to
[ResourceSlice device attributes](../../reference/resourceslice-attributes.md#fabric-manager-partition-attributes)
for the attribute reference.

## Request a full-GPU partition

This example requests one complete two-GPU partition:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: fm-full-gpu-partition-2
spec:
  spec:
    devices:
      requests:
      - name: gpus
        exactly:
          deviceClassName: gpu.nvidia.com
          allocationMode: ExactCount
          count: 2
      constraints:
      - requests:
        - gpus
        matchAttribute: gpu.nvidia.com/partition2
```

`matchAttribute` requires the selected GPUs to have the same size-two
partition ID.
Combined with `count: 2`, this selects all GPUs in that reported two-GPU
partition.
A count alone does not guarantee a valid partition.

Reference the two-GPU partition claim for the workload:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: fm-partition-pod
spec:
  containers:
  - name: ctr
    image: nvidia/cuda:12.0.0-base-ubuntu22.04
    command: ["bash", "-c"]
    args: ["nvidia-smi -L; sleep infinity"]
    resources:
      claims:
      - name: gpus
  resourceClaims:
  - name: gpus
    resourceClaimTemplateName: fm-full-gpu-partition-2
```

## Request a VFIO partition

For VFIO, use the same count and constraint with the `vfio.gpu.nvidia.com`
DeviceClass.
Keep all selected VFIO devices in one request and apply one `VfioDeviceConfig`
group to that request:

```yaml
devices:
  config:
  - requests:
    - gpus
    opaque:
      driver: gpu.nvidia.com
      parameters:
        apiVersion: resource.nvidia.com/v1beta1
        kind: VfioDeviceConfig
        iommu:
          backendPolicy: LegacyOnly
          enableAPIDevice: true
  requests:
  - name: gpus
    exactly:
      deviceClassName: vfio.gpu.nvidia.com
      allocationMode: ExactCount
      count: 2
  constraints:
  - requests:
    - gpus
    matchAttribute: gpu.nvidia.com/partition2
```

KubeVirt also requires `DeviceMetadata` and additional host configuration.
Refer to [KubeVirt VFIO GPU passthrough](kubevirt-vfio-gpu-passthrough.md).

## Verify the allocation

After creating the workload, confirm that its generated claim contains exactly
the expected number of devices:

```bash
kubectl get resourceclaim
kubectl get resourceclaim <claim-name> -o yaml
```

Review `status.allocation.devices.results` and compare the selected device
names with the node's ResourceSlice.
They must all share the requested `partitionN` value.

Confirm that the pod reaches `Running`:

```bash
kubectl get pod fm-partition-pod
kubectl exec fm-partition-pod -- nvidia-smi -L
```

For a two-GPU full-GPU claim, `nvidia-smi -L` should list two GPUs.

## Troubleshooting

### View GPU kubelet-plugin logs

Check the GPU kubelet-plugin logs for startup and Prepare errors:

```bash
kubectl logs -n dra-driver-nvidia-gpu \
    -l dra-driver-nvidia-gpu-component=kubelet-plugin \
    -c gpus
```

| Error or symptom | Action |
|---|---|
| Warning `Fabric Manager partitioning disabled on this node: fabric manager library not found` | Verify that `libnvfm.so` is installed under `nvidiaDriverRoot` in a standard library directory, then restart the GPU kubelet plugin. |
| Warning `Fabric Manager partitioning disabled on this node: Fabric Manager could not be opened` | Verify that Fabric Manager is running with `FABRIC_MODE=1` and that its socket or configured address is reachable from the plugin, then restart the GPU kubelet plugin. |
| Warning `Fabric Manager partitioning disabled on this node: attaching partitions for GPU` | Compare the GPU UUID and PCI address with the members returned by FM. A conflicting or malformed identity disables partitioning on the node. |
| `GPU physical ID set [...] does not match any FM partition` | Compare the allocated devices with their `partitionN` attributes. Use one claim with the correct `count: N` and `matchAttribute`. |
| `partitionN matchAttribute constraint must apply to every full-GPU and VFIO request` | Apply the `partitionN` constraint to all full-GPU and VFIO requests in the claim, or move the other requests to a separate claim. |
| Pod runs but GPUs have no NVLink connectivity | Confirm that the claim has a `matchAttribute: gpu.nvidia.com/partitionN` constraint. Claims without it do not activate a partition. |
| `no member for GPU` or missing FM attributes | Compare the GPU UUID and PCI address with the members returned by FM, or the NVML module ID when FM omits identities. GPUs missing from the FM topology have no partition attributes. |
| No FM attributes on the node | Confirm that the gate is enabled, that the driver detects an NVSwitch or NVLink 5 switch-managed fabric on the node, and that the GPU kubelet-plugin log has no `Fabric Manager partitioning disabled on this node` warning. |

If a VFIO workload remains in `ContainerCreating` after its partition is
selected, continue with the VFIO-specific
[troubleshooting steps](kubevirt-vfio-gpu-passthrough.md#troubleshooting).

### View Fabric Manager partition status

On the host, list all partitions and their status:

```bash
/run/nvidia/fmpm \
  --unix-domain-socket /run/nvidia-fabricmanager/socket \
  -l
```

If a partition is activated, the response includes `isActive: 1`, as in this
example:

```json
{
  "gpuInfo": [
    {
      "maxNumNvLinks": 0,
      "numNvLinksAvailable": 0,
      "nvlinkLineRateMBps": 26562,
      "pciBusId": "00000000:00:00.0",
      "physicalId": 7,
      "uuid": ""
    }
  ],
  "isActive": 1,
  "numGpus": 1,
  "partitionId": 13
}
```
