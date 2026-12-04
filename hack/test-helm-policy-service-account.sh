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

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CHART_PATH="${REPO_ROOT}/deployments/helm/dra-driver-nvidia-gpu"
RELEASE_NAME=validating-admission-policy-test
NAMESPACE=validating-admission-policy-test
# A complete profile, so rendered fixtures match what the GPU plugin decodes.
valid_profile=$'apiVersion: config.resource.nvidia.com/v1alpha1\nkind: KubeletPluginConfig\ngpu:\n  resources:\n    fullGpu:\n      enabled: true\n    mig:\n      mode: none\n    vfio:\n      enabled: false'

kubelet_plugin=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --show-only templates/kubeletplugin.yaml)
policy=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --show-only templates/validatingadmissionpolicy.yaml)

mapfile -t service_accounts < <(
    sed -nE 's/^[[:space:]]*serviceAccountName:[[:space:]]*([^[:space:]#]+).*$/\1/p' \
        <<<"${kubelet_plugin}"
)
if [[ ${#service_accounts[@]} -ne 1 ]]; then
    echo "expected one kubelet-plugin serviceAccountName, found ${#service_accounts[@]}" >&2
    exit 1
fi

expected="request.userInfo.username == \"system:serviceaccount:${NAMESPACE}:${service_accounts[0]}\""
if [[ "${policy}" != *"${expected}"* ]]; then
    echo "ValidatingAdmissionPolicy does not target the kubelet-plugin service account" >&2
    echo "expected: ${expected}" >&2
    exit 1
fi

unconfigured=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true)
# Without profiles, every node uses the release-wide advertisement: no profile
# ConfigMap is created or mounted.
for unexpected in "/available-configs" "gpu-driver-config" "name: FULL_GPU" "name: MIG_MODE" "name: VFIO"; do
    if [[ "${unconfigured}" == *"${unexpected}"* ]]; then
        echo "${unexpected} rendered without configured profiles or advertisement" >&2
        exit 1
    fi
done

inline=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set gpuDriverConfig.default=container \
    --set-string "gpuDriverConfig.map.container=${valid_profile}")
# Inline profiles create the ConfigMap and mount it as a required volume.
for expected_profile_artifact in "kind: ConfigMap" "kind: KubeletPluginConfig" "/available-configs" "templates/gpu-driver-config.yaml" 'value: "container"'; do
    if [[ "${inline}" != *"${expected_profile_artifact}"* ]]; then
        echo "inline profile artifact ${expected_profile_artifact} missing" >&2
        exit 1
    fi
done
if [[ "${inline}" == *"optional: true"* ]]; then
    echo "configured profile ConfigMap must not be mounted as optional" >&2
    exit 1
fi

labeled_only=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set-string "gpuDriverConfig.map.container=${valid_profile}")
# Profiles without a default stay valid for clusters that label every node; an
# unlabeled node then fails plugin startup instead of using the release-wide
# advertisement.
if [[ "${labeled_only}" != *"/available-configs"* || "${labeled_only}" != *$'DEFAULT_CONFIG\n          value: ""'* ]]; then
    echo "inline profiles without a default must render with an empty default" >&2
    exit 1
fi

existing=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set gpuDriverConfig.existingConfigMap=site-profiles)
# An existing ConfigMap is mounted but not created by the chart.
if [[ "${existing}" != *"name: site-profiles"* || "${existing}" != *"/available-configs"* ]]; then
    echo "existing profile ConfigMap is not mounted" >&2
    exit 1
fi
if [[ "${existing}" == *"gpu-driver-config.yaml"* || "${existing}" == *"optional: true"* ]]; then
    echo "existing profile ConfigMap must be required and not rendered by the chart" >&2
    exit 1
fi

if helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set gpuDriverConfig.existingConfigMap=site-profiles \
    --set-string "gpuDriverConfig.map.container=${valid_profile}" >/dev/null 2>&1; then
    echo "expected rendering to fail when inline and existing profiles are both set" >&2
    exit 1
fi

if helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set gpuDriverConfig.default=container >/dev/null 2>&1; then
    echo "expected rendering to fail when a default profile is set without profiles" >&2
    exit 1
fi

advertisement=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set resources.gpus.advertisement.gpu.enabled=true \
    --show-only templates/kubeletplugin.yaml)
# Omitted types in a set advertisement are rendered as not advertised.
for expected_flag in 'name: FULL_GPU
          value: "true"' 'name: MIG_MODE
          value: "none"' 'name: VFIO
          value: "false"'; do
    if [[ "${advertisement}" != *"${expected_flag}"* ]]; then
        echo "release-wide advertisement flag missing: ${expected_flag}" >&2
        exit 1
    fi
done

# An explicit fallback must name an available profile.
if helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set-string "gpuDriverConfig.map.container=${valid_profile}" \
    --set gpuDriverConfig.default=missing >/dev/null 2>&1; then
    echo "expected rendering to fail when the default GPU profile is missing" >&2
    exit 1
fi

# Profile names are ConfigMap keys and must stay strings even when YAML would
# read them as null, booleans, or numbers.
null_profile=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set-string "gpuDriverConfig.map.null=${valid_profile}" \
    --show-only templates/gpu-driver-config.yaml)
if [[ "${null_profile}" != *'"null": |-'* ]]; then
    echo "GPU profile named null was not rendered as a string ConfigMap key" >&2
    exit 1
fi

# Offline and GitOps renderers have no live lookup capability. They must never
# emit a marker on install or upgrade, because a later live upgrade would treat
# that marker as proof that this release was installed fresh by this chart.
for release_mode in install upgrade; do
    args=()
    if [[ "${release_mode}" == upgrade ]]; then
        args+=(--is-upgrade)
    fi
    offline_marker=$(helm template "${RELEASE_NAME}" "${CHART_PATH}" \
        --namespace "${NAMESPACE}" \
        --set gpuResourcesEnabledOverride=true \
        "${args[@]}" \
        --show-only templates/release-marker.yaml 2>/dev/null || true)
    if [[ "${offline_marker}" == *"kind: ConfigMap"* ]]; then
        echo "offline ${release_mode} must not create the release marker" >&2
        exit 1
    fi
done

# Helm cannot exercise a successful lookup under `helm template`. Assert that
# the live-only path uses the preexisting cluster-scoped sentinel, rather than
# an object in the target namespace that is absent during --create-namespace.
for template in release-marker.yaml gpu-driver-config.yaml; do
    template_contents=$(<"${CHART_PATH}/templates/${template}")
    if [[ "${template_contents}" != *'lookup "v1" "Namespace" "" "default"'* ]]; then
        echo "${template} must use Namespace/default as its live lookup sentinel" >&2
        exit 1
    fi
done

# The release ConfigMap lookup is upgrade-only. In particular, install must not
# probe an object that cannot exist yet. This branch placement, and forbidden
# lookup/API errors, can only be exercised end-to-end against a live API server;
# assert the template structure here.
marker_template=$(<"${CHART_PATH}/templates/release-marker.yaml")
upgrade_lookup=$'{{- if .Release.IsUpgrade }}\n{{- $existingMarker := lookup "v1" "ConfigMap" .Release.Namespace $marker }}'
install_branch=$'{{- else }}\n{{- $renderMarker = true }}'
if [[ "${marker_template}" != *"${upgrade_lookup}"* ]]; then
    echo "release marker ConfigMap lookup must be nested inside the upgrade branch" >&2
    exit 1
fi
if [[ "${marker_template}" != *"${install_branch}"* ]]; then
    echo "release marker install branch must render after only the live sentinel lookup" >&2
    exit 1
fi

# Without a live cluster, lookup returns nothing and the upgrade guard and
# existingConfigMap checks are skipped rather than failing every offline render.
if ! helm template "${RELEASE_NAME}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    --set gpuResourcesEnabledOverride=true \
    --set gpuDriverConfig.existingConfigMap=absent \
    --is-upgrade >/dev/null; then
    echo "expected offline upgrade rendering to skip the live upgrade checks" >&2
    exit 1
fi
