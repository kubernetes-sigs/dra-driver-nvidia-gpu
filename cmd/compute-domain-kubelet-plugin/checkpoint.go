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

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager/checksum"
)

type Checkpoint struct {
	// Note: The Checksum below is only associated with the V1 checkpoint
	// (because it doesn't have an embedded one). All future versions have
	// their checksum directly embedded in them to better support
	// downgrades. This checksum will be removed once the V1 checkpoint is
	// no longer supported.
	Checksum checksum.Checksum `json:"checksum"`
	V1       *CheckpointV1     `json:"v1,omitempty"`
	V2       *CheckpointV2     `json:"v2,omitempty"`
	V3       *CheckpointV3     `json:"v3,omitempty"`
}

// startupCheckpoint reads only verified boot metadata before deciding whether
// recovery state belongs to this boot. A checkpoint from an earlier boot must
// be discarded without interpreting claims that this binary may not support.
type startupCheckpoint struct {
	Checkpoint
	currentBootID string
}

// UnmarshalCheckpoint verifies V3 integrity and reads the boot ID before decoding
// recovery entries. The checkpoint manager unmarshals before startup can check
// the boot ID, so normal unmarshalling would reject unsupported entries even
// when a reboot makes them obsolete. Same-boot and missing-ID checkpoints, and
// legacy formats, use the normal checkpoint reader.
func (cp *startupCheckpoint) UnmarshalCheckpoint(data []byte) error {
	if cp.currentBootID != "" {
		var envelope struct {
			V3 json.RawMessage `json:"v3"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return fmt.Errorf("decode checkpoint envelope: %w", err)
		}
		if envelope.V3 != nil {
			var metadata struct {
				NodeBootID string `json:"nodeBootID"`
			}
			v3, err := decodeCheckpointV3(envelope.V3, &metadata)
			if err != nil {
				return err
			}
			if metadata.NodeBootID != "" && metadata.NodeBootID != cp.currentBootID {
				v3.NodeBootID = metadata.NodeBootID
				cp.Checkpoint = Checkpoint{V3: v3}
				return nil
			}
		}
	}
	return cp.Checkpoint.UnmarshalCheckpoint(data)
}

// ToLatestVersion returns only the boot ID for obsolete state so startup can
// invalidate it without converting or validating its recovery entries.
func (cp *startupCheckpoint) ToLatestVersion() (*Checkpoint, error) {
	storedBootID := cp.GetNodeBootID()
	if cp.currentBootID != "" && storedBootID != "" && storedBootID != cp.currentBootID {
		return &Checkpoint{V3: &CheckpointV3{NodeBootID: storedBootID}}, nil
	}
	return cp.Checkpoint.ToLatestVersion()
}

func (cp *Checkpoint) ToLatestVersion() (*Checkpoint, error) {
	latest := &Checkpoint{}
	var legacy *CheckpointV2
	switch {
	case cp.V3 != nil:
		v3 := cp.V3
		if v3.Data != "" || v3.Checksum != 0 || v3.decoded {
			if !v3.decoded {
				var payload checkpointV3Data
				if err := v3.decode(&payload); err != nil {
					return nil, err
				}
				v3 = &CheckpointV3{PreparedClaims: payload.PreparedClaims, NodeBootID: payload.NodeBootID}
			} else if err := v3.Checksum.Verify([]byte(v3.Data)); err != nil {
				return nil, fmt.Errorf("verify v3 payload: %w", err)
			}
			if err := v3.Validate(); err != nil {
				return nil, fmt.Errorf("validate v3 state: %w", err)
			}
		}
		latest.V3 = &CheckpointV3{PreparedClaims: v3.PreparedClaims, NodeBootID: v3.NodeBootID}
	case cp.V2 != nil:
		legacy = cp.V2
	case cp.V1 != nil:
		legacy = cp.V1.ToV2()
	default:
		latest.V3 = &CheckpointV3{}
	}
	if legacy != nil {
		payload, err := convertCheckpoint[checkpointV3Data](legacy)
		if err != nil {
			return nil, fmt.Errorf("convert legacy checkpoint: %w", err)
		}
		latest.V3 = &CheckpointV3{PreparedClaims: payload.PreparedClaims, NodeBootID: payload.NodeBootID}
	}
	if latest.V3.PreparedClaims == nil {
		latest.V3.PreparedClaims = make(PreparedClaimsByUID)
	}
	return latest, nil
}

func (cp *Checkpoint) MarshalCheckpoint() ([]byte, error) {
	cp, err := cp.ToLatestVersion()
	if err != nil {
		return nil, err
	}
	if err := cp.V3.Validate(); err != nil {
		return nil, fmt.Errorf("validate checkpoint before write: %w", err)
	}
	// Capture the working state once before constructing any compatibility copy.
	cp.V3, err = newCheckpointV3(cp.V3.payload())
	if err != nil {
		return nil, err
	}
	v2, err := convertCheckpoint[CheckpointV2](json.RawMessage(cp.V3.Data))
	if err != nil {
		return nil, fmt.Errorf("project v2 checkpoint: %w", err)
	}
	cp.V2 = &v2
	cp.V1 = cp.V2.ToV1()
	if err := cp.SetChecksumV1(); err != nil {
		return nil, fmt.Errorf("error setting v1 checksum: %w", err)
	}
	if err := cp.SetChecksumV2(); err != nil {
		return nil, fmt.Errorf("error setting v2 checksum: %w", err)
	}
	return json.Marshal(*cp)
}

func (cp *Checkpoint) SetChecksumV1() error {
	v2 := cp.V2
	v3 := cp.V3
	cp.V2 = nil
	cp.V3 = nil
	defer func() {
		cp.V2 = v2
		cp.V3 = v3
	}()

	cp.Checksum = 0
	out, err := json.Marshal(*cp)
	if err != nil {
		return err
	}
	cp.Checksum = checksum.New(out)
	return nil
}

func (cp *Checkpoint) SetChecksumV2() error {
	cp.V2.Checksum = 0
	out, err := json.Marshal(*cp.V2)
	if err != nil {
		return err
	}
	cp.V2.Checksum = checksum.New(out)
	return nil
}

func (cp *Checkpoint) UnmarshalCheckpoint(data []byte) error {
	// Raw sections prevent malformed or evolving legacy types from interfering
	// with V3 recovery. Presence must distinguish an absent V3 from explicit null.
	var envelope struct {
		V3 json.RawMessage `json:"v3"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("decode checkpoint envelope: %w", err)
	}
	if envelope.V3 != nil {
		var state checkpointV3Data
		v3, err := decodeCheckpointV3(envelope.V3, &state)
		if err != nil {
			return err
		}
		v3.PreparedClaims = state.PreparedClaims
		v3.NodeBootID = state.NodeBootID
		v3.decoded = true
		if err := v3.Validate(); err != nil {
			return fmt.Errorf("validate v3 state: %w", err)
		}
		*cp = Checkpoint{V3: v3}
		return nil
	}
	// If we can unmarshal to a Checkpoint directly we are done
	var legacy Checkpoint
	if err := json.Unmarshal(data, &legacy); err == nil {
		if legacy.V1 == nil && legacy.V2 == nil {
			return fmt.Errorf("checkpoint has no supported version")
		}
		*cp = legacy
		return nil
	}

	// Otherwise attempt to unmarshal to a Checkpoint2503RC2
	// TODO: Remove this one release cycle following the v25.3.0 release
	var cp2503rc2 Checkpoint2503RC2
	if err := cp2503rc2.UnmarshalCheckpoint(data); err != nil {
		return fmt.Errorf("unable to unmarshal as %T or %T", *cp, cp2503rc2)
	}

	// If that succeeded, verify its checksum...
	if err := cp2503rc2.VerifyChecksum(); err != nil {
		return fmt.Errorf("error verifying checksum for %T: %w", cp2503rc2, err)
	}

	// And then convert it to the v1 checkpoint format and try again
	cpconv, err := cp2503rc2.ToV1()
	if err != nil {
		return err
	}
	data, err = cpconv.MarshalCheckpoint()
	if err != nil {
		return fmt.Errorf("error remarshalling %T after conversion from %T: %w", cpconv, cp2503rc2, err)
	}

	return cp.UnmarshalCheckpoint(data)
}

func (cp *Checkpoint) VerifyChecksum() error {
	if cp.V3 != nil {
		return cp.V3.Checksum.Verify([]byte(cp.V3.Data))
	}
	if err := cp.VerifyChecksumV1(); err != nil {
		return err
	}
	if err := cp.VerifyChecksumV2(); err != nil {
		return err
	}
	return nil
}

func (cp *Checkpoint) VerifyChecksumV1() error {
	ck := cp.Checksum
	v2 := cp.V2
	v3 := cp.V3
	cp.V2 = nil
	cp.V3 = nil
	defer func() {
		cp.Checksum = ck
		cp.V2 = v2
		cp.V3 = v3
	}()

	cp.Checksum = 0
	out, err := json.Marshal(*cp)
	if err != nil {
		return err
	}

	return ck.Verify(out)
}

func (cp *Checkpoint) VerifyChecksumV2() error {
	if cp.V2 == nil {
		return nil
	}

	ck := cp.V2.Checksum
	defer func() {
		cp.V2.Checksum = ck
	}()

	cp.V2.Checksum = 0
	out, err := json.Marshal(*cp.V2)
	if err != nil {
		return err
	}

	return ck.Verify(out)
}

func (cp *Checkpoint) GetNodeBootID() string {
	if cp.V3 != nil {
		return cp.V3.NodeBootID
	}
	if cp.V2 != nil {
		return cp.V2.NodeBootID
	}
	return ""
}
