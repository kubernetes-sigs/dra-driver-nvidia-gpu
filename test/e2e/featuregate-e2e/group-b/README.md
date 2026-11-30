# Group B: `PassthroughSupport` + `MPSSupport` + `FabricManagerPartitioning`

Group B covers VFIO passthrough, including KubeVirt VMs, and MPS on NVSwitch
systems with Fabric Manager partitioning. See the [root README](../README.md)
for why the Beta gates are split into groups.

## Feature gates

| Gate | Setting | Per-gate test plan |
|---|---|---|
| `PassthroughSupport` | On | [`PassthroughSupport`](#type-of-testing-passthroughsupport) in this README |
| `MPSSupport` | On | [`MPSSupport`](../group-c/README.md#type-of-testing-mpssupport) in the group C README |
| `FabricManagerPartitioning` | On | [`FabricManagerPartitioning`](../group-a/README.md#type-of-testing-fabricmanagerpartitioning) in the group A README. In this folder, the full-GPU cases run with [`fm-partitioning-test.sh`](#fm-partitioning-testsh), and the VFIO and KubeVirt cases run with [`fm-vfio-kubevirt-test.sh`](#fm-vfio-kubevirt-testsh). |
| `DeviceMetadata` | Optional | Requires `PassthroughSupport`, so it can be added only to this group. KubeVirt `GPUsWithDRA` needs it. |
| `DynamicMIG` | Off | Mutually exclusive with `PassthroughSupport` and `MPSSupport` |
| `NVMLDeviceHealthCheck` | Off | Mutually exclusive with `PassthroughSupport` |

Helm values for the DRA driver:

```yaml
featureGates:
  PassthroughSupport: true
  MPSSupport: true
  FabricManagerPartitioning: true
  DeviceMetadata: true
  DynamicMIG: false
  NVMLDeviceHealthCheck: false
```

> [!IMPORTANT]
> `fm-vfio-kubevirt-test.sh enable-gates` turns on `PassthroughSupport`,
> `FabricManagerPartitioning`, and `DeviceMetadata`, and turns **off**
> `DynamicMIG`, `NVMLDeviceHealthCheck`, and `MPSSupport`. Its VFIO and KubeVirt
> cases run without `MPSSupport`. The combined [group B tests](#group-b-combined-tests)
> turn all three group B gates on.

There is no health monitoring in this group, because `NVMLDeviceHealthCheck` is
off.

## Kubernetes cluster

### GPU nodes

| Node | Required | Used for |
|---|---|---|
| HGX B200 or HGX H200 (NVSwitch) with IOMMU enabled | Yes | All group B cases: VFIO pods and VMs on Fabric Manager partitions, MPS |
| GPU node with IOMMU disabled | For one startup case | No `vfio` devices published. Set `NOIOMMU_NODE`. |

Node state before the tests:

- IOMMU enabled in the kernel and BIOS (`/sys/kernel/iommu_groups` is not empty),
  and the `vfio-pci` module available.
- No static MIG devices on the GPUs under test. GPUs with static MIG devices are
  not published as `vfio` devices.
- No host processes holding the GPUs open. `fm-vfio-kubevirt-test.sh` checks this
  before it binds GPUs to `vfio-pci`, and aborts if a GPU is held open.
- Enough memory, CPU, and ephemeral storage for the test VMs. By default each VM
  uses 64 GiB of memory, 16 CPUs, and a 100 GiB `emptyDisk` (`VM_MEMORY`,
  `VM_CPUS`, `VM_DATA_DISK`).

### GPU Operator and Fabric Manager

- Latest GPU Operator with a GPUCluster CR, with the driver container managed by
  an NVIDIADriver CR (or the ClusterPolicy when there is no NVIDIADriver CR).
- Fabric Manager running in the driver container with `FABRIC_MODE=1`, set
  through `NVFM_CONFIG_FABRIC_MODE=1` on the driver CR.
  `fm-vfio-kubevirt-test.sh fm-mode 1` sets it and waits for the driver to
  restart.
- The GPU kubelet plugin runs with `--host-root` (`HOST_ROOT`) set.

### KubeVirt

- KubeVirt installed in the `kubevirt` namespace (`KUBEVIRT_NS`), in phase
  `Deployed`, with the `Root` and `GPUsWithDRA` feature gates in
  `spec.configuration.developerConfiguration.featureGates`.
- The CDI operator installed.
- `virt-handler` Ready on the GPU node.
- `virtctl` and `ssh` on the machine that runs the script. The script reaches the
  VMs through `virtctl port-forward`.
- The VMs boot `quay.io/containerdisks/fedora:44` (`VM_IMAGE`). With
  `GUEST_MODE=full`, the default, each VM downloads and installs the NVIDIA
  driver and the NVIDIA Container Toolkit, so the VMs need internet access.

`fm-vfio-kubevirt-test.sh` doesn't install or reconfigure KubeVirt. Commands that
start VMs check the setup first and abort with the patch command to run.

### Kubernetes

- v1.34 or v1.35 with `DRAPartitionableDevices` and `DRADeviceTaints` enabled
  on the kube-apiserver, kube-scheduler, and kube-controller-manager. On v1.36
  and later, use the defaults.
- The DRA driver installed as `dra-driver-nvidia-gpu` in the
  `dra-driver-nvidia-gpu` namespace.
- The DRA driver webhook enabled for the MPS cases: set `webhook.enabled: true`
  and `webhook.tls.mode` (`cert-manager` or `secret`) in the Helm values.

### Images and access

- Pull access to `nvcr.io` through the `ngc-secret` pull secret for the
  `nvbandwidth` image. Both scripts copy the secret from `PULL_SECRET_SRC_NS`
  into their test namespace.
- `fm-vfio-kubevirt-test.sh` defaults `KUBECONFIG` to `~/.kube/h200-config`, and
  `fm-partitioning-test.sh` defaults it to `~/.kube/nvl-156`. Export
  `KUBECONFIG` to use another cluster.

## Scripts

| Script | What it tests |
|---|---|
| [`fm-partitioning-test.sh`](fm-partitioning-test.sh) | Full-GPU `FabricManagerPartitioning` cases (`gpu.nvidia.com`). See [`fm-partitioning-test.sh`](#fm-partitioning-testsh) below. |
| [`fm-vfio-kubevirt-test.sh`](fm-vfio-kubevirt-test.sh) | `FabricManagerPartitioning` with VFIO passthrough pods and KubeVirt VMs. See [`fm-vfio-kubevirt-test.sh`](#fm-vfio-kubevirt-testsh) below. |

The other cases in this README are snippets that use the shared helpers in
[Running the scripts](../README.md#running-the-scripts) in the root README.

### `fm-partitioning-test.sh`

`fm-partitioning-test.sh` runs the full-GPU cases of the
[`FabricManagerPartitioning` test plan](../group-a/README.md#type-of-testing-fabricmanagerpartitioning)
with the group B gates on. It's the same script as
[`group-a/fm-partitioning-test.sh`](../group-a/README.md#fm-partitioning-testsh)
and hasn't been adapted to group B yet: `enable-gates` and `preflight` still use
the group A gates.

> [!WARNING]
> - Don't run `enable-gates`. It turns on `DynamicMIG` and
>   `NVMLDeviceHealthCheck`, and turns off `PassthroughSupport` and
>   `MPSSupport`. Set the group B gates with `helm upgrade` instead, as shown
>   below.
> - With the group B gates on, `preflight` reports `FAIL` for
>   `DynamicMIG=true` and `NVMLDeviceHealthCheck=true`. Ignore those two checks.
>   `test-mode-revert`, `test-driver-restart`, and `verify-after-reboot` also
>   run `preflight`, so they report the same two failures and exit with 1.
> - `all` stops when `preflight` fails, so run the workload tests one at a time.

Run it from the root of the `k8s-dra-driver-gpu` checkout, because `DRA_CHART`
and `DRA_VALUES` default to paths in that checkout.

```bash
cd "$DRA_REPO"
export KUBECONFIG=~/.kube/h200-config NODE=<gpu-node>
T=/path/to/k8s-dra-driver-gpu-tests/group-b/fm-partitioning-test.sh

helm upgrade dra-driver-nvidia-gpu ./deployments/helm/dra-driver-nvidia-gpu \
  -n dra-driver-nvidia-gpu -f ./helm-values.yaml --wait \
  --set featureGates.PassthroughSupport=true --set featureGates.MPSSupport=true \
  --set featureGates.FabricManagerPartitioning=true --set featureGates.DeviceMetadata=true \
  --set featureGates.DynamicMIG=false --set featureGates.NVMLDeviceHealthCheck=false
$T -y fm-mode 1               # set NVFM_CONFIG_FABRIC_MODE=1 and wait for the driver
$T preflight                  # expect FAIL only for DynamicMIG=true and NVMLDeviceHealthCheck=true
$T list-partitions
$T test-single
$T test-all-sizes
$T test-cross-partition
$T test-partition-switch
$T test-largest
$T test-plugin-restart
$T -y test-mode-revert        # FABRIC_MODE=0 workloads, then back to 1
$T -y test-driver-restart
$T cleanup
```

The other commands, `test-fm-restart` and `verify-after-reboot`, work the same
way as in [group A](../group-a/README.md#fm-partitioning-testsh). Results go to
`$OUT_DIR` (`./fm-test-results/<timestamp>` by default).

### `fm-vfio-kubevirt-test.sh`

`fm-vfio-kubevirt-test.sh` runs the VFIO and KubeVirt cases of the
[`FabricManagerPartitioning` test plan](../group-a/README.md#type-of-testing-fabricmanagerpartitioning).
It doesn't use `fg-common.sh`. Run it from the root of the `k8s-dra-driver-gpu`
checkout, because `DRA_CHART` defaults to a path in that checkout.

```bash
cd "$DRA_REPO"
export KUBECONFIG=~/.kube/h200-config NODE=<gpu-node>
T=/path/to/k8s-dra-driver-gpu-tests/group-b/fm-vfio-kubevirt-test.sh

$T enable-gates          # save the current gates, then helm upgrade with the group B gates
$T -y fm-mode 1          # set NVFM_CONFIG_FABRIC_MODE=1 and wait for the driver
$T all                   # preflight, then every non-disruptive workload test
$T -y test-mode-switch   # FABRIC_MODE=0, then 1, then VFIO and GPU partition workloads
$T cleanup
$T restore-gates         # helm upgrade back to the gates saved by enable-gates
```

Set `GUEST_MODE=lspci` for a quick run that only checks that the guest sees the
GPUs. The default, `GUEST_MODE=full`, installs the NVIDIA driver in each VM and
runs `nvbandwidth` there, which takes about 15 minutes per VM. Results go to
`$OUT_DIR` (`run.log` and `summary.txt`). The script exits with 1 if any check
fails.

| Test plan case | Command |
|---|---|
| Gates, IOMMU, Fabric Manager, VFIO partition attributes, and KubeVirt are ready | `preflight`, `list-partitions` |
| VFIO pod on a partition: `vfio-pci` bind, partition activation, release | `test-vfio-pod <size>`, `test-vfio-all-sizes` |
| Cross-partition VFIO claim fails Prepare cleanly | `test-cross-partition` |
| KubeVirt VM on a partition, with the guest driver and `nvbandwidth` | `test-vm <size>` |
| GPU reset when switching partitions | `test-partition-switch` |
| List partitions after using the largest partition | `test-largest` |
| VFIO VM and GPU pod on different partitions at the same time | `test-mixed` |
| Plugin restart with a VM on an active partition | `test-plugin-restart` |
| Force-delete the virt-launcher pod of a VM with an active partition | `test-launcher-delete` |
| Switch from `FABRIC_MODE=0` to `1`, validated with VFIO and GPU workloads | `test-mode-switch` |

## Type of testing: `PassthroughSupport`

### Startup and validation

- [ ] Plugin starts with `PassthroughSupport` and publishes `vfio.gpu.nvidia.com`
  devices when IOMMU is enabled.
- [ ] Plugin fails with a clear error when `--host-root` is not set.
- [ ] No VFIO devices are published when IOMMU is disabled.
- [ ] GPUs with static MIG devices are not published as VFIO devices.

### Functional

- [ ] 1-GPU and N-GPU passthrough claims are allocated to distinct devices.
- [ ] Opaque `VfioDeviceConfig` with each iommu `backendPolicy` and
  `enableAPIDevice` setting.
- [ ] The `gpu` view of a device disappears from the `ResourceSlice` during
  passthrough and returns after release.
- [ ] KubeVirt VM boots with 1, 2, 4, and 8 GPUs, and the guest driver sees all
  GPUs.
- [ ] With `DeviceMetadata` on, device metadata files are generated in the
  workload.

### Negative

- [ ] A process on the host holding the GPU open: Prepare times out, rolls back,
  and retries don't stack new driver-switch attempts.
- [ ] VFIO claim against a GPU that is already in use by a `gpu`-type claim stays
  Pending.

### Isolation and correctness

- [ ] GPU is bound to `vfio-pci` while the claim is prepared and is rebound to
  `nvidia` after release.
- [ ] Persistence mode is restored after release.

### Lifecycle and robustness

- [ ] Plugin restart with 1-GPU and N-GPU passthrough claims prepared.
- [ ] Node reboot with running VMs: GPUs return to the correct driver binding.
- [ ] Force-delete the virt-launcher pod: GPU is rebound to `nvidia`.
- [ ] Partial Prepare cleanup on the Unprepare path and on the Prepare retry
  path (see `vfio-partial-cleanup-itest.md`).

### Interoperability

- [ ] `gpu` and `vfio` workloads coexist on the same node on different GPUs.

### Upgrade and downgrade

- [ ] Upgrade from v0.5.x to v0.6.0 with running VMs.
- [ ] Downgrade with GPUs still bound to `vfio-pci`.

### `PassthroughSupport` scripts

#### e2e suite

```bash
cd "$DRA_REPO" && make test-e2e-vfio
```

#### Passthrough helpers

```bash
source fg-common.sh
set_gates PassthroughSupport=true

# pci_driver <pciBusID>: kernel driver bound to the device on the host.
pci_driver() { host_sh "basename \$(readlink /sys/bus/pci/devices/$1/driver)"; }
# claim_pcis <pod>: PCI bus IDs of the devices allocated to the pod's claim.
claim_pcis() {
  local names
  names=$(kubectl get resourceclaim -n "$TEST_NS" "$(claim_of "$1")" -o json | jq -r '.status.allocation.devices.results[].device')
  devices vfio | jq -r --arg n "$names" 'select(.name as $d | $n | split("\n") | index($d)) | .pci'
}
host_sh "nvidia-smi --query-gpu=pci.bus_id,persistence_mode --format=csv" > persistence-before.txt
```

#### Startup and validation

```bash
check "IOMMU groups exist on $NODE" test -n "$(host_sh 'ls /sys/kernel/iommu_groups')"
devices vfio | jq -c '{name, pci}'
check "one vfio device per full GPU" test "$(devices vfio | wc -l)" -eq "$(devices gpu | wc -l)"
# Node with IOMMU disabled: expect no vfio devices.
NODE=${NOIOMMU_NODE:-$NODE} devices vfio | wc -l
# GPUs with static MIG devices: their PCI bus IDs must not appear as vfio devices.
devices mig | jq -r '.parent' | sort -u
```

For the missing host root case, run the host root check from the
[`FabricManagerPartitioning` scripts](../group-a/README.md#startup-and-validation-cases-not-in-the-runner)
in the group A README
after `set_gates PassthroughSupport=true`.

#### Functional and isolation

```bash
n=$(devices vfio | wc -l)
for c in 1 "$n"; do
  w=vfio-$c
  { rct "$w" vfio.gpu.nvidia.com "$c"; pod "$w" "$w" 1 "$BASE_IMAGE" "ls -l /dev/vfio /dev/iommu; $SLEEP_CMD"; } | apply
  ready "$w" 600 || { echo "FAIL: $w not Ready"; events "$w"; continue; }
  pcis=$(claim_pcis "$w")
  check "$w: $c distinct devices allocated" test "$(sort -u <<<"$pcis" | wc -l)" -eq "$c"
  check "$w: container has $c VFIO groups" test "$(kubectl exec -n "$TEST_NS" "$w" -- ls /dev/vfio | grep -c '^[0-9]')" -eq "$c"
  for p in $pcis; do
    check "$w: $p bound to a vfio driver" grep -q vfio <<<"$(pci_driver "$p")"
    check "$w: gpu view of $p removed from the ResourceSlice" test -z "$(devices gpu | jq -r --arg p "$p" 'select(.pci == $p) | .name')"
  done
  wl_delete "$w"
  sleep 30
  for p in $pcis; do
    check "$w: $p rebound to nvidia" test "$(pci_driver "$p")" = nvidia
    check "$w: gpu view of $p is back" test -n "$(devices gpu | jq -r --arg p "$p" 'select(.pci == $p) | .name')"
  done
done
check "persistence mode restored" diff persistence-before.txt <(host_sh "nvidia-smi --query-gpu=pci.bus_id,persistence_mode --format=csv")

# Each iommu backendPolicy and enableAPIDevice setting. Expect /dev/vfio/vfio for
# LegacyOnly, /dev/iommu for PreferIommuFD when iommufd is available, and neither
# API device when enableAPIDevice is false.
for policy in LegacyOnly PreferIommuFD; do
  for api in true false; do
    w=vfio-$(tr '[:upper:]' '[:lower:]' <<<"$policy")-$api
    cfg="apiVersion: resource.nvidia.com/v1beta1
kind: VfioDeviceConfig
iommu:
  backendPolicy: $policy
  enableAPIDevice: $api"
    { rct "$w" vfio.gpu.nvidia.com 1 "" "$cfg"; pod "$w" "$w" 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
    ready "$w" 600 && echo "$w: $(kubectl exec -n "$TEST_NS" "$w" -- sh -c 'ls /dev/vfio/vfio /dev/iommu 2>/dev/null | tr "\n" " "')"
    wl_delete "$w"
  done
done

# DeviceMetadata: metadata files are generated in the workload.
set_gates PassthroughSupport=true DeviceMetadata=true
{ rct vfio-meta vfio.gpu.nvidia.com 1; pod vfio-meta vfio-meta 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
ready vfio-meta 600
kubectl exec -n "$TEST_NS" vfio-meta -- sh -c 'grep -rl pciBusID /var/run /run 2>/dev/null'
wl_delete vfio-meta
set_gates PassthroughSupport=true
```

#### KubeVirt VM with 1, 2, 4, and 8 GPUs

Requires KubeVirt with the `Root` and `GPUsWithDRA` feature gates. Each GPU is a
separate request so that each maps to one entry in `domain.devices.gpus`.

```bash
vm() {  # vm <gpu-count>
  local c=$1 i
  {
    printf 'apiVersion: resource.k8s.io/v1\nkind: ResourceClaimTemplate\nmetadata: {name: vm-%s, namespace: %s, labels: {app: fg-test}}\nspec:\n  spec:\n    devices:\n      requests:\n' "$c" "$TEST_NS"
    for ((i = 0; i < c; i++)); do printf '      - {name: gpu%d, exactly: {deviceClassName: vfio.gpu.nvidia.com}}\n' "$i"; done
    cat <<EOF
---
apiVersion: kubevirt.io/v1
kind: VirtualMachineInstance
metadata: {name: vm-$c, namespace: $TEST_NS, labels: {app: fg-test}}
spec:
  nodeSelector: {kubernetes.io/hostname: $NODE}
  resourceClaims: [{name: gpus, resourceClaimTemplateName: vm-$c}]
  domain:
    memory: {guest: 16Gi}
    cpu: {cores: 4}
    devices:
      disks: [{name: root, disk: {bus: virtio}}, {name: cloudinit, disk: {bus: virtio}}]
      gpus:
EOF
    for ((i = 0; i < c; i++)); do printf '      - {name: gpu%d, claimName: gpus, requestName: gpu%d}\n' "$i" "$i"; done
    cat <<EOF
  volumes:
  - {name: root, containerDisk: {image: quay.io/containerdisks/fedora:latest}}
  - name: cloudinit
    cloudInitNoCloud:
      userData: |
        #cloud-config
        password: fedora
        chpasswd: {expire: false}
EOF
  } | apply
}
for c in 1 2 4 8; do
  vm "$c"
  check "vm-$c Running" kubectl wait -n "$TEST_NS" "vmi/vm-$c" --for=jsonpath='{.status.phase}'=Running --timeout=10m
  echo "In the guest (virtctl console -n $TEST_NS vm-$c, user fedora): lspci -nn | grep -ci nvidia should print $c"
  read -r -p "Press Enter after checking the guest. "
  kubectl delete vmi,resourceclaimtemplate -n "$TEST_NS" "vm-$c" --wait
done
```

#### Negative

```bash
pci=$(devices vfio | jq -r '.pci' | head -1)
sel="device.attributes['resource.kubernetes.io'].pciBusID == '$pci'"

# A host process holds the GPU open: Prepare times out, rolls back, and retries
# don't stack driver-switch attempts.
host_sh "nohup nvidia-smi -i $pci -l 1 >/dev/null 2>&1 &"
{ rct vfio-busy vfio.gpu.nvidia.com 1 "$sel"; pod vfio-busy vfio-busy 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
wait_prepare_failed vfio-busy 600
plugin_logs --since=15m | grep -iE "$pci|unbind|rollback" | tail -20   # one switch attempt per retry
host_sh "pkill -f 'nvidia-smi -i $pci'"
check "claim prepares after the host process exits" ready vfio-busy 600
wl_delete vfio-busy

# VFIO claim against a GPU already used by a gpu claim stays Pending.
{ rct vfio-gpuheld gpu.nvidia.com 1 "$sel"; pod vfio-gpuheld vfio-gpuheld; } | apply
ready vfio-gpuheld
{ rct vfio-conflict vfio.gpu.nvidia.com 1 "$sel"; pod vfio-conflict vfio-conflict 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
check "vfio claim on an in-use GPU stays Pending" still_pending vfio-conflict

# Interoperability: a vfio claim on another GPU runs next to the gpu claim.
{ rct vfio-other vfio.gpu.nvidia.com 1 "device.attributes['resource.kubernetes.io'].pciBusID != '$pci'"
  pod vfio-other vfio-other 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
check "gpu and vfio workloads coexist on $NODE" ready vfio-other 600
wl_delete vfio-conflict vfio-other vfio-gpuheld
```

#### Lifecycle and robustness

```bash
for c in 1 2; do
  w=vfio-life-$c
  { rct "$w" vfio.gpu.nvidia.com "$c"; pod "$w" "$w" 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
  ready "$w" 600
  pcis=$(claim_pcis "$w")
  restart_plugin
  check "$w: Running after plugin restart" test "$(phase "$w")" = Running
  for p in $pcis; do check "$w: $p still bound to vfio" grep -q vfio <<<"$(pci_driver "$p")"; done

  kubectl delete pod -n "$TEST_NS" "$w" --force --grace-period=0
  sleep 60
  for p in $pcis; do check "$w: $p rebound to nvidia after force-delete" test "$(pci_driver "$p")" = nvidia; done
  wl_delete "$w"
done
```

For the virt-launcher force-delete case, run the KubeVirt VM script above and
force-delete the `virt-launcher-vm-<n>-*` pod instead. For partial Prepare
cleanup, follow `vfio-partial-cleanup-itest.md`.

### Existing automation

- e2e: `test/e2e/vfio_allocation_test.go`.
- Unit: `vfio-device_test.go`, `vfio_capability_test.go`.

---

## Group B combined tests

These cases test the three group B gates together.

Hardware: HGX B200 and H200 with KubeVirt. Requires `--host-root`.
Optional: add `DeviceMetadata`.

### Startup and validation

- [ ] Plugin and webhook start with all three gates on.
- [ ] `ResourceSlice` has `gpu` and `vfio` devices with partition attributes.

### Interoperability

- [ ] VFIO VM with a 2-GPU partition and an MPS pod on a GPU in another partition
  run on the same node at the same time.
- [ ] Full-GPU MPS claim with 2 GPUs and a partition constraint: the partition is
  activated, one MPS daemon covers both GPUs, and `nvbandwidth` runs through
  MPS.
- [ ] GPU moves from VFIO back to `nvidia` and is then used by an MPS claim:
  compute mode is `EXCLUSIVE_PROCESS` and MPS works.
- [ ] GPU moves from MPS to VFIO: no MPS daemon is left behind, and the VFIO bind
  succeeds.
- [ ] VFIO and MPS claims on the same GPU are mutually exclusive.

### Lifecycle and robustness

- [ ] Plugin restart with a running VM, a running MPS daemon, and active
  partitions.
- [ ] Node reboot with all three in use.
- [ ] Partial Prepare cleanup of a VFIO claim while an MPS claim runs on another
  GPU: the MPS workload is unaffected.

### Observability

- [ ] No health monitoring in this group (`NVMLDeviceHealthCheck` is excluded).
  Document the gap for VFIO users.

### Group B scripts

Source `fg-common.sh`, then define the [passthrough helpers](#passthrough-helpers)
(`pci_driver`, `claim_pcis`) and the [MPS helpers](../group-c/README.md#mps-helpers)
from the group C README (`mps_cfg`, `mps_daemon`, `compute_mode`, `gone`). The webhook must be enabled in
`$DRA_VALUES`.

```bash
source fg-common.sh
set_gates PassthroughSupport=true MPSSupport=true FabricManagerPartitioning=true
parts=($(devices gpu | jq -r '.partitions[] | select(startswith("partition2="))' | sort -u | cut -d= -f2))
pa=${parts[0]} pb=${parts[1]}
by_part() { MATCH=gpu.nvidia.com/partition2 rct "$1" "$2" 2 "device.attributes['gpu.nvidia.com'].partition2 == $3" "${4:-}"; }

# Startup and validation
check "webhook runs with MPSSupport=true" grep -q 'MPSSupport=true' \
  <(kubectl get -n "$DRA_NS" deploy/dra-driver-nvidia-gpu-webhook -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="FEATURE_GATES")].value}')
check "vfio devices published" test "$(devices vfio | wc -l)" -gt 0
check "every vfio device has partition attributes" test -z "$(devices vfio | jq -r 'select(.partitions | length == 0) | .name')"

# VFIO on one 2-GPU partition and MPS on another partition at the same time.
{ by_part b-vfio vfio.gpu.nvidia.com "$pa"; pod b-vfio b-vfio 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
{ by_part b-mps gpu.nvidia.com "$pb" "$(mps_cfg)"; pod b-mps b-mps 1 "$NVBW_IMAGE" "$SLEEP_CMD"; } | apply
check "VFIO partition claim Ready" ready b-vfio 600
check "MPS partition claim Ready" ready b-mps
check "one MPS daemon for both GPUs" test "$(kubectl get deploy -n "$DRA_NS" -o name | grep -c mps-control-daemon)" -eq 1
check "nvbandwidth through MPS inside the partition" \
  kubectl exec -n "$TEST_NS" b-mps -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm
vfio_pcis=$(claim_pcis b-vfio)
mps_uuid=$(kubectl exec -n "$TEST_NS" b-mps -- nvidia-smi --query-gpu=uuid --format=csv,noheader | head -1)

# Plugin restart with VFIO, MPS, and two active partitions.
restart_plugin
check "VFIO workload Running after restart" test "$(phase b-vfio)" = Running
check "MPS workload Running after restart" test "$(phase b-mps)" = Running
for p in $vfio_pcis; do check "$p still bound to vfio" grep -q vfio <<<"$(pci_driver "$p")"; done

# VFIO and MPS on the same GPU are mutually exclusive.
p=$(head -1 <<<"$vfio_pcis")
{ rct b-conflict gpu.nvidia.com 1 "device.attributes['resource.kubernetes.io'].pciBusID == '$p'" "$(mps_cfg)"; pod b-conflict b-conflict; } | apply
check "MPS claim on a GPU in VFIO use stays Pending" still_pending b-conflict
wl_delete b-conflict

# GPU moves from VFIO back to nvidia, then to MPS.
d=$(mps_daemon b-mps)
wl_delete b-vfio b-mps
sleep 30
check "$p rebound to nvidia" test "$(pci_driver "$p")" = nvidia
check "MPS daemon removed" gone "$d"
{ rct b-vfio2mps gpu.nvidia.com 1 "device.attributes['resource.kubernetes.io'].pciBusID == '$p'" "$(mps_cfg)"
  pod b-vfio2mps b-vfio2mps 1 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
check "MPS works on a GPU that was just in VFIO" ready b-vfio2mps
uuid=$(kubectl exec -n "$TEST_NS" b-vfio2mps -- nvidia-smi --query-gpu=uuid --format=csv,noheader)
check "compute mode is EXCLUSIVE_PROCESS" grep -q Exclusive_Process <<<"$(compute_mode "$uuid")"

# GPU moves from MPS to VFIO.
d=$(mps_daemon b-vfio2mps)
wl_delete b-vfio2mps
sleep 30
check "no MPS daemon left behind" gone "$d"
{ rct b-mps2vfio vfio.gpu.nvidia.com 1 "device.attributes['resource.kubernetes.io'].pciBusID == '$p'"
  pod b-mps2vfio b-mps2vfio 1 "$BASE_IMAGE" "$SLEEP_CMD"; } | apply
check "VFIO bind succeeds on a GPU that was just in MPS" ready b-mps2vfio 600
check "$p bound to vfio" grep -q vfio <<<"$(pci_driver "$p")"
cleanup
```

For the VM variant, run the KubeVirt VM script from the
[`PassthroughSupport` scripts](#passthroughsupport-scripts) while `b-mps` runs.
For partial Prepare cleanup while an MPS claim runs on another GPU, start
`b-mps`, then follow `vfio-partial-cleanup-itest.md` and check that `b-mps`
stays Running.
