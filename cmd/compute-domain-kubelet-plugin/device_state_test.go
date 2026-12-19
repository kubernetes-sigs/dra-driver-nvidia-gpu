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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/common"
	pkgflags "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/imex"
	nvfake "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/nvidia.com/clientset/versioned/fake"
	nvinformers "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/nvidia.com/informers/externalversions"
)

type fakeCheckpointManager struct {
	checkpoint *Checkpoint
	list       []string
	// creates counts writes; an entry written and then deleted leaves no trace.
	creates int
	// getDelay is how long each GetCheckpoint call takes.
	getDelay time.Duration
	// getErr, if set, is what each GetCheckpoint call returns.
	getErr error
}

func (m *fakeCheckpointManager) CreateCheckpoint(_ string, checkpoint checkpointmanager.Checkpoint) error {
	m.creates++
	cp, ok := checkpoint.(*Checkpoint)
	if ok {
		var err error
		m.checkpoint, err = cp.ToLatestVersion()
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *fakeCheckpointManager) GetCheckpoint(_ string, checkpoint checkpointmanager.Checkpoint) error {
	time.Sleep(m.getDelay)
	if m.getErr != nil {
		return m.getErr
	}
	cp, ok := checkpoint.(*Checkpoint)
	if !ok {
		return nil
	}
	if m.checkpoint == nil {
		*cp = Checkpoint{}
		return nil
	}
	*cp = *m.checkpoint
	return nil
}

func (m *fakeCheckpointManager) RemoveCheckpoint(_ string) error {
	m.checkpoint = nil
	return nil
}

func (m *fakeCheckpointManager) ListCheckpoints() ([]string, error) {
	return m.list, nil
}

func TestGetOpaqueDeviceConfigs(t *testing.T) {
	t.Run("returns matching driver configs in class then claim order", func(t *testing.T) {
		configs := []resourceapi.DeviceAllocationConfiguration{
			opaqueConfig(t, resourceapi.AllocationConfigSourceClass, DriverName, []string{"class-request"}, channelConfig("class-domain")),
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, "other.example.com", []string{"ignored"}, channelConfig("ignored-domain")),
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"claim-request"}, daemonConfig("claim-domain")),
		}

		got, err := GetOpaqueDeviceConfigs(configapi.StrictDecoder, DriverName, configs)

		require.NoError(t, err)
		require.Len(t, got, 2)

		assert.Equal(t, []string{"class-request"}, got[0].Requests)
		channel, ok := got[0].Config.(*configapi.ComputeDomainChannelConfig)
		require.True(t, ok)
		assert.Equal(t, "class-domain", channel.DomainID)

		assert.Equal(t, []string{"claim-request"}, got[1].Requests)
		daemon, ok := got[1].Config.(*configapi.ComputeDomainDaemonConfig)
		require.True(t, ok)
		assert.Equal(t, "claim-domain", daemon.DomainID)
	})

	t.Run("rejects invalid source", func(t *testing.T) {
		configs := []resourceapi.DeviceAllocationConfiguration{
			opaqueConfig(t, resourceapi.AllocationConfigSource("invalid"), DriverName, nil, channelConfig("domain")),
		}

		_, err := GetOpaqueDeviceConfigs(configapi.StrictDecoder, DriverName, configs)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid config source")
	})

	t.Run("rejects missing opaque config", func(t *testing.T) {
		configs := []resourceapi.DeviceAllocationConfiguration{
			{Source: resourceapi.AllocationConfigSourceClass},
		}

		_, err := GetOpaqueDeviceConfigs(configapi.StrictDecoder, DriverName, configs)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "only opaque parameters are supported")
	})

	t.Run("wraps strict decode errors as permanent", func(t *testing.T) {
		configs := []resourceapi.DeviceAllocationConfiguration{
			{
				Source: resourceapi.AllocationConfigSourceClass,
				DeviceConfiguration: resourceapi.DeviceConfiguration{
					Opaque: &resourceapi.OpaqueDeviceConfiguration{
						Driver: DriverName,
						Parameters: runtime.RawExtension{
							Raw: []byte(`{"apiVersion":"resource.nvidia.com/v1beta1","kind":"ComputeDomainChannelConfig","domainID":"domain","unknown":"field"}`),
						},
					},
				},
			},
		}

		_, err := GetOpaqueDeviceConfigs(configapi.StrictDecoder, DriverName, configs)

		require.Error(t, err)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "error decoding config parameters")
	})
}

func TestGetConfigResultsMap(t *testing.T) {
	t.Run("uses default configs by device type", func(t *testing.T) {
		state := testDeviceState()
		status := claimStatus(
			[]resourceapi.DeviceRequestAllocationResult{
				allocationResult("channel-request", DriverName, "channel-0", nil),
				allocationResult("daemon-request", DriverName, "daemon-0", nil),
				allocationResult("other-request", "other.example.com", "channel-0", nil),
			},
		)

		got, err := state.getConfigResultsMap(&status, configapi.StrictDecoder)

		require.NoError(t, err)
		require.Len(t, got, 2)
		assertConfigResultDevices(t, got, ComputeDomainChannelType, "", []string{"channel-0"})
		assertConfigResultDevices(t, got, ComputeDomainDaemonType, "", []string{"daemon-0"})
	})

	t.Run("request configs override defaults and class configs", func(t *testing.T) {
		state := testDeviceState()
		status := claimStatus(
			[]resourceapi.DeviceRequestAllocationResult{
				allocationResult("channel-request", DriverName, "channel-0", nil),
				allocationResult("daemon-request", DriverName, "daemon-0", nil),
			},
			opaqueConfig(t, resourceapi.AllocationConfigSourceClass, DriverName, []string{"channel-request"}, channelConfig("class-domain")),
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"channel-request"}, channelConfig("claim-domain")),
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"daemon-request"}, daemonConfig("daemon-domain")),
		)

		got, err := state.getConfigResultsMap(&status, configapi.StrictDecoder)

		require.NoError(t, err)
		require.Len(t, got, 2)
		assertConfigResultDevices(t, got, ComputeDomainChannelType, "claim-domain", []string{"channel-0"})
		assertConfigResultDevices(t, got, ComputeDomainDaemonType, "daemon-domain", []string{"daemon-0"})
		assertNoConfigResult(t, got, ComputeDomainChannelType, "class-domain")
	})

	t.Run("rejects requested devices that are not allocatable", func(t *testing.T) {
		state := testDeviceState()
		status := claimStatus(
			[]resourceapi.DeviceRequestAllocationResult{
				allocationResult("channel-request", DriverName, "missing-device", nil),
			},
		)

		_, err := state.getConfigResultsMap(&status, configapi.StrictDecoder)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "requested device is not allocatable")
	})

	t.Run("rejects request config with mismatched device type", func(t *testing.T) {
		state := testDeviceState()
		status := claimStatus(
			[]resourceapi.DeviceRequestAllocationResult{
				allocationResult("channel-request", DriverName, "channel-0", nil),
			},
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"channel-request"}, daemonConfig("daemon-domain")),
		)

		_, err := state.getConfigResultsMap(&status, configapi.StrictDecoder)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot apply ComputeDomainDaemonConfig")
	})
}

// v0.5.0 checkpointed a claim before it validated the config, so an entry whose
// daemon DomainID this build rejects can already be on disk. Unprepare has to be
// able to clear it from either state without touching the unvalidated path.
func TestUnprepareClearsALegacyCheckpointWithARejectedDomainID(t *testing.T) {
	status := claimStatus(
		[]resourceapi.DeviceRequestAllocationResult{
			allocationResult("daemon-request", DriverName, "daemon-0", nil),
		},
		opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"daemon-request"}, daemonConfig("../x")),
	)

	cases := map[string]struct {
		state       ClaimCheckpointState
		wantCleared bool
	}{
		"left mid-prepare":  {state: ClaimCheckpointStatePrepareStarted},
		"already completed": {state: ClaimCheckpointStatePrepareCompleted, wantCleared: true},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(t.TempDir()), cdiapi.WithAutoRefresh(false))
			require.NoError(t, err)

			state := testDeviceState()
			state.checkpointManager = &fakeCheckpointManager{checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"claim-uid": {
					CheckpointState: tc.state,
					Status:          status,
					Name:            "claim-uid",
					Namespace:       "default",
				},
			})}
			state.computeDomainManager = &ComputeDomainManager{configFilesRoot: t.TempDir()}
			state.cdi = &CDIHandler{cache: cache, vendor: cdiVendor, claimClass: cdiClaimClass}
			state.config = &Config{flags: &Flags{nodeName: "test-node"}}

			claimRef := kubeletplugin.NamespacedObject{
				NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-uid"},
				UID:            types.UID("claim-uid"),
			}
			require.NoError(t, state.Unprepare(context.Background(), claimRef))

			manager := requireFakeCheckpointManager(t, state)
			require.Equal(t, 1, manager.creates, "the cleared entry must be written back")
			pc, stillThere := manager.checkpoint.V3.PreparedClaims["claim-uid"]
			if tc.wantCleared {
				require.False(t, stillThere, "a completed claim should be dropped from the checkpoint")
				return
			}
			require.True(t, stillThere)
			require.Equal(t, ClaimCheckpointStatePrepareAborted, pc.CheckpointState)
			require.NotNil(t, pc.AbortedAt)
		})
	}
}

// One bad config must leave nothing to apply, whatever order the map yields.
func TestValidateConfigsReturnsNothingWhenAnyConfigIsInvalid(t *testing.T) {
	good := daemonConfig("d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00")
	bad := channelConfig("../x")

	validated, err := validateConfigs(map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult{
		good: nil,
		bad:  nil,
	})

	require.Error(t, err)
	require.True(t, isPermanentError(err), "an invalid config cannot become valid on a retry, got %v", err)
	require.Nil(t, validated, "returning the configs it did accept would let the caller apply them")
}

// A claim the preflight rejects must leave no checkpoint entry.
func TestPrepareLeavesNoCheckpointForARejectedClaim(t *testing.T) {
	daemon := opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"request"}, daemonConfig("d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00"))
	unknownSource := daemon
	unknownSource.Source = "FromNowhere"
	noOpaque := daemon
	noOpaque.Opaque = nil

	cases := map[string]struct {
		device string
		config resourceapi.DeviceAllocationConfiguration
		want   string
	}{
		"a kind this build does not know": {
			device: "daemon-0",
			config: rawOpaqueConfig([]string{"request"}, `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"FutureComputeDomainDaemonConfig","domainID":"d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00"}`),
			want:   "error decoding config parameters",
		},
		"a field of the wrong type": {
			device: "daemon-0",
			config: rawOpaqueConfig([]string{"request"}, `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"ComputeDomainDaemonConfig","domainID":123}`),
			want:   "error decoding config parameters",
		},
		"a domainID that is not a path segment": {
			device: "daemon-0",
			config: rawOpaqueConfig([]string{"request"}, `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"ComputeDomainDaemonConfig","domainID":"../x"}`),
			want:   "error validating config",
		},
		"a kind that belongs to another plugin": {
			device: "daemon-0",
			config: rawOpaqueConfig([]string{"request"}, `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"GpuConfig"}`),
			want:   "not a recognized configuration",
		},
		"a device that is not allocatable": {
			device: "daemon-1",
			config: daemon,
			want:   "requested device is not allocatable",
		},
		"a channel config on a daemon device": {
			device: "daemon-0",
			config: opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"request"}, channelConfig("d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00")),
			want:   "cannot apply ComputeDomainChannelConfig",
		},
		"a daemon config on a channel device": {
			device: "channel-0",
			config: daemon,
			want:   "cannot apply ComputeDomainDaemonConfig",
		},
		// API validation rejects these two; the plugin does not rely on it.
		"an unknown config source": {
			device: "daemon-0",
			config: unknownSource,
			want:   "invalid config source",
		},
		"no opaque parameters": {
			device: "daemon-0",
			config: noOpaque,
			want:   "only opaque parameters are supported",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim-uid", Namespace: "default", UID: types.UID("claim-uid")},
				Status:     claimStatus([]resourceapi.DeviceRequestAllocationResult{allocationResult("request", DriverName, tc.device, nil)}, tc.config),
			}
			state := testDeviceState()
			state.checkpointManager = &fakeCheckpointManager{checkpoint: checkpointWithClaims(map[string]PreparedClaim{})}
			state.computeDomainManager = &ComputeDomainManager{configFilesRoot: t.TempDir()}
			state.config = &Config{flags: &Flags{nodeName: "test-node", namespace: "default"}}

			_, err := state.Prepare(t.Context(), claim)

			require.ErrorContains(t, err, tc.want)
			require.True(t, isPermanentError(err), "a claim rejected on its contents cannot become valid on a retry, got %v", err)
			manager := requireFakeCheckpointManager(t, state)
			require.Zero(t, manager.creates, "the claim was checkpointed even though nothing was applied for it")
			require.Empty(t, manager.checkpoint.V3.PreparedClaims)
		})
	}
}

// Overlap is retryable, so checking it first would retry a claim that can
// never succeed for the whole prepare deadline.
func TestPrepareRejectsAnInvalidClaimBeforeCheckingOverlap(t *testing.T) {
	cases := map[string]struct {
		domainID  string
		want      string
		permanent bool
	}{
		"invalid config fails permanently": {
			domainID:  "../x",
			want:      "error validating config",
			permanent: true,
		},
		"valid config keeps overlap retryable": {
			domainID: "d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00",
			want:     "already allocated to different claim",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			owner := preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", DriverName, "channel-0", nil))
			state := testDeviceState()
			state.config = &Config{flags: &Flags{nodeName: "test-node"}}
			state.checkpointManager = &fakeCheckpointManager{checkpoint: checkpointWithClaims(map[string]PreparedClaim{"owner-uid": owner})}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: "default", UID: types.UID("incoming-uid")},
				Status: claimStatus(
					[]resourceapi.DeviceRequestAllocationResult{allocationResult("request", DriverName, "channel-0", nil)},
					opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"request"}, channelConfig(tc.domainID)),
				),
			}

			_, err := state.Prepare(t.Context(), claim)

			require.ErrorContains(t, err, tc.want)
			require.Equal(t, tc.permanent, isPermanentError(err), "got %v", err)
			manager := requireFakeCheckpointManager(t, state)
			require.Zero(t, manager.creates)
			require.Equal(t, PreparedClaimsByUID{"owner-uid": owner}, manager.checkpoint.V3.PreparedClaims)
		})
	}
}

// Prepare must finish the preflight before applying anything: with a good and a
// bad config it fails validation and writes nothing.
func TestPrepareRejectsAMixedClaimBeforeApplying(t *testing.T) {
	// A known ComputeDomain lets a daemon config that is applied first write its
	// directory, whether or not the apply step looks the ComputeDomain up first.
	factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
	require.NoError(t, informer.GetIndexer().Add(&configapi.ComputeDomain{
		ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00"},
	}))

	configFilesRoot := t.TempDir()
	cdiSpecDir := t.TempDir()
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(cdiSpecDir), cdiapi.WithAutoRefresh(false))
	require.NoError(t, err)

	state := testDeviceState()
	state.config = &Config{flags: &Flags{nodeName: "test-node", namespace: "default"}}
	state.computeDomainManager = &ComputeDomainManager{informer: informer, configFilesRoot: configFilesRoot}
	state.checkpointManager = &fakeCheckpointManager{checkpoint: checkpointWithClaims(map[string]PreparedClaim{})}
	state.cdi = &CDIHandler{cache: cache, vendor: cdiVendor, claimClass: cdiClaimClass}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "mixed", Namespace: "default", UID: types.UID("mixed-uid")},
		Status: claimStatus(
			[]resourceapi.DeviceRequestAllocationResult{
				allocationResult("daemon-request", DriverName, "daemon-0", nil),
				allocationResult("channel-request", DriverName, "channel-0", nil),
			},
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"daemon-request"}, daemonConfig("d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00")),
			opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"channel-request"}, channelConfig("../x")),
		),
	}

	// Repeat so that map order puts the valid daemon config first at least once.
	for range 10 {
		_, err := state.Prepare(context.Background(), claim)

		require.Error(t, err)
		require.True(t, isPermanentError(err), "applying before validating would surface an apply error instead, got %v", err)
		require.Contains(t, err.Error(), "error validating config")
	}

	cpManager := requireFakeCheckpointManager(t, state)
	require.Zero(t, cpManager.creates, "a claim rejected on its own contents must not reach the checkpoint")
	require.Empty(t, cpManager.checkpoint.V3.PreparedClaims)

	// Applying the valid daemon config first would have created its directory.
	entries, err := os.ReadDir(configFilesRoot)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing was applied, so no config file belongs here")

	specs, err := os.ReadDir(cdiSpecDir)
	require.NoError(t, err)
	require.Empty(t, specs, "nothing was prepared, so no CDI spec belongs here")
}

// rawOpaqueConfig takes literal JSON, for configs that no Go type marshals to.
func rawOpaqueConfig(requests []string, raw string) resourceapi.DeviceAllocationConfiguration {
	return resourceapi.DeviceAllocationConfiguration{
		Source:   resourceapi.AllocationConfigSourceClaim,
		Requests: requests,
		DeviceConfiguration: resourceapi.DeviceConfiguration{
			Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver:     DriverName,
				Parameters: runtime.RawExtension{Raw: []byte(raw)},
			},
		},
	}
}

func TestRequestedNonAdminDevices(t *testing.T) {
	state := &DeviceState{}
	claim := claimWithResults(
		"claim-uid",
		allocationResult("request-1", DriverName, "channel-0", nil),
		allocationResult("request-2", DriverName, "daemon-0", ptr.To(false)),
		allocationResult("request-3", DriverName, "admin-device", ptr.To(true)),
		allocationResult("request-4", "other.example.com", "other-device", nil),
	)

	got := state.requestedNonAdminDevices(claim)

	assert.Equal(t, map[string]struct{}{
		"channel-0": {},
		"daemon-0":  {},
	}, got)
}

func TestValidateNoOverlappingPreparedDevices(t *testing.T) {
	tests := []struct {
		name       string
		checkpoint *Checkpoint
		claim      *resourceapi.ResourceClaim
		wantErr    string
	}{
		{
			name: "rejects non-admin overlap with completed different claim",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", DriverName, "channel-0", nil)),
			}),
			claim:   claimWithResults("incoming-uid", allocationResult("request", DriverName, "channel-0", nil)),
			wantErr: "requested device channel-0 is already allocated to different claim existing-uid",
		},
		{
			name: "allows overlap with same claim",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"same-uid": preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", DriverName, "channel-0", nil)),
			}),
			claim: claimWithResults("same-uid", allocationResult("request", DriverName, "channel-0", nil)),
		},
		{
			name: "ignores incomplete prepared claims",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": preparedClaim(ClaimCheckpointStatePrepareStarted, allocationResult("request", DriverName, "channel-0", nil)),
			}),
			claim: claimWithResults("incoming-uid", allocationResult("request", DriverName, "channel-0", nil)),
		},
		{
			name: "allows current admin access overlap",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", DriverName, "channel-0", nil)),
			}),
			claim: claimWithResults("incoming-uid", allocationResult("request", DriverName, "channel-0", ptr.To(true))),
		},
		{
			name: "allows existing admin access overlap",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", DriverName, "channel-0", ptr.To(true))),
			}),
			claim: claimWithResults("incoming-uid", allocationResult("request", DriverName, "channel-0", nil)),
		},
		{
			name: "ignores other drivers",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", "other.example.com", "channel-0", nil)),
			}),
			claim: claimWithResults("incoming-uid", allocationResult("request", DriverName, "channel-0", nil)),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := &DeviceState{}

			err := state.validateNoOverlappingPreparedDevices(tc.checkpoint, tc.claim)

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestAssertImexChannelNotAllocated(t *testing.T) {
	tests := []struct {
		name       string
		checkpoint *Checkpoint
		channelID  int
		wantErr    string
	}{
		{
			name: "rejects completed claim using channel",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					PreparedDevices: PreparedDevices{
						{Devices: PreparedDeviceList{preparedChannel(0)}},
					},
				},
			}),
			channelID: 0,
			wantErr:   "channel 0 already allocated by claim existing-uid",
		},
		{
			name: "allows different channel",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					PreparedDevices: PreparedDevices{
						{Devices: PreparedDeviceList{preparedChannel(1)}},
					},
				},
			}),
			channelID: 0,
		},
		{
			name: "ignores incomplete claim",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": {
					CheckpointState: ClaimCheckpointStatePrepareStarted,
					PreparedDevices: PreparedDevices{
						{Devices: PreparedDeviceList{preparedChannel(0)}},
					},
				},
			}),
			channelID: 0,
		},
		{
			name: "ignores daemon devices",
			checkpoint: checkpointWithClaims(map[string]PreparedClaim{
				"existing-uid": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					PreparedDevices: PreparedDevices{
						{Devices: PreparedDeviceList{preparedDaemon(0)}},
					},
				},
			}),
			channelID: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := &DeviceState{
				checkpointManager: &fakeCheckpointManager{checkpoint: tc.checkpoint},
			}

			err := state.assertImexChannelNotAllocated(tc.channelID)

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestPrepareReturnsCheckpointedDevicesForCompletedClaim(t *testing.T) {
	expectedDevice := CheckpointedDevice{
		Requests:     []string{"request"},
		PoolName:     "pool",
		DeviceName:   "channel-0",
		CDIDeviceIDs: []string{"claim-device"},
	}
	checkpoint := checkpointWithClaims(map[string]PreparedClaim{
		"claim-uid": {
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
			PreparedDevices: PreparedDevices{
				{
					Devices: PreparedDeviceList{
						{
							Channel: &PreparedComputeDomainChannel{
								Info:   &ComputeDomainChannelInfo{ID: 0},
								Device: &expectedDevice,
							},
						},
					},
				},
			},
		},
	})
	state := &DeviceState{
		checkpointManager: &fakeCheckpointManager{checkpoint: checkpoint},
	}
	claim := claimWithResults("claim-uid", allocationResult("request", DriverName, "channel-0", nil))

	got, err := state.Prepare(context.Background(), claim)

	require.NoError(t, err)
	assert.Equal(t, []kubeletplugin.Device{kubeletplugin.Device(expectedDevice)}, got)
}

func TestPrepareRejectsMatchingPrepareAbortedEntry(t *testing.T) {
	now := metav1.Now()
	claim := claimWithResults("claim-uid", allocationResult("request", DriverName, "channel-0", nil))
	checkpoint := checkpointWithClaims(map[string]PreparedClaim{
		"claim-uid": {
			CheckpointState: ClaimCheckpointStatePrepareAborted,
			Status:          claim.Status,
			Name:            claim.Name,
			Namespace:       claim.Namespace,
			AbortedAt:       &now,
		},
	})
	state := &DeviceState{
		checkpointManager: &fakeCheckpointManager{checkpoint: checkpoint},
	}

	got, err := state.Prepare(context.Background(), claim)

	require.Error(t, err)
	assert.True(t, isPermanentError(err))
	assert.Contains(t, err.Error(), "claim prepare was already aborted")
	assert.Nil(t, got)
	assert.Equal(t, ClaimCheckpointStatePrepareAborted, requireFakeCheckpointManager(t, state).checkpoint.V3.PreparedClaims["claim-uid"].CheckpointState)
}

func TestClaimMatchesPreparedClaim(t *testing.T) {
	claim := claimWithResults("claim-uid", allocationResult("request", DriverName, "channel-0", nil))

	assert.True(t, claimMatchesPreparedClaim(PreparedClaim{
		Status: claim.Status,
	}, claim))

	assert.False(t, claimMatchesPreparedClaim(PreparedClaim{
		Status: claimStatus([]resourceapi.DeviceRequestAllocationResult{
			allocationResult("request", DriverName, "daemon-0", nil),
		}),
	}, claim))
}

func TestMarkClaimPrepareAbortedInCheckpointWritesEntry(t *testing.T) {
	checkpoint := checkpointWithClaims(map[string]PreparedClaim{
		"claim-uid": {
			CheckpointState: ClaimCheckpointStatePrepareStarted,
			Status:          claimStatus([]resourceapi.DeviceRequestAllocationResult{allocationResult("request", DriverName, "channel-0", nil)}),
			PreparedDevices: PreparedDevices{
				{Devices: PreparedDeviceList{preparedChannel(0)}},
			},
		},
	})
	state := testCheckpointDeviceState(checkpoint)
	claimRef := kubeletplugin.NamespacedObject{
		NamespacedName: types.NamespacedName{
			Namespace: "default",
			Name:      "claim",
		},
		UID: "claim-uid",
	}
	pc := checkpoint.V3.PreparedClaims["claim-uid"]

	err := state.markClaimPrepareAbortedInCheckpoint(claimRef, pc)

	require.NoError(t, err)
	stored := requireFakeCheckpointManager(t, state).checkpoint.V3.PreparedClaims["claim-uid"]
	assert.Equal(t, ClaimCheckpointStatePrepareAborted, stored.CheckpointState)
	assert.Equal(t, "claim", stored.Name)
	assert.Equal(t, "default", stored.Namespace)
	assert.Nil(t, stored.PreparedDevices)
	require.NotNil(t, stored.AbortedAt)
}

func TestDeleteClaimFromCheckpoint(t *testing.T) {
	checkpoint := checkpointWithClaims(map[string]PreparedClaim{
		"claim-uid": {
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
		},
	})
	state := testCheckpointDeviceState(checkpoint)
	claimRef := kubeletplugin.NamespacedObject{
		NamespacedName: types.NamespacedName{
			Namespace: "default",
			Name:      "claim",
		},
		UID: "claim-uid",
	}

	err := state.deleteClaimFromCheckpoint(claimRef)

	require.NoError(t, err)
	assert.NotContains(t, requireFakeCheckpointManager(t, state).checkpoint.V3.PreparedClaims, "claim-uid")
}

func TestDeleteExpiredPrepareAbortedClaimsFromCheckpoint(t *testing.T) {
	now := time.Now()
	old := metav1.NewTime(now.Add(-PrepareAbortedClaimEntryTTL - time.Second))
	fresh := metav1.NewTime(now.Add(-PrepareAbortedClaimEntryTTL + time.Second))
	checkpoint := checkpointWithClaims(map[string]PreparedClaim{
		"old": {
			CheckpointState: ClaimCheckpointStatePrepareAborted,
			AbortedAt:       &old,
		},
		"fresh": {
			CheckpointState: ClaimCheckpointStatePrepareAborted,
			AbortedAt:       &fresh,
		},
		"completed": {
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
		},
	})
	state := testCheckpointDeviceState(checkpoint)

	deleted, err := state.deleteExpiredPrepareAbortedClaimsFromCheckpoint(now, PrepareAbortedClaimEntryTTL)

	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	stored := requireFakeCheckpointManager(t, state).checkpoint.V3.PreparedClaims
	assert.NotContains(t, stored, "old")
	assert.Contains(t, stored, "fresh")
	assert.Contains(t, stored, "completed")
}

func TestUnprepareMissingClaimIsNoop(t *testing.T) {
	state := &DeviceState{
		checkpointManager: &fakeCheckpointManager{checkpoint: checkpointWithClaims(nil)},
	}
	claimRef := kubeletplugin.NamespacedObject{
		NamespacedName: types.NamespacedName{
			Namespace: "default",
			Name:      "missing",
		},
		UID: "missing-uid",
	}

	err := state.Unprepare(context.Background(), claimRef)

	require.NoError(t, err)
}

func hostManagedConfig() *Config {
	return &Config{
		flags:      &Flags{imexHostSocketPath: defaultIMEXHostSocketPath},
		imexConfig: imex.Config{DaemonLifecycle: imex.DaemonLifecycleHostManaged},
	}
}

// TestApplyComputeDomainChannelConfigHostManagedIgnoresAllocationMode
// confirms the kubelet plugin does not (re-)validate AllocationMode under
// host-managed IMEX: today the controller is the one that always requests
// AllocationMode Single (channel 0) for host-managed ComputeDomains, so the
// kubelet plugin trusts it rather than duplicating that policy. This leaves
// room for the controller to later request other channels without needing a
// matching change here.
func TestApplyComputeDomainChannelConfigHostManagedIgnoresAllocationMode(t *testing.T) {
	for _, mode := range []string{"", configapi.ComputeDomainChannelAllocationModeSingle, configapi.ComputeDomainChannelAllocationModeAll, "foo"} {
		t.Run(mode, func(t *testing.T) {
			cd := &configapi.ComputeDomain{
				ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
			}

			// With IMEX disabled, this fixture only needs to reach past the
			// removed AllocationMode check.
			factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
			informer := factory.Resource().V1beta1().ComputeDomains().Informer()
			require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
			require.NoError(t, informer.GetIndexer().Add(cd))

			state := &DeviceState{
				config:               hostManagedConfig(),
				checkpointManager:    &fakeCheckpointManager{checkpoint: checkpointWithClaims(nil)},
				computeDomainManager: &ComputeDomainManager{informer: informer},
				nvdevlib:             &deviceLib{},
				allocatable: AllocatableDevices{
					"channel-0": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 0}},
				},
			}

			result := allocationResult("request", DriverName, "channel-0", nil)
			config := channelConfig("cd-uid")
			config.AllocationMode = mode

			_, err := state.applyComputeDomainChannelConfig(
				context.Background(),
				config,
				claimWithResults("claim-uid", result),
				[]*resourceapi.DeviceRequestAllocationResult{&result},
			)

			require.NoError(t, err, "AllocationMode %q must not be rejected by the kubelet plugin under host-managed IMEX", mode)
		})
	}
}

func TestApplyComputeDomainDaemonConfigWritesNothingWhenAPrerequisiteFails(t *testing.T) {
	cases := map[string]struct {
		cdExists                  bool
		cliqueID                  string
		nodeLocalFabricIPCEnabled bool
		want                      string
	}{
		"ComputeDomain not found": {
			want: "compute domain not found",
		},
		"fabric-imex-mgmt nvcap is missing": {
			cdExists: true,
			cliqueID: "clique-a",
			want:     "error parsing nvcap device info",
		},
		"fabric-imex-mgmt nvcap is missing with node-local fabric IPC": {
			cdExists:                  true,
			nodeLocalFabricIPCEnabled: true,
			want:                      "error parsing nvcap device info",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			state := daemonConfigTestState(t, tc.cdExists, tc.cliqueID, false)
			state.nvdevlib.nodeLocalFabricIPCEnabled = tc.nodeLocalFabricIPCEnabled

			err := applyTestDaemonConfig(t, state)

			require.NoDirExists(t, filepath.Join(state.computeDomainManager.configFilesRoot, "cd-uid"))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestApplyComputeDomainDaemonConfigPreparesSettings(t *testing.T) {
	for name, cliqueID := range map[string]string{"without IMEX": "", "with IMEX": "clique-a"} {
		t.Run(name, func(t *testing.T) {
			state := daemonConfigTestState(t, true, cliqueID, true)
			// Prepare fails at the missing template or at this file as the config root; either error shows it ran.
			root := filepath.Join(t.TempDir(), "not-a-dir")
			require.NoError(t, os.WriteFile(root, nil, 0o644))
			state.computeDomainManager.configFilesRoot = root

			err := applyTestDaemonConfig(t, state)

			require.ErrorContains(t, err, "error preparing ComputeDomain daemon settings")
		})
	}
}

// daemonConfigTestState returns a driver-managed DeviceState with one daemon
// device. It reads /proc/devices and the nvcap from temp files, not this host.
func daemonConfigTestState(t *testing.T, cdExists bool, cliqueID string, withNVCap bool) *DeviceState {
	t.Helper()

	driverRoot := t.TempDir()
	procDevices := filepath.Join(t.TempDir(), "devices")
	common.ConfigureProcDevicesPath(procDevices)
	t.Cleanup(common.ResetProcDevicesPath)
	if withNVCap {
		require.NoError(t, os.WriteFile(procDevices, []byte("Character devices:\n511 nvidia-caps\n\nBlock devices:\n  8 sd\n"), 0o644))
		nvcap := filepath.Join(driverRoot, "proc/driver/nvidia/capabilities/fabric-imex-mgmt")
		require.NoError(t, os.MkdirAll(filepath.Dir(nvcap), 0o755))
		require.NoError(t, os.WriteFile(nvcap, []byte("DeviceFileMinor: 1\nDeviceFileMode: 256\nDeviceFileModify: 1\n"), 0o644))
	}

	factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
	if cdExists {
		require.NoError(t, informer.GetIndexer().Add(&configapi.ComputeDomain{
			ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
		}))
	}

	config := &Config{flags: &Flags{containerDriverRoot: driverRoot}}
	return &DeviceState{
		config:               config,
		cdi:                  &CDIHandler{devRoot: "/"},
		computeDomainManager: &ComputeDomainManager{config: config, informer: informer, cliqueID: cliqueID, configFilesRoot: t.TempDir()},
		nvdevlib:             &deviceLib{},
		allocatable: AllocatableDevices{
			"daemon-0": &AllocatableDevice{Daemon: &ComputeDomainDaemonInfo{ID: 0}},
		},
	}
}

func applyTestDaemonConfig(t *testing.T, state *DeviceState) error {
	result := allocationResult("request", DriverName, "daemon-0", nil)
	_, err := state.applyComputeDomainDaemonConfig(
		t.Context(),
		daemonConfig("cd-uid"),
		claimWithResults("claim-uid", result),
		[]*resourceapi.DeviceRequestAllocationResult{&result},
	)
	return err
}

func TestApplyComputeDomainDaemonConfigHostManagedRejected(t *testing.T) {
	result := allocationResult("request", DriverName, "daemon-0", nil)

	state := &DeviceState{config: hostManagedConfig()}
	_, err := state.applyComputeDomainDaemonConfig(
		context.Background(),
		daemonConfig("cd-uid"),
		claimWithResults("claim-uid", result),
		[]*resourceapi.DeviceRequestAllocationResult{&result},
	)

	require.Error(t, err)
	assert.True(t, isPermanentError(err), "daemon claims must be a permanent error under host-managed IMEX")
}

func daemonNamespaceConfig(namespace string, additionalNamespaces ...string) *Config {
	flags := &Flags{namespace: namespace}
	for _, ns := range additionalNamespaces {
		_ = flags.additionalNamespaces.Set(ns)
	}
	return &Config{flags: flags, imexConfig: imex.Config{DaemonLifecycle: imex.DaemonLifecyclePerComputeDomain}}
}

func TestAssertDaemonClaimNamespace(t *testing.T) {
	state := &DeviceState{config: daemonNamespaceConfig("nvidia-dra-driver-gpu", "legacy-ns", " other-ns")}

	for namespace, allowed := range map[string]bool{
		"nvidia-dra-driver-gpu": true,
		"legacy-ns":             true,
		"other-ns":              true,
		"tenant-a":              false,
		"default":               false,
		"":                      false,
	} {
		t.Run(namespace, func(t *testing.T) {
			err := state.assertDaemonClaimNamespace(namespace)
			if allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// A daemon claim outside the allowed namespaces fails permanently before the
// retryable overlap check and without touching the checkpoint.
func TestPrepareRejectsDaemonClaimOutsideDriverNamespace(t *testing.T) {
	cases := map[string]struct {
		namespace string
		want      string
		permanent bool
	}{
		"tenant namespace fails permanently": {
			namespace: "tenant-a",
			want:      `daemon claim not allowed in namespace "tenant-a"`,
			permanent: true,
		},
		"additional namespace keeps overlap retryable": {
			namespace: "legacy-ns",
			want:      "already allocated to different claim",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			owner := preparedClaim(ClaimCheckpointStatePrepareCompleted, allocationResult("request", DriverName, "daemon-0", nil))
			state := testDeviceState()
			state.config = daemonNamespaceConfig("nvidia-dra-driver-gpu", "legacy-ns")
			state.checkpointManager = &fakeCheckpointManager{checkpoint: checkpointWithClaims(map[string]PreparedClaim{"owner-uid": owner})}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: tc.namespace, UID: types.UID("incoming-uid")},
				Status: claimStatus(
					[]resourceapi.DeviceRequestAllocationResult{allocationResult("request", DriverName, "daemon-0", nil)},
					opaqueConfig(t, resourceapi.AllocationConfigSourceClaim, DriverName, []string{"request"}, daemonConfig("d3b07384-d9a7-4e2b-8f1a-2c1e6b5a9f00")),
				),
			}

			_, err := state.Prepare(t.Context(), claim)

			require.ErrorContains(t, err, tc.want)
			require.Equal(t, tc.permanent, isPermanentError(err), "got %v", err)
			manager := requireFakeCheckpointManager(t, state)
			require.Zero(t, manager.creates)
			require.Equal(t, PreparedClaimsByUID{"owner-uid": owner}, manager.checkpoint.V3.PreparedClaims)
		})
	}
}

func TestApplyComputeDomainChannelConfigHostManagedNoCliqueSkipsInjection(t *testing.T) {
	cd := &configapi.ComputeDomain{
		ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
	}

	// A ComputeDomainManager whose informer already holds the CD (so the
	// namespace assertion passes) but with an empty cliqueID, simulating a
	// non-MNNVL node with no NVLink fabric.
	factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
	require.NoError(t, informer.GetIndexer().Add(cd))

	state := &DeviceState{
		config:               hostManagedConfig(),
		checkpointManager:    &fakeCheckpointManager{checkpoint: checkpointWithClaims(nil)},
		computeDomainManager: &ComputeDomainManager{informer: informer},
		nvdevlib:             &deviceLib{},
		allocatable: AllocatableDevices{
			"channel-0": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 0}},
		},
	}

	config := channelConfig("cd-uid")
	config.AllocationMode = configapi.ComputeDomainChannelAllocationModeSingle
	result := allocationResult("request", DriverName, "channel-0", nil)
	claim := claimWithResults("claim-uid", result)

	// applyComputeDomainChannelConfigHostManaged never calls
	// AddNodeLabel/AssertComputeDomainReady at all (unlike the driver-managed
	// path), which would otherwise dereference the manager's nil config;
	// reaching the clique check (without panicking) proves the host-managed
	// branch was taken.
	//
	// Like the driver-managed path, a missing clique must not fail the claim:
	// some nodes in a cluster are legitimately non-MNNVL, and claim
	// preparation there should still succeed, just without an injected
	// channel device node.
	configState, err := state.applyComputeDomainChannelConfig(
		context.Background(),
		config,
		claim,
		[]*resourceapi.DeviceRequestAllocationResult{&result},
	)

	require.NoError(t, err)
	require.NotNil(t, configState)
	assert.Equal(t, ComputeDomainChannelType, configState.Type)
	assert.Nil(t, configState.containerEdits, "no clique on this node means no IMEX channel device node is injected")
}

func TestApplyComputeDomainChannelConfigDriverManagedNoClique(t *testing.T) {
	const nodeName = "node-a"
	cd := &configapi.ComputeDomain{
		ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
		Status: configapi.ComputeDomainStatus{
			Nodes: []*configapi.ComputeDomainNode{{Name: nodeName, Status: configapi.ComputeDomainStatusReady}},
		},
	}
	nvidiaClient := nvfake.NewSimpleClientset()
	factory := nvinformers.NewSharedInformerFactory(nvidiaClient, 0)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
	require.NoError(t, informer.GetIndexer().Add(cd))

	config := &Config{
		flags: &Flags{nodeName: nodeName, namespace: "default"},
		clientsets: pkgflags.ClientSets{
			Core:   kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}),
			Nvidia: nvidiaClient,
		},
		imexConfig: imex.Config{DaemonLifecycle: imex.DaemonLifecyclePerComputeDomain},
	}
	channel := &common.NVcapDeviceInfo{
		Major: 236,
		Minor: 0,
		Mode:  0666,
		Path:  "/dev/nvidia-caps-imex-channels/channel0",
	}
	for name, enabled := range map[string]bool{"eligible": true, "ineligible": false} {
		t.Run(name, func(t *testing.T) {
			state := &DeviceState{
				config:            config,
				checkpointManager: &fakeCheckpointManager{checkpoint: checkpointWithClaims(nil)},
				computeDomainManager: &ComputeDomainManager{
					config:   config,
					informer: informer,
					cliqueID: "",
				},
				cdi:      &CDIHandler{},
				nvdevlib: &deviceLib{maxImexChannelCount: 1, nodeLocalFabricIPCEnabled: enabled, nvCapImexChanDevInfos: []*common.NVcapDeviceInfo{channel}},
				allocatable: AllocatableDevices{
					"channel-0": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 0}},
				},
			}

			result := allocationResult("request", DriverName, "channel-0", nil)
			configState, err := state.applyComputeDomainChannelConfig(
				context.Background(),
				channelConfig("cd-uid"),
				claimWithResults("claim-uid", result),
				[]*resourceapi.DeviceRequestAllocationResult{&result},
			)

			require.NoError(t, err)
			require.NotNil(t, configState)
			if !enabled {
				assert.Nil(t, configState.containerEdits)
				return
			}
			require.NotNil(t, configState.containerEdits)
			require.Len(t, configState.containerEdits.DeviceNodes, 1)
			assert.Equal(t, channel.Path, configState.containerEdits.DeviceNodes[0].Path)
		})
	}
}

// TestApplyComputeDomainChannelConfigHostManagedUsesAllocatedChannel confirms
// that the channel-conflict check operates on whichever channel was actually
// allocated for the claim (via result.Device), not a hardcoded channel 0.
// Today the controller only ever requests channel 0, but this proves the
// kubelet plugin itself imposes no such restriction.
func TestApplyComputeDomainChannelConfigHostManagedUsesAllocatedChannel(t *testing.T) {
	cd := &configapi.ComputeDomain{
		ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
	}
	factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
	require.NoError(t, informer.GetIndexer().Add(cd))

	// Seed the checkpoint with channel 2 (not channel 0) already allocated by
	// another claim.
	checkpoint := checkpointWithClaims(map[string]PreparedClaim{
		"existing-uid": {
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
			PreparedDevices: PreparedDevices{
				{Devices: PreparedDeviceList{preparedChannel(2)}},
			},
		},
	})

	state := &DeviceState{
		config:               hostManagedConfig(),
		checkpointManager:    &fakeCheckpointManager{checkpoint: checkpoint},
		computeDomainManager: &ComputeDomainManager{informer: informer, cliqueID: ""},
		allocatable: AllocatableDevices{
			"channel-2": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 2}},
		},
	}

	config := channelConfig("cd-uid")
	result := allocationResult("request", DriverName, "channel-2", nil)
	claim := claimWithResults("claim-uid", result)

	_, err := state.applyComputeDomainChannelConfig(
		context.Background(),
		config,
		claim,
		[]*resourceapi.DeviceRequestAllocationResult{&result},
	)

	require.Error(t, err, "channel 2 is already allocated by another claim, so this must fail")
	assert.Contains(t, err.Error(), "channel 2 already allocated")
}

// Host-managed mode has no driver-managed daemon to report ComputeDomain readiness,
// so channel preparation must retry until the host daemon is ready.
func TestApplyComputeDomainChannelConfigHostManagedRequiresHostIMEXReady(t *testing.T) {
	for name, tc := range map[string]struct {
		cliqueID                  string
		nodeLocalFabricIPCEnabled bool
	}{
		"MNNVL clique":      {cliqueID: "clique-a"},
		"node-local fabric": {nodeLocalFabricIPCEnabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			cd := &configapi.ComputeDomain{
				ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
			}
			factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
			informer := factory.Resource().V1beta1().ComputeDomains().Informer()
			require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
			require.NoError(t, informer.GetIndexer().Add(cd))

			state := &DeviceState{
				config:               hostManagedConfig(),
				checkpointManager:    &fakeCheckpointManager{checkpoint: checkpointWithClaims(nil)},
				computeDomainManager: &ComputeDomainManager{informer: informer, cliqueID: tc.cliqueID},
				nvdevlib:             &deviceLib{devRoot: t.TempDir(), nodeLocalFabricIPCEnabled: tc.nodeLocalFabricIPCEnabled},
				allocatable: AllocatableDevices{
					"channel-0": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 0}},
				},
			}

			config := channelConfig("cd-uid")
			result := allocationResult("request", DriverName, "channel-0", nil)
			claim := claimWithResults("claim-uid", result)

			configState, err := state.applyComputeDomainChannelConfig(
				context.Background(),
				config,
				claim,
				[]*resourceapi.DeviceRequestAllocationResult{&result},
			)

			require.Error(t, err)
			assert.Nil(t, configState)
			assert.Contains(t, err.Error(), "host nvidia-imex daemon readiness check failed")
			assert.False(t, isPermanentError(err), "an unready host daemon must be retried, not treated as permanently broken")
		})
	}
}

// TestApplyComputeDomainChannelConfigHostManagedCliqueIDRace guards against a
// race between periodicGPUCliqueIDRefresh's locked setCliqueID() writes and
// applyComputeDomainChannelConfigHostManaged's read of the clique ID. Run
// with -race.
func TestApplyComputeDomainChannelConfigHostManagedCliqueIDRace(t *testing.T) {
	cd := &configapi.ComputeDomain{
		ObjectMeta: metav1.ObjectMeta{Name: "cd", Namespace: "default", UID: "cd-uid"},
	}
	factory := nvinformers.NewSharedInformerFactory(nvfake.NewSimpleClientset(), 0)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{"computeDomainUID": uidIndexer[*configapi.ComputeDomain]}))
	require.NoError(t, informer.GetIndexer().Add(cd))

	state := &DeviceState{
		config:               hostManagedConfig(),
		checkpointManager:    &fakeCheckpointManager{checkpoint: checkpointWithClaims(nil)},
		computeDomainManager: &ComputeDomainManager{informer: informer},
		nvdevlib:             &deviceLib{devRoot: t.TempDir()},
		allocatable: AllocatableDevices{
			"channel-0": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 0}},
		},
	}

	config := channelConfig("cd-uid")
	result := allocationResult("request", DriverName, "channel-0", nil)
	claim := claimWithResults("claim-uid", result)

	stop := make(chan struct{})
	var writerWG, readerWG sync.WaitGroup

	// Writer: mimics periodicGPUCliqueIDRefresh's locked cliqueID writes.
	writerWG.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			state.computeDomainManager.setCliqueID(strconv.Itoa(i))
		}
	})

	// Reader: mimics a concurrent NodePrepareResources call hitting the host-managed channel config path.
	readerWG.Go(func() {
		for range 20000 {
			_, _ = state.applyComputeDomainChannelConfig(
				context.Background(),
				config,
				claim,
				[]*resourceapi.DeviceRequestAllocationResult{&result},
			)
		}
	})

	readerWG.Wait()
	close(stop)
	writerWG.Wait()
}

func TestUnprepareDevicesHostManagedSkipsRemoveNodeLabel(t *testing.T) {
	// computeDomainManager is intentionally nil: the channel branch must skip
	// RemoveNodeLabel under host-managed IMEX, so it must never be
	// dereferenced.
	state := testDeviceState()
	state.config = hostManagedConfig()
	status := claimStatus([]resourceapi.DeviceRequestAllocationResult{
		allocationResult("channel-request", DriverName, "channel-0", nil),
	})

	require.NoError(t, state.unprepareDevices(context.Background(), "claim-uid", &status, checkpointWithClaims(nil)))
}

func TestInitCheckpointComputeDomainNodeLabel(t *testing.T) {
	const currentBootID = "curr-boot"
	tests := map[string]struct {
		noCheckpoint bool
		storedBootID string
		lifecycle    imex.DaemonLifecycle
		omitNode     bool
		wantErr      string
		wantLabel    string
		wantBootID   string
		wantActions  int
	}{
		"boot ID mismatch clears stale label": {
			storedBootID: "prev-boot",
			wantBootID:   currentBootID,
			wantActions:  1,
		},
		"boot ID mismatch clears legacy label in static mode": {
			storedBootID: "prev-boot",
			lifecycle:    imex.DaemonLifecycleStatic,
			wantBootID:   currentBootID,
			wantActions:  1,
		},
		"boot ID mismatch skips host-managed mode": {
			storedBootID: "prev-boot",
			lifecycle:    imex.DaemonLifecycleHostManaged,
			wantLabel:    "cd-a",
			wantBootID:   currentBootID,
		},
		"boot ID mismatch preserves checkpoint on patch error": {
			storedBootID: "prev-boot",
			omitNode:     true,
			wantErr:      "unable to remove stale ComputeDomain node label",
			wantBootID:   "prev-boot",
			wantActions:  1,
		},
		"same boot ID preserves label": {
			storedBootID: currentBootID,
			wantLabel:    "cd-a",
			wantBootID:   currentBootID,
		},
		"missing checkpoint preserves label": {
			noCheckpoint: true,
			wantLabel:    "cd-a",
			wantBootID:   currentBootID,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var objs []runtime.Object
			if !tc.omitNode {
				objs = append(objs, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name:   "node-1",
					Labels: map[string]string{computeDomainLabelKey: "cd-a", "keep": "yes"},
				}})
			}
			core := kubefake.NewSimpleClientset(objs...)
			lifecycle := tc.lifecycle
			if lifecycle == "" {
				lifecycle = imex.DaemonLifecyclePerComputeDomain
			}
			cfg := &Config{
				flags:      &Flags{nodeName: "node-1"},
				clientsets: pkgflags.ClientSets{Core: core},
				imexConfig: imex.Config{DaemonLifecycle: lifecycle},
			}
			mgr, err := checkpointmanager.NewCheckpointManager(t.TempDir())
			require.NoError(t, err)
			state := &DeviceState{
				config:               cfg,
				checkpointManager:    mgr,
				computeDomainManager: &ComputeDomainManager{config: cfg},
			}
			if !tc.noCheckpoint {
				require.NoError(t, state.createCheckpoint(&Checkpoint{V3: &CheckpointV3{NodeBootID: tc.storedBootID}}))
			}

			err = state.initCheckpoint(context.Background(), currentBootID)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, core.Actions(), tc.wantActions)

			if !tc.omitNode {
				node, err := core.CoreV1().Nodes().Get(context.Background(), "node-1", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, tc.wantLabel, node.Labels[computeDomainLabelKey])
				if tc.wantLabel == "" {
					assert.NotContains(t, node.Labels, computeDomainLabelKey)
				}
				assert.Equal(t, "yes", node.Labels["keep"])
			}

			cp, err := state.getCheckpoint()
			require.NoError(t, err)
			assert.Equal(t, tc.wantBootID, cp.GetNodeBootID())
		})
	}
}

func testDeviceState() *DeviceState {
	return &DeviceState{
		allocatable: AllocatableDevices{
			"channel-0": &AllocatableDevice{Channel: &ComputeDomainChannelInfo{ID: 0}},
			"daemon-0":  &AllocatableDevice{Daemon: &ComputeDomainDaemonInfo{ID: 0}},
		},
	}
}

func testCheckpointDeviceState(checkpoint *Checkpoint) *DeviceState {
	return &DeviceState{
		checkpointManager: &fakeCheckpointManager{checkpoint: checkpoint},
		config: &Config{
			flags: &Flags{nodeName: "test-node"},
		},
	}
}

func requireFakeCheckpointManager(t *testing.T, state *DeviceState) *fakeCheckpointManager {
	t.Helper()

	manager, ok := state.checkpointManager.(*fakeCheckpointManager)
	require.True(t, ok)
	return manager
}

func channelConfig(domainID string) *configapi.ComputeDomainChannelConfig {
	config := configapi.DefaultComputeDomainChannelConfig()
	config.DomainID = domainID
	return config
}

func daemonConfig(domainID string) *configapi.ComputeDomainDaemonConfig {
	config := configapi.DefaultComputeDomainDaemonConfig()
	config.DomainID = domainID
	return config
}

func opaqueConfig(t *testing.T, source resourceapi.AllocationConfigSource, driver string, requests []string, obj runtime.Object) resourceapi.DeviceAllocationConfiguration {
	t.Helper()
	raw, err := json.Marshal(obj)
	require.NoError(t, err)

	return resourceapi.DeviceAllocationConfiguration{
		Source:   source,
		Requests: requests,
		DeviceConfiguration: resourceapi.DeviceConfiguration{
			Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver: driver,
				Parameters: runtime.RawExtension{
					Raw: raw,
				},
			},
		},
	}
}

func allocationResult(request, driver, device string, adminAccess *bool) resourceapi.DeviceRequestAllocationResult {
	return resourceapi.DeviceRequestAllocationResult{
		Request:     request,
		Driver:      driver,
		Pool:        "pool",
		Device:      device,
		AdminAccess: adminAccess,
	}
}

func claimStatus(results []resourceapi.DeviceRequestAllocationResult, configs ...resourceapi.DeviceAllocationConfiguration) resourceapi.ResourceClaimStatus {
	return resourceapi.ResourceClaimStatus{
		Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{
				Results: results,
				Config:  configs,
			},
		},
	}
}

func claimWithResults(uid string, results ...resourceapi.DeviceRequestAllocationResult) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      uid,
			UID:       types.UID(uid),
		},
		Status: claimStatus(results),
	}
}

func preparedClaim(state ClaimCheckpointState, results ...resourceapi.DeviceRequestAllocationResult) PreparedClaim {
	return PreparedClaim{
		CheckpointState: state,
		Status:          claimStatus(results),
	}
}

func checkpointWithClaims(claims map[string]PreparedClaim) *Checkpoint {
	if claims == nil {
		claims = make(map[string]PreparedClaim)
	}
	return &Checkpoint{
		V3: &CheckpointV3{
			PreparedClaims: claims,
		},
	}
}

func preparedChannel(id int) PreparedDevice {
	return PreparedDevice{
		Channel: &PreparedComputeDomainChannel{
			Info: &ComputeDomainChannelInfo{ID: id},
		},
	}
}

func preparedDaemon(id int) PreparedDevice {
	return PreparedDevice{
		Daemon: &PreparedComputeDomainDaemon{
			Info: &ComputeDomainDaemonInfo{ID: id},
		},
	}
}

func assertConfigResultDevices(t *testing.T, got map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult, deviceType string, domainID string, expectedDevices []string) {
	t.Helper()

	for config, results := range got {
		if !configMatches(config, deviceType, domainID) {
			continue
		}
		var devices []string
		for _, result := range results {
			devices = append(devices, result.Device)
		}
		assert.ElementsMatch(t, expectedDevices, devices)
		return
	}

	require.Failf(t, "config result not found", "deviceType=%s domainID=%s", deviceType, domainID)
}

func assertNoConfigResult(t *testing.T, got map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult, deviceType string, domainID string) {
	t.Helper()

	for config := range got {
		if configMatches(config, deviceType, domainID) {
			require.Failf(t, "unexpected config result found", "deviceType=%s domainID=%s", deviceType, domainID)
		}
	}
}

func configMatches(config runtime.Object, deviceType string, domainID string) bool {
	switch typed := config.(type) {
	case *configapi.ComputeDomainChannelConfig:
		return deviceType == ComputeDomainChannelType && typed.DomainID == domainID
	case *configapi.ComputeDomainDaemonConfig:
		return deviceType == ComputeDomainDaemonType && typed.DomainID == domainID
	default:
		return false
	}
}
