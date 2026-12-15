/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"fmt"
	"sync"
)

const maxIndices = 16

type GPUIndexer interface {
	Get(pciBusID PCIBusID) int
	Reserve(index int, pciBusID PCIBusID) int
	Unreserve(index int, pciBusID PCIBusID) error
}

type gpuIndexer struct {
	sync.Mutex
	indices  map[int]PCIBusID
	capacity int
}

func NewGPUIndexer(capacity int) *gpuIndexer {
	return &gpuIndexer{
		indices:  make(map[int]PCIBusID),
		capacity: capacity,
	}
}

// Get the index for a given PCI bus ID.
// If the PCI bus ID is not reserved, return -1.
func (i *gpuIndexer) Get(pciBusID PCIBusID) int {
	i.Lock()
	defer i.Unlock()
	for index, id := range i.indices {
		if id == pciBusID {
			return index
		}
	}
	return -1
}

// Reserve a new index for a given PCI bus ID.
// If the PCI bus ID is already reserved, return its index.
// If index is -1, a new index will be chosen automatically and reserved.
// If index is reserved for the given PCI bus ID, return the index.
// If index is reserved for a different PCI bus ID, a new index will
// be chosen and reserved for the given PCI bus ID.
func (i *gpuIndexer) Reserve(index int, pciBusID PCIBusID) int {
	i.Lock()
	defer i.Unlock()

	for idx, id := range i.indices {
		if id == pciBusID {
			return idx
		}
	}

	if index == -1 {
		index = i.getNextAvailableIndex()
		if index == -1 {
			return -1
		}
	}
	if existing, ok := i.indices[index]; ok {
		if existing == pciBusID {
			return index
		}
		index = i.getNextAvailableIndex()
		if index == -1 {
			return -1
		}
	}
	i.indices[index] = pciBusID
	return index
}

// Unreserve an index for a given PCI bus ID.
// If index is reserved for the given PCI bus ID, then its unreserved.
// If index is reserved for a different PCI bus ID, then we fail the
// task.
func (i *gpuIndexer) Unreserve(index int, pciBusID PCIBusID) error {
	i.Lock()
	defer i.Unlock()
	if existing, ok := i.indices[index]; ok {
		if existing == pciBusID {
			delete(i.indices, index)
			return nil
		}
		return fmt.Errorf("index %d is reserved by PCI bus ID %s", index, existing)
	}
	return nil
}

// getNextAvailableIndex returns the next available index in the
// range [0, capacity).
// If no index is available, return -1.
func (i *gpuIndexer) getNextAvailableIndex() int {
	for idx := 0; idx < i.capacity; idx++ {
		if _, ok := i.indices[idx]; !ok {
			return idx
		}
	}
	return -1
}
