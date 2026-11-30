# Group C: `MPSSupport` + `NVMLDeviceHealthCheck` + `FabricManagerPartitioning`

Group C covers MPS and health checking, on NVSwitch systems with Fabric Manager
partitioning and on PCIe systems where partitioning is inactive. See the
[root README](../README.md) for why the Beta gates are split into groups.

## Feature gates

| Gate | Setting | Per-gate test plan |
|---|---|---|
| `MPSSupport` | On | [`MPSSupport`](#type-of-testing-mpssupport) in this README |
| `NVMLDeviceHealthCheck` | On | [`NVMLDeviceHealthCheck`](#type-of-testing-nvmldevicehealthcheck) in this README |
| `FabricManagerPartitioning` | On | [`FabricManagerPartitioning`](../group-a/README.md#type-of-testing-fabricmanagerpartitioning) in the group A README. In this folder, the full-GPU cases run with [`fm-partitioning-test.sh`](#fm-partitioning-testsh). |
| `DynamicMIG` | Off | Mutually exclusive with `MPSSupport` |
| `PassthroughSupport` | Off | Mutually exclusive with `NVMLDeviceHealthCheck` |
| `DeviceMetadata` | Off | Requires `PassthroughSupport` |

Helm values for the DRA driver:

```yaml
featureGates:
  MPSSupport: true
  NVMLDeviceHealthCheck: true
  FabricManagerPartitioning: true
  DynamicMIG: false
  PassthroughSupport: false
```

## Kubernetes cluster

### GPU nodes

| Node | Required | Used for |
|---|---|---|
| HGX B200 or HGX H200 (NVSwitch) | Yes | MPS with Fabric Manager partitions, health checking |
| PCIe GPU node without NVSwitch (for example, L40S) | Yes | Fabric Manager partitioning inactive, MPS and health checking still work. Set `PCIE_NODE`. |
| Pre-Volta GPU node | For one negative case | `multiUser: true` fails Prepare. Set `PREVOLTA_NODE`. |
| Kind cluster with mock NVML | For the mock-NVML cases | Startup and taint publishing with emulated GPUs (`hack/ci/mock-nvml/e2e-test.sh` in the DRA repo) |

Node state before the tests:

- For the MPS on static MIG cases, create static MIG devices with mig-parted
  first. `DynamicMIG` is off in this group, so the driver doesn't manage MIG.
  The cases are skipped when there are no MIG devices.
- XID fault injection on real hardware is TBD. Until it's available, the health
  checking cases use `DeviceTaintRule` or record the expected symptom.

### GPU Operator and Fabric Manager

- Latest GPU Operator with a GPUCluster CR, with the driver container managed by
  an NVIDIADriver CR (or the ClusterPolicy when there is no NVIDIADriver CR).
- On the HGX node, Fabric Manager running in the driver container with
  `FABRIC_MODE=1`, set through `NVFM_CONFIG_FABRIC_MODE=1` on the driver CR.

### Kubernetes

- v1.34 or v1.35 with `DRADeviceTaints` enabled on the kube-apiserver,
  kube-scheduler, and kube-controller-manager. On v1.36 and later, use the
  defaults.
- The health check scheduling cases use `DeviceTaintRule`, which needs the
  `DRADeviceTaintRules` Kubernetes feature gate and the `resource.k8s.io/v1beta2`
  API.
- The DRA driver installed as `dra-driver-nvidia-gpu` in the
  `dra-driver-nvidia-gpu` namespace.
- The DRA driver webhook enabled: set `webhook.enabled: true` and
  `webhook.tls.mode` (`cert-manager` or `secret`) in the Helm values. Both the
  plugin and the webhook must restart for an `MPSSupport` change to take effect.

### Images and access

- Pull access to `nvcr.io` for the `nvbandwidth` and CUDA sample images. For the
  README snippets, set `PULL_SECRET` when the images need a pull secret.
  `fm-partitioning-test.sh` copies the `ngc-secret` pull secret from
  `PULL_SECRET_SRC_NS` into its test namespace.
- `fm-partitioning-test.sh` defaults `KUBECONFIG` to `~/.kube/nvl-156`. Export
  `KUBECONFIG` to use another cluster.
- Optional: `TORCH_IMAGE`, an image with PyTorch, for the MPS pinned-memory
  enforcement case.

## Scripts

| Script | What it tests |
|---|---|
| [`fm-partitioning-test.sh`](fm-partitioning-test.sh) | Full-GPU `FabricManagerPartitioning` cases (`gpu.nvidia.com`). See [`fm-partitioning-test.sh`](#fm-partitioning-testsh) below. |

The other cases in this README are snippets that use the shared helpers in
[Running the scripts](../README.md#running-the-scripts) in the root README.

### `fm-partitioning-test.sh`

`fm-partitioning-test.sh` runs the full-GPU cases of the
[`FabricManagerPartitioning` test plan](../group-a/README.md#type-of-testing-fabricmanagerpartitioning)
with the group C gates on. It's the same script as
[`group-a/fm-partitioning-test.sh`](../group-a/README.md#fm-partitioning-testsh)
and hasn't been adapted to group C yet: `enable-gates` and `preflight` still use
the group A gates.

> [!WARNING]
> - Don't run `enable-gates`. It turns on `DynamicMIG` and turns off
>   `MPSSupport`. Set the group C gates with `helm upgrade` instead, as shown
>   below.
> - With the group C gates on, `preflight` reports `FAIL` for
>   `DynamicMIG=true`. Ignore that check. `test-mode-revert`,
>   `test-driver-restart`, and `verify-after-reboot` also run `preflight`, so
>   they report the same failure and exit with 1.
> - `all` stops when `preflight` fails, so run the workload tests one at a time.

Run it against the HGX node. On the PCIe node, Fabric Manager partitioning is
disabled and no partitions are published, so the partition tests have nothing
to run. Run it from the root of the `k8s-dra-driver-gpu` checkout, because
`DRA_CHART` and `DRA_VALUES` default to paths in that checkout.

```bash
cd "$DRA_REPO"
export KUBECONFIG=~/.kube/nvl-156 NODE=<hgx-node>
T=/path/to/k8s-dra-driver-gpu-tests/group-c/fm-partitioning-test.sh

helm upgrade dra-driver-nvidia-gpu ./deployments/helm/dra-driver-nvidia-gpu \
  -n dra-driver-nvidia-gpu -f ./helm-values.yaml --wait \
  --set featureGates.MPSSupport=true --set featureGates.NVMLDeviceHealthCheck=true \
  --set featureGates.FabricManagerPartitioning=true \
  --set featureGates.DynamicMIG=false --set featureGates.PassthroughSupport=false
$T -y fm-mode 1               # set NVFM_CONFIG_FABRIC_MODE=1 and wait for the driver
$T preflight                  # expect FAIL only for DynamicMIG=true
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
way as in [group A](../group-a/README.md#fm-partitioning-testsh). With
`NVMLDeviceHealthCheck` on, the workload tests record any device taints as
`INFO` lines. Results go to `$OUT_DIR` (`./fm-test-results/<timestamp>` by
default).

## Type of testing: `MPSSupport`

### Startup and validation

- [ ] Plugin and webhook start with `MPSSupport`. Both must restart for the gate
  change to take effect.
- [ ] Webhook rejects MPS config when the gate is off.

### Functional

- [ ] Two containers in one pod share one GPU through MPS.
- [ ] Several pods share one `ResourceClaim` with MPS.
- [ ] Multi-GPU claim with MPS: one control daemon covers all devices in the
  claim.
- [ ] Static MIG device with MPS through `MigDeviceConfig`.
- [ ] `multiUser: true` on Volta or newer GPUs.
- [ ] A `mps-control-daemon-<id>` Deployment is created on the workload's node
  and removed when the claim is released.
- [ ] GPU compute mode is `EXCLUSIVE_PROCESS` while the claim is prepared.
- [ ] Host `nvidia-smi` shows workload processes as type `M+C`.

### Negative

- [ ] MPS claim fails when `ConsumableShares` is enabled with a non-disabled
  mode.
- [ ] `multiUser: true` on pre-Volta GPUs fails Prepare with a clear error.
- [ ] Webhook rejects `defaultActiveThreadPercentage` outside 0–100.
- [ ] `defaultPinnedDeviceMemoryLimit` below 1 MB is rejected. `validate.go`
  doesn't check this, so confirm whether it fails at Prepare and that the error
  is clear.

### Isolation and correctness

- [ ] `defaultActiveThreadPercentage` limits the SM usage of each client.
- [ ] `defaultPinnedDeviceMemoryLimit` and `defaultPerDevicePinnedMemoryLimit`
  are enforced.
- [ ] After an MPS claim is released, the GPU's compute mode is suitable for the
  next claim (for example, time-slicing). Confirm whether the compute mode is
  reset to `DEFAULT`.

### Lifecycle and robustness

- [ ] Plugin restart with a running MPS daemon: daemon and clients keep running.
- [ ] Control daemon pod deleted or evicted: behavior and recovery are
  documented.
- [ ] Node reboot with MPS claims.
- [ ] Force-delete the workload pod: the daemon Deployment is removed.

### Upgrade and downgrade

- [ ] Upgrade from v0.5.x to v0.6.0 with running MPS workloads.

### `MPSSupport` scripts

#### Bats suite

```bash
cd "$DRA_REPO" && TEST_CHART_LOCAL=1 make -f tests/bats/Makefile tests-gpu-single   # includes test_gpu_sharing.bats
```

#### MPS helpers

The webhook is disabled by default. For the webhook cases, set
`webhook.enabled: true` and `webhook.tls.mode` (`cert-manager` or `secret`) in
`$DRA_VALUES`.

```bash
source fg-common.sh
set_gates MPSSupport=true
WEBHOOK=deploy/dra-driver-nvidia-gpu-webhook

# mps_cfg [mpsConfig line ...]: GpuConfig with the MPS strategy.
mps_cfg() {
  printf 'apiVersion: resource.nvidia.com/v1beta1\nkind: GpuConfig\nsharing:\n  strategy: MPS\n  mpsConfig:\n'
  printf '    %s\n' "${@:-defaultActiveThreadPercentage: 50}"
}
# mps_daemon <pod>: the MPS control daemon Deployment for the pod's claim.
mps_daemon() {
  local uid
  uid=$(kubectl get resourceclaim -n "$TEST_NS" "$(claim_of "$1")" -o jsonpath='{.metadata.uid}')
  echo "deploy/mps-control-daemon-$uid"
}
mps_ctl() { kubectl exec -n "$DRA_NS" "$1" -- chroot /driver-root sh -c "echo $2 | nvidia-cuda-mps-control"; }
gone() { ! kubectl get -n "$DRA_NS" "$1" >/dev/null 2>&1; }
compute_mode() { host_sh "nvidia-smi -i $1 --query-gpu=compute_mode --format=csv,noheader"; }
gpu_uuid() { kubectl exec -n "$TEST_NS" "$1" -c "${2:-ctr0}" -- nvidia-smi --query-gpu=uuid --format=csv,noheader; }
```

#### Startup and validation

```bash
check "webhook runs with MPSSupport=true" \
  grep -q 'MPSSupport=true' <(kubectl get -n "$DRA_NS" "$WEBHOOK" -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="FEATURE_GATES")].value}')

# With the gate off, the webhook rejects MPS config.
set_gates
kubectl rollout status -n "$DRA_NS" "$WEBHOOK"
out=$(rct mps-off gpu.nvidia.com 1 "" "$(mps_cfg)" | apply 2>&1 || true)
check "webhook rejects MPS with the gate off" grep -q 'MPSSupport" feature gate is not enabled' <<<"$out"
wl_delete mps-off
set_gates MPSSupport=true
kubectl rollout status -n "$DRA_NS" "$WEBHOOK"
```

#### Functional

```bash
# Two containers in one pod share one GPU through MPS.
{ rct mps-2ctr gpu.nvidia.com 1 "" "$(mps_cfg)"
  pod mps-2ctr mps-2ctr 2 "$CUDA_IMAGE" "while true; do /cuda-samples/vectorAdd >/dev/null; done"; } | apply
ready mps-2ctr
uuid=$(gpu_uuid mps-2ctr ctr0)
check "both containers see the same GPU" test "$uuid" = "$(gpu_uuid mps-2ctr ctr1)"
d=$(mps_daemon mps-2ctr)
check "control daemon Deployment created on $NODE" \
  test "$(kubectl get -n "$DRA_NS" "$d" -o jsonpath='{.spec.template.spec.nodeName}')" = "$NODE"
check "compute mode is EXCLUSIVE_PROCESS" grep -q Exclusive_Process <<<"$(compute_mode "$uuid")"
check "host shows M+C processes" grep -q 'M+C' <(for i in 1 2 3 4 5; do host_sh nvidia-smi; sleep 2; done)
wl_delete mps-2ctr
sleep 30
check "control daemon removed on release" gone "$d"
compute_mode "$uuid"    # record: expected Default after release

# Several pods share one ResourceClaim with MPS.
kubectl apply -n "$TEST_NS" -f - <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata: {name: mps-shared, labels: {app: fg-test}}
spec:
  devices:
    requests: [{name: gpu, exactly: {deviceClassName: gpu.nvidia.com}}]
    config:
    - requests: [gpu]
      opaque:
        driver: gpu.nvidia.com
        parameters: {apiVersion: resource.nvidia.com/v1beta1, kind: GpuConfig, sharing: {strategy: MPS, mpsConfig: {defaultActiveThreadPercentage: 50}}}
EOF
for i in 0 1; do
  pod "mps-shared-$i" unused 1 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD" |
    sed 's/resourceClaimTemplateName: unused/resourceClaimName: mps-shared/' | apply
done
check "pod 0 runs CUDA through the shared claim" ready mps-shared-0
check "pod 1 runs CUDA through the shared claim" ready mps-shared-1
kubectl logs -n "$TEST_NS" mps-shared-1 | grep 'Test PASSED'
kubectl delete pod -n "$TEST_NS" mps-shared-0 mps-shared-1 --wait
kubectl delete resourceclaim -n "$TEST_NS" mps-shared

# Multi-GPU claim: one control daemon covers every GPU in the claim.
{ rct mps-2gpu gpu.nvidia.com 2 "" "$(mps_cfg)"; pod mps-2gpu mps-2gpu 1 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
ready mps-2gpu
d=$(mps_daemon mps-2gpu)
kubectl get -n "$DRA_NS" "$d" -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="CUDA_VISIBLE_DEVICES")].value}{"\n"}'
check "one daemon for the claim" test "$(kubectl get deploy -n "$DRA_NS" -o name | grep -c mps-control-daemon)" -eq 1
wl_delete mps-2gpu

# multiUser on Volta or newer: the daemon starts with -M.
{ rct mps-mu gpu.nvidia.com 1 "" "$(mps_cfg 'multiUser: true')"; pod mps-mu mps-mu 1 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
check "multiUser claim runs CUDA" ready mps-mu
check "daemon starts with -M" \
  grep -q -- '-d -M' <(kubectl get -n "$DRA_NS" "$(mps_daemon mps-mu)" -o jsonpath='{.spec.template.spec.containers[0].args[0]}')
wl_delete mps-mu

# Static MIG device with MPS (DynamicMIG off and MIG partitions created with mig-parted).
if [[ -n "$(devices mig)" ]]; then
  cfg='apiVersion: resource.nvidia.com/v1beta1
kind: MigDeviceConfig
sharing:
  strategy: MPS'
  { rct mps-mig mig.nvidia.com 1 "" "$cfg"; pod mps-mig mps-mig 2 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
  check "MPS on a static MIG device" ready mps-mig
  wl_delete mps-mig
else
  echo "SKIP: no static MIG devices on $NODE"
fi
```

#### Negative

```bash
# Webhook validation of MPS limits.
for v in -1 101; do
  out=$(rct "mps-atp" gpu.nvidia.com 1 "" "$(mps_cfg "defaultActiveThreadPercentage: $v")" | apply 2>&1 || true)
  echo "defaultActiveThreadPercentage=$v: $out"   # expect a rejection for both
  wl_delete mps-atp >/dev/null
done

# defaultPinnedDeviceMemoryLimit below 1 MB: record whether the webhook or Prepare rejects it.
{ rct mps-pin gpu.nvidia.com 1 "" "$(mps_cfg 'defaultPinnedDeviceMemoryLimit: 512Ki')"; pod mps-pin mps-pin; } | apply || true
wait_prepare_failed mps-pin 120 || events mps-pin
wl_delete mps-pin

# MPS with consumable shares enabled fails.
set_gates MPSSupport=true -- --set consumableShares=memory
{ rct mps-cs gpu.nvidia.com 1 "" "$(mps_cfg)"; pod mps-cs mps-cs; } | apply
check "MPS claim fails with consumableShares=memory" wait_prepare_failed mps-cs
wl_delete mps-cs
set_gates MPSSupport=true

# multiUser on a pre-Volta GPU fails Prepare with a clear error.
if [[ -n "${PREVOLTA_NODE:-}" ]]; then
  ( NODE=$PREVOLTA_NODE
    { rct mps-mu-old gpu.nvidia.com 1 "" "$(mps_cfg 'multiUser: true')"; pod mps-mu-old mps-mu-old; } | apply
    check "multiUser on pre-Volta fails Prepare" wait_prepare_failed mps-mu-old
    wl_delete mps-mu-old )
fi
```

#### Isolation and correctness

```bash
{ rct mps-limits gpu.nvidia.com 1 "" "$(mps_cfg 'defaultActiveThreadPercentage: 25' 'defaultPinnedDeviceMemoryLimit: 4Gi')"
  pod mps-limits mps-limits 1 "$CUDA_IMAGE" "$SLEEP_CMD"; } | apply
ready mps-limits
d=$(mps_daemon mps-limits)
check "daemon thread percentage is 25" grep -q '^25' <(mps_ctl "$d" get_default_active_thread_percentage)
mps_ctl "$d" 'get_default_device_pinned_mem_limit 0'   # expect 4G
wl_delete mps-limits

# Enforcement: a client that allocates more than the pinned limit must fail.
if [[ -n "${TORCH_IMAGE:-}" ]]; then
  { rct mps-oom gpu.nvidia.com 1 "" "$(mps_cfg 'defaultPinnedDeviceMemoryLimit: 4Gi')"
    pod mps-oom mps-oom 1 "$TORCH_IMAGE" "python -c 'import torch; torch.empty(6 << 30, dtype=torch.uint8, device=0)'; $SLEEP_CMD"; } | apply
  ready mps-oom
  check "allocation above the pinned limit fails" grep -qi 'out of memory' <(kubectl logs -n "$TEST_NS" mps-oom)
  wl_delete mps-oom
fi
```

#### Lifecycle and robustness

```bash
{ rct mps-life gpu.nvidia.com 1 "" "$(mps_cfg)"; pod mps-life mps-life 1 "$CUDA_IMAGE" "$SLEEP_CMD"; } | apply
ready mps-life
d=$(mps_daemon mps-life)
daemon_pod() { kubectl get pods -n "$DRA_NS" -l "app=${d#deploy/}" -o name; }

old=$(daemon_pod)
restart_plugin
check "daemon pod unchanged after plugin restart" test "$(daemon_pod)" = "$old"
check "client still runs CUDA" kubectl exec -n "$TEST_NS" mps-life -- /cuda-samples/vectorAdd

# Daemon pod deleted: record recovery and client behavior.
kubectl delete -n "$DRA_NS" "$old" --wait
kubectl rollout status -n "$DRA_NS" "$d" --timeout=2m
kubectl exec -n "$TEST_NS" mps-life -- /cuda-samples/vectorAdd || echo "INFO: client fails after daemon restart"

# Force-delete the workload: the daemon Deployment is removed.
kubectl delete pod -n "$TEST_NS" mps-life --force --grace-period=0
sleep 60
check "daemon Deployment removed after force-delete" gone "$d"
wl_delete mps-life
```

### Existing automation

- Bats: `test_gpu_sharing.bats` (MPS), `test_gpu_consumable_shares.bats` (MPS
  rejection).
- Unit: `mps_capability_test.go`, `sharing_test.go`.

---

## Type of testing: `NVMLDeviceHealthCheck`

### Startup and validation

- [ ] Plugin starts the NVML event monitor with the gate on.
- [ ] On Kubernetes v1.34 and v1.35 without `DRADeviceTaints`, the failure is
  clear. Document the expected symptom.
- [ ] Devices that NVML can't monitor get the `gpu.nvidia.com/unmonitored`
  taint with effect `None`.

### Functional

Use mock NVML for event injection in automated runs. The fault injection method
for real hardware is TBD.

- [ ] Each recovery action in the classification table produces the documented
  taint effect: `NONE` and `RECOVER IMEX DOMAIN` give `None`; `GPU RESET`,
  `NODE REBOOT`, `DRAIN P2P`, and `DRAIN AND RESET` give `NoSchedule`.
- [ ] When the recovery action can't be queried, the event is treated as fatal.
- [ ] XIDs listed in `--additional-xids-to-ignore` never produce `NoSchedule`.
- [ ] GPU lost produces `gpu.nvidia.com/gpu-lost` with `NoSchedule`.
- [ ] One taint per key per device: a later non-fatal XID doesn't downgrade a
  `NoSchedule` taint, and a later event replaces a `None` taint.
- [ ] Taints are on device entries, not on the `ResourceSlice`, and `timeAdded`
  is set by the API server.

### Scheduling behavior

- [ ] `NoSchedule` prevents new allocations without a toleration.
- [ ] A claim with a matching toleration is still allocated.
- [ ] Running workloads on a tainted device are not evicted.
- [ ] A `DeviceTaintRule` with `NoExecute` evicts workloads.

### Recovery

- [ ] Plugin restart clears taints when NVML reports no active health events.
- [ ] Taints are reapplied after restart if the fault persists.
- [ ] A `DeviceTaintRule` can override a driver-applied taint.

### Negative and robustness

- [ ] Transient API server failure while publishing a taint: the failure is
  logged, and the slice is corrected on the next publish or restart.
- [ ] Burst of events across all GPUs: no plugin crash or excessive API calls.

### `NVMLDeviceHealthCheck` scripts

#### Mock NVML

The mock-NVML harness creates a Kind cluster with emulated GPUs. It has no XID
injection yet (see the gap below), so use it for startup and taint publishing
checks.

```bash
cd "$DRA_REPO" && GPU_PROFILE=gb200 GPU_COUNT=8 ./hack/ci/mock-nvml/e2e-test.sh
```

#### Health check helpers

```bash
source fg-common.sh
set_gates NVMLDeviceHealthCheck=true

# taints [gpu|mig]: devices on $NODE that carry taints.
taints() {
  devices "${1:-gpu}" | jq -c 'select(.taints | length > 0) | {name, taints: [.taints[] | {key, value, effect, timeAdded}]}'
}
# expect_taint <device> <key> <effect>
expect_taint() {
  local hit
  hit=$({ devices gpu; devices mig; } | jq -r --arg d "$1" --arg k "$2" --arg e "$3" \
    'select(.name == $d) | .taints[] | select(.key == $k and .effect == $e) | .key')
  check "$1 has $2 with effect $3" test -n "$hit"
}
# watch_health: print taints and health log lines every 5 seconds (Ctrl-C to stop).
watch_health() {
  while sleep 5; do
    date; taints gpu; taints mig
    plugin_logs --since=6s | grep -iE 'xid|gpu is lost|recovery|unmonitored'
  done
}
dev=$(devices gpu | jq -r '.name' | head -1)
uuid=$(devices gpu | jq -r '.uuid' | head -1)
pool=$(devices gpu | jq -r '.pool' | head -1)
pin="device.attributes['gpu.nvidia.com'].uuid == '$uuid'"
```

#### Startup and validation

```bash
plugin_logs | grep -iE 'health|unmonitored|too old' | head
taints gpu; taints mig
check "unmonitored taints use effect None" test -z \
  "$(devices gpu | jq -r '.taints[] | select(.key == "gpu.nvidia.com/unmonitored" and .effect != "None") | .key')"
check "every taint has timeAdded" test -z "$(devices gpu | jq -r '.taints[] | select(.timeAdded == null) | .key')"
```

For Kubernetes v1.34 and v1.35 without `DRADeviceTaints`, run the same script
and record the plugin log and `ResourceSlice` state as the expected symptom.

#### Functional (fault injection)

The fault injection method for real hardware is TBD. Start `watch_health` in a
second terminal, inject the fault, then check the taint. Expected results:

| Injected event | Taint key | Effect |
|---|---|---|
| XID with recovery action `NONE` or `RECOVER IMEX DOMAIN` | `gpu.nvidia.com/xid` | `None` |
| XID with recovery action `GPU RESET`, `NODE REBOOT`, `DRAIN P2P`, or `DRAIN AND RESET` | `gpu.nvidia.com/xid` | `NoSchedule` |
| XID whose recovery action can't be queried | `gpu.nvidia.com/xid` | `NoSchedule` |
| XID listed in `--additional-xids-to-ignore` | `gpu.nvidia.com/xid` | `None` |
| GPU lost | `gpu.nvidia.com/gpu-lost` | `NoSchedule` |

```bash
expect_taint "$dev" gpu.nvidia.com/xid NoSchedule     # after a fatal XID
# Inject a non-fatal XID next: the NoSchedule taint must not be downgraded.
expect_taint "$dev" gpu.nvidia.com/xid NoSchedule
check "one taint per key on $dev" test -z "$(devices gpu | jq -r --arg d "$dev" 'select(.name == $d) | .taints | group_by(.key)[] | select(length > 1) | .[0].key')"

# XIDs to ignore: set the list, then inject a fatal XID from the list.
set_gates NVMLDeviceHealthCheck=true -- \
  --set 'kubeletPlugin.containers.gpus.env[0].name=ADDITIONAL_XIDS_TO_IGNORE' \
  --set-string 'kubeletPlugin.containers.gpus.env[0].value=79'
expect_taint "$dev" gpu.nvidia.com/xid None
set_gates NVMLDeviceHealthCheck=true
```

#### Scheduling behavior with `DeviceTaintRule`

These cases use a `DeviceTaintRule` to put a taint on a device, so they run
without fault injection. `DeviceTaintRule` requires the `DRADeviceTaintRules`
Kubernetes feature gate and the `resource.k8s.io/v1beta2` API.

```bash
taint_rule() {  # taint_rule <name> <effect>
  kubectl apply -f - <<EOF
apiVersion: resource.k8s.io/v1beta2
kind: DeviceTaintRule
metadata: {name: $1}
spec:
  deviceSelector: {driver: gpu.nvidia.com, pool: $pool, device: $dev}
  taint: {key: gpu.nvidia.com/xid, value: "79", effect: $2}
EOF
}

{ rct ht-running gpu.nvidia.com 1 "$pin"; pod ht-running ht-running; } | apply
ready ht-running
taint_rule fg-noschedule NoSchedule
sleep 30
check "running workload not evicted by NoSchedule" test "$(phase ht-running)" = Running
wl_delete ht-running

{ rct ht-new gpu.nvidia.com 1 "$pin"; pod ht-new ht-new; } | apply
check "NoSchedule blocks a new claim without a toleration" still_pending ht-new
wl_delete ht-new
{ TOLERATE=gpu.nvidia.com/xid rct ht-tol gpu.nvidia.com 1 "$pin"; pod ht-tol ht-tol; } | apply
check "claim with a matching toleration is allocated" ready ht-tol
wl_delete ht-tol
kubectl delete devicetaintrule fg-noschedule

{ rct ht-evict gpu.nvidia.com 1 "$pin"; pod ht-evict ht-evict; } | apply
ready ht-evict
taint_rule fg-noexecute NoExecute
check "NoExecute DeviceTaintRule evicts the workload" kubectl wait -n "$TEST_NS" --for=delete pod/ht-evict --timeout=3m
kubectl delete devicetaintrule fg-noexecute
wl_delete ht-evict
```

#### Recovery

```bash
taints gpu > taints-before.txt
restart_plugin
taints gpu > taints-after.txt
check "plugin restart clears taints when NVML reports no active events" \
  test -z "$(grep -v 'gpu.nvidia.com/unmonitored' taints-after.txt)"
# With a persistent fault, run the same steps: the taint is reapplied after the restart.
diff taints-before.txt taints-after.txt
```

#### Negative and robustness

Both cases need fault injection. For a transient API server failure, inject an
XID while the API server is unreachable from the node, then restore it, and
check that the failure is logged and the taint appears after the next publish or
plugin restart. For a burst, inject events on every GPU at once while
`watch_health` runs, and check the plugin's restart count:

```bash
kubectl get -n "$DRA_NS" "$(plugin_pod)" -o jsonpath='{.status.containerStatuses[?(@.name=="gpus")].restartCount}{"\n"}'
```

### Existing automation

- Unit: `device_health_test.go`, `health_test.go`.
- Bats and e2e: none. **Gap:** extend the mock-NVML workflow
  (`.github/workflows/mock-nvml-e2e.yaml`) with XID injection and taint
  assertions.

---

## Group C combined tests

These cases test the three group C gates together.

Hardware: HGX B200 and H200, plus a PCIe node without NVSwitch.

### Startup and validation

- [ ] Plugin and webhook start with all three gates on.

### Interoperability

- [ ] MPS claim with a partition constraint: the partition is activated and MPS
  clients see peer GPUs.
- [ ] MPS on a static MIG device with health checking on: taints appear on the
  static MIG device entries.
- [ ] On the PCIe node, Fabric Manager partitioning is inactive, and MPS and
  health checking work.

### Health checking with MPS

- [ ] XID on a GPU with a running MPS daemon: taint is applied, and the daemon
  and clients aren't evicted.
- [ ] MPS daemon errors don't produce false XID taints.
- [ ] Tainted GPU with `NoSchedule` is excluded from new MPS claims.

### Lifecycle and robustness

- [ ] Plugin restart with an MPS daemon running and a taint present: taints are
  re-evaluated and the MPS workload keeps running.
- [ ] Node reboot with all three in use.

### Group C scripts

Source `fg-common.sh`, then define the [MPS helpers](#mps-helpers), the
[health check helpers](#health-check-helpers), and `taint_rule` from
[scheduling behavior with `DeviceTaintRule`](#scheduling-behavior-with-devicetaintrule).
Set `PCIE_NODE` to the PCIe node without NVSwitch.

```bash
source fg-common.sh
set_gates MPSSupport=true NVMLDeviceHealthCheck=true FabricManagerPartitioning=true
p2=$(devices gpu | jq -r '.partitions[] | select(startswith("partition2="))' | sort -u | head -1 | cut -d= -f2)

# Startup and validation
check "webhook runs with MPSSupport=true" grep -q 'MPSSupport=true' \
  <(kubectl get -n "$DRA_NS" deploy/dra-driver-nvidia-gpu-webhook -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="FEATURE_GATES")].value}')
taints gpu

# MPS with a partition constraint: the partition is activated and clients see peers.
{ MATCH=gpu.nvidia.com/partition2 rct c-mps gpu.nvidia.com 2 "device.attributes['gpu.nvidia.com'].partition2 == $p2" "$(mps_cfg)"
  pod c-mps c-mps 1 "$NVBW_IMAGE" "$SLEEP_CMD"; } | apply
ready c-mps
check "MPS clients see peer GPUs" kubectl exec -n "$TEST_NS" c-mps -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm

# A NoSchedule taint on a GPU with a running MPS daemon: daemon and clients stay.
uuid=$(kubectl exec -n "$TEST_NS" c-mps -- nvidia-smi --query-gpu=uuid --format=csv,noheader | head -1)
dev=$(devices gpu | jq -r --arg u "$uuid" 'select(.uuid == $u) | .name')
pool=$(devices gpu | jq -r '.pool' | head -1)
d=$(mps_daemon c-mps)
daemon_pod=$(kubectl get pods -n "$DRA_NS" -l "app=${d#deploy/}" -o name)
taint_rule fg-c-noschedule NoSchedule
sleep 30
check "MPS workload not evicted" test "$(phase c-mps)" = Running
check "MPS daemon pod not evicted" test "$(kubectl get pods -n "$DRA_NS" -l "app=${d#deploy/}" -o name)" = "$daemon_pod"

# Plugin restart with the MPS daemon running and a taint present.
restart_plugin
check "MPS workload keeps running after restart" kubectl exec -n "$TEST_NS" c-mps -- /usr/local/bin/nvbandwidth -t device_to_device_memcpy_read_sm
taints gpu
wl_delete c-mps

# A tainted GPU is excluded from new MPS claims.
{ rct c-mps-new gpu.nvidia.com 1 "device.attributes['gpu.nvidia.com'].uuid == '$uuid'" "$(mps_cfg)"; pod c-mps-new c-mps-new; } | apply
check "new MPS claim excluded from the tainted GPU" still_pending c-mps-new
wl_delete c-mps-new
kubectl delete devicetaintrule fg-c-noschedule

# MPS daemon errors don't produce XID taints: kill the daemon during a workload.
{ rct c-mps-kill gpu.nvidia.com 1 "" "$(mps_cfg)"; pod c-mps-kill c-mps-kill 1 "$CUDA_IMAGE" "$SLEEP_CMD"; } | apply
ready c-mps-kill
kubectl delete pod -n "$DRA_NS" -l "app=$(mps_daemon c-mps-kill | cut -d/ -f2)" --force --grace-period=0
sleep 60
check "no XID taints after MPS daemon errors" test -z "$(taints gpu | grep 'gpu.nvidia.com/xid')"
wl_delete c-mps-kill

# MPS on a static MIG device with health checking on.
if [[ -n "$(devices mig)" ]]; then
  cfg='apiVersion: resource.nvidia.com/v1beta1
kind: MigDeviceConfig
sharing:
  strategy: MPS'
  { rct c-mig-mps mig.nvidia.com 1 "" "$cfg"; pod c-mig-mps c-mig-mps 1 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
  check "MPS on a static MIG device" ready c-mig-mps
  taints mig      # after XID injection, expect taints on the static MIG entries
  wl_delete c-mig-mps
fi

# PCIe node: partitioning is inactive, MPS and health checking work.
( NODE=${PCIE_NODE:?set PCIE_NODE}
  plugin_logs | grep -m1 'disabling Fabric Manager partitioning'
  { rct c-pcie gpu.nvidia.com 1 "" "$(mps_cfg)"; pod c-pcie c-pcie 1 "$CUDA_IMAGE" "/cuda-samples/vectorAdd; $SLEEP_CMD"; } | apply
  check "MPS on the PCIe node" ready c-pcie
  taints gpu
  wl_delete c-pcie )
cleanup
```

For node reboot, reboot with `c-mps` running, then rerun the startup checks and
`taints gpu`.
