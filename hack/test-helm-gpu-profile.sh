#!/bin/bash
# Copyright The Kubernetes Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
chart="${root}/deployments/helm/dra-driver-nvidia-gpu"
render() {
    helm template gpu-profile-test "${chart}" \
        --namespace gpu-profile-test --set gpuResourcesEnabledOverride=true \
        --show-only templates/kubeletplugin.yaml "$@"
}

for vfio in false true; do
    args=(--set "featureGates.PassthroughSupport=${vfio}" --set 'kubeletPlugin.podAnnotations.checksum/config=external')
    baseline=$(render "${args[@]}")
    opt_in=$(render "${args[@]}" --set gpuDriverConfig.configMapName=gpu-profiles)
    [[ "$baseline" != *gpu-driver-config* ]]
    [[ "$opt_in" == *$'        - name: gpu-driver-config\n          mountPath: /available-configs\n          readOnly: true'* ]]
    [[ "$opt_in" == *$'      - name: gpu-driver-config\n        configMap:\n          name: "gpu-profiles"\n          optional: true'* ]]
    [[ "$opt_in" == *'checksum/config: external'* ]]

    # Profiles must not modify the unrelated Pod spec, including VFIO host wiring.
    diff -u <(printf '%s\n' "$baseline") <(awk '
        /^        - name: gpu-driver-config$/ {skip=2; next}
        /^      - name: gpu-driver-config$/ {skip=3; next}
        skip > 0 {skip--; next}
        {print}
    ' <<<"$opt_in")
done

for mode in install upgrade; do
    args=()
    if [[ "${mode}" == upgrade ]]; then
        args+=(--is-upgrade)
    fi
    disabled=$(render "${args[@]}" --set resources.gpus.enabled=false --set gpuDriverConfig.configMapName=gpu-profiles)
    [[ "$disabled" != *gpu-driver-config* && "$disabled" != *checksum/config* ]]
    without_checksum=$(render "${args[@]}" --set gpuDriverConfig.configMapName=gpu-profiles)
    [[ "$without_checksum" != *checksum/config* ]]
    override=$(render "${args[@]}" --set gpuDriverConfig.configMapName=gpu-profiles \
        --set-string 'kubeletPlugin.podAnnotations.checksum/config=')
    [[ "$override" == *'checksum/config: ""'* ]]
done

baseline=$(render)
[[ "$(render --set gpuDriverConfig=null)" == "$baseline" ]]

# Model an upgrade reusing old chart values: the new template gets the old
# defaults, which do not contain the gpuDriverConfig key.
tmpdir=$(mktemp -d)
trap 'rm -rf "${tmpdir}"' EXIT
cp -R "${chart}" "${tmpdir}/chart"
awk '
    /^gpuDriverConfig:$/ {skip=1; next}
    /^[^[:space:]#]/ {skip=0}
    !skip
' "${chart}/values.yaml" > "${tmpdir}/chart/values.yaml"
chart="${tmpdir}/chart"
[[ "$(render --is-upgrade)" == "$baseline" ]]
