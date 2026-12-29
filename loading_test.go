// Copyright (c) 2024 Alexey Mayshev and contributors. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package otter

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maypok86/otter/v2/internal/generated/node"
	"github.com/maypok86/otter/v2/internal/xruntime"
	"github.com/maypok86/otter/v2/stats"
)

type errValue struct{}

func (err *errValue) Error() string {
	return "error value"
}

type testLogger struct {
	calls atomic.Uint64
	warns atomic.Uint64
	errs  atomic.Uint64
}

func newTestLogger() *testLogger {
	return &testLogger{}
}

func (l *testLogger) Warn(ctx context.Context, msg string, err error) {
	l.calls.Add(1)
	l.warns.Add(1)
}

func (l *testLogger) Error(ctx context.Context, msg string, err error) {
	l.calls.Add(1)
	l.errs.Add(1)
}

type testLoader[K comparable, V any] struct {
	fn      func(ctx context.Context, key K) (V, error)
	calls   atomic.Uint64
	loads   atomic.Uint64
	reloads atomic.Uint64
}

func newTestLoader[K comparable, V any](fn func(ctx context.Context, key K) (V, error)) *testLoader[K, V] {
	return &testLoader[K, V]{fn: fn}
}

func (tl *testLoader[K, V]) Load(ctx context.Context, key K) (V, error) {
	tl.calls.Add(1)
	tl.loads.Add(1)
	return tl.fn(ctx, key)
}

func (tl *testLoader[K, V]) Reload(ctx context.Context, key K, oldValue V) (V, error) {
	tl.calls.Add(1)
	tl.reloads.Add(1)
	return tl.fn(ctx, key)
}

type testBulkLoader[K comparable, V any] struct {
	fn      func(ctx context.Context, keys []K) (map[K]V, error)
	calls   atomic.Uint64
	loads   atomic.Uint64
	reloads atomic.Uint64
}

func newTestBulkLoader[K comparable, V any](fn func(ctx context.Context, keys []K) (map[K]V, error)) *testBulkLoader[K, V] {
	return &testBulkLoader[K, V]{fn: fn}
}

func (tl *testBulkLoader[K, V]) BulkLoad(ctx context.Context, keys []K) (map[K]V, error) {
	tl.calls.Add(1)
	tl.loads.Add(1)
	return tl.fn(ctx, keys)
}

func (tl *testBulkLoader[K, V]) BulkReload(ctx context.Context, keys []K, oldValues []V) (map[K]V, error) {
	tl.calls.Add(1)
	tl.reloads.Add(1)
	return tl.fn(ctx, keys)
}

func TestCache_GetPanic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		panicValue       any
		wrappedErrorType bool
	}{
		{
			name:             "PanicError wraps non-error type",
			panicValue:       &xruntime.PanicError{Value: "string value"},
			wrappedErrorType: false,
		},
		{
			name:             "PanicError wraps error type",
			panicValue:       &xruntime.PanicError{Value: new(errValue)},
			wrappedErrorType: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
				panic(tt.panicValue)
			})

			ctx := context.Background()
			size := 100
			statsCounter := stats.NewCounter()
			c := Must(&Options[int, int]{
				MaximumSize:      size,
				StatsRecorder:    statsCounter,
				ExpiryCalculator: ExpiryWriting[int, int](5 * time.Minute),
			})

			k1 := 1
			var recovered any

			func() {
				defer func() {
					recovered = recover()
				}()

				_, _ = c.Get(ctx, k1, tl)
			}()

			if recovered == nil {
				t.Fatal("expected a non-nil panic value")
			}

			err, ok := recovered.(error)
			if !ok {
				t.Fatalf("recovered non-error type: %T", recovered)
			}

			if !errors.Is(err, new(errValue)) && tt.wrappedErrorType {
				t.Fatalf("unexpected wrapped error type %T; want %T", err, new(errValue))
			}

			if c.cache.singleflight.getCall(k1) != nil {
				t.Fatal("the call should be deleted even in case of panic")
			}
			if c.EstimatedSize() > 0 {
				t.Fatal("the cache should be empty after panic")
			}
		})
	}
}

func TestCache_BulkGetPanic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		panicValue       any
		wrappedErrorType bool
	}{
		{
			name:             "PanicError wraps non-error type",
			panicValue:       &xruntime.PanicError{Value: "string value"},
			wrappedErrorType: false,
		},
		{
			name:             "PanicError wraps error type",
			panicValue:       &xruntime.PanicError{Value: new(errValue)},
			wrappedErrorType: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
				panic(tt.panicValue)
			})

			ctx := context.Background()
			size := 100
			statsCounter := stats.NewCounter()
			c := Must(&Options[int, int]{
				MaximumSize:      size,
				ExpiryCalculator: ExpiryWriting[int, int](5 * time.Minute),
				StatsRecorder:    statsCounter,
			})

			ks := []int{1, 2}
			var recovered any

			func() {
				defer func() {
					recovered = recover()
				}()

				_, _ = c.BulkGet(ctx, ks, tl)
			}()

			if recovered == nil {
				t.Fatal("expected a non-nil panic value")
			}

			err, ok := recovered.(error)
			if !ok {
				t.Fatalf("recovered non-error type: %T", recovered)
			}

			if !errors.Is(err, new(errValue)) && tt.wrappedErrorType {
				t.Fatalf("unexpected wrapped error type %T; want %T", err, new(errValue))
			}

			for _, k := range ks {
				if c.cache.singleflight.getCall(k) != nil {
					t.Fatal("calls should be deleted even in case of panic")
				}
			}
			if c.EstimatedSize() > 0 {
				t.Fatal("the cache should be empty after panic")
			}
		})
	}
}

func TestCache_GetWithSuccessLoad(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: withRoom, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 100, nil
		})
		for i := 0; i < 2; i++ {
			v, err := cc.cache.Get(absentKey, tl)
			require.NoError(t, err)
			require.Equal(t, 100, v)
		}
		cc.requireValue(t, absentKey, 100)
		require.Equal(t, len(cc.original)+1, cc.cache.EstimatedSize())
		require.Equal(t, uint64(1), tl.loads.Load())
		require.Zero(t, tl.reloads.Load())

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(1), snapshot.Hits)
		require.Equal(t, uint64(1), snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		require.Zero(t, snapshot.LoadFailures)
	})
}

func TestCache_GetCoalescesConcurrentLoads(t *testing.T) {
	t.Parallel()

	// A thundering herd of first-time Gets for the same missing key must
	// collapse to exactly one load. otter coalesces callers that overlap an
	// in-flight load; the hazard is the load-completion boundary, where a
	// caller can win a just-freed single-flight slot, miss the value that has
	// not yet been published, and start a redundant second load. group.finish
	// publishes the value before freeing the slot, and Get re-checks the map
	// after winning the slot, so winning implies the value is visible and no
	// second load occurs.
	ctx := context.Background()
	c := Must(&Options[int, int]{MaximumSize: 1000})

	const (
		concurrency = 64
		rounds      = 50
	)
	for round := range rounds {
		key := round // a fresh missing key each round, so every Get is a load
		tl := newTestLoader[int, int](func(_ context.Context, k int) (int, error) {
			return k * 10, nil
		})
		var wg sync.WaitGroup
		wg.Add(concurrency)
		for range concurrency {
			go func() {
				defer wg.Done()
				v, err := c.Get(ctx, key, tl)
				require.NoError(t, err)
				require.Equal(t, key*10, v)
			}()
		}
		wg.Wait()
		require.Equalf(t, uint64(1), tl.loads.Load(),
			"round %d: concurrent first-time loads for the same key must coalesce to one", round)
	}
}

func TestCache_GetDoesNotOverwriteConcurrentSet(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c := Must(&Options[int, int]{})
	for key := range 10_000 {
		setDone := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.Set(key, 1)
			close(setDone)
		}()
		go func() {
			defer wg.Done()
			_, _ = c.Get(ctx, key, LoaderFunc[int, int](func(context.Context, int) (int, error) {
				<-setDone
				return 2, nil
			}))
		}()
		wg.Wait()
		v, _ := c.GetIfPresent(key)
		require.Equalf(t, 1, v, "key %d: a load overwrote a Set that returned before the load did", key)
	}
}

func TestCache_GetWithNotFoundLoad(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: withRoom, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 100, nil
		})
		for i := 0; i < 2; i++ {
			v, err := cc.cache.Get(absentKey, tl)
			require.NoError(t, err)
			require.Equal(t, 100, v)
		}

		cc.cache.Invalidate(absentKey)
		someErr := fmt.Errorf("olololo: %w", ErrNotFound)
		v, err := cc.cache.Get(absentKey, newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, someErr
		}))
		require.Equal(t, someErr, err)
		require.Zero(t, v)
		cc.requireValue(t, absentKey, 0)
		require.Equal(t, len(cc.original), cc.cache.EstimatedSize())

		// a key that is not found is a successful load
		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(1), snapshot.Hits)
		require.Equal(t, uint64(2), snapshot.Misses)
		require.Equal(t, uint64(2), snapshot.LoadSuccesses)
		require.Zero(t, snapshot.LoadFailures)
		cc.run()
		cc.requireDeletions(t, DeletionEvent[int, int]{Key: absentKey, Value: 100, Cause: CauseInvalidation})
	})
}

// A Get of an entry due for refresh returns the current value and reloads it with a context of its
// own, which the caller's cancellation does not reach.
func TestCache_GetWithSuccessRefresh(t *testing.T) {
	t.Parallel()

	// Only a refresh time computed from the last write is moved by the writes.
	spec := cacheSpec{refresh: []refreshKind{refreshWriting}, population: withRoom, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.cache.Set(absentKey, 100)
		cc.advance(specRefresh + time.Second)
		tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 101, ctx.Err()
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		v, err := cc.cache.GetContext(ctx, absentKey, tl)
		require.NoError(t, err)
		require.Equal(t, 100, v)
		cc.run()
		cc.requireValue(t, absentKey, 101)

		// a write moves the refresh time
		cc.cache.Set(absentKey, 100)
		v, err = cc.cache.Get(absentKey, tl)
		require.NoError(t, err)
		require.Equal(t, 100, v)
		cc.run()
		cc.requireValue(t, absentKey, 100)
		require.Zero(t, tl.loads.Load())
		require.Equal(t, uint64(1), tl.reloads.Load())

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(2), snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		cc.requireDeletions(t,
			DeletionEvent[int, int]{Key: absentKey, Value: 100, Cause: CauseReplacement},
			DeletionEvent[int, int]{Key: absentKey, Value: 101, Cause: CauseReplacement},
		)
	})
}

// A refresh that does not find the key removes the entry.
func TestCache_GetWithNotFoundRefresh(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{refresh: withRefresh, population: withRoom, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.cache.Set(absentKey, 100)
		cc.advance(specRefresh + time.Second)
		someErr := fmt.Errorf("olololo: %w", ErrNotFound)
		tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, someErr
		})

		v, err := cc.cache.Get(absentKey, tl)
		require.NoError(t, err)
		require.Equal(t, 100, v)
		cc.run()
		cc.requireValue(t, absentKey, 0)
		require.Zero(t, tl.loads.Load())
		require.Equal(t, uint64(1), tl.reloads.Load())

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(1), snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		cc.requireDeletions(t, DeletionEvent[int, int]{Key: absentKey, Value: 100, Cause: CauseInvalidation})
	})
}

// Refresh loads an absent key and reloads a present one, with a context of its own, and records
// neither a hit nor a miss.
func TestCache_Refresh(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{refresh: withRefresh, population: withRoom}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		tl1 := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 100, ctx.Err()
		})
		tl2 := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 101, ctx.Err()
		})

		// The caller's context is cancelled before the refresh runs, and stays cancelled for the
		// next one: the loader gets a context of its own and still loads.
		ctx, cancel := context.WithCancel(context.Background())
		ch := cc.cache.RefreshContext(ctx, absentKey, tl1)
		cancel()
		// the refresh is queued on the executor
		cc.requireValue(t, absentKey, 0)
		cc.run()
		r := <-ch
		require.NoError(t, r.Err)
		require.Equal(t, 100, r.Value)
		cc.requireValue(t, absentKey, 100)

		ch = cc.cache.RefreshContext(ctx, absentKey, tl2)
		cc.run()
		r = <-ch
		require.NoError(t, r.Err)
		require.Equal(t, 101, r.Value)
		cc.requireValue(t, absentKey, 101)

		require.Equal(t, uint64(1), tl1.loads.Load())
		require.Zero(t, tl1.reloads.Load())
		require.Zero(t, tl2.loads.Load())
		require.Equal(t, uint64(1), tl2.reloads.Load())
		snapshot := cc.stats.Snapshot()
		require.Zero(t, snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(2), snapshot.LoadSuccesses)
		cc.requireDeletions(t, DeletionEvent[int, int]{Key: absentKey, Value: 100, Cause: CauseReplacement})
	})
}

// The keys of the bulk tests: nine distinct ones, with duplicates, that fit in an empty cache,
// none of them 0, which requireValue takes for an absent value; and the keys among them that a
// test writes, or keeps fresh, before the bulk call.
var (
	bulkKeys   = []int{10, 11, 11, 12, 13, 15, 16, 17, 18, 13, 19}
	bulkUnique = slices.Compact(slices.Sorted(slices.Values(bulkKeys)))
	bulkFresh  = map[int]bool{10: true, 13: true, 17: true}
)

func TestCache_BulkGetWithSuccessLoad(t *testing.T) {
	t.Parallel()

	forEachSpec(t, cacheSpec{executor: allExecutors}, func(t *testing.T, cc *cacheContext) {
		tl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			m := make(map[int]int, len(keys))
			for _, k := range keys {
				m[k] = k + 100
			}
			return m, nil
		})
		want := make(map[int]int, len(bulkUnique))
		for _, k := range bulkUnique {
			want[k] = k + 100
		}
		for k := range bulkFresh {
			cc.cache.Set(k, k)
			want[k] = k
		}

		res, err := cc.cache.BulkGet(bulkKeys, tl)
		require.NoError(t, err)
		require.Equal(t, want, res)
		require.Equal(t, len(bulkUnique), cc.cache.EstimatedSize())
		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(len(bulkFresh)), snapshot.Hits)
		require.Equal(t, uint64(len(bulkUnique)-len(bulkFresh)), snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)

		res, err = cc.cache.BulkGet([]int{10}, tl)
		require.NoError(t, err)
		require.Equal(t, map[int]int{10: 10}, res)
		require.Equal(t, uint64(len(bulkFresh)+1), cc.stats.Snapshot().Hits)
		require.Equal(t, uint64(1), tl.loads.Load())
		require.Zero(t, tl.reloads.Load())
	})
}

func TestCache_BulkGetCoalescesConcurrentLoads(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c := Must(&Options[int, int]{MaximumSize: 1000})

	const (
		concurrency = 64
		rounds      = 50
	)
	for round := range rounds {
		key := round
		tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
			return map[int]int{key: key * 10}, nil
		})
		var wg sync.WaitGroup
		wg.Add(concurrency)
		for range concurrency {
			go func() {
				defer wg.Done()
				res, err := c.BulkGet(ctx, []int{key}, tbl)
				require.NoError(t, err)
				require.Equal(t, key*10, res[key])
			}()
		}
		wg.Wait()
		require.Equalf(t, uint64(1), tbl.loads.Load(),
			"round %d: concurrent first-time bulk loads for the same key must coalesce to one", round)
	}
}

// A BulkGet of entries due for refresh returns the current values and reloads only the stale ones,
// with a context of its own.
func TestCache_BulkGetWithSuccessRefresh(t *testing.T) {
	t.Parallel()

	// Only a refresh time computed from the last write is moved by the writes.
	spec := cacheSpec{refresh: []refreshKind{refreshWriting}, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		for _, k := range bulkUnique {
			cc.cache.Set(k, k)
		}
		cc.advance(specRefresh + time.Second)
		var events []DeletionEvent[int, int]
		for k := range bulkFresh {
			cc.cache.Set(k, k)
			events = append(events, DeletionEvent[int, int]{Key: k, Value: k, Cause: CauseReplacement})
		}
		tl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			m := make(map[int]int, len(keys))
			for _, k := range keys {
				if bulkFresh[k] {
					t.Errorf("a fresh key is reloaded: %d", k)
				}
				m[k] = k + 100
			}
			return m, ctx.Err()
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := cc.cache.BulkGetContext(ctx, bulkKeys, tl)
		require.NoError(t, err)
		for k, v := range res {
			require.Equal(t, k, v)
		}
		cc.run()
		for _, k := range bulkUnique {
			if bulkFresh[k] {
				cc.requireValue(t, k, k)
				continue
			}
			cc.requireValue(t, k, k+100)
			events = append(events, DeletionEvent[int, int]{Key: k, Value: k, Cause: CauseReplacement})
		}
		require.Equal(t, len(bulkUnique), cc.cache.EstimatedSize())
		require.Zero(t, tl.loads.Load())
		require.Equal(t, uint64(1), tl.reloads.Load())

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(len(bulkUnique)), snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		cc.requireDeletionsByKey(t, events...)
	})
}

// A bulk refresh that leaves a key out of its result removes that key's entry.
func TestCache_BulkGetWithNotFoundRefresh(t *testing.T) {
	t.Parallel()

	const notFound = 13
	keys := []int{10, 11, 12, notFound}
	spec := cacheSpec{refresh: withRefresh, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		for _, k := range keys {
			cc.cache.Set(k, k)
		}
		cc.advance(specRefresh + time.Second)
		tl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			m := make(map[int]int, len(keys))
			for _, k := range keys {
				if k != notFound {
					m[k] = k + 100
				}
			}
			return m, nil
		})

		res, err := cc.cache.BulkGet(keys, tl)
		require.NoError(t, err)
		for k, v := range res {
			require.Equal(t, k, v)
		}
		cc.run()
		events := make([]DeletionEvent[int, int], 0, len(keys))
		for _, k := range keys {
			if k == notFound {
				cc.requireValue(t, k, 0)
				events = append(events, DeletionEvent[int, int]{Key: k, Value: k, Cause: CauseInvalidation})
				continue
			}
			cc.requireValue(t, k, k+100)
			events = append(events, DeletionEvent[int, int]{Key: k, Value: k, Cause: CauseReplacement})
		}
		require.Equal(t, len(keys)-1, cc.cache.EstimatedSize())

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(len(keys)), snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		cc.requireDeletionsByKey(t, events...)
	})
}

func TestCache_BulkGetWithFakeCall(t *testing.T) {
	t.Parallel()

	size := 100

	fake := 3
	keys := []int{0, 1, 2}

	ctx := context.Background()
	statsCounter := stats.NewCounter()
	var (
		mutex sync.Mutex
		wg    sync.WaitGroup
	)
	m := make(map[DeletionCause]int)
	fs := &fakeSource{}
	wg.Add(len(keys))
	c := Must(&Options[int, int]{
		MaximumSize:   size,
		StatsRecorder: statsCounter,
		Clock:         fs,
		Executor: func(fn func()) {
			fn()
		},
		RefreshCalculator: RefreshWriting[int, int](time.Minute),
		OnDeletion: func(e DeletionEvent[int, int]) {
			mutex.Lock()
			m[e.Cause]++
			mutex.Unlock()
			wg.Done()
		},
	})

	for _, k := range keys {
		c.Set(k, k)
	}

	v, ok := c.GetIfPresent(fake)
	require.False(t, ok)
	require.Zero(t, v)

	fs.Sleep(time.Minute + time.Microsecond)
	tl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		m := make(map[int]int, len(keys))
		for _, k := range keys {
			m[k] = k + 100
		}
		m[fake] = fake + 100
		return m, nil
	})

	res, err := c.BulkGet(ctx, keys, tl)
	if err != nil {
		t.Fatalf("BulkGet error = %v", err)
	}

	for k, v := range res {
		require.NotEqual(t, fake, k)
		if v != k {
			t.Fatalf("value should be equal to key. key: %v, value: %v", k, v)
		}
	}
	for _, k := range keys {
		v, ok := c.GetIfPresent(k)
		require.True(t, ok)
		require.Equal(t, k+100, v)
	}
	v, ok = c.GetIfPresent(fake)
	require.True(t, ok)
	require.Equal(t, fake+100, v)

	if c.EstimatedSize() != len(keys)+1 {
		t.Fatalf("the cache should only contain unique keys")
	}

	c.CleanUp()

	snapshot := statsCounter.Snapshot()
	if snapshot.Hits != uint64(2*len(keys)+1) ||
		snapshot.Misses != 1 ||
		snapshot.Loads() != 1 ||
		snapshot.LoadSuccesses != 1 {
		t.Fatalf("statistics are not recorded correctly. snapshot: %v", snapshot)
	}

	wg.Wait()
	mutex.Lock()
	defer mutex.Unlock()

	require.Len(t, m, 1)
	require.Equal(t, m[CauseReplacement], len(keys))
}

// splitBulkLoader loads and reloads with different functions, so that a test can tell which keys
// the cache loads and which it reloads.
type splitBulkLoader struct {
	load, reload   func(ctx context.Context, keys []int) (map[int]int, error)
	loads, reloads atomic.Uint64
}

func (l *splitBulkLoader) BulkLoad(ctx context.Context, keys []int) (map[int]int, error) {
	l.loads.Add(1)
	return l.load(ctx, keys)
}

func (l *splitBulkLoader) BulkReload(ctx context.Context, keys, _ []int) (map[int]int, error) {
	l.reloads.Add(1)
	return l.reload(ctx, keys)
}

// BulkRefresh loads the absent keys and reloads the present ones, with a context of its own, and
// records neither hits nor misses.
func TestCache_BulkRefresh(t *testing.T) {
	t.Parallel()

	forEachSpec(t, cacheSpec{refresh: withRefresh}, func(t *testing.T, cc *cacheContext) {
		events := make([]DeletionEvent[int, int], 0, len(bulkFresh))
		for k := range bulkFresh {
			cc.cache.Set(k, k+1)
			events = append(events, DeletionEvent[int, int]{Key: k, Value: k + 1, Cause: CauseReplacement})
		}
		// the absent keys are loaded and the present ones reloaded, each once
		load := func(present bool) func(ctx context.Context, keys []int) (map[int]int, error) {
			return func(ctx context.Context, keys []int) (map[int]int, error) {
				m := make(map[int]int, len(keys))
				for _, k := range keys {
					require.Equal(t, present, bulkFresh[k], "key %d", k)
					m[k] = k + 100
				}
				return m, ctx.Err()
			}
		}
		tl := &splitBulkLoader{load: load(false), reload: load(true)}

		// the caller's context is cancelled, but the bulk loader gets a context of its own
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ch := cc.cache.BulkRefreshContext(ctx, bulkKeys, tl)
		// the refresh is queued on the executor
		for _, k := range bulkUnique {
			if bulkFresh[k] {
				cc.requireValue(t, k, k+1)
			} else {
				cc.requireValue(t, k, 0)
			}
		}
		cc.run()
		results := <-ch
		got := make(map[int]int, len(results))
		for _, r := range results {
			require.NoError(t, r.Err)
			got[r.Key] = r.Value
		}
		for _, k := range bulkUnique {
			require.Equal(t, k+100, got[k])
			cc.requireValue(t, k, k+100)
		}
		require.Equal(t, len(bulkUnique), cc.cache.EstimatedSize())
		require.Equal(t, uint64(1), tl.loads.Load())
		require.Equal(t, uint64(1), tl.reloads.Load())

		snapshot := cc.stats.Snapshot()
		require.Zero(t, snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(2), snapshot.LoadSuccesses)
		cc.requireDeletionsByKey(t, events...)
	})
}

func TestCache_BulkRefreshResults(t *testing.T) {
	t.Parallel()

	size := 100

	keys := []int{0, 1, 2}
	keySet := make(map[int]bool, len(keys))
	for _, k := range keys {
		keySet[k] = true
	}
	toLoad := 0

	statsCounter := stats.NewCounter()
	c := Must(&Options[int, int]{
		MaximumSize:   size,
		StatsRecorder: statsCounter,
		Executor: func(fn func()) {
			fn()
		},
		RefreshCalculator: RefreshWriting[int, int](time.Hour),
	})

	for _, k := range keys {
		if k == toLoad {
			continue
		}
		c.Set(k, k)
	}
	c.CleanUp()

	// The Get starts loading toLoad first, so BulkRefresh finds its call and waits for it. The
	// bulk reload of the other keys lets the Get's load finish.
	ctx := context.Background()
	loadStarted := make(chan struct{})
	waitLoad := make(chan struct{})
	tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
		if key == toLoad {
			close(loadStarted)
			<-waitLoad
			return key + 101, nil
		}
		panic("not valid key")
	})
	btl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		m := make(map[int]int, len(keys))
		for _, k := range keys {
			m[k] = k + 100
		}
		waitLoad <- struct{}{}
		return m, nil
	})

	getDone := make(chan struct{})
	go func() {
		defer close(getDone)
		v, err := c.Get(ctx, toLoad, tl)
		require.NoError(t, err)
		require.Equal(t, toLoad+101, v)
	}()
	<-loadStarted

	results := <-c.BulkRefresh(ctx, keys, btl)
	<-getDone

	require.Equal(t, len(keys), len(results))
	for _, r := range results {
		require.True(t, keySet[r.Key])
		require.NoError(t, r.Err)
		if r.Key == toLoad {
			require.Equal(t, r.Key+101, r.Value)
		} else {
			require.Equal(t, r.Key+100, r.Value)
		}
	}

	for _, k := range keys {
		v, ok := c.GetIfPresent(k)
		require.True(t, ok)
		if k == toLoad {
			require.Equal(t, k+101, v)
		} else {
			require.Equal(t, k+100, v)
		}
	}

	if c.EstimatedSize() != 3 {
		t.Fatalf("the cache should only contain unique keys")
	}

	if tl.reloads.Load() != 1 && tl.loads.Load() != 1 {
		t.Fatalf("not valid loader stats. loads = %v, reloads = %v", tl.loads.Load(), tl.reloads.Load())
	}

	snapshot := statsCounter.Snapshot()
	if snapshot.Hits != 3 ||
		snapshot.Misses != 1 ||
		snapshot.Loads() != 2 ||
		snapshot.LoadSuccesses != 2 {
		t.Fatalf("statistics are not recorded correctly. snapshot: %v", snapshot)
	}
}

func TestCache_GetWithFailedLoad(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: withRoom, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		someErr := errors.New("some error")
		v, err := cc.cache.Get(absentKey, newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, someErr
		}))
		require.Equal(t, someErr, err)
		require.Zero(t, v)

		v, err = cc.cache.Get(absentKey, newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, ErrNotFound
		}))
		require.Equal(t, ErrNotFound, err)
		require.Zero(t, v)
		cc.requireValue(t, absentKey, 0)
		require.Equal(t, len(cc.original), cc.cache.EstimatedSize())

		snapshot := cc.stats.Snapshot()
		require.Zero(t, snapshot.Hits)
		require.Equal(t, uint64(2), snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		require.Equal(t, uint64(1), snapshot.LoadFailures)
	})
}

// A failed refresh keeps the entry and logs the error; a later refresh that does not find the key
// removes it.
func TestCache_GetWithFailedRefresh(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{refresh: withRefresh, population: withRoom, executor: allExecutors, logs: true}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.cache.Set(absentKey, 100)
		cc.advance(specRefresh + time.Second)
		someErr := errors.New("some error")
		v, err := cc.cache.Get(absentKey, newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, someErr
		}))
		require.NoError(t, err)
		require.Equal(t, 100, v)
		cc.run()
		cc.requireValue(t, absentKey, 100)
		cc.requireLogged(t, 1)

		v, err = cc.cache.Get(absentKey, newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, ErrNotFound
		}))
		require.NoError(t, err)
		require.Equal(t, 100, v)
		cc.run()
		cc.requireValue(t, absentKey, 0)
		cc.requireLogged(t, 1)

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(2), snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Equal(t, uint64(1), snapshot.LoadSuccesses)
		require.Equal(t, uint64(1), snapshot.LoadFailures)
		cc.requireDeletions(t, DeletionEvent[int, int]{Key: absentKey, Value: 100, Cause: CauseInvalidation})
	})
}

func TestCache_BulkGetWithFailedLoad(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	size := 100
	statsCounter := stats.NewCounter()
	c := Must(&Options[int, int]{
		MaximumSize:      size,
		StatsRecorder:    statsCounter,
		ExpiryCalculator: ExpiryWriting[int, int](5 * time.Minute),
	})

	ks := []int{0, 1}
	someErr := errors.New("some error")
	tbl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		return nil, someErr
	})

	_, err := c.BulkGet(ctx, ks, tbl)
	if err != someErr {
		t.Fatalf("BulkGet error = %v; want someErr %v", err, someErr)
	}

	ch := make(chan struct{})
	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
			ch <- struct{}{}
			ch <- struct{}{}
			return 0, someErr
		})
		_, err := c.Get(ctx, 0, tl)
		if err != someErr {
			t.Errorf("Get error = %v; want someErr %v", err, someErr)
			return
		}
	}()
	tbl = newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		<-ch
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = k + 100
		}
		return res, nil
	})
	<-ch
	res, err := c.BulkGet(ctx, ks, tbl)
	if err.Error() != someErr.Error() {
		t.Fatalf("BulkGet error = %v; want %v", err, someErr)
	}
	if len(res) != 1 {
		t.Fatal("result should contain only key = 1")
	}

	wg.Wait()

	snapshot := statsCounter.Snapshot()
	if snapshot.Hits > 0 ||
		snapshot.Misses != 5 ||
		snapshot.Loads() != 3 ||
		snapshot.LoadSuccesses != 1 ||
		snapshot.LoadFailures != 2 {
		t.Fatalf("statistics are not recorded correctly. snapshot: %v", snapshot)
	}
}

// A failed bulk refresh keeps the entries and logs the error once.
func TestCache_BulkGetWithFailedRefresh(t *testing.T) {
	t.Parallel()

	keys := []int{10, 11}
	spec := cacheSpec{refresh: withRefresh, executor: allExecutors, logs: true}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		for _, k := range keys {
			cc.cache.Set(k, k)
		}
		cc.advance(specRefresh + time.Second)
		someErr := errors.New("some error")
		tbl := newTestBulkLoader[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			return nil, someErr
		})

		res, err := cc.cache.BulkGet(keys, tbl)
		require.NoError(t, err)
		require.Equal(t, map[int]int{10: 10, 11: 11}, res)
		cc.run()
		for _, k := range keys {
			cc.requireValue(t, k, k)
		}
		cc.requireLogged(t, 1)

		snapshot := cc.stats.Snapshot()
		require.Equal(t, uint64(len(keys)), snapshot.Hits)
		require.Zero(t, snapshot.Misses)
		require.Zero(t, snapshot.LoadSuccesses)
		require.Equal(t, uint64(1), snapshot.LoadFailures)
		cc.requireDeletions(t)
	})
}

func TestCache_GetWithSuppressedLoad(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	size := 100
	statsCounter := stats.NewCounter()
	c := Must(&Options[int, int]{
		MaximumSize:      size,
		StatsRecorder:    statsCounter,
		ExpiryCalculator: ExpiryWriting[int, int](5 * time.Minute),
	})

	k1 := 1
	v1 := 100
	var wg1, wg2 sync.WaitGroup
	ch := make(chan int, 1)
	var calls atomic.Int32
	tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
		if calls.Add(1) == 1 {
			// First invocation.
			wg1.Done()
		}
		v := <-ch
		ch <- v // pump; make available for any future calls

		time.Sleep(10 * time.Millisecond) // let more goroutines enter Load

		return v, nil
	})

	const n = 10
	wg1.Add(1)
	for i := 0; i < n; i++ {
		wg1.Add(1)
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			wg1.Done()
			v, err := c.Get(ctx, k1, tl)
			if err != nil {
				t.Errorf("Get error: %v", err)
				return
			}
			if v != v1 {
				t.Errorf("Get = %v; want %q", v, v1)
			}
		}()
	}
	wg1.Wait()
	// At least one goroutine is in loader now and all of them have at
	// least reached the line before the Loader.Load.
	ch <- v1
	wg2.Wait()
	if got := calls.Load(); got <= 0 || got >= n {
		t.Fatalf("number of calls = %d; want over 0 and less than %d", got, n)
	}

	if e, ok := c.GetEntryQuietly(k1); c.EstimatedSize() != 1 || ok && e.Value != v1 {
		t.Fatalf("the cache should only contain the key = %v", k1)
	}

	// wg1 only shows that a goroutine is about to call Get. One descheduled for longer than the
	// load calls Get after the value is stored and records a hit, so only the total is exact.
	snapshot := statsCounter.Snapshot()
	if snapshot.Hits+snapshot.Misses != n ||
		snapshot.Misses < 1 ||
		snapshot.Loads() != 1 ||
		snapshot.LoadSuccesses != 1 {
		t.Fatalf("statistics are not recorded correctly. snapshot: %v", snapshot)
	}
}

func TestCache_ConcurrentGetAndSet(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	size := 100
	statsCounter := stats.NewCounter()
	c := Must(&Options[int, int]{
		MaximumSize:      size,
		StatsRecorder:    statsCounter,
		ExpiryCalculator: ExpiryWriting[int, int](5 * time.Minute),
	})

	ch := make(chan struct{})
	wg := sync.WaitGroup{}
	k1 := 1
	v1 := 100
	v2 := 101
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- struct{}{}
		c.Set(k1, v1)
		ch <- struct{}{}
	}()
	tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
		<-ch
		<-ch
		return v2, nil
	})
	v, err := c.Get(ctx, k1, tl)
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	if v != v1 {
		t.Fatalf("Get is not linerazable. want = %v, got = %v", v1, v)
	}

	e, ok := c.GetEntryQuietly(k1)
	require.True(t, ok)
	require.Equal(t, v1, e.Value)

	wg.Wait()

	snapshot := statsCounter.Snapshot()
	if snapshot.Hits != 0 ||
		snapshot.Misses != 1 ||
		snapshot.Loads() != 1 ||
		snapshot.LoadSuccesses != 1 {
		t.Fatalf("statistics are not recorded correctly. snapshot: %v", snapshot)
	}
}

func TestCache_ConcurrentLoadingAndInvalidate(t *testing.T) {
	t.Parallel()

	c := Must[int, int](&Options[int, int]{})

	key := 10
	value := key + 100
	ctx := context.Background()

	done := make(chan struct{})
	inv := make(chan struct{})
	var calls atomic.Uint64
	loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		firstCall := calls.Add(1) == 1
		if firstCall {
			done <- struct{}{}
		}
		time.Sleep(10 * time.Millisecond) // let more goroutines enter Load
		if firstCall {
			<-inv
		}
		return value, nil
	})

	var wg sync.WaitGroup
	goroutines := 10
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()

			v, err := c.Get(ctx, key, loader)
			require.NoError(t, err)
			require.Equal(t, value, v)
		}()
	}

	<-done
	// concurrent loading and invalidate
	c.Invalidate(key)
	inv <- struct{}{}

	wg.Wait()

	hasKey := c.has(key)
	if calls.Load() == 1 {
		require.False(t, hasKey)
	} else {
		require.True(t, hasKey)
	}
}

// Evicting an expired entry while a Get loads its new value must not cancel the load: the loaded
// value is stored, and the next read finds it (#188).
func TestCache_EvictionDoesNotCancelInFlightLoad(t *testing.T) {
	t.Parallel()

	clock := newNonTickingClock()
	// Maintenance waits for the gate, so that it evicts the expired entry only after the load
	// has started.
	gate := make(chan struct{})
	c := Must(&Options[int, int]{
		Clock:            clock,
		ExpiryCalculator: ExpiryWriting[int, int](time.Second),
		Executor: func(fn func()) {
			go func() {
				<-gate
				fn()
			}()
		},
	})
	c.Set(1, 1)
	clock.Sleep(2 * time.Second)

	started := make(chan struct{})
	release := make(chan struct{})
	type result struct {
		value int
		err   error
	}
	done := make(chan result, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			close(started)
			<-release
			return 2, nil
		}))
		done <- result{value: v, err: err}
	}()
	<-started

	close(gate)
	c.CleanUp()
	close(release)

	res := <-done
	require.NoError(t, res.err)
	require.Equal(t, 2, res.value)
	v, ok := c.GetIfPresent(1)
	require.True(t, ok, "the loaded value was not stored")
	require.Equal(t, 2, v)
}

// Get returns the value it found, not the one its own refresh wrote: the refresh may update the
// node in place before Get reads it (here with a synchronous executor).
func TestCache_GetReturnsValueBeforeInPlaceRefresh(t *testing.T) {
	t.Parallel()

	fs := &fakeSource{}
	c := Must(&Options[int, string]{
		MaximumSize: 10,
		Clock:       fs,
		Executor: func(fn func()) {
			fn()
		},
		RefreshCalculator: RefreshWriting[int, string](time.Minute),
	})
	c.Set(1, "a")
	c.Set(1, "b") // boxes the node, so that the refresh is applied in place

	fs.Sleep(2 * time.Minute)
	loader := LoaderFunc[int, string](func(ctx context.Context, key int) (string, error) {
		return "c", nil
	})
	v, err := c.Get(context.Background(), 1, loader)
	require.NoError(t, err)
	require.Equal(t, "b", v)

	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, "c", v)
}

// Evicting a node that was already replaced must not discard the refresh of the node that
// replaced it: the policy can pick the stale node as a victim before the replacement's update
// task is replayed.
func TestCache_StaleEvictionKeepsRefreshOfCurrentValue(t *testing.T) {
	t.Parallel()

	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%v", stale), func(t *testing.T) {
			t.Parallel()

			c := Must(&Options[int, string]{
				MaximumSize:       2,
				RefreshCalculator: RefreshWriting[int, string](time.Hour),
			})
			ci := c.cache
			c.Set(1, "a") // a string is kept inline, so the next write replaces the node
			c.Set(2, "x")
			c.CleanUp()
			n1 := ci.hashmap.Get(1)
			require.True(t, n1.InMainProbation())

			ci.evictionMutex.Lock()
			ci.drainReadBuffer()
			ci.drainWriteBuffer()
			c.Set(3, "y")
			ci.drainWriteBuffer() // over the maximum now: 3 entries for 2

			// The write replaces n1 after the drain, so its update task stays in the buffer and
			// the retired n1 is still the first victim.
			c.Set(1, "b")
			require.True(t, n1.IsRetired())
			require.Equal(t, n1.AsPointer(), ci.evictionPolicy.probation.Head().AsPointer())

			started := make(chan struct{})
			release := make(chan struct{})
			ch := c.Refresh(context.Background(), 1, LoaderFunc[int, string](func(ctx context.Context, key int) (string, error) {
				close(started)
				<-release
				return "refreshed", nil
			}))
			<-started

			if !stale {
				// the update task is replayed first, so the victim is not stale
				ci.drainWriteBuffer()
			}
			ci.evictNodes()
			ci.evictionMutex.Unlock()

			close(release)
			res := <-ch
			require.NoError(t, res.Err)
			require.Equal(t, "refreshed", res.Value)
			c.CleanUp()

			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, "refreshed", v, "the refresh reported success, but its value was not stored")
		})
	}
}

// Evicting an entry drops the pending refresh of its value: a later Get loads the key instead
// of waiting for that refresh, and the refreshed value is not stored.
func TestCache_EvictionDropsRefreshOfEvictedValue(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{
		MaximumSize:       10,
		RefreshCalculator: RefreshWriting[int, int](time.Hour),
	})
	ci := c.cache
	c.Set(1, 1)

	started := make(chan struct{})
	release := make(chan struct{})
	ch := c.Refresh(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		close(started)
		<-release
		return 3, nil
	}))
	<-started

	ci.evictionMutex.Lock()
	ci.evictionPolicy.evictNode(ci.hashmap.Get(1))
	ci.evictionMutex.Unlock()

	got := make(chan int, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			return 2, nil
		}))
		if err != nil {
			v = -1
		}
		got <- v
	}()
	select {
	case v := <-got:
		require.Equal(t, 2, v)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Get waited for the refresh of an evicted entry")
	}

	close(release)
	<-ch
	c.CleanUp()
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 2, v, "the refresh of the evicted value was stored")
}

// A key that the bulk loader leaves out of its result is reported as not found, as when a
// Loader returns ErrNotFound: BulkGet leaves it out, BulkRefresh reports ErrNotFound, and a Get
// that joined the bulk load returns ErrNotFound instead of the zero value.
func TestCache_BulkLoadOmittedKeyIsNotFound(t *testing.T) {
	t.Parallel()

	t.Run("BulkGet", func(t *testing.T) {
		t.Parallel()

		c := Must[int, *int](nil)
		one := 1
		res, err := c.BulkGet(context.Background(), []int{1, 2}, BulkLoaderFunc[int, *int](func(ctx context.Context, keys []int) (map[int]*int, error) {
			return map[int]*int{1: &one}, nil
		}))
		require.NoError(t, err)
		require.Equal(t, map[int]*int{1: &one}, res)
		_, ok := c.GetIfPresent(2)
		require.False(t, ok)
	})

	t.Run("BulkRefresh", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
		})
		c.Set(1, 1)
		c.Set(2, 2)
		// Keys 1 and 2 are reloaded and key 3 is loaded, in separate bulk calls.
		results := <-c.BulkRefresh(context.Background(), []int{1, 2, 3}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			res := make(map[int]int)
			for _, k := range keys {
				if k == 1 {
					res[k] = 10
				}
			}
			return res, nil
		}))
		require.Len(t, results, 3)
		for _, r := range results {
			if r.Key == 1 {
				require.NoError(t, r.Err)
				require.Equal(t, 10, r.Value)
			} else {
				require.ErrorIs(t, r.Err, ErrNotFound, "key %d", r.Key)
			}
		}
		for _, k := range []int{2, 3} {
			_, ok := c.GetIfPresent(k)
			require.False(t, ok)
		}
	})

	t.Run("joined Get", func(t *testing.T) {
		t.Parallel()

		// The Get has to start waiting on the bulk load before the bulk loader returns. It
		// cannot be observed, so the test retries until the Get did not load on its own.
		for range 20 {
			c := Must[int, int](nil)
			started := make(chan struct{})
			release := make(chan struct{})
			go func() {
				_, _ = c.BulkGet(context.Background(), []int{1, 2}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
					close(started)
					<-release
					return map[int]int{1: 10}, nil
				}))
			}()
			<-started

			var ownLoad atomic.Bool
			type result struct {
				v   int
				err error
			}
			got := make(chan result, 1)
			go func() {
				v, err := c.Get(context.Background(), 2, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
					ownLoad.Store(true)
					return 0, ErrNotFound
				}))
				got <- result{v: v, err: err}
			}()
			time.Sleep(10 * time.Millisecond)
			close(release)

			r := <-got
			if ownLoad.Load() {
				continue
			}
			require.Equal(t, 0, r.v)
			require.ErrorIs(t, r.err, ErrNotFound)
			return
		}
		t.Fatal("Get never joined the bulk load")
	})
}

// A refresh is registered when it is requested, not when the executor starts it, so a write
// that follows the request cancels it. Before, the refresh replaced a later Set, or brought an
// invalidated key back, whenever the executor started it after the write.
func TestCache_WriteAfterRefreshRequestCancelsIt(t *testing.T) {
	t.Parallel()

	reload := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		return 100, nil
	})
	tests := []struct {
		name string
		// request asks for a refresh of key 1, write then changes it
		request func(c *Cache[int, int])
		write   func(c *Cache[int, int])
		want    int
		present bool
	}{
		{
			name: "stale Get then Set",
			request: func(c *Cache[int, int]) {
				v, err := c.Get(context.Background(), 1, reload)
				require.NoError(t, err)
				require.Equal(t, 1, v)
			},
			write:   func(c *Cache[int, int]) { c.Set(1, 2) },
			want:    2,
			present: true,
		},
		{
			name: "stale Get then Invalidate",
			request: func(c *Cache[int, int]) {
				_, _ = c.Get(context.Background(), 1, reload)
			},
			write: func(c *Cache[int, int]) { c.Invalidate(1) },
		},
		{
			name: "stale BulkGet then Set",
			request: func(c *Cache[int, int]) {
				_, _ = c.BulkGet(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
					return map[int]int{1: 100}, nil
				}))
			},
			write:   func(c *Cache[int, int]) { c.Set(1, 2) },
			want:    2,
			present: true,
		},
		{
			name: "Refresh then Compute",
			request: func(c *Cache[int, int]) {
				_ = c.Refresh(context.Background(), 1, reload)
			},
			write: func(c *Cache[int, int]) {
				_, _ = c.Compute(1, func(oldValue int, found bool) (int, ComputeOp) {
					return 3, WriteOp
				})
			},
			want:    3,
			present: true,
		},
		{
			name: "BulkRefresh then Invalidate",
			request: func(c *Cache[int, int]) {
				_ = c.BulkRefresh(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
					return map[int]int{1: 100}, nil
				}))
			},
			write: func(c *Cache[int, int]) { c.Invalidate(1) },
		},
	}
	for _, tt := range tests {
		// Bounded, a write updates the node in place; unbounded, it replaces the node.
		for _, bounded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bounded=%v", tt.name, bounded), func(t *testing.T) {
				t.Parallel()

				clock := newNonTickingClock()
				executor := &queuedExecutor{}
				opts := &Options[int, int]{
					Clock:             clock,
					Executor:          executor.execute,
					RefreshCalculator: RefreshWriting[int, int](time.Second),
					Logger:            &recordingLogger{},
				}
				if bounded {
					opts.MaximumSize = 100
				}
				c := Must(opts)
				c.Set(1, 1)
				clock.Sleep(2 * time.Second)

				tt.request(c)
				tt.write(c)
				executor.run()

				v, ok := c.GetIfPresent(1)
				require.Equal(t, tt.present, ok)
				require.Equal(t, tt.want, v)
			})
		}
	}
}

// refreshRegistrationClock runs before, once, when refreshKey or bulkRefreshKeys reads the clock,
// which they do right before they register a refresh: a test can change the key between what a
// read or a Refresh saw and the registration.
type refreshRegistrationClock struct {
	nonTickingClock
	before atomic.Pointer[func()]
}

func (c *refreshRegistrationClock) NowNano() int64 {
	if readBeforeRefreshRegistration() {
		if f := c.before.Swap(nil); f != nil {
			(*f)()
		}
	}
	return c.nonTickingClock.NowNano()
}

func readBeforeRefreshRegistration() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".refreshKey") || strings.HasSuffix(f.Function, ".bulkRefreshKeys") {
			return true
		}
		if !more {
			return false
		}
	}
}

// reloadAdds loads 10 for every key and reloads a value as the value plus 100.
type reloadAdds struct{}

func (reloadAdds) Load(context.Context, int) (int, error) { return 10, nil }

func (reloadAdds) Reload(_ context.Context, _, oldValue int) (int, error) { return oldValue + 100, nil }

func (reloadAdds) BulkLoad(_ context.Context, keys []int) (map[int]int, error) {
	res := make(map[int]int, len(keys))
	for _, k := range keys {
		res[k] = 10
	}
	return res, nil
}

func (reloadAdds) BulkReload(_ context.Context, keys, oldValues []int) (map[int]int, error) {
	res := make(map[int]int, len(keys))
	for i, k := range keys {
		res[k] = oldValues[i] + 100
	}
	return res, nil
}

func TestCache_RefreshRequestedDuringWriteWaitsForIt(t *testing.T) {
	t.Parallel()

	// A read that saw the previous, stale value while a write is in progress requests a refresh
	// of it. The refresh is registered under the bucket lock that the write holds, so it is
	// registered after the write and finds the written value fresh: it is skipped, rather than
	// reload the previous value over the write.
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%v", bounded), func(t *testing.T) {
			t.Parallel()

			clock := &refreshRegistrationClock{}
			executor := &queuedExecutor{}
			var (
				c         *Cache[int, int]
				requested atomic.Bool
				// what the Get started by the listener returned; checked after the Set, since a
				// failed assertion must not stop the goroutine that holds the bucket lock
				done = make(chan int, 1)
			)
			opts := &Options[int, int]{
				Clock:             clock,
				Executor:          executor.execute,
				RefreshCalculator: RefreshWriting[int, int](time.Second),
				Logger:            &recordingLogger{},
				OnAtomicDeletion: func(e DeletionEvent[int, int]) {
					if e.Cause != CauseReplacement || !requested.CompareAndSwap(false, true) {
						return
					}
					// The Get has read the previous value once it is about to register its
					// refresh.
					reading := make(chan struct{})
					signal := func() { close(reading) }
					clock.before.Store(&signal)
					go func() {
						v, _ := c.Get(context.Background(), 1, reloadAdds{})
						done <- v
					}()
					<-reading
				},
			}
			if bounded {
				opts.MaximumSize = 100
			}
			c = Must(opts)
			c.Set(1, 1)
			clock.Sleep(2 * time.Second)

			c.Set(1, 2)
			require.True(t, requested.Load())
			require.Equal(t, 1, <-done, "the Get during the write did not read the previous value")
			require.Nil(t, c.cache.singleflight.getCall(1), "a refresh was registered after the write")
			executor.run()

			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, 2, v)
		})
	}
}

func TestCache_RefreshOfKeyInsertedBeforeItsRegistration(t *testing.T) {
	t.Parallel()

	// A Refresh of an absent key used to look the key up before it registered its call. A write
	// that inserted the key in between had nothing to cancel, so the refresh was registered as a
	// load of an absent key, whose result could no longer be written. A Refresh requested after
	// the write joined it instead of reloading the written value, and the value was not
	// refreshed.
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			t.Parallel()

			clock := &refreshRegistrationClock{}
			executor := &queuedExecutor{}
			c := Must(&Options[int, int]{
				MaximumSize:       100,
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Clock:             clock,
				Executor:          executor.execute,
			})
			refresh := func() <-chan int {
				res := make(chan int, 1)
				if bulk {
					ch := c.BulkRefresh(context.Background(), []int{1}, reloadAdds{})
					go func() { res <- (<-ch)[0].Value }()
				} else {
					ch := c.Refresh(context.Background(), 1, reloadAdds{})
					go func() { res <- (<-ch).Value }()
				}
				return res
			}

			insert := func() { c.SetIfAbsent(1, 1) }
			clock.before.Store(&insert)
			first := refresh()
			require.Nil(t, clock.before.Load(), "the key was not inserted before the registration")
			second := refresh()
			executor.run()

			require.Equal(t, 101, <-first)
			require.Equal(t, 101, <-second, "the second refresh did not reload the inserted value")
			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, 101, v)
		})
	}
}

func TestCache_RefreshDoesNotJoinLoadOfLiveKey(t *testing.T) {
	t.Parallel()

	// A Get that missed the key registers its load just as a write stores a value: the load
	// is not cancelled, and its value will be refused, since a load never writes over a live
	// value. A refresh of the written value must not join it, or it would report a value that is
	// never written and leave the written value as it is.
	executor := &queuedExecutor{}
	c := Must(&Options[int, int]{
		MaximumSize:       100,
		RefreshCalculator: RefreshWriting[int, int](time.Hour),
		Executor:          executor.execute,
	})
	c.cache.singleflight.init()
	c.Set(1, 1)
	load, _ := c.cache.singleflight.startLoad(1, 0)
	defer c.cache.singleflight.adopt(load, 1, 0, nil)

	ch := c.Refresh(context.Background(), 1, reloadAdds{})
	require.NotSame(t, load, c.cache.singleflight.getCall(1), "the refresh joined the load")
	executor.run()
	require.Equal(t, 101, (<-ch).Value)
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 101, v)
}

// A call stays registered after its commit until finish deletes it. A Refresh requested in
// between, once the committed result is visible, does not join the call: it reports that result
// without reloading it, while the data source may have changed since. The refresh of a live
// value commits in place, over the base a new refresh would start from, and a failed load of an
// absent key leaves the key absent, the base of a new one too.
func TestCache_RefreshDoesNotJoinCommittedCall(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	loadErr := errors.New("load failed")
	tests := []struct {
		name string
		// live writes the key before the first refresh
		live bool
		// loader returns the result of the first refresh, then a later one
		loader func(calls *atomic.Int64) splitLoader
		first  func(t *testing.T, r RefreshResult[int, int])
		// want is the value of the second refresh
		want int
	}{
		{
			name: "refresh of a live value",
			live: true,
			loader: func(calls *atomic.Int64) splitLoader {
				return splitLoader{reload: func(_ context.Context, _, old int) (int, error) {
					calls.Add(1)
					return old + 1, nil
				}}
			},
			first: func(t *testing.T, r RefreshResult[int, int]) {
				require.NoError(t, r.Err)
				require.Equal(t, 2, r.Value)
			},
			want: 3,
		},
		{
			name: "failed load of an absent key",
			loader: func(calls *atomic.Int64) splitLoader {
				return splitLoader{load: func(context.Context, int) (int, error) {
					if calls.Add(1) == 1 {
						return 0, loadErr
					}
					return 7, nil
				}}
			},
			first: func(t *testing.T, r RefreshResult[int, int]) {
				require.ErrorIs(t, r.Err, loadErr)
			},
			want: 7,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := Must(&Options[int, int]{
				// bounded, so that the refreshed value is written in place over its base
				MaximumSize:       100,
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Logger:            &recordingLogger{},
			})
			if tt.live {
				c.Set(1, 1)
			}
			// The first commit waits after it has written its result, before its call is deleted.
			committed, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			commit := c.cache.singleflight.commit
			c.cache.singleflight.commit = func(cl *call[int, int]) mutation[int, int] {
				m := commit(cl)
				once.Do(func() {
					close(committed)
					<-release
				})
				return m
			}
			var calls atomic.Int64
			loader := tt.loader(&calls)

			first := c.Refresh(ctx, 1, loader)
			<-committed
			second := c.Refresh(ctx, 1, loader)
			close(release)

			tt.first(t, <-first)
			r := <-second
			require.NoError(t, r.Err)
			require.Equal(t, tt.want, r.Value, "the second refresh reported the first one's result")
			require.Equal(t, int64(2), calls.Load())
			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, tt.want, v)
		})
	}
}

func TestCache_InPlaceWriteCancelsRefreshBeforePublishing(t *testing.T) {
	t.Parallel()

	// A write that updated a node in place used to cancel the key's refresh only after it had
	// stored the new value. A read that saw the new value in between found that refresh and
	// joined it: it got a reload of the previous value, which was then discarded, and the new
	// value was not refreshed. The synchronous listener runs before the new value is published,
	// so the refresh must be cancelled by the time it runs.
	clock := newNonTickingClock()
	executor := &queuedExecutor{}
	var (
		c       *Cache[int, int]
		checked atomic.Bool
		pending atomic.Bool
	)
	c = Must(&Options[int, int]{
		MaximumSize:       100,
		RefreshCalculator: RefreshWriting[int, int](time.Second),
		Clock:             clock,
		Executor:          executor.execute,
		OnAtomicDeletion: func(e DeletionEvent[int, int]) {
			if e.Cause == CauseReplacement {
				checked.Store(true)
				pending.Store(c.cache.singleflight.getCall(1) != nil)
			}
		},
	})
	c.Set(1, 1)
	clock.Sleep(2 * time.Second)
	n := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
	require.True(t, n.CanSetValue(), "the write would not update the node in place")
	c.Refresh(context.Background(), 1, reloadAdds{})
	require.NotNil(t, c.cache.singleflight.getCall(1))

	c.Set(1, 2)
	require.True(t, checked.Load())
	require.False(t, pending.Load(), "the refresh was still registered when the new value was published")
	require.Same(t, n, c.cache.getNodeQuietly(1, c.cache.clock.NowNano()), "the node was replaced")
	executor.run()
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 2, v)
}

// A key that the bulk loader returns without being asked for only fills a gap: it is cached if the
// key has no value and is not being loaded when the bulk load completes. Nothing registered the
// key before the load, so a write during the load could not cancel it, and it used to overwrite
// that write.
func TestCache_BulkLoadExtraKeyOnlyFillsGaps(t *testing.T) {
	t.Parallel()

	// bulkGet runs a BulkGet of key 1 whose loader also returns key 2 with the value 100, and
	// calls during while the load is in progress.
	bulkGet := func(t *testing.T, c *Cache[int, int], during func()) {
		t.Helper()

		type result struct {
			res map[int]int
			err error
		}
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan result, 1)
		go func() {
			res, err := c.BulkGet(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
				close(started)
				<-release
				return map[int]int{1: 1, 2: 100}, nil
			}))
			done <- result{res: res, err: err}
		}()
		<-started
		during()
		close(release)
		r := <-done
		require.NoError(t, r.err)
		require.Equal(t, map[int]int{1: 1}, r.res)
	}

	t.Run("absent key is cached", func(t *testing.T) {
		t.Parallel()

		c := Must[int, int](nil)
		bulkGet(t, c, func() {})
		v, ok := c.GetIfPresent(2)
		require.True(t, ok)
		require.Equal(t, 100, v)
	})

	t.Run("existing value is kept", func(t *testing.T) {
		t.Parallel()

		c := Must[int, int](nil)
		c.Set(2, 2)
		bulkGet(t, c, func() {})
		v, ok := c.GetIfPresent(2)
		require.True(t, ok)
		require.Equal(t, 2, v)
	})

	t.Run("Set during the load wins", func(t *testing.T) {
		t.Parallel()

		c := Must[int, int](nil)
		bulkGet(t, c, func() { c.Set(2, 3) })
		v, ok := c.GetIfPresent(2)
		require.True(t, ok)
		require.Equal(t, 3, v)
	})

	t.Run("Compute during the load wins", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 100})
		c.Set(2, 2)
		bulkGet(t, c, func() {
			_, _ = c.Compute(2, func(oldValue int, found bool) (int, ComputeOp) {
				return oldValue + 1, WriteOp
			})
		})
		v, ok := c.GetIfPresent(2)
		require.True(t, ok)
		require.Equal(t, 3, v)
	})

	t.Run("Get load in flight wins", func(t *testing.T) {
		t.Parallel()

		c := Must[int, int](nil)
		getStarted := make(chan struct{})
		getRelease := make(chan struct{})
		getDone := make(chan int)
		bulkGet(t, c, func() {
			go func() {
				v, _ := c.Get(context.Background(), 2, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
					close(getStarted)
					<-getRelease
					return 4, nil
				}))
				getDone <- v
			}()
			<-getStarted
		})
		// the bulk load completed while the Get was still loading the key
		_, ok := c.GetIfPresent(2)
		require.False(t, ok, "the extra key was written over a load in flight")
		close(getRelease)
		require.Equal(t, 4, <-getDone)
		v, ok := c.GetIfPresent(2)
		require.True(t, ok)
		require.Equal(t, 4, v)
	})

	t.Run("BulkRefresh reports requested keys only", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
		})
		c.Set(1, 1)
		// key 1 is reloaded and key 2 loaded in separate bulk calls; both return key 3
		results := <-c.BulkRefresh(context.Background(), []int{1, 2}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			res := map[int]int{3: 300}
			for _, k := range keys {
				res[k] = k * 10
			}
			return res, nil
		}))
		keys := make([]int, 0, len(results))
		for _, r := range results {
			keys = append(keys, r.Key)
		}
		require.ElementsMatch(t, []int{1, 2}, keys)
		v, ok := c.GetIfPresent(3)
		require.True(t, ok)
		require.Equal(t, 300, v)
	})
}

// InvalidateAll discards an entry whose node a refresh replaced after InvalidateAll took its
// snapshot of the nodes: it invalidates that key, not only the node it saw. The refreshes here
// complete from OnAtomicDeletion, between the snapshot and the removal of their keys.
func TestCache_InvalidateAllDiscardsEntriesReplacedDuringIt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts *Options[int, string]
	}{
		// string values are stored inline when size-bounded, so the first update replaces the node
		{name: "bounded", opts: &Options[int, string]{MaximumSize: 1000}},
		// without maintenance every write replaces the node
		{name: "unbounded", opts: &Options[int, string]{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const n = 16
			var (
				armed   atomic.Bool
				fired   atomic.Bool
				release = make(chan struct{})
				started sync.WaitGroup
				// done[k] is closed when the refresh of k has completed
				done = make([]chan struct{}, n)

				mu          sync.Mutex
				invalidated = make(map[int]bool, n)
			)
			opts := *tt.opts
			opts.InitialCapacity = 4096
			opts.RefreshCalculator = RefreshWriting[int, string](time.Hour)
			opts.Logger = &recordingLogger{}
			opts.OnDeletion = func(e DeletionEvent[int, string]) {
				if e.Cause == CauseInvalidation {
					mu.Lock()
					invalidated[e.Key] = true
					mu.Unlock()
				}
			}
			opts.OnAtomicDeletion = func(e DeletionEvent[int, string]) {
				// The first removal by InvalidateAll lets the refreshes of the other keys
				// complete. A key in the bucket that this removal holds completes only after
				// the listener gives up on it.
				if !armed.Load() || e.Cause != CauseInvalidation || !fired.CompareAndSwap(false, true) {
					return
				}
				close(release)
				for k := 0; k < n; k++ {
					if k == e.Key {
						continue
					}
					select {
					case <-done[k]:
					case <-time.After(100 * time.Millisecond):
					}
				}
			}
			c := Must(&opts)
			for k := 0; k < n; k++ {
				c.Set(k, fmt.Sprint("v", k))
			}
			c.CleanUp()
			started.Add(n)
			for k := 0; k < n; k++ {
				done[k] = make(chan struct{})
				ch := c.Refresh(context.Background(), k, LoaderFunc[int, string](func(ctx context.Context, key int) (string, error) {
					started.Done()
					<-release
					return fmt.Sprint("refreshed", key), nil
				}))
				go func() {
					<-ch
					close(done[k])
				}()
			}
			started.Wait()

			armed.Store(true)
			c.InvalidateAll()
			armed.Store(false)
			for k := 0; k < n; k++ {
				<-done[k]
			}

			var survivors []int
			for k := 0; k < n; k++ {
				if _, ok := c.GetIfPresent(k); ok {
					survivors = append(survivors, k)
				}
			}
			require.Empty(t, survivors, "entries refreshed during InvalidateAll survived it")
			// every key reports its invalidation; OnDeletion runs on the executor
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(invalidated) == n
			}, 5*time.Second, 10*time.Millisecond, "a key's invalidation was not reported")
		})
	}
}

// Compute that cancels over an expired entry removes the entry, but keeps a load of the key that
// is in flight, which most likely started because the entry expired. Before, the load's value
// was returned to its caller but not cached, and the next Get loaded the key again.
func TestCache_ComputeCancelOverExpiredEntryKeepsLoad(t *testing.T) {
	t.Parallel()

	cancels := map[string]func(c testCache) (int, bool){
		"Compute": func(c testCache) (int, bool) {
			return c.Compute(1, func(oldValue int, found bool) (int, ComputeOp) {
				return 0, CancelOp
			})
		},
		"ComputeIfAbsent": func(c testCache) (int, bool) {
			return c.ComputeIfAbsent(1, func() (int, bool) {
				return 0, true
			})
		},
	}
	for name, cancel := range cancels {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			forEachSpec(t, prevExpired.spec(t, cacheSpec{}), func(t *testing.T, cc *cacheContext) {
				prevExpired.populate(cc)
				var loads atomic.Int64
				started := make(chan struct{})
				release := make(chan struct{})
				loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
					if loads.Add(1) == 1 {
						close(started)
						<-release
					}
					return 2, nil
				})
				got := make(chan int, 1)
				go func() {
					v, _ := cc.cache.Get(1, loader)
					got <- v
				}()
				<-started

				v, ok := cancel(cc.cache)
				require.False(t, ok)
				require.Zero(t, v)

				close(release)
				require.Equal(t, 2, <-got)
				v, err := cc.cache.Get(1, loader)
				require.NoError(t, err)
				require.Equal(t, 2, v)
				require.Equal(t, int64(1), loads.Load(), "the loaded value was not cached")
			})
		})
	}
}

// joinedLoadFrame matches the frame of a goroutine that waits for a load another goroutine runs.
var joinedLoadFrame = regexp.MustCompile(`\(\*call\[[^\]]*\]\)\.wait`)

// bucketLockFrame matches the frames of a goroutine that waits for a bucket lock of the hash table.
var bucketLockFrame = regexp.MustCompile(`\(\*Mutex\)\.Lock[\s\S]*hashmap\.\(\*Map\[[^\]]*\]\)\.Compute`)

// waitForJoinedLoad waits until a goroutine started by the running test waits for a load that
// another goroutine runs. Nothing else tells when a Get has joined a load, and a Get that comes
// too late does not join it but loads the key itself. Goroutines are told apart by the top-level
// test, so subtests that use it must not run in parallel.
func waitForJoinedLoad(t *testing.T) {
	t.Helper()
	waitForFrame(t, joinedLoadFrame, "no goroutine joined the load")
}

// waitForFrame waits until a goroutine started by the running test has a stack that frame
// matches, and fails with msg if none has after 10 seconds.
func waitForFrame(t *testing.T, frame *regexp.Regexp, msg string) {
	t.Helper()

	test, _, _ := strings.Cut(t.Name(), "/")
	createdBy := "otter/v2." + test + "."
	deadline := time.Now().Add(10 * time.Second)
	buf := make([]byte, 1<<20)
	for {
		size := runtime.Stack(buf, true)
		if size == len(buf) {
			buf = make([]byte, 2*len(buf))
			continue
		}
		for _, g := range strings.Split(string(buf[:size]), "\n\n") {
			if strings.Contains(g, createdBy) && frame.MatchString(g) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		runtime.Gosched()
	}
}

type getResult struct {
	value int
	err   error
}

func TestCache_GetWaiterReturnsWhenItsContextIsDone(t *testing.T) {
	t.Parallel()

	// A Get that joins another goroutine's load stops waiting when its own context is done.
	// The load goes on and caches its value.
	c := Must(&Options[int, int]{MaximumSize: 100})
	started := make(chan struct{})
	release := make(chan struct{})
	releaseLoad := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseLoad)
	tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
		close(started)
		<-release
		return key * 10, nil
	})

	owner := make(chan getResult, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, tl)
		owner <- getResult{v, err}
	}()
	<-started

	// A Get whose context has already ended would not join the load.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiter := make(chan getResult, 1)
	go func() {
		v, err := c.Get(ctx, 1, tl)
		waiter <- getResult{v, err}
	}()
	waitForJoinedLoad(t)
	cancel()
	select {
	case r := <-waiter:
		require.ErrorIs(t, r.err, context.Canceled)
		require.Zero(t, r.value)
	case <-time.After(5 * time.Second):
		t.Fatal("Get waits for the joined load after its context is done")
	}

	releaseLoad()
	r := <-owner
	require.NoError(t, r.err)
	require.Equal(t, 10, r.value)
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 10, v)
	require.Equal(t, uint64(1), tl.loads.Load())
}

func TestCache_BulkGetWaiterReturnsWhenItsContextIsDone(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 100})
	started := make(chan struct{})
	release := make(chan struct{})
	releaseLoad := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseLoad)
	tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
		close(started)
		<-release
		return key * 10, nil
	})
	go func() {
		_, _ = c.Get(context.Background(), 1, tl)
	}()
	<-started

	// BulkGet loads key 2 itself and joins the load of key 1; its context ends while it waits.
	// A BulkGet whose context has already ended would not load key 2.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = k * 10
		}
		return res, nil
	})
	type bulkResult struct {
		values map[int]int
		err    error
	}
	done := make(chan bulkResult, 1)
	go func() {
		values, err := c.BulkGet(ctx, []int{1, 2}, tbl)
		done <- bulkResult{values, err}
	}()
	waitForJoinedLoad(t)
	cancel()
	select {
	case r := <-done:
		require.ErrorIs(t, r.err, context.Canceled)
		// Only the values loaded by then: key 2 if BulkGet saw it first, never key 1.
		require.NotContains(t, r.values, 1)
		for k, v := range r.values {
			require.Equal(t, k*10, v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("BulkGet waits for the joined load after its context is done")
	}
	v, ok := c.GetIfPresent(2)
	require.True(t, ok)
	require.Equal(t, 20, v)

	releaseLoad()
	require.Eventually(t, func() bool {
		v, ok := c.GetIfPresent(1)
		return ok && v == 10
	}, 5*time.Second, time.Millisecond)
}

// A Get whose context has ended does not load a missing key, even with a loader that ignores
// the context: such a load would fail for its owner's context, and a Get with a live context
// that joined it would have to load again, so callers that give up could keep it waiting.
// A present key is still returned, and an expired one is missing.
func TestCache_GetWithEndedContextDoesNotLoad(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: []populationKind{partialCache}, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
			return key * 10, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		v, err := cc.cache.GetContext(ctx, 1, tl)
		require.NoError(t, err)
		require.Equal(t, cc.original[1], v)

		v, err = cc.cache.GetContext(ctx, absentKey, tl)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, v)
		_, ok := cc.cache.GetIfPresent(absentKey)
		require.False(t, ok)

		if cc.expiry != noExpiry {
			cc.advance(2 * specExpiry)
			_, err = cc.cache.GetContext(ctx, 1, tl)
			require.ErrorIs(t, err, context.Canceled)
		}
		require.Zero(t, tl.loads.Load())
		require.Zero(t, tl.reloads.Load())
	})
}

func TestCache_BulkGetWithEndedContextDoesNotLoad(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: []populationKind{partialCache}, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		tbl := bulkLoaderTimesTen()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		values, err := cc.cache.BulkGetContext(ctx, []int{1, absentKey}, tbl)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, map[int]int{1: cc.original[1]}, values)
		_, ok := cc.cache.GetIfPresent(absentKey)
		require.False(t, ok)

		if cc.expiry != noExpiry {
			cc.advance(2 * specExpiry)
			values, err = cc.cache.BulkGetContext(ctx, []int{1}, tbl)
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, values)
		}
		require.Zero(t, tbl.loads.Load())
	})
}

func TestCache_GetReloadsWhenOwnerContextFails(t *testing.T) {
	t.Parallel()

	// The goroutine that started a load gives up: its context is cancelled and the loader
	// fails. A joined Get with a live context loads the key again instead of returning that
	// failure. The loader's error does not wrap context.Canceled, as an RPC client's may not.
	c := Must(&Options[int, int]{MaximumSize: 100})
	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	defer cancelOwner()
	started := make(chan struct{})
	errCancelled := errors.New("rpc: cancelled")
	tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
		if ctx == ownerCtx {
			close(started)
			<-ctx.Done()
			return 0, errCancelled
		}
		return key * 10, nil
	})

	owner := make(chan getResult, 1)
	go func() {
		v, err := c.Get(ownerCtx, 1, tl)
		owner <- getResult{v, err}
	}()
	<-started
	waiter := make(chan getResult, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, tl)
		waiter <- getResult{v, err}
	}()
	waitForJoinedLoad(t)
	cancelOwner()

	require.ErrorIs(t, (<-owner).err, errCancelled)
	r := <-waiter
	require.NoError(t, r.err)
	require.Equal(t, 10, r.value)
	require.Equal(t, uint64(2), tl.loads.Load())
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 10, v)
}

func TestCache_BulkGetReloadsWhenOwnerContextFails(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 100})
	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	defer cancelOwner()
	started := make(chan struct{})
	tl := newTestLoader[int, int](func(ctx context.Context, _ int) (int, error) {
		close(started)
		<-ctx.Done()
		return 0, ctx.Err()
	})
	owner := make(chan error, 1)
	go func() {
		_, err := c.Get(ownerCtx, 1, tl)
		owner <- err
	}()
	<-started

	tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = k * 10
		}
		return res, nil
	})
	type bulkResult struct {
		values map[int]int
		err    error
	}
	waiter := make(chan bulkResult, 1)
	go func() {
		values, err := c.BulkGet(context.Background(), []int{1, 2}, tbl)
		waiter <- bulkResult{values, err}
	}()
	waitForJoinedLoad(t)
	cancelOwner()

	require.ErrorIs(t, <-owner, context.Canceled)
	r := <-waiter
	require.NoError(t, r.err)
	require.Equal(t, map[int]int{1: 10, 2: 20}, r.values)
	require.Equal(t, uint64(2), tbl.loads.Load())
}

// getWithCancelledOwner starts a Get of key 1 whose load waits for the Get's context to be
// cancelled and then fails with an error that does not wrap context.Canceled, as an RPC client's
// may not. A load with any other context returns load(key), or key * 10 if load is nil. cancel
// cancels the Get's context once the caller has joined the load, and returns the Get's error.
func getWithCancelledOwner(
	t *testing.T,
	c *Cache[int, int],
	load func(key int) (int, error),
) (tl *testLoader[int, int], cancel func() error) {
	t.Helper()

	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	t.Cleanup(cancelOwner)
	started := make(chan struct{})
	tl = newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
		if ctx == ownerCtx {
			close(started)
			<-ctx.Done()
			return 0, errors.New("rpc: cancelled")
		}
		if load != nil {
			return load(key)
		}
		return key * 10, nil
	})
	owner := make(chan error, 1)
	go func() {
		_, err := c.Get(ownerCtx, 1, tl)
		owner <- err
	}()
	<-started
	return tl, func() error {
		cancelOwner()
		return <-owner
	}
}

// bulkLoaderTimesTen returns key * 10 for every key.
func bulkLoaderTimesTen() *testBulkLoader[int, int] {
	return newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = k * 10
		}
		return res, nil
	})
}

// A Refresh of an absent key joins a Get's load, and the Get gives up. The refresh, which no
// context cancels, loads the key again instead of reporting that failure, as a joined Get does,
// and that Get waits for the refresh rather than load the key a third time. The refresh is
// registered before Refresh returns, so it has joined the load by then.
func TestCache_RefreshReloadsWhenOwnerContextFails(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 100, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
	tl, cancel := getWithCancelledOwner(t, c, nil)
	refreshed := c.Refresh(context.Background(), 1, tl)
	waiter := make(chan getResult, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, tl)
		waiter <- getResult{v, err}
	}()
	waitForJoinedLoad(t)
	require.Error(t, cancel())

	r := <-refreshed
	require.NoError(t, r.Err)
	require.Equal(t, 10, r.Value)
	w := <-waiter
	require.NoError(t, w.err)
	require.Equal(t, 10, w.value)
	require.Equal(t, uint64(2), tl.loads.Load())
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 10, v)
}

func TestCache_BulkRefreshReloadsWhenOwnerContextFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		keys []int
		want []RefreshResult[int, int]
	}{
		// 2 is the refresh's own, and 1 joins the Get's load
		{name: "mixed", keys: []int{1, 2}, want: []RefreshResult[int, int]{{Key: 1, Value: 10}, {Key: 2, Value: 20}}},
		{name: "all joined", keys: []int{1}, want: []RefreshResult[int, int]{{Key: 1, Value: 10}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := Must(&Options[int, int]{MaximumSize: 100, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
			_, cancel := getWithCancelledOwner(t, c, nil)
			tbl := bulkLoaderTimesTen()
			refreshed := c.BulkRefresh(context.Background(), tt.keys, tbl)
			require.Error(t, cancel())

			require.ElementsMatch(t, tt.want, <-refreshed)
			require.Equal(t, uint64(len(tt.keys)), tbl.loads.Load())
			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, 10, v)
		})
	}
}

// The refresh that loads the key again is registered when the failed load commits, under the
// key's bucket lock, so a change of the key that follows the request cancels it as it would
// have cancelled the load: an invalidation before the load fails leaves nothing to load again,
// and a write or an invalidation after the failure, while the refresh is being submitted, is
// kept over what the refresh loads.
func TestCache_RefreshAfterOwnerContextFailsKeepsLaterChanges(t *testing.T) {
	t.Parallel()

	for _, bulk := range []bool{false, true} {
		for _, change := range []string{"invalidate before the failure", "set after the failure", "invalidate after the failure"} {
			t.Run(fmt.Sprintf("bulk=%v/%s", bulk, change), func(t *testing.T) {
				t.Parallel()

				var armed atomic.Bool
				entered, release := make(chan struct{}), make(chan struct{})
				c := Must(&Options[int, int]{
					MaximumSize:       100,
					RefreshCalculator: RefreshWriting[int, int](time.Hour),
					// holds the submission of the refresh that loads the key again
					Executor: func(fn func()) {
						if armed.CompareAndSwap(true, false) {
							close(entered)
							<-release
						}
						go fn()
					},
				})
				tl, cancel := getWithCancelledOwner(t, c, nil)
				tbl := bulkLoaderTimesTen()
				var result func() RefreshResult[int, int]
				if bulk {
					ch := c.BulkRefresh(context.Background(), []int{1}, tbl)
					result = func() RefreshResult[int, int] { return (<-ch)[0] }
				} else {
					ch := c.Refresh(context.Background(), 1, tl)
					result = func() RefreshResult[int, int] { return <-ch }
				}

				switch change {
				case "invalidate before the failure":
					c.Invalidate(1)
					require.Error(t, cancel())
					require.Error(t, result().Err, "the refresh did not report the failure")
					require.Equal(t, uint64(1), tl.loads.Load()+tbl.loads.Load(), "the key was loaded again")
				default:
					armed.Store(true)
					require.Error(t, cancel())
					select {
					case <-entered:
					case <-time.After(10 * time.Second):
						t.Fatal("the key was not loaded again")
					}
					if change == "set after the failure" {
						c.Set(1, 5)
					} else {
						c.Invalidate(1)
					}
					close(release)
					require.NoError(t, result().Err)
				}

				v, ok := c.GetIfPresent(1)
				if change == "set after the failure" {
					require.True(t, ok)
					require.Equal(t, 5, v, "the refresh overwrote the write")
				} else {
					require.False(t, ok, "the refresh brought the invalidated key back")
				}
			})
		}
	}
}

// The refresh that loads the key again is submitted on a goroutine of the cache. If the
// executor panics or calls runtime.Goexit there, the refresh reports that as its error instead
// of crashing the program or never reporting, and the key loads afterwards. A loader that calls
// runtime.Goexit under a caller-runs executor is reported as such.
func TestCache_RefreshAfterOwnerContextFailsReportsFailures(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"executor panics", "executor exits", "loader exits"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			var armed, loaderExits atomic.Bool
			logger := &recordingLogger{}
			c := Must(&Options[int, int]{
				MaximumSize:       100,
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Logger:            logger,
				Executor: func(fn func()) {
					if armed.CompareAndSwap(true, false) {
						switch mode {
						case "executor panics":
							panic("executor failed")
						case "executor exits":
							runtime.Goexit()
						}
					}
					fn()
				},
			})
			tl, cancel := getWithCancelledOwner(t, c, func(key int) (int, error) {
				if loaderExits.CompareAndSwap(true, false) {
					runtime.Goexit()
				}
				return key * 10, nil
			})
			refreshed := c.Refresh(context.Background(), 1, tl)
			armed.Store(true)
			loaderExits.Store(mode == "loader exits")
			require.Error(t, cancel())

			r := <-refreshed
			require.Equal(t, 1, r.Key)
			switch mode {
			case "executor panics":
				var pe *xruntime.PanicError
				require.ErrorAs(t, r.Err, &pe)
				// logged once the panic leaves submitRefresh, which has finished the refresh by then
				require.Eventually(t, func() bool {
					return slices.Contains(logger.get(), "Panicked while starting a refresh")
				}, 10*time.Second, time.Millisecond)
			case "executor exits":
				require.ErrorIs(t, r.Err, errRefreshExited)
			default:
				require.ErrorIs(t, r.Err, errLoaderExited)
			}
			completes(t, "a Get after the failure", func() {
				v, err := c.Get(context.Background(), 1, tl)
				require.NoError(t, err)
				require.Equal(t, 10, v)
			})
		})
	}
}

// A bulk refresh that has joined the load of an earlier key and then fails on the clock, under
// a later key's bucket lock, still has the load loaded again once it fails: every later load of
// the key would wait for the refresh registered in its place otherwise.
func TestCache_ClockFailureInBulkRefreshStillRunsRefreshAfterJoinedLoad(t *testing.T) {
	t.Parallel()

	for _, goexit := range []bool{false, true} {
		t.Run(fmt.Sprintf("goexit=%v", goexit), func(t *testing.T) {
			t.Parallel()

			clock := &exitingClock{nonTickingClock: newNonTickingClock(), goexit: goexit}
			c := Must(&Options[int, int]{
				MaximumSize:       100,
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Clock:             clock,
				Logger:            &recordingLogger{},
			})
			tl, cancel := getWithCancelledOwner(t, c, nil)
			tbl := bulkLoaderTimesTen()

			// fails once the refresh has joined the load of key 1, while key 2 is registered
			afterJoin := func() bool {
				cl := c.cache.singleflight.getCall(1)
				return cl != nil && !cl.isRefresh && cl.again != nil
			}
			clock.fail.Store(&afterJoin)
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				c.BulkRefresh(context.Background(), []int{1, 2}, tbl)
			}()
			<-done
			clock.fail.Store(nil)
			require.Error(t, cancel())

			completes(t, "a Get after the joined load failed", func() {
				v, err := c.Get(context.Background(), 1, tl)
				require.NoError(t, err)
				require.Equal(t, 10, v)
			})
			require.Equal(t, uint64(1), tbl.loads.Load(), "the refresh after the joined load did not run")
		})
	}
}

// A bulk refresh of [1, 2] joins the load of 1 and registers 2. If the executor fails while it
// is handed the refresh of 2, the load of 1 is still loaded again once it fails: the refresh
// registered in its place does not wait for the task that never runs.
func TestCache_ExecutorFailureInBulkRefreshStillLoadsJoinedKeyAgain(t *testing.T) {
	t.Parallel()

	for _, goexit := range []bool{false, true} {
		t.Run(fmt.Sprintf("goexit=%v", goexit), func(t *testing.T) {
			t.Parallel()

			var failing atomic.Bool
			c := Must(&Options[int, int]{
				MaximumSize:       100,
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Executor: func(fn func()) {
					if failing.CompareAndSwap(true, false) {
						if goexit {
							runtime.Goexit()
						}
						panic("executor failed")
					}
					go fn()
				},
			})
			tl, cancel := getWithCancelledOwner(t, c, nil)
			tbl := bulkLoaderTimesTen()
			failing.Store(true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				c.BulkRefresh(context.Background(), []int{1, 2}, tbl)
			}()
			<-done
			require.Error(t, cancel())

			completes(t, "a Get after the joined load failed", func() {
				v, err := c.Get(context.Background(), 1, tl)
				require.NoError(t, err)
				require.Equal(t, 10, v)
			})
		})
	}
}

// The refresh registered in place of a joined load that failed runs as soon as the load fails,
// not after the bulk refresh's own load of other keys: a Get of the key waits for it.
func TestCache_RefreshAfterOwnerContextFailsDoesNotWaitForOtherKeys(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 100, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
	tl, cancel := getWithCancelledOwner(t, c, nil)
	release := make(chan struct{})
	tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
		if slices.Contains(keys, 2) {
			<-release
		}
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = k * 10
		}
		return res, nil
	})
	refreshed := c.BulkRefresh(context.Background(), []int{1, 2}, tbl)
	require.Error(t, cancel())

	completes(t, "a Get of the joined key while the load of another key is in flight", func() {
		v, err := c.Get(context.Background(), 1, tl)
		require.NoError(t, err)
		require.Equal(t, 10, v)
	})
	close(release)
	require.ElementsMatch(t, []RefreshResult[int, int]{{Key: 1, Value: 10}, {Key: 2, Value: 20}}, <-refreshed)
}

// Several refreshes that join one failed load all report the result of the one refresh
// registered in its place, which runs with the loader of the first of them.
func TestCache_SeveralRefreshesShareTheLoadAfterOwnerContextFails(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 100, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
	tl, cancel := getWithCancelledOwner(t, c, nil)
	tbl := bulkLoaderTimesTen()
	first := c.Refresh(context.Background(), 1, tl)
	second := c.Refresh(context.Background(), 1, tl)
	bulk := c.BulkRefresh(context.Background(), []int{1}, tbl)
	require.Error(t, cancel())

	for _, r := range []RefreshResult[int, int]{<-first, <-second, (<-bulk)[0]} {
		require.NoError(t, r.Err)
		require.Equal(t, 10, r.Value)
	}
	require.Equal(t, uint64(2), tl.loads.Load())
	require.Zero(t, tbl.loads.Load())
}

// The refresh registered in place of a failed load that a refresh joined fills the key in every
// configuration, whether the key is absent or holds an expired entry, which the refresh replaces.
func TestCache_RefreshReloadsWhenOwnerContextFailsInEveryConfiguration(t *testing.T) {
	t.Parallel()

	for _, expired := range []bool{false, true} {
		for _, bulk := range []bool{false, true} {
			t.Run(fmt.Sprintf("expired=%v/bulk=%v", expired, bulk), func(t *testing.T) {
				t.Parallel()

				spec := cacheSpec{refresh: withRefresh, population: allPopulations, executor: allExecutors}
				if expired {
					spec.expiry = withExpiry
				}
				forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
					if expired {
						cc.cache.Set(1, -1)
						cc.advance(2 * specExpiry)
					} else {
						cc.cache.Invalidate(1)
					}
					ownerCtx, cancelOwner := context.WithCancel(context.Background())
					defer cancelOwner()
					started := make(chan struct{})
					tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
						if ctx == ownerCtx {
							close(started)
							<-ctx.Done()
							return 0, errors.New("rpc: cancelled")
						}
						return key * 10, nil
					})
					owner := make(chan error, 1)
					go func() {
						_, err := cc.cache.GetContext(ownerCtx, 1, tl)
						owner <- err
					}()
					<-started

					var receive func() (RefreshResult[int, int], bool)
					if bulk {
						ch := cc.cache.BulkRefreshContext(context.Background(), []int{1}, bulkLoaderTimesTen())
						receive = func() (RefreshResult[int, int], bool) {
							select {
							case rs := <-ch:
								return rs[0], true
							default:
								return RefreshResult[int, int]{}, false
							}
						}
					} else {
						ch := cc.cache.Refresh(1, tl)
						receive = func() (RefreshResult[int, int], bool) {
							select {
							case r := <-ch:
								return r, true
							default:
								return RefreshResult[int, int]{}, false
							}
						}
					}
					cancelOwner()
					require.Error(t, <-owner)

					// queued tasks run only when the test runs them
					deadline := time.Now().Add(10 * time.Second)
					r, ok := receive()
					for ; !ok; r, ok = receive() {
						require.True(t, time.Now().Before(deadline), "the refresh did not report")
						cc.run()
						time.Sleep(time.Millisecond)
					}
					require.NoError(t, r.Err)
					require.Equal(t, 10, r.Value)
					// A joined refresh reports before its write is published, and the load is
					// counted after: the checks at the end need the policies to have the key.
					require.Eventually(t, func() bool {
						return cc.stats.Snapshot().LoadSuccesses == 1
					}, 10*time.Second, time.Millisecond)
					cc.requireValue(t, 1, 10)
				})
			})
		}
	}
}

func TestCache_BulkGetKeepsResultOfJoinedLoadOfKeyItsLoaderReturns(t *testing.T) {
	t.Parallel()

	// A BulkGet of [1, 2] loads 1 and joins a Get's load of 2, and its bulk loader returns 2 as
	// well, unasked. The unasked key does not make the joined load the BulkGet's own: the
	// BulkGet still retries it, reports its error or refuses its expired value.
	errLoad := errors.New("load failed")
	type bulkResult struct {
		values map[int]int
		err    error
	}
	bulkGet := func(c *Cache[int, int]) (<-chan bulkResult, <-chan struct{}) {
		called := make(chan struct{})
		var once sync.Once
		tbl := newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
			once.Do(func() { close(called) })
			return map[int]int{1: 10, 2: 20}, nil
		})
		waiter := make(chan bulkResult, 1)
		go func() {
			values, err := c.BulkGet(context.Background(), []int{1, 2}, tbl)
			waiter <- bulkResult{values, err}
		}()
		return waiter, called
	}

	t.Run("joined load fails for its owner's context", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 100})
		ownerCtx, cancelOwner := context.WithCancel(context.Background())
		defer cancelOwner()
		started, release := make(chan struct{}), make(chan struct{})
		owner := make(chan error, 1)
		go func() {
			_, err := c.Get(ownerCtx, 2, LoaderFunc[int, int](func(ctx context.Context, _ int) (int, error) {
				close(started)
				<-release
				return 0, ctx.Err()
			}))
			owner <- err
		}()
		<-started

		// The BulkGet joins the load of 2 before it calls its bulk loader.
		waiter, called := bulkGet(c)
		<-called
		cancelOwner()
		close(release)

		require.ErrorIs(t, <-owner, context.Canceled)
		r := <-waiter
		require.NoError(t, r.err)
		require.Equal(t, map[int]int{1: 10, 2: 20}, r.values)
	})

	t.Run("joined load fails", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 100})
		started, release := make(chan struct{}), make(chan struct{})
		owner := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), 2, LoaderFunc[int, int](func(context.Context, int) (int, error) {
				close(started)
				<-release
				return 0, errLoad
			}))
			owner <- err
		}()
		<-started

		waiter, called := bulkGet(c)
		<-called
		close(release)

		require.ErrorIs(t, <-owner, errLoad)
		r := <-waiter
		require.ErrorIs(t, r.err, errLoad)
		require.Equal(t, map[int]int{1: 10}, r.values)
	})

	t.Run("joined value expired before the BulkGet", func(t *testing.T) {
		t.Parallel()

		// The Get's commit reads the clock and then blocks in the weigher until the BulkGet has
		// joined the load; the value expires in the meantime.
		entered, gate := make(chan struct{}), make(chan struct{})
		var once sync.Once
		c := Must(&Options[int, int]{
			MaximumWeight: 100,
			Weigher: func(key, value int) uint32 {
				if key == 2 && value == 1 {
					once.Do(func() {
						close(entered)
						<-gate
					})
				}
				return 1
			},
			ExpiryCalculator: ExpiryWriting[int, int](10 * time.Millisecond),
		})
		owner := make(chan int, 1)
		go func() {
			v, _ := c.Get(context.Background(), 2, LoaderFunc[int, int](func(context.Context, int) (int, error) {
				return 1, nil
			}))
			owner <- v
		}()
		<-entered
		time.Sleep(30 * time.Millisecond)

		waiter, called := bulkGet(c)
		<-called
		close(gate)

		require.Equal(t, 1, <-owner)
		r := <-waiter
		require.NoError(t, r.err)
		require.Equal(t, map[int]int{1: 10, 2: 20}, r.values)
	})
}

func TestCache_GetWaiterSharesFailureOfTheKey(t *testing.T) {
	// Only a failure after the owner's context is done is retried. A failure while it is live,
	// and a panic of the loader, belong to the key and are shared with the joined Get. The
	// subtests are not parallel: waitForJoinedLoad cannot tell their goroutines apart.
	errLoad := errors.New("load failed")
	tests := []struct {
		name        string
		cancelOwner bool
		fail        func() error
		check       func(t *testing.T, err error)
	}{
		{
			name: "live owner context",
			fail: func() error { return errLoad },
			check: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, errLoad)
			},
		},
		{
			name:        "panic after the owner context is done",
			cancelOwner: true,
			fail:        func() error { panic("boom") },
			check: func(t *testing.T, err error) {
				t.Helper()
				var pe *xruntime.PanicError
				require.ErrorAs(t, err, &pe)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Must(&Options[int, int]{MaximumSize: 100})
			ownerCtx, cancelOwner := context.WithCancel(context.Background())
			defer cancelOwner()
			started := make(chan struct{})
			release := make(chan struct{})
			tl := newTestLoader[int, int](func(context.Context, int) (int, error) {
				close(started)
				<-release
				return 0, tt.fail()
			})
			go func() {
				defer func() { _ = recover() }()
				_, _ = c.Get(ownerCtx, 1, tl)
			}()
			<-started
			waiter := make(chan getResult, 1)
			go func() {
				v, err := c.Get(context.Background(), 1, tl)
				waiter <- getResult{v, err}
			}()
			waitForJoinedLoad(t)
			if tt.cancelOwner {
				cancelOwner()
			}
			close(release)

			tt.check(t, (<-waiter).err)
			require.Equal(t, uint64(1), tl.loads.Load())
		})
	}
}

func TestCache_BulkGetRetryTakesValueWrittenDuringFailedLoad(t *testing.T) {
	t.Parallel()

	// A key written while the joined load ran is in the cache when that load fails for its
	// owner's context, so BulkGet returns it instead of loading the key again over it.
	c := Must(&Options[int, int]{MaximumSize: 100})
	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	defer cancelOwner()
	started := make(chan struct{})
	tl := newTestLoader[int, int](func(ctx context.Context, _ int) (int, error) {
		close(started)
		<-ctx.Done()
		return 0, ctx.Err()
	})
	go func() {
		_, _ = c.Get(ownerCtx, 1, tl)
	}()
	<-started

	tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = k * 10
		}
		return res, nil
	})
	type bulkResult struct {
		values map[int]int
		err    error
	}
	waiter := make(chan bulkResult, 1)
	go func() {
		values, err := c.BulkGet(context.Background(), []int{1}, tbl)
		waiter <- bulkResult{values, err}
	}()
	waitForJoinedLoad(t)
	c.Set(1, 99)
	cancelOwner()

	r := <-waiter
	require.NoError(t, r.err)
	require.Equal(t, map[int]int{1: 99}, r.values)
	require.Zero(t, tbl.loads.Load())
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 99, v)
}

func TestCache_ReadDoesNotRefreshAgain(t *testing.T) {
	t.Parallel()

	// A read sees a node stale and requests a refresh, but by the time the refresh is registered,
	// the node has been refreshed by another read, replaced or removed: the refresh is skipped.
	tests := []struct {
		name   string
		change func(c *Cache[int, int], loader Loader[int, int])
	}{
		{
			name: "refreshed",
			change: func(c *Cache[int, int], loader Loader[int, int]) {
				<-c.Refresh(context.Background(), 1, loader)
			},
		},
		{
			name: "replaced",
			change: func(c *Cache[int, int], _ Loader[int, int]) {
				c.Invalidate(1)
				c.Set(1, 5)
			},
		},
		{
			name: "removed",
			change: func(c *Cache[int, int], _ Loader[int, int]) {
				c.Invalidate(1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, bulk := range []bool{false, true} {
				clock := newNonTickingClock()
				c := Must(&Options[int, int]{
					MaximumSize:       100,
					RefreshCalculator: RefreshWriting[int, int](time.Minute),
					Clock:             clock,
					Executor:          func(fn func()) { fn() },
				})
				c.cache.singleflight.init()
				tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
					return key * 10, nil
				})
				tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
					res := make(map[int]int, len(keys))
					for _, k := range keys {
						res[k] = k * 10
					}
					return res, nil
				})

				c.Set(1, 1)
				clock.Sleep(2 * time.Minute)
				stale := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
				require.NotNil(t, stale)
				require.False(t, stale.IsFresh(c.cache.clock.NowNano()))

				tt.change(c, tl)
				before := tl.calls.Load() + tbl.calls.Load()
				if bulk {
					c.cache.bulkRefreshKeys(context.Background(), []int{1}, tbl, false)
				} else {
					c.cache.refreshKey(context.Background(), 1, tl, false)
				}
				require.Equal(t, before, tl.calls.Load()+tbl.calls.Load(), "bulk=%v", bulk)
				require.Nil(t, c.cache.singleflight.getCall(1), "bulk=%v", bulk)
			}
		})
	}
}

func TestCache_RemovalDropsCommittedLoad(t *testing.T) {
	t.Parallel()

	// A load has written its value but is still registered when the entry is evicted or
	// expires. A Get after the removal must load the key again instead of joining the finished
	// load and getting back the removed value.
	tests := []struct {
		name   string
		remove func(c *Cache[int, int], clock *nonTickingClock)
	}{
		{
			name: "evicted",
			remove: func(c *Cache[int, int], _ *nonTickingClock) {
				c.cache.evictNode(c.cache.hashmap.Get(1))
			},
		},
		{
			name: "expired",
			remove: func(c *Cache[int, int], clock *nonTickingClock) {
				clock.Sleep(2 * time.Minute)
				c.cache.expireNode(c.cache.hashmap.Get(1), c.cache.clock.NowNano())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			clock := newNonTickingClock()
			c := Must(&Options[int, int]{
				MaximumSize:      100,
				ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
				Clock:            clock,
			})
			c.cache.singleflight.init()

			// The load writes its value; its call is deleted and its waiters woken only after.
			cl, shouldLoad := c.cache.singleflight.startLoad(1, 0)
			require.True(t, shouldLoad)
			cl.value = 10
			c.cache.commitCall(cl)
			require.NotNil(t, c.cache.hashmap.Get(1))

			tt.remove(c, clock)
			require.Nil(t, c.cache.hashmap.Get(1))
			require.Nil(t, c.cache.singleflight.getCall(1), "the committed load is still registered")
			cl.cancel()

			tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
				return key * 20, nil
			})
			v, err := c.Get(context.Background(), 1, tl)
			require.NoError(t, err)
			require.Equal(t, 20, v)
			require.Equal(t, uint64(1), tl.loads.Load())
		})
	}
}

func TestCache_RemovalKeepsLoadInFlight(t *testing.T) {
	t.Parallel()

	// A load that has not committed yet is kept when the entry it replaces is evicted.
	c := Must(&Options[int, int]{MaximumSize: 100})
	c.Set(1, 1)
	c.cache.singleflight.init()
	cl, shouldLoad := c.cache.singleflight.startLoad(1, 0)
	require.True(t, shouldLoad)

	c.cache.evictNode(c.cache.hashmap.Get(1))
	require.Same(t, cl, c.cache.singleflight.getCall(1))
	cl.cancel()
}

type panickingClock struct {
	*nonTickingClock
	panics atomic.Bool
}

func (c *panickingClock) NowNano() int64 {
	if c.panics.Load() {
		panic("clock")
	}
	return c.nonTickingClock.NowNano()
}

func TestCache_ClockPanicDoesNotStrandRefresh(t *testing.T) {
	t.Parallel()

	// The clock is user code. If it panics while a read requests a refresh, the panic is logged,
	// and the refresh must not stay registered: every later refresh of the key would join it, and
	// none would ever run.
	for _, bulk := range []bool{false, true} {
		clock := &panickingClock{nonTickingClock: newNonTickingClock()}
		c := Must(&Options[int, int]{
			MaximumSize:       100,
			RefreshCalculator: RefreshWriting[int, int](time.Minute),
			Clock:             clock,
			Executor:          func(fn func()) { fn() },
		})
		c.cache.singleflight.init()
		tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
			return key * 10, nil
		})
		tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
			res := make(map[int]int, len(keys))
			for _, k := range keys {
				res[k] = k * 10
			}
			return res, nil
		})

		c.Set(1, 1)
		clock.Sleep(2 * time.Minute)
		stale := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
		require.NotNil(t, stale)

		clock.panics.Store(true)
		require.NotPanics(t, func() {
			if bulk {
				c.cache.bulkRefreshKeys(context.Background(), []int{1}, tbl, false)
			} else {
				c.cache.refreshKey(context.Background(), 1, tl, false)
			}
		}, "bulk=%v", bulk)
		clock.panics.Store(false)
		require.Nil(t, c.cache.singleflight.getCall(1), "bulk=%v", bulk)
	}
}

// exitingClock panics or calls runtime.Goexit when it is read while fail, if set, returns true.
type exitingClock struct {
	*nonTickingClock
	goexit bool
	fail   atomic.Pointer[func() bool]
}

func (c *exitingClock) NowNano() int64 {
	if f := c.fail.Load(); f != nil && (*f)() {
		if c.goexit {
			runtime.Goexit()
		}
		panic("clock")
	}
	return c.nonTickingClock.NowNano()
}

func TestCache_ClockFailureDoesNotStrandEarlierKeysOfBulkRefresh(t *testing.T) {
	t.Parallel()

	// A bulk refresh registers its keys one by one and reads the clock under each key's bucket
	// lock. If the clock panics or calls runtime.Goexit while a later key is registered, the
	// calls registered for the earlier keys are finished too: left registered, every later
	// refresh of those keys would join them, and none would ever run.
	for _, goexit := range []bool{false, true} {
		for _, manual := range []bool{false, true} {
			t.Run(fmt.Sprintf("goexit=%v/manual=%v", goexit, manual), func(t *testing.T) {
				t.Parallel()

				clock := &exitingClock{nonTickingClock: newNonTickingClock(), goexit: goexit}
				c := Must(&Options[int, int]{
					MaximumSize:       100,
					RefreshCalculator: RefreshWriting[int, int](time.Minute),
					Clock:             clock,
					Logger:            &recordingLogger{},
					Executor:          func(fn func()) { fn() },
				})
				c.cache.singleflight.init()
				tbl := newTestBulkLoader[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
					res := make(map[int]int, len(keys))
					for _, k := range keys {
						res[k] = k * 10
					}
					return res, nil
				})

				c.Set(1, 1)
				c.Set(2, 2)
				clock.Sleep(2 * time.Minute)

				// fails once key 1 is registered, while key 2 is
				whileSecondKey := func() bool {
					return c.cache.singleflight.getCall(1) != nil && c.cache.singleflight.getCall(2) == nil
				}
				clock.fail.Store(&whileSecondKey)
				refresh := func() {
					if manual {
						c.BulkRefresh(context.Background(), []int{1, 2}, tbl)
					} else {
						_, _ = c.BulkGet(context.Background(), []int{1, 2}, tbl)
					}
				}
				switch {
				case goexit:
					done := make(chan struct{})
					go func() {
						defer close(done)
						refresh()
					}()
					<-done
				case manual:
					require.Panics(t, refresh)
				default:
					require.NotPanics(t, refresh)
				}
				clock.fail.Store(nil)

				require.Nil(t, c.cache.singleflight.getCall(1))
				require.Nil(t, c.cache.singleflight.getCall(2))
				completes(t, "a refresh after the clock failed", func() {
					res := <-c.BulkRefresh(context.Background(), []int{1, 2}, tbl)
					require.Len(t, res, 2)
					for _, r := range res {
						require.NoError(t, r.Err)
						require.Equal(t, r.Key*10, r.Value)
					}
				})
			})
		}
	}
}

func TestCache_LoadKeepsValueWrittenBeforeItsRegistration(t *testing.T) {
	t.Parallel()

	// A write cancels the loads registered for its key before it stores its value, so a Get
	// that misses the key and registers a load in between is not cancelled. The load then finds
	// the written value when it completes: the value stays, and the load returns it.
	tests := []struct {
		name    string
		loadErr error
	}{
		{name: "loaded"},
		{name: "not found", loadErr: ErrNotFound},
		{name: "failed", loadErr: errors.New("load failed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, bulk := range []bool{false, true} {
				c := Must(&Options[int, int]{})
				c.cache.singleflight.init()

				// The load is registered after the write: as if the Get had missed the key before
				// the write stored its value.
				c.Set(1, 2)
				cl, shouldLoad := c.cache.singleflight.startLoad(1, 0)
				require.True(t, shouldLoad)

				if bulk {
					_ = c.cache.singleflight.doBulkCall(context.Background(), map[int]*call[int, int]{1: cl},
						func(context.Context, []int) (map[int]int, error) {
							if tt.loadErr != nil {
								return nil, tt.loadErr
							}
							return map[int]int{1: 1}, nil
						})
				} else {
					_ = c.cache.singleflight.doCall(context.Background(), cl, func(context.Context, int) (int, error) {
						return 1, tt.loadErr
					})
				}

				v, ok := c.GetIfPresent(1)
				require.True(t, ok, "bulk=%v", bulk)
				require.Equal(t, 2, v, "bulk=%v", bulk)
				require.NoError(t, cl.err, "bulk=%v", bulk)
				require.Equal(t, 2, cl.value, "bulk=%v", bulk)
			}
		})
	}
}

func TestCache_ReadsDuringRefreshSubmitNoTasks(t *testing.T) {
	t.Parallel()

	// While a refresh of a key is in flight, a read that finds the key stale has nothing to do.
	// A task that only waited for the refresh would take an executor slot for the whole reload:
	// with an executor that runs a bounded number of tasks, enough stale reads take every slot,
	// the reads block on the submission, and so does the refresh queued behind them.
	ctx := context.Background()
	clock := newNonTickingClock()
	var submitted atomic.Int64
	c := Must(&Options[int, int]{
		RefreshCalculator: RefreshWriting[int, int](time.Minute),
		Clock:             clock,
		Executor: func(fn func()) {
			submitted.Add(1)
			go fn()
		},
	})
	release := make(chan struct{})
	tl := newTestLoader[int, int](func(context.Context, int) (int, error) {
		<-release
		return 2, nil
	})
	tbl := newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
		<-release
		return map[int]int{1: 2}, nil
	})

	c.Set(1, 1)
	clock.Sleep(2 * time.Minute)
	v, err := c.Get(ctx, 1, tl)
	require.NoError(t, err)
	require.Equal(t, 1, v)
	require.Equal(t, int64(1), submitted.Load())

	for range 10 {
		v, err := c.Get(ctx, 1, tl)
		require.NoError(t, err)
		require.Equal(t, 1, v)
		res, err := c.BulkGet(ctx, []int{1}, tbl)
		require.NoError(t, err)
		require.Equal(t, map[int]int{1: 1}, res)
	}
	// A manual refresh that joins the in-flight one still reports its result.
	single := c.Refresh(ctx, 1, tl)
	bulk := c.BulkRefresh(ctx, []int{1}, tbl)
	require.Equal(t, int64(1), submitted.Load())

	close(release)
	require.Equal(t, RefreshResult[int, int]{Key: 1, Value: 2}, <-single)
	require.Equal(t, []RefreshResult[int, int]{{Key: 1, Value: 2}}, <-bulk)
	require.Equal(t, uint64(1), tl.calls.Load()+tbl.calls.Load())
}

func TestCache_ReadDuringInvalidateStartsNoRefresh(t *testing.T) {
	t.Parallel()

	// A read that finds the node while an invalidation removes it sees the node stale, since a
	// removed node is not fresh. A refresh of it would be discarded anyway, and it would hold
	// the key's call slot for loads that start after the invalidation.
	ctx := context.Background()
	release := make(chan struct{})
	defer close(release)
	tl := newTestLoader[int, int](func(context.Context, int) (int, error) {
		<-release
		return 2, nil
	})
	tbl := newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
		<-release
		return map[int]int{1: 2}, nil
	})
	for _, bulk := range []bool{false, true} {
		var c *Cache[int, int]
		c = Must(&Options[int, int]{
			// nodes are retired on removal only in a cache with maintenance
			MaximumSize:       100,
			RefreshCalculator: RefreshWriting[int, int](time.Minute),
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				if e.Cause != CauseInvalidation {
					return
				}
				if bulk {
					_, _ = c.BulkGet(ctx, []int{e.Key}, tbl)
				} else {
					_, _ = c.Get(ctx, e.Key, tl)
				}
			},
		})

		c.Set(1, 1)
		c.Invalidate(1)
		require.Nil(t, c.cache.singleflight.getCall(1), "bulk=%v", bulk)
		require.Zero(t, tl.calls.Load()+tbl.calls.Load(), "bulk=%v", bulk)
	}
}

func TestCache_CallSupersedesRefreshOfRemovedNode(t *testing.T) {
	t.Parallel()

	// A refresh that was registered after its base had been removed or replaced cannot write
	// its result, so it is not joined: the next call for the key replaces it. A Get after an
	// invalidation would otherwise get the reload of the invalidated value, and a stale
	// replacing node would not be refreshed until the doomed refresh had finished.
	tests := []struct {
		name string
		// replaced writes the key again before the doomed refresh is registered
		replaced bool
		run      func(t *testing.T, c *Cache[int, int], doomed *call[int, int])
	}{
		{
			name: "Get",
			run: func(t *testing.T, c *Cache[int, int], _ *call[int, int]) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				v, err := c.Get(ctx, 1, newTestLoader[int, int](func(context.Context, int) (int, error) {
					return 5, nil
				}))
				require.NoError(t, err)
				require.Equal(t, 5, v)
			},
		},
		{
			name: "BulkGet",
			run: func(t *testing.T, c *Cache[int, int], _ *call[int, int]) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				res, err := c.BulkGet(ctx, []int{1}, newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
					return map[int]int{1: 5}, nil
				}))
				require.NoError(t, err)
				require.Equal(t, map[int]int{1: 5}, res)
			},
		},
		{
			name:     "refresh of the replacing node",
			replaced: true,
			run: func(t *testing.T, c *Cache[int, int], doomed *call[int, int]) {
				n := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
				cl, shouldLoad := c.cache.singleflight.startRefresh(1, n)
				require.True(t, shouldLoad)
				require.NotSame(t, doomed, cl)
				require.Same(t, cl, c.cache.singleflight.getCall(1))
				c.cache.singleflight.adopt(cl, c.cache.nodeManager.Value(n), 0, n)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := Must(&Options[int, int]{
				RefreshCalculator: RefreshWriting[int, int](time.Minute),
			})
			c.cache.singleflight.init()
			c.Set(1, 1)
			base := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
			c.Invalidate(1)
			if tt.replaced {
				c.Set(1, 3)
			}
			// The writes have run before the refresh was registered, so they did not cancel it.
			doomed, shouldLoad := c.cache.singleflight.startRefresh(1, base)
			require.True(t, shouldLoad)
			defer doomed.cancel()

			tt.run(t, c, doomed)
		})
	}
}

func TestCache_ExtraBulkEntryKeepsInvalidation(t *testing.T) {
	t.Parallel()

	// A bulk loader may return keys that were not asked for. They have no call of their own for an
	// invalidation to cancel, so an extra value that the loader read before the key was
	// invalidated must not be cached after the invalidation has returned.
	tests := []struct {
		name    string
		present bool
		bulk    func(ctx context.Context, c *Cache[int, int], bl BulkLoader[int, int])
	}{
		{
			name: "BulkGet, absent",
			bulk: func(ctx context.Context, c *Cache[int, int], bl BulkLoader[int, int]) {
				_, _ = c.BulkGet(ctx, []int{1}, bl)
			},
		},
		{
			name:    "BulkGet, present",
			present: true,
			bulk: func(ctx context.Context, c *Cache[int, int], bl BulkLoader[int, int]) {
				_, _ = c.BulkGet(ctx, []int{1}, bl)
			},
		},
		{
			name: "BulkRefresh",
			bulk: func(ctx context.Context, c *Cache[int, int], bl BulkLoader[int, int]) {
				<-c.BulkRefresh(ctx, []int{1}, bl)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := Must(&Options[int, int]{
				RefreshCalculator: RefreshWriting[int, int](time.Minute),
			})
			if tt.present {
				c.Set(2, 1)
			}
			started := make(chan struct{})
			proceed := make(chan struct{})
			bl := newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
				close(started)
				<-proceed
				return map[int]int{1: 10, 2: 20}, nil
			})

			done := make(chan struct{})
			go func() {
				defer close(done)
				tt.bulk(context.Background(), c, bl)
			}()
			<-started
			c.Invalidate(2)
			close(proceed)
			<-done

			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, 10, v)
			v, ok = c.GetIfPresent(2)
			require.False(t, ok, "the invalidated key holds %d", v)
		})
	}
}

type splitLoader struct {
	load   func(ctx context.Context, key int) (int, error)
	reload func(ctx context.Context, key, oldValue int) (int, error)
}

func (l splitLoader) Load(ctx context.Context, key int) (int, error) { return l.load(ctx, key) }

func (l splitLoader) Reload(ctx context.Context, key, oldValue int) (int, error) {
	return l.reload(ctx, key, oldValue)
}

func TestCache_GetJoinedRefreshNotWritten(t *testing.T) {
	t.Parallel()

	// A Get that misses a key may join a refresh of it. If the cache does not write the
	// refresh's result, the Get returns the key's value in the cache, or loads the key itself:
	// the result it waited for is not a value of the key.
	ctx := context.Background()
	load5 := func(context.Context, int) (int, error) { return 5, nil }
	tests := []struct {
		name string
		// start registers a refresh, and change, called once a Get has joined it, makes the cache
		// refuse its result
		start  func(c *Cache[int, int], clock *nonTickingClock)
		change func(c *Cache[int, int], clock *nonTickingClock)
		want   int
	}{
		{
			name: "refresh of an absent key, cancelled by SetIfAbsent",
			start: func(c *Cache[int, int], _ *nonTickingClock) {
				c.Refresh(ctx, 1, splitLoader{load: func(context.Context, int) (int, error) {
					return 2, nil
				}})
			},
			change: func(c *Cache[int, int], _ *nonTickingClock) {
				_, inserted := c.SetIfAbsent(1, 3)
				require.True(t, inserted)
			},
			want: 3,
		},
	}
	for _, tt := range tests {
		for _, bulk := range []bool{false, true} {
			// Tasks wait in a queue until run: the refresh until a Get has joined it, and the
			// maintenance, which would remove an expired node and drop its refresh before the Get
			// joins it.
			var q queuedExecutor
			run := q.run
			clock := newNonTickingClock()
			c := Must(&Options[int, int]{
				ExpiryCalculator:  ExpiryWriting[int, int](time.Minute),
				RefreshCalculator: RefreshWriting[int, int](10 * time.Second),
				Clock:             clock,
				Executor:          q.execute,
			})
			tt.start(c, clock)

			got := make(chan getResult, 1)
			go func() {
				if bulk {
					res, err := c.BulkGet(ctx, []int{1}, newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
						return map[int]int{1: 5}, nil
					}))
					got <- getResult{res[1], err}
					return
				}
				v, err := c.Get(ctx, 1, splitLoader{load: load5})
				got <- getResult{v, err}
			}()
			waitForJoinedLoad(t)
			tt.change(c, clock)
			run()

			r := <-got
			require.NoError(t, r.err, "%s, bulk=%v", tt.name, bulk)
			require.Equal(t, tt.want, r.value, "%s, bulk=%v", tt.name, bulk)
			v, ok := c.GetIfPresent(1)
			require.True(t, ok, "%s, bulk=%v", tt.name, bulk)
			require.Equal(t, tt.want, v, "%s, bulk=%v", tt.name, bulk)
		}
	}
}

func TestCache_GetDoesNotJoinRefreshOfExpiredEntry(t *testing.T) {
	t.Parallel()

	// A Get that misses a key because its entry has expired does not join the refresh of that
	// entry: the cache refuses the refresh's result, and the Get would wait for the reload only to
	// load the key afterwards.
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			t.Parallel()

			forEachSpec(t, cacheSpec{expiry: withExpiry, refresh: withRefresh}, func(t *testing.T, cc *cacheContext) {
				cc.cache.Set(1, 1)
				cc.run()
				// The read finds the entry stale, and its refresh waits in the queue.
				cc.advance(specRefresh + 10*time.Second)
				v, err := cc.cache.Get(1, splitLoader{reload: func(context.Context, int, int) (int, error) { return 2, nil }})
				require.NoError(t, err)
				require.Equal(t, 1, v)
				cc.advance(2 * specExpiry)

				got := make(chan getResult, 1)
				go func() {
					if bulk {
						res, err := cc.cache.BulkGet([]int{1}, newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
							return map[int]int{1: 5}, nil
						}))
						got <- getResult{res[1], err}
						return
					}
					v, err := cc.cache.Get(1, splitLoader{load: func(context.Context, int) (int, error) { return 5, nil }})
					got <- getResult{v, err}
				}()
				select {
				case r := <-got:
					require.NoError(t, r.err)
					require.Equal(t, 5, r.value)
				case <-time.After(5 * time.Second):
					cc.run()
					<-got
					t.Fatal("the Get waited for the refresh of the expired entry")
				}
				cc.run()
				cc.requireValue(t, 1, 5)
			})
		})
	}
}

func TestCache_GetThatJoinedRefreshOfExpiringEntryLoads(t *testing.T) {
	t.Parallel()

	// A Get that read the clock before the entry expired joins its refresh. The entry expires
	// before the refresh completes, so its result is refused, and the Get loads the key itself.
	ctx := context.Background()
	var q queuedExecutor
	clock := newNonTickingClock()
	c := Must(&Options[int, int]{
		ExpiryCalculator:  ExpiryWriting[int, int](time.Minute),
		RefreshCalculator: RefreshWriting[int, int](10 * time.Second),
		Clock:             clock,
		Executor:          q.execute,
	})
	c.Set(1, 1)
	clock.Sleep(30 * time.Second)
	v, err := c.Get(ctx, 1, splitLoader{reload: func(context.Context, int, int) (int, error) {
		return 2, nil
	}})
	require.NoError(t, err)
	require.Equal(t, 1, v)
	missedAt := clock.NowNano()

	got := make(chan getResult, 1)
	go func() {
		// Get's loop with a clock reading taken before the expiry
		nowNano := missedAt
		for {
			v, retry, err := c.cache.loadOrJoin(ctx, 1, splitLoader{load: func(context.Context, int) (int, error) {
				return 5, nil
			}}, nowNano)
			if !retry {
				got <- getResult{v, err}
				return
			}
			nowNano = c.cache.clock.NowNano()
		}
	}()
	waitForJoinedLoad(t)
	clock.Sleep(time.Minute)
	q.run()

	r := <-got
	require.NoError(t, r.err)
	require.Equal(t, 5, r.value)
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 5, v)
}

func TestCache_GetJoinedFailedRefreshOfLiveValue(t *testing.T) {
	t.Parallel()

	// A Get that misses a key may join a refresh of a value written right after the miss. If the
	// reload fails, or the refresh is abandoned because the executor fails, the cache keeps the
	// value, and the Get returns it, as a load that finds a value written during it does: the
	// refresh's error is not a result of the Get's own load.
	ctx := context.Background()
	tests := []struct {
		name   string
		reload func(context.Context, int, int) (int, error)
		// executor, if set, fails the executor once the Get has joined the refresh, which then
		// never runs
		executor func()
	}{
		{
			name: "error",
			reload: func(context.Context, int, int) (int, error) {
				return 0, errors.New("reload failed")
			},
		},
		{
			name: "panic",
			reload: func(context.Context, int, int) (int, error) {
				panic("reload panicked")
			},
		},
		{name: "executor panic", executor: func() { panic("executor failed") }},
		{name: "executor Goexit", executor: runtime.Goexit},
	}
	for _, tt := range tests {
		for _, bulk := range []bool{false, true} {
			// The refresh waits in the queue, or in the failing executor, until the Get has
			// joined it.
			var q queuedExecutor
			var armed atomic.Bool
			entered, joined := make(chan struct{}), make(chan struct{})
			c := Must(&Options[int, int]{
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Executor: func(fn func()) {
					if armed.CompareAndSwap(true, false) {
						close(entered)
						<-joined
						tt.executor()
					}
					q.execute(fn)
				},
				Logger: &recordingLogger{},
			})
			c.cache.singleflight.init()
			// The Get misses the key, then another goroutine writes it and requests a refresh
			// before the Get registers its load.
			nowNano := c.cache.clock.NowNano()
			n, _ := c.cache.getNode(1, nowNano)
			require.Nil(t, n)
			c.Set(1, 1)
			if tt.executor == nil {
				c.Refresh(ctx, 1, splitLoader{reload: tt.reload})
			} else {
				armed.Store(true)
				go func() {
					// a manual Refresh panics with its executor
					defer func() { _ = recover() }()
					c.Refresh(ctx, 1, splitLoader{reload: func(context.Context, int, int) (int, error) {
						return 2, nil
					}})
				}()
				<-entered
			}

			got := make(chan getResult, 1)
			go func() {
				if bulk {
					res := make(map[int]int, 1)
					retry, errs, err := c.cache.bulkLoadOrJoin(ctx, map[int]*call[int, int]{1: nil},
						newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
							return map[int]int{1: 5}, nil
						}), res, nil)
					if len(retry) > 0 {
						err = errors.Join(err, errors.New("retry"))
					}
					got <- getResult{res[1], errors.Join(append(errs, err)...)}
					return
				}
				v, retry, err := c.cache.loadOrJoin(ctx, 1, splitLoader{load: func(context.Context, int) (int, error) {
					return 5, nil
				}}, nowNano)
				if retry {
					err = errors.Join(err, errors.New("retry"))
				}
				got <- getResult{v, err}
			}()
			waitForJoinedLoad(t)
			close(joined)
			q.run()

			r := <-got
			require.NoError(t, r.err, "%s, bulk=%v", tt.name, bulk)
			require.Equal(t, 1, r.value, "%s, bulk=%v", tt.name, bulk)
			v, ok := c.GetIfPresent(1)
			require.True(t, ok, "%s, bulk=%v", tt.name, bulk)
			require.Equal(t, 1, v, "%s, bulk=%v", tt.name, bulk)
		}
	}
}

// A Get that joins a refresh whose base is not a live value gets the refresh's result, as one
// that joins a load does: a failed load of an absent key returns its error, and a reload that
// finds the key gone removes it and reports it not found.
func TestCache_GetJoinedRefreshWithoutLiveValue(t *testing.T) {
	ctx := context.Background()
	loadErr := errors.New("load failed")
	tests := []struct {
		name string
		// live writes the key before the refresh is requested
		live   bool
		loader splitLoader
		check  func(t *testing.T, r getResult, bulk bool)
	}{
		{
			name:   "failed load of an absent key",
			loader: splitLoader{load: func(context.Context, int) (int, error) { return 0, loadErr }},
			check: func(t *testing.T, r getResult, _ bool) {
				require.ErrorIs(t, r.err, loadErr)
			},
		},
		{
			name: "reload that finds the key gone",
			live: true,
			loader: splitLoader{reload: func(context.Context, int, int) (int, error) {
				return 0, ErrNotFound
			}},
			check: func(t *testing.T, r getResult, bulk bool) {
				if bulk {
					// BulkGet leaves a key that is not found out of its result
					require.NoError(t, r.err)
					return
				}
				require.ErrorIs(t, r.err, ErrNotFound)
			},
		},
	}
	for _, tt := range tests {
		for _, bulk := range []bool{false, true} {
			// not parallel, nor is the test: waitForJoinedLoad tells goroutines apart by the
			// top-level test
			t.Run(fmt.Sprintf("%s/bulk=%v", tt.name, bulk), func(t *testing.T) {
				// The refresh waits in the queue until the Get has joined it.
				var q queuedExecutor
				c := Must(&Options[int, int]{
					RefreshCalculator: RefreshWriting[int, int](time.Hour),
					Executor:          q.execute,
					Logger:            &recordingLogger{},
				})
				c.cache.singleflight.init()
				nowNano := c.cache.clock.NowNano()
				n, _ := c.cache.getNode(1, nowNano)
				require.Nil(t, n)
				if tt.live {
					c.Set(1, 1)
				}
				c.Refresh(ctx, 1, tt.loader)

				got := make(chan getResult, 1)
				go func() {
					if bulk {
						res := make(map[int]int, 1)
						retry, errs, err := c.cache.bulkLoadOrJoin(ctx, map[int]*call[int, int]{1: nil},
							newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
								return map[int]int{1: 5}, nil
							}), res, nil)
						if len(retry) > 0 {
							err = errors.Join(err, errors.New("retry"))
						}
						got <- getResult{res[1], errors.Join(append(errs, err)...)}
						return
					}
					v, retry, err := c.cache.loadOrJoin(ctx, 1, splitLoader{load: func(context.Context, int) (int, error) {
						return 5, nil
					}}, nowNano)
					if retry {
						err = errors.Join(err, errors.New("retry"))
					}
					got <- getResult{v, err}
				}()
				waitForJoinedLoad(t)
				q.run()

				tt.check(t, <-got, bulk)
				_, ok := c.GetIfPresent(1)
				require.False(t, ok)
			})
		}
	}
}

func TestCache_GetStopsReloadingInvalidatedKeyWhenContextEnds(t *testing.T) {
	t.Parallel()

	// Each Invalidate cancels the load of its key, and the Get loads it again. The loader ignores
	// ctx, so only the Get's own check ends the reloads once ctx is cancelled.
	const maxLoads = 100
	tests := []struct {
		name string
		get  func(ctx context.Context, c *Cache[int, int], load LoaderFunc[int, int]) error
	}{
		{name: "Get", get: func(ctx context.Context, c *Cache[int, int], load LoaderFunc[int, int]) error {
			_, err := c.Get(ctx, 1, load)
			return err
		}},
		{name: "BulkGet", get: func(ctx context.Context, c *Cache[int, int], load LoaderFunc[int, int]) error {
			_, err := c.BulkGet(ctx, []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
				v, err := load(ctx, keys[0])
				return map[int]int{keys[0]: v}, err
			}))
			return err
		}},
	}
	for _, tt := range tests {
		c := Must(&Options[int, int]{})
		ctx, cancel := context.WithCancel(context.Background())
		started, release := make(chan struct{}), make(chan struct{})
		var loads atomic.Int64
		load := LoaderFunc[int, int](func(context.Context, int) (int, error) {
			// Invalidated during each load until maxLoads, so that a Get that keeps reloading
			// still returns.
			if loads.Add(1) < maxLoads {
				started <- struct{}{}
				<-release
			}
			return 1, nil
		})
		done := make(chan struct{})
		go func() {
			for n := 1; n < maxLoads; n++ {
				select {
				case <-started:
				case <-done:
					return
				}
				c.Invalidate(1)
				if n == 3 {
					cancel()
				}
				release <- struct{}{}
			}
		}()
		err := tt.get(ctx, c, load)
		close(done)
		if !errors.Is(err, context.Canceled) || loads.Load() != 3 {
			t.Fatalf("%s: err = %v after %d loads, want context.Canceled after 3", tt.name, err, loads.Load())
		}
		cancel()
	}
}

// shortReadExpiry gives entries a minute and moves their deadline to 10 seconds on a read.
type shortReadExpiry struct{}

func (shortReadExpiry) ExpireAfterCreate(Entry[int, int]) time.Duration { return time.Minute }

func (shortReadExpiry) ExpireAfterUpdate(Entry[int, int], int) time.Duration { return time.Minute }

func (shortReadExpiry) ExpireAfterRead(Entry[int, int]) time.Duration { return 10 * time.Second }

func TestCache_GetDoesNotTakeLoadedValueExpiredBeforeIt(t *testing.T) {
	t.Parallel()

	// A load hands its waiters a value from the cache before its call is deleted: the value it
	// wrote, the value written during the load, or one written by another load before it started
	// (adopt). A Get that misses the key in between, because the value has already expired,
	// joins the call: it must not return a value that expired before it started. The value
	// expires at the deadline the call recorded with it, or earlier if SetExpiresAfter or a read
	// whose ExpireAfterRead shortens the lifetime moves the deadline meanwhile.
	ctx := context.Background()
	starts := []struct {
		name string
		// start registers the load and runs the part of it that finds or writes its value; the
		// returned func finishes it
		start func(c *Cache[int, int]) (finish func())
	}{
		{
			name: "written",
			start: func(c *Cache[int, int]) func() {
				cl, _ := c.cache.singleflight.startLoad(1, 0)
				cl.value = 1
				m := c.cache.commitCall(cl)
				return func() {
					c.cache.singleflight.deleteCall(cl)
					cl.cancel()
					c.cache.publish(m)
				}
			},
		},
		{
			name: "written during the load",
			start: func(c *Cache[int, int]) func() {
				c.Set(1, 3)
				cl, _ := c.cache.singleflight.startLoad(1, 0)
				cl.value = 1
				m := c.cache.commitCall(cl)
				return func() {
					c.cache.singleflight.deleteCall(cl)
					cl.cancel()
					c.cache.publish(m)
				}
			},
		},
		{
			name: "adopted",
			start: func(c *Cache[int, int]) func() {
				c.Set(1, 3)
				cl, _ := c.cache.singleflight.startLoad(1, 0)
				value, expiresAt, n := c.cache.readForAdoption(cl, c.cache.clock.NowNano())
				return func() {
					c.cache.singleflight.adopt(cl, value, expiresAt, n)
				}
			},
		},
	}
	expirations := []struct {
		name   string
		expire func(c *Cache[int, int], clock *nonTickingClock)
	}{
		{name: "recorded deadline", expire: func(c *Cache[int, int], clock *nonTickingClock) {
			clock.Sleep(2 * time.Minute)
		}},
		{name: "SetExpiresAfter", expire: func(c *Cache[int, int], clock *nonTickingClock) {
			c.SetExpiresAfter(1, 10*time.Second)
			clock.Sleep(20 * time.Second)
		}},
		{name: "ExpireAfterRead", expire: func(c *Cache[int, int], clock *nonTickingClock) {
			c.GetIfPresent(1)
			clock.Sleep(20 * time.Second)
		}},
	}
	for _, st := range starts {
		for _, ex := range expirations {
			for _, bulk := range []bool{false, true} {
				name := fmt.Sprintf("%s, %s, bulk=%v", st.name, ex.name, bulk)
				clock := newNonTickingClock()
				c := Must(&Options[int, int]{
					ExpiryCalculator: shortReadExpiry{},
					Clock:            clock,
					// the tasks never run: maintenance would remove the expired entry, and with it the call
					Executor: func(func()) {},
				})
				c.cache.singleflight.init()
				finish := st.start(c)
				ex.expire(c, clock)

				got := make(chan getResult, 1)
				go func() {
					if bulk {
						res, err := c.BulkGet(ctx, []int{1}, newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
							return map[int]int{1: 5}, nil
						}))
						got <- getResult{res[1], err}
						return
					}
					v, err := c.Get(ctx, 1, newTestLoader[int, int](func(context.Context, int) (int, error) {
						return 5, nil
					}))
					got <- getResult{v, err}
				}()
				waitForJoinedLoad(t)
				finish()

				r := <-got
				require.NoError(t, r.err, name)
				require.Equal(t, 5, r.value, name)
			}
		}
	}
}

// A clock may count from any point, so a deadline of 0 is a time like any other.
func TestCache_GetDoesNotTakeLoadedValueExpiredAtZero(t *testing.T) {
	t.Parallel()

	clock := newNonTickingClock()
	clock.now.Store(-1)
	c := Must(&Options[int, int]{
		ExpiryCalculator: ExpiryCreating[int, int](time.Nanosecond),
		Clock:            clock,
		// the tasks never run: maintenance would remove the expired entry, and with it the call
		Executor: func(func()) {},
	})
	c.cache.singleflight.init()
	cl, _ := c.cache.singleflight.startLoad(1, 0)
	cl.value = 1
	m := c.cache.commitCall(cl)
	clock.now.Store(1)

	got := make(chan getResult, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, newTestLoader[int, int](func(context.Context, int) (int, error) {
			return 5, nil
		}))
		got <- getResult{v, err}
	}()
	waitForJoinedLoad(t)
	c.cache.singleflight.deleteCall(cl)
	cl.cancel()
	c.cache.publish(m)

	r := <-got
	require.NoError(t, r.err)
	require.Equal(t, 5, r.value)
}

func TestCache_GetDoesNotReturnLoadOfInvalidatedKey(t *testing.T) {
	t.Parallel()

	// An invalidation cancels the load of its key. When the load completes, the key has no
	// value, so the loaded value is not written, and it is not returned either: it was never in
	// the cache, and Invalidate has reported the key absent. The key is loaded again.
	ctx := context.Background()
	tests := []struct {
		name string
		get  func(c *Cache[int, int], load LoaderFunc[int, int]) (int, error)
		// waiter makes another goroutine own the load, so that the Get waits for it
		waiter bool
	}{
		{name: "Get", get: func(c *Cache[int, int], load LoaderFunc[int, int]) (int, error) {
			return c.Get(ctx, 1, load)
		}},
		{name: "BulkGet", get: func(c *Cache[int, int], load LoaderFunc[int, int]) (int, error) {
			res, err := c.BulkGet(ctx, []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
				v, err := load(ctx, keys[0])
				return map[int]int{keys[0]: v}, err
			}))
			return res[1], err
		}},
		{name: "waiting Get", waiter: true, get: func(c *Cache[int, int], load LoaderFunc[int, int]) (int, error) {
			return c.Get(ctx, 1, load)
		}},
	}
	for _, tt := range tests {
		c := Must(&Options[int, int]{})
		started := make(chan struct{})
		release := make(chan struct{})
		var loads atomic.Int64
		load := LoaderFunc[int, int](func(context.Context, int) (int, error) {
			if loads.Add(1) == 1 {
				close(started)
				<-release
				return 1, nil
			}
			return 2, nil
		})

		got := make(chan getResult, 1)
		if tt.waiter {
			go func() { _, _ = c.Get(ctx, 1, load) }()
			<-started
			go func() {
				v, err := tt.get(c, load)
				got <- getResult{v, err}
			}()
			waitForJoinedLoad(t)
		} else {
			go func() {
				v, err := tt.get(c, load)
				got <- getResult{v, err}
			}()
			<-started
		}
		_, invalidated := c.Invalidate(1)
		require.False(t, invalidated, tt.name)
		close(release)

		r := <-got
		require.NoError(t, r.err, tt.name)
		require.Equal(t, 2, r.value, tt.name)
		v, ok := c.GetIfPresent(1)
		require.True(t, ok, tt.name)
		require.Equal(t, 2, v, tt.name)
	}
}

func TestCache_LoadRegisteredWhileInvalidationIsAppliedDoesNotAdoptOldValue(t *testing.T) {
	t.Parallel()

	// An invalidation cancels the calls of its key before the hash table removes the node. A
	// Get that registers a load in between still finds the old node, but its re-check reads the
	// value under the bucket lock, so it waits for the removal: it loads the key rather than
	// adopt the invalidated value, which a Get that starts after the invalidation would join.
	tests := []struct {
		name       string
		invalidate func(c *Cache[int, int])
	}{
		{name: "Invalidate", invalidate: func(c *Cache[int, int]) { c.Invalidate(1) }},
		{name: "Compute", invalidate: func(c *Cache[int, int]) {
			c.Compute(1, func(int, bool) (int, ComputeOp) { return 0, InvalidateOp })
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				c        *Cache[int, int]
				adopting *call[int, int]
				sawOld   bool
				early    bool
				// the node the re-check adopted, nil if none
				adopted = make(chan node.Node, 1)
			)
			c = Must(&Options[int, int]{
				OnAtomicDeletion: func(DeletionEvent[int, int]) {
					// A Get registers its load, looks the key up and re-checks it: the node is
					// still there. The listener runs under the bucket lock, so nothing here may
					// fail the test.
					adopting, _ = c.cache.singleflight.startLoad(1, 0)
					sawOld = c.cache.getNodeQuietly(1, c.cache.clock.NowNano()) != nil
					go func() {
						_, _, n := c.cache.readForAdoption(adopting, c.cache.clock.NowNano())
						adopted <- n
					}()
					select {
					case n := <-adopted:
						early = true
						adopted <- n
					case <-time.After(50 * time.Millisecond):
					}
				},
			})
			c.cache.singleflight.init()
			c.Set(1, 1)
			tt.invalidate(c)
			require.NotNil(t, adopting)
			require.True(t, sawOld)
			require.False(t, early, "the re-check did not wait for the invalidation")
			require.Nil(t, <-adopted, "the re-check adopted the invalidated value")
			load5 := func(context.Context, int) (int, error) { return 5, nil }
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, c.cache.singleflight.doCall(ctx, adopting, load5))
			v, err := c.Get(ctx, 1, LoaderFunc[int, int](load5))
			require.NoError(t, err)
			require.Equal(t, 5, v)
		})
	}
}

func TestCache_EvictionDropsLoadThatAdoptedItsValue(t *testing.T) {
	t.Parallel()

	// A load that wins its call slot and finds a value in the cache adopts it. If the value is
	// evicted before the call is finished, a Get that starts after the eviction must not join
	// the call and get the evicted value.
	ctx := context.Background()
	load99 := LoaderFunc[int, int](func(context.Context, int) (int, error) { return 99, nil })

	t.Run("evicted after the read", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 100})
		c.cache.singleflight.init()
		c.Set(1, 1)
		n := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
		cl, _ := c.cache.singleflight.startLoad(1, 0)
		value, expiresAt, live := c.cache.readForAdoption(cl, c.cache.clock.NowNano())
		require.NotNil(t, live)
		require.Equal(t, 1, value)

		c.cache.evictNode(n) // before the call is finished
		require.Nil(t, c.cache.singleflight.getCall(1))
		v, err := c.Get(ctx, 1, load99)
		require.NoError(t, err)
		require.Equal(t, 99, v)
		c.cache.singleflight.adopt(cl, value, expiresAt, live)
	})
	t.Run("evicted before the read", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 100})
		c.cache.singleflight.init()
		c.Set(1, 1)
		n := c.cache.getNodeQuietly(1, c.cache.clock.NowNano())
		cl, _ := c.cache.singleflight.startLoad(1, 0)
		c.cache.evictNode(n) // after the lock-free check found the value
		_, _, live := c.cache.readForAdoption(cl, c.cache.clock.NowNano())
		require.Nil(t, live)
		c.cache.singleflight.deleteCall(cl)
		cl.cancel()
	})
}

// A write over an expired entry that has not been removed yet is the caller's miss: the climber's
// sample takes a miss rather than a hit, and the sketch still observes the key.
func TestCache_ReloadOfExpiredEntryIsAMiss(t *testing.T) {
	t.Parallel()

	writes := []struct {
		name  string
		write func(t *testing.T, c *Cache[int, string])
	}{
		{"set", func(t *testing.T, c *Cache[int, string]) {
			c.Set(1, "reloaded")
		}},
		{"compute", func(t *testing.T, c *Cache[int, string]) {
			v, ok := c.Compute(1, func(oldValue string, found bool) (string, ComputeOp) {
				require.False(t, found, "an expired entry is absent")
				return "reloaded", WriteOp
			})
			require.True(t, ok)
			require.Equal(t, "reloaded", v)
		}},
		{"load", func(t *testing.T, c *Cache[int, string]) {
			v, err := c.Get(context.Background(), 1, LoaderFunc[int, string](func(ctx context.Context, key int) (string, error) {
				return "reloaded", nil
			}))
			require.NoError(t, err)
			require.Equal(t, "reloaded", v)
		}},
	}
	for _, w := range writes {
		for _, boxed := range []bool{true, false} {
			// no periodic clean-up, which could remove the expired entry before the write
			clk := newNonTickingClock()
			c := Must(&Options[int, string]{
				MaximumSize:      100,
				Clock:            clk,
				ExpiryCalculator: ExpiryWriting[int, string](time.Second),
				Executor: func(fn func()) {
					fn()
				},
			})
			ci := c.cache
			for k := range 60 {
				c.Set(k, "v")
				if boxed {
					// Even a node that supports in-place updates must be replaced on expiration.
					c.Set(k, "v")
				}
			}
			c.CleanUp()
			// expired, but not removed until the next maintenance
			clk.Sleep(2 * time.Second)
			before := ci.hashmap.Get(1)

			ci.evictionMutex.Lock()
			p := ci.evictionPolicy
			require.False(t, p.sketch.isNotInitialized())
			hits, misses, freq := p.climber.sample.hits, p.climber.sample.misses, p.sketch.frequency(1)
			ci.evictionMutex.Unlock()

			w.write(t, c)
			require.False(t, before == ci.hashmap.Get(1), "%s: expired node reused", w.name)
			c.CleanUp()

			ci.evictionMutex.Lock()
			require.Equal(t, hits, p.climber.sample.hits, "%s, boxed %v: climber hits", w.name, boxed)
			require.Equal(t, misses+1, p.climber.sample.misses, "%s, boxed %v: climber misses", w.name, boxed)
			require.Equal(t, freq+1, p.sketch.frequency(1), "%s, boxed %v: sketch frequency", w.name, boxed)
			ci.evictionMutex.Unlock()
			validateCache(t, c)
		}
	}
}

// The read that starts a refresh is the request's access. Writing the reloaded value is not
// another one, whether it is applied in place or replaces the node.
func TestCache_RefreshCompletionIsNotAnAccess(t *testing.T) {
	t.Parallel()

	for _, inPlace := range []bool{true, false} {
		c := Must(&Options[int, string]{
			MaximumSize:       100,
			RefreshCalculator: RefreshWriting[int, string](time.Hour),
			Executor: func(fn func()) {
				fn()
			},
		})
		ci := c.cache
		for k := range 60 {
			c.Set(k, "v")
			if inPlace {
				// the second write boxes the node, so that the refresh is applied in place
				c.Set(k, "v")
			}
		}
		c.CleanUp()
		before := ci.hashmap.Get(1)

		ci.evictionMutex.Lock()
		p := ci.evictionPolicy
		require.False(t, p.sketch.isNotInitialized())
		hits, misses, freq := p.climber.sample.hits, p.climber.sample.misses, p.sketch.frequency(1)
		ci.evictionMutex.Unlock()

		res := <-c.Refresh(context.Background(), 1, LoaderFunc[int, string](func(ctx context.Context, key int) (string, error) {
			return "reloaded", nil
		}))
		require.NoError(t, res.Err)
		require.Equal(t, inPlace, before == ci.hashmap.Get(1), "in place")
		c.CleanUp()

		ci.evictionMutex.Lock()
		require.Equal(t, hits, p.climber.sample.hits, "in place %v: climber hits", inPlace)
		require.Equal(t, misses, p.climber.sample.misses, "in place %v: climber misses", inPlace)
		require.Equal(t, freq, p.sketch.frequency(1), "in place %v: sketch frequency", inPlace)
		ci.evictionMutex.Unlock()
		validateCache(t, c)
	}
}

// A Get of an absent key joins a refresh of it that waits in the executor's queue: the Get ends
// with its context, and one load serves the Get and the refresh once the executor runs it.
func TestCache_GetJoinsQueuedRefreshOfAbsentKey(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		queue []func()
	)
	c := Must(&Options[int, int]{
		RefreshCalculator: RefreshWriting[int, int](time.Hour),
		Executor: func(fn func()) {
			mu.Lock()
			queue = append(queue, fn)
			mu.Unlock()
		},
	})
	runQueue := func() {
		for {
			mu.Lock()
			if len(queue) == 0 {
				mu.Unlock()
				return
			}
			fn := queue[0]
			queue = queue[1:]
			mu.Unlock()
			fn()
		}
	}
	tl := newTestLoader[int, int](func(_ context.Context, key int) (int, error) {
		return key * 10, nil
	})

	refreshed := c.Refresh(context.Background(), 1, tl)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	timedOut := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, 1, tl)
		timedOut <- err
	}()
	select {
	case err := <-timedOut:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("Get waits for the queued refresh after its context is done")
	}
	require.Zero(t, tl.loads.Load())

	waiter := make(chan getResult, 1)
	go func() {
		v, err := c.Get(context.Background(), 1, tl)
		waiter <- getResult{v, err}
	}()
	waitForJoinedLoad(t)
	runQueue()
	r := <-refreshed
	require.NoError(t, r.Err)
	require.Equal(t, 10, r.Value)
	w := <-waiter
	require.NoError(t, w.err)
	require.Equal(t, 10, w.value)
	require.Equal(t, uint64(1), tl.loads.Load())
	runQueue()
}

// A load that wins its call slot and re-checks the map must read the clock under the bucket lock,
// not reuse the timestamp from before the miss: an entry written in between may have already
// expired by then, and a Refresh that starts after the expiration can join the load before
// readForAdoption runs. Adopting the expired entry would return it to the Refresh without calling
// the loader and leave the key absent.
func TestCache_AdoptionDoesNotTakeExpiredEntry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("Refresh joining a registered load before adoption", func(t *testing.T) {
		t.Parallel()

		clock := newNonTickingClock()
		c := Must(&Options[int, int]{
			Clock:             clock,
			ExpiryCalculator:  ExpiryWriting[int, int](time.Minute),
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
			// Keep the expired entry in the hash table so readForAdoption sees it.
			Executor: func(func()) {},
		})
		defer c.StopAllGoroutines()
		c.cache.singleflight.init()

		// A Get misses key 1 at t0.
		t0 := clock.NowNano()
		require.Nil(t, c.cache.getNodeQuietly(1, t0))

		// Key 1 is written and then expires before the Get reaches readForAdoption.
		c.Set(1, 1)
		clock.Sleep(2 * time.Minute)
		_, ok := c.GetIfPresent(1)
		require.False(t, ok)

		// The Get claims the call slot, and a Refresh called after the expiration joins it
		// because the entry has expired under the current clock.
		cl, shouldLoad := c.cache.singleflight.startLoad(1, t0)
		require.True(t, shouldLoad)
		refreshed := c.Refresh(ctx, 1, newTestLoader[int, int](func(context.Context, int) (int, error) {
			return 2, nil
		}))

		// readForAdoption must see that key 1 has expired under the current clock and refuse
		// to adopt it, so the Get loads the fresh value for itself and the joined Refresh.
		value, expiresAt, live := c.cache.readForAdoption(cl, t0)
		if live != nil {
			c.cache.singleflight.adopt(cl, value, expiresAt, live)
		} else {
			err := c.cache.singleflight.doCall(ctx, cl, func(context.Context, int) (int, error) {
				return 2, nil
			})
			require.NoError(t, err)
		}

		select {
		case res := <-refreshed:
			require.NoError(t, res.Err)
			require.Equal(t, 2, res.Value)
		case <-time.After(5 * time.Second):
			t.Fatal("Refresh did not receive the load result")
		}
		got, ok := c.GetIfPresent(1)
		require.True(t, ok)
		require.Equal(t, 2, got)
	})

	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			t.Parallel()

			forEachSpec(t, cacheSpec{expiry: withExpiry, executor: allExecutors}, func(t *testing.T, cc *cacheContext) {
				ctx := adoptionContext(cc, []int{1}, bulk, nil)
				if bulk {
					bl := newTestBulkLoader[int, int](func(context.Context, []int) (map[int]int, error) {
						return map[int]int{1: 2}, nil
					})
					res, err := cc.cache.BulkGetContext(ctx, []int{1}, bl)
					require.NoError(t, err)
					require.Equal(t, map[int]int{1: 2}, res)
					require.Equal(t, uint64(1), bl.loads.Load())
				} else {
					tl := newTestLoader[int, int](func(context.Context, int) (int, error) {
						return 2, nil
					})
					v, err := cc.cache.GetContext(ctx, 1, tl)
					require.NoError(t, err)
					require.Equal(t, 2, v)
					require.Equal(t, uint64(1), tl.loads.Load())
				}
				cc.requireValue(t, 1, 2)
			})
		})
	}
}

// Get and BulkGet check the context after the lookup misses, before claiming any calls.
// A write here does not re-enter the cache from a stats recorder or a clock callback.
type afterMissContext struct {
	context.Context
	afterMiss func()
}

func (ctx *afterMissContext) Err() error {
	ctx.afterMiss()
	return ctx.Context.Err()
}

func adoptionContext(cc *cacheContext, keys []int, bulk bool, onAdopt func()) context.Context {
	return &afterMissContext{Context: context.Background(), afterMiss: sync.OnceFunc(func() {
		for _, k := range keys {
			cc.cache.Set(k, k)
		}
		// Get uses the lookup time. BulkGet takes a fresh timestamp for the batch, so
		// advance just after that read, regardless of how often construction read the clock.
		if bulk {
			cc.clock.afterRead = func() {
				cc.advance(2 * specExpiry)
				cc.clock.afterRead = onAdopt
			}
		} else {
			cc.advance(2 * specExpiry)
			cc.clock.afterRead = onAdopt
		}
	})}
}

func TestCache_AdoptionWithoutExpirationDoesNotReadClock(t *testing.T) {
	t.Parallel()

	// Refresh enables the clock even though there is no expiration.
	clock := &countingClock{nonTickingClock: newNonTickingClock()}
	c := Must(&Options[int, int]{Clock: clock, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
	c.Set(1, 2)
	c.cache.singleflight.init()
	cl, owned := c.cache.singleflight.startLoad(1, 0)
	require.True(t, owned)
	before := clock.calls.Load()
	value, expiresAt, n := c.cache.readForAdoption(cl, 0)
	require.Equal(t, before, clock.calls.Load())
	require.NotNil(t, n)
	require.Equal(t, 2, value)
	c.cache.singleflight.adopt(cl, value, expiresAt, n)
}
