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
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
)

type ResourceSliceByPCIBusIDV1 map[PCIBusID]resourceslice.Slice

type SliceCheckpointV1 struct {
	Checksum        checksum.Checksum         `json:"checksum"`
	SliceByPCIBusID ResourceSliceByPCIBusIDV1 `json:"slices"`
	// NodeBootID is the Linux kernel boot_id
	// for the node when this checkpoint was last validated at plugin startup.
	// If it differs from the current boot id, prepared claims are invalid (reboot).
	NodeBootID string `json:"nodeBootID"`
}
