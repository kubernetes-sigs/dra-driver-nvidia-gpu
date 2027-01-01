/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func baseDaemonSetTemplateData() DaemonSetTemplateData {
	return DaemonSetTemplateData{
		Namespace:                 "test-ns",
		Name:                      "computedomain-daemon-test",
		Finalizer:                 "resource.nvidia.com/computedomain-finalizer",
		ComputeDomainLabelKey:     "resource.nvidia.com/computeDomain",
		ComputeDomainLabelValue:   types.UID("cd-uid"),
		ResourceClaimTemplateName: "computedomain-daemon-test",
		ImageName:                 "example.com/dra-driver-nvidia-gpu:test",
		ImagePullPolicy:           corev1.PullIfNotPresent,
		MaxNodesPerIMEXDomain:     18,
		LogVerbosity:              4,
	}
}

func TestDaemonSetTemplateRendersImagePullPolicy(t *testing.T) {
	for _, policy := range []corev1.PullPolicy{corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever} {
		t.Run(string(policy), func(t *testing.T) {
			tmpl, err := template.ParseFiles("../../templates/compute-domain-daemon.tmpl.yaml")
			require.NoError(t, err)
			data := baseDaemonSetTemplateData()
			data.ImagePullPolicy = policy
			data.ImagePullSecretNames = []string{"registry-secret"}

			var out bytes.Buffer
			require.NoError(t, tmpl.Execute(&out, data))
			var ds appsv1.DaemonSet
			require.NoError(t, yaml.Unmarshal(out.Bytes(), &ds))
			require.Len(t, ds.Spec.Template.Spec.Containers, 1)
			require.Equal(t, policy, ds.Spec.Template.Spec.Containers[0].ImagePullPolicy)
			require.Equal(t, data.ImageName, ds.Spec.Template.Spec.Containers[0].Image)
			require.Equal(t, []corev1.LocalObjectReference{{Name: "registry-secret"}}, ds.Spec.Template.Spec.ImagePullSecrets)
		})
	}
}

func TestRendersPriorityClass(t *testing.T) {
	tmpl, err := template.ParseFiles("../../templates/compute-domain-daemon.tmpl.yaml")
	require.NoError(t, err)

	data := baseDaemonSetTemplateData()
	data.PriorityClassName = "system-node-critical"

	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, data))

	require.Contains(t, out.String(), "priorityClassName: system-node-critical")
	// The resource claim reference for the CD daemon's dynamic
	// ResourceClaimTemplate must remain untouched.
	require.Contains(t, out.String(), "claims:")
	require.Contains(t, out.String(), "- name: compute-domain-daemon")
}

func TestOmitsPriorityClassWhenUnset(t *testing.T) {
	tmpl, err := template.ParseFiles("../../templates/compute-domain-daemon.tmpl.yaml")
	require.NoError(t, err)

	data := baseDaemonSetTemplateData()

	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, data))

	require.NotContains(t, out.String(), "priorityClassName")
	// The claims block (unrelated to priorityClassName) must still render.
	require.Contains(t, out.String(), "claims:")
}

func TestDaemonSetTemplateRendersIMEXConfigOverrides(t *testing.T) {
	tmpl, err := template.ParseFiles("../../templates/compute-domain-daemon.tmpl.yaml")
	require.NoError(t, err)

	data := baseDaemonSetTemplateData()
	data.IMEXConfigOverrides = map[string]string{
		"IMEX_NODE_DISCONNECTED_GRACE_TIME": "45",
	}

	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, data))

	require.Contains(t, out.String(), "- name: IMEX_CONFIG_OVERRIDES")
	require.Contains(t, out.String(), "IMEX_NODE_DISCONNECTED_GRACE_TIME=45,")
}

func TestDaemonSetTemplateOmitsIMEXConfigOverridesWhenUnset(t *testing.T) {
	tmpl, err := template.ParseFiles("../../templates/compute-domain-daemon.tmpl.yaml")
	require.NoError(t, err)

	data := baseDaemonSetTemplateData()

	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, data))

	require.NotContains(t, out.String(), "IMEX_CONFIG_OVERRIDES")
}
