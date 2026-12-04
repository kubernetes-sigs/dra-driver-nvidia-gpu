---
title: Upgrade
linkTitle: Upgrade
weight: 50
description: Upgrading the driver between releases.
---

This page covers upgrading the DRA Driver for NVIDIA GPUs between releases.

---

## Upgrade from v0.5.x to v0.6.0

Starting with v0.6.0, the GPU kubelet plugin can be told which GPU device types to publish: full GPUs, MIG devices (static or dynamic), and VFIO passthrough devices.
In v0.5.x and earlier, this was derived only from feature gates.
To keep a later change of a feature-gate default, such as `DynamicMIG`, from silently changing what an upgraded cluster publishes, the chart requires an explicit per-node profile on every upgrade of a release that was installed by v0.5.x or earlier.
The chart itself does not change any feature-gate default; such changes are made separately and are announced in their release notes.

Before upgrading, configure `gpuDriverConfig.map` or `gpuDriverConfig.existingConfigMap` with a profile that matches what the cluster publishes today, and make it the default.
With the default feature gates of v0.5.x (`DynamicMIG` and `PassthroughSupport` disabled), the plugin publishes full GPUs and static MIG devices:

```yaml
gpuDriverConfig:
  default: legacy
  map:
    legacy: |-
      apiVersion: config.resource.nvidia.com/v1alpha1
      kind: KubeletPluginConfig
      gpu:
        resources:
          fullGpu:
            enabled: true
          mig:
            mode: static
```

If you enabled `DynamicMIG`, use `mode: dynamic` instead.
If you enabled `PassthroughSupport`, also add `vfio: {enabled: true}` under `resources`; VFIO cannot be combined with `mode: dynamic`.
The profile's `mig.mode` selects the MIG implementation regardless of the `DynamicMIG` feature gate, so a `mode: static` profile stays static even if a later release enables `DynamicMIG` by default.
Keep `PassthroughSupport` enabled if the profile publishes VFIO devices.
Drain a node before changing its MIG mode: the plugin tears down MIG devices with the node's current mode.
Pass the values to the upgrade, for example with `--values profiles.yaml --reuse-values`.
See [Helm values](reference/helm-values.md) for per-node selection with the `resource.nvidia.com/kubelet-plugin.config` node label.

An upgrade fails before anything is applied if neither `gpuDriverConfig.map` nor `gpuDriverConfig.existingConfigMap` is set.
This applies to the first upgrade to v0.6.0 and to every later upgrade of the same release, so keep the profiles configured.
Setting only `resources.gpus.advertisement` does not satisfy this requirement.
When Helm can read the cluster, the chart also rejects an `existingConfigMap` that does not exist, holds no profiles, or lacks `gpuDriverConfig.default`.

Fresh v0.6.0 installs, and upgrades of releases that were installed fresh by v0.6.0 or later, do not require profiles.
The chart recognizes such a release by its release marker ConfigMap, `<release-name>-dra-driver-nvidia-gpu-release` in the release namespace.
It creates the marker only when a lookup of the preexisting cluster-scoped
`Namespace/default` proves that live Helm lookup is available: on install, and
on upgrades only if the marker already exists. This sentinel is available even
when the release uses `--create-namespace`. Install performs only the sentinel
lookup; upgrade looks up the release marker only after the sentinel succeeds.
Live Helm install and upgrade require permission to perform these lookups.
Forbidden lookups and API errors fail rendering; only true offline/client
rendering returns empty and omits the marker.
Offline and GitOps renders never create the marker, so a later live upgrade cannot mistake them for proof of a fresh live install.
A release upgraded from v0.5.x also never gets one, even if an upgrade fails partway.
Do not delete the marker manually; every later upgrade would then require profiles.
The marker follows the release lifecycle:

- Rolling back a release installed fresh by v0.6.0 or later keeps the marker.
- Uninstalling the release removes the marker, so a reinstall is treated as a fresh install. Uninstalling and reinstalling a release upgraded from v0.5.x is the only way to stop requiring profiles for it.
- A rejected upgrade leaves the release and its revision unchanged.

{{% alert color="warning" title="Warning" %}}
The chart enforces this requirement only when Helm reads live cluster state: `helm install`, `helm upgrade`, `helm upgrade --dry-run=server`, and Flux.
It is not enforced by `helm template` (including `--is-upgrade`), `helm lint`, client-side `--dry-run`, `helm diff`, or Argo CD, which render without cluster access.
Offline install and upgrade renders omit the marker. If you install that way,
configure profiles before a later live upgrade; the missing marker deliberately
makes that upgrade follow the v0.5.x migration path.
{{% /alert %}}

Drain GPU workloads and wait for all claims to be unprepared before the
upgrade, as described in [Helm values](reference/helm-values.md). Profiles and
MIG mode must not change while claims are prepared. Restarting the plugin after
an undrained change is still unsafe because teardown follows the new effective
mode.

---

## Upgrade from v0.5.0 to v0.5.1

For the full release summary, see the [v0.5.1 release notes](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/releases/tag/v0.5.1).

Upgrade the Helm release and reuse the values from the existing installation:

```bash
helm upgrade -i nvidia-dra-driver-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version {{< param "driver_version" >}} \
    --namespace nvidia-dra-driver-gpu \
    --reuse-values
```

Add any value changes that you want to make to the command.
If you manage values in a file, pass that file with `--values` instead of using `--reuse-values`.

v0.5.1 does not change the CRDs and does not require a data or API migration.
v0.5.1 adds the optional `resources.computeDomains.imex.config` value for IMEX daemon configuration overrides.
The upgrade works without this value.
To set overrides, refer to the [Helm values reference](reference/helm-values/#computedomain-imex).

After the upgrade, verify the Helm release, driver pods, DeviceClasses, and node ResourceSlices:

```bash
helm status nvidia-dra-driver-gpu -n nvidia-dra-driver-gpu
kubectl get pods -n nvidia-dra-driver-gpu
kubectl get deviceclasses
kubectl get resourceslices
```

Confirm that every driver pod reports `Running` and `Ready`, and that the expected DeviceClasses and node ResourceSlices remain available.

---

## Upgrade from v0.4.1 to v0.5.0

For the full release summary, see the [v0.5.0 release notes](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/releases/tag/v0.5.0).

Upgrade the Helm release and reuse the values from the existing installation:

```bash
helm upgrade -i nvidia-dra-driver-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version 0.5.0 \
    --namespace nvidia-dra-driver-gpu \
    --reuse-values
```

Add any value changes that you want to make to the command.
If you manage values in a file, pass that file with `--values` instead of using `--reuse-values`.
The default configuration in v0.5.0 does not require a data or API migration.
If you already used `nameOverride` or upgraded the release to v0.4.0 or later, you do not need to add `nameOverride` for this upgrade.
The per-claim MPS daemon inherits the existing `image.pullPolicy` and `imagePullSecrets` values, so existing MPS installations do not require an image configuration change.

{{% alert color="warning" title="Warning" %}}
If you change `resources.computeDomains.imex.daemonLifecycle` as part of this upgrade, first drain ComputeDomain workloads and delete existing ComputeDomain resources.
The `imex.mode` and `imex.isolation` values of v0.5 are deprecated but keep working: `imex.mode=hostManaged` selects `imex.daemonLifecycle=hostManaged`, and `imex.isolation` is ignored. Helm prints a warning for each.
The DRA Driver does not enforce a safe transition while ComputeDomain workloads are active.
{{% /alert %}}

After the upgrade, verify the Helm release, driver pods, DeviceClasses, and node ResourceSlices:

```bash
helm status nvidia-dra-driver-gpu -n nvidia-dra-driver-gpu
kubectl get pods -n nvidia-dra-driver-gpu
kubectl get deviceclasses
kubectl get resourceslices
```

Confirm that every driver pod reports `Running` and `Ready`, and that the expected DeviceClasses and node ResourceSlices remain available.

---

## Upgrade from v0.4.0 to v0.4.1

For the full release summary, see the [v0.4.1 release notes](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/releases/tag/v0.4.1).

```bash
helm upgrade -i nvidia-dra-driver-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version {{< param "driver_version" >}} \
    --namespace nvidia-dra-driver-gpu \
    --set gpuResourcesEnabledOverride=true
```

Append any additional `--set` flags you used at install time. For example, `--set nvidiaDriverRoot=/run/nvidia/driver` if the NVIDIA GPU Operator manages your drivers.

{{% alert title="Note" %}}
The `--set nameOverride=nvidia-dra-driver-gpu` flag is also needed if this is your first upgrade to v0.4.0 or later. Refer to [Upgrade from v25.12.0 to v0.4.0](#upgrade-from-v25120-to-v040) for more details on that flag.
{{% /alert %}}

After upgrading, confirm all driver pods are `Running` and `Ready`:

```bash
kubectl get pods -n nvidia-dra-driver-gpu
```

---

## Upgrade from v25.12.0 to v0.4.0

Upgrade the DRA Driver for NVIDIA GPUs from `v25.12.0` to `v0.4.0` without disrupting existing workloads. For the full release summary, see the [v0.4.0 release notes](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/releases/tag/v0.4.0).

---

### What changed

The v0.4.0 release introduces several changes that affect how this upgrade is performed:

- The project moved from `NVIDIA/k8s-dra-driver-gpu` to `kubernetes-sigs/dra-driver-nvidia-gpu`. The Go module is now `sigs.k8s.io/nvidia-dra-driver-gpu` and container images are published to `registry.k8s.io/dra-driver-nvidia/dra-driver-nvidia-gpu` in addition to NVIDIA NGC Catalog (NGC).
- The Helm chart name changed from `nvidia-dra-driver-gpu` to `dra-driver-nvidia-gpu`. To keep existing Kubernetes resource names (DaemonSets, Deployments, ServiceAccounts, RBAC) stable, `--set nameOverride=nvidia-dra-driver-gpu` is required on the first upgrade. See [Upgrade procedure](#upgrade-procedure) below.
- In addition to NGC (`nvidia/dra-driver-nvidia-gpu`), the DRA Driver Helm chart is now also published to `oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu`. You can continue to use the NGC chart or switch to the Kubernetes registry.
- Starting in v0.4.0, the chart follows SemVer and `--version 0.4.0` is required on `helm install` and `helm upgrade`.
- Once the cluster is on v0.4.0, downgrading to v25.12.0 is not supported. Two changes prevent downgrade: the kubelet plugin checkpoint format added a `BootID` field, and the `ComputeDomain` API now allows `numNodes` to be omitted. Plan this upgrade as forward-only. See the [v0.4.0 release notes](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/releases/tag/v0.4.0) for more details.

### Before you begin

- Collect the `--set` flags you used at install time (for example, `gpuResourcesEnabledOverride`, `nvidiaDriverRoot`, `webhook.enabled`). You will pass the same flags on `helm upgrade`.
- If any node hit the "device cannot be reprepared after host reboot" issue ([#951](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/951)) prior to v0.4.0, remove the kubelet plugin checkpoint file on that node before upgrading. The new BootID-aware checkpoint format in v0.4.0 only invalidates checkpoints that already carry a recorded BootID; legacy checkpoints written by v25.12.0 are otherwise assumed valid.

### Upgrade procedure

Perform the following steps in order.

1. Update custom resource definitions.

Apply the v0.4.0 CRDs before upgrading the Helm chart. Helm only installs CRDs on first install and does not update them on `helm upgrade`, so applying them explicitly ensures the API schema is ready before the new controller and kubelet plugin start.

Update the ComputeDomains CRD:

```bash
kubectl apply \
    -f https://raw.githubusercontent.com/kubernetes-sigs/dra-driver-nvidia-gpu/refs/tags/v0.4.0/deployments/helm/dra-driver-nvidia-gpu/crds/resource.nvidia.com_computedomains.yaml
```

Update the ComputeDomainsCliques CRD:

```bash
kubectl apply \
    -f https://raw.githubusercontent.com/kubernetes-sigs/dra-driver-nvidia-gpu/refs/tags/v0.4.0/deployments/helm/dra-driver-nvidia-gpu/crds/resource.nvidia.com_computedomaincliques.yaml
```

2. Upgrade the Helm chart by using the `helm upgrade -i` command to upgrade the chart in place.

Two flags are required to upgrade to v0.4.0:

- `--version 0.4.0`, because v0.4.0 introduces SemVer.
- `--set nameOverride=nvidia-dra-driver-gpu`, because the chart was renamed. Without this override, the new chart creates duplicate Kubernetes objects (kubelet plugin DaemonSet, controller Deployment, RBAC, and so on) under the new name instead of upgrading the existing ones. This is only required on the first upgrade to v0.4.0 or later.

The following command upgrades the chart and switches to using the Kubernetes registry source:

```bash
helm upgrade -i nvidia-dra-driver-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version 0.4.0 \
    --namespace nvidia-dra-driver-gpu \
    --set gpuResourcesEnabledOverride=true \
    --set nameOverride=nvidia-dra-driver-gpu
```

Append any additional `--set` flags you used at install time. For example, `--set nvidiaDriverRoot=/run/nvidia/driver` if the NVIDIA GPU Operator manages your drivers.

Example output:

```
Release "nvidia-dra-driver-gpu" has been upgraded. Happy Helming!
NAME: nvidia-dra-driver-gpu
LAST DEPLOYED: Wed May 13 05:30:39 2026
NAMESPACE: nvidia-dra-driver-gpu
STATUS: deployed
REVISION: 2
TEST SUITE: None
```

{{% alert title="Note" %}}
Subsequent `helm upgrade` calls do not need `--set nameOverride=nvidia-dra-driver-gpu`. It is only required on the first upgrade to v0.4.0 or later.
{{% /alert %}}

### Verify the upgrade

After `helm upgrade` completes, confirm the new pods are running and pre-existing workloads are still healthy.

1. Check that all driver pods are `Running` and `Ready`:

```bash
kubectl get pods -n nvidia-dra-driver-gpu
```

Example output:

```
NAME                                                READY   STATUS    RESTARTS   AGE
nvidia-dra-driver-gpu-controller-5c968c745f-s8n2m   1/1     Running   0          13s
nvidia-dra-driver-gpu-kubelet-plugin-6fmmd          2/2     Running   0          112s
```

The `controller` pod runs the ComputeDomain controller. The `kubelet-plugin` pod runs two containers (`gpus` and `compute-domains`) when both resource plugins are enabled, so it reports `2/2`.

2. Confirm every pre-existing `ResourceClaim` is still allocated and reserved for its pod:

```bash
kubectl get resourceclaims -A
```

Example output, showing a ComputeDomain workload and two GPU workloads that were running before the upgrade:

```
NAMESPACE               NAME                                                           STATE                AGE
default                 imex-channel-injection-imex-channel-0-c5pnt                    allocated,reserved   13s
nvidia-dra-driver-gpu   computedomain-daemon-dc84d905-2336-45fa-9-compute-domaifb5sg   allocated,reserved   12s
gpu-test1               pod1-gpu-7r7zn                                                 allocated,reserved   119s
gpu-test1               pod2-gpu-stmv8                                                 allocated,reserved   119s
```

Every claim that was bound before the upgrade should still report `allocated,reserved`.

### Troubleshooting

If a workload pod is in a non-`Running` state after the upgrade, capture the kubelet plugin logs from the node where the pod was scheduled:

```bash
kubectl logs -n nvidia-dra-driver-gpu <kubelet-plugin-pod>
```

If you see `checkpoint is corrupted` errors, the v0.4.0 kubelet plugin now logs a diff between the on-disk and re-marshaled checkpoint contents to make this easier to debug. Include that log output when filing an [issue](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues).
