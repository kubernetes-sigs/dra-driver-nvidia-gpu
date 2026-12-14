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

package framework

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

var (
	nvidiaDriverGVR  = schema.GroupVersionResource{Group: "nvidia.com", Version: "v1alpha1", Resource: "nvidiadrivers"}
	clusterPolicyGVR = schema.GroupVersionResource{Group: "nvidia.com", Version: "v1", Resource: "clusterpolicies"}
)

// DriverCR is the GPU Operator object that configures the driver container:
// an NVIDIADriver CR (spec.env) when nvidiaDriverCRD is enabled, and the
// ClusterPolicy (spec.driver.env) otherwise.
type DriverCR struct {
	GVR     schema.GroupVersionResource
	Name    string
	EnvPath []string
}

func (d DriverCR) String() string { return d.GVR.Resource + "/" + d.Name }

func (c *Cluster) resolveDriverCR(ctx context.Context) (DriverCR, error) {
	if _, err := c.Dynamic.Resource(nvidiaDriverGVR).Get(ctx, c.NVIDIADriver, metav1.GetOptions{}); err == nil {
		return DriverCR{GVR: nvidiaDriverGVR, Name: c.NVIDIADriver, EnvPath: []string{"spec", "env"}}, nil
	}
	if _, err := c.Dynamic.Resource(clusterPolicyGVR).Get(ctx, c.ClusterPolicy, metav1.GetOptions{}); err == nil {
		return DriverCR{GVR: clusterPolicyGVR, Name: c.ClusterPolicy, EnvPath: []string{"spec", "driver", "env"}}, nil
	}
	return DriverCR{}, fmt.Errorf("neither NVIDIADriver/%s nor ClusterPolicy/%s found", c.NVIDIADriver, c.ClusterPolicy)
}

func (c *Cluster) driverObject(ctx context.Context) (*unstructured.Unstructured, error) {
	return c.Dynamic.Resource(c.Driver.GVR).Get(ctx, c.Driver.Name, metav1.GetOptions{})
}

// DriverEnv returns the env the driver CR sets on the driver container.
func (c *Cluster) DriverEnv(ctx context.Context) (map[string]string, error) {
	obj, err := c.driverObject(ctx)
	if err != nil {
		return nil, err
	}
	list, _, _ := unstructured.NestedSlice(obj.Object, c.Driver.EnvPath...)
	env := map[string]string{}
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			name, _ := m["name"].(string)
			value, _ := m["value"].(string)
			env[name] = value
		}
	}
	return env, nil
}

// SetDriverEnv sets name=value in the driver CR env. The GPU Operator then
// restarts the driver on every node the CR targets.
func (c *Cluster) SetDriverEnv(ctx context.Context, name, value string) error {
	obj, err := c.driverObject(ctx)
	if err != nil {
		return err
	}
	list, _, _ := unstructured.NestedSlice(obj.Object, c.Driver.EnvPath...)
	env := []any{}
	for _, e := range list {
		if m, ok := e.(map[string]any); ok && m["name"] == name {
			continue
		}
		env = append(env, e)
	}
	env = append(env, map[string]any{"name": name, "value": value})

	patch := map[string]any{}
	cur := patch
	for _, k := range c.Driver.EnvPath[:len(c.Driver.EnvPath)-1] {
		next := map[string]any{}
		cur[k] = next
		cur = next
	}
	cur[c.Driver.EnvPath[len(c.Driver.EnvPath)-1]] = env
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = c.Dynamic.Resource(c.Driver.GVR).Patch(ctx, c.Driver.Name, types.MergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch %s env %s=%s: %w", c.Driver, name, value, err)
	}
	return nil
}

// WaitDriverRollout waits for the driver pod on the node to be replaced (its
// name differs from oldPod) and Ready, with the driver CR in state "ready".
func (c *Cluster) WaitDriverRollout(ctx context.Context, oldPod string) error {
	c.Logf("Waiting up to %s for the driver pod on %s to be replaced and Ready", c.DriverTimeout, c.Node)
	var ds string
	if old, err := c.Client.CoreV1().Pods(c.GPUOperatorNamespace).Get(ctx, oldPod, metav1.GetOptions{}); err == nil && len(old.OwnerReferences) > 0 {
		ds = old.OwnerReferences[0].Name
	}
	return wait.PollUntilContextTimeout(ctx, 15*time.Second, c.DriverTimeout, true, func(ctx context.Context) (bool, error) {
		// The GPU Operator upgrade controller refuses to roll the driver while
		// any driver pod runs on a node the DaemonSet no longer targets (for
		// example, a node tainted after the pod started).
		if ds != "" {
			if d, err := c.Client.AppsV1().DaemonSets(c.GPUOperatorNamespace).Get(ctx, ds, metav1.GetOptions{}); err == nil && d.Status.NumberMisscheduled > 0 {
				return false, fmt.Errorf("driver DaemonSet %s has %d misscheduled pods, so the upgrade controller won't roll it; "+
					"fix the node taints or %s tolerations, or delete the driver pod on %s manually (updateStrategy OnDelete)",
					ds, d.Status.NumberMisscheduled, c.Driver, c.Node)
			}
		}
		pod, err := c.DriverPod(ctx)
		if err != nil || pod.Name == oldPod || !PodReady(pod) {
			return false, nil
		}
		obj, err := c.driverObject(ctx)
		if err != nil {
			return false, nil
		}
		state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
		if state != "ready" {
			return false, nil
		}
		c.Logf("Driver pod %s Ready, %s state=%s", pod.Name, c.Driver, state)
		return true, nil
	})
}

// RestartDriver changes a dummy env var on the driver CR and waits for the
// driver pod on the node to be replaced.
func (c *Cluster) RestartDriver(ctx context.Context) error {
	old, err := c.DriverPod(ctx)
	if err != nil {
		return err
	}
	if err := c.SetDriverEnv(ctx, "FM_TEST_RESTART_TOKEN", strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		return err
	}
	return c.WaitDriverRollout(ctx, old.Name)
}

// SetFabricMode sets NVFM_CONFIG_FABRIC_MODE on the driver CR, waits for the
// driver to restart, then restarts the GPU kubelet plugin so it re-runs Fabric
// Manager detection against the new driver.
func (c *Cluster) SetFabricMode(ctx context.Context, mode int) error {
	if mode != 0 && mode != 1 {
		return fmt.Errorf("fabric mode must be 0 or 1, got %d", mode)
	}
	oldName := ""
	if old, err := c.DriverPod(ctx); err == nil {
		oldName = old.Name
	} else {
		c.Logf("no driver pod before the change: %v", err)
	}
	if err := c.SetDriverEnv(ctx, "NVFM_CONFIG_FABRIC_MODE", strconv.Itoa(mode)); err != nil {
		return err
	}
	if err := c.SetDriverEnv(ctx, "NVFM_CONFIG_FM_CMD_UNIX_SOCKET_PATH", c.FMSocket); err != nil {
		return err
	}
	if err := c.WaitDriverRollout(ctx, oldName); err != nil {
		return fmt.Errorf("driver rollout after FABRIC_MODE=%d: %w", mode, err)
	}
	if _, err := c.RestartPlugin(ctx); err != nil {
		return fmt.Errorf("plugin restart after FABRIC_MODE=%d: %w", mode, err)
	}
	c.Logf("FABRIC_MODE=%d: driver and plugin Ready", mode)
	return nil
}
