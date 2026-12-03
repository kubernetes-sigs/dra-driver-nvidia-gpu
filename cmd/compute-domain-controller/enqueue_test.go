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
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	nvapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/workqueue"
)

func TestControllerEnqueueKeys(t *testing.T) {
	q := workqueue.New(workqueue.DefaultControllerRateLimiter())
	// Inspect pending operations before running the worker. Starting it with
	// an already-cancelled context at cleanup shuts down the queue without
	// invoking controller callbacks that need Kubernetes clients/templates.
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		q.Run(ctx)
	})
	config := &ManagerConfig{workQueue: q}
	cdManager := &ComputeDomainManager{config: config}
	dsManager := &DaemonSetManager{config: config}
	cd := &nvapi.ComputeDomain{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "same-name"}}
	ds := &appsv1.DaemonSet{ObjectMeta: cd.ObjectMeta}

	cdManager.enqueue(cd)
	cd.Annotations = map[string]string{"repro": "updated"}
	cdManager.enqueue(cd)
	require.ElementsMatch(t, []string{"computedomain/ns-a/same-name"}, activeOperationKeys(q),
		"updates to one object must replace its active operation")
	dsManager.enqueue(ds)
	require.ElementsMatch(t, []string{
		"computedomain/ns-a/same-name",
		"daemonset/ns-a/same-name",
	}, activeOperationKeys(q), "different kinds with the same namespace/name must retain separate active operations")
	cd.Namespace = "ns-b"
	cdManager.enqueue(cd)
	ds.Namespace = "ns-b"
	dsManager.enqueue(ds)
	wantActiveKeys := []string{
		"computedomain/ns-a/same-name",
		"daemonset/ns-a/same-name",
		"computedomain/ns-b/same-name",
		"daemonset/ns-b/same-name",
	}
	require.ElementsMatch(t, wantActiveKeys, activeOperationKeys(q),
		"different namespaces must retain separate active operations")

	cdManager.enqueue("invalid")
	dsManager.enqueue("invalid")
	require.ElementsMatch(t, wantActiveKeys, activeOperationKeys(q),
		"invalid informer objects must not change active operations")
}

func activeOperationKeys(q *workqueue.WorkQueue) []string {
	q.RLock()
	defer q.RUnlock()
	// activeOps is private to another package. Inspect only its map keys so
	// this regression test does not require a production accessor or unsafe.
	activeOps := reflect.ValueOf(q).Elem().FieldByName("activeOps")
	keys := make([]string, 0, activeOps.Len())
	for _, key := range activeOps.MapKeys() {
		keys = append(keys, key.String())
	}
	return keys
}
