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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

// PollInterval is the default interval of the Wait helpers.
const PollInterval = 5 * time.Second

var driverPodName = regexp.MustCompile(`nvidia-(gpu-)?driver`)

// Cluster is a connection to the cluster under test, scoped to one GPU node.
type Cluster struct {
	Config
	Client    kubernetes.Interface
	Dynamic   dynamic.Interface
	REST      *rest.Config
	Driver    DriverCR
	Artifacts Artifacts
	Log       io.Writer
}

// Connect builds the clients from KUBECONFIG (or ~/.kube/config), resolves the
// node under test and the GPU Operator object that configures the driver, and
// creates the artifacts directory.
func Connect(ctx context.Context, cfg Config, log io.Writer) (*Cluster, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	kc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})
	restCfg, err := kc.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build dynamic client: %w", err)
	}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", cfg.OutDir, err)
	}
	c := &Cluster{
		Config:    cfg,
		Client:    client,
		Dynamic:   dyn,
		REST:      restCfg,
		Artifacts: Artifacts{Dir: cfg.OutDir},
		Log:       log,
	}
	raw, _ := kc.RawConfig()
	c.Logf("KUBECONFIG context %q, artifacts in %s", raw.CurrentContext, cfg.OutDir)
	if c.Node, err = c.resolveNode(ctx); err != nil {
		return nil, err
	}
	c.Logf("Target node: %s", c.Node)
	if c.Driver, err = c.resolveDriverCR(ctx); err != nil {
		return nil, err
	}
	c.Logf("Driver configured by: %s", c.Driver)
	return c, nil
}

// Logf writes a timestamped line to the cluster's log.
func (c *Cluster) Logf(format string, args ...any) {
	fmt.Fprintf(c.Log, "[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func (c *Cluster) resolveNode(ctx context.Context) (string, error) {
	if c.Node != "" {
		return c.Node, nil
	}
	rs, err := c.Client.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.driver", GPUDriver).String(),
	})
	if err != nil {
		return "", fmt.Errorf("list ResourceSlices: %w", err)
	}
	for _, s := range rs.Items {
		if s.Spec.NodeName != nil && *s.Spec.NodeName != "" {
			return *s.Spec.NodeName, nil
		}
	}
	nodes, err := c.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "nvidia.com/gpu.present=true"})
	if err != nil {
		return "", fmt.Errorf("list GPU nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return "", errors.New("no GPU node found; set NODE")
	}
	return nodes.Items[0].Name, nil
}

// nodePods lists the pods in ns on the node under test whose name matches.
func (c *Cluster) nodePods(ctx context.Context, ns string, match func(string) bool) ([]corev1.Pod, error) {
	list, err := c.Client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", c.Node).String(),
	})
	if err != nil {
		return nil, fmt.Errorf("list pods in %s on %s: %w", ns, c.Node, err)
	}
	var pods []corev1.Pod
	for _, p := range list.Items {
		if match(p.Name) && p.DeletionTimestamp == nil {
			pods = append(pods, p)
		}
	}
	return pods, nil
}

// PluginPod returns the GPU kubelet plugin pod on the node under test.
func (c *Cluster) PluginPod(ctx context.Context) (*corev1.Pod, error) {
	pods, err := c.nodePods(ctx, c.DRANamespace, func(n string) bool { return strings.Contains(n, "kubelet-plugin") })
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("no GPU kubelet plugin pod in %s on %s", c.DRANamespace, c.Node)
	}
	return &pods[0], nil
}

// DriverPod returns the GPU Operator driver pod on the node under test.
func (c *Cluster) DriverPod(ctx context.Context) (*corev1.Pod, error) {
	pods, err := c.nodePods(ctx, c.GPUOperatorNamespace, driverPodName.MatchString)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("no GPU driver pod in %s on %s", c.GPUOperatorNamespace, c.Node)
	}
	return &pods[0], nil
}

// PluginFeatureGates returns the FEATURE_GATES value of the plugin's gpus
// container, parsed into a map, and the raw value.
func (c *Cluster) PluginFeatureGates(ctx context.Context) (map[string]bool, string, error) {
	pod, err := c.PluginPod(ctx)
	if err != nil {
		return nil, "", err
	}
	var raw string
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name != "gpus" {
			continue
		}
		for _, e := range ctr.Env {
			if e.Name == "FEATURE_GATES" {
				raw = e.Value
			}
		}
	}
	gates := map[string]bool{}
	for _, kv := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if ok {
			gates[k] = v == "true"
		}
	}
	return gates, raw, nil
}

// PluginLogs returns the gpus container log of pod. since is optional.
func (c *Cluster) PluginLogs(ctx context.Context, pod string, since time.Duration) (string, error) {
	opts := &corev1.PodLogOptions{Container: "gpus"}
	if since > 0 {
		s := int64(since.Seconds())
		opts.SinceSeconds = &s
	}
	out, err := c.Client.CoreV1().Pods(c.DRANamespace).GetLogs(pod, opts).DoRaw(ctx)
	return string(out), err
}

// WaitPluginReady waits for a Ready GPU kubelet plugin pod on the node, other
// than the pods in exclude (by UID).
func (c *Cluster) WaitPluginReady(ctx context.Context, exclude ...string) (*corev1.Pod, error) {
	var ready *corev1.Pod
	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, c.PluginTimeout, true, func(ctx context.Context) (bool, error) {
		pods, err := c.nodePods(ctx, c.DRANamespace, func(n string) bool { return strings.Contains(n, "kubelet-plugin") })
		if err != nil {
			return false, nil
		}
		for i := range pods {
			if !slices.Contains(exclude, string(pods[i].UID)) && PodReady(&pods[i]) {
				ready = &pods[i]
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, fmt.Errorf("GPU kubelet plugin on %s not Ready within %s: %w", c.Node, c.PluginTimeout, err)
	}
	return ready, nil
}

// RestartPlugin deletes the GPU kubelet plugin pod on the node and waits for
// its replacement to be Ready. It does nothing when the DRA driver isn't
// installed.
func (c *Cluster) RestartPlugin(ctx context.Context) (*corev1.Pod, error) {
	ds, err := c.Client.AppsV1().DaemonSets(c.DRANamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list DaemonSets in %s: %w", c.DRANamespace, err)
	}
	installed := false
	for _, d := range ds.Items {
		installed = installed || strings.Contains(d.Name, "kubelet-plugin")
	}
	if !installed {
		c.Logf("DRA driver not installed in %s; nothing to restart", c.DRANamespace)
		return nil, nil
	}
	old, err := c.PluginPod(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.deletePodAndWait(ctx, c.DRANamespace, old.Name, false); err != nil {
		return nil, err
	}
	return c.WaitPluginReady(ctx, string(old.UID))
}

// ExecInPod runs cmd in a container (empty for the default) and returns
// stdout and stderr.
func (c *Cluster) ExecInPod(ctx context.Context, ns, pod, container string, cmd ...string) (string, string, error) {
	req := c.Client.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   cmd,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(c.REST, "POST", req.URL())
	if err != nil {
		return "", "", fmt.Errorf("new SPDY executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		err = fmt.Errorf("exec %q in %s/%s: %w: %s", strings.Join(cmd, " "), ns, pod, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), stderr.String(), err
}

// DriverExec runs a shell script in the GPU Operator driver container on the
// node, which mounts the host /sys and runs Fabric Manager.
func (c *Cluster) DriverExec(ctx context.Context, script string) (string, error) {
	pod, err := c.DriverPod(ctx)
	if err != nil {
		return "", err
	}
	out, _, err := c.ExecInPod(ctx, c.GPUOperatorNamespace, pod.Name, c.DriverContainer, "sh", "-c", script)
	return out, err
}

// deletePodAndWait deletes a pod and waits until it is gone.
func (c *Cluster) deletePodAndWait(ctx context.Context, ns, name string, force bool) error {
	opts := metav1.DeleteOptions{}
	if force {
		zero := int64(0)
		opts.GracePeriodSeconds = &zero
	}
	err := c.Client.CoreV1().Pods(ns).Delete(ctx, name, opts)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete pod %s/%s: %w", ns, name, err)
	}
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := c.Client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	})
}

// PodReady reports whether the pod has the Ready condition.
func PodReady(p *corev1.Pod) bool {
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}
