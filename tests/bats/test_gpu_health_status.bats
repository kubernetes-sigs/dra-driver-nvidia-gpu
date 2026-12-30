# shellcheck disable=SC2148
# shellcheck disable=SC2329

# Tests for KEP-4680 device health reporting: the GPU kubelet plugin reports
# the health of allocated devices to the kubelet, which surfaces it in
# pod.status.containerStatuses[].allocatedResourcesStatus.
#
# The Healthy test also runs on real GPUs, where it exercises the NVML health
# monitor against a real driver. The XID tests need mock NVML: XIDs are
# injected through its health-control file (see hack/ci/mock-nvml/healthcontrol),
# which also sets the recovery action NVML reports for the GPU, so the XID
# classification does not depend on mock defaults. The stale-monitor tests hold
# the mock event wait long enough for the driver's 30-second heartbeat window to
# expire. Taints only live in the plugin process: on mock NVML every test clears
# the health-control file and restarts the kubelet plugin on teardown.

# Full-GPU events use NVML's 0xFFFFFFFF GI/CI sentinel.
_FULL_GPU_INSTANCE_ID=4294967295

# Hold the mock NVML event wait longer than the driver's 30-second stale window
# so the Unknown state is observable before the wait resumes.
_STALE_MONITOR_STALL_SECONDS=60

_gpu_plugin_pod() {
  kubectl get pod -n dra-driver-nvidia-gpu \
    -l dra-driver-nvidia-gpu-component=kubelet-plugin \
    -o jsonpath='{.items[0].metadata.name}'
}

_write_health_control() {
  local _json="$1"
  printf '%s\n' "${_json}" | kubectl exec -i -n dra-driver-nvidia-gpu "$(_gpu_plugin_pod)" -c gpus -- \
    sh -c 'cat > /driver-root/health-control.json.tmp && mv /driver-root/health-control.json.tmp /driver-root/health-control.json'
}

_clear_health_control() {
  _write_health_control '{"events":[],"recoveryActions":[]}'
}

_stall_health_monitor() {
  local _gpu="${1:-}"
  local _action="${2:-NONE}"
  if [ -n "${_gpu}" ]; then
    _write_health_control "$(printf '{"eventWaitStallSeconds":%s,"recoveryActions":[{"gpu":%s,"action":"%s"}]}' \
      "${_STALE_MONITOR_STALL_SECONDS}" "${_gpu}" "${_action}")"
  else
    _write_health_control "$(printf '{"eventWaitStallSeconds":%s}' "${_STALE_MONITOR_STALL_SECONDS}")"
  fi
}

# Queue one full-GPU XID event for the GPU with the given index and set the
# recovery action NVML reports for that GPU, which decides whether the XID is
# fatal.
_inject_xid() {
  local _gpu="$1"
  local _xid="$2"
  local _action="$3"
  _write_health_control "$(printf '{"events":[{"id":"bats-%s-%s","gpu":%s,"xid":%s,"gpuInstanceId":%s,"computeInstanceId":%s}],"recoveryActions":[{"gpu":%s,"action":"%s"}]}' \
    "${_xid}" "${_action}" "${_gpu}" "${_xid}" "${_FULL_GPU_INSTANCE_ID}" "${_FULL_GPU_INSTANCE_ID}" "${_gpu}" "${_action}")"
}

# Taints only live in the plugin process: a restart starts over with an
# untainted device set.
_restart_kubelet_plugin() {
  kubectl delete pod -n dra-driver-nvidia-gpu -l dra-driver-nvidia-gpu-component=kubelet-plugin --wait=true
  sleep 1
  kubectl wait --for=condition=READY pods -n dra-driver-nvidia-gpu -l dra-driver-nvidia-gpu-component=kubelet-plugin --timeout=60s
}

_allocated_device_name() {
  kubectl get resourceclaims -o jsonpath='{.items[0].status.allocation.devices.results[0].device}'
}

# Wait for the health the kubelet reports for the pod's (single) allocated
# device. The kubelet updates the pod status on its own sync loop.
_wait_for_allocated_health() {
  local _podname="$1"
  local _health="$2"
  kubectl wait "pod/${_podname}" --timeout=120s \
    --for=jsonpath='{.status.containerStatuses[0].allocatedResourcesStatus[0].resources[0].health}'="${_health}"
}

_allocated_health_message() {
  local _podname="$1"
  kubectl get "pod/${_podname}" -o jsonpath='{.status.containerStatuses[0].allocatedResourcesStatus[0].resources[0].message}'
}

_device_taint() {
  local _device="$1"
  local _key="$2"
  kubectl get resourceslices -o json | jq -r --arg d "${_device}" --arg k "${_key}" \
    '.items[] | select(.spec.driver == "gpu.nvidia.com") | .spec.devices[]? | select(.name == $d) | .taints[]? | select(.key == $k) | "\(.value):\(.effect)"'
}

_wait_for_device_taint() {
  local _device="$1"
  local _key="$2"
  local _expected="$3"
  local _start=$SECONDS
  while (( SECONDS - _start < 90 )); do
    if [ "$(_device_taint "${_device}" "${_key}")" = "${_expected}" ]; then
      return 0
    fi
    sleep 2
  done
  log "device ${_device} does not carry taint ${_key}=${_expected}; has: '$(_device_taint "${_device}" "${_key}")'"
  return 1
}

_install_with_health_check() {
  local _iargs=(
    "--set" "logVerbosity=6"
    "--set" "featureGates.NVMLDeviceHealthCheck=true"
  )
  if [ "${MOCK_NVML:-}" = "true" ]; then
    _iargs+=(
      # env[0] is taken by the mock NVML sysfs root, see iupgrade_wait.
      "--set" "kubeletPlugin.containers.gpus.env[1].name=MOCK_NVML_HEALTH_CONTROL"
      "--set" "kubeletPlugin.containers.gpus.env[1].value=/driver-root/health-control.json"
    )
  fi
  if [ "${DISABLE_COMPUTE_DOMAINS:-}" = "true" ]; then
    _iargs+=("--set" "resources.computeDomains.enabled=false")
  fi
  iupgrade_wait "${TEST_CHART_REPO}" "${TEST_CHART_VERSION}" _iargs
}

# The kubelet only calls WatchHealthStatus with ResourceHealthStatus, which is
# beta and on by default since Kubernetes 1.36. Returns 1 for an older kubelet
# on the GPU node, and 2 when its version cannot be determined, so that a failed
# lookup fails the file instead of skipping it. The GPU node is found through
# the kubelet plugin pod rather than a node label, because the driver does not
# label nodes itself, so the plugin must be installed before calling this.
_kubelet_reports_health() {
  local _node _version _minor
  _node="$(kubectl get pods -n dra-driver-nvidia-gpu -l dra-driver-nvidia-gpu-component=kubelet-plugin -o jsonpath='{.items[0].spec.nodeName}')"
  if [ -z "${_node}" ]; then
    echo "cannot find a node running the GPU kubelet plugin" >&2
    return 2
  fi
  _version="$(kubectl get node "${_node}" -o jsonpath='{.status.nodeInfo.kubeletVersion}')"
  _minor="$(sed -nE 's/^v1\.([0-9]+)\..*/\1/p' <<<"${_version}")"
  if [ -z "${_minor}" ]; then
    echo "cannot determine the GPU node's kubelet version (got '${_version}')" >&2
    return 2
  fi
  [ "${_minor}" -ge 36 ]
}

setup_file() {
  load 'helpers.sh'
  _common_setup
  _install_with_health_check
  local _rc=0
  _kubelet_reports_health || _rc=$?
  if [ "${_rc}" -eq 1 ]; then
    export _HEALTH_STATUS_UNSUPPORTED=true
    return 0
  fi
  [ "${_rc}" -eq 0 ]
}

setup() {
  load 'helpers.sh'
  _common_setup
  if [ "${_HEALTH_STATUS_UNSUPPORTED:-}" = "true" ]; then
    skip "kubelet does not report device health before Kubernetes 1.36"
  fi
  if [ "${MOCK_NVML:-}" = "true" ]; then
    _clear_health_control
  fi
  log_objects
}

_require_mock_nvml() {
  if [ "${MOCK_NVML:-}" != "true" ]; then
    skip "XID injection requires mock NVML"
  fi
}

teardown() {
  if [ "${_HEALTH_STATUS_UNSUPPORTED:-}" = "true" ]; then
    return 0
  fi
  kubectl delete -f tests/bats/specs/gpu-simple-full.yaml --ignore-not-found --wait=true --timeout=60s
  if [ "${MOCK_NVML:-}" != "true" ]; then
    return 0
  fi
  # Clear before restarting, so that the new plugin process does not replay
  # the injected event.
  _clear_health_control
  _restart_kubelet_plugin
}

bats::on_failure() {
  echo -e "\n\nFAILURE HOOK START"
  log_objects
  kubectl get pod pod-full-gpu -o jsonpath='{.status.containerStatuses[0].allocatedResourcesStatus}' || true
  kubectl get resourceslices -o yaml || true
  show_kubelet_plugin_error_logs
  show_gpu_plugin_log_tails
  echo -e "FAILURE HOOK END\n\n"
}


# bats test_tags=fastfeedback,gpu-health
@test "GPUs: device health: allocated GPU is reported Healthy" {
  kubectl apply -f tests/bats/specs/gpu-simple-full.yaml
  kubectl wait --for=condition=READY pods pod-full-gpu --timeout=60s

  _wait_for_allocated_health pod-full-gpu Healthy
}


# bats test_tags=gpu-health
@test "GPUs: device health: fatal XID marks allocated GPU Unhealthy" {
  _require_mock_nvml
  kubectl apply -f tests/bats/specs/gpu-simple-full.yaml
  kubectl wait --for=condition=READY pods pod-full-gpu --timeout=60s
  _wait_for_allocated_health pod-full-gpu Healthy
  local _device
  _device="$(_allocated_device_name)"
  [ -n "${_device}" ]

  # A GPU reset recovery action makes the XID fatal.
  _inject_xid "${_device#gpu-}" 79 GPU_RECOVERY_ACTION_GPU_RESET

  _wait_for_device_taint "${_device}" gpu.nvidia.com/xid "79:NoSchedule"
  _wait_for_allocated_health pod-full-gpu Unhealthy
  [ "$(_allocated_health_message pod-full-gpu)" = "fatal XID 79 reported by NVML" ]
  # The workload keeps running: health is reported, not enforced.
  kubectl wait --for=condition=READY pods pod-full-gpu --timeout=10s
}


# bats test_tags=gpu-health
@test "GPUs: device health: stale monitor reports a healthy GPU Unknown and recovers" {
  _require_mock_nvml
  kubectl apply -f tests/bats/specs/gpu-simple-full.yaml
  kubectl wait --for=condition=READY pods pod-full-gpu --timeout=60s
  _wait_for_allocated_health pod-full-gpu Healthy

  _stall_health_monitor

  _wait_for_allocated_health pod-full-gpu Unknown
  local _message
  _message="$(_allocated_health_message pod-full-gpu)"
  [[ "${_message}" == "NVML health monitor has not heard from NVML since "* ]]

  _clear_health_control
  _wait_for_allocated_health pod-full-gpu Healthy
  [ -z "$(_allocated_health_message pod-full-gpu)" ]
}


# bats test_tags=gpu-health
@test "GPUs: device health: stale monitor preserves a recorded fatal XID" {
  _require_mock_nvml
  kubectl apply -f tests/bats/specs/gpu-simple-full.yaml
  kubectl wait --for=condition=READY pods pod-full-gpu --timeout=60s
  _wait_for_allocated_health pod-full-gpu Healthy
  local _device _gpu
  _device="$(_allocated_device_name)"
  [ -n "${_device}" ]
  _gpu="${_device#gpu-}"

  _inject_xid "${_gpu}" 79 GPU_RECOVERY_ACTION_GPU_RESET
  _wait_for_device_taint "${_device}" gpu.nvidia.com/xid "79:NoSchedule"
  _wait_for_allocated_health pod-full-gpu Unhealthy
  [ "$(_allocated_health_message pod-full-gpu)" = "fatal XID 79 reported by NVML" ]

  _stall_health_monitor "${_gpu}" GPU_RECOVERY_ACTION_GPU_RESET
  # A normal event wait can be in flight for up to 5 seconds when the stall is
  # written. Waiting 40 seconds leaves the heartbeat stale by at least 35 seconds.
  sleep 40
  _wait_for_allocated_health pod-full-gpu Unhealthy
  [ "$(_allocated_health_message pod-full-gpu)" = "fatal XID 79 reported by NVML" ]
  [ "$(_device_taint "${_device}" gpu.nvidia.com/xid)" = "79:NoSchedule" ]
}


# bats test_tags=gpu-health
@test "GPUs: device health: non-fatal XID keeps allocated GPU Healthy" {
  _require_mock_nvml
  kubectl apply -f tests/bats/specs/gpu-simple-full.yaml
  kubectl wait --for=condition=READY pods pod-full-gpu --timeout=60s
  _wait_for_allocated_health pod-full-gpu Healthy
  local _device
  _device="$(_allocated_device_name)"
  [ -n "${_device}" ]

  # No recovery action makes the XID non-fatal: informational taint, and the
  # device stays Healthy with the event in the message.
  _inject_xid "${_device#gpu-}" 79 GPU_RECOVERY_ACTION_NONE

  _wait_for_device_taint "${_device}" gpu.nvidia.com/xid "79:None"
  _wait_for_allocated_health pod-full-gpu Healthy
  local _message _start=$SECONDS
  while (( SECONDS - _start < 60 )); do
    _message="$(_allocated_health_message pod-full-gpu)"
    [ "${_message}" = "non-fatal XID 79 reported by NVML" ] && return 0
    sleep 2
  done
  log "allocated health message is '${_message}'"
  return 1
}
