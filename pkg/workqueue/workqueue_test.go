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
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	clientworkqueue "k8s.io/client-go/util/workqueue"
)

func TestEnqueue(t *testing.T) {
	// Create a WorkQueue using the default rate limiter.
	defaultRateLimiter := DefaultControllerRateLimiter()
	wq := New(defaultRateLimiter)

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
		callback := func(ctx context.Context, obj any) error { return nil }
		wq.EnqueueWithKey("NotRuntimeObject", "invalid", callback)
		require.NotContains(t, wq.activeOps, "invalid")
	})

	t.Run("NilCallback", func(t *testing.T) {
		validObj := &runtime.Unknown{}
		wq.EnqueueWithKey(validObj, "nil-callback", nil)
		wq.processNextWorkItem(ctx)
	})
}

// Initial events are ready immediately; retries remain delayed until a test
// explicitly makes them ready. This avoids sleeps and backoff timing races.
type delayedRetryRateLimiter struct {
	clientworkqueue.TypedRateLimiter[any]
}

func (r delayedRetryRateLimiter) When(item any) time.Duration {
	r.TypedRateLimiter.When(item)
	if r.NumRequeues(item) > 1 {
		return time.Hour
	}
	return 0
}

func TestFailedWorkItemRetry(t *testing.T) {
	const key = "object"
	tests := map[string]struct {
		replacement string
		wantRetry   bool
	}{
		"active item":                   {wantRetry: true},
		"superseded by pending item":    {replacement: "pending"},
		"superseded by successful item": {replacement: "succeeded"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			limiter := delayedRetryRateLimiter{clientworkqueue.NewTypedItemExponentialFailureRateLimiter[any](0, 0)}
			q := New(limiter)
			t.Cleanup(q.queue.ShutDown)
			ctx := context.Background()
			calls := 0
			fail := func(context.Context, any) error {
				calls++
				return errors.New("persistent failure")
			}
			q.EnqueueRawWithKey("old", key, fail)
			item, shutdown := q.queue.Get()
			require.False(t, shutdown)
			q.queue.Done(item)
			q.queue.Add(item)
			q.processNextWorkItem(ctx)
			require.Equal(t, 1, calls)
			require.Equal(t, 2, q.queue.NumRequeues(item))

			if tc.replacement != "" {
				q.EnqueueRawWithKey("new", key, func(context.Context, any) error { return nil })
				if tc.replacement == "succeeded" {
					q.processNextWorkItem(ctx)
					require.NotContains(t, q.activeOps, key)
				}
			}

			// Release the old delayed retry after the replacement has been
			// enqueued or has completed successfully.
			q.queue.Add(item)
			if tc.replacement == "pending" {
				// The replacement is ahead of the retry in the ready queue.
				newItem, stopped := q.queue.Get()
				require.False(t, stopped)
				q.processNextWorkItem(ctx)
				q.queue.Done(newItem)
			} else {
				q.processNextWorkItem(ctx)
			}
			require.Equal(t, 2, calls)
			if tc.wantRetry {
				require.Equal(t, 3, q.queue.NumRequeues(item))
			} else {
				require.Zero(t, q.queue.NumRequeues(item), "obsolete failures must be forgotten")
			}
		})
	}
}

func TestRepeatedKeyedFailuresDoNotAccumulateRetries(t *testing.T) {
	q := New(clientworkqueue.NewTypedItemExponentialFailureRateLimiter[any](0, 0))
	t.Cleanup(q.queue.ShutDown)
	ctx := context.Background()
	fail := func(context.Context, any) error { return errors.New("persistent failure") }

	for i := 0; i < 100; i++ {
		q.EnqueueWithKey(&runtime.Unknown{}, "computedomain/ns/bad", fail)
	}
	for i := 0; i < 100; i++ {
		require.Positive(t, q.queue.Len())
		q.processNextWorkItem(ctx)
	}
	require.Equal(t, 1, q.queue.Len(), "only the latest failure may keep retrying")
	require.Len(t, q.activeOps, 1)

	healthyCalls := 0
	q.EnqueueWithKey(&runtime.Unknown{}, "computedomain/other/healthy", func(context.Context, any) error {
		healthyCalls++
		return nil
	})
	q.processNextWorkItem(ctx) // The one remaining failing item.
	q.processNextWorkItem(ctx) // The unrelated healthy item.
	require.Equal(t, 1, healthyCalls)
	require.Len(t, q.activeOps, 1)
}

func TestSuccessfulObsoleteItemPreservesActiveOperation(t *testing.T) {
	q := New(clientworkqueue.NewTypedItemExponentialFailureRateLimiter[any](0, 0))
	t.Cleanup(q.queue.ShutDown)
	key := "computedomain/ns/object"
	q.EnqueueRawWithKey("old", key, func(context.Context, any) error { return nil })
	q.EnqueueRawWithKey("new", key, func(context.Context, any) error { return nil })
	latest := q.activeOps[key]
	q.processNextWorkItem(context.Background())
	require.Same(t, latest, q.activeOps[key])
	q.processNextWorkItem(context.Background())
	require.Empty(t, q.activeOps)
}
