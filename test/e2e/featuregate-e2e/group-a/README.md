# Group A: `DynamicMIG` + `NVMLDeviceHealthCheck` + `FabricManagerPartitioning`

Group A covers dynamic MIG and health checking on NVSwitch systems with Fabric
Manager partitioning. All three gates are on together for every test in this
folder. See the [root README](../README.md) for why the Beta gates are split into
groups.

## Feature gates

| Gate | Setting | Per-gate test plan |
|---|---|---|
| `DynamicMIG` | On | [`DynamicMIG`](#type-of-testing-dynamicmig) in this README |
| `NVMLDeviceHealthCheck` | On | [`NVMLDeviceHealthCheck`](../group-c/README.md#type-of-testing-nvmldevicehealthcheck) in the group C README |
| `FabricManagerPartitioning` | On | [`FabricManagerPartitioning`](#type-of-testing-fabricmanagerpartitioning) in this README (full-GPU cases). The VFIO and KubeVirt cases are in [group B](../group-b/README.md). |
| `PassthroughSupport` | Off | Mutually exclusive with `DynamicMIG` |
| `MPSSupport` | Off | Mutually exclusive with `DynamicMIG` |
| `DeviceMetadata` | Off | Requires `PassthroughSupport` |

Helm values for the DRA driver:

```yaml
featureGates:
  DynamicMIG: true
  NVMLDeviceHealthCheck: true
  FabricManagerPartitioning: true
  PassthroughSupport: false
  MPSSupport: false
```

`fm-partitioning-test.sh enable-gates` applies these values with `helm upgrade`.

> [!NOTE]
> `mig.md` and `gpu-health-checking.md` state that `DynamicMIG` and
> `NVMLDeviceHealthCheck` are mutually exclusive. The code and the unit test
> `DynamicMIG enabled with NVMLDeviceHealthCheck` allow the combination. Group A
> depends on the code being correct. Fix the docs as part of the Beta work.

## Kubernetes cluster

### GPU nodes

| Node | Required | Used for |
|---|---|---|
| HGX B200 or HGX H200 (Hopper or later, NVSwitch) | Yes | All group A cases: MIG mode toggle, Fabric Manager partitions, health checking |
| A100 (Ampere) | For the `DynamicMIG` Ampere cases | MIG without mode toggle (`tests-gpu-dynmig-no-mig-mode-toggle`), and `FabricManagerPartitioning` auto-disable on pre-Hopper GPUs |
| vGPU host (vGPU host kernel module loaded) | For the auto-disable case | `FabricManagerPartitioning` auto-disable |
| PCIe GPU node without NVSwitch | For the auto-disable case | `FabricManagerPartitioning` auto-disable |

Set `NODE` to the HGX node, and `FM_OFF_NODES` to the A100, vGPU host, and PCIe
node names for the auto-disable cases.

Node state before the tests:

- No MIG devices on the GPUs. `DynamicMIG` creates MIG devices at Prepare and
  destroys MIG devices it didn't create at startup.
- No IOMMU or KubeVirt requirement.

### GPU Operator and Fabric Manager

- Latest GPU Operator with a GPUCluster CR, with the driver container managed by
  an NVIDIADriver CR (or the ClusterPolicy when there is no NVIDIADriver CR).
  Also run with a pre-installed driver on the host, and set `HOST_SH` (for the
  README snippets) or `FM_RESTART_CMD` (for `test-fm-restart`) to reach the host.
- Fabric Manager running in the driver container with `FABRIC_MODE=1`, set
  through `NVFM_CONFIG_FABRIC_MODE=1` on the driver CR. `fm-partitioning-test.sh
  fm-mode 1` sets it and waits for the driver to restart.
- `fmpm` is available in the driver container, and the Fabric Manager socket is
  at `/run/nvidia-fabricmanager/socket`.

### Kubernetes

- v1.34 or v1.35 with `DRAPartitionableDevices` (for `DynamicMIG`) and
  `DRADeviceTaints` (for `NVMLDeviceHealthCheck`) enabled on the
  kube-apiserver, kube-scheduler, and kube-controller-manager. On v1.36 and
  later, use the defaults.
- The health check scheduling cases use `DeviceTaintRule`, which needs the
  `DRADeviceTaintRules` Kubernetes feature gate and the `resource.k8s.io/v1beta2`
  API.
- The DRA driver installed as `dra-driver-nvidia-gpu` in the
  `dra-driver-nvidia-gpu` namespace, as part of the GPUCluster CR and with the
  standalone Helm chart.

### Images and access

- Pull access to `nvcr.io` through the `ngc-secret` pull secret for the
  `nvbandwidth` and CUDA sample images. `fm-partitioning-test.sh` copies the
  secret from `PULL_SECRET_SRC_NS` into its test namespace.
- `fm-partitioning-test.sh` defaults `KUBECONFIG` to `~/.kube/nvl-156`. Export
  `KUBECONFIG` to use another cluster.

## Scripts

| Script | What it tests |
|---|---|
| [`fm-partitioning-test.sh`](fm-partitioning-test.sh) | Full-GPU `FabricManagerPartitioning` cases, with the group A gates on. See [`fm-partitioning-test.sh`](#fm-partitioning-testsh) below. |

The other cases in this README are snippets that use the shared helpers in
[Running the scripts](../README.md#running-the-scripts) in the root README.

## Type of testing: `FabricManagerPartitioning`

Source: [FabricManagerPartitioning test plan](https://docs.google.com/document/d/1qJxAVvyAiKYJIrRCS-olddlNP07eUZnlkQZJcfIgxQw/edit?tab=t.0#heading=h.hxp7wofcotla).
The existing cases from that document are listed first. Cases added for Beta are
marked **(new)**.

### Setup (from the existing plan)

1. Use the latest GPU Operator with a GPUCluster CR:
   - With an NVIDIADriver CR for the driver container.
   - With a pre-installed driver on the host.
2. Use two hardware types: HGX B200 (NVL5+) and HGX H200 (NVSwitch).
3. Install the DRA driver as part of the GPUCluster CR, and separately with the
   standalone Helm chart.
4. Install KubeVirt and the CDI operator. Enable the `Root` and `GPUsWithDRA`
   KubeVirt feature gates.
5. Run VFIO workloads as a Fedora VM with a `VfioDeviceConfig` claim (iommu
   `backendPolicy: LegacyOnly`, `enableAPIDevice: true`) and a `matchAttribute`
   constraint on `gpu.nvidia.com/partition2`. Inside the VM, install the NVIDIA
   driver, Docker, and the NVIDIA Container Toolkit, then run `nvbandwidth`.
6. Run GPU workloads as an `nvbandwidth` pod with a `gpu-claim-2` or
   `gpu-claim-4` ResourceClaimTemplate that uses `matchAttribute` on
   `gpu.nvidia.com/partition2` or `gpu.nvidia.com/partition4`. After the pod is
   running:

   ```bash
   kubectl exec gpu-pod -- nvidia-smi -L
   kubectl exec gpu-pod -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm
   ```

Expected results:

- GPUs in the same partition: `nvbandwidth` prints a full peer-bandwidth
  matrix.
- GPUs in different partitions: `nvbandwidth` fails with
  `CUDA_ERROR_CONTAINED` (invalid access of peer GPU memory over NVLink).

### Startup and validation

- [ ] **(new)** Plugin starts with `FabricManagerPartitioning` on HGX B200 and
  H200 with Fabric Manager running in `FABRIC_MODE=1`.
- [ ] **(new)** Plugin fails with a clear error when `--host-root` (`HOST_ROOT`)
  is not set.
- [ ] **(new)** Plugin fails with a clear error when `libnvfm.so` is missing or
  Fabric Manager can't be opened.
- [ ] **(new)** Gate is disabled locally, with a log message, on pre-Hopper GPUs
  (A100).
- [ ] **(new)** Gate is disabled locally, with a log message, when the vGPU host
  kernel module is loaded.
- [ ] **(new)** `ResourceSlice` publishes `gpu.nvidia.com/partitionN` attributes
  that match `fmGetSupportedFabricPartitions`, for full-GPU devices and for MIG
  devices (MIG devices inherit the parent GPU's partition attributes).
- [ ] **(new)** Compute-domain kubelet plugin on a single-node NVLink system
  ignores incomplete NVLink registration while partitions are inactive, and
  doesn't report a false clique failure.

### Functional (from the existing plan, no reset)

- [ ] Switch from `FABRIC_MODE=0` to `1`:
  - Check the Fabric Manager configuration under `/run/nvidia/driver/usr/share*`
    to confirm `FABRIC_MODE` is set and the fabric-manager service is running.
  - Run `fmGetSupportedFabricPartitions`.
  - Validate with a VFIO workload.
  - Validate with a GPU workload.
- [ ] Revert to `FABRIC_MODE=0`:
  - Validate that a single-GPU workload runs.
  - Validate connectivity in a multi-GPU workload.
- [ ] Check whether GPU resets are needed when switching partitions:
  - Activate a 1-GPU partition with GPU-A.
  - Deactivate the partition.
  - Run `fmGetSupportedFabricPartitions`.
  - Activate a 2-GPU partition with the same GPU-A.
  - Validate connectivity in the workload.
  - Deactivate the partition.
  - Run `fmGetSupportedFabricPartitions`.
- [ ] Check whether GPU resets are needed to list partitions after deactivating
  an 8-GPU partition:
  - Activate partition ID 1 (8 GPUs).
  - Deactivate partition ID 1.
  - Run `fmGetSupportedFabricPartitions`.

### Negative

- [ ] **(new)** A claim whose allocated GPU set doesn't exactly match a
  partition (for example, 2 GPUs without a `matchAttribute` constraint that land
  in different partitions) fails Prepare with a clear error, and no partition is
  left active.
- [ ] **(new)** Two claims whose partitions overlap: the second claim fails
  Prepare cleanly and the first claim's partition is unaffected.

### Isolation and correctness

- [ ] **(new)** Cross-partition peer access fails with `CUDA_ERROR_CONTAINED`.
- [ ] **(new)** Same-partition peer bandwidth matches the expected NVLink
  bandwidth for the platform.

### Lifecycle and robustness (from the existing plan)

- [ ] Driver upgrade or driver pod deletion (by editing an env var in the driver
  container):
  - All management pods are evicted or disabled.
  - The DRA driver pod is evicted or disabled.
  - Running workload pods are drained.
  - After the driver container restart completes, workload pods run
    successfully.
- [ ] Node reboot with active partitions and running workloads: all pods come up
  in order and workloads run again.
- [ ] Fabric Manager disruptions:
  - With a pre-installed driver, restart Fabric Manager while workloads run.
    Running workloads are not disrupted.
  - After the restart, workloads can be launched again and partition
    activations are intact.
- [ ] **(new)** GPU kubelet plugin restart with active partitions: partitions
  stay active, and the checkpoint and Fabric Manager state are reconciled.
- [ ] **(new)** Force-delete a pod with an active partition: the partition is
  deactivated on Unprepare.
- [ ] **(new)** Partial Prepare failure on the second GPU of a multi-GPU VFIO
  claim, after the partition is activated: the partition is deactivated on
  rollback (see `vfio-partial-cleanup-itest.md`).

### Upgrade and downgrade

- [ ] **(new)** Upgrade from v0.5.x (gate off) to v0.6.0 (gate on by default)
  with running full-GPU and VFIO workloads.
- [ ] **(new)** Downgrade from v0.6.0 to v0.5.x with active partitions: confirm
  what happens to active partitions and document any manual steps.

### `FabricManagerPartitioning` scripts

#### `fm-partitioning-test.sh`

`fm-partitioning-test.sh` runs the full-GPU cases. It doesn't use
`fg-common.sh`. Run it from the root of the `k8s-dra-driver-gpu` checkout,
because `DRA_CHART` and `DRA_VALUES` default to paths in that checkout.

```bash
cd "$DRA_REPO"
export KUBECONFIG=~/.kube/nvl-156 NODE=<gpu-node>
T=/path/to/k8s-dra-driver-gpu-tests/group-a/fm-partitioning-test.sh

$T enable-gates          # helm upgrade with the group A gates on
$T -y fm-mode 1          # set NVFM_CONFIG_FABRIC_MODE=1 and wait for the driver
$T all                   # preflight, then every non-disruptive workload test
$T -y test-mode-revert   # FABRIC_MODE=0 workloads, then back to 1
$T -y test-driver-restart
FM_RESTART_CMD="ssh $NODE sudo systemctl restart nvidia-fabricmanager" $T -y test-fm-restart
# reboot the node manually, then:
$T verify-after-reboot
$T cleanup
```

`preflight` expects all three group A gates (`DynamicMIG`,
`NVMLDeviceHealthCheck`, `FabricManagerPartitioning`) to be on. Results go to
`$OUT_DIR` (`run.log`, `summary.txt`, and per-pod `nvidia-smi`, `nvbandwidth`,
and `describe` output). The script exits with 1 if any check fails.

| Test plan case | Command |
|---|---|
| Plugin starts with `FABRIC_MODE=1`, and the `ResourceSlice` publishes partition attributes | `preflight`, `list-partitions` |
| Switch from `FABRIC_MODE=0` to `1` | `fm-mode 1`, then `preflight` and `test-all-sizes` |
| Revert to `FABRIC_MODE=0` | `test-mode-revert` |
| GPU reset when switching partitions | `test-partition-switch` |
| List partitions after deactivating an 8-GPU partition | `test-largest` |
| Cross-partition claim fails Prepare, no partition left active | `test-cross-partition` |
| Same-partition peer bandwidth | `test-partition <size>`, `test-all-sizes` |
| Driver upgrade or driver pod deletion | `test-driver-restart` |
| Node reboot | Reboot, then `verify-after-reboot` |
| Fabric Manager restart (pre-installed driver) | `test-fm-restart` with `FM_RESTART_CMD` |
| Plugin restart with active partitions | `test-plugin-restart` |

| Variable | Default | Purpose |
|---|---|---|
| `KUBECONFIG` | `~/.kube/nvl-156` | Cluster under test |
| `NODE` | First node with `gpu.nvidia.com` slices | Node under test |
| `DRA_NS`, `DRA_RELEASE` | `dra-driver-nvidia-gpu` | DRA driver namespace and Helm release |
| `DRA_CHART`, `DRA_VALUES` | `./deployments/helm/dra-driver-nvidia-gpu`, `./helm-values.yaml` | Chart and values for `enable-gates` |
| `NVIDIADRIVER`, `CLUSTERPOLICY` | `default`, `cluster-policy` | GPU Operator object that sets the driver env |
| `FM_SOCKET`, `FMPM_CMD` | `/run/nvidia-fabricmanager/socket`, `fmpm -l ...` | Partition listing in the driver container |
| `FM_RESTART_CMD` | Empty (test skipped) | Command that restarts Fabric Manager |
| `TEST_NS`, `PULL_SECRET`, `NVBW_IMAGE` | `fm-test`, `ngc-secret`, `nvbandwidth:1.8.0` | Workload namespace and image |
| `POD_TIMEOUT`, `PREPARE_FAIL_TIMEOUT`, `DRIVER_TIMEOUT` | `300`, `180`, `1800` seconds | Wait limits |
| `OUT_DIR` | `./fm-test-results/<timestamp>` | Logs and evidence |

#### Startup and validation cases not in the runner

```bash
source fg-common.sh
set_gates FabricManagerPartitioning=true

# Missing or wrong host root: the plugin must exit with a clear error.
ds=$(plugin_ds)
kubectl set env -n "$DRA_NS" "$ds" -c gpus HOST_ROOT=/nonexistent
sleep 60
kubectl get pods -n "$DRA_NS" --field-selector "spec.nodeName=$NODE" | grep kubelet-plugin
check "plugin reports the missing host root" \
  grep -q 'host root is not mounted at "/nonexistent"' <(plugin_logs --previous 2>/dev/null; plugin_logs 2>/dev/null)
kubectl set env -n "$DRA_NS" "$ds" -c gpus HOST_ROOT=/host-root
wait_plugin

# Gate disabled locally on pre-Hopper GPUs (A100), vGPU hosts, and nodes without NVSwitch.
fm_node=$NODE
for n in ${FM_OFF_NODES:?set to the A100, vGPU host, and PCIe node names}; do
  NODE=$n
  plugin_logs | grep -m1 'disabling Fabric Manager partitioning' || echo "FAIL: $n: no disable message"
  check "$n: no partition attributes published" test -z "$(devices gpu | jq -r '.partitions[]')"
done
NODE=$fm_node

# Partition attributes match Fabric Manager (compare with list-partitions from the runner).
devices gpu | jq -c '{name, partitions}'
```

#### MIG devices inherit partition attributes (with `DynamicMIG`)

```bash
source fg-common.sh
set_gates FabricManagerPartitioning=true DynamicMIG=true
gpus=$(devices gpu | jq -s 'map({key: .uuid, value: .partitions}) | from_entries')
mismatch=$(devices mig | jq -r --argjson g "$gpus" \
  'select($g[.parent] != null and .partitions != $g[.parent]) | "\(.name): \(.partitions) vs parent \($g[.parent])"')
check "every MIG device has its parent GPU's partition attributes" test -z "$mismatch"
echo "$mismatch"
```

#### Negative and lifecycle cases not in the runner

```bash
source fg-common.sh
set_gates FabricManagerPartitioning=true
p2=$(devices gpu | jq -r '.partitions[] | select(startswith("partition2="))' | sort -u | head -1 | cut -d= -f2)
p4=$(devices gpu | jq -r '.partitions[] | select(startswith("partition4="))' | sort -u | head -1 | cut -d= -f2)

# 2 GPUs with no partition constraint: if they land in different partitions,
# Prepare must fail and leave no partition active.
{ rct fm-noconstraint gpu.nvidia.com 2; pod fm-noconstraint fm-noconstraint; } | apply
ready fm-noconstraint 120 || wait_prepare_failed fm-noconstraint
kubectl exec -n "$TEST_NS" fm-noconstraint -- nvidia-smi -L || true
wl_delete fm-noconstraint
host_sh "fmpm -l --unix-domain-socket /run/nvidia-fabricmanager/socket" | grep -E 'partitionId|isActive'

# Overlapping partitions: hold a size-4 partition, then request a size-2 partition
# that shares GPUs with it. The second claim must not disturb the first.
{ MATCH=gpu.nvidia.com/partition4 rct fm-p4 gpu.nvidia.com 4 "device.attributes['gpu.nvidia.com'].partition4 == $p4"
  pod fm-p4 fm-p4 1 "$NVBW_IMAGE"; } | apply
ready fm-p4
p2in4=$(devices gpu | jq -r --arg p "partition4=$p4" 'select(any(.partitions[]; . == $p)) | .partitions[] | select(startswith("partition2="))' | sort -u | head -1 | cut -d= -f2)
{ MATCH=gpu.nvidia.com/partition2 rct fm-overlap gpu.nvidia.com 2 "device.attributes['gpu.nvidia.com'].partition2 == $p2in4"
  pod fm-overlap fm-overlap; } | apply
still_pending fm-overlap 60 || wait_prepare_failed fm-overlap
events fm-overlap
check "first partition unaffected" kubectl exec -n "$TEST_NS" fm-p4 -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm
wl_delete fm-overlap fm-p4

# Force-delete a pod with an active partition: the partition is deactivated on Unprepare.
{ MATCH=gpu.nvidia.com/partition2 rct fm-force gpu.nvidia.com 2 "device.attributes['gpu.nvidia.com'].partition2 == $p2"
  pod fm-force fm-force; } | apply
ready fm-force
kubectl delete pod -n "$TEST_NS" fm-force --force --grace-period=0
sleep 60
plugin_logs --since=2m | grep -iE 'unprepare|deactivat'
host_sh "fmpm -l --unix-domain-socket /run/nvidia-fabricmanager/socket" | grep -E 'partitionId|isActive'
wl_delete fm-force
```

For the partial Prepare failure on a multi-GPU VFIO claim, follow
`vfio-partial-cleanup-itest.md`. For VFIO workloads and KubeVirt VMs with
partitions, see [`fm-vfio-kubevirt-test.sh`](../group-b/README.md#fm-vfio-kubevirt-testsh)
and the [group B scripts](../group-b/README.md#group-b-scripts).

### Existing automation

- Unit: `fabricmanager_persistence_test.go`, `fabricmanager_identity_test.go`.
- Bats and e2e: none. **Gap:** add a bats suite for partition attributes and
  same-partition vs cross-partition `nvbandwidth`.

---

## Type of testing: `DynamicMIG`

### Startup and validation

- [ ] Plugin starts with `DynamicMIG` on Hopper and later GPUs (MIG mode
  toggle supported) and on Ampere (no MIG mode toggle).
- [ ] On Kubernetes v1.34 and v1.35 without `DRAPartitionableDevices`, the
  failure is clear. Document the expected symptom.
- [ ] `ResourceSlice` publishes one shared counter set per GPU and one device per
  possible MIG profile placement.
- [ ] On Ampere with MIG mode enabled, the full GPU is not published as
  allocatable. On Hopper and later, the full GPU is published.
- [ ] MIG partitions the driver didn't create are destroyed at startup, with a
  log message.

### Functional

- [ ] One pod with one MIG device, for the smallest and largest profiles.
- [ ] One pod with two containers, each with its own MIG device.
- [ ] Several MIG devices from different profiles on one GPU, up to the counter
  limit.
- [ ] MIG device is created at Prepare and destroyed at Unprepare.
- [ ] Full GPU and MIG devices on the same GPU are mutually exclusive through
  counters: a full-GPU claim stays Pending while any MIG device on that GPU is
  allocated, and the other way around.
- [ ] A CUDA workload runs on each MIG profile.

### Negative

- [ ] A claim with MPS config on a MIG device fails with
  `MPS is not yet supported when using featureGates.DynamicMIG=true`.
- [ ] `strategy: TimeSlicing` in a `MigDeviceConfig` is accepted and has no
  effect. Confirm the docs describe this.
- [ ] Requests that exceed the GPU's counters stay Pending, and the scheduler
  reports why.

### Isolation and correctness

- [ ] Each container sees only its own MIG UUID in `nvidia-smi -L`.
- [ ] Memory and SM limits of each profile are enforced.

### Lifecycle and robustness

- [ ] Plugin restart with prepared MIG devices: devices are preserved and the
  checkpoint is reconciled.
- [ ] Node reboot: stale checkpoint state is invalidated (boot ID), MIG devices
  are recreated for pods that come back, and orphaned devices are removed.
- [ ] Force-delete a pod: its MIG device is destroyed.
- [ ] Prepare retried after a failure partway through MIG creation: no leaked MIG
  devices.
- [ ] MIG mode toggle on Hopper and later: GPU moves between full-GPU and MIG use
  without a node reboot.

### Upgrade and downgrade

- [ ] Upgrade from v0.5.x with static MIG partitions to v0.6.0 with `DynamicMIG`
  on by default: confirm that the static partitions are destroyed, and how
  running static-MIG workloads behave. This is a default behavior change and
  must be in the release notes.
- [ ] Downgrade from v0.6.0 to v0.5.x with dynamic MIG devices in use.
- [ ] Checkpoint compatibility between v0.5.x and v0.6.0 in both directions.

### Scale and stress

- [ ] Rapid create and delete of MIG claims across all GPUs on a node: no leaked
  MIG devices or counters.

### `DynamicMIG` scripts

#### Bats suite

```bash
cd "$DRA_REPO"
TEST_CHART_LOCAL=1 make -f tests/bats/Makefile tests-gpu-dynmig                      # Hopper and later
TEST_CHART_LOCAL=1 make -f tests/bats/Makefile tests-gpu-dynmig-no-mig-mode-toggle   # Ampere
```

#### Startup and validation

```bash
source fg-common.sh
set_gates DynamicMIG=true

# Expect one counter set per GPU. On Hopper and later, gpus equals the GPU count.
# On Ampere with MIG mode on, gpus is 0.
kubectl get resourceslices -o json | jq --arg node "$NODE" '
  [.items[] | select(.spec.driver == "gpu.nvidia.com" and .spec.nodeName == $node)]
  | {counterSets: ([.[].spec.sharedCounters[]?] | length),
     gpus: ([.[].spec.devices[]? | select(.attributes.type.string == "gpu")] | length),
     migs: ([.[].spec.devices[]? | select(.attributes.type.string == "mig")] | length)}'
devices mig | jq -r '.profile' | sort | uniq -c        # placements per profile
host_sh "nvidia-smi --query-gpu=index,name,mig.mode.current --format=csv"
check "no MIG devices exist before any claim" test "$(host_sh 'nvidia-smi -L' | grep -c 'MIG-')" -eq 0
plugin_logs | grep -i mig | grep -iE 'destroy|delete|unknown' | head   # MIG devices the driver didn't create
```

For Kubernetes v1.34 and v1.35 without `DRAPartitionableDevices`, run the same
script and record the plugin log and `ResourceSlice` state as the expected
symptom.

#### Functional, isolation, and negative

```bash
source fg-common.sh

# A CUDA workload on every MIG profile. Each MIG device is created at Prepare and
# destroyed at Unprepare.
for p in $(devices mig | jq -r '.profile' | sort -u); do
  n=mig-$(tr '.+' '--' <<<"$p")
  { rct "$n" mig.nvidia.com 1 "device.attributes['gpu.nvidia.com'].profile == '$p'"
    pod "$n" "$n" 1 "$CUDA_IMAGE" "nvidia-smi -L; /cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
  if ready "$n"; then
    out=$(kubectl logs -n "$TEST_NS" "$n")
    check "$p: container sees exactly one MIG device" test "$(grep -c 'UUID: MIG-' <<<"$out")" -eq 1
    check "$p: vectorAdd passes" grep -q 'Test PASSED' <<<"$out"
    check "$p: MIG mode is on while the claim is prepared" grep -q Enabled <(host_sh "nvidia-smi --query-gpu=mig.mode.current --format=csv,noheader")
    kubectl exec -n "$TEST_NS" "$n" -- nvidia-smi   # review: memory and SMs match the profile
  else
    echo "FAIL: $p: pod not Ready"; events "$n"
  fi
  wl_delete "$n"
  check "$p: MIG device destroyed at Unprepare" test "$(host_sh 'nvidia-smi -L' | grep -c 'MIG-')" -eq 0
done

# Two containers in one pod, each with its own MIG device.
kubectl apply -n "$TEST_NS" -f - <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata: {name: mig-2ctr, labels: {app: fg-test}}
spec:
  spec:
    devices:
      requests:
      - {name: mig0, exactly: {deviceClassName: mig.nvidia.com}}
      - {name: mig1, exactly: {deviceClassName: mig.nvidia.com}}
---
apiVersion: v1
kind: Pod
metadata: {name: mig-2ctr, labels: {app: fg-test}}
spec:
  restartPolicy: Never
  nodeSelector: {kubernetes.io/hostname: $NODE}
  tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
  resourceClaims: [{name: migs, resourceClaimTemplateName: mig-2ctr}]
  containers:
  - {name: ctr0, image: $BASE_IMAGE, command: [bash, -c, "nvidia-smi -L; $SLEEP_CMD"], resources: {claims: [{name: migs, request: mig0}]}}
  - {name: ctr1, image: $BASE_IMAGE, command: [bash, -c, "nvidia-smi -L; $SLEEP_CMD"], resources: {claims: [{name: migs, request: mig1}]}}
EOF
ready mig-2ctr
u0=$(kubectl logs -n "$TEST_NS" mig-2ctr -c ctr0 | grep -o 'MIG-[0-9a-f-]*')
u1=$(kubectl logs -n "$TEST_NS" mig-2ctr -c ctr1 | grep -o 'MIG-[0-9a-f-]*')
check "each container sees one MIG device" test "$(wc -w <<<"$u0 $u1")" -eq 2
check "the containers see different MIG devices" test "$u0" != "$u1"
wl_delete mig-2ctr

# Fill one GPU with its most common profile, up to the counter limit.
parent=$(devices mig | jq -r '.parent' | head -1)
read -r count small < <(devices mig | jq -r --arg p "$parent" 'select(.parent == $p) | .profile' | sort | uniq -c | sort -rn | head -1)
{ MATCH=gpu.nvidia.com/parentUUID rct mig-fill mig.nvidia.com "$count" \
    "device.attributes['gpu.nvidia.com'].parentUUID == '$parent' && device.attributes['gpu.nvidia.com'].profile == '$small'"
  pod mig-fill mig-fill; } | apply
check "$count x $small allocated on one GPU" ready mig-fill
check "pod sees $count MIG devices" test "$(kubectl logs -n "$TEST_NS" mig-fill | grep -c 'UUID: MIG-')" -eq "$count"

# One more MIG device on the same GPU exceeds the counters.
{ rct mig-over mig.nvidia.com 1 "device.attributes['gpu.nvidia.com'].parentUUID == '$parent'"; pod mig-over mig-over; } | apply
check "extra MIG claim stays Pending" still_pending mig-over
events mig-over                                         # scheduler reason
wl_delete mig-over

# Full GPU and MIG devices on the same GPU are exclusive (Hopper and later).
{ rct mig-full gpu.nvidia.com 1 "device.attributes['gpu.nvidia.com'].uuid == '$parent'"; pod mig-full mig-full; } | apply
check "full-GPU claim stays Pending while MIG devices are allocated" still_pending mig-full
wl_delete mig-fill
check "full-GPU claim is allocated after the MIG claim is released" ready mig-full
{ rct mig-after mig.nvidia.com 1 "device.attributes['gpu.nvidia.com'].parentUUID == '$parent'"; pod mig-after mig-after; } | apply
check "MIG claim stays Pending while the full GPU is allocated" still_pending mig-after
wl_delete mig-full mig-after

# MPS on a MIG device: expect a webhook rejection (MPSSupport is off) or the Prepare
# error "MPS is not yet supported when using featureGates.DynamicMIG=true".
mps='apiVersion: resource.nvidia.com/v1beta1
kind: MigDeviceConfig
sharing:
  strategy: MPS'
{ rct mig-mps mig.nvidia.com 1 "" "$mps"; pod mig-mps mig-mps; } | apply || true
wait_prepare_failed mig-mps 60 || true
wl_delete mig-mps

# TimeSlicing on a MIG device is accepted and has no effect.
ts='apiVersion: resource.nvidia.com/v1beta1
kind: MigDeviceConfig
sharing:
  strategy: TimeSlicing'
{ rct mig-ts mig.nvidia.com 1 "" "$ts"; pod mig-ts mig-ts; } | apply
check "TimeSlicing config on a MIG device is accepted" ready mig-ts
wl_delete mig-ts
```

#### Lifecycle and robustness

```bash
source fg-common.sh
{ rct mig-life mig.nvidia.com 1; pod mig-life mig-life; } | apply
ready mig-life
before=$(kubectl logs -n "$TEST_NS" mig-life | grep -o 'MIG-[0-9a-f-]*')

# Plugin restart: the MIG device and the workload survive.
restart_plugin
check "workload still Running after plugin restart" test "$(phase mig-life)" = Running
check "same MIG device after plugin restart" grep -q "$before" <(kubectl exec -n "$TEST_NS" mig-life -- nvidia-smi -L)
check "MIG device still exists on the host" grep -q "$before" <(host_sh 'nvidia-smi -L')

# Force-delete: the MIG device is destroyed.
kubectl delete pod -n "$TEST_NS" mig-life --force --grace-period=0
sleep 60
check "MIG device destroyed after force-delete" test "$(host_sh 'nvidia-smi -L' | grep -c "$before")" -eq 0
check "MIG mode toggled back off (Hopper and later)" \
  test "$(host_sh 'nvidia-smi --query-gpu=mig.mode.current --format=csv,noheader' | grep -c Enabled)" -eq 0
wl_delete mig-life

# Node reboot: start a MIG workload as a Deployment so it comes back, reboot the
# node, then rerun the startup checks and confirm no orphaned MIG devices.
plugin_logs | grep -iE 'boot ?id|checkpoint' | tail

# Scale: repeated create and delete of one smallest-profile claim per GPU.
gpus=$(devices mig | jq -r '.parent' | sort -u | wc -l)
for i in $(seq 1 "${ITERATIONS:-20}"); do
  { rct mig-churn mig.nvidia.com "$gpus" "device.attributes['gpu.nvidia.com'].profile.startsWith('1g.')"
    pod mig-churn mig-churn; } | apply >/dev/null
  ready mig-churn 180 || { echo "FAIL: iteration $i"; events mig-churn; }
  wl_delete mig-churn >/dev/null
done
check "no leaked MIG devices after churn" test "$(host_sh 'nvidia-smi -L' | grep -c 'MIG-')" -eq 0
check "no leaked allocations" test -z "$(kubectl get resourceclaims -n "$TEST_NS" -o name)"
```

### Existing automation

- Bats: `test_gpu_dynmig.bats`, `test_gpu_updowngrade.bats` (DynMIG upgrade).
- Unit: `mig_test.go`, `partitions_test.go`, `nvlib_mig_uuid_test.go`.

---

## Group A combined tests

These cases test the three group A gates together.

Hardware: HGX B200 and H200 (Hopper and later, MIG mode toggle, NVSwitch).

### Startup and validation

- [ ] Plugin starts with all three gates on.
- [ ] `ResourceSlice` has MIG devices with counters, partition attributes on
  full-GPU and MIG devices, and no unexpected `unmonitored` taints.

### Interoperability

- [ ] Full-GPU partition claim (`matchAttribute` on `gpu.nvidia.com/partition2`)
  and MIG claims on other GPUs run on the same node at the same time.
- [ ] A full-GPU partition claim that includes a GPU with an allocated MIG device
  stays Pending (counters), and is allocated after the MIG claim is released.
- [ ] MIG claims don't activate Fabric Manager partitions. Confirm and document
  the behavior, since MIG devices carry their parent GPU's partition attributes.
- [ ] MIG mode toggle on a GPU that was just in an active partition works without
  a reset beyond what Fabric Manager requires.

### Health checking with MIG and partitions

- [ ] XID on a GPU with MIG devices taints the affected MIG device entries, using
  the parent GPU's recovery action.
- [ ] XID on a GPU in an active partition taints the full-GPU device entry.
- [ ] Partition activation and deactivation, and MIG create and destroy, don't
  produce spurious taints.
- [ ] Tainted GPU with `NoSchedule` is excluded from new partition claims and MIG
  claims.

### Lifecycle and robustness

- [ ] Plugin restart with MIG devices prepared, a partition active, and a taint
  present.
- [ ] Node reboot with all three in use.
- [ ] Driver container restart through the GPU Operator.

### Upgrade and downgrade

- [ ] Upgrade from v0.5.x (all off) to v0.6.0 (all on) with running full-GPU
  workloads.

### Group A scripts

Source `fg-common.sh`, then define `taints` and `watch_health` from the
[health check helpers](../group-c/README.md#health-check-helpers) and `taint_rule` from
[scheduling behavior with `DeviceTaintRule`](../group-c/README.md#scheduling-behavior-with-devicetaintrule)
in the group C README. `T` is the path to
`fm-partitioning-test.sh`.

```bash
source fg-common.sh
set_gates DynamicMIG=true NVMLDeviceHealthCheck=true FabricManagerPartitioning=true
fmpm() { host_sh "fmpm -l --unix-domain-socket /run/nvidia-fabricmanager/socket" | grep -E 'partitionId|isActive'; }
part_uuids() { devices gpu | jq -r --arg p "partition$1=$2" 'select(any(.partitions[]; . == $p)) | .uuid'; }
part_of()    { devices gpu | jq -r --arg u "$1" --arg s "partition$2=" 'select(.uuid == $u) | .partitions[] | select(startswith($s))' | cut -d= -f2; }
part_claim() { MATCH=gpu.nvidia.com/partition$2 rct "$1" gpu.nvidia.com "$2" "device.attributes['gpu.nvidia.com'].partition$2 == $3"; pod "$1" "$1" 1 "$NVBW_IMAGE"; }

# Startup and validation
(cd "$DRA_REPO" && NODE=$NODE "$T" preflight)   # all three gates, Fabric Manager, partition attributes
check "MIG devices published" test "$(devices mig | wc -l)" -gt 0
check "no unexpected taints" test -z "$(taints gpu | grep -v unmonitored; taints mig | grep -v unmonitored)"

p2=$(devices gpu | jq -r '.partitions[] | select(startswith("partition2="))' | sort -u | head -1 | cut -d= -f2)
in_part=$(part_uuids 2 "$p2" | head -1)
other=$(devices gpu | jq -r --arg p "partition2=$p2" 'select(any(.partitions[]; . == $p) | not) | .uuid' | head -1)

# A partition claim and MIG claims on other GPUs run at the same time.
part_claim a-part 2 "$p2" | apply
ready a-part
fmpm > fmpm-before-mig.txt
{ rct a-mig mig.nvidia.com 1 "device.attributes['gpu.nvidia.com'].parentUUID == '$other'"; pod a-mig a-mig; } | apply
check "MIG claim runs next to the partition claim" ready a-mig
check "peer copy inside the partition" kubectl exec -n "$TEST_NS" a-part -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm
check "MIG claim activates no Fabric Manager partition" diff fmpm-before-mig.txt <(fmpm)
wl_delete a-part

# A partition claim that includes a GPU with an allocated MIG device stays Pending.
part_claim a-blocked 2 "$(part_of "$other" 2)" | apply
check "partition claim Pending while a member GPU has a MIG device" still_pending a-blocked
wl_delete a-mig
check "partition claim allocated after the MIG claim is released" ready a-blocked
wl_delete a-blocked

# MIG on a GPU that was just in an active partition.
{ rct a-mig2 mig.nvidia.com 1 "device.attributes['gpu.nvidia.com'].parentUUID == '$in_part'"; pod a-mig2 a-mig2; } | apply
check "MIG device on a GPU just released from a partition" ready a-mig2
wl_delete a-mig2
check "no taints from partition and MIG churn" test -z "$(taints gpu | grep -v unmonitored; taints mig | grep -v unmonitored)"

# A NoSchedule taint on a partition member keeps partition claims off that GPU.
dev=$(devices gpu | jq -r --arg u "$in_part" 'select(.uuid == $u) | .name')
pool=$(devices gpu | jq -r '.pool' | head -1)
taint_rule fg-a-noschedule NoSchedule
part_claim a-tainted 2 "$p2" | apply
check "partition claim excluded from a tainted GPU" still_pending a-tainted
wl_delete a-tainted

# Plugin restart with a MIG device prepared, a partition active, and a taint present.
part_claim a-life-p 2 "$(part_of "$other" 2)" | apply
{ rct a-life-m mig.nvidia.com 1 "device.attributes['gpu.nvidia.com'].parentUUID == '$in_part'"; pod a-life-m a-life-m; } | apply
ready a-life-p && ready a-life-m
restart_plugin
check "partition workload Running after restart" test "$(phase a-life-p)" = Running
check "MIG workload Running after restart" test "$(phase a-life-m)" = Running
check "peer copy after restart" kubectl exec -n "$TEST_NS" a-life-p -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm
taints gpu; taints mig
kubectl delete devicetaintrule fg-a-noschedule
cleanup
```

XID injection for the health checking cases is TBD. When it's available, run
`watch_health`, inject an XID on a GPU with MIG devices, and check that the MIG
device entries are tainted with the parent GPU's recovery action. Then inject on
a GPU in an active partition and check the full-GPU entry.

For the driver container restart, run `$T -y test-driver-restart`. For node
reboot, reboot with the lifecycle workloads above running, then run
`$T verify-after-reboot` and the startup checks. For upgrade, use
[Upgrade and downgrade (all gates)](../README.md#upgrade-and-downgrade-all-gates) with
`GATES=(DynamicMIG=true NVMLDeviceHealthCheck=true FabricManagerPartitioning=true)`.
