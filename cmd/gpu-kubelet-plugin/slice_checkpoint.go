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
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
)

type SliceCheckpoint struct {
	V1 *SliceCheckpointV1 `json:"v1,omitempty"`

	// Keep the verified bytes for the checkpoint manager's VerifyChecksum call.
	// Decoding into resourceslice.Slice can add or drop fields across versions.
	payload []byte
}

func (s *SliceCheckpoint) ToLatestVersion() *SliceCheckpoint {
	v1 := &SliceCheckpointV1{}
	if s.V1 != nil {
		*v1 = *s.V1
		v1.Checksum = 0
	}
	if v1.SliceByPCIBusID == nil {
		v1.SliceByPCIBusID = make(ResourceSliceByPCIBusIDV1)
	}
	return &SliceCheckpoint{V1: v1}
}

func (s *SliceCheckpoint) MarshalCheckpoint() ([]byte, error) {
	cp := s.ToLatestVersion()
	payload, err := json.Marshal(cp.V1)
	if err != nil {
		return nil, fmt.Errorf("serialize slice checkpoint v1: %w", err)
	}
	cp.V1.Checksum = checksum.New(payload)
	return json.Marshal(cp)
}

func (s *SliceCheckpoint) UnmarshalCheckpoint(data []byte) error {
	var envelope struct {
		V1 json.RawMessage `json:"v1"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("decode slice checkpoint envelope: %w", err)
	}
	if envelope.V1 == nil {
		return fmt.Errorf("slice checkpoint has no supported version")
	}
	sum, payload, err := sliceCheckpointV1Payload(envelope.V1)
	if err != nil {
		return fmt.Errorf("read slice checkpoint v1 checksum: %w", err)
	}
	if err := sum.Verify(payload); err != nil {
		return fmt.Errorf("verify slice checkpoint v1: %w", err)
	}
	var v1 SliceCheckpointV1
	if err := json.Unmarshal(payload, &v1); err != nil {
		return fmt.Errorf("decode slice checkpoint v1: %w", err)
	}
	v1.Checksum = sum
	*s = SliceCheckpoint{V1: &v1, payload: payload}
	return nil
}

// V1 checksums the entire object with its checksum set to zero. Locate that
// top-level value in the RawMessage copy so every other byte stays as written.
func sliceCheckpointV1Payload(raw []byte) (checksum.Checksum, []byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	open, err := dec.Token()
	if err != nil {
		return 0, nil, err
	}
	if open != json.Delim('{') {
		return 0, nil, fmt.Errorf("expected a JSON object")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return 0, nil, err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return 0, nil, err
		}
		if key != "checksum" {
			continue
		}
		sum, err := strconv.ParseUint(string(value), 10, 64)
		if err != nil {
			return 0, nil, err
		}
		end := int(dec.InputOffset())
		return checksum.Checksum(sum), slices.Replace(raw, end-len(value), end, '0'), nil
	}
	return 0, nil, fmt.Errorf("missing checksum")
}

func (s *SliceCheckpoint) VerifyChecksum() error {
	if s.V1 == nil || s.payload == nil {
		return fmt.Errorf("no slice checkpoint payload to verify")
	}
	return s.V1.Checksum.Verify(s.payload)
}

func (s *SliceCheckpoint) GetNodeBootID() string {
	if s.V1 != nil {
		return s.V1.NodeBootID
	}
	return ""
}
