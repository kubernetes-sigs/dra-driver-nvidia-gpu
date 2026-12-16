---
title: NVIDIA vGPU
linkTitle: NVIDIA vGPU
weight: 28
description: How the gpu.nvidia.com driver advertises and prepares NVIDIA vGPU devices for virtual machines.
---

NVIDIA vGPU lets a virtual machine (VM) use a share of a physical GPU.
The NVIDIA vGPU Manager on the host divides the GPU into virtual GPUs of fixed profiles, such as `NVIDIA L40S-12Q`.
The DRA Driver for NVIDIA GPUs advertises those profiles as allocatable devices and creates the virtual GPU when a VM's `ResourceClaim` is prepared.

vGPU support is an Alpha feature.
It targets VM runtimes such as KubeVirt, not containers.
CUDA time-slicing and MPS are not substitutes for vGPU: they share a GPU between containers, while vGPU gives each VM its own mediated device.

## How it works

The driver models vGPU with two Kubernetes DRA features:

- **Partitionable devices** (`DRAPartitionableDevices`): the driver publishes one framebuffer counter per physical GPU.
  Each advertised vGPU device consumes part of that counter, so the scheduler tracks how much GPU memory is left.
- **Device compatibility groups** (`DRADeviceCompatibilityGroups`): the driver puts each vGPU device into a group named `vgpu-<shortProfileName>`.
  Devices from the same group can share a GPU.
  Devices from different groups, such as two different profile families, cannot be allocated from the same physical GPU.

The driver creates virtual GPUs only when a claim is prepared.
The `ResourceSlice` contains abstract slots, not existing virtual GPUs.

### Device advertisement

For each physical GPU in host vGPU mode, the driver advertises, for every selected profile, one device for each instance of that profile the GPU can hold.
Each device has a name of the form `vgpu-gpu-<minor>-<shortProfileName>-<slot>`, for example `vgpu-gpu-0-12q-1`.

A GPU in host vGPU mode is published only as vGPU devices.
The driver does not also advertise it as a full `gpu`, `mig`, or `vfio` device.

You request vGPU devices through the `vgpu.gpu.nvidia.com` DeviceClass.
The class selects devices with `type == 'vgpu'`.
The following attributes are published on each device:

| Attribute | Meaning |
|---|---|
| `type` | Always `vgpu`. |
| `profile` | Full vGPU type name reported by NVML, such as `NVIDIA L40S-12Q`. |
| `shortProfileName` | Last hyphen-separated token of the profile name, lowercased, such as `12q`. |
| `slot` | Index of this device among the advertised instances of the profile. |
| `profileID` | NVML profile ID. |
| `uuid`, `productName` | UUID and product name of the physical GPU. |
| `pciBusID`, `pcieRoot` | PCI location of the physical GPU. |
| `vgpuFramework` | `mdev` for the mediated device framework, or `vf` for the vendor-specific VFIO framework. |
| `sriovSupported` | Whether the GPU is SR-IOV capable. |
| `eccMode` | Whether ECC is enabled on the GPU. Omitted if NVML does not report it. |

### Selecting which profiles are advertised

The driver advertises only the profiles that an administrator selects.
With no policy, the driver advertises no vGPU devices.

Select profiles with the `vgpu.policy` Helm value.
The chart renders it into a ConfigMap and mounts it into the GPU kubelet plugin.
The policy applies to every GPU on the node.
The driver skips profiles that a GPU does not support.

```yaml
featureGates:
  VGPUSupport: true

vgpu:
  policy:
    apiVersion: config.resource.nvidia.com/v1alpha1
    kind: VgpuProfilePolicy
    rules:
      profiles:
      - name: "NVIDIA L40S-12Q"
      - name: "NVIDIA L40S-24Q"
```

Use the full profile name that NVML reports.
The driver rejects unknown fields in the policy.

The driver reads the policy only when the GPU kubelet plugin starts.
When you change `vgpu.policy` with `helm upgrade`, the chart restarts the GPU kubelet plugin pods for you.
If you change the ConfigMap by other means, restart the DaemonSet:

```console
kubectl -n <release-namespace> rollout restart daemonset/<release-name>-kubelet-plugin
```

The chart renders the policy ConfigMap only when `resources.gpus.enabled` is `true`, because only the GPU kubelet plugin reads it.

### Prepare and unprepare

When the kubelet prepares a claim that holds a vGPU device, the driver creates the virtual GPU on the parent GPU:

- With the `mdev` framework, the driver creates a mediated device of the profile's type and records its UUID.
- With the `vf` framework, the driver programs the vGPU type onto a free SR-IOV virtual function (VF) of the GPU.

The driver adds the VFIO control device `/dev/vfio/vfio` to the container.
For `mdev` devices, it also adds the device's `/dev/vfio/<group>` node.
It also sets `NVIDIA_VISIBLE_DEVICES=void` so that the container runtime does not inject a container-style GPU.

The driver publishes the identity of the created device through [device metadata](../reference/feature-gates.md), so that the VM runtime can attach it.
The metadata contains the published attributes plus `mdevUUID` for the `mdev` framework, or `pciBusID` set to the VF's address for the `vf` framework.

When the claim is unprepared, the driver deletes the mediated device or resets the VF.

The driver treats the GPUs in its inventory as exclusively managed.
At startup, and before preparing a claim that is not yet complete, it deletes any vGPU on those GPUs that no completed claim references.
Do not create vGPUs on these GPUs outside of the driver.

## Prerequisites

- A GPU node running the NVIDIA vGPU Manager, with the GPUs in host vGPU mode.
  For the `vf` framework, SR-IOV virtual functions must be enabled with NVIDIA's `sriov-manage` script before the GPU kubelet plugin starts.
- A Kubernetes cluster with `DRAPartitionableDevices` and `DRADeviceCompatibilityGroups` enabled on the kube-apiserver and kube-scheduler.
  Refer to [Kubernetes feature gates](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/) for the version and stage of each gate.
- The `VGPUSupport` driver feature gate enabled.
  Keep `DeviceMetadata` enabled, which is the default, so that the VM runtime can read the identity of each prepared device.
- A VM runtime that can consume mediated or VFIO vGPU devices through DRA, such as KubeVirt with the `GPUsWithDRA` feature gate.
  For KubeVirt feature gates and VM fields, refer to the [KubeVirt user guide](https://kubevirt.io/user-guide/).
- The Helm chart rejects `vgpu.policy` when `featureGates.VGPUSupport` is not `true`.

## Request a vGPU

The following claim requests a `NVIDIA L40S-12Q` vGPU:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: vgpu-12q
spec:
  spec:
    devices:
      requests:
      - name: vgpu
        exactly:
          deviceClassName: vgpu.gpu.nvidia.com
          selectors:
          - cel:
              expression: device.attributes['gpu.nvidia.com'].profile == 'NVIDIA L40S-12Q'
```

vGPU devices accept no opaque driver configuration.
Select a profile with a CEL selector on the device attributes, as shown.

## Known limitations

The following limitations apply to the current Alpha implementation.
Where a limitation depends on hardware behavior that has not been verified, the description says so.

### Scope

- **Host vGPU mode only.**
  The driver advertises vGPU devices only for GPUs that NVML reports in host vGPU mode.
  Such a GPU is not also available as a full GPU, MIG device, or VFIO device.
- **No MIG-backed vGPU.**
  The driver advertises no vGPU devices for a GPU that has MIG mode enabled.
- **No opaque configuration.**
  vGPU devices do not accept `GpuConfig`, `MigDeviceConfig`, or `VfioDeviceConfig`.
  Time-slicing, MPS, and consumable capacity do not apply to vGPU devices.
- **Profiles come from a node-local policy.**
  The policy has no per-GPU or per-node override, and the driver reads it only at startup.
  Changing it requires a restart of the GPU kubelet plugin.
- **Discovery happens once.**
  As for other device types, the driver does not rescan hardware while it runs.
  Restart the GPU kubelet plugin after you change the vGPU layout of a host.

### Resource model

- **Device count per slice.**
  The driver advertises one device for every instance of every selected profile on a GPU, and publishes all of a GPU's devices in one `ResourceSlice`.
  A `ResourceSlice` whose devices consume counters can hold at most 64 devices.
  If the selected profiles add up to more than 64 instances on one GPU, the API server rejects the slice and the node's pool is not published.
  Select fewer or larger profiles to stay under the limit.
- **Counter sets per slice.**
  The driver publishes the counter sets of all GPUs in one slice, and the API server accepts at most 8 counter sets per slice.
  A node with more than 8 GPUs that use partitionable devices exceeds this limit.
  This limit also applies to other features that use partitionable devices, such as `DynamicMIG` and `PassthroughSupport`.
- **Framebuffer accounting.**
  The framebuffer counter of a GPU is the memory total that NVML reports, while each device consumes the nominal framebuffer size of its profile.
  These values can differ, for example when ECC is enabled.
  A device might then be unschedulable even though the vGPU Manager can create it.
  This has not been verified on hardware.
- **Profile names can collide.**
  The short profile name is the last hyphen-separated token of the profile name.
  Profiles such as `NVIDIA A100-5C` and `NVIDIA A100-1-5C` both map to `5c`, so their device names and compatibility group collide and one profile can overwrite the other.
  Do not select profiles with the same short name on one node.
- **Exclusive slots.**
  Each slot is a single allocation.
  If you enable the `ConsumableShares` feature gate, the driver does not reject a second claim that the scheduler allocates the same vGPU slot.
- **No `numaNode` attribute.**
  vGPU devices do not publish `numaNode`, so claims that align a vGPU with CPUs or NICs through that attribute cannot match.

### Framework detection

- **The vGPU framework is detected once.**
  The driver decides between `mdev` and `vf` when the GPU kubelet plugin starts.
  If the GPU is SR-IOV capable and no VFs exist yet, the driver falls back to the NVML mode, which can select `vf` on a host that uses mediated devices on VFs.
  Enable SR-IOV VFs before the GPU kubelet plugin starts.
  If you enable them later, restart the plugin so that it detects the framework again.
- **Vendor-VFIO device nodes.**
  For the `vf` framework, the driver adds `/dev/vfio/vfio` but no `/dev/vfio/<group>` node.
  The driver relies on the VM runtime to bind the VF.
  This has not been verified on hardware: check that the node that your VM runtime needs is present.

### Operations

- **vGPUs that the driver does not own are deleted.**
  The driver removes vGPUs on its managed GPUs that no completed claim references, at plugin startup and before it prepares a claim that is not yet complete.
  This includes devices that an administrator or another tool created.
  If a vGPU cannot be deleted, for example because a VM is using it, the plugin fails to start, or later claims on the node fail to prepare, until you remove the device.
- **Removing a profile while a VM uses it.**
  If you remove a profile from the policy and restart the plugin while a prepared claim uses that profile, preparing other claims on the node can fail until the VM's claim is unprepared.
- **Health checks.**
  With `NVMLDeviceHealthCheck` enabled, GPU-level errors on a host-vGPU GPU do not taint its vGPU devices.
  The scheduler keeps placing VMs on a GPU that reports an error.

## Related pages

- [GPU allocation](gpu-allocation.md)
- [GPU sharing](gpu-sharing.md)
- [Feature gates](../reference/feature-gates.md)
- [ResourceSlice device attributes](../reference/resourceslice-attributes.md)
- [KubeVirt VFIO GPU passthrough](../guides/gpu-allocation/kubevirt-vfio-gpu-passthrough.md)
