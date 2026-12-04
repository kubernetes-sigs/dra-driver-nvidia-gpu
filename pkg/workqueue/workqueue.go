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

package workqueue

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

type WorkQueue struct {
	sync.RWMutex
	queue     workqueue.TypedRateLimitingInterface[any]
	activeOps map[string]*WorkItem
}

type WorkItem struct {
	Key      string
	Object   any
	Callback func(ctx context.Context, obj any) error
}

// Return composite rate limiter that combines both per-item exponential backoff
// and an overall token bucket rate-limiting strategy. It calculates the
// exponential backoff for the individual item (based on its personal retry
// history), checks the global rate against the token bucket, and picks the
// longest delay from either strategy, ensuring that both per-item and overall
// queue health are respected.
func DefaultPrepUnprepRateLimiter() workqueue.TypedRateLimiter[any] {
	return workqueue.NewTypedMaxOfRateLimiter(
		// This is a per-item exponential backoff limiter. Each time an item
		// fails and is retried, the delay grows exponentially starting from the
		// lower value up to the upper bound.
		workqueue.NewTypedItemExponentialFailureRateLimiter[any](250*time.Millisecond, 3000*time.Millisecond),
		// Global (not per-item) rate limiter. Allows up to 5 retries per
		// second, with bursts of up to 10.
		&workqueue.TypedBucketRateLimiter[any]{Limiter: rate.NewLimiter(rate.Limit(5), 10)},
	)
}

func DefaultCDDaemonRateLimiter() workqueue.TypedRateLimiter[any] {
	return NewJitterRateLimiter(workqueue.NewTypedItemExponentialFailureRateLimiter[any](5*time.Millisecond, 6000*time.Millisecond), 0.5)
}

func DefaultControllerRateLimiter() workqueue.TypedRateLimiter[any] {
	return workqueue.DefaultTypedControllerRateLimiter[any]()
}

func New(r workqueue.TypedRateLimiter[any]) *WorkQueue {
	queue := workqueue.NewTypedRateLimitingQueue(r)
	return &WorkQueue{
		queue:     queue,
		activeOps: make(map[string]*WorkItem),
	}
}

func (q *WorkQueue) Run(ctx context.Context) {
	go func() {
		<-ctx.Done()
		q.queue.ShutDown()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		default:
			q.processNextWorkItem(ctx)
		}
	}
}

// EnqueueRawWithKey registers obj to be reconciled by callback under key.
//
// A key carries at most one pending operation. Enqueuing replaces whatever was
// registered for that key, including an operation that has not started yet,
// and it replaces the callback as well as the object. Callers that multiplex
// distinct operations onto one key must therefore keep each of them
// convergent: any one of them may be dropped in favour of a later one.
func (q *WorkQueue) EnqueueRawWithKey(obj any, key string, callback func(ctx context.Context, obj any) error) {
	q.Lock()
	defer q.Unlock()
	q.activeOps[key] = &WorkItem{Key: key, Object: obj, Callback: callback}
	// Queue the key instead of the operation, so that repeated events coalesce
	// and keep the key's retry history. Only failed reconciliations consume
	// retry tokens; a fresh event must not push out the next attempt.
	q.queue.Add(key)
}

func (q *WorkQueue) EnqueueWithKey(obj any, key string, callback func(ctx context.Context, obj any) error) {
	runtimeObj, ok := obj.(runtime.Object)
	if !ok {
		klog.Errorf("unexpected object type %T: runtime.Object required", obj)
		return
	}
	q.EnqueueRawWithKey(runtimeObj.DeepCopyObject(), key, callback)
}

func (q *WorkQueue) processNextWorkItem(ctx context.Context) {
	item, shutdown := q.queue.Get()
	if shutdown {
		return
	}
	defer q.queue.Done(item)

	key, ok := item.(string)
	if !ok {
		klog.Errorf("Unexpected item in queue: %v", item)
		q.queue.Forget(item)
		return
	}

	q.RLock()
	workItem := q.activeOps[key]
	q.RUnlock()
	if workItem == nil {
		// A delayed retry can arrive after a watch event already caused
		// this key to reconcile successfully. Do not replay the old object.
		q.queue.Forget(key)
		return
	}

	attempts := q.queue.NumRequeues(key) + 1
	err := q.reconcile(ctx, workItem)
	q.Lock()
	defer q.Unlock()
	if err != nil {
		// Reconciliation errors are commonly expected and retryable.
		klog.V(1).Infof("Reconcile: %v (attempt %d)", err, attempts)
	}
	if q.activeOps[key] != workItem {
		// Enqueue marked this key dirty while we were reconciling. Done
		// schedules the latest operation. The obsolete result must neither
		// schedule another retry nor reset the key's existing backoff.
		return
	}
	if err != nil {
		q.queue.AddRateLimited(key)
		return
	}
	delete(q.activeOps, key)
	q.queue.Forget(key)
}

func (q *WorkQueue) reconcile(ctx context.Context, workItem *WorkItem) error {
	if workItem.Callback == nil {
		return fmt.Errorf("no callback to process work item: %+v", workItem)
	}
	return workItem.Callback(ctx, workItem.Object)
}
