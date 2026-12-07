#!/usr/bin/env bash
#
# FabricManagerPartitioning test runner for VFIO passthrough (vfio.gpu.nvidia.com)
# workloads and KubeVirt VMs.
#
# Implements the VFIO and KubeVirt cases of the FabricManagerPartitioning test
# plan. Needs the group B gates (PassthroughSupport, FabricManagerPartitioning).
#
# KubeVirt must already be installed with the Root and GPUsWithDRA feature
# gates. Commands that start VMs check this first and abort if it isn't.
#
# Usage: ./fm-vfio-kubevirt-test.sh [-y] <command> [args]
#
# Read-only:
#   preflight              Check gates, IOMMU, Fabric Manager, VFIO partition attributes, KubeVirt
#   list-partitions        Show partitions, members, and their last Fabric Manager state
#
# Workload tests (create and delete pods and VMs in $TEST_NS):
#   test-vfio-pod <size>   VFIO pod on a size-<size> partition: vfio-pci bind, partition activation, release
#   test-vfio-all-sizes    test-vfio-pod for each published partition size
#   test-cross-partition   2 VFIO GPUs from different size-2 partitions; expect Prepare to fail cleanly
#   test-vm <size>         KubeVirt VM on a size-<size> partition; guest driver and nvbandwidth
#   test-partition-switch  1-GPU partition on GPU-A, then a 2-GPU partition VM with GPU-A
#   test-largest           VM on the largest partition, then activate another partition
#   test-mixed             VFIO VM on one size-4 partition and a GPU pod on the other at once
#   test-plugin-restart    Restart the GPU kubelet plugin with a VM on an active partition
#   test-launcher-delete   Force-delete the virt-launcher pod of a VM with an active partition
#   all                    preflight + every workload test above
#
# Disruptive:
#   enable-gates           helm upgrade the DRA driver with the group B gates on
#   restore-gates          helm upgrade the DRA driver back to the gates saved by enable-gates
#   fm-mode <0|1>          Set NVFM_CONFIG_FABRIC_MODE on the driver CR and wait (restarts the driver)
#   test-mode-switch       FABRIC_MODE=0, then 1, then VFIO and GPU partition workloads
#
#   cleanup                Delete all test VMs, pods, and claim templates
#
# GUEST_MODE=full (default) installs the NVIDIA driver in each VM and runs
# nvbandwidth there (about 15 minutes per VM). GUEST_MODE=lspci only checks that
# the guest sees the GPUs.
#
# -y skips confirmation prompts for disruptive commands.

set -euo pipefail

export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/h200-config}"

DRA_NS="${DRA_NS:-dra-driver-nvidia-gpu}"
DRA_RELEASE="${DRA_RELEASE:-dra-driver-nvidia-gpu}"
DRA_CHART="${DRA_CHART:-./deployments/helm/dra-driver-nvidia-gpu}"
GPUOP_NS="${GPUOP_NS:-gpu-operator}"
NVIDIADRIVER="${NVIDIADRIVER:-default}"
CLUSTERPOLICY="${CLUSTERPOLICY:-cluster-policy}"
DRIVER_CR=""
DRIVER_CONTAINER="${DRIVER_CONTAINER:-nvidia-driver-ctr}"
FM_SOCKET="${FM_SOCKET:-/run/nvidia-fabricmanager/socket}"
FM_LOG="${FM_LOG:-/var/log/fabricmanager.log}"
FM_CFG="${FM_CFG:-/usr/share/nvidia/nvswitch/fabricmanager.cfg}"
KUBEVIRT_NS="${KUBEVIRT_NS:-kubevirt}"
TEST_NS="${TEST_NS:-fm-vfio-test}"
PULL_SECRET="${PULL_SECRET:-ngc-secret}"
PULL_SECRET_SRC_NS="${PULL_SECRET_SRC_NS:-$DRA_NS}"
NVBW_IMAGE="${NVBW_IMAGE:-nvcr.io/nvidia/nv-mission-control/nvbandwidth:1.8.0}"
NVBW_BIN="${NVBW_BIN:-/usr/local/bin/nvbandwidth}"
VM_IMAGE="${VM_IMAGE:-quay.io/containerdisks/fedora:44}"
VM_MEMORY="${VM_MEMORY:-64Gi}"
VM_CPUS="${VM_CPUS:-16}"
VM_DATA_DISK="${VM_DATA_DISK:-100Gi}"
VM_FIRMWARE="${VM_FIRMWARE:-bios}"
GUEST_MODE="${GUEST_MODE:-full}"
GUEST_DRIVER_VERSION="${GUEST_DRIVER_VERSION:-}"
GUEST_NVBW_IMAGE="${GUEST_NVBW_IMAGE:-docker.io/gilbertfl/nvbandwidth:latest}"
POD_TIMEOUT="${POD_TIMEOUT:-600}"
PREPARE_FAIL_TIMEOUT="${PREPARE_FAIL_TIMEOUT:-180}"
RELEASE_TIMEOUT="${RELEASE_TIMEOUT:-300}"
VM_BOOT_TIMEOUT="${VM_BOOT_TIMEOUT:-900}"
GUEST_SETUP_TIMEOUT="${GUEST_SETUP_TIMEOUT:-2700}"
DRIVER_TIMEOUT="${DRIVER_TIMEOUT:-1800}"
NODE="${NODE:-}"
OUT_DIR="${OUT_DIR:-./fm-vfio-test-results/$(date +%Y%m%d-%H%M%S)}"
ASSUME_YES="${ASSUME_YES:-0}"

# KubeVirt GPUsWithDRA reads the VFIO device's pciBusID from the KEP-5304
# metadata file that DeviceMetadata generates.
GROUP_B_ON=(PassthroughSupport FabricManagerPartitioning DeviceMetadata)
GROUP_B_OFF=(DynamicMIG NVMLDeviceHealthCheck MPSSupport)
KUBEVIRT_GATES=(Root GPUsWithDRA)
FM_DISABLED_PATTERN='disabling Fabric Manager partitioning'

TOPO=""
SSH_KEY=""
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

# check <label> <command...>: pass or fail on the command's exit status.
check() {
	local label="$1"
	shift
	if "$@"; then pass "$label"; else fail "$label"; fi
}

kc() { kubectl "$@"; }

# ---------------------------------------------------------------------------
# Cluster lookups
# ---------------------------------------------------------------------------

resolve_node() {
	if [[ -z "$NODE" ]]; then
		NODE=$(kc get resourceslices -o json |
			jq -r '[.items[] | select(.spec.driver=="gpu.nvidia.com") | .spec.nodeName] | unique | .[0] // empty')
		[[ -n "$NODE" ]] || NODE=$(kc get nodes -l nvidia.com/gpu.present=true -o jsonpath='{.items[0].metadata.name}')
		[[ -n "$NODE" ]] || die "no GPU node found; set NODE"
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

# Runs a shell command on the host through the GPU Operator driver container,
# which mounts the host /sys and owns the Fabric Manager log.
driver_exec() {
	local pod
	pod=$(driver_pod)
	[[ -n "$pod" ]] || return 1
	kc exec -n "$GPUOP_NS" "$pod" -c "$DRIVER_CONTAINER" -- sh -c "$1"
}

pci_driver() {
	driver_exec "basename \$(readlink /sys/bus/pci/devices/$1/driver) 2>/dev/null || echo none" | tr -d '\r'
}

persistence_mode() {
	driver_exec "nvidia-smi -i $1 --query-gpu=persistence_mode --format=csv,noheader" 2>/dev/null | tr -d '\r'
}

# Host processes with a GPU device node (/dev/nvidia<N>) open, one "pid cmd: nodes"
# line each. Containers open their own copy of the node, which the plugin's
# fuser check on the driver root's node doesn't see.
gpu_holders() {
	driver_exec 'for f in /proc/[0-9]*/fd/*; do
		l=$(readlink "$f" 2>/dev/null) || continue
		case "$l" in */dev/nvidia[0-9]*) ;; *) continue ;; esac
		p=${f#/proc/}; p=${p%%/*}
		echo "$p $(tr "\0" " " </proc/$p/cmdline 2>/dev/null | cut -d" " -f1) ${l##*/}"
	done' 2>/dev/null |
		sort -u -k1,1n -k3,3V |
		awk '{k=$1" "$2; n[k]=n[k] (n[k] ? "," : "") $3} END {for (k in n) print k": "n[k]}' | sort -n
}

# Aborts when a host process holds a GPU open. Unbinding such a GPU from nvidia
# hangs in the kernel ("Attempting to remove device ... with non-zero usage
# count") and leaves the GPU without a driver until the process exits.
require_gpus_free() {
	local holders h
	holders=$(gpu_holders)
	[[ -z "$holders" ]] && return 0
	while read -r h; do
		log "WARNING: GPU in use on $NODE by $h"
	done <<<"$holders"
	log "WARNING: VFIO passthrough unbinds GPUs from nvidia; stop these processes first. For the"
	log "WARNING: GPU Operator dcgm-exporter: kubectl label node $NODE nvidia.com/gpu.deploy.dcgm-exporter=false"
	die "GPUs are held open on $NODE; aborting"
}

host_driver_version() {
	driver_exec "nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1" | tr -d '\r '
}

# ---------------------------------------------------------------------------
# Topology
#
# One JSON object per physical GPU, merged from its gpu and vfio devices:
# {pci, gpu, vfio, module, partitions: {"<size>": <id>}}. Captured once at
# startup, because a device's siblings are hidden while it is allocated.
# ---------------------------------------------------------------------------

slice_devices_json() {
	kc get resourceslices -o json | jq -c --arg node "$NODE" '
		.items[]
		| select(.spec.driver=="gpu.nvidia.com" and .spec.nodeName==$node)
		| .spec.devices[]?
		| select(.attributes.type.string == "gpu" or .attributes.type.string == "vfio")
		| {name, type: .attributes.type.string,
		   pci: .attributes["resource.kubernetes.io/pciBusID"].string,
		   module: (.attributes.gpuModuleID.int // null),
		   partitions: ([.attributes | to_entries[]
		                 | select(.key|test("^partition[0-9]+$"))
		                 | {key: (.key|ltrimstr("partition")), value: .value.int}]
		                | from_entries)}'
}

capture_topology() {
	TOPO="$OUT_DIR/topology.jsonl"
	slice_devices_json | jq -sc '
		group_by(.pci)[]
		| {pci: .[0].pci,
		   gpu: ((map(select(.type=="gpu")) | .[0].name) // null),
		   vfio: ((map(select(.type=="vfio")) | .[0].name) // null),
		   module: ([.[].module | select(. != null)] | .[0]),
		   partitions: (map(.partitions) | add)}' >"$TOPO"
}

topo() { jq -rs "$@" "$TOPO"; }

partition_sizes() { topo '[.[].partitions | keys[]] | unique | map(tonumber) | sort | .[]'; }
partition_ids()   { topo --arg s "$1" '[.[].partitions[$s] // empty] | unique | sort | .[]'; }
partition_pcis()  { topo --arg s "$1" --argjson id "$2" '[.[] | select(.partitions[$s] == $id) | .pci] | sort | .[]'; }
partition_members() {
	topo --arg s "$1" --argjson id "$2" '[.[] | select(.partitions[$s] == $id) | .module] | sort | map(tostring) | join(",")'
}
pci_of_module()   { topo --argjson m "$1" '.[] | select(.module == $m) | .pci'; }
partition_of_pci() { topo --arg p "$1" --arg s "$2" '.[] | select(.pci == $p) | .partitions[$s] // empty'; }
gpu_count()       { topo 'length'; }

# PCI bus IDs of the devices allocated to the first claim of <pod>.
claim_pcis() {
	local pod="$1" claim devices
	claim=$(kc get pod -n "$TEST_NS" "$pod" -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}')
	[[ -n "$claim" ]] || return 0
	devices=$(kc get resourceclaim -n "$TEST_NS" "$claim" -o json | jq -c '[.status.allocation.devices.results[]?.device]')
	topo --argjson d "$devices" '[.[] | select((.vfio as $v | $d | index($v)) or (.gpu as $g | $d | index($g))) | .pci] | sort | .[]'
}

gpu_device_published() {
	slice_devices_json | jq -e --arg p "$1" 'select(.type=="gpu" and .pci==$p)' >/dev/null
}

# ---------------------------------------------------------------------------
# Fabric Manager log
#
# The driver container has no fmpm, so partition state comes from the
# "NodeId 0 partition id <id> is activated|deactivated" lines in $FM_LOG.
# ---------------------------------------------------------------------------

fm_mark() { driver_exec "wc -l < $FM_LOG" | tr -d '\r '; }

fm_since() { driver_exec "tail -n +$(($1 + 1)) $FM_LOG"; }

fm_event_since() {
	local mark="$1" id="$2" event="$3" out
	out=$(fm_since "$mark")
	grep -q "partition id $id is $event" <<<"$out"
}

fm_last_state() {
	driver_exec "grep -E 'partition id [0-9]+ is (activated|deactivated)' $FM_LOG" |
		sed -E 's/.*partition id ([0-9]+) is ([a-z]+).*/\1 \2/' |
		awk '{s[$1]=$2} END {for (i in s) print i, s[i]}' | sort -n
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

# One request per GPU (gpu0..gpuN-1) so each maps to one entry in the VM's
# domain.devices.gpus. <selectors> is one CEL expression per request, and
# <match> is the attribute all requests must share (empty for none).
render_vfio_claim() {
	local name="$1" match="$2"
	shift 2
	cat <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-vfio-test
spec:
  spec:
    devices:
      config:
      - opaque:
          driver: gpu.nvidia.com
          parameters:
            apiVersion: resource.nvidia.com/v1beta1
            kind: VfioDeviceConfig
            iommu:
              backendPolicy: LegacyOnly
              enableAPIDevice: true
      requests:
EOF
	local i=0 sel names=""
	for sel in "$@"; do
		names+="${names:+,}gpu${i}"
		cat <<EOF
      - name: gpu${i}
        exactly:
          deviceClassName: vfio.gpu.nvidia.com
          allocationMode: ExactCount
          count: 1
EOF
		if [[ -n "$sel" ]]; then
			cat <<EOF
          selectors:
          - cel:
              expression: ${sel}
EOF
		fi
		i=$((i + 1))
	done
	if [[ -n "$match" ]]; then
		printf '      constraints:\n      - requests: [%s]\n        matchAttribute: %s\n' "$names" "$match"
	fi
}

# <size> VFIO GPUs that all belong to size-<size> partition <id>.
render_partition_claim() {
	local name="$1" size="$2" id="$3" sels=() i
	for ((i = 0; i < size; i++)); do
		sels+=("device.attributes[\"gpu.nvidia.com\"].partition${size} == ${id}")
	done
	render_vfio_claim "$name" "gpu.nvidia.com/partition${size}" "${sels[@]}"
}

render_vfio_pod() {
	local name="$1"
	cat <<EOF
---
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-vfio-test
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

# Full-GPU (gpu.nvidia.com) nvbandwidth pod on size-<size> partition <id>.
render_gpu_partition_workload() {
	local name="$1" size="$2" id="$3"
	cat <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-vfio-test
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.nvidia.com
          allocationMode: ExactCount
          count: ${size}
          selectors:
          - cel:
              expression: device.attributes["gpu.nvidia.com"].partition${size} == ${id}
      constraints:
      - requests: ["gpu"]
        matchAttribute: gpu.nvidia.com/partition${size}
EOF
	render_vfio_pod "$name"
}

render_firmware() {
	[[ "$VM_FIRMWARE" == efi ]] || return 0
	cat <<EOF
    firmware:
      bootloader:
        efi:
          secureBoot: false
EOF
}

# KubeVirt VMI with <count> GPUs from claim template <name>. The data disk holds
# container images and the dnf cache, because the container disk root is ~5 GB.
render_vmi() {
	local name="$1" count="$2" i pubkey
	pubkey=$(cat "${SSH_KEY}.pub")
	cat <<EOF
---
apiVersion: kubevirt.io/v1
kind: VirtualMachineInstance
metadata:
  name: ${name}
  namespace: ${TEST_NS}
  labels:
    app: fm-vfio-test
    fm-vfio-vm: ${name}
spec:
  nodeSelector:
    kubernetes.io/hostname: ${NODE}
  resourceClaims:
  - name: gpus
    resourceClaimTemplateName: ${name}
  domain:
    cpu:
      cores: ${VM_CPUS}
    memory:
      guest: ${VM_MEMORY}
    resources:
      requests:
        memory: ${VM_MEMORY}
$(render_firmware)
    devices:
      logSerialConsole: true
      gpus:
EOF
	for ((i = 0; i < count; i++)); do
		printf '      - name: gpu%d\n        claimName: gpus\n        requestName: gpu%d\n' "$i" "$i"
	done
	cat <<EOF
      disks:
      - name: containerdisk
        disk:
          bus: virtio
      - name: cloudinitdisk
        disk:
          bus: virtio
      - name: datadisk
        serial: data
        disk:
          bus: virtio
  volumes:
  - name: containerdisk
    containerDisk:
      image: ${VM_IMAGE}
  - name: datadisk
    emptyDisk:
      capacity: ${VM_DATA_DISK}
  - name: cloudinitdisk
    cloudInitNoCloud:
      userData: |-
        #cloud-config
        user: fedora
        password: fedora
        chpasswd:
          expire: false
        ssh_pwauth: true
        ssh_authorized_keys:
        - ${pubkey}
EOF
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
	kc delete vmi -n "$TEST_NS" "$name" --ignore-not-found --wait=true --timeout=300s >/dev/null 2>&1 || true
	kc delete pod -n "$TEST_NS" "$name" --ignore-not-found --wait=true --timeout=300s >/dev/null || true
	kc wait -n "$TEST_NS" --for=delete pod -l "fm-vfio-vm=$name" --timeout=300s >/dev/null 2>&1 || true
	kc delete resourceclaimtemplate -n "$TEST_NS" "$name" --ignore-not-found >/dev/null || true
}

dump_pod() {
	local pod="$1"
	{
		kc describe pod -n "$TEST_NS" "$pod"
		kc get resourceclaims -n "$TEST_NS" -o yaml
		kc logs -n "$DRA_NS" "$(plugin_pod)" -c gpus --since=15m
	} >"$OUT_DIR/${pod}.describe.txt" 2>&1 || true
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

restart_plugin() {
	local pod
	pod=$(plugin_pod || true)
	[[ -n "$pod" ]] && kc delete -n "$DRA_NS" "$pod" --wait=true >/dev/null
	wait_plugin_ready
}

# Checks that <pcis> are passed through and size-<size> partition <id> was
# activated after <mark>.
verify_active() {
	local label="$1" pcis="$2" id="$3" mark="$4" p bad=""
	for p in $pcis; do
		[[ "$(pci_driver "$p")" == vfio-pci ]] || bad+=" $p=$(pci_driver "$p")"
	done
	if [[ -z "$bad" ]]; then
		pass "$label: GPUs $(tr '\n' ' ' <<<"$pcis")bound to vfio-pci"
	else
		fail "$label: GPUs bound to vfio-pci" "${bad# }"
	fi
	bad=""
	for p in $pcis; do
		gpu_device_published "$p" && bad+=" $p"
	done
	if [[ -z "$bad" ]]; then
		pass "$label: gpu devices of the passed-through GPUs hidden from the ResourceSlice"
	else
		fail "$label: gpu devices hidden from the ResourceSlice" "still published:${bad}"
	fi
	if fm_event_since "$mark" "$id" activated; then
		pass "$label: Fabric Manager activated partition $id"
	else
		fail "$label: Fabric Manager activated partition $id" "no activation in $FM_LOG"
	fi
}

# Checks that <pcis> are back on nvidia, their gpu devices are published again,
# persistence mode is on, and partition <id> was deactivated after <mark>.
verify_released() {
	local label="$1" pcis="$2" id="$3" mark="$4" p deadline=$((SECONDS + RELEASE_TIMEOUT)) bad
	while :; do
		bad=""
		for p in $pcis; do
			[[ "$(pci_driver "$p")" == nvidia ]] || bad+=" $p=$(pci_driver "$p")"
			gpu_device_published "$p" || bad+=" $p:gpu-device-missing"
		done
		[[ -z "$bad" ]] && break
		((SECONDS < deadline)) || break
		sleep 10
	done
	if [[ -z "$bad" ]]; then
		pass "$label: GPUs rebound to nvidia and gpu devices published again"
	else
		fail "$label: GPUs rebound to nvidia and gpu devices published again" "${bad# }"
	fi
	bad=""
	for p in $pcis; do
		[[ "$(persistence_mode "$p")" == Enabled ]] || bad+=" $p"
	done
	if [[ -z "$bad" ]]; then
		pass "$label: persistence mode restored"
	else
		fail "$label: persistence mode restored" "disabled on${bad}"
	fi
	if [[ -n "$id" ]]; then
		if fm_event_since "$mark" "$id" deactivated; then
			pass "$label: Fabric Manager deactivated partition $id"
		else
			fail "$label: Fabric Manager deactivated partition $id" "no deactivation in $FM_LOG"
		fi
	fi
}

# Runs a VFIO pod on size-<size> partition <id>; leaves it running when <keep> is set.
run_vfio_pod() {
	local name="$1" size="$2" id="$3" label="$4" keep="${5:-}" mark pcis want groups
	delete_workload "$name"
	mark=$(fm_mark)
	{ render_partition_claim "$name" "$size" "$id"; render_vfio_pod "$name"; } | apply_manifest "$name"
	if ! wait_ready "$name"; then
		fail "$label: pod Ready" "see ${name}.describe.txt"
		delete_workload "$name"
		return 1
	fi
	pcis=$(claim_pcis "$name")
	want=$(partition_pcis "$size" "$id")
	if [[ "$pcis" == "$want" ]]; then
		pass "$label: allocated the $size GPUs of partition$size=$id"
	else
		fail "$label: allocated the $size GPUs of partition$size=$id" "got $(tr '\n' ' ' <<<"$pcis")want $(tr '\n' ' ' <<<"$want")"
	fi
	groups=$(kc exec -n "$TEST_NS" "$name" -- sh -c 'ls /dev/vfio' 2>/dev/null | grep -c '^[0-9]' || true)
	if [[ "$groups" == "$size" ]]; then
		pass "$label: container has $size VFIO groups"
	else
		fail "$label: container has $size VFIO groups" "saw $groups"
	fi
	verify_active "$label" "$pcis" "$id" "$mark"
	[[ -n "$keep" ]] && return 0
	mark=$(fm_mark)
	delete_workload "$name"
	verify_released "$label: after delete" "$pcis" "$id" "$mark"
}

# ---------------------------------------------------------------------------
# VM helpers
# ---------------------------------------------------------------------------

# Prints one line per reason KubeVirt can't run the VFIO VMs; prints nothing when
# it can.
kubevirt_problems() {
	local kv g handler
	if ! kv=$(kc get kubevirt -n "$KUBEVIRT_NS" kubevirt -o json 2>/dev/null); then
		echo "no KubeVirt CR kubevirt in namespace $KUBEVIRT_NS"
		return 0
	fi
	jq -r 'select(.status.phase != "Deployed") | "KubeVirt phase is \(.status.phase // "unknown"), want Deployed"' <<<"$kv"
	jq -r 'select(([.status.conditions[]? | select(.type=="Available" and .status=="True")] | length) == 0)
		| "KubeVirt condition Available is not True"' <<<"$kv"
	for g in "${KUBEVIRT_GATES[@]}"; do
		jq -e --arg g "$g" '(.spec.configuration.developerConfiguration.featureGates // []) | index($g)' <<<"$kv" >/dev/null ||
			echo "KubeVirt feature gate $g not enabled in spec.configuration.developerConfiguration.featureGates"
	done
	handler=$(kc get pods -n "$KUBEVIRT_NS" -l kubevirt.io=virt-handler --field-selector "spec.nodeName=$NODE" \
		-o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
	[[ "$handler" == True ]] || echo "virt-handler is not Ready on $NODE"
	command -v virtctl >/dev/null || echo "virtctl is not installed locally (needed for SSH to the VMs)"
}

# Aborts when KubeVirt isn't set up for the VFIO VMs. The script doesn't install
# or reconfigure KubeVirt.
require_kubevirt() {
	local problems p
	problems=$(kubevirt_problems)
	[[ -z "$problems" ]] && return 0
	while read -r p; do
		log "WARNING: $p"
	done <<<"$problems"
	log "WARNING: KubeVirt must be installed in $KUBEVIRT_NS with the ${KUBEVIRT_GATES[*]} feature gates, for example:"
	log "WARNING:   kubectl patch kubevirt -n $KUBEVIRT_NS kubevirt --type merge -p '{\"spec\":{\"configuration\":{\"developerConfiguration\":{\"featureGates\":[\"Root\",\"GPUsWithDRA\"]}}}}'"
	log "WARNING: (merge with any feature gates already set)"
	die "KubeVirt is not set up for VFIO VMs; aborting"
}

ensure_ssh_key() {
	SSH_KEY="$OUT_DIR/vm-ssh-key"
	[[ -f "$SSH_KEY" ]] || ssh-keygen -q -t ed25519 -N '' -C fm-vfio-test -f "$SSH_KEY"
}

launcher_pod() {
	kc get pods -n "$TEST_NS" -l "kubevirt.io=virt-launcher,fm-vfio-vm=$1" \
		--field-selector=status.phase!=Succeeded,status.phase!=Failed -o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}

vm_ssh() {
	local name="$1"
	shift
	ssh -i "$SSH_KEY" -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
		-o LogLevel=ERROR -o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=8 \
		-o "ProxyCommand=virtctl port-forward --stdio=true vmi/${name}.${TEST_NS} 22" \
		"fedora@${name}" "$@"
}

wait_vmi_running() {
	local name="$1"
	if kc wait -n "$TEST_NS" "vmi/$name" --for=jsonpath='{.status.phase}'=Running --timeout="${VM_BOOT_TIMEOUT}s" >/dev/null 2>&1; then
		return 0
	fi
	{
		kc get vmi -n "$TEST_NS" "$name" -o yaml
		kc get events -n "$TEST_NS" --sort-by=.lastTimestamp
	} >"$OUT_DIR/${name}.vmi.txt" 2>&1 || true
	local launcher
	launcher=$(launcher_pod "$name")
	[[ -n "$launcher" ]] && dump_pod "$launcher"
	return 1
}

wait_ssh() {
	local name="$1" timeout="${2:-$VM_BOOT_TIMEOUT}" deadline
	deadline=$((SECONDS + timeout))
	while ((SECONDS < deadline)); do
		vm_ssh "$name" true </dev/null >/dev/null 2>&1 && return 0
		sleep 15
	done
	save_console "$name"
	return 1
}

save_console() {
	local launcher
	launcher=$(launcher_pod "$1")
	[[ -n "$launcher" ]] || return 0
	kc logs -n "$TEST_NS" "$launcher" -c guest-console-log >"$OUT_DIR/${1}.console.txt" 2>&1 || true
}

# NVIDIA GPUs (class 0x0300 or 0x0302) visible on the guest PCI bus.
guest_gpu_count() {
	vm_ssh "$1" 'n=0; for d in /sys/bus/pci/devices/*; do
		[ "$(cat $d/vendor)" = 0x10de ] || continue
		case "$(cat $d/class)" in 0x0300*|0x0302*) n=$((n+1));; esac
	done; echo $n' </dev/null 2>/dev/null | tr -d '\r '
}

# Steps from the test plan: data disk for images, NVIDIA driver from the CUDA
# repo, NVIDIA Container Toolkit, then reboot. Podman with CDI replaces Docker.
guest_setup_script() {
	cat <<'EOF'
set -euxo pipefail
dev=/dev/disk/by-id/virtio-data
if ! mountpoint -q /mnt/data; then
  blkid "$dev" >/dev/null || mkfs.ext4 -q -F "$dev"
  mkdir -p /mnt/data
  grep -q ' /mnt/data ' /etc/fstab || echo "$dev /mnt/data ext4 defaults,noatime 0 2" >>/etc/fstab
  mount /mnt/data
fi
for d in /var/lib/containers /var/cache/libdnf5; do
  mkdir -p "/mnt/data$d" "$d"
  grep -q " $d none bind" /etc/fstab || echo "/mnt/data$d $d none bind 0 0" >>/etc/fstab
  mountpoint -q "$d" || mount --bind "/mnt/data$d" "$d"
done
fv=$(rpm -E %fedora)
curl -fsSL "https://developer.download.nvidia.com/compute/cuda/repos/fedora${fv}/x86_64/cuda-fedora${fv}.repo" \
  -o /etc/yum.repos.d/cuda.repo
curl -fsSL https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo \
  -o /etc/yum.repos.d/nvidia-container-toolkit.repo
# Build against the running kernel. kernel-devel-matched pulls in a newer
# kernel that the containerdisk's bootloader does not boot into.
kver=$(uname -r)
dnf -y install "kernel-devel-$kver" kernel-headers podman pciutils
suffix=${GUEST_DRIVER_VERSION:+-$GUEST_DRIVER_VERSION}
dnf -y install "nvidia-driver-cuda$suffix" "kmod-nvidia-open-dkms$suffix" nvidia-container-toolkit
grubby --set-default "/boot/vmlinuz-$kver" || true
dkms autoinstall -k "$kver"
EOF
}

# Installs the guest driver, reboots, and checks nvidia-smi sees <count> GPUs.
guest_install() {
	local name="$1" count="$2" label="$3" seen
	log "$label: installing NVIDIA driver ${GUEST_DRIVER_VERSION:-latest} in the guest (log: ${name}.guest-setup.log)"
	if ! guest_setup_script | vm_ssh "$name" "sudo env GUEST_DRIVER_VERSION=$GUEST_DRIVER_VERSION bash -s" \
		>"$OUT_DIR/${name}.guest-setup.log" 2>&1; then
		fail "$label: guest driver install" "see ${name}.guest-setup.log"
		return 1
	fi
	vm_ssh "$name" 'sudo systemctl reboot' </dev/null >/dev/null 2>&1 || true
	sleep 30
	if ! wait_ssh "$name" "$VM_BOOT_TIMEOUT"; then
		fail "$label: guest back after reboot" "see ${name}.console.txt"
		return 1
	fi
	vm_ssh "$name" 'sudo modprobe nvidia || { sudo dkms autoinstall && sudo modprobe nvidia; }
		sudo systemctl restart nvidia-persistenced || true
		nvidia-smi; nvidia-smi -L; nvidia-smi topo -m; nvidia-smi nvlink -s' </dev/null \
		>"$OUT_DIR/${name}.guest-nvidia-smi.txt" 2>&1 || true
	seen=$(grep -E '^GPU [0-9]+: .*UUID' "$OUT_DIR/${name}.guest-nvidia-smi.txt" | sort -u | wc -l | tr -d ' ')
	if [[ "$seen" == "$count" ]]; then
		pass "$label: guest driver $(vm_ssh "$name" 'nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1' </dev/null 2>/dev/null | tr -d '\r') sees $count GPUs"
	else
		fail "$label: guest driver sees $count GPUs" "saw $seen, see ${name}.guest-nvidia-smi.txt"
		return 1
	fi
}

# Runs nvbandwidth in the guest. Peer copies across the partition need the
# NVLink fabric that Fabric Manager set up for it.
guest_nvbandwidth() {
	local name="$1" count="$2" label="$3" out test="device_to_device_memcpy_read_sm"
	((count == 1)) && test="host_to_device_memcpy_ce"
	out=$(vm_ssh "$name" "sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml >/dev/null 2>&1;
		sudo podman run --rm --device nvidia.com/gpu=all --security-opt=label=disable $GUEST_NVBW_IMAGE nvbandwidth -t $test" \
		</dev/null 2>&1 || true)
	echo "$out" >"$OUT_DIR/${name}.guest-nvbandwidth.txt"
	if grep -q 'CUDA_ERROR' <<<"$out"; then
		fail "$label: guest nvbandwidth $test" "$(grep -m1 -o 'CUDA_ERROR[A-Z_]*' <<<"$out")"
		return 1
	fi
	if ! grep -q "SUM $test" <<<"$out"; then
		fail "$label: guest nvbandwidth $test" "no SUM line, see ${name}.guest-nvbandwidth.txt"
		return 1
	fi
	pass "$label: guest nvbandwidth $test ($(grep "SUM $test" <<<"$out" | awk '{print $3}') GB/s)"
}

guest_validate() {
	local name="$1" count="$2" label="$3" seen
	if ! wait_ssh "$name"; then
		fail "$label: SSH to guest" "see ${name}.console.txt"
		return 1
	fi
	seen=$(guest_gpu_count "$name")
	if [[ "$seen" == "$count" ]]; then
		pass "$label: guest PCI bus has $count NVIDIA GPUs"
	else
		fail "$label: guest PCI bus has $count NVIDIA GPUs" "saw ${seen:-none}"
		return 1
	fi
	[[ "$GUEST_MODE" == full ]] || return 0
	guest_install "$name" "$count" "$label" || return 1
	guest_nvbandwidth "$name" "$count" "$label"
}

# Starts a VM on size-<size> partition <id> and validates it. Sets VM_PCIS and
# VM_MARK. Leaves it running when <keep> is set.
VM_PCIS=""
VM_MARK=""
run_vm() {
	local name="$1" size="$2" id="$3" label="$4" keep="${5:-}" launcher want mark
	delete_workload "$name"
	VM_PCIS=""
	VM_MARK=$(fm_mark)
	{ render_partition_claim "$name" "$size" "$id"; render_vmi "$name" "$size"; } | apply_manifest "$name"
	if ! wait_vmi_running "$name"; then
		fail "$label: VMI Running" "see ${name}.vmi.txt"
		delete_workload "$name"
		return 1
	fi
	pass "$label: VMI Running"
	launcher=$(launcher_pod "$name")
	VM_PCIS=$(claim_pcis "$launcher")
	want=$(partition_pcis "$size" "$id")
	if [[ "$VM_PCIS" == "$want" ]]; then
		pass "$label: allocated the $size GPUs of partition$size=$id"
	else
		fail "$label: allocated the $size GPUs of partition$size=$id" "got $(tr '\n' ' ' <<<"$VM_PCIS")want $(tr '\n' ' ' <<<"$want")"
	fi
	verify_active "$label" "$VM_PCIS" "$id" "$VM_MARK"
	guest_validate "$name" "$size" "$label" || true
	save_console "$name"
	[[ -n "$keep" ]] && return 0
	mark=$(fm_mark)
	delete_workload "$name"
	verify_released "$label: after VM delete" "$VM_PCIS" "$id" "$mark"
}

# ---------------------------------------------------------------------------
# Read-only checks
# ---------------------------------------------------------------------------

cmd_preflight() {
	local pod gates ok=1 g
	pod=$(plugin_pod) || true
	[[ -n "$pod" ]] || die "no GPU kubelet plugin pod on $NODE"

	gates=$(kc get -n "$DRA_NS" "$pod" -o jsonpath='{.spec.containers[?(@.name=="gpus")].env[?(@.name=="FEATURE_GATES")].value}')
	for g in "${GROUP_B_ON[@]}"; do
		if grep -q "${g}=true" <<<"$gates"; then
			pass "preflight: feature gate $g=true"
		else
			fail "preflight: feature gate $g=true" "FEATURE_GATES=$gates; run: $0 enable-gates"
			ok=0
		fi
	done
	for g in DynamicMIG NVMLDeviceHealthCheck; do
		if grep -q "${g}=true" <<<"$gates"; then
			fail "preflight: feature gate $g off (mutually exclusive with PassthroughSupport)" "FEATURE_GATES=$gates"
			ok=0
		fi
	done

	local disabled
	disabled=$(kc logs -n "$DRA_NS" "$pod" -c gpus 2>/dev/null | grep -m1 "$FM_DISABLED_PATTERN" || true)
	if [[ -n "$disabled" ]]; then
		fail "preflight: plugin keeps FabricManagerPartitioning enabled" "$(sed 's/^.*\] //' <<<"$disabled")"
		ok=0
	else
		pass "preflight: plugin keeps FabricManagerPartitioning enabled"
	fi

	if [[ -n "$(driver_exec 'pidof nv-fabricmanager || true' 2>/dev/null || true)" ]]; then
		pass "preflight: nv-fabricmanager running in driver container"
	else
		fail "preflight: nv-fabricmanager running in driver container" "no process found"
		ok=0
	fi
	local mode
	mode=$(driver_exec "grep -E '^FABRIC_MODE=' $FM_CFG" 2>/dev/null | tr -d '\r' || true)
	if [[ "$mode" == FABRIC_MODE=1 ]]; then
		pass "preflight: $FM_CFG has FABRIC_MODE=1"
	else
		fail "preflight: $FM_CFG has FABRIC_MODE=1" "${mode:-not set}; run: $0 fm-mode 1"
		ok=0
	fi

	local groups
	groups=$(driver_exec 'ls /sys/kernel/iommu_groups | wc -l' | tr -d '\r ')
	if ((groups > 0)); then
		pass "preflight: IOMMU enabled ($groups groups)"
	else
		fail "preflight: IOMMU enabled" "no IOMMU groups on $NODE"
		ok=0
	fi

	local holders h
	holders=$(gpu_holders)
	if [[ -z "$holders" ]]; then
		pass "preflight: no host process holds a GPU open"
	else
		while read -r h; do
			fail "preflight: no host process holds a GPU open" "$h"
		done <<<"$holders"
		ok=0
	fi

	local mig
	mig=$(driver_exec 'nvidia-smi --query-gpu=pci.bus_id,mig.mode.current --format=csv,noheader' | grep -v Disabled || true)
	if [[ -z "$mig" ]]; then
		pass "preflight: MIG mode disabled on every GPU"
	else
		fail "preflight: MIG mode disabled on every GPU" "$(tr '\n' ' ' <<<"$mig")"
		ok=0
	fi

	local devs n_gpu n_vfio mismatch
	devs=$(slice_devices_json)
	n_gpu=$(jq -s '[.[] | select(.type=="gpu")] | length' <<<"$devs")
	n_vfio=$(jq -s '[.[] | select(.type=="vfio")] | length' <<<"$devs")
	if ((n_vfio > 0 && n_vfio == n_gpu)); then
		pass "preflight: one vfio device per GPU ($n_vfio)"
	else
		fail "preflight: one vfio device per GPU" "$n_vfio vfio, $n_gpu gpu"
		ok=0
	fi
	mismatch=$(jq -rs '
		(map(select(.type=="gpu")) | map({key: .pci, value: .partitions}) | from_entries) as $g
		| .[] | select(.type=="vfio")
		| select((.partitions | length) == 0 or ($g[.pci] != null and .partitions != $g[.pci]))
		| "\(.name)=\(.partitions)"' <<<"$devs")
	if [[ -z "$mismatch" && "$n_vfio" -gt 0 ]]; then
		pass "preflight: vfio devices publish the same partition attributes as their GPUs: $(partition_sizes | tr '\n' ' ')"
	else
		fail "preflight: vfio devices publish partition attributes" "${mismatch:-no vfio devices}"
		ok=0
	fi

	local problems
	problems=$(kubevirt_problems)
	if [[ -z "$problems" ]]; then
		pass "preflight: KubeVirt $(kc get kubevirt -n "$KUBEVIRT_NS" kubevirt -o jsonpath='{.status.observedKubeVirtVersion}') ready for VFIO VMs (${KUBEVIRT_GATES[*]})"
	else
		while read -r p; do
			fail "preflight: KubeVirt" "$p"
		done <<<"$problems"
		ok=0
	fi
	for g in ssh ssh-keygen; do
		command -v "$g" >/dev/null || { fail "preflight: $g installed locally"; ok=0; }
	done

	info "preflight: host driver $(host_driver_version), guest driver ${GUEST_DRIVER_VERSION:-latest}, GUEST_MODE=$GUEST_MODE"
	((ok == 1))
}

cmd_list_partitions() {
	echo "GPUs on $NODE:"
	topo -c '.[]' | jq -r '"  \(.pci)  module=\(.module)  gpu=\(.gpu)  vfio=\(.vfio)  partitions=\(.partitions)"'
	local states s id
	states=$(fm_last_state)
	for s in $(partition_sizes); do
		for id in $(partition_ids "$s"); do
			echo "  partition$s id=$id modules=[$(partition_members "$s" "$id")] fm=$(awk -v i="$id" '$1==i {print $2}' <<<"$states")"
		done
	done
}

# ---------------------------------------------------------------------------
# Workload tests
# ---------------------------------------------------------------------------

cmd_test_vfio_pod() {
	local size="$1" id
	id="${PARTITION_ID:-$(partition_ids "$size" | head -1)}"
	if [[ -z "$id" ]]; then
		skip "vfio pod partition$size" "no size-$size partitions published"
		return 0
	fi
	run_vfio_pod "fm-vfio-p${size}-id${id}" "$size" "$id" \
		"vfio pod partition$size=$id modules=[$(partition_members "$size" "$id")]" || true
}

cmd_test_vfio_all_sizes() {
	local s
	for s in $(partition_sizes); do
		cmd_test_vfio_pod "$s"
	done
}

# Two VFIO GPUs from different size-2 partitions form a set that matches no
# partition. Prepare resolves the partition before unbinding any GPU, so it must
# fail with the GPUs still on nvidia and nothing activated.
cmd_test_cross_partition() {
	local ids=() id a b ma mb pa pb name=fm-vfio-cross mark msg
	while read -r id; do
		[[ -n "$id" ]] && ids+=("$id")
	done < <(partition_ids 2)
	if ((${#ids[@]} < 2)); then
		skip "cross-partition" "fewer than two size-2 partitions"
		return 0
	fi
	a=${ids[0]} b=${ids[1]}
	ma=$(partition_members 2 "$a" | cut -d, -f1)
	mb=$(partition_members 2 "$b" | cut -d, -f1)
	pa=$(pci_of_module "$ma")
	pb=$(pci_of_module "$mb")
	delete_workload "$name"
	mark=$(fm_mark)
	{
		render_vfio_claim "$name" "" \
			"device.attributes[\"gpu.nvidia.com\"].gpuModuleID == ${ma}" \
			"device.attributes[\"gpu.nvidia.com\"].gpuModuleID == ${mb}"
		render_vfio_pod "$name"
	} | apply_manifest "$name"
	local label="cross-partition: modules $ma (partition2=$a) + $mb (partition2=$b)"
	if wait_prepare_failure "$name"; then
		msg=$(kc get events -n "$TEST_NS" --field-selector "involvedObject.name=$name,reason=FailedPrepareDynamicResources" \
			-o jsonpath='{.items[0].message}')
		pass "$label: Prepare fails"
		if grep -q 'does not match any FM partition' <<<"$msg"; then
			pass "$label: error says the GPU set matches no Fabric Manager partition"
		else
			fail "$label: error says the GPU set matches no Fabric Manager partition" "$msg"
		fi
	else
		fail "$label: Prepare fails" "no FailedPrepareDynamicResources event in ${PREPARE_FAIL_TIMEOUT}s"
	fi
	local fmlog
	fmlog=$(fm_since "$mark")
	if grep -q 'is activated' <<<"$fmlog"; then
		fail "$label: no partition activated" "$(grep -m1 'is activated' <<<"$fmlog")"
	else
		pass "$label: no partition activated"
	fi
	if [[ "$(pci_driver "$pa")" == nvidia && "$(pci_driver "$pb")" == nvidia ]]; then
		pass "$label: GPUs stay on nvidia during failed Prepare"
	else
		fail "$label: GPUs stay on nvidia during failed Prepare" "$pa=$(pci_driver "$pa") $pb=$(pci_driver "$pb")"
	fi
	mark=$(fm_mark)
	delete_workload "$name"
	verify_released "$label: after delete" "$pa
$pb" "" "$mark"
	run_vfio_pod fm-vfio-cross-after 2 "$a" "cross-partition: partition2=$a usable after failed Prepare" || true
}

cmd_test_vm() {
	local size="$1" id
	id="${PARTITION_ID:-$(partition_ids "$size" | head -1)}"
	if [[ -z "$id" ]]; then
		skip "VM partition$size" "no size-$size partitions published"
		return 0
	fi
	run_vm "fm-vm-p${size}-id${id}" "$size" "$id" \
		"VM partition$size=$id modules=[$(partition_members "$size" "$id")]" || true
}

cmd_test_partition_switch() {
	local p2 members ma pa p1
	p2=$(partition_ids 2 | head -1)
	[[ -n "$p2" ]] || { skip "partition switch" "no size-2 partitions"; return 0; }
	members=$(partition_members 2 "$p2")
	ma=${members%%,*}
	pa=$(pci_of_module "$ma")
	p1=$(partition_of_pci "$pa" 1)
	[[ -n "$p1" ]] || { skip "partition switch" "module $ma has no size-1 partition"; return 0; }

	log "Partition switch: GPU-A is module $ma ($pa, partition1=$p1, partition2=$p2 [$members])"
	run_vfio_pod fm-vfio-switch-1 1 "$p1" "partition switch: 1-GPU partition $p1 on module $ma" || true
	run_vm fm-vm-switch-2 2 "$p2" "partition switch: 2-GPU partition $p2 reusing module $ma" || true
}

cmd_test_largest() {
	local size id p2
	size=$(partition_sizes | tail -1)
	[[ -n "$size" ]] || { skip "largest partition" "no partitions"; return 0; }
	id=$(partition_ids "$size" | head -1)
	run_vm "fm-vm-largest" "$size" "$id" "largest partition: $size GPUs, id=$id" || true
	p2=$(partition_ids 2 | head -1)
	[[ -n "$p2" ]] || return 0
	run_vfio_pod fm-vfio-after-largest 2 "$p2" \
		"largest partition: partition2=$p2 lists and activates after deactivating $id" || true
}

# A VFIO VM on one size-4 partition and a full-GPU pod on the other, at once.
cmd_test_mixed() {
	local ids=() id a b vm=fm-vm-mixed pod=fm-gpu-mixed out mark
	while read -r id; do
		[[ -n "$id" ]] && ids+=("$id")
	done < <(partition_ids 4)
	if ((${#ids[@]} < 2)); then
		skip "mixed VFIO and GPU" "fewer than two size-4 partitions"
		return 0
	fi
	a=${ids[0]} b=${ids[1]}
	run_vm "$vm" 4 "$a" "mixed: VFIO VM on partition4=$a" keep || { delete_workload "$vm"; return 0; }

	delete_workload "$pod"
	mark=$(fm_mark)
	render_gpu_partition_workload "$pod" 4 "$b" | apply_manifest "$pod"
	if wait_ready "$pod"; then
		pass "mixed: GPU pod on partition4=$b Ready next to the VM"
		if fm_event_since "$mark" "$b" activated; then
			pass "mixed: Fabric Manager activated partition $b while $a is active"
		else
			fail "mixed: Fabric Manager activated partition $b while $a is active"
		fi
		out=$(kc exec -n "$TEST_NS" "$pod" -- "$NVBW_BIN" -t device_to_device_memcpy_read_sm 2>&1 || true)
		echo "$out" >"$OUT_DIR/${pod}.nvbandwidth.txt"
		if grep -q 'SUM device_to_device_memcpy_read_sm' <<<"$out" && ! grep -q CUDA_ERROR <<<"$out"; then
			pass "mixed: GPU pod nvbandwidth ($(grep 'SUM device_to_device' <<<"$out" | awk '{print $3}') GB/s)"
		else
			fail "mixed: GPU pod nvbandwidth" "see ${pod}.nvbandwidth.txt"
		fi
	else
		fail "mixed: GPU pod on partition4=$b Ready" "see ${pod}.describe.txt"
	fi
	if [[ "$GUEST_MODE" == full ]]; then
		guest_nvbandwidth "$vm" 4 "mixed: VM still has NVLink with the GPU pod running" || true
	fi
	mark=$(fm_mark)
	delete_workload "$pod"
	delete_workload "$vm"
	verify_released "mixed: after delete" "$VM_PCIS" "$a" "$mark"
}

cmd_test_plugin_restart() {
	local id name=fm-vm-plugin-restart new mark launcher before after p bad=""
	id=$(partition_ids 2 | head -1)
	[[ -n "$id" ]] || { skip "plugin restart" "no size-2 partitions"; return 0; }
	run_vm "$name" 2 "$id" "plugin restart: before restart" keep || { delete_workload "$name"; return 0; }

	launcher=$(launcher_pod "$name")
	before=$(kc get pod -n "$TEST_NS" "$launcher" -o jsonpath='{.metadata.uid}')
	mark=$(fm_mark)
	if ! new=$(restart_plugin); then
		fail "plugin restart: plugin Ready after restart"
		delete_workload "$name"
		return 0
	fi
	pass "plugin restart: plugin Ready after restart ($new)"
	sleep 30
	kc logs -n "$DRA_NS" "$new" -c gpus >"$OUT_DIR/plugin-after-restart.log" 2>&1 || true

	after=$(kc get pod -n "$TEST_NS" "$launcher" -o jsonpath='{.metadata.uid}' 2>/dev/null || true)
	if [[ "$before" == "$after" && "$(kc get vmi -n "$TEST_NS" "$name" -o jsonpath='{.status.phase}')" == Running ]]; then
		pass "plugin restart: VMI still Running on the same virt-launcher pod"
	else
		fail "plugin restart: VMI still Running on the same virt-launcher pod"
	fi
	for p in $VM_PCIS; do
		[[ "$(pci_driver "$p")" == vfio-pci ]] || bad+=" $p=$(pci_driver "$p")"
	done
	if [[ -z "$bad" ]]; then pass "plugin restart: GPUs still on vfio-pci"; else fail "plugin restart: GPUs still on vfio-pci" "${bad# }"; fi
	if fm_event_since "$mark" "$id" deactivated; then
		fail "plugin restart: partition $id stays active" "deactivated during restart"
	else
		pass "plugin restart: partition $id stays active"
	fi
	if [[ "$GUEST_MODE" == full ]]; then
		guest_nvbandwidth "$name" 2 "plugin restart: guest NVLink after restart" || true
	else
		check "plugin restart: guest still sees 2 GPUs" test "$(guest_gpu_count "$name")" = 2
	fi
	mark=$(fm_mark)
	delete_workload "$name"
	verify_released "plugin restart: after VM delete" "$VM_PCIS" "$id" "$mark"
}

cmd_test_launcher_delete() {
	local id name=fm-vm-launcher-delete launcher mark
	id=$(partition_ids 2 | head -1)
	[[ -n "$id" ]] || { skip "virt-launcher force delete" "no size-2 partitions"; return 0; }
	GUEST_MODE=lspci run_vm "$name" 2 "$id" "virt-launcher force delete: before delete" keep || { delete_workload "$name"; return 0; }
	launcher=$(launcher_pod "$name")
	mark=$(fm_mark)
	kc delete pod -n "$TEST_NS" "$launcher" --force --grace-period=0 >/dev/null 2>&1 || true
	verify_released "virt-launcher force delete" "$VM_PCIS" "$id" "$mark"
	delete_workload "$name"
}

cmd_all() {
	if ! cmd_preflight; then
		log "Preflight failed; fix the failures above before running workload tests"
		return 0
	fi
	cmd_list_partitions
	cmd_test_vfio_all_sizes
	cmd_test_cross_partition
	cmd_test_vm 2
	cmd_test_partition_switch
	cmd_test_largest
	cmd_test_mixed
	cmd_test_plugin_restart
	cmd_test_launcher_delete
}

# ---------------------------------------------------------------------------
# Disruptive operations
# ---------------------------------------------------------------------------

cmd_enable_gates() {
	confirm "helm upgrade $DRA_RELEASE with ${GROUP_B_ON[*]} on and ${GROUP_B_OFF[*]} off (restarts the GPU kubelet plugin)?" || die "aborted"
	local saved=./fm-vfio-test-results/gates-before.yaml args=() g
	mkdir -p "$(dirname "$saved")"
	if [[ ! -f "$saved" ]]; then
		helm get values -n "$DRA_NS" "$DRA_RELEASE" -o json | jq '{featureGates}' >"$saved"
		log "Saved current gates to $saved"
	fi
	for g in "${GROUP_B_ON[@]}"; do args+=(--set "featureGates.${g}=true"); done
	for g in "${GROUP_B_OFF[@]}"; do args+=(--set "featureGates.${g}=false"); done
	helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" --reuse-values "${args[@]}" --wait
	sleep 10
	wait_plugin_ready >/dev/null || die "GPU kubelet plugin not Ready"
	pass "enable-gates: helm upgrade done"
}

cmd_restore_gates() {
	local saved=./fm-vfio-test-results/gates-before.yaml
	[[ -f "$saved" ]] || die "$saved not found; nothing to restore"
	confirm "helm upgrade $DRA_RELEASE back to the gates in $saved?" || die "aborted"
	local args=() g
	for g in "${GROUP_B_ON[@]}" "${GROUP_B_OFF[@]}"; do
		jq -e --arg g "$g" '.featureGates | has($g)' "$saved" >/dev/null ||
			args+=(--set "featureGates.${g}=false")
	done
	helm upgrade "$DRA_RELEASE" "$DRA_CHART" -n "$DRA_NS" --reuse-values -f "$saved" ${args[@]+"${args[@]}"} --wait
	sleep 10
	wait_plugin_ready >/dev/null || die "GPU kubelet plugin not Ready"
	rm -f "$saved"
	pass "restore-gates: $(kc get -n "$DRA_NS" "$(plugin_pod)" -o jsonpath='{.spec.containers[?(@.name=="gpus")].env[?(@.name=="FEATURE_GATES")].value}')"
}

wait_driver_rollout() {
	local old="$1" deadline=$((SECONDS + DRIVER_TIMEOUT)) pod state
	log "Waiting up to ${DRIVER_TIMEOUT}s for the driver pod on $NODE to be replaced and Ready"
	while ((SECONDS < deadline)); do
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
	restart_plugin >/dev/null || { fail "fm-mode $mode: plugin Ready"; return 1; }
	pass "fm-mode $mode: driver and plugin Ready"
}

# Switch from FABRIC_MODE=0 to 1, then validate with VFIO and GPU workloads.
cmd_test_mode_switch() {
	cmd_fm_mode 0 || return 0
	delete_workload fm-vfio-mode0
	{ render_vfio_claim fm-vfio-mode0 "" ""; render_vfio_pod fm-vfio-mode0; } | apply_manifest fm-vfio-mode0
	if wait_ready fm-vfio-mode0; then
		pass "FABRIC_MODE=0: 1-GPU VFIO pod Ready"
	else
		fail "FABRIC_MODE=0: 1-GPU VFIO pod Ready" "see fm-vfio-mode0.describe.txt"
	fi
	delete_workload fm-vfio-mode0

	cmd_fm_mode 1 || return 0
	cmd_preflight || true
	capture_topology
	local p2
	p2=$(partition_ids 2 | head -1)
	[[ -n "$p2" ]] || { fail "FABRIC_MODE=1: size-2 partitions published"; return 0; }
	run_vm fm-vm-mode1 2 "$p2" "FABRIC_MODE=1: VFIO VM on partition2=$p2" || true
	delete_workload fm-gpu-mode1
	render_gpu_partition_workload fm-gpu-mode1 2 "$p2" | apply_manifest fm-gpu-mode1
	if wait_ready fm-gpu-mode1; then
		check "FABRIC_MODE=1: GPU pod nvbandwidth on partition2=$p2" \
			kc exec -n "$TEST_NS" fm-gpu-mode1 -- "$NVBW_BIN" -t device_to_device_memcpy_read_sm
	else
		fail "FABRIC_MODE=1: GPU pod on partition2=$p2 Ready"
	fi
	delete_workload fm-gpu-mode1
}

cmd_cleanup() {
	kc delete vmi -n "$TEST_NS" -l app=fm-vfio-test --ignore-not-found --wait=true >/dev/null || true
	kc delete pod -n "$TEST_NS" -l app=fm-vfio-test --ignore-not-found --wait=true >/dev/null || true
	kc wait -n "$TEST_NS" --for=delete pod -l kubevirt.io=virt-launcher --timeout=300s >/dev/null 2>&1 || true
	kc delete resourceclaimtemplate -n "$TEST_NS" -l app=fm-vfio-test --ignore-not-found >/dev/null || true
	log "Cleaned up test workloads in $TEST_NS"
}

# ---------------------------------------------------------------------------

main() {
	if [[ "${1:-}" == "-y" ]]; then
		ASSUME_YES=1
		shift
	fi
	local cmd="${1:-}"
	[[ -n "$cmd" ]] || { sed -n '2,42p' "$0"; exit 1; }
	shift

	mkdir -p "$OUT_DIR"
	for bin in kubectl jq helm; do
		command -v "$bin" >/dev/null || die "$bin not found"
	done
	log "KUBECONFIG=$KUBECONFIG context=$(kubectl config current-context)"
	resolve_driver_cr
	resolve_node
	capture_topology
	ensure_ssh_key
	[[ -n "$GUEST_DRIVER_VERSION" ]] || GUEST_DRIVER_VERSION=$(host_driver_version)
	case "$cmd" in
	test-vm | test-partition-switch | test-largest | test-mixed | test-plugin-restart | test-launcher-delete | all | test-mode-switch)
		require_kubevirt
		;;
	esac
	case "$cmd" in
	test-* | all) require_gpus_free ;;
	esac
	[[ "$cmd" == preflight || "$cmd" == list-partitions ]] || ensure_test_ns

	case "$cmd" in
	preflight) cmd_preflight || true ;;
	list-partitions) cmd_list_partitions ;;
	test-vfio-pod) cmd_test_vfio_pod "${1:?size required}" ;;
	test-vfio-all-sizes) cmd_test_vfio_all_sizes ;;
	test-cross-partition) cmd_test_cross_partition ;;
	test-vm) cmd_test_vm "${1:?size required}" ;;
	test-partition-switch) cmd_test_partition_switch ;;
	test-largest) cmd_test_largest ;;
	test-mixed) cmd_test_mixed ;;
	test-plugin-restart) cmd_test_plugin_restart ;;
	test-launcher-delete) cmd_test_launcher_delete ;;
	all) cmd_all ;;
	enable-gates) cmd_enable_gates ;;
	restore-gates) cmd_restore_gates ;;
	fm-mode) cmd_fm_mode "${1:?mode required}" ;;
	test-mode-switch) cmd_test_mode_switch ;;
	cleanup) cmd_cleanup ;;
	*) die "unknown command: $cmd" ;;
	esac

	summary
	exit "$FAILED"
}

main "$@"
