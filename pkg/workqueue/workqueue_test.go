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
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientworkqueue "k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
)

func TestEnqueue(t *testing.T) {
	// Create a WorkQueue using the default rate limiter.
	defaultRateLimiter := DefaultControllerRateLimiter()
	wq := New(defaultRateLimiter)
	t.Cleanup(wq.queue.ShutDown)

	require.NotNil(t, wq)
	require.NotNil(t, wq.queue)

	// Create a context with timeout for processing.
	// use DefaultTypedControllerRateLimiter Base delay: 5ms
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()

	// Test EnqueueRawWithKey
	t.Run("EnqueueRawWithKey", func(t *testing.T) {
		var called int32
		callback := func(ctx context.Context, obj any) error {
			atomic.StoreInt32(&called, 1)
			return nil
		}
		wq.EnqueueRawWithKey("AnyObject", "raw", callback)
		wq.processNextWorkItem(ctx)

		if atomic.LoadInt32(&called) != 1 {
			t.Error("EnqueueRawWithKey callback was not invoked")
		}
	})
	// Test EnqueueWithKey with valid and invalid runtime.Object and  nil callback
	// TODO: Implement a proper claim spec that needs to be processed
	t.Run("EnqueueValid", func(t *testing.T) {
		var called int32
		callback := func(ctx context.Context, obj any) error {
			_, ok := obj.(runtime.Object)
			if !ok {
				t.Errorf("Expected runtime.Object, got %T", obj)
			}
			atomic.StoreInt32(&called, 1)
			return nil
		}
		validObj := &runtime.Unknown{}
		wq.EnqueueWithKey(validObj, "valid", callback)
		wq.processNextWorkItem(ctx)

		if atomic.LoadInt32(&called) != 1 {
			t.Error("EnqueueWithKey callback was not invoked")
		}
	})

	t.Run("EnqueueInvalid", func(t *testing.T) {
		// This input intentionally produces an error. Assert the diagnostic
		// without printing it as an unexplained error in a passing test run.
		state := klog.CaptureState()
		defer state.Restore()
		var logs bytes.Buffer
		klog.SetLogger(textlogger.NewLogger(textlogger.NewConfig(textlogger.Output(&logs))))

		callback := func(ctx context.Context, obj any) error { return nil }
		wq.EnqueueWithKey("NotRuntimeObject", "invalid", callback)
		require.NotContains(t, wq.activeOps, "invalid")
		require.Contains(t, logs.String(), "unexpected object type string: runtime.Object required")
	})

	t.Run("NilCallback", func(t *testing.T) {
		validObj := &runtime.Unknown{}
		wq.EnqueueWithKey(validObj, "nil-callback", nil)
		wq.processNextWorkItem(ctx)
	})
}

func newTestWorkQueue(t *testing.T) *WorkQueue {
	t.Helper()
	q := New(clientworkqueue.NewTypedItemExponentialFailureRateLimiter[any](0, 0))
	t.Cleanup(q.queue.ShutDown)
	return q
}

func TestRepeatedKeyedFailuresDoNotAccumulateRetries(t *testing.T) {
	q := newTestWorkQueue(t)
	ctx := context.Background()
	calls := 0
	fail := func(_ context.Context, obj any) error {
		calls++
		require.Equal(t, 99, obj, "only the latest object should be reconciled")
		return errors.New("persistent failure")
	}
	for round := 0; round < 3; round++ {
		for i := 0; i < 100; i++ {
			q.EnqueueRawWithKey(i, "computedomain/ns/bad", fail)
		}
		require.Equal(t, 1, q.queue.Len(), "updates must coalesce before processing")
		require.Len(t, q.activeOps, 1)
		q.processNextWorkItem(ctx)
		require.Equal(t, round+1, calls)
		require.Equal(t, round+1, q.queue.NumRequeues("computedomain/ns/bad"))
		require.Equal(t, 1, q.queue.Len(), "a failure schedules one retry")
	}
	healthyCalls := 0
	q.EnqueueRawWithKey(nil, "computedomain/other/healthy", func(context.Context, any) error {
		healthyCalls++
		return nil
	})
	q.processNextWorkItem(ctx)
	q.processNextWorkItem(ctx)
	require.Equal(t, 1, healthyCalls)
	require.Len(t, q.activeOps, 1)
}

// Record real exponential delays while making retries immediately ready, so
// backoff tests do not depend on wall-clock sleeps.
type recordingRateLimiter struct {
	clientworkqueue.TypedRateLimiter[any]
	delays []time.Duration
}

func (r *recordingRateLimiter) When(item any) time.Duration {
	r.delays = append(r.delays, r.TypedRateLimiter.When(item))
	return 0
}

func TestUpdatesPreserveBackoff(t *testing.T) {
	limiter := &recordingRateLimiter{
		TypedRateLimiter: clientworkqueue.NewTypedItemExponentialFailureRateLimiter[any](5*time.Millisecond, time.Second),
	}
	q := New(limiter)
	t.Cleanup(q.queue.ShutDown)
	fail := func(context.Context, any) error { return errors.New("persistent failure") }
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		q.EnqueueRawWithKey(i, "key", fail)
		q.processNextWorkItem(ctx)
	}
	require.Equal(t, []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond}, limiter.delays)
	q.EnqueueRawWithKey(nil, "key", func(context.Context, any) error { return nil })
	q.processNextWorkItem(ctx)
	require.Zero(t, q.queue.NumRequeues("key"))
	q.EnqueueRawWithKey(nil, "key", fail)
	q.processNextWorkItem(ctx)
	require.Equal(t, 5*time.Millisecond, limiter.delays[3], "success resets the key's backoff")
}

func TestUpdateDuringReconcile(t *testing.T) {
	tests := map[string]error{
		"obsolete failure": errors.New("old failure"),
		"obsolete success": nil,
	}
	for name, oldErr := range tests {
		t.Run(name, func(t *testing.T) {
			q := newTestWorkQueue(t)
			ctx := context.Background()
			calls := 0
			q.EnqueueRawWithKey(nil, "key", func(context.Context, any) error { return errors.New("initial failure") })
			q.processNextWorkItem(ctx)
			q.EnqueueRawWithKey(nil, "key", func(context.Context, any) error {
				calls++
				for i := 0; i < 100; i++ {
					q.EnqueueRawWithKey(i, "key", func(_ context.Context, obj any) error {
						calls++
						require.Equal(t, 99, obj)
						return nil
					})
				}
				return oldErr
			})
			q.processNextWorkItem(ctx)
			require.Equal(t, 1, calls)
			require.Len(t, q.activeOps, 1, "obsolete results must preserve the new operation")
			require.Equal(t, 1, q.queue.Len(), "in-flight updates schedule one follow-up")
			require.Equal(t, 1, q.queue.NumRequeues("key"), "obsolete results must not change the key's backoff")
			q.processNextWorkItem(ctx)
			require.Equal(t, 2, calls)
			require.Empty(t, q.activeOps)
			require.Zero(t, q.queue.NumRequeues("key"))
		})
	}
}

func TestDelayedRetryAfterSuccessDoesNotReconcileOldObject(t *testing.T) {
	q := newTestWorkQueue(t)
	calls := 0
	q.EnqueueRawWithKey(nil, "key", func(context.Context, any) error {
		calls++
		return nil
	})
	q.processNextWorkItem(context.Background())
	// Simulate a retry that becomes ready after an event already caused success.
	q.queue.Add("key")
	q.processNextWorkItem(context.Background())
	require.Equal(t, 1, calls)
	require.Empty(t, q.activeOps)
	require.Zero(t, q.queue.Len())
	require.Zero(t, q.queue.NumRequeues("key"))
}

func TestEnqueueWithKeyCopiesLatestObject(t *testing.T) {
	q := newTestWorkQueue(t)
	obj := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "first"}}
	callback := func(_ context.Context, actual any) error {
		latest, ok := actual.(*metav1.PartialObjectMetadata)
		require.True(t, ok)
		require.Equal(t, "latest", latest.Name)
		return nil
	}
	q.EnqueueWithKey(obj, "key", callback)
	obj.Name = "latest"
	q.EnqueueWithKey(obj, "key", callback)
	obj.Name = "changed-after-enqueue"
	require.Equal(t, 1, q.queue.Len())
	q.processNextWorkItem(context.Background())
	require.Empty(t, q.activeOps)
}

func TestConcurrentUpdatesDuringReconcile(t *testing.T) {
	q := newTestWorkQueue(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	processed := make(chan any, 1)
	var releaseOnce sync.Once
	q.EnqueueRawWithKey("old", "key", func(context.Context, any) error {
		close(started)
		<-release
		return errors.New("obsolete failure")
	})
	go func() {
		defer close(stopped)
		q.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(release) })
		<-stopped
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("initial reconciliation did not start")
	}
	for i := 0; i < 1000; i++ {
		q.EnqueueRawWithKey(i, "key", func(callbackCtx context.Context, obj any) error {
			select {
			case processed <- obj:
				return nil
			case <-callbackCtx.Done():
				return callbackCtx.Err()
			}
		})
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case obj := <-processed:
		require.Equal(t, 999, obj)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight updates were lost")
	}
}
