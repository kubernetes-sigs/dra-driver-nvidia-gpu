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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGPUIndexerGet(t *testing.T) {
	indexer := NewGPUIndexer(3)
	require.Equal(t, -1, indexer.Get("0000:01:00.0"))
	require.Equal(t, 0, indexer.Reserve(0, "0000:01:00.0"))
	require.Equal(t, 2, indexer.Reserve(2, "0000:02:00.0"))

	for name, tc := range map[string]struct {
		pciBusID PCIBusID
		want     int
	}{
		"index zero":    {pciBusID: "0000:01:00.0", want: 0},
		"nonzero index": {pciBusID: "0000:02:00.0", want: 2},
		"unknown GPU":   {pciBusID: "0000:03:00.0", want: -1},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, indexer.Get(tc.pciBusID))
		})
	}
}

func TestGPUIndexerReserve(t *testing.T) {
	const (
		firstGPU  = "0000:01:00.0"
		secondGPU = "0000:02:00.0"
		thirdGPU  = "0000:03:00.0"
	)
	for name, tc := range map[string]struct {
		capacity int
		reserved map[int]PCIBusID
		index    int
		pciBusID PCIBusID
		want     int
	}{
		"explicit index": {
			capacity: 3, index: 2, pciBusID: firstGPU, want: 2,
		},
		"explicit index for existing GPU preserves reservation": {
			capacity: 3, reserved: map[int]PCIBusID{0: firstGPU, 1: secondGPU},
			index: 2, pciBusID: secondGPU, want: 1,
		},
		"automatic index starts at zero": {
			capacity: 3, index: -1, pciBusID: firstGPU, want: 0,
		},
		"automatic index skips reservations": {
			capacity: 3, reserved: map[int]PCIBusID{0: firstGPU, 1: secondGPU},
			index: -1, pciBusID: thirdGPU, want: 2,
		},
		"automatic index chooses lowest gap": {
			capacity: 3, reserved: map[int]PCIBusID{0: firstGPU, 2: secondGPU},
			index: -1, pciBusID: thirdGPU, want: 1,
		},
		"same reservation is idempotent at capacity": {
			capacity: 1, reserved: map[int]PCIBusID{0: firstGPU},
			index: 0, pciBusID: firstGPU, want: 0,
		},
		"conflict chooses lowest available index": {
			capacity: 3, reserved: map[int]PCIBusID{1: firstGPU},
			index: 1, pciBusID: secondGPU, want: 0,
		},
		"conflict fails at capacity": {
			capacity: 2, reserved: map[int]PCIBusID{0: firstGPU, 1: secondGPU},
			index: 0, pciBusID: thirdGPU, want: -1,
		},
		"automatic index fails at capacity": {
			capacity: 2, reserved: map[int]PCIBusID{0: firstGPU, 1: secondGPU},
			index: -1, pciBusID: thirdGPU, want: -1,
		},
		"automatic index fails with zero capacity": {
			capacity: 0, index: -1, pciBusID: firstGPU, want: -1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			indexer := NewGPUIndexer(tc.capacity)
			for index, pciBusID := range tc.reserved {
				require.Equal(t, index, indexer.Reserve(index, pciBusID))
			}

			require.Equal(t, tc.want, indexer.Reserve(tc.index, tc.pciBusID))
			require.Equal(t, tc.want, indexer.Get(tc.pciBusID))
			require.NotContains(t, indexer.indices, -1)
			for index, pciBusID := range tc.reserved {
				require.Equal(t, index, indexer.Get(pciBusID))
			}
		})
	}
}

func TestGPUIndexerUnreserve(t *testing.T) {
	for name, tc := range map[string]struct {
		index    int
		pciBusID PCIBusID
		wantErr  string
		want     int
	}{
		"matching reservation": {
			index: 1, pciBusID: "0000:01:00.0", want: -1,
		},
		"different GPU preserves reservation": {
			index: 1, pciBusID: "0000:02:00.0", want: 1,
			wantErr: "index 1 is reserved by PCI bus ID 0000:01:00.0",
		},
		"unreserved index is a no-op": {
			index: 0, pciBusID: "0000:01:00.0", want: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			indexer := NewGPUIndexer(2)
			require.Equal(t, 1, indexer.Reserve(1, "0000:01:00.0"))

			err := indexer.Unreserve(tc.index, tc.pciBusID)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, indexer.Get("0000:01:00.0"))
			require.Equal(t, -1, indexer.Get("0000:02:00.0"))
		})
	}
}

func TestGPUIndexerReusesReleasedIndex(t *testing.T) {
	indexer := NewGPUIndexer(2)
	require.Equal(t, 0, indexer.Reserve(-1, "0000:01:00.0"))
	require.Equal(t, 1, indexer.Reserve(-1, "0000:02:00.0"))

	require.NoError(t, indexer.Unreserve(0, "0000:01:00.0"))
	require.NoError(t, indexer.Unreserve(0, "0000:01:00.0"))
	require.Equal(t, -1, indexer.Get("0000:01:00.0"))
	require.Equal(t, 0, indexer.Reserve(-1, "0000:03:00.0"))
	require.Equal(t, 0, indexer.Get("0000:03:00.0"))
	require.Equal(t, 1, indexer.Get("0000:02:00.0"))
}
