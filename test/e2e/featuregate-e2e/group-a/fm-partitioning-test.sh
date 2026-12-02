#!/usr/bin/env bash
#
# FabricManagerPartitioning test runner 

# Implements the full-GPU (gpu.nvidia.com) cases of the FabricManagerPartitioning
# test plan.
#
# Usage: ./fm-partitioning-test.sh [-y] <command> [args]
#
# Read-only:
#   preflight              Check gates, Fabric Manager mode, and partition attributes
#   list-partitions        Show partitions from ResourceSlices and fmpm
#
# Workload tests (create and delete pods in $TEST_NS):
#   test-single            1-GPU workload
#   test-partition <size>  Workload on every partition of <size>, runs nvbandwidth
#   test-all-sizes         test-partition for each published partition size
#   test-cross-partition   2 GPUs from different size-2 partitions; expect Prepare to fail
#   test-partition-switch  1-GPU partition on GPU-A, then 2-GPU partition with GPU-A
#   test-largest           Activate and deactivate the largest partition
#   test-plugin-restart    Restart the GPU kubelet plugin with an active partition
#   all                    preflight + every workload test above
#
# Disruptive (restart the GPU driver on every node using the NVIDIADriver CR):
#   enable-gates           helm upgrade the DRA driver with the group A gates on
#   fm-mode <0|1>          Set NVFM_CONFIG_FABRIC_MODE on the NVIDIADriver CR (or the
#                          ClusterPolicy when there is no NVIDIADriver CR) and wait
#   test-mode-revert       FABRIC_MODE=0, run single and multi-GPU workloads, then back to 1
#   test-driver-restart    Restart the driver container with a workload running
#   test-fm-restart        Run $FM_RESTART_CMD with a workload running
#   verify-after-reboot    Checks to run after a manual node reboot
#
#   cleanup                Delete all test pods and claim templates
#
# -y skips confirmation prompts for disruptive commands.

set -euo pipefail

export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/nvl-156}"

DRA_NS="${DRA_NS:-dra-driver-nvidia-gpu}"
DRA_RELEASE="${DRA_RELEASE:-dra-driver-nvidia-gpu}"
DRA_CHART="${DRA_CHART:-./deployments/helm/dra-driver-nvidia-gpu}"
DRA_VALUES="${DRA_VALUES:-./helm-values.yaml}"
GPUOP_NS="${GPUOP_NS:-gpu-operator}"
NVIDIADRIVER="${NVIDIADRIVER:-default}"
CLUSTERPOLICY="${CLUSTERPOLICY:-cluster-policy}"
DRIVER_CR=""
DRIVER_CONTAINER="${DRIVER_CONTAINER:-nvidia-driver-ctr}"
FM_SOCKET="${FM_SOCKET:-/run/nvidia-fabricmanager/socket}"
FMPM_CMD="${FMPM_CMD:-fmpm -l --unix-domain-socket ${FM_SOCKET}}"
FM_RESTART_CMD="${FM_RESTART_CMD:-}"
TEST_NS="${TEST_NS:-fm-test}"
PULL_SECRET="${PULL_SECRET:-ngc-secret}"
PULL_SECRET_SRC_NS="${PULL_SECRET_SRC_NS:-default}"
NVBW_IMAGE="${NVBW_IMAGE:-nvcr.io/nvidia/nv-mission-control/nvbandwidth:1.8.0}"
NVBW_BIN="${NVBW_BIN:-/usr/local/bin/nvbandwidth}"
POD_TIMEOUT="${POD_TIMEOUT:-300}"
PREPARE_FAIL_TIMEOUT="${PREPARE_FAIL_TIMEOUT:-180}"
DRIVER_TIMEOUT="${DRIVER_TIMEOUT:-1800}"
NODE="${NODE:-}"
OUT_DIR="${OUT_DIR:-./fm-test-results/$(date +%Y%m%d-%H%M%S)}"
ASSUME_YES="${ASSUME_YES:-0}"

GROUP_A_GATES=(DynamicMIG NVMLDeviceHealthCheck FabricManagerPartitioning)
FM_DISABLED_PATTERN='disabling Fabric Manager partitioning'

RESULTS=()
FAILED=0

# ---------------------------------------------------------------------------
# Output helpers
# ---------------------------------------------------------------------------

log()  { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" | tee -a "$OUT_DIR/run.log" >&2; }
pass() { RESULTS+=("PASS  $1"); log "PASS: $1"; }
fail() { RESULTS+=("FAIL  $1${2:+ ($2)}"); FAILED=1; log "FAIL: $1${2:+ ($2)}"; }
skip() { RESULTS+=("SKIP  $1${2:+ ($2)}"); log "SKIP: $1${2:+ ($2)}"; }
info() { RESULTS+=("INFO  $1"); log "INFO: $1"; }
die()  { log "ERROR: $*"; exit 2; }

summary() {
	echo
	echo "==== Summary (logs in $OUT_DIR) ===="
	printf '%s\n' "${RESULTS[@]:-}" | tee "$OUT_DIR/summary.txt"
}

confirm() {
	[[ "$ASSUME_YES" == "1" ]] && return 0
	read -r -p "$1 [y/N] " reply
	[[ "$reply" == "y" || "$reply" == "Y" ]]
}

kc() { kubectl "$@"; }

# ---------------------------------------------------------------------------
# Cluster lookups
# ---------------------------------------------------------------------------

resolve_node() {
	if [[ -z "$NODE" ]]; then
		NODE=$(kc get resourceslices -o json |
			jq -r '[.items[] | select(.spec.driver=="gpu.nvidia.com") | .spec.nodeName] | unique | .[0] // empty')
		[[ -n "$NODE" ]] || die "no gpu.nvidia.com ResourceSlices found; set NODE"
	fi
	log "Target node: $NODE"
}

plugin_pod() {
	kc get pods -n "$DRA_NS" --field-selector "spec.nodeName=$NODE" -o name |
		grep kubelet-plugin | head -1
}

driver_pod() {
	kc get pods -n "$GPUOP_NS" --field-selector "spec.nodeName=$NODE" -o name |
		grep -E 'nvidia-(gpu-)?driver' | head -1
}

# The GPU Operator configures the driver through an NVIDIADriver CR (spec.env)
# when nvidiaDriverCRD is enabled, and through the ClusterPolicy
# (spec.driver.env) otherwise.
resolve_driver_cr() {
	if kc get nvidiadriver "$NVIDIADRIVER" >/dev/null 2>&1; then
		DRIVER_CR="nvidiadriver/$NVIDIADRIVER"
	elif kc get clusterpolicy "$CLUSTERPOLICY" >/dev/null 2>&1; then
		DRIVER_CR="clusterpolicy/$CLUSTERPOLICY"
	else
		die "neither NVIDIADriver/$NVIDIADRIVER nor ClusterPolicy/$CLUSTERPOLICY found"
	fi
	log "Driver configured by: $DRIVER_CR"
}

driver_env_path() {
	if [[ "$DRIVER_CR" == nvidiadriver/* ]]; then
		echo '.spec.env'
	else
		echo '.spec.driver.env'
	fi
}

driver_env_summary() {
	kc get "$DRIVER_CR" -o json | jq -r "($(driver_env_path) // []) | map(\"\(.name)=\(.value)\") | join(\" \")"
}

driver_exec() {
	local pod
	pod=$(driver_pod)
	[[ -n "$pod" ]] || return 1
	if [[ -n "$DRIVER_CONTAINER" ]]; then
		kc exec -n "$GPUOP_NS" "$pod" -c "$DRIVER_CONTAINER" -- sh -c "$1"
	else
		kc exec -n "$GPUOP_NS" "$pod" -- sh -c "$1"
	fi
}

# Full-GPU devices on $NODE with their Fabric Manager attributes, as JSON lines.
gpu_devices_json() {
	kc get resourceslices -o json | jq -c --arg node "$NODE" '
		.items[]
		| select(.spec.driver=="gpu.nvidia.com" and .spec.nodeName==$node)
		| .spec.devices[]?
		| select((.attributes.type.string // "") == "gpu")
		| {name,
		   module: (.attributes.gpuModuleID.int // null),
		   partitions: ([.attributes | to_entries[]
		                 | select(.key|test("^partition[0-9]+$"))
		                 | {key: (.key|ltrimstr("partition")), value: .value.int}]
		                | from_entries)}'
}

partition_sizes() {
	gpu_devices_json | jq -rs '[.[].partitions | keys[]] | unique | map(tonumber) | sort | .[]'
}

partition_ids() {
	gpu_devices_json | jq -rs --arg s "$1" '[.[].partitions[$s] // empty] | unique | sort | .[]'
}

partition_members() {
	gpu_devices_json | jq -rs --arg s "$1" --argjson id "$2" \
		'[.[] | select(.partitions[$s] == $id) | .module] | map(tostring) | join(",")'
}

gpu_count() {
	gpu_devices_json | jq -s 'length'
}

# ---------------------------------------------------------------------------
# Manifests
# ---------------------------------------------------------------------------

ensure_test_ns() {
	kc get ns "$TEST_NS" >/dev/null 2>&1 || kc create ns "$TEST_NS" >/dev/null
	if ! kc get secret -n "$TEST_NS" "$PULL_SECRET" >/dev/null 2>&1; then
		if kc get secret -n "$PULL_SECRET_SRC_NS" "$PULL_SECRET" >/dev/null 2>&1; then
			kc get secret -n "$PULL_SECRET_SRC_NS" "$PULL_SECRET" -o json |
				jq --arg ns "$TEST_NS" '{apiVersion, kind, type, data, metadata: {name: .metadata.name, namespace: $ns}}' |
				kc apply -f - >/dev/null
		else
			log "WARNING: pull secret $PULL_SECRET not found in $PULL_SECRET_SRC_NS; image pulls may fail"
		fi
	fi
}

render_pod() {
	local name="$1"
	cat <<EOF
---
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-partitioning-test
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: ${NODE}
  imagePullSecrets:
  - name: ${PULL_SECRET}
  tolerations:
  - key: nvidia.com/gpu
    operator: Exists
    effect: NoSchedule
  containers:
  - name: test
    image: ${NVBW_IMAGE}
    command: ["sleep", "infinity"]
    resources:
      claims:
      - name: gpus
  resourceClaims:
  - name: gpus
    resourceClaimTemplateName: ${name}
EOF
}

# One request of <size> GPUs constrained to a single size-<size> partition,
# optionally pinned to partition <id>.
render_partition_workload() {
	local name="$1" size="$2" id="${3:-}"
	cat <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-partitioning-test
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.nvidia.com
          allocationMode: ExactCount
          count: ${size}
EOF
	if [[ -n "$id" ]]; then
		cat <<EOF
          selectors:
          - cel:
              expression: device.attributes["gpu.nvidia.com"].partition${size} == ${id}
EOF
	fi
	cat <<EOF
      constraints:
      - requests: ["gpu"]
        matchAttribute: gpu.nvidia.com/partition${size}
EOF
	render_pod "$name"
}

# One 1-GPU request per GPU module ID, without a partition constraint.
render_module_workload() {
	local name="$1"
	shift
	cat <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-partitioning-test
spec:
  spec:
    devices:
      requests:
EOF
	local i=0 m
	for m in "$@"; do
		cat <<EOF
      - name: gpu${i}
        exactly:
          deviceClassName: gpu.nvidia.com
          allocationMode: ExactCount
          count: 1
          selectors:
          - cel:
              expression: device.attributes["gpu.nvidia.com"].gpuModuleID == ${m}
EOF
		i=$((i + 1))
	done
	render_pod "$name"
}

# <count> GPUs with no Fabric Manager attributes involved (FABRIC_MODE=0).
render_plain_workload() {
	local name="$1" count="$2"
	cat <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-partitioning-test
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.nvidia.com
          allocationMode: ExactCount
          count: ${count}
EOF
	render_pod "$name"
}

# ---------------------------------------------------------------------------
# Workload helpers
# ---------------------------------------------------------------------------

apply_manifest() {
	local name="$1"
	tee "$OUT_DIR/${name}.yaml" | kc apply -f - >/dev/null
}

delete_workload() {
	local name="$1"
	kc delete pod -n "$TEST_NS" "$name" --ignore-not-found --wait=true --timeout=180s >/dev/null || true
	kc delete resourceclaimtemplate -n "$TEST_NS" "$name" --ignore-not-found >/dev/null || true
}

dump_pod() {
	local name="$1"
	{
		kc describe pod -n "$TEST_NS" "$name"
		kc get resourceclaims -n "$TEST_NS" -o yaml
	} >"$OUT_DIR/${name}.describe.txt" 2>&1 || true
}

wait_ready() {
	local name="$1"
	if kc wait -n "$TEST_NS" --for=condition=Ready "pod/$name" --timeout="${POD_TIMEOUT}s" >/dev/null 2>&1; then
		return 0
	fi
	dump_pod "$name"
	return 1
}

wait_prepare_failure() {
	local name="$1" deadline=$((SECONDS + PREPARE_FAIL_TIMEOUT))
	while ((SECONDS < deadline)); do
		if kc get events -n "$TEST_NS" --field-selector "involvedObject.name=$name" -o json |
			jq -e '.items[] | select(.reason=="FailedPrepareDynamicResources")' >/dev/null; then
			dump_pod "$name"
			return 0
		fi
		if [[ "$(kc get pod -n "$TEST_NS" "$name" -o jsonpath='{.status.phase}' 2>/dev/null)" == "Running" ]]; then
			return 1
		fi
		sleep 5
	done
	dump_pod "$name"
	return 1
}

# Checks the pod sees <expected> GPUs and, for 2+ GPUs, that peer copies work.
check_workload() {
	local name="$1" expected="$2" label="$3" out
	out=$(kc exec -n "$TEST_NS" "$name" -- nvidia-smi -L 2>&1 || true)
	echo "$out" >"$OUT_DIR/${name}.nvidia-smi.txt"
	local seen
	seen=$(grep -c '^GPU ' <<<"$out" || true)
	if [[ "$seen" != "$expected" ]]; then
		fail "$label: container sees $expected GPUs" "saw $seen"
		return 1
	fi

	local test="device_to_device_memcpy_read_sm"
	((expected == 1)) && test="host_to_device_memcpy_ce"
	out=$(kc exec -n "$TEST_NS" "$name" -- "$NVBW_BIN" -t "$test" 2>&1 || true)
	echo "$out" >"$OUT_DIR/${name}.nvbandwidth.txt"
	if grep -q 'CUDA_ERROR' <<<"$out"; then
		fail "$label: nvbandwidth $test" "$(grep -m1 -o 'CUDA_ERROR[A-Z_]*' <<<"$out")"
		return 1
	fi
	if ! grep -q "SUM $test" <<<"$out"; then
		fail "$label: nvbandwidth $test" "no SUM line, see ${name}.nvbandwidth.txt"
		return 1
	fi
	pass "$label: $expected GPUs visible, nvbandwidth $test ($(grep "SUM $test" <<<"$out" | awk '{print $3}') GB/s)"
}

run_partition_workload() {
	local name="$1" size="$2" id="${3:-}" label="$4"
	render_partition_workload "$name" "$size" "$id" | apply_manifest "$name"
	if ! wait_ready "$name"; then
		fail "$label: pod Ready" "see ${name}.describe.txt"
		return 1
	fi
	check_workload "$name" "$size" "$label"
}

check_taints() {
	local taints
	taints=$(kc get resourceslices -o json | jq -r --arg node "$NODE" '
		.items[] | select(.spec.driver=="gpu.nvidia.com" and .spec.nodeName==$node)
		| .spec.devices[]? | select((.taints // []) | length > 0)
		| "\(.name): \([.taints[] | "\(.key)=\(.value // "")/\(.effect)"] | join(","))"')
	if [[ -n "$taints" ]]; then
		echo "$taints" >"$OUT_DIR/taints.txt"
		info "device taints present after test (NVMLDeviceHealthCheck): $(tr '\n' ' ' <<<"$taints")"
	fi
}

fmpm_list() {
	local label="$1" out
	if ! out=$(driver_exec "$FMPM_CMD" 2>&1); then
		skip "$label: fmpm partition list" "fmpm failed: $(head -1 <<<"$out")"
		return 0
	fi
	echo "$out" >"$OUT_DIR/fmpm-$(date +%H%M%S).json"
	if grep -q '"numPartitions"' <<<"$out"; then
		pass "$label: fmpm lists $(grep -m1 '"numPartitions"' <<<"$out" | tr -dc '0-9') partitions"
	else
		fail "$label: fmpm partition list" "unexpected output"
	fi
}

wait_plugin_ready() {
	local deadline=$((SECONDS + 600)) pod
	while ((SECONDS < deadline)); do
		pod=$(plugin_pod || true)
		if [[ -n "$pod" ]] && kc wait -n "$DRA_NS" --for=condition=Ready "$pod" --timeout=30s >/dev/null 2>&1; then
			echo "$pod"
			return 0
		fi
		sleep 10
	done
	return 1
}

# ---------------------------------------------------------------------------
# Read-only checks
# ---------------------------------------------------------------------------

cmd_preflight() {
	local pod gates ok=1
	pod=$(plugin_pod) || true
	[[ -n "$pod" ]] || die "no GPU kubelet plugin pod on $NODE"

	gates=$(kc get -n "$DRA_NS" "$pod" -o jsonpath='{.spec.containers[?(@.name=="gpus")].env[?(@.name=="FEATURE_GATES")].value}')
	for g in "${GROUP_A_GATES[@]}"; do
		if grep -q "${g}=true" <<<"$gates"; then
			pass "preflight: feature gate $g=true"
		else
			fail "preflight: feature gate $g=true" "FEATURE_GATES=$gates"
			ok=0
		fi
	done

	local env
	env=$(driver_env_summary)
	if grep -q 'NVFM_CONFIG_FABRIC_MODE=1' <<<"$env"; then
		pass "preflight: $DRIVER_CR sets NVFM_CONFIG_FABRIC_MODE=1"
	else
		fail "preflight: $DRIVER_CR sets NVFM_CONFIG_FABRIC_MODE=1" "env: ${env:-<none>}; run: $0 fm-mode 1"
		ok=0
	fi

	local fm
	fm=$(driver_exec "pidof nv-fabricmanager || true" 2>/dev/null || true)
	if [[ -n "$fm" ]]; then
		pass "preflight: nv-fabricmanager running in driver container"
		driver_exec "env | grep '^NVFM_' ; grep -E '^FABRIC_MODE' /usr/share/nvidia/nvswitch/fabricmanager.cfg 2>/dev/null" \
			>"$OUT_DIR/fm-config.txt" 2>&1 || true
	else
		fail "preflight: nv-fabricmanager running in driver container" "no process found"
		ok=0
	fi

	local disabled
	disabled=$(kc logs -n "$DRA_NS" "$pod" -c gpus 2>/dev/null | grep -m1 "$FM_DISABLED_PATTERN" || true)
	if [[ -n "$disabled" ]]; then
		fail "preflight: plugin keeps FabricManagerPartitioning enabled" "$(sed 's/^.*\] //' <<<"$disabled")"
		ok=0
	else
		pass "preflight: plugin keeps FabricManagerPartitioning enabled"
	fi

	local sizes
	sizes=$(partition_sizes | tr '\n' ' ')
	if [[ -n "${sizes// /}" ]]; then
		pass "preflight: ResourceSlices publish partition sizes: $sizes"
	else
		fail "preflight: ResourceSlices publish gpu.nvidia.com/partitionN attributes" "none found on $NODE"
		ok=0
	fi

	check_taints
	((ok == 1))
}

cmd_list_partitions() {
	echo "GPUs on $NODE:"
	gpu_devices_json | jq -r '"  \(.name)  module=\(.module)  partitions=\(.partitions)"'
	local s id
	for s in $(partition_sizes); do
		for id in $(partition_ids "$s"); do
			echo "  partition$s id=$id modules=[$(partition_members "$s" "$id")]"
		done
	done
	fmpm_list "list-partitions"
}

# ---------------------------------------------------------------------------
# Workload tests
# ---------------------------------------------------------------------------

cmd_test_single() {
	local name=fm-single
	delete_workload "$name"
	run_partition_workload "$name" 1 "" "single GPU" || true
	delete_workload "$name"
	check_taints
}

cmd_test_partition() {
	local size="$1" id name
	local ids
	ids=$(partition_ids "$size")
	if [[ -z "$ids" ]]; then
		skip "partition size $size" "no size-$size partitions published"
		return 0
	fi
	for id in $ids; do
		name="fm-p${size}-id${id}"
		delete_workload "$name"
		run_partition_workload "$name" "$size" "$id" \
			"partition$size id=$id modules=[$(partition_members "$size" "$id")]" || true
		delete_workload "$name"
	done
	check_taints
}

cmd_test_all_sizes() {
	local s
	for s in $(partition_sizes); do
		cmd_test_partition "$s"
	done
}

# Two GPUs that are each in a different size-2 partition form a set that matches
# no partition, so Prepare must fail and leave no partition active.
cmd_test_cross_partition() {
	local ids=() id a b ma mb name=fm-cross
	while read -r id; do
		[[ -n "$id" ]] && ids+=("$id")
	done < <(partition_ids 2)
	if ((${#ids[@]} < 2)); then
		skip "cross-partition" "fewer than two size-2 partitions"
		return 0
	fi
	ma=$(partition_members 2 "${ids[0]}" | cut -d, -f1)
	mb=$(partition_members 2 "${ids[1]}" | cut -d, -f1)
	a=${ids[0]} b=${ids[1]}
	delete_workload "$name"
	render_module_workload "$name" "$ma" "$mb" | apply_manifest "$name"
	if wait_prepare_failure "$name"; then
		pass "cross-partition: modules $ma (partition2=$a) + $mb (partition2=$b) fail Prepare"
	elif [[ "$(kc get pod -n "$TEST_NS" "$name" -o jsonpath='{.status.phase}')" == "Running" ]]; then
		fail "cross-partition: modules $ma + $mb fail Prepare" "pod is Running"
		kc exec -n "$TEST_NS" "$name" -- "$NVBW_BIN" -t device_to_device_memcpy_read_sm \
			>"$OUT_DIR/${name}.nvbandwidth.txt" 2>&1 || true
		if grep -q CUDA_ERROR_CONTAINED "$OUT_DIR/${name}.nvbandwidth.txt"; then
			info "cross-partition: peer access fails with CUDA_ERROR_CONTAINED"
		fi
	else
		fail "cross-partition: modules $ma + $mb fail Prepare" "no FailedPrepareDynamicResources event in ${PREPARE_FAIL_TIMEOUT}s"
	fi
	delete_workload "$name"

	run_partition_workload fm-cross-after 2 "$a" "cross-partition: partition2=$a usable after failed Prepare" || true
	delete_workload fm-cross-after
	check_taints
}

cmd_test_partition_switch() {
	local p2 members ma
	p2=$(partition_ids 2 | head -1)
	if [[ -z "$p2" ]]; then
		skip "partition switch" "no size-2 partitions"
		return 0
	fi
	members=$(partition_members 2 "$p2")
	ma=${members%%,*}
	local p1
	p1=$(gpu_devices_json | jq -rs --argjson m "$ma" '.[] | select(.module==$m) | .partitions["1"] // empty')
	if [[ -z "$p1" ]]; then
		skip "partition switch" "module $ma has no size-1 partition"
		return 0
	fi

	log "Partition switch: GPU-A is module $ma (partition1=$p1, partition2=$p2 [$members])"
	delete_workload fm-switch-1
	delete_workload fm-switch-2
	run_partition_workload fm-switch-1 1 "$p1" "partition switch: 1-GPU partition $p1 on module $ma" || true
	delete_workload fm-switch-1
	fmpm_list "partition switch: after deactivating partition $p1"
	run_partition_workload fm-switch-2 2 "$p2" "partition switch: 2-GPU partition $p2 reusing module $ma" || true
	delete_workload fm-switch-2
	fmpm_list "partition switch: after deactivating partition $p2"
	check_taints
}

cmd_test_largest() {
	local size id
	size=$(partition_sizes | tail -1)
	[[ -n "$size" ]] || { skip "largest partition" "no partitions"; return 0; }
	id=$(partition_ids "$size" | head -1)
	delete_workload fm-largest
	run_partition_workload fm-largest "$size" "$id" "largest partition: $size GPUs, id=$id" || true
	delete_workload fm-largest
	fmpm_list "largest partition: after deactivating partition $id"
}

cmd_test_plugin_restart() {
	local id name=fm-plugin-restart old new
	id=$(partition_ids 2 | head -1)
	[[ -n "$id" ]] || { skip "plugin restart" "no size-2 partitions"; return 0; }
	delete_workload "$name"
	run_partition_workload "$name" 2 "$id" "plugin restart: before restart" || { delete_workload "$name"; return 0; }

	old=$(plugin_pod)
	kc delete -n "$DRA_NS" "$old" --wait=true >/dev/null
	if ! new=$(wait_plugin_ready); then
		fail "plugin restart: plugin Ready after restart"
		return 0
	fi
	pass "plugin restart: plugin Ready after restart ($new)"
	kc logs -n "$DRA_NS" "$new" -c gpus >"$OUT_DIR/plugin-after-restart.log" 2>&1 || true

	check_workload "$name" 2 "plugin restart: running workload unaffected" || true
	delete_workload "$name"
	run_partition_workload "${name}-2" 2 "$id" "plugin restart: partition $id reusable after restart" || true
	delete_workload "${name}-2"
	check_taints
}

cmd_all() {
	if ! cmd_preflight; then
		log "Preflight failed; fix the failures above before running workload tests"
		return 0
	fi
	cmd_list_partitions
	cmd_test_single
	cmd_test_all_sizes
	cmd_test_cross_partition
	cmd_test_partition_switch
	cmd_test_largest
	cmd_test_plugin_restart
}

# ---------------------------------------------------------------------------
# Disruptive operations
# ---------------------------------------------------------------------------

cmd_enable_gates() {
	confirm "helm upgrade $DRA_RELEASE with ${GROUP_A_GATES[*]} enabled (restarts the GPU kubelet plugin)?" || die "aborted"
	local args=() g
	for g in "${GROUP_A_GATES[@]}"; do
		args+=(--set "featureGates.${g}=true")
	done
	args+=(--set featureGates.PassthroughSupport=false --set featureGates.MPSSupport=false)
	helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" -f "$DRA_VALUES" "${args[@]}" --wait
	wait_plugin_ready >/dev/null || die "GPU kubelet plugin not Ready"
	pass "enable-gates: helm upgrade done"
}

wait_driver_rollout() {
	local old="$1" deadline=$((SECONDS + DRIVER_TIMEOUT)) pod state
	log "Waiting up to ${DRIVER_TIMEOUT}s for the driver pod on $NODE to be replaced and Ready"
	local ds misscheduled
	ds=$(kc get -n "$GPUOP_NS" "${old:-pod/none}" -o jsonpath='{.metadata.ownerReferences[0].name}' 2>/dev/null || true)
	while ((SECONDS < deadline)); do
		# The GPU Operator upgrade controller refuses to roll the driver while any
		# driver pod runs on a node the DaemonSet no longer targets (for example,
		# a node tainted after the pod started).
		if [[ -n "$ds" ]]; then
			misscheduled=$(kc get ds -n "$GPUOP_NS" "$ds" -o jsonpath='{.status.numberMisscheduled}' 2>/dev/null || true)
			if [[ "${misscheduled:-0}" != "0" ]]; then
				log "Driver DaemonSet $ds has $misscheduled misscheduled pod(s); the upgrade controller will not roll it."
				log "Fix the node taints or $DRIVER_CR tolerations, or delete the driver pod on $NODE manually (updateStrategy OnDelete)."
				return 1
			fi
		fi
		pod=$(driver_pod || true)
		state=$(kc get "$DRIVER_CR" -o jsonpath='{.status.state}' 2>/dev/null || true)
		if [[ -n "$pod" && "$pod" != "$old" && "$state" == "ready" ]] &&
			kc wait -n "$GPUOP_NS" --for=condition=Ready "$pod" --timeout=10s >/dev/null 2>&1; then
			log "Driver pod $pod Ready, $DRIVER_CR state=$state"
			return 0
		fi
		sleep 15
	done
	return 1
}

# Restarts the plugin so it re-runs Fabric Manager detection against the new driver.
restart_plugin() {
	local pod
	if ! kc get ds -n "$DRA_NS" -o name 2>/dev/null | grep -q kubelet-plugin; then
		log "DRA driver not installed in $DRA_NS; nothing to restart"
		return 0
	fi
	pod=$(plugin_pod || true)
	[[ -n "$pod" ]] && kc delete -n "$DRA_NS" "$pod" --wait=true >/dev/null
	wait_plugin_ready >/dev/null
}

set_driver_env() {
	local name="$1" value="$2" env
	env=$(kc get "$DRIVER_CR" -o json | jq -c --arg n "$name" --arg v "$value" \
		"[(($(driver_env_path)) // [])[] | select(.name != \$n)] + [{name: \$n, value: \$v}]")
	if [[ "$DRIVER_CR" == nvidiadriver/* ]]; then
		kc patch "$DRIVER_CR" --type merge -p "{\"spec\":{\"env\":${env}}}" >/dev/null
	else
		kc patch "$DRIVER_CR" --type merge -p "{\"spec\":{\"driver\":{\"env\":${env}}}}" >/dev/null
	fi
}

cmd_fm_mode() {
	local mode="$1" old
	[[ "$mode" == "0" || "$mode" == "1" ]] || die "fm-mode takes 0 or 1"
	confirm "Set NVFM_CONFIG_FABRIC_MODE=$mode on $DRIVER_CR? This restarts the GPU driver on every node it targets." || die "aborted"
	old=$(driver_pod || true)
	set_driver_env NVFM_CONFIG_FABRIC_MODE "$mode"
	set_driver_env NVFM_CONFIG_FM_CMD_UNIX_SOCKET_PATH "$FM_SOCKET"
	if ! wait_driver_rollout "$old"; then
		fail "fm-mode $mode: driver rollout" "timed out"
		return 1
	fi
	restart_plugin || { fail "fm-mode $mode: plugin Ready"; return 1; }
	pass "fm-mode $mode: driver and plugin Ready"
}

cmd_test_mode_revert() {
	cmd_fm_mode 0 || return 0
	delete_workload fm-mode0-single
	render_plain_workload fm-mode0-single 1 | apply_manifest fm-mode0-single
	if wait_ready fm-mode0-single; then
		check_workload fm-mode0-single 1 "FABRIC_MODE=0: single GPU" || true
	else
		fail "FABRIC_MODE=0: single GPU pod Ready"
	fi
	delete_workload fm-mode0-single

	local n
	n=$(gpu_count)
	delete_workload fm-mode0-multi
	render_plain_workload fm-mode0-multi "$n" | apply_manifest fm-mode0-multi
	if wait_ready fm-mode0-multi; then
		check_workload fm-mode0-multi "$n" "FABRIC_MODE=0: $n-GPU connectivity" || true
	else
		fail "FABRIC_MODE=0: $n-GPU pod Ready"
	fi
	delete_workload fm-mode0-multi

	cmd_fm_mode 1 || return 0
	cmd_preflight || true
}

cmd_test_driver_restart() {
	local id name=fm-driver-restart old
	id=$(partition_ids 2 | head -1)
	[[ -n "$id" ]] || { skip "driver restart" "no size-2 partitions"; return 0; }
	confirm "Restart the GPU driver container via $DRIVER_CR env change?" || die "aborted"
	delete_workload "$name"
	run_partition_workload "$name" 2 "$id" "driver restart: workload before restart" || true

	old=$(driver_pod || true)
	set_driver_env FM_TEST_RESTART_TOKEN "$(date +%s)"
	if ! wait_driver_rollout "$old"; then
		fail "driver restart: driver rollout" "timed out"
		return 0
	fi
	local phase
	phase=$(kc get pod -n "$TEST_NS" "$name" -o jsonpath='{.status.phase}' 2>/dev/null || echo deleted)
	info "driver restart: workload pod after restart: $phase"
	delete_workload "$name"

	wait_plugin_ready >/dev/null || { fail "driver restart: plugin Ready"; return 0; }
	pass "driver restart: plugin Ready"
	run_partition_workload "${name}-2" 2 "$id" "driver restart: new workload runs" || true
	delete_workload "${name}-2"
	cmd_preflight || true
}

cmd_test_fm_restart() {
	local id name=fm-fm-restart
	if [[ -z "$FM_RESTART_CMD" ]]; then
		skip "fm restart" "set FM_RESTART_CMD, e.g. 'ssh $NODE sudo systemctl restart nvidia-fabricmanager' (pre-installed driver)"
		return 0
	fi
	id=$(partition_ids 2 | head -1)
	[[ -n "$id" ]] || { skip "fm restart" "no size-2 partitions"; return 0; }
	confirm "Run '$FM_RESTART_CMD' with a workload running?" || die "aborted"
	delete_workload "$name"
	run_partition_workload "$name" 2 "$id" "fm restart: workload before restart" || { delete_workload "$name"; return 0; }

	bash -c "$FM_RESTART_CMD"
	sleep 30
	check_workload "$name" 2 "fm restart: running workload not disrupted" || true
	delete_workload "$name"
	fmpm_list "fm restart: partitions after restart"
	run_partition_workload "${name}-2" 2 "$id" "fm restart: new workload runs" || true
	delete_workload "${name}-2"
}

cmd_verify_after_reboot() {
	wait_plugin_ready >/dev/null || { fail "after reboot: plugin Ready"; return 0; }
	pass "after reboot: plugin Ready"
	local pods
	pods=$(kc get pods -n "$TEST_NS" -l app=fm-partitioning-test -o name 2>/dev/null || true)
	info "after reboot: test pods present: ${pods:-none}"
	cmd_preflight || true
	cmd_test_partition 2
}

cmd_cleanup() {
	kc delete pod -n "$TEST_NS" -l app=fm-partitioning-test --ignore-not-found --wait=true >/dev/null || true
	kc delete resourceclaimtemplate -n "$TEST_NS" -l app=fm-partitioning-test --ignore-not-found >/dev/null || true
	log "Cleaned up test workloads in $TEST_NS"
}

# ---------------------------------------------------------------------------

main() {
	if [[ "${1:-}" == "-y" ]]; then
		ASSUME_YES=1
		shift
	fi
	local cmd="${1:-}"
	[[ -n "$cmd" ]] || { sed -n '2,40p' "$0"; exit 1; }
	shift

	mkdir -p "$OUT_DIR"
	for bin in kubectl jq helm; do
		command -v "$bin" >/dev/null || die "$bin not found"
	done
	log "KUBECONFIG=$KUBECONFIG context=$(kubectl config current-context)"
	resolve_driver_cr
	[[ "$cmd" == fm-mode || "$cmd" == enable-gates ]] && NODE="${NODE:-$(kc get nodes -l nvidia.com/gpu.present=true -o jsonpath='{.items[0].metadata.name}')}"
	resolve_node
	[[ "$cmd" == preflight || "$cmd" == list-partitions ]] || ensure_test_ns

	case "$cmd" in
	preflight) cmd_preflight || true ;;
	list-partitions) cmd_list_partitions ;;
	test-single) cmd_test_single ;;
	test-partition) cmd_test_partition "${1:?size required}" ;;
	test-all-sizes) cmd_test_all_sizes ;;
	test-cross-partition) cmd_test_cross_partition ;;
	test-partition-switch) cmd_test_partition_switch ;;
	test-largest) cmd_test_largest ;;
	test-plugin-restart) cmd_test_plugin_restart ;;
	all) cmd_all ;;
	enable-gates) cmd_enable_gates ;;
	fm-mode) cmd_fm_mode "${1:?mode required}" ;;
	test-mode-revert) cmd_test_mode_revert ;;
	test-driver-restart) cmd_test_driver_restart ;;
	test-fm-restart) cmd_test_fm_restart ;;
	verify-after-reboot) cmd_verify_after_reboot ;;
	cleanup) cmd_cleanup ;;
	*) die "unknown command: $cmd" ;;
	esac

	summary
	exit "$FAILED"
}

main "$@"
