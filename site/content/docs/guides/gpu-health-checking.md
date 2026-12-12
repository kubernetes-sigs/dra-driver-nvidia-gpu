---
title: GPU health checking
linkTitle: GPU health checking
weight: 60
description: >
  Monitor GPU health using NVML, apply device taints to prevent new workloads
  from scheduling on unhealthy GPUs, and report the health of allocated GPUs
  in the pod status.
---

The `NVMLDeviceHealthCheck` feature gate enables continuous GPU health monitoring
through the [NVIDIA Management Library (NVML)](https://developer.nvidia.com/management-library-nvml).
When a GPU enters an error state, the driver applies a
[device taint](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#device-taints-and-tolerations)
to the corresponding [`ResourceSlice`](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#resourceslice),
signaling the Kubernetes scheduler to avoid placing new workloads on the affected
device.

With this feature enabled, unhealthy devices are tainted in the
`ResourceSlice` so the scheduler stops placing new workloads on them, and the
health of every GPU allocated to a pod is reported to the kubelet, which
surfaces it in the pod status.

## Feature status

`NVMLDeviceHealthCheck` is an Alpha feature gate, disabled by default.

| Feature gate | Default | Stage | Since |
|---|---|---|---|
| `NVMLDeviceHealthCheck` | `false` | Alpha | v0.4.0 |

`NVMLDeviceHealthCheck` can be enabled together with the `PassthroughSupport` feature gate.
Refer to [Health checking with VFIO passthrough](#health-checking-with-vfio-passthrough) for details.

## Prerequisites

- The [`DRADeviceTaints`](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#device-taints-and-tolerations)
  Kubernetes feature gate must be enabled on the `kube-apiserver`,
  `kube-controller-manager`, and `kube-scheduler`.
  In Kubernetes v1.34 and 1.35, `DRADeviceTaints` is disabled by default and must be explicitly enabled.
  In Kubernetes v1.36, the feature gate is enabled by default.
- For device health in the pod status, the
  [`ResourceHealthStatus`](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/)
  Kubernetes feature gate must be enabled on the kubelet. In Kubernetes v1.35
  and earlier, it is disabled by default and must be explicitly enabled. In
  Kubernetes v1.36, it is enabled by default. Without it, the driver still
  taints unhealthy devices, but the pod status does not report device health.
- NVIDIA DRA driver v0.4.0 or later installed via Helm.

## How it works

When enabled, the GPU kubelet plugin starts an
[NVML event monitor](https://docs.nvidia.com/deploy/nvml-api/group__nvmlEvents.html).
When a health
event occurs on a GPU, the driver updates the `ResourceSlice` for the affected device
with a device taint.

The monitor tracks three event categories:

| Event | Taint key | Default effect | Description |
|---|---|---|---|
| XID error (fatal) | `gpu.nvidia.com/xid` | `NoSchedule` | A critical GPU hardware or firmware error. |
| XID error (non-fatal) | `gpu.nvidia.com/xid` | `None` | An application-level error that does not indicate hardware degradation. |
| GPU lost | `gpu.nvidia.com/gpu-lost` | `NoSchedule` | The GPU has become inaccessible to the driver. |
| Unmonitored | `gpu.nvidia.com/unmonitored` | `None` | The device cannot be monitored by NVML. |

### Taint effects

The driver applies the following [Kubernetes device taint effects](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#device-taints-and-tolerations):

- `NoSchedule`: The Kubernetes scheduler does not allocate the device to new
  workloads. Existing workloads that already hold a claim to the device are not
  evicted.
- `None`: This taint is informational only. Scheduling is not affected, but the taint is
  visible in the `ResourceSlice`.

The driver only applies the `None` and `NoSchedule` effects.
The driver never evicts running workloads with `NoExecute`.
If you want to implement eviction rules when a device is tainted, create a `DeviceTaintRule` with `effect: NoExecute`.
Follow the Kubernetes documentation for [taints set by an admin](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#taints-set-by-an-admin) for details.

### XID errors

XID codes are NVIDIA-defined error identifiers for GPU hardware and firmware
conditions.
The driver classifies XIDs as fatal or non-fatal.
Fatal XIDs produce a `NoSchedule` taint and non-fatal XIDs produce a `None` taint.
Refer to the [NVIDIA XID Errors documentation](https://docs.nvidia.com/deploy/xid-errors/latest/introduction.html) for information about XID errors and codes.

For each XID event, the driver queries the recovery action that NVML currently reports for the parent GPU and classifies the event from that action:

| Recovery action | Classification | Taint effect |
| --- | --- | --- |
| `NONE` | Non-fatal | `None` |
| `RECOVER IMEX DOMAIN` | Non-fatal | `None` |
| `GPU RESET` | Fatal | `NoSchedule` |
| `NODE REBOOT` | Fatal | `NoSchedule` |
| `DRAIN P2P` | Fatal | `NoSchedule` |
| `DRAIN AND RESET` | Fatal | `NoSchedule` |

`RECOVER IMEX DOMAIN` requests recovery of the IMEX domain rather than of the local GPU, so the driver keeps the event informational for GPU scheduling.

If the driver cannot query the recovery action — such as when the parent GPU handle is unavailable — the driver treats the event as fatal unless the XID is listed in `--additional-xids-to-ignore`.

To treat specific XID errors as non-fatal, regardless of the reported recovery action, specify a comma-separated list in the `--additional-xids-to-ignore` CLI argument or the `ADDITIONAL_XIDS_TO_IGNORE` environment variable.
A listed XID never produces a `NoSchedule` taint.
The driver still queries the recovery action and records it in the log.

> [!NOTE]
>
> In v0.5.0 and earlier, the driver classified XIDs 13, 31, 43, 45, 68, and 109
> as non-fatal from a built-in list, and `--additional-xids-to-ignore` added to
> that list. The built-in list is removed and the argument is now an
> override.

### Affected devices

NVML reports an XID for either a full GPU or one of its MIG devices.
An XID for a MIG device taints only that MIG device.
A full-GPU XID taints the GPU device, for example `gpu-0`, if the driver advertises it.

For a fatal full-GPU XID, the driver also applies the `NoSchedule` taint to all MIG devices on that GPU.
This also applies when the full GPU itself is not advertised, for example with static MIG.
Destroying a Dynamic MIG device does not clear the taint.
XIDs never taint a passthrough device; refer to [Health checking with VFIO passthrough](#health-checking-with-vfio-passthrough).

A non-fatal full-GPU XID taints only the GPU device.
The driver ignores it if it does not advertise that device.

## Device health in the pod status

The GPU kubelet plugin also reports the health of its devices to the kubelet
through the DRA device health API
([KEP-4680](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/4680-dra-resource-health)).
The kubelet shows the health of every device allocated to a container in
`pod.status.containerStatuses[].allocatedResourcesStatus`, so a workload owner
can see that the GPU their pod runs on has failed without access to the
`ResourceSlice`.

The reported health reflects only the faults that the driver's NVML health
monitor detects. It is derived from the in-memory device taints that the driver
itself publishes in the `ResourceSlice`. Taints added by a `DeviceTaintRule`,
for example from a remediation controller based on DCGM, are not part of it: a
pod that such a rule evicts with `NoExecute` can still report its devices as
`Healthy`. Rows are listed in order of precedence: when a device carries
several taints, the first matching row determines the health and message.

| Device taints | Reported health | Message |
|---|---|---|
| `gpu.nvidia.com/gpu-lost` | `Unhealthy` | `GPU is lost` |
| `gpu.nvidia.com/xid` with effect `NoSchedule` | `Unhealthy` | `fatal XID <code> reported by NVML` |
| Any other key with effect `NoSchedule` or `NoExecute` | `Unhealthy` | `device is tainted with <key>` |
| `gpu.nvidia.com/unmonitored` | `Unknown` | `device health is not monitored by NVML` |
| `gpu.nvidia.com/xid` with effect `None` | `Healthy` | `non-fatal XID <code> reported by NVML` |
| No taints | `Healthy` | |

Because a `NoSchedule` taint is never replaced by a later non-fatal event, a
device that is `Unhealthy` stays `Unhealthy` until the taint is cleared
(see [Recovering from an unhealthy device](#recovering-from-an-unhealthy-device)).

The driver sends the health of all devices when the kubelet subscribes,
whenever a device taint changes, and every 10 seconds otherwise. The kubelet
treats health that is not refreshed within 30 seconds as `Unknown`, so if the
driver stops responding the pod status shows `Unknown` rather than stale data.

The pod status and the `ResourceSlice` can briefly differ. The pod status is
updated from the driver's memory as soon as a taint changes, while the
`ResourceSlice` update is a separate API server write that is not retried on
failure (see [Limitations and considerations](#limitations-and-considerations)).
A slow or stuck claim preparation, for example a hung `nvidia-smi` call while
applying time-slicing settings, does not affect the reported health: faults are
still recorded and reported, for every device, while it runs. If the NVML
health monitor has not heard from NVML for 30 seconds, devices without a
recorded fault are reported as `Unknown` rather than `Healthy`; devices that
are already `Unhealthy` stay `Unhealthy`.

To view the health of the GPUs allocated to a pod:

```bash
kubectl get pod <pod> -o jsonpath='{.status.containerStatuses[*].allocatedResourcesStatus}' | jq
```

The following output shows a pod whose GPU reported a fatal XID:

```json
[
  {
    "name": "claim:gpu",
    "resources": [
      {
        "health": "Unhealthy",
        "message": "fatal XID 79 reported by NVML",
        "resourceID": "k8s.gpu.nvidia.com/claim=a85e5873-fc49-4554-a151-de159f528a04-gpu-0"
      }
    ]
  }
]
```

The `name` field identifies the pod's resource claim and the `resourceID`
field identifies the allocated device. The `message` field is only populated
when the `ResourceHealthStatusMessage` kubelet feature gate is enabled, which
it is by default in Kubernetes v1.36 and later.

## Health checking with VFIO passthrough

When `PassthroughSupport` is also enabled, the driver binds a GPU to the `vfio-pci` driver when it prepares a claim for the GPU's passthrough device, and binds the GPU back to the `nvidia` driver when it unprepares the claim.
NVML can only monitor a GPU that is bound to the `nvidia` driver.

While a GPU is bound to `vfio-pci`, its passthrough device carries the `gpu.nvidia.com/unmonitored` taint, and the pod status reports the device as `Unknown`.
When the driver rediscovers the GPU on the `nvidia` driver, it clears the passthrough device's taint.
The GPU and its passthrough device do not inherit each other's taints.

NVML monitoring can resume before the driver rediscovers the GPU.
If event registration fails before rediscovery, the GPU can appear healthy without monitoring until the next NVML session.
If registration fails after rediscovery, only the GPU receives the `gpu.nvidia.com/unmonitored` taint.

XIDs do not taint passthrough devices, so the passthrough device of a GPU with a fatal XID stays allocatable.
If NVML reports a lost GPU or the driver cannot read the GPU UUID for an XID, the driver applies `gpu.nvidia.com/gpu-lost` to GPU and MIG devices but not to passthrough devices.
Only XIDs that the monitor resolves to the new GPU entry can taint it.

NVML holds open every GPU that it monitors, and the driver cannot unbind a GPU from the `nvidia` driver while it is open.
NVML also only finds the GPUs that are bound to the `nvidia` driver when it starts.
Whenever the driver switches a GPU between the `nvidia` and `vfio-pci` drivers, it therefore pauses NVML monitoring for all GPUs on the node, and resumes it when the switch has returned.
The pause lasts until the GPU's driver has changed. When a GPU is passed through, it also covers the wait of up to 60 seconds for other processes to close the GPU.
XID errors that occur on other GPUs during the pause are not detected.
If a driver switch does not return, monitoring stays paused, and after 30 seconds the pod status reports devices without a recorded fault as `Unknown`.

## Enabling the feature

Add the following to your Helm values:

```yaml
featureGates:
  NVMLDeviceHealthCheck: true
```

Then apply the change with `helm upgrade`:

```bash
helm upgrade dra-driver-nvidia-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --namespace dra-driver-nvidia-gpu \
    --reuse-values \
    --set featureGates.NVMLDeviceHealthCheck=true
```

## View taints on ResourceSlice

Each taint appears on an individual device entry in `ResourceSlice.spec.devices`, not on the `ResourceSlice` itself.
Use `jq` to show only device entries that have taints:

```bash
kubectl get resourceslices -o json | jq '
  .items[].spec.devices[]
  | select((.taints // []) | length > 0)
  | {
      device: .name,
      taints: [.taints[] | {key, value, effect, timeAdded}]
    }
'
```

The following output shows an example non-fatal XID event:

```json
    {
  "device": "gpu-0-mig-1g12gb-19-0",
  "taints": [
    {
      "key": "gpu.nvidia.com/xid",
      "value": "43",
      "effect": "None",
      "timeAdded": "2026-07-22T02:24:46Z"
    }
  ]
}
```

The response includes the following details:
* The `device` field identifies the affected device entry in the `ResourceSlice`.
* The `key` field identifies the health event category, and `gpu.nvidia.com/xid` indicates an XID error.
* The `value` field contains the decimal XID code reported by NVML, which is `43` in this example.
* The `effect` field is `None` because NVML reported a recovery action of `NONE` for the parent GPU, so this taint records the event without preventing new allocations. When the recovery action calls for a GPU reset, a node reboot, or a drain, the effect is `NoSchedule`, which prevents new allocations that do not tolerate the taint.
* The `timeAdded` field records when the API server added the taint. The GPU kubelet plugin leaves this field unset when it adds or changes a taint so that the API server assigns the timestamp.

## Recovering from an unhealthy device

Device taints persist until the GPU kubelet plugin restarts. There is no
automated taint removal in the current release.

To clear taints after a hardware issue is resolved:

1. Confirm the hardware error is resolved. Use dmesg to check the kernal logs.
2. Restart the GPU kubelet plugin by rolling its `kubelet-plugin` DaemonSet:

```bash
kubectl rollout restart daemonset/dra-driver-nvidia-gpu-kubelet-plugin -n dra-driver-nvidia-gpu
```

On restart, the GPU kubelet plugin starts without taints, and the pod status
reports the devices as `Healthy` again.

> [!NOTE]
>
> The driver does not persist taints or re-check the hardware on restart, and
> NVML does not replay XID events that occurred before the restart. A device
> that is still faulty is tainted again only when it reports a new XID event,
> so confirm the hardware is healthy before you restart.

Kubernetes administrators can use
[`DeviceTaintRule`](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#taints-set-by-an-admin)
objects to add taints to devices, for example to evict workloads with
`NoExecute`. A `DeviceTaintRule` cannot remove or override a taint that the
driver set, and it does not change the health that the driver reports.

> [!NOTE]
>
> `DeviceTaintRule` is gated separately from `DRADeviceTaints`. It requires the
> [`DRADeviceTaintRules`](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/#taints-set-by-an-admin)
> feature gate and the `resource.k8s.io/v1beta2` API.

## Limitations and considerations

- **No automated recovery**: Taint removal requires a driver restart. The
  driver does not clear taints when hardware recovers.
- **One taint per key per device**: Each device holds at most one taint per taint
  key. Once a device carries a `NoSchedule` taint for a key, later events on that
  key do not change it; the taint remains until recovery removes it, so a
  subsequent non-fatal XID cannot downgrade it to `None`. For a key that holds a
  `None` taint, a later event replaces the value and effect.
- **Driver switches by other means**: With `PassthroughSupport`, the driver
  tracks only the driver switches that it performs. Binding a GPU to another
  driver by other means while the driver runs is not supported.
- **MIG-scoped fatal XIDs**: A fatal XID that NVML reports for one MIG device
  taints only that MIG device, even though the recovery action that makes it
  fatal applies to the parent GPU. The other devices of that GPU stay
  schedulable.
- **Publish failure handling**: If the driver fails to update the `ResourceSlice`
  after a health event (for example, due to a transient API server error), the
  failure is logged but not retried. The `ResourceSlice` may remain stale until
  the next successful publish or driver restart.
