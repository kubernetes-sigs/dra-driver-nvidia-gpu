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

// Package checksum implements the checksum used by existing checkpoint files.
package checksum

import (
	"hash/fnv"

	"k8s.io/utils/dump"

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager/errors"
)

// Checksum is the numeric checksum stored in a checkpoint.
type Checksum uint64

// New computes the checksum in the format used by the kubelet checkpoint manager.
func New(data []byte) Checksum {
	// Checkpoints written by kubelet checkpointmanager hash the dump of the
	// byte slice. Preserve that representation for upgrade and downgrade.
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(dump.ForHash(data)))
	return Checksum(hash.Sum32())
}

// Verify reports a corrupt checkpoint if the data's checksum differs from sum.
func (sum Checksum) Verify(data []byte) error {
	if sum != New(data) {
		return errors.ErrCorruptCheckpoint
	}
	return nil
}
