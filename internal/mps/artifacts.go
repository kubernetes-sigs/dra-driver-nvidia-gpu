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

package mps

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	transformroot "github.com/NVIDIA/nvidia-container-toolkit/pkg/nvcdi/transform/root"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

// Artifacts contains the file mounts and search paths needed by an MPS daemon.
type Artifacts struct {
	Mounts             []*cdispec.Mount
	LibraryDirectories []string
	ControlPath        string
	BinaryPath         string
}

// FromCDI selects MPS artifacts without modifying the cached CDI discovery result.
func FromCDI(edits *cdispec.ContainerEdits, driverRoot, hostDriverRoot string) (*Artifacts, error) {
	if edits == nil {
		return nil, fmt.Errorf("missing driver CDI edits")
	}

	artifacts := &Artifacts{}
	mounts := make(map[string]*cdispec.Mount)
	var binaryDirectories, libraryDirectories []string
	var control, server, cuda bool
	for _, mount := range edits.Mounts {
		if mount == nil {
			continue
		}
		name := filepath.Base(mount.ContainerPath)
		isControl := name == "nvidia-cuda-mps-control"
		isServer := name == "nvidia-cuda-mps-server"
		isCUDA := strings.HasPrefix(name, "libcuda.so.") || name == "libcuda.so"
		isLibrary := isCUDA || strings.HasPrefix(name, "libcudadebugger.so") ||
			strings.HasPrefix(name, "libnvidia-") && strings.Contains(name, ".so")
		if !isControl && !isServer && !isLibrary {
			continue
		}
		if !filepath.IsAbs(mount.HostPath) || !filepath.IsAbs(mount.ContainerPath) {
			return nil, fmt.Errorf("MPS mount paths must be absolute: %q -> %q", mount.HostPath, mount.ContainerPath)
		}
		path := filepath.Clean(mount.ContainerPath)
		if previous, exists := mounts[path]; exists {
			if previous.HostPath != mount.HostPath {
				return nil, fmt.Errorf("conflicting MPS mounts at %q", path)
			}
			continue
		}
		artifact := *mount
		artifact.ContainerPath = path
		mounts[path] = &artifact
		artifacts.Mounts = append(artifacts.Mounts, &artifact)
		if isLibrary {
			libraryDirectories = append(libraryDirectories, filepath.Dir(path))
		}
		if isControl || isServer {
			binaryDirectories = append(binaryDirectories, filepath.Dir(path))
		}
		if isControl {
			if control {
				return nil, fmt.Errorf("multiple MPS control binaries discovered")
			}
			artifacts.ControlPath = path
			control = true
		}
		if isServer {
			if server {
				return nil, fmt.Errorf("multiple MPS server binaries discovered")
			}
			server = true
		}
		cuda = cuda || isCUDA
	}
	if !control || !server || !cuda {
		return nil, fmt.Errorf("incomplete MPS driver artifacts: control=%t, server=%t, libcuda=%t", control, server, cuda)
	}

	// Discovery runs in the plugin container, but hostPath volumes use host paths.
	spec := &cdispec.Spec{ContainerEdits: cdispec.ContainerEdits{Mounts: artifacts.Mounts}}
	if err := transformroot.New(
		transformroot.WithRoot(driverRoot),
		transformroot.WithTargetRoot(hostDriverRoot),
		transformroot.WithRelativeTo("host"),
	).Transform(spec); err != nil {
		return nil, fmt.Errorf("translate MPS driver mounts: %w", err)
	}
	slices.SortFunc(artifacts.Mounts, func(a, b *cdispec.Mount) int {
		return strings.Compare(a.ContainerPath, b.ContainerPath)
	})
	slices.Sort(libraryDirectories)
	artifacts.LibraryDirectories = slices.Compact(libraryDirectories)
	slices.Sort(binaryDirectories)
	artifacts.BinaryPath = strings.Join(slices.Compact(binaryDirectories), ":")
	return artifacts, nil
}
