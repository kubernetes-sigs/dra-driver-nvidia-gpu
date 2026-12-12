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
	"encoding/json"
	"fmt"

	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
)

type SliceCheckpoint struct {
	V1 *SliceCheckpointV1 `json:"v1,omitempty"`
}

func (s *SliceCheckpoint) ToLatestVersion() *SliceCheckpoint {
	latest := &SliceCheckpoint{}
	switch {
	case s.V1 != nil:
		latest.V1 = s.V1
	default:
		latest.V1 = &SliceCheckpointV1{}
	}
	return latest
}

func (s *SliceCheckpoint) MarshalCheckpoint() ([]byte, error) {
	s = s.ToLatestVersion()
	if err := s.SetChecksum(); err != nil {
		return nil, fmt.Errorf("error setting checksum: %w", err)
	}
	return json.Marshal(*s)
}

func (s *SliceCheckpoint) SetChecksum() error {
	if s.V1 != nil {
		if err := s.SetChecksumV1(); err != nil {
			return fmt.Errorf("error setting v1 checksum: %w", err)
		}
	}
	return nil
}

func (s *SliceCheckpoint) SetChecksumV1() error {
	s.V1.Checksum = 0
	out, err := json.Marshal(*s.V1)
	if err != nil {
		return fmt.Errorf("error marshalling v1: %w", err)
	}
	s.V1.Checksum = checksum.New(out)
	return nil
}

func (s *SliceCheckpoint) UnmarshalCheckpoint(data []byte) error {
	return json.Unmarshal(data, s)
}

func (s *SliceCheckpoint) VerifyChecksum() error {
	if s.V1 != nil {
		if err := s.VerifyChecksumV1(); err != nil {
			return fmt.Errorf("error verifying v1 checksum: %w", err)
		}
	}
	return nil
}

func (s *SliceCheckpoint) VerifyChecksumV1() error {
	cs := s.V1.Checksum
	s.V1.Checksum = 0
	out, err := json.Marshal(*s.V1)
	if err != nil {
		return fmt.Errorf("error marshalling v1: %w", err)
	}
	return cs.Verify(out)
}

func (s *SliceCheckpoint) GetNodeBootID() string {
	if s.V1 != nil {
		return s.V1.NodeBootID
	}
	return ""
}
