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

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmpdir=$(mktemp -d)
trap 'rm -rf "${tmpdir}"' EXIT

cat >"${tmpdir}/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

args=" $* "
case "${args}" in
*" get daemonset "*)
	if [[ "${SCENARIO:-success}" == "stale-rollout" ]]; then
		updated=0
	else
		updated=1
	fi
	printf '%s\n' "{\"metadata\":{\"generation\":3,\"uid\":\"daemonset-uid\"},\"status\":{\"observedGeneration\":3,\"desiredNumberScheduled\":1,\"currentNumberScheduled\":1,\"updatedNumberScheduled\":${updated},\"numberReady\":1,\"numberAvailable\":1,\"numberUnavailable\":0},\"spec\":{\"selector\":{\"matchLabels\":{\"app\":\"gpu-plugin\"}},\"template\":{\"spec\":{\"containers\":[{\"name\":\"gpus\",\"env\":[{\"name\":\"DEFAULT_CONFIG\",\"value\":\"container\"}]}],\"volumes\":[{\"name\":\"gpu-driver-config\",\"configMap\":{\"name\":\"profiles\"}}]}}}}"
	;;
*" get pods "*)
	cat <<'JSON'
{"items":[
  {"metadata":{"name":"gpu-plugin-node-a-old","deletionTimestamp":"2026-12-04T00:00:00Z","labels":{"controller-revision-hash":"old"},"ownerReferences":[{"uid":"daemonset-uid","controller":true}]},"spec":{"nodeName":"node-a"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"gpus","ready":true}]}},
  {"metadata":{"name":"gpu-plugin-node-a","labels":{"controller-revision-hash":"new"},"ownerReferences":[{"uid":"daemonset-uid","controller":true}]},"spec":{"nodeName":"node-a"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"gpus","ready":true}]}}
]}
JSON
	;;
*" get configmap "*)
	printf '%s\n' '{"data":{"container":"profile"}}'
	;;
*" get node "*)
	printf '%s\n' '{"metadata":{"labels":{"resource.nvidia.com/kubelet-plugin.config":"container"}}}'
	;;
*" logs "*)
	if [[ "${SCENARIO:-success}" == "log-mismatch" ]]; then
		printf '%s\n' 'Using kubelet plugin config profile "other"'
	else
		printf '%s\n' 'Using kubelet plugin config profile "container"'
	fi
	;;
*" get resourceslices.resource.k8s.io "*)
	if [[ "${SCENARIO:-success}" == "resource-denied" ]]; then
		echo "forbidden" >&2
		exit 1
	fi
	case "${SCENARIO:-success}" in
	type-mismatch)
		devices='[{"attributes":{"gpu.nvidia.com/type":{"string":"gpu"}}}]'
		;;
	missing-attribute)
		devices='[{"attributes":{}},{"attributes":{"gpu.nvidia.com/type":{"string":"mig"}}}]'
		;;
	malformed-attribute)
		devices='[{"attributes":{"gpu.nvidia.com/type":{"string":"tensor"}}}]'
		;;
	conflicting-attribute)
		devices='[{"attributes":{"type":{"string":"gpu"},"gpu.nvidia.com/type":{"string":"mig"}}}]'
		;;
	*)
		devices='[{"attributes":{"gpu.nvidia.com/type":{"string":"gpu"}}},{"attributes":{"gpu.nvidia.com/type":{"string":"mig"}}}]'
		;;
	esac
	printf '%s\n' "{\"items\":[{\"spec\":{\"driver\":\"gpu.nvidia.com\",\"nodeName\":\"node-a\",\"devices\":${devices}}}]}"
	;;
*)
	echo "unexpected kubectl invocation:${args}" >&2
	exit 1
	;;
esac
EOF
chmod +x "${tmpdir}/kubectl"

validator=(
	"${REPO_ROOT}/hack/validate-gpu-driver-config.sh"
	--expect-profile node-a=container
	--expect-device-types node-a=gpu,mig
)

PATH="${tmpdir}:${PATH}" SCENARIO=success "${validator[@]}" >/dev/null

for scenario in resource-denied type-mismatch log-mismatch stale-rollout missing-attribute malformed-attribute conflicting-attribute; do
	if PATH="${tmpdir}:${PATH}" SCENARIO="${scenario}" "${validator[@]}" >/dev/null 2>&1; then
		echo "validator unexpectedly passed scenario ${scenario}" >&2
		exit 1
	fi
done
