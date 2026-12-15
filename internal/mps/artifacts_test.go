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
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/mps"
)

func driverEdits(root string) *cdispec.ContainerEdits {
	paths := []string{
		"/usr/bin/nvidia-cuda-mps-server",
		"/usr/bin/nvidia-cuda-mps-control",
		"/usr/lib64/libcuda.so.615.71.10",
		"/usr/lib64/libcudadebugger.so.615.71.10",
		"/usr/lib64/libnvidia-ptxjitcompiler.so.615.71.10",
		"/usr/lib64/libc.so.6",
		"/usr/lib64/ld-linux-x86-64.so.2",
		"/usr/bin/sh",
		"/usr/bin/nvidia-smi",
		"/var/run/nvidia-persistenced/socket",
	}
	edits := &cdispec.ContainerEdits{}
	for _, path := range paths {
		edits.Mounts = append(edits.Mounts, &cdispec.Mount{
			HostPath: filepath.Join(root, path), ContainerPath: path, Options: []string{"bind", "ro"},
		})
	}
	return edits
}

func TestFromCDI(t *testing.T) {
	for _, hostRoot := range []string{"/", "/usr/local", "/run/nvidia/driver", "/opt/driver files"} {
		t.Run(hostRoot, func(t *testing.T) {
			edits := driverEdits("/driver-root")
			before := driverEdits("/driver-root")
			artifacts, err := mps.FromCDI(edits, "/driver-root", hostRoot)
			require.NoError(t, err)
			require.Equal(t, before, edits, "artifact preparation must not rewrite cached CDI paths")
			require.Equal(t, "/usr/bin/nvidia-cuda-mps-control", artifacts.ControlPath)
			require.Equal(t, "/usr/bin", artifacts.BinaryPath)
			require.Equal(t, []string{"/usr/lib64"}, artifacts.LibraryDirectories)
			var paths []string
			for _, mount := range artifacts.Mounts {
				paths = append(paths, mount.ContainerPath)
				require.Equal(t, filepath.Join(hostRoot, mount.ContainerPath), mount.HostPath)
			}
			require.Equal(t, []string{
				"/usr/bin/nvidia-cuda-mps-control", "/usr/bin/nvidia-cuda-mps-server",
				"/usr/lib64/libcuda.so.615.71.10", "/usr/lib64/libcudadebugger.so.615.71.10",
				"/usr/lib64/libnvidia-ptxjitcompiler.so.615.71.10",
			}, paths)
			slices.Reverse(edits.Mounts)
			reordered, err := mps.FromCDI(edits, "/driver-root", hostRoot)
			require.NoError(t, err)
			require.Equal(t, artifacts, reordered)
		})
	}
}

func TestFromCDIRejectsMissingArtifacts(t *testing.T) {
	for _, missing := range []string{"nvidia-cuda-mps-control", "nvidia-cuda-mps-server", "libcuda.so.615.71.10"} {
		t.Run(missing, func(t *testing.T) {
			edits := driverEdits("/driver-root")
			edits.Mounts = slices.DeleteFunc(edits.Mounts, func(m *cdispec.Mount) bool {
				return filepath.Base(m.ContainerPath) == missing
			})
			_, err := mps.FromCDI(edits, "/driver-root", "/usr/local")
			require.ErrorContains(t, err, "incomplete MPS driver artifacts")
		})
	}
}

func TestFromCDIDuplicateMounts(t *testing.T) {
	edits := driverEdits("/driver-root")
	duplicate := *edits.Mounts[0]
	edits.Mounts = append(edits.Mounts, &duplicate)
	artifacts, err := mps.FromCDI(edits, "/driver-root", "/usr/local")
	require.NoError(t, err)
	require.Len(t, artifacts.Mounts, 5)
	duplicate.HostPath = "/different/nvidia-cuda-mps-server"
	_, err = mps.FromCDI(edits, "/driver-root", "/usr/local")
	require.ErrorContains(t, err, "conflicting MPS mounts")
}

func TestFromCDICustomDirectories(t *testing.T) {
	edits := driverEdits("/driver-root")
	edits.Mounts[0].ContainerPath = "/opt/server bin/nvidia-cuda-mps-server"
	edits.Mounts[1].ContainerPath = "/opt/control bin/nvidia-cuda-mps-control"
	edits.Mounts[2].ContainerPath = "/opt/driver libs/libcuda.so.615.71.10"
	artifacts, err := mps.FromCDI(edits, "/driver-root", "/usr/local")
	require.NoError(t, err)
	require.Equal(t, "/opt/control bin:/opt/server bin", artifacts.BinaryPath)
	require.Equal(t, []string{"/opt/driver libs", "/usr/lib64"}, artifacts.LibraryDirectories)
}
