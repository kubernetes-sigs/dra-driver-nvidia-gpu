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
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"k8s.io/klog/v2"
)

// Keep NVML session ownership separate from XID decoding in device_health.go.
// A VFIO pause must use the same event-set and NVML cleanup as shutdown.
//
// Monitor lifecycle:
//
// Startup: RegisterEvents subscribes before kubelet can send requests.
// Start launches the poller after the driver submits the initial
// ResourceSlices and starts consuming health events. The poller and
// health-event channel stay alive across VFIO switches.
//
// VFIO Prepare / Unprepare: Pause before Configure can call WaitForGPUFree.
// Completed Unprepare pauses before the first VFIO group and stays paused
// through the remaining device cleanup and rediscovery on success.
// Rollback of a partially prepared VFIO claim pauses around Unconfigure
// and rediscovery. If NVML shutdown fails, return the error without
// switching drivers or calling Resume.
//
// Leaving the pause: After a successful Suspend, the caller defers Resume on
// success, error, or timeout. Even if WaitForGPUFree fails before the
// switch, Suspend already closed the session, so monitoring needs to reopen.
// Resume queues one attempt. The caller does not wait for it to finish,
// and a failed reopen does not change the claim's result.
//
// Background reopen: When the plugin can switch GPUs between NVIDIA and VFIO
// drivers, try only GPUs bound to NVIDIA with no switch in progress.
// If NVML initialization or event-set creation fails, log once and wait for
// another Resume; there is no retry timer. A late PCI worker clears its
// in-flight marker but does not wake the poller. That GPU waits for the next
// Resume, for example after an Unprepare retry.
//
// Plugin shutdown: Stop cancels and joins the poller before closing the
// NVML session and the health-event channel.

// RegisterEvents subscribes to NVML before kubelet can call Prepare or
// Unprepare. For example, a pod can keep running through a plugin restart
// and emit an XID while the new plugin is starting. Early registration lets
// NVML queue that event for Start. NVML does not replay XIDs emitted before
// registration.
func (m *nvmlDeviceHealthMonitor) RegisterEvents() error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if err := m.openSession(); err != nil {
		return err
	}
	m.registrationComplete = true
	return nil
}

// Start launches the NVML event wait loop after RegisterEvents has completed.
// The driver calls it after submitting the initial ResourceSlices and starting
// the health-event consumer so queued XIDs can update the published device taints.
//
// Registration can succeed with no event set. For example, if all GPUs
// are on VFIO at startup, the poller can wait for Resume to wake it after
// a GPU returns to NVIDIA.
func (m *nvmlDeviceHealthMonitor) Start(ctx context.Context) error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if !m.registrationComplete {
		return fmt.Errorf("NVML events have not been registered")
	}
	ctx, m.cancelEventLoop = context.WithCancel(ctx)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.run(ctx)
	}()
	return nil
}

// Stop cancels the poller and waits for it to exit before closing NVML
// and the health-event channel. Cancellation lets the poller exit even
// if it is blocked sending an event to a consumer that stopped reading.
func (m *nvmlDeviceHealthMonitor) Stop() {
	if m == nil {
		return
	}
	m.sessionMu.Lock()
	if m.shutdownStarted {
		m.sessionMu.Unlock()
		return
	}
	m.shutdownStarted = true
	if m.cancelEventLoop != nil {
		m.cancelEventLoop()
	}
	// A poll may still need sessionMu to exit. Wait without it before
	// closing the session or the channel the poller sends on.
	m.sessionMu.Unlock()
	m.wg.Wait()

	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if err := m.closeSession(); err != nil {
		klog.Warningf("Stopping NVML health monitor: %v", err)
	}
	close(m.unhealthy)
}

// Suspend frees the shared event set and releases the monitor's NVML
// reference before the caller switches drivers. The poller and health-event
// channel stay alive, but even GPUs that aren't switching stop being monitored.
// If shutdown fails, the caller must not switch drivers or call Resume.
func (m *nvmlDeviceHealthMonitor) Suspend() error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.shutdownStarted {
		return context.Canceled
	}
	// Claim A may request a reopen just before claim B starts to suspend.
	// Clear any pending request even if the poller already received A's
	// wake signal, so it can't reopen NVML during B's driver switch.
	m.reopenRequested = false
	return m.closeSession()
}

// Resume queues one reopen for the existing poller. The signal wakes the
// poller; reopenRequested tells it whether the request is still valid.
// The poller logs a failed reopen without changing the claim's result.
func (m *nvmlDeviceHealthMonitor) Resume() {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.shutdownStarted {
		return
	}

	m.reopenRequested = true
	select {
	case m.resumeSignal <- struct{}{}:
	default:
	}
}

// run delivers events returned by pollEvent and waits for Resume when
// there is nothing to poll.
func (m *nvmlDeviceHealthMonitor) run(ctx context.Context) {
	for ctx.Err() == nil {
		event, waiting := m.pollEvent()
		if event != nil {
			// Deliver outside sessionMu. For example, if ResourceSlice
			// publication is slow and the channel fills, Suspend can
			// still close the session. Stop can cancel a blocked XID send.
			if event.EventType == HealthEventXID {
				select {
				case m.unhealthy <- event:
					m.markHeartbeat()
				case <-ctx.Done():
					return
				}
			} else {
				m.sendBatchedHealthEvent(event.Devices, event.EventType)
			}
		}

		if !waiting {
			// Wait when there is no usable event set. For example, if
			// Suspend frees the set but Shutdown fails, the claim aborts
			// without calling Resume. Only a later Resume can reopen it.
			select {
			case <-m.resumeSignal:
			case <-ctx.Done():
				return
			}
		}
	}
}

// pollEvent holds sessionMu while reopening NVML or waiting for and
// decoding one event. For example, a normal NVML timeout returns a nil
// event with true so run polls again. False tells run to wait for Resume
// or shutdown.
func (m *nvmlDeviceHealthMonitor) pollEvent() (*DeviceHealthEvent, bool) {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.shutdownStarted {
		return nil, false
	}
	if m.reopenRequested {
		// Consume the request before opening NVML. A failed open or a
		// leftover wake cannot trigger a second attempt.
		m.reopenRequested = false
		if err := m.openSession(); err != nil {
			klog.Warningf("Failed to resume NVML health monitoring: %v", err)
		}
	}
	if m.eventSet == nil {
		return nil, false
	}
	timeoutMS := uint32(5000)
	if m.shouldRegisterGPU != nil {
		// Use a shorter wait when the plugin can switch drivers so
		// Suspend can normally take sessionMu sooner. The timeout
		// cannot cancel a stalled native NVML call.
		timeoutMS = 500
		if len(m.coverageSnapshot()) == 0 {
			return nil, false
		}
	}
	return m.waitForHealthEvent(timeoutMS), true
}

// openSession initializes NVML and registers the selected GPUs. The caller
// holds sessionMu. If a timed-out switch finishes after peers resume, that
// GPU waits for the next reopen, such as an Unprepare retry. Reopening just
// for that GPU would discard peers' queued XIDs.
//
// TODO: Revisit late registration without interrupting peer monitoring if
// GPUs frequently remain unmonitored after a timed-out switch.
func (m *nvmlDeviceHealthMonitor) openSession() error {
	if m.eventSet != nil {
		return nil
	}
	busIDs := m.perGPUAllocatable.GetPCIBusIDs()
	if m.shouldRegisterGPU != nil {
		busIDs = slices.DeleteFunc(busIDs, func(id PCIBusID) bool { return !m.shouldRegisterGPU(id) })
	}
	// No event set does not mean NVML has shut down. For example,
	// Init can succeed, then EventSetCreate and cleanup can both fail.
	// Release any remaining reference before taking another one.
	if err := m.closeSession(); err != nil {
		return err
	}
	if m.shouldRegisterGPU != nil && len(busIDs) == 0 {
		return nil
	}

	var ret nvml.Return
	if m.shouldRegisterGPU != nil {
		// Allow NVML initialization with no visible GPUs. Leave NO_ATTACH
		// unset because CDI shares NVML and needs to look up a rebound GPU
		// by UUID. Registration below looks up only eligible PCI addresses.
		ret = m.nvmllib.InitWithFlags(nvml.INIT_FLAG_NO_GPUS)
	} else {
		ret = m.nvmllib.Init()
	}
	if ret != nvml.SUCCESS {
		return fmt.Errorf("failed to initialize NVML: %w", ret)
	}
	m.nvmlInitialized = true
	if err := m.registerEventsForDevices(busIDs); err != nil {
		return errors.Join(err, m.closeSession())
	}
	return nil
}

// registerEventsForDevices uses one shared event set so the poller can wait
// for an event from any registered GPU.
//
// If GPU B fails to register and the set is still valid, skip B and keep
// GPU A subscribed. If registering B returns ERROR_UNKNOWN, NVML considers
// the whole set invalid. Rebuild it for A and the other GPUs that haven't
// failed. Try B again only when the next session opens.
func (m *nvmlDeviceHealthMonitor) registerEventsForDevices(busIDs []PCIBusID) error {
	mask := uint64(nvml.EventTypeXidCriticalError | nvml.EventTypeDoubleBitEccError | nvml.EventTypeSingleBitEccError)
	registered := make(map[PCIBusID]bool, len(busIDs))
	failed := make(map[PCIBusID]bool)
	for {
		if m.eventSet == nil {
			set, ret := m.nvmllib.EventSetCreate()
			if ret != nvml.SUCCESS {
				return fmt.Errorf("failed to create event set: %w", ret)
			}
			m.eventSet = set
		}
		for _, busID := range busIDs {
			if failed[busID] {
				continue
			}
			var err error
			var unmonitoredWarning string
			var invalidSet bool
			gpu, ret := m.nvmllib.DeviceGetHandleByPciBusId(busID)
			if ret != nvml.SUCCESS {
				err = fmt.Errorf("get GPU handle: %w", ret)
				unmonitoredWarning = fmt.Sprintf("Unable to get device handle from PCI Bus ID[%s]: %v; marking devices as unmonitored", busID, ret)
			} else if supported, ret := gpu.GetSupportedEventTypes(); ret != nvml.SUCCESS {
				err = fmt.Errorf("get supported events: %w", ret)
				unmonitoredWarning = fmt.Sprintf("unable to determine the supported events for %s: %v; marking devices as unmonitored", busID, ret)
			} else if m.shouldRegisterGPU != nil && supported&nvml.EventTypeXidCriticalError == 0 {
				// NVML can accept an ECC-only subscription even if this
				// GPU cannot report XIDs. When the plugin manages VFIO
				// switches, don't count that GPU as monitored for XIDs.
				err = fmt.Errorf("XID events: %w", nvml.ERROR_NOT_SUPPORTED)
			} else if ret := gpu.RegisterEvents(supported&mask, m.eventSet); ret != nvml.SUCCESS {
				// An ERROR_UNKNOWN from a lookup doesn't affect the set.
				// Only this error from RegisterEvents makes it invalid.
				invalidSet = ret == nvml.ERROR_UNKNOWN
				err = fmt.Errorf("register GPU events: %w", ret)
				if ret == nvml.ERROR_NOT_SUPPORTED {
					unmonitoredWarning = fmt.Sprintf("Device %v is too old to support healthchecking.", busID)
				} else {
					unmonitoredWarning = fmt.Sprintf("unable to register events for %s: %v; marking devices as unmonitored", busID, ret)
				}
			}
			if err == nil {
				registered[busID] = true
				continue
			}
			failed[busID] = true
			if m.shouldRegisterGPU == nil {
				// Without VFIO switching, keep the upstream warning
				// and the existing event that adds an unmonitored taint.
				klog.Warning(unmonitoredWarning)
				m.sendBatchedHealthEvent(m.perGPUAllocatable.GetAllDevices(busID).List(), HealthEventUnmonitored)
			} else {
				// Leave the GPU out of the list of successful subscriptions.
				// The driver reports its otherwise healthy devices as
				// Unknown to kubelet without adding an unmonitored taint.
				klog.V(4).Infof("Unable to monitor GPU %s with NVML: %v", busID, err)
			}
			if invalidSet {
				// Earlier subscriptions belonged to the set we're freeing.
				m.freeEventSet()
				clear(registered)
				break
			}
		}
		if m.eventSet != nil {
			m.registeredGPUs.Store(&registered)
			return nil
		}
	}
}

// freeEventSet drops the event set without releasing the NVML reference.
// Log a free error, but don't reuse the handle to wait for events.
func (m *nvmlDeviceHealthMonitor) freeEventSet() {
	if m.eventSet != nil {
		if ret := m.eventSet.Free(); ret != nvml.SUCCESS {
			klog.Warningf("Failed to free NVML event set: %v", ret)
		}
		m.eventSet = nil
	}
}

// closeSession releases the monitor's NVML resources without stopping
// the poller or closing the event channel. The caller holds sessionMu
// so no event wait is using the set. Clear the list of successful
// subscriptions even if NVML shutdown fails.
func (m *nvmlDeviceHealthMonitor) closeSession() error {
	// Event delivery is best effort across a VFIO pause or reopen. Freeing
	// the set discards queued events, and NVML does not replay missed XIDs.
	m.freeEventSet()
	m.registeredGPUs.Store(nil)
	// Init can succeed even if creating the event set fails.
	if m.nvmlInitialized {
		if ret := m.nvmllib.Shutdown(); ret != nvml.SUCCESS {
			return fmt.Errorf("failed to shut down NVML: %w", ret)
		}
		m.nvmlInitialized = false
	}
	return nil
}

// coverageSnapshot returns a read-only map of PCI addresses registered
// on the current event set. A nil map has no registered GPUs. Health
// reports can read this map without waiting for sessionMu while NVML polls.
func (m *nvmlDeviceHealthMonitor) coverageSnapshot() map[PCIBusID]bool {
	if coverage := m.registeredGPUs.Load(); coverage != nil {
		return *coverage
	}
	return nil
}

// IsMonitored checks whether the current NVML session registered this PCI
// address. On nodes without VFIO switching, it returns true without
// checking the list because registration failures are reported through
// the existing unmonitored taint.
func (m *nvmlDeviceHealthMonitor) IsMonitored(busID PCIBusID) bool {
	return m.shouldRegisterGPU == nil || m.coverageSnapshot()[busID]
}
