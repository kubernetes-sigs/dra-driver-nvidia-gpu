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
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
)

var (
	// VMIGVR is the KubeVirt VirtualMachineInstance resource.
	VMIGVR = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}
	// KubeVirtGVR is the KubeVirt CR resource.
	KubeVirtGVR = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "kubevirts"}
)

// VMLabel is set on a test VMI, and so on its virt-launcher pod, to the VMI name.
const VMLabel = "fm-vfio-vm"

// EnsureTestNamespace creates the test namespace and copies the pull secret
// into it from PullSecretSourceNamespace.
func (c *Cluster) EnsureTestNamespace(ctx context.Context) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: c.TestNamespace}}
	if _, err := c.Client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create namespace %s: %w", c.TestNamespace, err)
	}
	secrets := c.Client.CoreV1().Secrets(c.TestNamespace)
	if _, err := secrets.Get(ctx, c.PullSecret, metav1.GetOptions{}); err == nil {
		return nil
	}
	src, err := c.Client.CoreV1().Secrets(c.PullSecretSourceNamespace).Get(ctx, c.PullSecret, metav1.GetOptions{})
	if err != nil {
		c.Logf("WARNING: pull secret %s not found in %s; image pulls may fail", c.PullSecret, c.PullSecretSourceNamespace)
		return nil
	}
	cp := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: src.Name, Namespace: c.TestNamespace},
		Type:       src.Type,
		Data:       src.Data,
	}
	if _, err := secrets.Create(ctx, cp, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("copy pull secret %s to %s: %w", c.PullSecret, c.TestNamespace, err)
	}
	return nil
}

// CreateWorkload saves objs as artifact <name>.yaml and creates them. objs are
// ResourceClaimTemplates, Pods, and VirtualMachineInstances (unstructured).
func (c *Cluster) CreateWorkload(ctx context.Context, name string, objs ...any) error {
	c.Artifacts.WriteYAML(name+".yaml", objs...)
	for _, o := range objs {
		var err error
		switch obj := o.(type) {
		case *resourcev1.ResourceClaimTemplate:
			_, err = c.Client.ResourceV1().ResourceClaimTemplates(c.TestNamespace).Create(ctx, obj, metav1.CreateOptions{})
		case *corev1.Pod:
			_, err = c.Client.CoreV1().Pods(c.TestNamespace).Create(ctx, obj, metav1.CreateOptions{})
		case *unstructured.Unstructured:
			_, err = c.Dynamic.Resource(VMIGVR).Namespace(c.TestNamespace).Create(ctx, obj, metav1.CreateOptions{})
		default:
			err = fmt.Errorf("unsupported object %T", o)
		}
		if err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
	}
	return nil
}

// DeleteWorkload deletes the VMI, pod, and claim template called name, and
// waits for the VMI's virt-launcher pod to be gone.
func (c *Cluster) DeleteWorkload(ctx context.Context, name string) error {
	var errs []error
	vmis := c.Dynamic.Resource(VMIGVR).Namespace(c.TestNamespace)
	if err := vmis.Delete(ctx, name, metav1.DeleteOptions{}); err == nil {
		errs = append(errs, pollGone(ctx, func(ctx context.Context) error {
			_, err := vmis.Get(ctx, name, metav1.GetOptions{})
			return err
		}))
	}
	errs = append(errs, c.deletePodAndWait(ctx, c.TestNamespace, name, false))
	errs = append(errs, c.waitPodsGone(ctx, VMLabel+"="+name))
	err := c.Client.ResourceV1().ResourceClaimTemplates(c.TestNamespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Cleanup deletes every test VMI, pod, and claim template in the test namespace.
func (c *Cluster) Cleanup(ctx context.Context) error {
	sel := metav1.ListOptions{LabelSelector: "app=" + c.AppLabel}
	var errs []error
	vmis := c.Dynamic.Resource(VMIGVR).Namespace(c.TestNamespace)
	if err := vmis.DeleteCollection(ctx, metav1.DeleteOptions{}, sel); err != nil && !apierrors.IsNotFound(err) {
		c.Logf("delete VMIs: %v", err)
	}
	if err := c.Client.CoreV1().Pods(c.TestNamespace).DeleteCollection(ctx, metav1.DeleteOptions{}, sel); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, c.waitPodsGone(ctx, sel.LabelSelector), c.waitPodsGone(ctx, "kubevirt.io=virt-launcher"))
	if err := c.Client.ResourceV1().ResourceClaimTemplates(c.TestNamespace).DeleteCollection(ctx, metav1.DeleteOptions{}, sel); err != nil {
		errs = append(errs, err)
	}
	c.Logf("Cleaned up test workloads in %s", c.TestNamespace)
	return errors.Join(errs...)
}

func (c *Cluster) waitPodsGone(ctx context.Context, selector string) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := c.Client.CoreV1().Pods(c.TestNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		return err == nil && len(pods.Items) == 0, nil
	})
}

func pollGone(ctx context.Context, get func(context.Context) error) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		return apierrors.IsNotFound(get(ctx)), nil
	})
}

// WaitPodReady waits up to PodTimeout for the pod to be Ready. On failure it
// saves <name>.describe.txt.
func (c *Cluster) WaitPodReady(ctx context.Context, name string) error {
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, c.PodTimeout, true, func(ctx context.Context) (bool, error) {
		p, err := c.Client.CoreV1().Pods(c.TestNamespace).Get(ctx, name, metav1.GetOptions{})
		return err == nil && PodReady(p), nil
	})
	if err != nil {
		c.DumpPod(ctx, name)
		return fmt.Errorf("pod %s not Ready within %s, see %s.describe.txt", name, c.PodTimeout, name)
	}
	return nil
}

// PodPhase returns the pod's phase, or "deleted" when it doesn't exist.
func (c *Cluster) PodPhase(ctx context.Context, name string) string {
	p, err := c.Client.CoreV1().Pods(c.TestNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "deleted"
	}
	return string(p.Status.Phase)
}

// Events returns the events of the object called name in the test namespace.
func (c *Cluster) Events(ctx context.Context, name string) ([]corev1.Event, error) {
	list, err := c.Client.CoreV1().Events(c.TestNamespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.name", name).String(),
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// ErrPodRunning is returned by WaitPrepareFailure when the pod started.
var ErrPodRunning = errors.New("pod is Running")

// WaitPrepareFailure waits up to PrepareFailTimeout for a
// FailedPrepareDynamicResources event on the pod and returns its message. It
// returns ErrPodRunning if the pod starts instead.
func (c *Cluster) WaitPrepareFailure(ctx context.Context, name string) (string, error) {
	var msg string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, c.PrepareFailTimeout, true, func(ctx context.Context) (bool, error) {
		events, err := c.Events(ctx, name)
		if err != nil {
			return false, nil
		}
		for _, e := range events {
			if e.Reason == "FailedPrepareDynamicResources" {
				msg = e.Message
				return true, nil
			}
		}
		if c.PodPhase(ctx, name) == string(corev1.PodRunning) {
			return false, ErrPodRunning
		}
		return false, nil
	})
	c.DumpPod(ctx, name)
	if errors.Is(err, ErrPodRunning) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("no FailedPrepareDynamicResources event on %s within %s", name, c.PrepareFailTimeout)
	}
	return msg, nil
}

// DumpPod saves the pod, its events, the test namespace's ResourceClaims, and
// the last 15 minutes of plugin logs as <name>.describe.txt.
func (c *Cluster) DumpPod(ctx context.Context, name string) {
	var objs []any
	if p, err := c.Client.CoreV1().Pods(c.TestNamespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
		objs = append(objs, p)
	}
	if events, err := c.Events(ctx, name); err == nil {
		for i := range events {
			objs = append(objs, &events[i])
		}
	}
	if claims, err := c.Client.ResourceV1().ResourceClaims(c.TestNamespace).List(ctx, metav1.ListOptions{}); err == nil {
		objs = append(objs, claims)
	}
	c.Artifacts.WriteYAML(name+".describe.txt", objs...)
	if p, err := c.PluginPod(ctx); err == nil {
		if logs, err := c.PluginLogs(ctx, p.Name, 15*time.Minute); err == nil {
			c.Artifacts.Write(name+".plugin.log", logs)
		}
	}
}

// ClaimDevices returns the names of the devices allocated to the pod's first
// ResourceClaim, sorted.
func (c *Cluster) ClaimDevices(ctx context.Context, pod string) ([]string, error) {
	p, err := c.Client.CoreV1().Pods(c.TestNamespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if len(p.Status.ResourceClaimStatuses) == 0 || p.Status.ResourceClaimStatuses[0].ResourceClaimName == nil {
		return nil, fmt.Errorf("pod %s has no ResourceClaim", pod)
	}
	claim, err := c.Client.ResourceV1().ResourceClaims(c.TestNamespace).Get(ctx, *p.Status.ResourceClaimStatuses[0].ResourceClaimName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim %s is not allocated", claim.Name)
	}
	var devs []string
	for _, r := range claim.Status.Allocation.Devices.Results {
		devs = append(devs, r.Device)
	}
	sort.Strings(devs)
	return devs, nil
}

// ExecWorkload runs cmd in the workload container of pod and returns stdout
// and stderr combined.
func (c *Cluster) ExecWorkload(ctx context.Context, pod string, cmd ...string) (string, error) {
	out, stderr, err := c.ExecInPod(ctx, c.TestNamespace, pod, WorkloadContainer, cmd...)
	return strings.TrimRight(out+stderr, "\n"), err
}
