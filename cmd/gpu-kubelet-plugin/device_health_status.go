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
	"fmt"
	"maps"
	"slices"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
)

// This file implements KEP-4680 device health reporting for the GPU kubelet
// plugin: the kubelet subscribes through [kubeletplugin.DRAPlugin]'s
// WatchHealthStatus and surfaces the health of the devices allocated to a pod
// in pod.status.containerStatuses[].allocatedResourcesStatus.
//
// Device faults are recorded as DRA taints (KEP-5055) on each AllocatableDevice
// for both ResourceSlice publication and kubelet reports. Monitoring coverage
// can also make a device's kubelet health Unknown without mutating its taints.
// Taint changes wake watchers; coverage-only changes use periodic reports.
// For example, a VFIO pause between reports can leave a peer showing Healthy
// throughout the pause.
// TODO: Notify watchers of coverage changes if this reporting delay matters.
//
// Reports read the taints under DeviceState's taintsMu and never wait for the
// DeviceState lock, which Prepare and Unprepare hold for their whole
// duration. A slow or stuck operation on one GPU therefore does not block health
// reports or fault recording for other monitored GPUs.

// defaultDeviceHealthReportInterval is how often the current health of all
// devices is re-sent to the kubelet while nothing changes. The kubelet treats
// health data that is not refreshed within its health check timeout (30
// seconds by default) as unknown, so this must stay well below that.
const defaultDeviceHealthReportInterval = 10 * time.Second

// deviceHealthMonitorStaleAfter is how long the NVML health monitor may go
// without hearing from NVML before it can no longer vouch that a device is
// healthy. Its event wait returns at least every 5 seconds, so this allows for
// several missed rounds.
const deviceHealthMonitorStaleAfter = 30 * time.Second

// hasSchedulingEffect reports whether a taint keeps the scheduler from
// allocating the device, which is what makes the device Unhealthy. The zero
// value and None are informational only.
func hasSchedulingEffect(taint *resourceapi.DeviceTaint) bool {
	return taint.Effect == resourceapi.DeviceTaintEffectNoSchedule ||
		taint.Effect == resourceapi.DeviceTaintEffectNoExecute
}

// deviceHealthFromTaints derives the kubelet-facing health of a device from
// its taints:
//
//   - a taint with a scheduling effect makes it Unhealthy, and the message
//     names the most severe one: GPU lost, then a fatal XID, then any other;
//   - an unmonitored taint makes it Unknown;
//   - a non-fatal XID taint keeps it Healthy but surfaces the event;
//   - without taints it is Healthy.
func deviceHealthFromTaints(taints []resourceapi.DeviceTaint) (kubeletplugin.HealthStatus, string) {
	var gpuLost, fatalXID, other, unmonitored, nonFatalXID *resourceapi.DeviceTaint
	for i := range taints {
		taint := &taints[i]
		switch {
		case hasSchedulingEffect(taint) && taint.Key == TaintKeyGPULost:
			gpuLost = taint
		case hasSchedulingEffect(taint) && taint.Key == TaintKeyXID:
			fatalXID = taint
		case hasSchedulingEffect(taint):
			other = taint
		case taint.Key == TaintKeyUnmonitored:
			unmonitored = taint
		case taint.Key == TaintKeyXID:
			nonFatalXID = taint
		}
	}
	switch {
	case gpuLost != nil:
		return kubeletplugin.HealthStatusUnhealthy, "GPU is lost"
	case fatalXID != nil:
		return kubeletplugin.HealthStatusUnhealthy, fmt.Sprintf("fatal XID %s reported by NVML", fatalXID.Value)
	case other != nil:
		return kubeletplugin.HealthStatusUnhealthy, fmt.Sprintf("device is tainted with %s", other.Key)
	case unmonitored != nil:
		return kubeletplugin.HealthStatusUnknown, "device health is not monitored by NVML"
	case nonFatalXID != nil:
		return kubeletplugin.HealthStatusHealthy, fmt.Sprintf("non-fatal XID %s reported by NVML", nonFatalXID.Value)
	default:
		return kubeletplugin.HealthStatusHealthy, ""
	}
}

// deviceHealthReport returns the current health of every allocatable device,
// derived from its taints.
//
// If the NVML health monitor has stopped hearing from NVML, a device without
// a fault is reported Unknown instead of Healthy: the monitor could not have
// recorded a new fault. Faults it did record stay Unhealthy.
func (d *driver) deviceHealthReport() kubeletplugin.DeviceHealthReport {
	now := time.Now()
	var monitorStaleMessage string
	if d.deviceHealthMonitor != nil {
		if heartbeat := d.deviceHealthMonitor.LastHeartbeat(); now.Sub(heartbeat) > deviceHealthMonitorStaleAfter {
			monitorStaleMessage = fmt.Sprintf("NVML health monitor has not heard from NVML since %s", heartbeat.UTC().Format(time.RFC3339))
		}
	}
	d.state.RLockTaints()
	defer d.state.RUnlockTaints()
	devices := d.state.perGPUAllocatable.GetAllDevices()
	report := kubeletplugin.DeviceHealthReport{
		Devices: make([]kubeletplugin.DeviceHealth, 0, len(devices)),
	}
	// Sorted for a stable order in logs and tests.
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		device := devices[name]
		health, message := deviceHealthFromTaints(device.Taints())
		// A gap in monitoring doesn't invalidate a fault already recorded.
		if health == kubeletplugin.HealthStatusHealthy {
			if d.state.nvmlHealthMonitor != nil &&
				(device.Vfio != nil || !d.deviceHealthMonitor.IsMonitored(device.GetGPUPCIBusID())) {
				health, message = kubeletplugin.HealthStatusUnknown, "device health is not monitored by NVML"
			} else if monitorStaleMessage != "" {
				health, message = kubeletplugin.HealthStatusUnknown, monitorStaleMessage
			}
		}
		report.Devices = append(report.Devices, kubeletplugin.DeviceHealth{
			PoolName:    d.state.config.flags.nodeName,
			DeviceName:  name,
			Health:      health,
			LastUpdated: now,
			Message:     message,
		})
	}
	return report
}

// addHealthWatcher registers and returns a wake-up channel for one
// WatchHealthStatus call.
func (d *driver) addHealthWatcher() chan struct{} {
	// Capacity one so that notifications coalesce: however many taint
	// changes happen while the watcher is busy sending, it wakes up once
	// and builds a report reflecting all of them.
	watcher := make(chan struct{}, 1)
	d.healthWatchersMu.Lock()
	defer d.healthWatchersMu.Unlock()
	if d.healthWatchers == nil {
		d.healthWatchers = make(map[chan struct{}]struct{})
	}
	d.healthWatchers[watcher] = struct{}{}
	return watcher
}

func (d *driver) removeHealthWatcher(watcher chan struct{}) {
	d.healthWatchersMu.Lock()
	defer d.healthWatchersMu.Unlock()
	delete(d.healthWatchers, watcher)
}

// notifyHealthWatchers wakes every active WatchHealthStatus call so that it
// sends a fresh report. It is safe to call under any lock: the watcher
// channels have capacity one, the send never blocks, and a pending wake-up
// is not duplicated. DeviceState.notifyTaintsChanged calls it after taintsMu
// is released, so the woken watcher sees the change.
func (d *driver) notifyHealthWatchers() {
	d.healthWatchersMu.Lock()
	defer d.healthWatchersMu.Unlock()
	for watcher := range d.healthWatchers {
		select {
		case watcher <- struct{}{}:
		default:
		}
	}
}

// WatchHealthStatus implements [kubeletplugin.DRAPlugin]. The kubeletplugin
// helper calls it when the kubelet subscribes to device health and takes care
// of the DRAResourceHealth gRPC API version the kubelet speaks. It sends the
// health of all devices immediately, after every taint change, and
// periodically so that the kubelet's health data never goes stale.
func (d *driver) WatchHealthStatus(ctx context.Context, reports chan<- kubeletplugin.DeviceHealthReport) error {
	if d.deviceHealthMonitor == nil {
		// Without the NVML health monitor (NVMLDeviceHealthCheck disabled)
		// the health service is not advertised, so the kubelet does not
		// normally subscribe; answer a stray subscription accordingly.
		return kubeletplugin.ErrHealthNotSupported
	}

	klog.V(4).Info("Kubelet subscribed to device health updates")
	defer klog.V(4).Info("Kubelet unsubscribed from device health updates")

	changed := d.addHealthWatcher()
	defer d.removeHealthWatcher(changed)

	interval := d.healthReportInterval
	if interval <= 0 {
		interval = defaultDeviceHealthReportInterval
	}
	resend := time.NewTicker(interval)
	defer resend.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case reports <- d.deviceHealthReport():
		}

		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-resend.C:
		}
	}
}
