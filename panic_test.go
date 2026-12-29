// Copyright (c) 2025 Alexey Mayshev and contributors. All rights reserved.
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
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maypok86/otter/v2/internal/lossy"
	"github.com/maypok86/otter/v2/internal/xruntime"
	"github.com/maypok86/otter/v2/stats"
)

// recordingLogger records the messages logged at the error level.
type recordingLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *recordingLogger) Warn(ctx context.Context, msg string, err error) {}

func (l *recordingLogger) Error(ctx context.Context, msg string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, msg)
}

func (l *recordingLogger) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

// completes fails the test if fn does not return in time, which is how a lock left held by a
// panic shows up. The limit is generous: under -race and atomic coverage on a loaded CI runner,
// a test that recovers thousands of panics takes seconds.
func completes(t *testing.T, name string, fn func()) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not complete: a lock or a load was left behind", name)
	}
}

func syncExecutor(fn func()) {
	fn()
}

// A panicking weigher propagates to the caller, does not apply the write, and leaves the bucket
// usable, whether the write would have updated the entry in place or replaced its node.
func TestCache_PanicInCalculatorDoesNotApplyTheWrite(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{
		maximum: []maximumKind{weightBounded},
		weigher: func(_, value int) uint32 {
			if value < 0 {
				panic("weigher boom")
			}
			return 1
		},
		executor: allExecutors,
	}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.cache.Set(1, 1)
		require.PanicsWithValue(t, "weigher boom", func() { cc.cache.Set(1, -1) })
		require.PanicsWithValue(t, "weigher boom", func() { cc.cache.Set(2, -1) })
		cc.requireValue(t, 1, 1)
		cc.requireValue(t, 2, 0)

		completes(t, "Set after a panicking weigher", func() {
			cc.cache.Set(1, 2)
			cc.cache.Set(2, 2)
			cc.cache.CleanUp()
		})
		cc.run()
		cc.requireValue(t, 1, 2)
		cc.requireValue(t, 2, 2)
		cc.requireDeletions(t, DeletionEvent[int, int]{Key: 1, Value: 1, Cause: CauseReplacement})
	})
}

// A panicking ExpireAfterRead on SetIfAbsent of a live key runs under the bucket lock.
func TestCache_PanicInExpireAfterReadUnderBucketLock(t *testing.T) {
	t.Parallel()

	var fail sync.Map
	c := Must(&Options[int, int]{
		ExpiryCalculator: &expiryFunc{
			read: func(e Entry[int, int]) time.Duration {
				if _, ok := fail.Load(e.Key); ok {
					panic("read boom")
				}
				return time.Hour
			},
		},
	})
	c.Set(1, 1)
	fail.Store(1, struct{}{})
	require.PanicsWithValue(t, "read boom", func() { c.SetIfAbsent(1, 2) })
	fail.Delete(1)
	completes(t, "Set after a panicking ExpireAfterRead", func() { c.Set(1, 3) })
}

// expiryFunc is an ExpiryCalculator with a custom ExpireAfterRead.
type expiryFunc struct {
	read func(e Entry[int, int]) time.Duration
}

func (e *expiryFunc) ExpireAfterCreate(entry Entry[int, int]) time.Duration { return time.Hour }

func (e *expiryFunc) ExpireAfterUpdate(entry Entry[int, int], oldValue int) time.Duration {
	return time.Hour
}

func (e *expiryFunc) ExpireAfterRead(entry Entry[int, int]) time.Duration { return e.read(entry) }

// A panic of a deletion listener is logged: the operation completes and the cache stays
// consistent, also when the panic happens during maintenance or on the caller's goroutine.
func TestCache_PanicInListenersIsLogged(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{population: []populationKind{fullCache}, executor: allExecutors, logs: true}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.onDeletion = func(DeletionEvent[int, int]) { panic("on deletion boom") }
		cc.onAtomicDeletion = func(DeletionEvent[int, int]) { panic("on atomic deletion boom") }

		completes(t, "writes with panicking listeners", func() {
			// replacements, removals and, past the full population, evictions; every panic is
			// recovered and logged with its stack, so the loop is kept short
			for i := 0; i < 20; i++ {
				cc.cache.Set(i%15, i)
				cc.cache.Compute(i%15, func(int, bool) (int, ComputeOp) { return i, WriteOp })
				if i%7 == 0 {
					cc.cache.Invalidate(i % 15)
				}
			}
			cc.cache.CleanUp()
			cc.run()
		})
		if cc.maximum != unbounded {
			require.LessOrEqual(t, cc.cache.EstimatedSize(), specMaximum)
		}
		logged := strings.Join(cc.loggedMessages(), "\n")
		require.Contains(t, logged, "OnDeletion panicked")
		require.Contains(t, logged, "OnAtomicDeletion panicked")
	})
}

// A panic of a stats recorder is logged: the operation completes and the cache stays consistent,
// also when the panic happens during maintenance.
func TestCache_PanicInStatsIsLogged(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	c := Must(&Options[int, int]{
		MaximumSize:   10,
		Executor:      syncExecutor,
		Logger:        logger,
		StatsRecorder: &panickingRecorder{Counter: stats.NewCounter()},
	})

	completes(t, "writes with a panicking stats recorder", func() {
		for i := 0; i < 1000; i++ {
			c.Set(i%50, i)
			c.GetIfPresent(i % 50)
		}
		c.CleanUp()
	})
	require.LessOrEqual(t, c.EstimatedSize(), 10)
	validateCache(t, c)

	msgs := logger.get()
	require.Contains(t, msgs, "StatsRecorder.RecordHits panicked")
	require.Contains(t, msgs, "StatsRecorder.RecordEviction panicked")
}

type exitingRecorder struct {
	*stats.Counter
	exit *atomic.Bool
}

func (r *exitingRecorder) RecordEviction(weight uint32) {
	if r.exit.CompareAndSwap(true, false) {
		runtime.Goexit()
	}
	r.Counter.RecordEviction(weight)
}

// A RecordEviction that calls runtime.Goexit after maintenance has expired a node does not leave
// the node linked into the policy. An eviction for size would remove it again.
func TestCache_GoexitInRecordEvictionUnlinksTheRemovedNode(t *testing.T) {
	t.Parallel()

	var exit atomic.Bool
	clk := newNonTickingClock()
	c := Must(&Options[int, int]{
		MaximumSize:      10,
		ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
		Clock:            clk,
		StatsRecorder:    &exitingRecorder{Counter: stats.NewCounter(), exit: &exit},
		Executor:         syncExecutor,
	})
	for i := range 5 {
		c.Set(i, i)
	}
	c.CleanUp()

	clk.Sleep(2 * time.Minute)
	exit.Store(true)
	runExiting(c.CleanUp)
	require.False(t, exit.Load(), "RecordEviction was not called")
	validateCache(t, c)
}

type panickingRecorder struct {
	*stats.Counter
}

func (r *panickingRecorder) RecordHits(count int) { panic("stats boom") }

func (r *panickingRecorder) RecordEviction(weight uint32) { panic("stats boom") }

type panickingCauseRecorder struct {
	*stats.Counter
}

func (r *panickingCauseRecorder) RecordOverflow(weight uint32) { panic("stats boom") }

func (r *panickingCauseRecorder) RecordExpiration(weight uint32) { panic("stats boom") }

// A panic in a stats.EvictionCauseRecorder method is logged, and RecordEviction, called before it,
// still counts the eviction.
func TestCache_PanicInEvictionCauseRecorderIsLogged(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	clk := newNonTickingClock()
	counter := stats.NewCounter()
	c := Must(&Options[int, int]{
		MaximumSize:      10,
		ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
		Clock:            clk,
		Executor:         syncExecutor,
		Logger:           logger,
		StatsRecorder:    &panickingCauseRecorder{Counter: counter},
	})

	completes(t, "evictions with a panicking stats recorder", func() {
		for i := range 20 {
			c.Set(i, i)
		}
		c.CleanUp()
		clk.Sleep(2 * time.Minute)
		c.CleanUp()
	})
	require.Zero(t, c.EstimatedSize())
	require.EqualValues(t, 20, counter.Snapshot().Evictions)
	validateCache(t, c)

	msgs := logger.get()
	require.Contains(t, msgs, "StatsRecorder.RecordOverflow panicked")
	require.Contains(t, msgs, "StatsRecorder.RecordExpiration panicked")
}

type exitingCauseRecorder struct {
	*stats.Counter
	exit *atomic.Value
}

func (r *exitingCauseRecorder) RecordOverflow(weight uint32) {
	if r.exit.CompareAndSwap("RecordOverflow", "") {
		runtime.Goexit()
	}
}

func (r *exitingCauseRecorder) RecordExpiration(weight uint32) {
	if r.exit.CompareAndSwap("RecordExpiration", "") {
		runtime.Goexit()
	}
}

// A stats.EvictionCauseRecorder method that calls runtime.Goexit after maintenance has removed a
// node, for size or because it expired, does not leave the node linked into the policy.
func TestCache_GoexitInEvictionCauseRecorderUnlinksTheRemovedNode(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"RecordOverflow", "RecordExpiration"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			var exit atomic.Value
			exit.Store("")
			clk := newNonTickingClock()
			counter := stats.NewCounter()
			c := Must(&Options[int, int]{
				MaximumSize:      5,
				ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
				Clock:            clk,
				StatsRecorder:    &exitingCauseRecorder{Counter: counter, exit: &exit},
				Executor:         syncExecutor,
			})
			for i := range 5 {
				c.Set(i, i)
			}
			c.CleanUp()

			exit.Store(method)
			if method == "RecordOverflow" {
				runExiting(func() {
					c.Set(5, 5)
					c.CleanUp()
				})
			} else {
				clk.Sleep(2 * time.Minute)
				runExiting(c.CleanUp)
			}
			require.Empty(t, exit.Load(), "%s was not called", method)
			// RecordEviction runs first, so it counted the eviction during which maintenance exited.
			require.EqualValues(t, 1, counter.Snapshot().Evictions)
			validateCache(t, c)
		})
	}
}

// A panicking custom executor does not leave the eviction lock held.
func TestCache_PanicInExecutorDoesNotStopMaintenance(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	c := Must(&Options[int, int]{
		MaximumSize: 10,
		Logger:      logger,
		Executor: func(fn func()) {
			panic("executor boom")
		},
		OnDeletion: func(e DeletionEvent[int, int]) {},
	})

	completes(t, "writes with a panicking executor", func() {
		for i := 0; i < 5000; i++ {
			c.Set(i, i)
		}
		c.CleanUp()
		_ = c.GetMaximum()
	})
	require.LessOrEqual(t, c.EstimatedSize(), 10)
	require.NotEmpty(t, logger.get())
}

// An executor that calls runtime.Goexit while it is handed the drain does not keep the eviction
// lock: the drain is left required, and the next write or CleanUp runs it.
func TestCache_GoexitInExecutorDoesNotStopMaintenance(t *testing.T) {
	t.Parallel()

	var exit atomic.Bool
	exit.Store(true)
	c := Must(&Options[int, int]{
		MaximumSize: 10,
		Executor: func(fn func()) {
			if exit.CompareAndSwap(true, false) {
				runtime.Goexit()
			}
			fn()
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Set(0, 0)
	}()
	<-done
	require.False(t, exit.Load(), "the executor was not called")

	completes(t, "writes after the executor exited", func() {
		for i := 1; i < 5000; i++ {
			c.Set(i, i)
		}
		c.CleanUp()
	})
	require.LessOrEqual(t, c.EstimatedSize(), 10)
}

// The OnDeletion listener, when it runs on the writer, or an executor handed it may call
// runtime.Goexit. The write it reports has changed the table already, so it still reaches the
// policies: a new value is linked into them and can be evicted, and a removed one leaves them.
func TestCache_GoexitInOnDeletionStillUpdatesThePolicies(t *testing.T) {
	t.Parallel()

	for _, exiter := range []string{"listener", "executor"} {
		for _, tt := range []struct {
			name  string
			write func(c *Cache[int, [2]int])
		}{
			// The first update of an inline value replaces the node, and later ones are in place.
			{"replacement", func(c *Cache[int, [2]int]) { c.Set(1, [2]int{2}) }},
			{"reweigh", func(c *Cache[int, [2]int]) { c.Set(1, [2]int{5}) }},
			{"invalidation", func(c *Cache[int, [2]int]) { c.Invalidate(1) }},
		} {
			t.Run(exiter+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				var exit atomic.Bool
				exitOnce := func() {
					if exit.CompareAndSwap(true, false) {
						runtime.Goexit()
					}
				}
				opts := &Options[int, [2]int]{
					MaximumWeight: 10,
					Weigher:       func(_ int, v [2]int) uint32 { return uint32(v[0]) },
					OnDeletion:    func(DeletionEvent[int, [2]int]) {},
					Executor:      syncExecutor,
				}
				if exiter == "listener" {
					opts.OnDeletion = func(DeletionEvent[int, [2]int]) { exitOnce() }
				} else {
					opts.Executor = func(fn func()) {
						exitOnce()
						fn()
					}
				}
				c := Must(opts)
				c.Set(1, [2]int{1})
				if tt.name == "reweigh" {
					c.Set(1, [2]int{2})
				}
				c.CleanUp()

				exit.Store(true)
				done := make(chan struct{})
				go func() {
					defer close(done)
					tt.write(c)
				}()
				<-done
				require.False(t, exit.Load(), "the %s was not called", exiter)

				validateCache(t, c)
				for i := 2; i < 100; i++ {
					c.Set(i, [2]int{1})
				}
				c.CleanUp()
				var weight int
				for _, v := range c.All() {
					weight += v[0]
				}
				require.LessOrEqual(t, weight, 10)
				validateCache(t, c)
			})
		}
	}
}

// A refresh that a read starts is the cache's own work. If a custom executor panics when it is
// handed one, the panic is logged and the read returns what it found, as when the executor
// panics on maintenance or OnDeletion. The refresh is finished, so a later read starts another.
func TestCache_PanicInExecutorOnRefreshFromRead(t *testing.T) {
	t.Parallel()

	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			t.Parallel()

			var failing atomic.Bool
			logger := &recordingLogger{}
			clk := newNonTickingClock()
			c := Must(&Options[int, int]{
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				Clock:             clk,
				Logger:            logger,
				Executor: func(fn func()) {
					if failing.Load() {
						panic("executor boom")
					}
					fn()
				},
			})
			get := func() (int, error) {
				if bulk {
					m, err := c.BulkGet(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
						return map[int]int{1: 2}, nil
					}))
					return m[1], err
				}
				return c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
					return 2, nil
				}))
			}

			c.Set(1, 1)
			clk.Sleep(2 * time.Hour)
			failing.Store(true)
			var (
				v   int
				err error
			)
			require.NotPanics(t, func() { v, err = get() })
			require.NoError(t, err)
			require.Equal(t, 1, v)
			require.NotEmpty(t, logger.get())

			failing.Store(false)
			_, _ = get()
			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, 2, v, "the next stale read did not refresh")
		})
	}
}

// The clock is user code, and maintenance reads it once per pass. If it panics there, the pass
// runs with the time of the previous one and the panic is logged: the pass may hold a task that a
// writer handed it, and on the default executor the panic would crash the program.
func TestCache_PanicInClockDuringMaintenance(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	clock := &panickingClock{nonTickingClock: newNonTickingClock()}
	c := Must(&Options[int, int]{
		MaximumSize:      10,
		ExpiryCalculator: ExpiryWriting[int, int](time.Hour),
		Clock:            clock,
		Logger:           logger,
		// maintenance runs only when CleanUp is called
		Executor: func(fn func()) {},
	})
	for i := range 20 {
		c.Set(i, i)
	}

	clock.panics.Store(true)
	require.NotPanics(t, c.CleanUp)
	clock.panics.Store(false)
	require.NotEmpty(t, logger.get())
	require.Equal(t, 10, c.EstimatedSize(), "the pass did not apply the buffered writes")
}

// countingClock panics on its panicAt-th reading, counting from 1; 0 never panics.
type countingClock struct {
	*nonTickingClock
	calls   atomic.Int64
	panicAt atomic.Int64
}

func (c *countingClock) NowNano() int64 {
	if c.calls.Add(1) == c.panicAt.Load() {
		panic("clock")
	}
	return c.nonTickingClock.NowNano()
}

// A refresh that a read starts reads the clock before it is registered. If the clock panics
// there, the panic is logged like one of the executor submitting the refresh, and the read
// returns the value it found.
func TestCache_PanicInClockOnRefreshFromRead(t *testing.T) {
	t.Parallel()

	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			t.Parallel()

			newCache := func(clock *countingClock, logger Logger) *Cache[int, int] {
				c := Must(&Options[int, int]{
					RefreshCalculator: RefreshWriting[int, int](time.Hour),
					Clock:             clock,
					Logger:            logger,
					// the refresh is never run: only the read is checked
					Executor: func(fn func()) {},
				})
				c.Set(1, 1)
				clock.Sleep(2 * time.Hour)
				clock.calls.Store(0)
				return c
			}
			get := func(c *Cache[int, int]) (int, error) {
				if bulk {
					m, err := c.BulkGet(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
						return map[int]int{1: 2}, nil
					}))
					return m[1], err
				}
				return c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
					return 2, nil
				}))
			}

			// the refresh reads the clock last
			counting := &countingClock{nonTickingClock: newNonTickingClock()}
			_, _ = get(newCache(counting, nil))
			reads := counting.calls.Load()

			logger := &recordingLogger{}
			clock := &countingClock{nonTickingClock: newNonTickingClock()}
			c := newCache(clock, logger)
			clock.panicAt.Store(reads)
			var (
				v   int
				err error
			)
			require.NotPanics(t, func() { v, err = get(c) })
			require.NoError(t, err)
			require.Equal(t, 1, v)
			require.NotEmpty(t, logger.get())
		})
	}
}

// panickingTickClock is a clock whose Tick panics.
type panickingTickClock struct {
	*nonTickingClock
}

func (c *panickingTickClock) Tick(time.Duration) <-chan time.Time {
	panic("tick")
}

// The periodic clean-up runs on a goroutine of the cache's own. If the clock's Tick panics there,
// the panic is logged and the cache does without periodic clean-ups, instead of crashing the
// program.
func TestCache_PanicInClockTick(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	c := Must(&Options[int, int]{
		ExpiryCalculator: ExpiryWriting[int, int](time.Hour),
		Clock:            &panickingTickClock{nonTickingClock: newNonTickingClock()},
		Logger:           logger,
	})
	require.Eventually(t, func() bool {
		return len(logger.get()) > 0
	}, 10*time.Second, time.Millisecond)
	// Without ticks, the goroutine returns at once: it could not tell when the cache is collected.
	select {
	case <-c.cache.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the periodic clean-up goroutine did not return")
	}
	completes(t, "StopAllGoroutines", func() {
		require.True(t, c.StopAllGoroutines())
	})
}

// A refresh is registered before it is handed to the executor. If the executor panics, the
// refresh is finished with the panic, so that a later load of the key does not wait for it
// forever, and the task is abandoned even if the executor scheduled it before panicking.
func TestCache_PanicInExecutorFinishesRegisteredRefresh(t *testing.T) {
	t.Parallel()

	for _, bulk := range []bool{false, true} {
		for _, scheduled := range []bool{false, true} {
			t.Run(fmt.Sprintf("bulk=%v/scheduled=%v", bulk, scheduled), func(t *testing.T) {
				t.Parallel()

				var (
					failing atomic.Bool
					loads   atomic.Int64
				)
				gate := make(chan struct{})
				ran := make(chan struct{})
				c := Must(&Options[int, int]{
					RefreshCalculator: RefreshWriting[int, int](time.Hour),
					Executor: func(fn func()) {
						if !failing.Load() {
							go fn()
							return
						}
						if scheduled {
							go func() {
								defer close(ran)
								<-gate
								fn()
							}()
						}
						panic("executor boom")
					},
				})

				failing.Store(true)
				require.PanicsWithValue(t, "executor boom", func() {
					if bulk {
						_ = c.BulkRefresh(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
							loads.Add(1)
							return map[int]int{1: 1}, nil
						}))
					} else {
						_ = c.Refresh(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
							loads.Add(1)
							return 1, nil
						}))
					}
				})
				failing.Store(false)
				if scheduled {
					close(gate)
					// An abandoned task that ran anyway finished its calls a second time and
					// then waited for them forever.
					completes(t, "the task the executor scheduled before panicking", func() {
						<-ran
					})
				}
				require.Zero(t, loads.Load(), "the abandoned refresh ran")

				completes(t, "Get after a refresh the executor did not run", func() {
					v, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
						return 2, nil
					}))
					require.NoError(t, err)
					require.Equal(t, 2, v)
				})
			})
		}
	}
}

// An executor that calls runtime.Goexit while it is handed a refresh leaves the registered calls
// finished, as one that panics does: left registered, they would block every later load and
// refresh of the key.
func TestCache_GoexitInExecutorFinishesRegisteredRefresh(t *testing.T) {
	t.Parallel()

	for _, bulk := range []bool{false, true} {
		for _, scheduled := range []bool{false, true} {
			t.Run(fmt.Sprintf("bulk=%v/scheduled=%v", bulk, scheduled), func(t *testing.T) {
				t.Parallel()

				var (
					failing atomic.Bool
					loads   atomic.Int64
				)
				gate := make(chan struct{})
				ran := make(chan struct{})
				c := Must(&Options[int, int]{
					RefreshCalculator: RefreshWriting[int, int](time.Hour),
					Executor: func(fn func()) {
						if !failing.Load() {
							go fn()
							return
						}
						if scheduled {
							go func() {
								defer close(ran)
								<-gate
								fn()
							}()
						}
						runtime.Goexit()
					},
				})

				failing.Store(true)
				exited := make(chan struct{})
				// Goexit ends the goroutine that requests the refresh.
				go func() {
					defer close(exited)
					if bulk {
						_ = c.BulkRefresh(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
							loads.Add(1)
							return map[int]int{1: 1}, nil
						}))
					} else {
						_ = c.Refresh(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
							loads.Add(1)
							return 1, nil
						}))
					}
					t.Error("the refresh returned although the executor exited")
				}()
				<-exited
				failing.Store(false)
				if scheduled {
					close(gate)
					completes(t, "the task the executor scheduled before exiting", func() {
						<-ran
					})
				}
				require.Zero(t, loads.Load(), "the abandoned refresh ran")

				completes(t, "Get after a refresh the executor did not run", func() {
					v, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
						return 2, nil
					}))
					require.NoError(t, err)
					require.Equal(t, 2, v)
				})
				completes(t, "Refresh after a refresh the executor did not run", func() {
					r := <-c.Refresh(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
						return 3, nil
					}))
					require.NoError(t, r.Err)
					require.Equal(t, 3, r.Value)
				})
			})
		}
	}
}

// A panic while writing a loaded value (here the weigher) wakes up the waiters, which receive
// the panic as the load's error, and a later load of the key works.
func TestCache_PanicWhileWritingLoadedValueWakesWaiters(t *testing.T) {
	t.Parallel()

	var failing sync.Map
	c := Must(&Options[int, int]{
		MaximumWeight: 100,
		Weigher: func(key, value int) uint32 {
			if _, ok := failing.Load(key); ok {
				panic("weigher boom")
			}
			return 1
		},
	})

	failing.Store(1, struct{}{})
	release := make(chan struct{})
	started := make(chan struct{})
	loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		close(started)
		<-release
		return 42, nil
	})

	leader := make(chan any, 1)
	go func() {
		defer func() { leader <- recover() }()
		_, _ = c.Get(context.Background(), 1, loader)
	}()
	<-started

	waiter := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			return 7, nil
		}))
		waiter <- err
	}()
	// give the waiter time to join the load
	time.Sleep(50 * time.Millisecond)
	close(release)

	require.Equal(t, "weigher boom", <-leader)
	select {
	case err := <-waiter:
		// the waiter either joined the failed load or started a load of its own
		if err != nil {
			var pe *xruntime.PanicError
			require.ErrorAs(t, err, &pe)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter of a load whose result could not be written was never woken up")
	}

	failing.Delete(1)
	completes(t, "Get after the failed load", func() {
		v, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			return 8, nil
		}))
		require.NoError(t, err)
		require.Contains(t, []int{7, 8}, v)
	})
}

// A load whose result cannot be written is still counted, as a failure: the caller gets a panic
// instead of a value, just as when the loader itself panics.
func TestCache_LoadStatsRecordedWhenWritePanics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		misses uint64
		load   func(t *testing.T, c *Cache[int, int])
	}{
		{
			name:   "Get",
			misses: 1,
			load: func(t *testing.T, c *Cache[int, int]) {
				require.PanicsWithValue(t, "weigher boom", func() {
					_, _ = c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
						return 1, nil
					}))
				})
			},
		},
		{
			name:   "BulkGet",
			misses: 1,
			load: func(t *testing.T, c *Cache[int, int]) {
				require.PanicsWithValue(t, "weigher boom", func() {
					_, _ = c.BulkGet(context.Background(), []int{1}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
						return map[int]int{1: 1}, nil
					}))
				})
			},
		},
		{
			// A refresh returns the panic as its error instead of propagating it.
			name: "Refresh",
			load: func(t *testing.T, c *Cache[int, int]) {
				res := <-c.Refresh(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
					return 1, nil
				}))
				var pe *xruntime.PanicError
				require.ErrorAs(t, res.Err, &pe)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			statsCounter := stats.NewCounter()
			c := Must(&Options[int, int]{
				MaximumWeight: 100,
				Weigher: func(key, value int) uint32 {
					panic("weigher boom")
				},
				RefreshCalculator: RefreshWriting[int, int](time.Hour),
				StatsRecorder:     statsCounter,
				Logger:            &recordingLogger{},
			})

			tt.load(t, c)

			snapshot := statsCounter.Snapshot()
			require.Equal(t, tt.misses, snapshot.Misses)
			require.Equal(t, uint64(0), snapshot.LoadSuccesses)
			require.Equal(t, uint64(1), snapshot.LoadFailures)
		})
	}
}

// A panic while writing one result of a bulk load finishes every call of the bulk, so that no
// later load of the other keys blocks forever.
func TestCache_PanicWhileWritingBulkResultFinishesAllCalls(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{
		MaximumWeight: 100,
		Weigher: func(key, value int) uint32 {
			if key == 3 && value == 1 {
				panic("weigher boom")
			}
			return 1
		},
	})
	bulkLoader := BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		res := make(map[int]int, len(keys))
		for _, k := range keys {
			res[k] = 1
		}
		return res, nil
	})

	require.Panics(t, func() {
		_, _ = c.BulkGet(context.Background(), []int{1, 2, 3, 4, 5}, bulkLoader)
	})
	for k := 1; k <= 5; k++ {
		completes(t, "Get after a panicking bulk load", func() {
			v, err := c.Get(context.Background(), k, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
				return 2, nil
			}))
			require.NoError(t, err)
			require.Contains(t, []int{1, 2}, v)
		})
	}
}

// A panicking loader during a refresh does not crash the process: the result carries the panic
// as its error, the old value stays, and the error is logged.
func TestCache_PanicInRefreshIsReturnedAsError(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	c := Must(&Options[int, int]{
		MaximumSize:       10,
		Logger:            logger,
		RefreshCalculator: RefreshWriting[int, int](time.Hour),
	})
	c.Set(1, 1)

	loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		panic("reload boom")
	})
	var res RefreshResult[int, int]
	completes(t, "Refresh with a panicking loader", func() {
		res = <-c.Refresh(context.Background(), 1, loader)
	})
	var pe *xruntime.PanicError
	require.ErrorAs(t, res.Err, &pe)
	require.Equal(t, "reload boom", pe.Value)

	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 1, v)
	require.Contains(t, logger.get(), "Returned an error during the refreshing")

	bulkLoader := BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		panic("bulk reload boom")
	})
	var results []RefreshResult[int, int]
	completes(t, "BulkRefresh with a panicking loader", func() {
		results = <-c.BulkRefresh(context.Background(), []int{1, 2}, bulkLoader)
	})
	require.Len(t, results, 2)
	for _, r := range results {
		require.ErrorAs(t, r.Err, &pe)
	}
}

// A loader that calls runtime.Goexit does not produce a value: the waiters get an error and
// nothing is cached.
func TestCache_GoexitInLoader(t *testing.T) {
	t.Parallel()

	c := Must(&Options[int, int]{MaximumSize: 10})

	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _ = c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			close(started)
			<-release
			runtime.Goexit()
			return 0, nil
		}))
	}()
	<-started

	waiter := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, errors.New("the waiter must not load")
		}))
		waiter <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)

	select {
	case err := <-waiter:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter was never woken up")
	}
	_, ok := c.GetIfPresent(1)
	require.False(t, ok, "the zero value of an exited load was cached")
}

// A loader that calls runtime.Goexit fails its refresh like one that panics: a manual refresh
// still delivers its result, and a bulk refresh still reloads the keys of its other batch.
func TestCache_GoexitInRefreshLoader(t *testing.T) {
	t.Parallel()

	t.Run("Refresh", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 10, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
		c.Set(1, 1)
		ch := c.Refresh(context.Background(), 1, LoaderFunc[int, int](func(context.Context, int) (int, error) {
			runtime.Goexit()
			return 0, nil
		}))
		completes(t, "Refresh", func() {
			require.ErrorIs(t, (<-ch).Err, errLoaderExited)
		})
	})
	t.Run("BulkRefresh", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 10, RefreshCalculator: RefreshWriting[int, int](time.Hour)})
		c.Set(1, 1)
		ch := c.BulkRefresh(context.Background(), []int{1, 2}, BulkLoaderFunc[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
			if keys[0] == 2 {
				// the load of the absent key
				runtime.Goexit()
			}
			return map[int]int{1: 5}, nil
		}))
		completes(t, "BulkRefresh", func() {
			require.Len(t, <-ch, 2)
		})
		v, ok := c.GetIfPresent(1)
		require.True(t, ok)
		require.Equal(t, 5, v, "the reload of the present key did not run")
	})
}

// A weigher that calls runtime.Goexit while the loaded value is written does not leave the load
// registered: a later Get loads the key again instead of joining the finished load.
func TestCache_GoexitWhileWritingLoadedValue(t *testing.T) {
	t.Parallel()

	var exit atomic.Bool
	exit.Store(true)
	c := Must(&Options[int, int]{
		MaximumWeight: 100,
		Weigher: func(key, value int) uint32 {
			if exit.Load() {
				runtime.Goexit()
			}
			return 1
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			return 7, nil
		}))
	}()
	<-done
	exit.Store(false)

	var loads atomic.Int32
	completes(t, "Get after the exited write", func() {
		v, err := c.Get(context.Background(), 1, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			loads.Add(1)
			return 8, nil
		}))
		require.NoError(t, err)
		require.Equal(t, 8, v)
	})
	require.Equal(t, int32(1), loads.Load(), "the Get joined the exited load")
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, 8, v)
}

// A weigher that calls runtime.Goexit while the values of a bulk load are written does not leave
// the loads of the other keys registered: a later Get of each key loads it instead of joining.
func TestCache_GoexitWhileWritingBulkLoadedValues(t *testing.T) {
	t.Parallel()

	var exit atomic.Bool
	exit.Store(true)
	c := Must(&Options[int, int]{
		MaximumWeight: 100,
		Weigher: func(key, value int) uint32 {
			if exit.CompareAndSwap(true, false) {
				runtime.Goexit()
			}
			return 1
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.BulkGet(context.Background(), []int{1, 2}, BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
			return map[int]int{1: 7, 2: 7}, nil
		}))
	}()
	<-done

	for key := 1; key <= 2; key++ {
		completes(t, "Get after the exited bulk write", func() {
			v, err := c.Get(context.Background(), key, LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
				return 7, nil
			}))
			require.NoError(t, err)
			require.Equal(t, 7, v)
		})
	}
}

// An OnAtomicDeletion that calls runtime.Goexit stops the write or removal, as a Compute function
// that exits does: the key keeps its previous value, which every read reports, and the next write
// of the key works. The node it would have updated, replaced or removed stays alive and mapped.
func TestCache_GoexitInOnAtomicDeletion(t *testing.T) {
	t.Parallel()

	for _, maximumSize := range []int{0, 10} {
		for _, tt := range []struct {
			name string
			// boxed makes the value boxed first, so that the write updates the node in place;
			// an inline string is replaced
			boxed bool
			write func(c *Cache[int, string])
		}{
			{"update", true, func(c *Cache[int, string]) { c.Set(1, "2") }},
			{"replacement", false, func(c *Cache[int, string]) { c.Set(1, "2") }},
			{"invalidation", false, func(c *Cache[int, string]) { c.Invalidate(1) }},
			{"compute", false, func(c *Cache[int, string]) {
				c.Compute(1, func(string, bool) (string, ComputeOp) { return "", InvalidateOp })
			}},
		} {
			t.Run(fmt.Sprintf("%s/MaximumSize=%d", tt.name, maximumSize), func(t *testing.T) {
				t.Parallel()

				var exit atomic.Bool
				c := Must(&Options[int, string]{
					MaximumSize: maximumSize,
					OnAtomicDeletion: func(DeletionEvent[int, string]) {
						if exit.CompareAndSwap(true, false) {
							runtime.Goexit()
						}
					},
				})
				if tt.boxed {
					c.Set(1, "0")
				}
				c.Set(1, "1")
				exit.Store(true)
				done := make(chan struct{})
				go func() {
					defer close(done)
					tt.write(c)
				}()
				<-done
				require.False(t, exit.Load(), "the listener was not called")

				v, ok := c.GetIfPresent(1)
				require.True(t, ok)
				require.Equal(t, "1", v)
				e, ok := c.GetEntryQuietly(1)
				require.True(t, ok)
				require.Equal(t, "1", e.Value)

				require.True(t, c.cache.hashmap.Get(1).IsAlive(), "the node was retired")
				validateCache(t, c)

				completes(t, "a write after the exited listener", func() {
					c.Set(1, "3")
				})
				v, ok = c.GetIfPresent(1)
				require.True(t, ok)
				require.Equal(t, "3", v)
				validateCache(t, c)
			})
		}
	}
}

// A listener that exits while maintenance removes an expired node leaves it scheduled, so the
// next clean-up removes it. Retired first, it would leave the timer wheel and stay in the table.
func TestCache_GoexitInOnAtomicDeletionRetriesExpiration(t *testing.T) {
	t.Parallel()

	for _, maximumSize := range []int{0, 10} {
		t.Run(fmt.Sprintf("MaximumSize=%d", maximumSize), func(t *testing.T) {
			t.Parallel()

			var exit atomic.Bool
			var calls atomic.Int64
			clock := newNonTickingClock()
			c := Must(&Options[int, int]{
				MaximumSize:      maximumSize,
				ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
				Clock:            clock,
				// no maintenance on other goroutines, which could take the exit
				Executor: func(fn func()) { fn() },
				OnAtomicDeletion: func(e DeletionEvent[int, int]) {
					require.Equal(t, CauseExpiration, e.Cause)
					calls.Add(1)
					if exit.CompareAndSwap(true, false) {
						runtime.Goexit()
					}
				},
			})
			c.Set(1, 1)
			c.CleanUp()
			clock.Sleep(2 * time.Minute)

			exit.Store(true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.CleanUp()
			}()
			<-done
			require.False(t, exit.Load(), "the listener was not called")
			require.NotNil(t, c.cache.hashmap.Get(1))
			validateCache(t, c)

			clock.Sleep(time.Second)
			c.CleanUp()
			require.Nil(t, c.cache.hashmap.Get(1), "the expired node was not removed")
			require.Equal(t, int64(2), calls.Load())
			validateCache(t, c)
		})
	}
}

type panickingLogger struct{}

func (panickingLogger) Warn(context.Context, string, error) { panic("logger boom") }

func (panickingLogger) Error(context.Context, string, error) { panic("logger boom") }

// The cache logs from its recovery paths and from refresh goroutines. A panicking Logger must
// not undo the recovery or crash the caller.
func TestCache_PanicInLoggerIsContained(t *testing.T) {
	t.Parallel()

	t.Run("refresh error", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			MaximumSize:       10,
			Logger:            panickingLogger{},
			Executor:          syncExecutor,
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
		})
		c.Set(1, 1)

		loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			return 0, errors.New("reload failed")
		})
		var res RefreshResult[int, int]
		require.NotPanics(t, func() {
			res = <-c.Refresh(context.Background(), 1, loader)
		})
		require.EqualError(t, res.Err, "reload failed")
	})
	t.Run("executor panic", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			MaximumSize: 10,
			Logger:      panickingLogger{},
			Executor: func(fn func()) {
				panic("executor boom")
			},
		})
		completes(t, "writes with a panicking executor and logger", func() {
			require.NotPanics(t, func() {
				for i := 0; i < 5000; i++ {
					c.Set(i, i)
				}
				c.CleanUp()
			})
			_ = c.GetMaximum()
		})
		require.LessOrEqual(t, c.EstimatedSize(), 10)
	})
}

// exitingLogger calls runtime.Goexit when it logs an error, as a test logger that calls t.Fatal
// from a goroutine of the cache does.
type exitingLogger struct{}

func (exitingLogger) Warn(context.Context, string, error) {}

func (exitingLogger) Error(context.Context, string, error) { runtime.Goexit() }

// The refresh goroutine logs a failed refresh before it reports it. A Logger that calls
// runtime.Goexit ends that goroutine, but a manual refresh still delivers its result.
func TestCache_GoexitInLoggerStillReportsRefresh(t *testing.T) {
	t.Parallel()

	newCache := func() *Cache[int, int] {
		c := Must(&Options[int, int]{
			MaximumSize:       10,
			Logger:            exitingLogger{},
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
		})
		c.Set(1, 1)
		return c
	}
	t.Run("Refresh", func(t *testing.T) {
		t.Parallel()

		ch := newCache().Refresh(context.Background(), 1, LoaderFunc[int, int](func(context.Context, int) (int, error) {
			return 0, errors.New("reload failed")
		}))
		completes(t, "Refresh", func() {
			require.EqualError(t, (<-ch).Err, "reload failed")
		})
	})
	t.Run("BulkRefresh", func(t *testing.T) {
		t.Parallel()

		ch := newCache().BulkRefresh(context.Background(), []int{1, 2}, BulkLoaderFunc[int, int](func(context.Context, []int) (map[int]int, error) {
			return nil, errors.New("reload failed")
		}))
		completes(t, "BulkRefresh", func() {
			require.Len(t, <-ch, 2)
		})
	})
}

// The cache logs only errors, but safeLogger is a whole Logger, and its Warn drops a panic of the
// user's logger as well.
func TestSafeLogger_DropsPanics(t *testing.T) {
	t.Parallel()

	l := &safeLogger{logger: panickingLogger{}}
	require.NotPanics(t, func() {
		l.Warn(context.Background(), "warn", errors.New("boom"))
		l.Error(context.Background(), "error", errors.New("boom"))
	})
}

// A nil loader or context is the caller's bug, but it must not leave the key's call registered:
// every later load or refresh of the key would wait for it forever. On the caller's goroutine
// the panic reaches the caller. On the executor it fails the refresh, whose result carries it,
// and does not escape the task, which with the default executor would crash the process.
func TestCache_NilLoaderOrContextDoesNotStrandKey(t *testing.T) {
	t.Parallel()

	var nilCtx context.Context
	ctx := context.Background()
	loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		return key * 10, nil
	})
	bulkLoader := BulkLoaderFunc[int, int](func(ctx context.Context, keys []int) (map[int]int, error) {
		m := make(map[int]int, len(keys))
		for _, k := range keys {
			m[k] = k * 10
		}
		return m, nil
	})

	type env struct {
		c       *Cache[int, int]
		clk     *nonTickingClock
		escaped *atomic.Int32
	}
	newEnv := func() env {
		e := env{clk: newNonTickingClock(), escaped: &atomic.Int32{}}
		e.c = Must(&Options[int, int]{
			MaximumSize:       100,
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
			Clock:             e.clk,
			Logger:            &recordingLogger{},
			// The default executor, except that a panic escaping a task is counted instead of
			// crashing the test binary.
			Executor: func(fn func()) {
				go func() {
					defer func() {
						if recover() != nil {
							e.escaped.Add(1)
						}
					}()
					fn()
				}()
			},
		})
		return e
	}
	// requireLoads checks that a Get of the absent key loads it rather than waiting for a call
	// left behind.
	requireLoads := func(t *testing.T, e env, key int) {
		t.Helper()
		completes(t, "Get after the misuse", func() {
			v, err := e.c.Get(ctx, key, loader)
			require.NoError(t, err)
			require.Equal(t, key*10, v)
		})
	}
	requirePanicErrors := func(t *testing.T, e env, results ...RefreshResult[int, int]) {
		t.Helper()
		for _, r := range results {
			var pe *xruntime.PanicError
			require.ErrorAs(t, r.Err, &pe, "key %d", r.Key)
		}
		require.Zero(t, e.escaped.Load(), "a panic escaped the refresh task")
	}

	t.Run("Get with a nil loader", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		require.Panics(t, func() { _, _ = e.c.Get(ctx, 1, nil) })
		requireLoads(t, e, 1)
	})
	t.Run("BulkGet with a nil loader", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		require.Panics(t, func() { _, _ = e.c.BulkGet(ctx, []int{1, 2}, nil) })
		requireLoads(t, e, 1)
		requireLoads(t, e, 2)
	})
	t.Run("Refresh with a nil loader", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		var res RefreshResult[int, int]
		completes(t, "Refresh", func() { res = <-e.c.Refresh(ctx, 1, nil) })
		requirePanicErrors(t, e, res)
		requireLoads(t, e, 1)
	})
	t.Run("Refresh with a nil context", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		var res RefreshResult[int, int]
		completes(t, "Refresh", func() { res = <-e.c.Refresh(nilCtx, 1, loader) })
		requirePanicErrors(t, e, res)
		requireLoads(t, e, 1)
	})
	t.Run("BulkRefresh with a nil loader", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		var results []RefreshResult[int, int]
		completes(t, "BulkRefresh", func() { results = <-e.c.BulkRefresh(ctx, []int{1, 2}, nil) })
		require.Len(t, results, 2)
		requirePanicErrors(t, e, results...)
		requireLoads(t, e, 1)
		requireLoads(t, e, 2)
	})
	t.Run("BulkRefresh with a nil context", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		var results []RefreshResult[int, int]
		completes(t, "BulkRefresh", func() { results = <-e.c.BulkRefresh(nilCtx, []int{1, 2}, bulkLoader) })
		require.Len(t, results, 2)
		requirePanicErrors(t, e, results...)
		requireLoads(t, e, 1)
		requireLoads(t, e, 2)
	})
	// A stale read with a nil context returns the value; the refresh it requests fails, and a
	// later refresh of the key runs instead of joining it.
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale read with a nil context/bulk=%v", bulk), func(t *testing.T) {
			t.Parallel()
			e := newEnv()
			e.c.Set(1, 1)
			e.clk.Sleep(2 * time.Hour)

			if bulk {
				got, err := e.c.BulkGet(nilCtx, []int{1}, bulkLoader)
				require.NoError(t, err)
				require.Equal(t, map[int]int{1: 1}, got)
			} else {
				v, err := e.c.Get(nilCtx, 1, loader)
				require.NoError(t, err)
				require.Equal(t, 1, v)
			}

			// The failed refresh must finish first, so that this one is not joined to it.
			require.Eventually(t, func() bool {
				return e.c.cache.singleflight.getCall(1) == nil
			}, 30*time.Second, time.Millisecond, "the refresh requested by the stale read did not finish")
			var res RefreshResult[int, int]
			completes(t, "Refresh after the stale read", func() {
				res = <-e.c.Refresh(ctx, 1, loader)
			})
			require.NoError(t, res.Err)
			require.Equal(t, 10, res.Value)
			require.Zero(t, e.escaped.Load(), "a panic escaped the refresh task")
		})
	}
}

// runExiting runs fn on a goroutine of its own, which fn may exit with runtime.Goexit.
func runExiting(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

// exitingExecutor runs tasks on the caller, and calls runtime.Goexit instead while exit is set.
func exitingExecutor(exit *atomic.Bool) func(fn func()) {
	return func(fn func()) {
		if exit.Load() {
			runtime.Goexit()
		}
		fn()
	}
}

// An OnDeletion that calls runtime.Goexit on a caller-runs executor while maintenance reports an
// eviction or an expiration does not leave the removed node linked into the policy.
func TestCache_GoexitInOnDeletionUnlinksTheRemovedNode(t *testing.T) {
	t.Parallel()

	exitOnce := func(cc *cacheContext) *atomic.Bool {
		var exit atomic.Bool
		cc.onDeletion = func(DeletionEvent[int, int]) {
			if exit.CompareAndSwap(true, false) {
				runtime.Goexit()
			}
		}
		exit.Store(true)
		return &exit
	}

	t.Run("eviction", func(t *testing.T) {
		t.Parallel()

		forEachSpec(t, cacheSpec{
			maximum:    []maximumKind{sizeBounded, weightBounded},
			population: []populationKind{fullCache},
			executor:   []executorKind{callerRuns},
		}, func(t *testing.T, cc *cacheContext) {
			exit := exitOnce(cc)
			// The write's drain runs inline and evicts an entry, whose OnDeletion exits.
			runExiting(func() { cc.cache.Set(absentKey, 1) })
			require.False(t, exit.Load(), "OnDeletion was not called")
			// A node left linked would still count, and a pass over the maximum would evict it
			// again. A removal brings the policy within its maximum first, and it then stays.
			for _, key := range cc.keys() {
				if _, ok := cc.cache.GetEntryQuietly(key); ok {
					cc.cache.Invalidate(key)
					break
				}
			}
			cc.check(t)
		})
	})
	t.Run("expiration", func(t *testing.T) {
		t.Parallel()

		forEachSpec(t, cacheSpec{
			expiry:     withExpiry,
			population: []populationKind{fullCache},
			executor:   []executorKind{callerRuns},
		}, func(t *testing.T, cc *cacheContext) {
			exit := exitOnce(cc)
			cc.advance(2 * specExpiry)
			runExiting(cc.cache.CleanUp)
			require.False(t, exit.Load(), "OnDeletion was not called")
			cc.check(t)
		})
	})
}

// An executor that calls runtime.Goexit when it is handed the drain that an in-place write or
// SetExpiresAfter submits does not lose the reconcile task of a changed weight or an earlier
// deadline.
func TestCache_GoexitInExecutorKeepsTheReconcileTask(t *testing.T) {
	t.Parallel()

	t.Run("weight", func(t *testing.T) {
		t.Parallel()

		var exit atomic.Bool
		c := Must(&Options[int, int]{
			MaximumWeight: 10,
			Weigher:       func(_, v int) uint32 { return uint32(v) },
			Executor:      exitingExecutor(&exit),
		})
		c.Set(1, 1)
		c.CleanUp()

		exit.Store(true)
		// The executor exits after the write's task is pushed, and the drain stays required.
		runExiting(func() { c.Set(2, 1) })
		// In place, from 1 to 9: the access finds the drain required and submits it.
		runExiting(func() { c.Set(1, 9) })
		exit.Store(false)
		validateCache(t, c)
	})
	t.Run("SetExpiresAfter", func(t *testing.T) {
		t.Parallel()

		var exit atomic.Bool
		clk := newNonTickingClock()
		c := Must(&Options[int, int]{
			MaximumSize:      10,
			ExpiryCalculator: ExpiryWriting[int, int](time.Hour),
			Clock:            clk,
			Executor:         exitingExecutor(&exit),
		})
		c.Set(1, 1)
		c.Set(2, 2)
		c.CleanUp()

		exit.Store(true)
		runExiting(func() {
			// Reads of another key fill this goroutine's stripe of the read buffer, so the
			// access of SetExpiresAfter is dropped and it submits a drain.
			for c.cache.readBuffer.Add(c.cache.hashmap.Get(2)) != lossy.Full {
			}
			c.SetExpiresAfter(1, time.Minute)
		})
		exit.Store(false)

		clk.Sleep(2 * time.Minute)
		c.CleanUp()
		require.Equal(t, 1, c.EstimatedSize(), "the entry is not removed at its new deadline")
	})
}

// An executor that calls runtime.Goexit when a writer that found the write buffer full submits
// a drain does not lose the writer's task: the entry stays evictable.
func TestCache_GoexitInExecutorKeepsTheTaskOfAFullBuffer(t *testing.T) {
	t.Parallel()

	var exit atomic.Bool
	c := Must(&Options[int, int]{
		MaximumSize: 10,
		Executor:    exitingExecutor(&exit),
	})
	exit.Store(true)
	// Each drain submission exits after its write's task is pushed, until the buffer is full.
	for i := range int(maxWriteBufferSize) + 5 {
		runExiting(func() { c.Set(i, i) })
	}
	exit.Store(false)
	validateCache(t, c)
	require.LessOrEqual(t, c.EstimatedSize(), 10)
}

// writeUntilBlocked writes keys from 0 with value v until a write blocks, which is how the
// goroutine is found in a stack dump. The writes are bounded, so that a writer that is not
// stopped by a Goexit fails the test instead of hanging it.
func writeUntilBlocked(c *Cache[int, int], last *atomic.Int64, v int) {
	for i := range 4 * int(maxWriteBufferSize) {
		last.Store(int64(i))
		c.Set(i, v)
	}
}

// writeUntilBlockedOnHeavy fills the write buffer with weightless writes but for one slot, buffers
// a write heavier than the maximum in it, and blocks on another such write.
func writeUntilBlockedOnHeavy(c *Cache[int, int], last *atomic.Int64) {
	for i := 0; i < 4*int(maxWriteBufferSize) && c.cache.writeBuffer.Size() < uint64(maxWriteBufferSize)-1; i++ {
		c.Set(i, 0)
	}
	c.Set(-2, 11)
	last.Store(-3)
	c.Set(-3, 11)
}

// blockWriter holds the eviction lock through an iteration while write runs on another goroutine,
// until the writer finds the write buffer full and blocks on the lock in performCleanUp. It
// returns the last key written once the writer has ended.
func blockWriter(t *testing.T, c *Cache[int, int], write func(last *atomic.Int64)) int {
	t.Helper()

	var last atomic.Int64
	done := make(chan struct{})
	// The iteration holds the eviction lock, so the writes fill the buffer.
	for range c.Hottest() {
		go func() {
			defer close(done)
			write(&last)
		}()
		// Waits for the writer that found the buffer full to block on the lock. A stack dump stops
		// the world, so the buffer is watched first, and the dumps are spaced out.
		for c.cache.writeBuffer.Size() < uint64(maxWriteBufferSize) {
			runtime.Gosched()
		}
		deadline := time.Now().Add(10 * time.Second)
		buf := make([]byte, 1<<20)
		for blocked := false; !blocked; {
			time.Sleep(5 * time.Millisecond)
			require.True(t, time.Now().Before(deadline), "the writer did not block on the lock")
			size := runtime.Stack(buf, true)
			if size == len(buf) {
				// truncated: the parallel tests have many goroutines
				buf = make([]byte, 2*len(buf))
				continue
			}
			for _, g := range strings.Split(string(buf[:size]), "\n\n") {
				if strings.Contains(g, "writeUntilBlocked") && strings.Contains(g, "performCleanUp") {
					blocked = true
				}
			}
		}
		break
	}
	<-done
	return int(last.Load())
}

// A writer that finds the write buffer full runs maintenance with its own task. An OnDeletion that
// calls runtime.Goexit on a caller-runs executor, while the pass replays an entry heavier than the
// maximum that was buffered first, does not lose that task.
func TestCache_GoexitInWritersMaintenanceKeepsItsTask(t *testing.T) {
	t.Parallel()

	var exit atomic.Bool
	c := Must(&Options[int, int]{
		MaximumWeight: 10,
		Weigher:       func(_, v int) uint32 { return uint32(v) },
		OnDeletion: func(DeletionEvent[int, int]) {
			if exit.CompareAndSwap(true, false) {
				runtime.Goexit()
			}
		},
		Executor: syncExecutor,
	})
	c.Set(-1, 1)
	c.CleanUp()

	exit.Store(true)
	last := blockWriter(t, c, func(last *atomic.Int64) {
		c.Set(-2, 11)
		writeUntilBlocked(c, last, 0)
	})
	require.False(t, exit.Load(), "OnDeletion was not called")
	_, ok := c.GetIfPresent(last)
	require.True(t, ok, "the last write is not in the cache")
	validateCache(t, c)
}

// An OnDeletion that exits again, when maintenance's defer runs the writer's task, still leaves
// a drain required: otherwise reads and writes would stop scheduling drains, and the entries they
// write would stay outside the policy.
func TestCache_GoexitInWritersTaskOfInterruptedPassKeepsDraining(t *testing.T) {
	t.Parallel()

	var exits atomic.Int64
	c := Must(&Options[int, int]{
		MaximumWeight: 10,
		Weigher:       func(_, v int) uint32 { return uint32(v) },
		OnDeletion: func(DeletionEvent[int, int]) {
			if exits.Add(-1) >= 0 {
				runtime.Goexit()
			}
		},
		Executor: syncExecutor,
	})
	c.Set(-1, 1)
	c.CleanUp()

	// The pass exits on the last buffered task, and its defer on the writer's own, which leaves
	// the buffer empty.
	exits.Store(2)
	blockWriter(t, c, func(last *atomic.Int64) { writeUntilBlockedOnHeavy(c, last) })
	require.LessOrEqual(t, exits.Load(), int64(0), "OnDeletion did not exit twice")

	present := 0
	for i := range 20 {
		c.Set(-10-i, 1)
	}
	for i := range 20 {
		if _, ok := c.GetEntryQuietly(-10 - i); ok {
			present++
		}
	}
	require.LessOrEqual(t, present, 10, "no drain ran after the interrupted pass")
	validateCache(t, c)
}

// goexitClock calls runtime.Goexit on a reading while exits is set.
type goexitClock struct {
	*nonTickingClock
	exits atomic.Bool
}

func (c *goexitClock) NowNano() int64 {
	if c.exits.Load() {
		runtime.Goexit()
	}
	return c.nonTickingClock.NowNano()
}

// A clock that calls runtime.Goexit while maintenance reads it interrupts the pass like a panic
// further on: the drain is left required, so the next write schedules it.
func TestCache_GoexitInClockDuringMaintenance(t *testing.T) {
	t.Parallel()

	clock := &goexitClock{nonTickingClock: newNonTickingClock()}
	c := Must(&Options[int, int]{
		MaximumSize:      10,
		ExpiryCalculator: ExpiryWriting[int, int](time.Hour),
		Clock:            clock,
		// runs every drain on the writer, so no pass runs concurrently with the checks below
		Executor: syncExecutor,
	})
	for i := range 20 {
		c.Set(i, i)
	}
	c.CleanUp()

	clock.exits.Store(true)
	runExiting(c.CleanUp)
	clock.exits.Store(false)

	for i := 20; i < 30; i++ {
		c.Set(i, i)
	}
	require.Equal(t, 10, c.EstimatedSize(), "no drain ran after the interrupted pass")
}

// exitOnceRecorder calls runtime.Goexit once, in the method armed by exit.
type exitOnceRecorder struct {
	*stats.Counter
	exit *atomic.Value
}

func (r *exitOnceRecorder) exitIf(method string) {
	if r.exit.CompareAndSwap(method, "") {
		runtime.Goexit()
	}
}

func (r *exitOnceRecorder) RecordHits(count int) {
	r.exitIf("RecordHits")
	r.Counter.RecordHits(count)
}

func (r *exitOnceRecorder) RecordMisses(count int) {
	r.exitIf("RecordMisses")
	r.Counter.RecordMisses(count)
}

func (r *exitOnceRecorder) RecordEviction(weight uint32) {
	r.exitIf("RecordEviction")
	r.Counter.RecordEviction(weight)
}

// The stats recorder runs after a write has changed the table and before the write is handed to
// the policies. A recorder that calls runtime.Goexit there does not keep the write from them: the
// new value is linked into the policies and the timer wheel, so it expires, and a value that a
// Compute replaced is reported.
func TestCache_GoexitInStatsRecorderStillUpdatesThePolicies(t *testing.T) {
	t.Parallel()

	loader := LoaderFunc[int, int](func(context.Context, int) (int, error) { return 2, nil })
	for _, tt := range []struct {
		name   string
		method string
		key    int
		write  func(c *Cache[int, int])
		// the previous value has expired when the write runs
		expired bool
		event   string
	}{
		{"compute/insert", "RecordMisses", 2, func(c *Cache[int, int]) {
			c.Compute(2, func(int, bool) (int, ComputeOp) { return 2, WriteOp })
		}, false, ""},
		{"compute/replace", "RecordHits", 1, func(c *Cache[int, int]) {
			c.Compute(1, func(int, bool) (int, ComputeOp) { return 2, WriteOp })
		}, false, "1=1:Replacement"},
		{"set/overExpired", "RecordEviction", 1, func(c *Cache[int, int]) { c.Set(1, 2) }, true, ""},
		{"load/overExpired", "RecordEviction", 1, func(c *Cache[int, int]) {
			_, _ = c.Get(context.Background(), 1, loader)
		}, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu     sync.Mutex
				events []string
				exit   atomic.Value
				// While hold is set, tasks wait in held: the drain that a read of the expired entry
				// schedules would otherwise remove it before the load writes over it.
				hold atomic.Bool
				held []func()
			)
			exit.Store("")
			clk := newNonTickingClock()
			c := Must(&Options[int, int]{
				MaximumSize:      10,
				ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
				Clock:            clk,
				StatsRecorder:    &exitOnceRecorder{Counter: stats.NewCounter(), exit: &exit},
				Executor: func(fn func()) {
					if hold.Load() {
						held = append(held, fn)
						return
					}
					fn()
				},
				OnDeletion: func(e DeletionEvent[int, int]) {
					mu.Lock()
					defer mu.Unlock()
					events = append(events, fmt.Sprintf("%d=%d:%v", e.Key, e.Value, e.Cause))
				},
			})
			hasEvent := func(event string) bool {
				mu.Lock()
				defer mu.Unlock()
				return slices.Contains(events, event)
			}
			c.Set(1, 1)
			c.CleanUp()
			if tt.expired {
				clk.Sleep(2 * time.Minute)
			}

			exit.Store(tt.method)
			hold.Store(true)
			runExiting(func() { tt.write(c) })
			hold.Store(false)
			for _, fn := range held {
				fn()
			}
			require.Empty(t, exit.Load(), "%s was not called", tt.method)
			validateCache(t, c)
			if tt.event != "" {
				require.True(t, hasEvent(tt.event), "%s was not reported", tt.event)
			}

			clk.Sleep(2 * time.Minute)
			c.CleanUp()
			require.True(t, hasEvent(fmt.Sprintf("%d=2:Expiration", tt.key)), "the written value did not expire")
			require.Zero(t, c.EstimatedSize())
			validateCache(t, c)
		})
	}
}

// readForAdoption reads the clock under the key's bucket lock after the load call has been
// registered. If the clock panics or calls runtime.Goexit there, the call (and any earlier calls
// registered by BulkGet) must be abandoned so that waiters and later loads do not block forever.
func TestCache_ClockFailureDuringAdoption(t *testing.T) {
	t.Parallel()

	for _, goexit := range []bool{false, true} {
		for _, bulk := range []bool{false, true} {
			t.Run(fmt.Sprintf("goexit=%v/bulk=%v", goexit, bulk), func(t *testing.T) {
				t.Parallel()

				// Queue maintenance: a waiter's miss must not try to expire the entry
				// under the bucket lock held by the paused clock.
				forEachSpec(t, cacheSpec{expiry: withExpiry}, func(t *testing.T, cc *cacheContext) {
					checkAdoptionFailure(t, cc, bulk, goexit)
				})
			})
		}
	}
}

// waitContext selects on Done only after the waiter has joined the registered calls.
type adoptionWaiter struct {
	context.Context
	joined func()
}

func (w *adoptionWaiter) Done() <-chan struct{} {
	w.joined()
	return w.Context.Done()
}

func checkAdoptionFailure(t *testing.T, cc *cacheContext, bulk, goexit bool) {
	t.Helper()

	keys := []int{1}
	if bulk {
		keys = append(keys, 2)
	}
	load := LoaderFunc[int, int](func(context.Context, int) (int, error) { return 10, nil })
	get := func(ctx context.Context) error {
		if bulk {
			_, err := cc.cache.BulkGetContext(ctx, keys, BulkLoaderFunc[int, int](
				func(context.Context, []int) (map[int]int, error) {
					return map[int]int{1: 10, 2: 10}, nil
				}))
			return err
		}
		_, err := cc.cache.GetContext(ctx, 1, load)
		return err
	}

	inAdopt := make(chan struct{})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var failed atomic.Bool
	ctx := adoptionContext(cc, keys, bulk, func() {
		// Fail on the last key, whatever the iteration order, so BulkGet has
		// an earlier call to abandon as well.
		if failed.Load() {
			return
		}
		for _, k := range keys {
			if !cc.cache.hasCall(k) {
				return
			}
		}
		failed.Store(true)
		close(inAdopt)
		<-release
		if goexit {
			runtime.Goexit()
		}
		panic("clock boom")
	})
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		_ = get(ctx)
	}()
	select {
	case <-inAdopt:
	case <-done:
		t.Fatal("load finished without reading the clock during adoption")
	case <-time.After(5 * time.Second):
		t.Fatal("load did not reach adoption")
	}

	joined := make(chan struct{})
	waiter := &adoptionWaiter{Context: context.Background(), joined: sync.OnceFunc(func() { close(joined) })}
	waiterErr := make(chan error, 1)
	go func() { waiterErr <- get(waiter) }()
	select {
	case <-joined:
	case err := <-waiterErr:
		t.Fatalf("waiter did not join the load: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not reach waitContext")
	}
	resume()

	var panicked any
	var err error
	completes(t, "owner and waiter", func() {
		panicked = <-done
		err = <-waiterErr
	})
	if goexit {
		require.Nil(t, panicked)
		require.ErrorIs(t, err, errLoadAbandoned)
	} else {
		require.Equal(t, "clock boom", panicked)
		require.ErrorContains(t, err, "clock boom")
	}
	for _, k := range keys {
		require.False(t, cc.cache.hasCall(k), "key %d call left registered", k)
		var v int
		completes(t, "subsequent Get", func() { v, err = cc.cache.Get(k, load) })
		require.NoError(t, err)
		require.Equal(t, 10, v)
	}
}
