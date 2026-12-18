/*
 * Copyright 2026 The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package mps_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/mps"
)

const mpsTemplatePath = "../../templates/mps-control-daemon.tmpl.yaml"

func mpsTestData() mps.TemplateData {
	return mps.TemplateData{
		NodeName: "node-a", MpsControlDaemonNamespace: "dra-driver-nvidia-gpu", MpsControlDaemonName: "mps-test",
		CUDA_VISIBLE_DEVICES: "GPU-0", DefaultActiveThreadPercentage: "50",
		DefaultPinnedDeviceMemoryLimits: map[string]string{"GPU-0": "8192M"},
		MpsShmDirectory:                 "/state/shm", MpsPipeDirectory: "/state/pipe", MpsLogDirectory: "/state/log",
		MpsImageName: "registry.example.com/dra-driver:dev", MpsImagePullPolicy: "Always",
		MpsImagePullSecretNames: []string{"regcred", "mirrorcred"}, ServiceAccountName: "mps-service-account",
		Artifacts: &mps.Artifacts{
			ControlPath: "/opt/driver bin/nvidia-cuda-mps-control", BinaryPath: "/opt/driver bin",
			LibraryDirectories: []string{"/opt/driver libs"},
			Mounts: []*cdispec.Mount{
				{HostPath: "/usr/local/bin/nvidia-cuda-mps-control", ContainerPath: "/opt/driver bin/nvidia-cuda-mps-control"},
				{HostPath: "/usr/local/bin/nvidia-cuda-mps-server", ContainerPath: "/opt/driver bin/nvidia-cuda-mps-server"},
				{HostPath: "/usr/local/lib/libcuda.so.615.71.10", ContainerPath: "/opt/driver libs/libcuda.so.615.71.10"},
			},
		},
	}
}

func TestRenderMpsControlDaemonDeployment(t *testing.T) {
	data := mpsTestData()
	deployment, err := mps.RenderDeployment(mpsTemplatePath, data)
	require.NoError(t, err)
	spec := deployment.Spec.Template.Spec
	require.Equal(t, data.ServiceAccountName, spec.ServiceAccountName)
	require.Equal(t, []corev1.LocalObjectReference{{Name: "regcred"}, {Name: "mirrorcred"}}, spec.ImagePullSecrets)
	require.Len(t, spec.Containers, 1)
	c := spec.Containers[0]
	require.Equal(t, corev1.PullAlways, c.ImagePullPolicy)
	require.Len(t, c.VolumeMounts, 6)
	require.Len(t, spec.Volumes, 6)
	for i, artifact := range data.Artifacts.Mounts {
		require.Equal(t, artifact.ContainerPath, c.VolumeMounts[i].MountPath)
		require.True(t, c.VolumeMounts[i].ReadOnly)
		require.Equal(t, c.VolumeMounts[i].Name, spec.Volumes[i].Name)
		require.Equal(t, artifact.HostPath, spec.Volumes[i].HostPath.Path)
		require.Equal(t, corev1.HostPathFile, *spec.Volumes[i].HostPath.Type)
	}
	for i, path := range []string{"/dev/shm", "/tmp/nvidia-mps", "/var/log/nvidia-mps"} {
		require.Equal(t, path, c.VolumeMounts[i+3].MountPath)
		require.False(t, c.VolumeMounts[i+3].ReadOnly)
	}
	require.Equal(t, []string{"cat", "/var/log/nvidia-mps/startup.log"}, c.StartupProbe.Exec.Command)
	require.Equal(t, []string{"mps-control-daemon", "/opt/driver libs"}, c.Args[1:])
	for _, removed := range []string{"chroot", "LD_LIBRARY_PATH", "for dir", "ln -s", "/driver-root"} {
		require.NotContains(t, c.Args[0], removed)
	}
}

func TestMpsControlDaemonRunner(t *testing.T) {
	for _, failCache := range []bool{false, true} {
		name := "starts after cache update"
		if failCache {
			name = "cache failure prevents startup"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			tools := filepath.Join(tmp, "container tools")
			bin := filepath.Join(tmp, "driver bin")
			logDir := filepath.Join(tmp, "log")
			for _, dir := range []string{tools, bin, logDir} {
				require.NoError(t, os.MkdirAll(dir, 0o755))
			}
			writeTool := func(path, body string) {
				require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nset -e\n"+body), 0o755))
			}
			writeTool(filepath.Join(tools, "ldconfig"), `printf 'ldconfig:%s\n' "$@" >> "$RECORD"
if [ "$FAIL_CACHE" = true ]; then exit 1; fi
`)
			writeTool(filepath.Join(bin, "nvidia-cuda-mps-control"), `printf 'control:%s:%s:%s\n' "$*" "$CUDA_MPS_PIPE_DIRECTORY" "$CUDA_MPS_LOG_DIRECTORY" >> "$RECORD"
if [ "$1" = -d ]; then nvidia-cuda-mps-server; else cat >> "$RECORD"; fi
`)
			writeTool(filepath.Join(bin, "nvidia-cuda-mps-server"), `printf 'server\n' >> "$RECORD"`)
			writeTool(filepath.Join(tools, "tail"), `printf 'tail\n' >> "$RECORD"`)

			data := mpsTestData()
			data.MultiUser = true
			data.Artifacts.ControlPath = filepath.Join(bin, "nvidia-cuda-mps-control")
			data.Artifacts.BinaryPath = bin
			deployment, err := mps.RenderDeployment(mpsTemplatePath, data)
			require.NoError(t, err)
			c := deployment.Spec.Template.Spec.Containers[0]
			replacer := strings.NewReplacer("/sbin/ldconfig", `"`+filepath.Join(tools, "ldconfig")+`"`, "/var/log/nvidia-mps", logDir)
			args := append([]string{"-c", replacer.Replace(c.Args[0])}, c.Args[1:]...)
			cmd := exec.Command("sh", args...)
			record := filepath.Join(tmp, "record")
			cacheFailure := "false"
			if failCache {
				cacheFailure = "true"
			}
			cmd.Env = []string{"PATH=" + tools + ":" + os.Getenv("PATH"), "RECORD=" + record, "FAIL_CACHE=" + cacheFailure}
			for _, env := range c.Env {
				cmd.Env = append(cmd.Env, env.Name+"="+env.Value)
			}
			startup := filepath.Join(logDir, "startup.log")
			require.NoError(t, os.WriteFile(startup, []byte("stale"), 0o644))
			out, err := cmd.CombinedOutput()
			if failCache {
				require.Error(t, err, string(out))
				require.NoFileExists(t, startup)
			} else {
				require.NoError(t, err, string(out))
				contents, err := os.ReadFile(startup)
				require.NoError(t, err)
				require.Equal(t, "startup complete\n", string(contents))
			}
			recorded, err := os.ReadFile(record)
			require.NoError(t, err)
			expected := "ldconfig:/opt/driver libs\n"
			if !failCache {
				expected += "control:-d -M:/tmp/nvidia-mps:/var/log/nvidia-mps\nserver\n" +
					"control::/tmp/nvidia-mps:/var/log/nvidia-mps\nset_default_active_thread_percentage 50\n" +
					"control::/tmp/nvidia-mps:/var/log/nvidia-mps\nset_default_device_pinned_mem_limit GPU-0 8192M\ntail\n"
			}
			require.Equal(t, expected, string(recorded))
		})
	}
}
