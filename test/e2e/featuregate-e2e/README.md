# v0.6.0 feature gate Beta test plan

This repo has the test plan and test scripts for the GPU kubelet plugin feature
gates that are planned to graduate from Alpha to Beta, enabled by default, in
v0.6.0:

- `DynamicMIG`
- `PassthroughSupport`
- `MPSSupport`
- `NVMLDeviceHealthCheck`
- `FabricManagerPartitioning`

The tests are organized into three feature gate groups. All gates in a group
are on together, so every run tests a combination that the release could ship as
the default.

## Feature gate groups

`ValidateFeatureGates` in `pkg/featuregates/featuregates.go` rejects these
combinations at plugin startup:

- `DynamicMIG` with `PassthroughSupport`
- `DynamicMIG` with `MPSSupport`
- `PassthroughSupport` with `NVMLDeviceHealthCheck`

The groups are the largest combinations of the five gates that pass
`ValidateFeatureGates`. Any subset of a group is also valid.

| Group | Gates | Cluster | Scripts |
|---|---|---|---|
| [A](group-a/README.md) | `DynamicMIG`, `NVMLDeviceHealthCheck`, `FabricManagerPartitioning` | HGX B200 or H200, Fabric Manager in `FABRIC_MODE=1` | `fm-partitioning-test.sh` |
| [B](group-b/README.md) | `PassthroughSupport`, `MPSSupport`, `FabricManagerPartitioning` | HGX B200 or H200 with IOMMU, Fabric Manager in `FABRIC_MODE=1`, KubeVirt | `fm-partitioning-test.sh`, `fm-vfio-kubevirt-test.sh` |
| [C](group-c/README.md) | `MPSSupport`, `NVMLDeviceHealthCheck`, `FabricManagerPartitioning` | HGX B200 or H200, plus a PCIe node without NVSwitch | `fm-partitioning-test.sh` |

The `fm-partitioning-test.sh` copies in `group-b` and `group-c` still use the
group A gates in `enable-gates` and `preflight`. Their group READMEs explain how
to run them until they're adapted.

`DeviceMetadata` requires `PassthroughSupport`, so it can be added only to
group B.

## Blocking decision: defaults for mutually exclusive gates

If all five gates default to `true`, the GPU kubelet plugin fails to start with
default Helm values. Before v0.6.0, the release must do one of the following:

- Remove an exclusion by implementing the missing support. For example, MPS on
  dynamically created MIG devices (the TODO in `device_state.go`).
- Leave one gate of each conflicting pair at Alpha or default-off.
- Change the validation from a startup error to a policy that resolves the
  conflict at runtime, and document which gate wins.

The tests assume that each group can be enabled explicitly. Add a default-values
test once the decision is made (see
[Default configuration](#default-configuration)).

## Test environment

Each group README describes its Kubernetes cluster in detail. Across all groups:

| System | Groups | Used for |
|---|---|---|
| HGX B200 (NVLink 5, NVSwitch) | A, B, C | Fabric Manager partitioning, MIG mode toggle, VFIO |
| HGX H200 (NVSwitch) | A, B, C | Fabric Manager partitioning, MIG mode toggle, VFIO |
| A100 (Ampere) | A | MIG without mode toggle, Fabric Manager partitioning auto-disable on pre-Hopper |
| PCIe GPU node without NVSwitch (for example, L40S) | A, C | Fabric Manager partitioning not applicable, MPS, health checking |
| vGPU host (vGPU host kernel module loaded) | A | Fabric Manager partitioning auto-disable |

Software:

- GPU Operator, latest release, with a GPUCluster CR. Test with the driver
  container managed by an NVIDIADriver CR and with a pre-installed driver on the
  host.
- DRA driver installed as part of the GPUCluster CR and with the standalone Helm
  chart.
- Kubernetes v1.34 and v1.35, with `DRAPartitionableDevices` and
  `DRADeviceTaints` enabled explicitly on the kube-apiserver, kube-scheduler, and
  kube-controller-manager. Kubernetes v1.36 and later with the defaults.
- KubeVirt with the `Root` and `GPUsWithDRA` feature gates for the group B VFIO
  tests.

## Test types

Each gate and group section lists cases under these test types.

| Test type | What it covers |
|---|---|
| Startup and validation | Plugin starts with the gate set, rejects invalid gate or flag combinations with a clear error, publishes the expected `ResourceSlice` |
| Functional | The feature works end to end for a real workload |
| Negative | Invalid claims and configs are rejected early with a clear error, and nothing is left behind |
| Isolation and correctness | Workloads see only their own devices, and limits are enforced on hardware |
| Lifecycle and robustness | Plugin restart, node reboot, force-deleted pods, Prepare and Unprepare retries, driver container restart |
| Upgrade and downgrade | v0.5.x to v0.6.0 with defaults flipping on, checkpoint compatibility, rollback |
| Interoperability | Coexistence with other gates and device types on the same node |
| Scale and stress | Many claims, rapid create and delete, all GPUs on a node |
| Observability | Logs, events, metrics, and error messages are actionable |
| Documentation | Docs match behavior, including constraints and defaults |

## Running the scripts

The scripts run against the cluster in `KUBECONFIG` and change it: they run
`helm upgrade` on the DRA driver, restart the GPU kubelet plugin, and create
pods in `$TEST_NS`. Some commands also restart the GPU driver. Use a dedicated
test cluster.

The standalone scripts (`fm-partitioning-test.sh` in each group folder, and
`group-b/fm-vfio-kubevirt-test.sh`) don't use `fg-common.sh`. They run from the
root of the `k8s-dra-driver-gpu` checkout, and each group README lists their
commands. The other cases are snippets in the group READMEs that use the helpers
below.

Requirements:

- `kubectl`, `helm`, `jq`, and Bash 4 or later.
- A checkout of `k8s-dra-driver-gpu` at the commit under test (`DRA_REPO`). The
  scripts install its Helm chart and reuse its bats and e2e suites.
- The DRA driver already installed as `$DRA_RELEASE` in `$DRA_NS`.

Save the following as `fg-common.sh` and source it (`source fg-common.sh`)
before running any snippet in the group READMEs or in this README. Override any variable by exporting it
first. Each check prints `PASS:` or `FAIL:`; other output is evidence to review.

```bash
# fg-common.sh: settings and helpers for the feature gate scripts in the READMEs.
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
DRA_NS="${DRA_NS:-dra-driver-nvidia-gpu}"
DRA_RELEASE="${DRA_RELEASE:-dra-driver-nvidia-gpu}"
DRA_REPO="${DRA_REPO:-$HOME/code/go/src/k8s-dra-driver-gpu}"
DRA_CHART="${DRA_CHART:-$DRA_REPO/deployments/helm/dra-driver-nvidia-gpu}"
DRA_VALUES="${DRA_VALUES:-$DRA_REPO/helm-values.yaml}"
GPUOP_NS="${GPUOP_NS:-gpu-operator}"
TEST_NS="${TEST_NS:-fg-test}"
PULL_SECRET="${PULL_SECRET:-}"
BASE_IMAGE="${BASE_IMAGE:-ubuntu:24.04}"
CUDA_IMAGE="${CUDA_IMAGE:-nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda12.5.0-ubuntu22.04}"
NVBW_IMAGE="${NVBW_IMAGE:-nvcr.io/nvidia/nv-mission-control/nvbandwidth:1.8.0}"
NODE="${NODE:-$(kubectl get nodes -l nvidia.com/gpu.present=true -o jsonpath='{.items[0].metadata.name}')}"
BETA_GATES=(DynamicMIG PassthroughSupport MPSSupport NVMLDeviceHealthCheck FabricManagerPartitioning)
SLEEP_CMD="trap 'exit 0' TERM; sleep 9999 & wait"

check() { local d=$1; shift; if "$@"; then echo "PASS: $d"; else echo "FAIL: $d"; fi; }

# set_gates [Gate=true ...] [-- extra helm args]: set the listed gates and turn
# every other Beta gate off.
set_gates() {
  local args=() g
  for g in "${BETA_GATES[@]}"; do args+=(--set "featureGates.$g=false"); done
  while (($#)) && [[ "$1" != -- ]]; do args+=(--set "featureGates.$1"); shift; done
  [[ "${1:-}" == -- ]] && shift
  helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" -f "$DRA_VALUES" "${args[@]}" "$@"
  wait_plugin
}

plugin_ds()      { kubectl get ds -n "$DRA_NS" -o name | grep kubelet-plugin | head -1; }
plugin_pod()     { kubectl get pods -n "$DRA_NS" --field-selector "spec.nodeName=$NODE" -o name | grep kubelet-plugin | head -1; }
plugin_logs()    { kubectl logs -n "$DRA_NS" "$(plugin_pod)" -c gpus --tail=-1 "$@"; }
wait_plugin()    { sleep 5; kubectl rollout status -n "$DRA_NS" "$(plugin_ds)" --timeout="${1:-${PLUGIN_TIMEOUT:-5m}}"; }
restart_plugin() { kubectl delete -n "$DRA_NS" "$(plugin_pod)" --wait; wait_plugin; }

# host_sh <command>: run a shell command on $NODE. Uses the GPU Operator driver
# container; set HOST_SH="ssh <node>" when the driver is pre-installed.
host_sh() {
  if [[ -n "${HOST_SH:-}" ]]; then $HOST_SH "$1"; return; fi
  local pod
  pod=$(kubectl get pods -n "$GPUOP_NS" --field-selector "spec.nodeName=$NODE" -o name | grep -E 'nvidia-(gpu-)?driver' | head -1)
  kubectl exec -n "$GPUOP_NS" "$pod" -c nvidia-driver-ctr -- sh -c "$1"
}

# devices <gpu|mig|vfio>: devices of that type on $NODE, one JSON object per line.
devices() {
  kubectl get resourceslices -o json | jq -c --arg node "$NODE" --arg t "$1" '
    .items[] | select(.spec.driver == "gpu.nvidia.com" and .spec.nodeName == $node)
    | .spec.pool.name as $pool | .spec.devices[]?
    | select(.attributes.type.string == $t)
    | {name, pool: $pool, uuid: .attributes.uuid.string, parent: .attributes.parentUUID.string,
       profile: .attributes.profile.string, pci: .attributes["resource.kubernetes.io/pciBusID"].string,
       partitions: [.attributes | to_entries[] | select(.key | test("^partition[0-9]+$")) | "\(.key)=\(.value.int)"],
       taints: (.taints // [])}'
}

# rct <name> <deviceClass> [count] [cel] [opaque-parameters-yaml]: print a
# ResourceClaimTemplate with one request named "gpu". Optional environment:
# MATCH=<attribute> adds a matchAttribute constraint, TOLERATE=<taint key> adds
# a toleration for that key.
rct() {
  local name=$1 class=$2 count=${3:-1} cel=${4:-} params=${5:-}
  cat <<EOF
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata: {name: $name, namespace: $TEST_NS, labels: {app: fg-test}}
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: $class
          allocationMode: ExactCount
          count: $count
EOF
  if [[ -n "$cel" ]]; then
    printf '          selectors:\n          - cel:\n              expression: |-\n                %s\n' "$cel"
  fi
  if [[ -n "${TOLERATE:-}" ]]; then
    printf '          tolerations:\n          - {key: "%s", operator: Exists}\n' "$TOLERATE"
  fi
  if [[ -n "${MATCH:-}" ]]; then
    printf '      constraints:\n      - requests: ["gpu"]\n        matchAttribute: %s\n' "$MATCH"
  fi
  if [[ -n "$params" ]]; then
    printf '      config:\n      - requests: ["gpu"]\n        opaque:\n          driver: gpu.nvidia.com\n          parameters:\n'
    sed 's/^/            /' <<<"$params"
  fi
}

# pod <name> <template> [containers] [image] [command]: print a pod on $NODE
# whose containers all share the claim created from <template>.
pod() {
  local name=$1 tmpl=$2 n=${3:-1} image=${4:-$BASE_IMAGE} cmd=${5:-"nvidia-smi -L; $SLEEP_CMD"} i
  cat <<EOF
---
apiVersion: v1
kind: Pod
metadata: {name: $name, namespace: $TEST_NS, labels: {app: fg-test}}
spec:
  restartPolicy: Never
  nodeSelector: {kubernetes.io/hostname: $NODE}
  tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
${PULL_SECRET:+  imagePullSecrets: [{name: $PULL_SECRET}]}
  resourceClaims: [{name: gpu, resourceClaimTemplateName: $tmpl}]
  containers:
EOF
  for ((i = 0; i < n; i++)); do
    printf '  - name: ctr%d\n    image: %s\n    command: ["bash", "-c", "%s"]\n    resources: {claims: [{name: gpu}]}\n' \
      "$i" "$image" "$cmd"
  done
}

apply()    { kubectl apply -f -; }
ready()    { kubectl wait -n "$TEST_NS" --for=condition=Ready "pod/$1" --timeout="${2:-300s}"; }
phase()    { kubectl get pod -n "$TEST_NS" "$1" -o jsonpath='{.status.phase}'; }
events()   { kubectl get events -n "$TEST_NS" --field-selector "involvedObject.name=$1" -o custom-columns=REASON:.reason,MESSAGE:.message --no-headers; }
claim_of() { kubectl get pod -n "$TEST_NS" "$1" -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}'; }
wl_delete() { kubectl delete pod,resourceclaimtemplate -n "$TEST_NS" "$@" --ignore-not-found --wait; }
cleanup()  { kubectl delete pod,resourceclaimtemplate -n "$TEST_NS" -l app=fg-test --ignore-not-found --wait; }

# still_pending <pod> [seconds]: true if the pod is still unscheduled after the wait.
still_pending() {
  sleep "${2:-60}"
  [[ "$(phase "$1")" == Pending ]] &&
    ! kubectl get pod -n "$TEST_NS" "$1" -o json |
      jq -e '.status.conditions[]? | select(.type == "PodScheduled" and .status == "True")' >/dev/null
}

# wait_prepare_failed <pod> [seconds]: true once the pod has a FailedPrepareDynamicResources event.
wait_prepare_failed() {
  local deadline=$((SECONDS + ${2:-180}))
  while ((SECONDS < deadline)); do
    events "$1" | grep FailedPrepareDynamicResources && return 0
    sleep 5
  done
  return 1
}

kubectl create ns "$TEST_NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
```

Pods and their claim templates share a name, so `wl_delete <name>` removes
both. Run `cleanup` after each section.

### Upgrade and downgrade (all gates)

The upgrade and downgrade cases in every section use the same steps. Set
`OLD_VERSION` to the v0.5.x release under test, and `GATES` to the gates for the
section.

```bash
source fg-common.sh
OLD_REPO="${OLD_REPO:-oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu}"
OLD_VERSION="${OLD_VERSION:?set to the v0.5.x chart version}"
GATES=(DynamicMIG=true)          # for example; use the gates of the section under test

# 1. Install v0.5.x with the gates off, then start the section's workloads.
helm upgrade "$DRA_RELEASE" "$OLD_REPO" --version "$OLD_VERSION" -n "$DRA_NS" -f "$DRA_VALUES"
wait_plugin
# ... start workloads from the section's scripts here ...
kubectl get pods -n "$TEST_NS" -o wide > before-upgrade.txt

# 2. Upgrade to the chart under test with the v0.6.0 defaults plus GATES.
helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" -f "$DRA_VALUES" \
  $(printf -- '--set featureGates.%s ' "${GATES[@]}")
wait_plugin
kubectl get pods -n "$TEST_NS" -o wide > after-upgrade.txt
diff before-upgrade.txt after-upgrade.txt   # expect no restarts of running workloads
plugin_logs | grep -iE 'checkpoint|error' | tail -20

# 3. Downgrade back to v0.5.x with the workloads still running.
helm upgrade "$DRA_RELEASE" "$OLD_REPO" --version "$OLD_VERSION" -n "$DRA_NS" -f "$DRA_VALUES"
wait_plugin
plugin_logs | grep -iE 'checkpoint|error' | tail -20
cleanup   # expect every claim to unprepare cleanly; record any manual steps
```

The bats suite `test_gpu_updowngrade.bats` automates part of this for the GPU
plugin:

```bash
cd "$DRA_REPO" && TEST_CHART_LOCAL=1 make -f tests/bats/Makefile tests-gpu
```

---

## Mutually exclusive combinations (negative)

- [ ] `DynamicMIG` + `PassthroughSupport` fails at startup with
  `feature gate DynamicMIG is currently mutually exclusive with PassthroughSupport`.
- [ ] `DynamicMIG` + `MPSSupport` fails at startup with
  `feature gate DynamicMIG is currently mutually exclusive with MPSSupport`.
- [ ] `PassthroughSupport` + `NVMLDeviceHealthCheck` fails at startup with
  `feature gate PassthroughSupport is currently mutually exclusive with NVMLDeviceHealthCheck`.
- [ ] Each failure is visible in the kubelet plugin pod status and logs, and
  through the GPU Operator.

Unit coverage exists in `pkg/featuregates/featuregates_test.go`.

### Mutually exclusive combination scripts

The chart doesn't validate these combinations, so `helm upgrade` succeeds and
the plugin fails at startup.

```bash
source fg-common.sh
for combo in "DynamicMIG PassthroughSupport" "DynamicMIG MPSSupport" "PassthroughSupport NVMLDeviceHealthCheck"; do
  read -r a b <<<"$combo"
  PLUGIN_TIMEOUT=90s set_gates "$a=true" "$b=true" && echo "FAIL: $a + $b: plugin became Ready"
  sleep 30
  kubectl get pods -n "$DRA_NS" --field-selector "spec.nodeName=$NODE" | grep kubelet-plugin   # expect CrashLoopBackOff or Error
  check "$a + $b: plugin logs the conflict" \
    grep -q "feature gate $a is currently mutually exclusive with $b" <(plugin_logs --previous 2>/dev/null; plugin_logs 2>/dev/null)
done
kubectl get gpucluster,clusterpolicy -o wide 2>/dev/null   # record how the GPU Operator reports the failure
set_gates
```

## Default configuration

Fill in after the
[blocking decision](#blocking-decision-defaults-for-mutually-exclusive-gates)
is made.

- [ ] Install v0.6.0 with default Helm values (`featureGates: {}`) on each
  hardware type: plugin starts, and the enabled gates match the release notes.
- [ ] Upgrade from v0.5.x with default values on each hardware type, with running
  workloads.
- [ ] Each gate can be explicitly disabled after it becomes Beta.

### Default configuration scripts

Set `EXPECTED` to the gates the release notes list as on by default.

```bash
source fg-common.sh
EXPECTED=(${EXPECTED:?set to the default-on gates, for example "DynamicMIG FabricManagerPartitioning"})

# Install with the chart defaults (no featureGates overrides).
helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" -f "$DRA_VALUES" --set-json 'featureGates={}'
check "plugin starts with default values" wait_plugin
gates=$(plugin_logs | grep -m1 'Feature gates:')   # Feature gates: map[string]bool{"DynamicMIG":true, ...}
echo "$gates"
for g in "${EXPECTED[@]}"; do
  check "$g is on by default" grep -q "\"$g\":true" <<<"$gates"
done

# Each gate can be explicitly disabled.
for g in "${EXPECTED[@]}"; do
  helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" -f "$DRA_VALUES" --set "featureGates.$g=false"
  check "plugin starts with $g=false" wait_plugin
done
```

For the upgrade with default values, use
[Upgrade and downgrade (all gates)](#upgrade-and-downgrade-all-gates) with
`GATES=()`.

## Automation coverage summary

| Gate | Unit | Bats | e2e | Gap |
|---|---|---|---|---|
| `FabricManagerPartitioning` | Yes | No | No | Bats or e2e for partitions |
| `DynamicMIG` | Yes | Yes | No | Reboot and force-delete cases |
| `PassthroughSupport` | Yes | No | Yes | KubeVirt VM coverage |
| `MPSSupport` | Yes | Yes | No | Limit enforcement, compute mode after release |
| `NVMLDeviceHealthCheck` | Yes | No | No | Mock-NVML XID injection |
| Groups A, B, C | No | No | No | One combined suite per group |
