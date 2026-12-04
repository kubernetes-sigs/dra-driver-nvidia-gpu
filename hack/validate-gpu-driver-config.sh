#!/usr/bin/env bash
# Copyright The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

namespace="nvidia-dra-driver-gpu"
daemonset="dra-driver-nvidia-gpu-kubelet-plugin"
container="gpus"
node_selector=""
kubeconfig=""
context=""
declare -A expected_profiles=()
declare -A expected_device_types=()

usage() {
	cat <<'EOF'
Validate expected per-node GPU profiles and published device types.

This script is read-only. It gets the DaemonSet, ConfigMap, Pods, Nodes, and
ResourceSlices; it never creates, patches, or deletes cluster objects.
Every expected node must supply both expectation flags. The test verifies the
selected profile in the Node/ConfigMap, confirms the running plugin logged that
profile, and compares the exact ResourceSlice device-type set.

Usage:
  hack/validate-gpu-driver-config.sh [options]

Options:
  --namespace NAME       Driver namespace (default: nvidia-dra-driver-gpu)
  --daemonset NAME       Kubelet plugin DaemonSet
                         (default: dra-driver-nvidia-gpu-kubelet-plugin)
  --container NAME       GPU plugin container (default: gpus)
  --node-selector VALUE  Validate only matching nodes, for example
                         nvidia.com/gpu.present=true
  --expect-profile VALUE Expected NODE=PROFILE selection; repeat per node
  --expect-device-types VALUE
                         Expected NODE=TYPE[,TYPE] set; repeat per node.
                         Valid types: gpu,mig,vfio
  --kubeconfig PATH      Kubeconfig passed to kubectl
  --context NAME         Kubectl context
  -h, --help             Show this help
EOF
}

while (($# > 0)); do
	case "$1" in
	--namespace)
		namespace=${2:?"--namespace requires a value"}
		shift 2
		;;
	--daemonset)
		daemonset=${2:?"--daemonset requires a value"}
		shift 2
		;;
	--container)
		container=${2:?"--container requires a value"}
		shift 2
		;;
	--node-selector)
		node_selector=${2:?"--node-selector requires a value"}
		shift 2
		;;
	--expect-profile)
		expectation=${2:?"--expect-profile requires NODE=PROFILE"}
		if [[ "${expectation}" != *=* || -z "${expectation%%=*}" || -z "${expectation#*=}" ]]; then
			echo "--expect-profile requires NODE=PROFILE" >&2
			exit 2
		fi
		expected_profiles["${expectation%%=*}"]=${expectation#*=}
		shift 2
		;;
	--expect-device-types)
		expectation=${2:?"--expect-device-types requires NODE=TYPE[,TYPE]"}
		if [[ "${expectation}" != *=* || -z "${expectation%%=*}" || -z "${expectation#*=}" ]]; then
			echo "--expect-device-types requires NODE=TYPE[,TYPE]" >&2
			exit 2
		fi
		expected_device_types["${expectation%%=*}"]=${expectation#*=}
		shift 2
		;;
	--kubeconfig)
		kubeconfig=${2:?"--kubeconfig requires a value"}
		shift 2
		;;
	--context)
		context=${2:?"--context requires a value"}
		shift 2
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "unknown argument: $1" >&2
		usage >&2
		exit 2
		;;
	esac
done

for command in kubectl jq; do
	if ! command -v "${command}" >/dev/null 2>&1; then
		echo "${command} is required" >&2
		exit 1
	fi
done

if ((${#expected_profiles[@]} == 0)); then
	echo "at least one --expect-profile and matching --expect-device-types are required" >&2
	exit 2
fi
for node in "${!expected_profiles[@]}"; do
	if [[ -z "${expected_device_types[${node}]+set}" ]]; then
		echo "node ${node} is missing --expect-device-types" >&2
		exit 2
	fi
	IFS=, read -r -a types <<<"${expected_device_types[${node}]}"
	for device_type in "${types[@]}"; do
		case "${device_type}" in
		gpu | mig | vfio) ;;
		*)
			echo "node ${node} has unknown expected device type ${device_type}" >&2
			exit 2
			;;
		esac
	done
done
for node in "${!expected_device_types[@]}"; do
	if [[ -z "${expected_profiles[${node}]+set}" ]]; then
		echo "node ${node} is missing --expect-profile" >&2
		exit 2
	fi
done

kubectl_cmd=(kubectl)
if [[ -n "${kubeconfig}" ]]; then
	kubectl_cmd+=(--kubeconfig "${kubeconfig}")
fi
if [[ -n "${context}" ]]; then
	kubectl_cmd+=(--context "${context}")
fi

ds_json=$("${kubectl_cmd[@]}" --namespace "${namespace}" get daemonset "${daemonset}" -o json)
if ! jq -e --arg container "${container}" \
	'.spec.template.spec.containers[] | select(.name == $container)' \
	<<<"${ds_json}" >/dev/null; then
	echo "container ${container} is not present in DaemonSet ${namespace}/${daemonset}" >&2
	exit 1
fi

if ! jq -e '
	(.metadata.generation // 0) > 0
	and .status.observedGeneration == .metadata.generation
	and (.status.desiredNumberScheduled // 0) > 0
	and .status.currentNumberScheduled == .status.desiredNumberScheduled
	and .status.updatedNumberScheduled == .status.desiredNumberScheduled
	and .status.numberReady == .status.desiredNumberScheduled
	and .status.numberAvailable == .status.desiredNumberScheduled
	and (.status.numberUnavailable // 0) == 0
' <<<"${ds_json}" >/dev/null; then
	echo "DaemonSet ${namespace}/${daemonset} is not fully observed, updated, Ready, and available" >&2
	exit 1
fi
ds_uid=$(jq -r '.metadata.uid // ""' <<<"${ds_json}")
if [[ -z "${ds_uid}" ]]; then
	echo "DaemonSet ${namespace}/${daemonset} has no UID" >&2
	exit 1
fi

selector=$(jq -r '
	.spec.selector.matchLabels
	| to_entries
	| sort_by(.key)
	| map("\(.key)=\(.value)")
	| join(",")
' <<<"${ds_json}")
pods_json=$("${kubectl_cmd[@]}" --namespace "${namespace}" get pods -l "${selector}" -o json)
mapfile -t current_revisions < <(jq -r --arg uid "${ds_uid}" --arg container "${container}" '
	.items[]
	| select(.metadata.deletionTimestamp == null)
	| select(any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true))
	| select(.status.phase == "Running")
	| select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))
	| select(any(.status.containerStatuses[]?; .name == $container and .ready == true))
	| .metadata.labels["controller-revision-hash"] // empty
' <<<"${pods_json}" | sort -u)
if ((${#current_revisions[@]} != 1)) || [[ -z "${current_revisions[0]:-}" ]]; then
	echo "DaemonSet ${namespace}/${daemonset} does not have exactly one non-terminating Ready revision" >&2
	exit 1
fi
current_revision=${current_revisions[0]}

config_map=$(jq -r '
	.spec.template.spec.volumes[]?
	| select(.name == "gpu-driver-config")
	| .configMap.name
' <<<"${ds_json}")
default_profile=$(jq -r --arg container "${container}" '
	.spec.template.spec.containers[]
	| select(.name == $container)
	| .env[]?
	| select(.name == "DEFAULT_CONFIG")
	| .value // ""
' <<<"${ds_json}")

if [[ -z "${config_map}" ]]; then
	echo "DaemonSet ${namespace}/${daemonset} has no gpu-driver-config volume; explicit profile expectations cannot be verified" >&2
	exit 1
fi
config_json=$("${kubectl_cmd[@]}" --namespace "${namespace}" get configmap "${config_map}" -o json)
profile_count=$(jq '((.data // {}) + (.binaryData // {})) | length' <<<"${config_json}")
if [[ "${profile_count}" == "0" ]]; then
	echo "profile ConfigMap ${namespace}/${config_map} has no profiles" >&2
	exit 1
fi

if ! slices_json=$("${kubectl_cmd[@]}" get resourceslices.resource.k8s.io -o json); then
	echo "unable to read resource.k8s.io ResourceSlices; verify API availability and access" >&2
	exit 1
fi
if ! jq -e '
	def typeAttributes:
		(.attributes // {})
		| to_entries
		| map(select(.key == "type" or .key == "gpu.nvidia.com/type"));
	[
		.items[]
		| select(.spec.driver == "gpu.nvidia.com")
		| .spec.devices[]?
		| (typeAttributes) as $attrs
		| select(
			(($attrs | length) == 1
			and ($attrs[0].value | type) == "object"
			and ($attrs[0].value | keys) == ["string"]
			and (["gpu", "mig", "vfio"] | index($attrs[0].value.string)) != null)
			| not
		)
	]
	| length == 0
' <<<"${slices_json}" >/dev/null; then
	echo "every gpu.nvidia.com ResourceSlice device must have exactly one nonconflicting type attribute with value gpu, mig, or vfio" >&2
	exit 1
fi

mapfile -t expected_nodes < <(printf '%s\n' "${!expected_profiles[@]}" | sort)
for node in "${expected_nodes[@]}"; do
	if [[ -n "${node_selector}" ]]; then
		if ! matched_node=$("${kubectl_cmd[@]}" get node "${node}" -l "${node_selector}" -o name); then
			echo "unable to read expected node ${node}" >&2
			exit 1
		fi
		if [[ -z "${matched_node}" ]]; then
			echo "expected node ${node} does not match --node-selector=${node_selector}" >&2
			exit 1
		fi
	fi

	node_json=$("${kubectl_cmd[@]}" get node "${node}" -o json)
	selected=$(jq -r \
		'.metadata.labels["resource.nvidia.com/kubelet-plugin.config"] // ""' \
		<<<"${node_json}")
	if [[ -z "${selected}" ]]; then
		selected=${default_profile}
	fi
	expected_profile=${expected_profiles[${node}]}
	if [[ "${selected}" != "${expected_profile}" ]]; then
		echo "node ${node} selects profile ${selected:-<none>}, expected ${expected_profile}" >&2
		exit 1
	fi
	if ! jq -e --arg profile "${expected_profile}" \
		'((.data // {}) + (.binaryData // {})) | has($profile)' \
		<<<"${config_json}" >/dev/null; then
		echo "node ${node} expects missing profile ${expected_profile} in ${namespace}/${config_map}" >&2
		exit 1
	fi

	pod=$(jq -r --arg node "${node}" --arg container "${container}" --arg uid "${ds_uid}" --arg revision "${current_revision}" '
		.items[]
		| select(.metadata.deletionTimestamp == null)
		| select(any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true))
		| select(.metadata.labels["controller-revision-hash"] == $revision)
		| select(.spec.nodeName == $node and .status.phase == "Running")
		| select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))
		| select(any(.status.containerStatuses[]?; .name == $container and .ready == true))
		| .metadata.name
	' <<<"${pods_json}" | sort | head -n 1)
	if [[ -z "${pod}" ]]; then
		echo "node ${node} has no Ready ${container} container in a running ${daemonset} pod" >&2
		exit 1
	fi
	if ! pod_logs=$("${kubectl_cmd[@]}" --namespace "${namespace}" logs "${pod}" --container "${container}"); then
		echo "unable to read logs for ${namespace}/${pod} container ${container}" >&2
		exit 1
	fi
	expected_log="Using kubelet plugin config profile \"${expected_profile}\""
	if [[ "${pod_logs}" != *"${expected_log}"* ]]; then
		echo "pod ${namespace}/${pod} does not confirm profile ${expected_profile} in its current logs" >&2
		exit 1
	fi

	actual_types=$(jq -r --arg node "${node}" '
		.items[]
		| select(.spec.driver == "gpu.nvidia.com" and .spec.nodeName == $node)
		| .spec.devices[]?
		| (.attributes // {})
		| to_entries[]
		| select(.key == "type" or .key == "gpu.nvidia.com/type")
		| .value.string
	' <<<"${slices_json}" | awk 'NF' | sort -u | paste -sd, -)
	if [[ -z "${actual_types}" ]]; then
		echo "node ${node} has no readable gpu.nvidia.com device types in ResourceSlices" >&2
		exit 1
	fi
	expected_types=$(tr ',' '\n' <<<"${expected_device_types[${node}]}" | awk 'NF' | sort -u | paste -sd, -)
	if [[ "${actual_types}" != "${expected_types}" ]]; then
		echo "node ${node} publishes device types ${actual_types}, expected ${expected_types}" >&2
		exit 1
	fi

	printf 'node %s: profile %s, device types %s\n' "${node}" "${expected_profile}" "${actual_types}"
done

echo "validated ${#expected_nodes[@]} expected node(s); no cluster objects were modified"
