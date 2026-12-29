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
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maypok86/otter/v2/internal/generated/node"
	"github.com/maypok86/otter/v2/internal/xruntime"
	"github.com/maypok86/otter/v2/stats"
)

const (
	unreachable = math.MaxUint32
)

func firstBeforeAccess(c *Cache[int, int]) node.Node {
	return c.cache.evictionPolicy.probation.Head()
}

func updateRecency(t *testing.T, c *Cache[int, int], isRead bool, fn func()) {
	first := firstBeforeAccess(c)

	fn()
	c.cache.maintenance(nil)

	if isRead {
		require.NotEqual(t, first, c.cache.evictionPolicy.probation.Head())
		require.Equal(t, first, c.cache.evictionPolicy.protected.Tail())
	} else {
		require.NotEqual(t, c.cache.nodeManager.Key(first), c.cache.nodeManager.Key(c.cache.evictionPolicy.probation.Head()))
		require.Equal(t, c.cache.nodeManager.Key(first), c.cache.nodeManager.Key(c.cache.evictionPolicy.protected.Tail()))
	}
}

func prepareAdaptation(t *testing.T, c *Cache[int, int], recencyBias bool) {
	k := -1
	if recencyBias {
		k = 1
	}
	step := &c.cache.evictionPolicy.climber.reactive.step
	require.False(t, c.cache.evictionPolicy.climber.dense)
	step.size = float64(k) * step.magnitude()
	maximum := c.cache.evictionPolicy.maximum
	c.cache.evictionPolicy.windowMaximum = uint64(0.5 * float64(maximum))
	c.cache.evictionPolicy.mainProtectedMaximum = uint64(percentMainProtected * float64(maximum-c.cache.evictionPolicy.windowMaximum))

	c.InvalidateAll()
	for i := 0; i < int(maximum); i++ {
		v, ok := c.Set(i, i)
		require.True(t, ok)
		require.Equal(t, i, v)
	}

	for k := range c.All() {
		require.True(t, c.has(k))
	}
	for k := range c.All() {
		require.True(t, c.has(k))
	}
}

func adapt(t *testing.T, c *Cache[int, int], sampleSize uint64) {
	sample := &c.cache.evictionPolicy.climber.sample
	sample.previousHitRate = 0.8
	sample.misses = int64(sampleSize / 2)
	sample.hits = int64(sampleSize) - sample.misses
	c.cache.climb()

	for k := range c.All() {
		require.True(t, c.has(k))
	}
}

// overweight weighs values from heavyValue on more than the cache can hold, and the others 1.
func overweight(_, value int) uint32 {
	if value >= heavyValue {
		return unreachable
	}
	return 1
}

const heavyValue = 1000

func TestCache_Eviction(t *testing.T) {
	t.Parallel()

	t.Run("overflow_add_one", func(t *testing.T) {
		t.Parallel()

		spec := cacheSpec{maximum: []maximumKind{weightBounded}, weigher: overweight, executor: allExecutors}
		forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
			v, ok := cc.cache.Set(1, heavyValue)
			require.True(t, ok)
			require.Equal(t, heavyValue, v)
			cc.cache.CleanUp()
			cc.run()
			require.Zero(t, cc.cache.WeightedSize())
			cc.requireDeletions(t, DeletionEvent[int, int]{Key: 1, Value: heavyValue, Cause: CauseOverflow})
		})
	})
	t.Run("overflow_add_many", func(t *testing.T) {
		t.Parallel()

		spec := cacheSpec{maximum: []maximumKind{weightBounded}, weigher: overweight, executor: allExecutors}
		forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
			events := make([]DeletionEvent[int, int], 0, 10)
			for i := 0; i < 10; i++ {
				v, ok := cc.cache.Set(i, heavyValue+i)
				require.True(t, ok)
				require.Equal(t, heavyValue+i, v)
				events = append(events, DeletionEvent[int, int]{Key: i, Value: heavyValue + i, Cause: CauseOverflow})
			}
			cc.cache.CleanUp()
			cc.run()
			require.Zero(t, cc.cache.WeightedSize())
			cc.requireDeletionsByKey(t, events...)
		})
	})
	// An update that makes an entry too heavy evicts it, whether the weight changes in place or
	// with a new node.
	t.Run("overflow_update_many", func(t *testing.T) {
		t.Parallel()

		spec := cacheSpec{maximum: []maximumKind{weightBounded}, weigher: overweight, executor: allExecutors}
		forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
			events := make([]DeletionEvent[int, int], 0, 20)
			for i := 0; i < 10; i++ {
				v, ok := cc.cache.Set(i, i)
				require.True(t, ok)
				require.Equal(t, i, v)
			}
			for i := 0; i < 10; i++ {
				v, ok := cc.cache.Set(i, heavyValue+i)
				require.False(t, ok)
				require.Equal(t, i, v)
				events = append(events,
					DeletionEvent[int, int]{Key: i, Value: i, Cause: CauseReplacement},
					DeletionEvent[int, int]{Key: i, Value: heavyValue + i, Cause: CauseOverflow},
				)
			}
			cc.cache.CleanUp()
			cc.run()
			require.Zero(t, cc.cache.WeightedSize())
			cc.requireDeletionsByKey(t, events...)
		})
	})
	t.Run("evict_alreadyRemoved", func(t *testing.T) {
		t.Parallel()

		m := make(map[DeletionCause]int)
		c := Must(&Options[int, int]{
			MaximumSize: 1,
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
			},
			Executor: func(fn func()) {
				fn()
			},
		})

		k1 := 1
		k2 := k1 * 10
		v, ok := c.Set(k1, k1)
		require.True(t, ok)
		require.Equal(t, k1, v)

		c.cache.evictionMutex.Lock()
		n := c.cache.hashmap.Get(k1)
		require.True(t, n.IsAlive())
		done := make(chan struct{})
		go func() {
			v, ok := c.Set(k2, k2+1)
			require.True(t, ok)
			require.Equal(t, k2+1, v)
			v, inv := c.Invalidate(k1)
			require.True(t, inv)
			require.Equal(t, k1, v)
			done <- struct{}{}
		}()

		<-done
		require.False(t, c.has(k1))
		require.True(t, !n.IsAlive())
		require.True(t, n.IsRetired())
		c.cache.evictionMutex.Unlock()
		c.CleanUp()
		require.True(t, n.IsDead())
		require.True(t, c.has(k2))
		require.Equal(t, 1, m[CauseInvalidation])
		require.Equal(t, 1, len(m))
	})
	t.Run("evict_candidate_lru", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
			},
			Executor: func(fn func()) {
				fn()
			},
		})
		c.cache.evictionPolicy.mainProtectedMaximum = 0
		c.cache.evictionPolicy.windowMaximum = maximum
		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}
		expected := make([]int, 0, maximum)
		h := c.cache.evictionPolicy.window.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		c.cache.evictionPolicy.windowMaximum = 0
		candidate := c.cache.evictionPolicy.evictFromWindow()
		require.NotNil(t, candidate)

		actual := make([]int, 0, maximum)
		h = c.cache.evictionPolicy.probation.Head()
		for h != nil {
			actual = append(actual, c.cache.nodeManager.Key(h))
			h = h.Next()
		}

		require.Equal(t, expected, actual)
	})
	t.Run("evict_victim_lru", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		c.cache.evictionPolicy.windowMaximum = 0
		candidate := c.cache.evictionPolicy.evictFromWindow()
		require.NotNil(t, candidate)

		expected := make([]int, 0, maximum)
		h := c.cache.evictionPolicy.probation.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		h = c.cache.evictionPolicy.protected.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		c.SetMaximum(0)

		require.Equal(t, expected, actual)
	})
	t.Run("evict_window_candidates", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		c.cache.evictionPolicy.windowMaximum = maximum / 2
		c.cache.evictionPolicy.mainProtectedMaximum = 0

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		for i := range c.cache.evictionPolicy.sketch.table {
			c.cache.evictionPolicy.sketch.table[i] = 0
		}

		expected := make([]int, 0, maximum)
		h := c.cache.evictionPolicy.window.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}

		c.cache.evictionPolicy.maximum = maximum / 2
		c.cache.evictionPolicy.windowMaximum = 0
		c.cache.evictNodes()

		require.Equal(t, expected, actual)
	})
	t.Run("evict_window_fallback", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		c.cache.evictionPolicy.windowMaximum = maximum / 2
		c.cache.evictionPolicy.mainProtectedMaximum = 0

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		for i := range c.cache.evictionPolicy.sketch.table {
			c.cache.evictionPolicy.sketch.table[i] = 0
		}

		expected := make([]int, 0, maximum)
		h := c.cache.evictionPolicy.window.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}

		c.cache.evictionPolicy.maximum = maximum / 2
		c.cache.evictNodes()

		require.Equal(t, expected, actual)
	})
	t.Run("evict_candidateIsVictim", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		e := c.cache.evictionPolicy

		e.windowMaximum = maximum / 2
		e.mainProtectedMaximum = maximum / 2

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		for !e.probation.IsEmpty() {
			n := e.probation.PopFront()
			e.protected.PushBack(n)
			n.MakeMainProtected()
		}
		for i := range c.cache.evictionPolicy.sketch.table {
			c.cache.evictionPolicy.sketch.table[i] = 0
		}
		e.mainProtectedWeightedSize = maximum - e.windowWeightedSize

		expected := make([]int, 0, maximum)
		h := e.window.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		h = e.probation.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		h = e.protected.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}

		e.windowMaximum = 0
		e.mainProtectedMaximum = 0
		e.maximum = 0
		c.cache.evictNodes()

		require.Equal(t, expected, actual)
	})
	t.Run("evict_toZero", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		e := c.cache.evictionPolicy

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		for i := 0; i < len(c.cache.evictionPolicy.sketch.table); i++ {
			e.sketch.table[i] = 0
		}

		expected := make([]int, 0, maximum)
		h := e.window.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		h = e.probation.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}
		h = e.protected.Head()
		for h != nil {
			expected = append(expected, c.cache.nodeManager.Key(h))
			h = h.Next()
		}

		c.SetMaximum(0)
		c.cache.evictNodes()

		require.Equal(t, expected, actual)
	})
	t.Run("evict_retired_candidate", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		e := c.cache.evictionPolicy

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		c.cache.evictionMutex.Lock()
		expected := e.window.Head()
		key := c.cache.nodeManager.Key(expected)

		done := make(chan struct{})
		go func() {
			v, inv := c.Invalidate(key)
			require.True(t, inv)
			require.NotZero(t, v)
			done <- struct{}{}
		}()

		<-done
		require.True(t, !c.has(key))
		require.True(t, expected.IsRetired())

		e.windowMaximum--
		e.maximum--
		c.cache.evictNodes()

		require.True(t, expected.IsDead())
		require.Equal(t, e.maximum, uint64(c.EstimatedSize()))
		c.cache.evictionMutex.Unlock()
	})
	t.Run("evict_retired_victim", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		e := c.cache.evictionPolicy

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i+1)
			require.True(t, ok)
			require.Equal(t, i+1, v)
		}

		c.cache.evictionMutex.Lock()
		expected := e.probation.Head()
		key := c.cache.nodeManager.Key(expected)

		done := make(chan struct{})
		go func() {
			v, inv := c.Invalidate(key)
			require.True(t, inv)
			require.NotZero(t, v)
			done <- struct{}{}
		}()

		<-done
		require.True(t, !c.has(key))
		require.True(t, expected.IsRetired())

		e.windowMaximum--
		e.maximum--
		c.cache.evictNodes()

		require.True(t, expected.IsDead())
		require.Equal(t, e.maximum, uint64(c.EstimatedSize()))
		c.cache.evictionMutex.Unlock()
	})
	t.Run("evict_zeroWeight_candidate", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumWeight: maximum,
			Weigher: func(key int, value int) uint32 {
				return uint32(value)
			},
			Executor: func(fn func()) {
				fn()
			},
			StatsRecorder: s,
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		e := c.cache.evictionPolicy

		for i := 0; i < maximum; i++ {
			v := 1
			if i == 0 {
				v = 0
			}
			_, ok := c.Set(i, v)
			require.True(t, ok)
		}

		candidate := e.window.Head()
		c.SetMaximum(0)
		c.cache.evictNodes()

		require.True(t, c.has(c.cache.nodeManager.Key(candidate)))
		require.Equal(t, uint64(0), c.WeightedSize())
		require.Equal(t, uint64(0), c.GetMaximum())
	})
	t.Run("evict_admit", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumWeight: maximum,
			Weigher: func(key int, value int) uint32 {
				return uint32(value)
			},
			Executor: func(fn func()) {
				fn()
			},
			StatsRecorder: s,
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})
		e := c.cache.evictionPolicy

		e.sketch.ensureCapacity(maximum)
		candidate := 0
		victim := 1

		require.False(t, e.admit(candidate, victim))
		e.sketch.increment(candidate)
		require.True(t, e.admit(candidate, victim))

		for i := 0; i < 15; i++ {
			e.sketch.increment(victim)
			require.False(t, e.admit(candidate, victim))
		}

		for e.sketch.frequency(candidate) < admitHashdosThreshold {
			e.sketch.increment(candidate)
		}

		allow := 0
		rejected := 0
		count := uint32(3859390116)
		e.rand = func() uint32 {
			c := count
			count++
			return c
		}
		for i := 0; i < 1000; i++ {
			if e.admit(candidate, victim) {
				allow++
			} else {
				rejected++
			}
		}
		require.Equal(t, 992, rejected)
		require.Equal(t, 8, allow)
	})
	t.Run("updateRecency_onGet", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		first := firstBeforeAccess(c)
		updateRecency(t, c, true, func() {
			require.True(t, c.has(c.cache.nodeManager.Key(first)))
		})
	})
	t.Run("updateRecency_onSetIfAbsent", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		first := firstBeforeAccess(c)
		updateRecency(t, c, false, func() {
			v, ok := c.SetIfAbsent(c.cache.nodeManager.Key(first), c.cache.nodeManager.Value(first)+1)
			require.False(t, ok)
			require.Equal(t, c.cache.nodeManager.Value(first), v)
		})
	})
	t.Run("updateRecency_onSet", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		first := firstBeforeAccess(c)
		// capture before Set: the node may be updated in place
		firstValue := c.cache.nodeManager.Value(first)
		updateRecency(t, c, false, func() {
			v, ok := c.Set(c.cache.nodeManager.Key(first), firstValue+1)
			require.False(t, ok)
			require.Equal(t, firstValue, v)
		})
	})
	t.Run("adapt_increaseWindow", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumWeight: maximum * 10,
			Weigher: func(key int, value int) uint32 {
				return 10
			},
			Executor: func(fn func()) {
				fn()
			},
			StatsRecorder: s,
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		e := c.cache.evictionPolicy

		prepareAdaptation(t, c, false)
		sampleSize := e.sketch.sampleSize
		protectedSize := e.mainProtectedWeightedSize
		protectedMaximum := e.mainProtectedMaximum
		windowSize := e.windowWeightedSize
		windowMaximum := e.windowMaximum

		adapt(t, c, sampleSize)

		require.Less(t, e.mainProtectedWeightedSize, protectedSize)
		require.Less(t, e.mainProtectedMaximum, protectedMaximum)
		require.Greater(t, e.windowWeightedSize, windowSize)
		require.Greater(t, e.windowMaximum, windowMaximum)
	})
	t.Run("adapt_decreaseWindow", func(t *testing.T) {
		t.Parallel()

		const maximum = 50
		m := make(map[DeletionCause]int)
		actual := make([]int, 0, maximum)
		s := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:   maximum,
			StatsRecorder: s,
			Executor: func(fn func()) {
				fn()
			},
			OnDeletion: func(e DeletionEvent[int, int]) {
				m[e.Cause]++
				actual = append(actual, e.Key)
			},
		})

		for i := 0; i < maximum; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		e := c.cache.evictionPolicy

		prepareAdaptation(t, c, true)
		sampleSize := e.sketch.sampleSize
		protectedSize := e.mainProtectedWeightedSize
		protectedMaximum := e.mainProtectedMaximum
		windowSize := e.windowWeightedSize
		windowMaximum := e.windowMaximum

		adapt(t, c, sampleSize)

		require.Greater(t, e.mainProtectedWeightedSize, protectedSize)
		require.Greater(t, e.mainProtectedMaximum, protectedMaximum)
		require.Less(t, e.windowWeightedSize, windowSize)
		require.Less(t, e.windowMaximum, windowMaximum)
	})
	t.Run("evict_wtinylfu", func(t *testing.T) {
		t.Parallel()

		const maximum = 10
		counter := stats.NewCounter()
		c := Must(&Options[int, int]{
			MaximumSize:     maximum,
			InitialCapacity: maximum,
			StatsRecorder:   counter,
			Executor: func(fn func()) {
				fn()
			},
		})

		// The sketch hashes keys with a random seed, so in such a tiny table keys may
		// collide and inflate each other's frequencies, making admission (and thus the
		// eviction order below) nondeterministic. Pick a seed under which every key used
		// in this test owns at least one counter, i.e. its frequency estimate is exact.
		const keysUsed = 16
		sketch := c.cache.evictionPolicy.sketch
		for attempt := 0; ; attempt++ {
			require.Less(t, attempt, 100_000, "failed to find a collision-free sketch seed")

			sketch.hasher = xruntime.NewHasher[int]()
			for i := 0; i < keysUsed; i++ {
				sketch.increment(i)
			}
			exact := true
			for i := 0; i < keysUsed && exact; i++ {
				exact = sketch.frequency(i) == 1
			}
			clear(sketch.table)
			sketch.size = 0
			if exact {
				break
			}
		}

		checkContainsInOrder := func(expected []int) {
			evictionOrder := make([]int, 0, maximum)
			for e := range c.Coldest() {
				evictionOrder = append(evictionOrder, e.Key)
			}
			reversedHottest := make([]int, 0, maximum)
			for _, e := range slices.Backward(slices.Collect(c.Hottest())) {
				reversedHottest = append(reversedHottest, e.Key)
			}

			require.ElementsMatch(t, slices.Collect(c.Keys()), expected)
			require.Equal(t, expected, evictionOrder)
			require.ElementsMatch(t, evictionOrder, reversedHottest)
		}

		checkReorder := func(keys, expected []int) {
			for _, key := range keys {
				require.True(t, c.has(key))
			}
			checkContainsInOrder(expected)
		}

		checkEvict := func(keys, expected []int) {
			for _, key := range keys {
				c.Set(key, key)
			}
			checkContainsInOrder(expected)
		}

		for i := 0; i < maximum; i++ {
			c.Set(i, -i)
		}

		checkContainsInOrder([]int{9, 0, 1, 2, 3, 4, 5, 6, 7, 8})

		checkReorder([]int{0, 1, 2}, []int{9, 3, 4, 5, 6, 7, 8, 0, 1, 2})

		checkEvict([]int{10, 11, 12}, []int{12, 3, 4, 5, 6, 7, 8, 0, 1, 2})

		checkReorder([]int{6, 7, 8}, []int{12, 3, 4, 5, 0, 1, 2, 6, 7, 8})

		checkEvict([]int{13, 14, 15}, []int{15, 3, 4, 5, 0, 1, 2, 6, 7, 8})

		require.Equal(t, uint64(6), counter.Snapshot().Evictions)
	})
}

func TestCache_CornerCases(t *testing.T) {
	t.Parallel()

	t.Run("withoutRefresh", func(t *testing.T) {
		t.Parallel()

		c := &Cache[int, int]{
			cache: &cache[int, int]{},
		}
		ctx := context.Background()

		require.NotPanics(t, func() {
			require.Nil(t, c.Refresh(ctx, 1, nil))
			require.Nil(t, c.BulkRefresh(ctx, []int{1}, nil))
			require.Nil(t, c.cache.refreshKey(ctx, 0, nil, true))
			c.SetRefreshableAfter(1, time.Hour)
			c.SetRefreshableAfter(1, -time.Hour)
		})
	})
	t.Run("BulkRefresh_withEmptyKeys", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			RefreshCalculator: RefreshWriting[int, int](time.Hour),
		})
		ctx := context.Background()

		ch := c.BulkRefresh(ctx, []int{}, nil)
		results := <-ch
		require.Empty(t, results)
	})
	t.Run("withoutMaintenance", func(t *testing.T) {
		t.Parallel()

		c := &Cache[int, int]{
			cache: &cache[int, int]{},
		}

		require.NotPanics(t, func() {
			c.cache.makeDead(nil)
			require.Equal(t, uint64(0), c.WeightedSize())
			c.SetMaximum(0)
		})
	})
	t.Run("invalidTask", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{MaximumSize: 10})

		require.PanicsWithValue(t, "Invalid task type: 0", func() {
			c.cache.runTask(&task{
				writeReason: unknownReason,
			})
		})
	})
	t.Run("withoutDelete", func(t *testing.T) {
		t.Parallel()

		c := &Cache[int, int]{
			cache: &cache[int, int]{},
		}

		require.NotPanics(t, func() {
			c.cache.afterDelete(nil, 0, false, false)
		})
	})
	t.Run("withNoopStatsRecorder", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			StatsRecorder: &stats.NoopRecorder{},
		})

		require.Equal(t, int64(0), c.cache.statsClock.NowNano())
	})
	t.Run("getExpired", func(t *testing.T) {
		t.Parallel()

		tc := newNonTickingClock()
		c := Must(&Options[int, int]{
			Clock:            tc,
			ExpiryCalculator: ExpiryCreating[int, int](time.Hour),
		})

		c.cache.evictionMutex.Lock()
		defer c.cache.evictionMutex.Unlock()

		k1 := 1
		v1 := 2
		c.Set(k1, v1)
		tc.Sleep(2 * time.Hour)

		v, ok := c.GetIfPresent(k1)
		require.False(t, ok)
		require.Zero(t, v)
	})
	t.Run("refreshExpiredWithExpiryCreating", func(t *testing.T) {
		t.Parallel()

		tc := newNonTickingClock()
		loaderCallCount := 0
		c := Must(&Options[int, int]{
			Clock:            tc,
			ExpiryCalculator: ExpiryCreating[int, int](time.Hour),
		})

		k1 := 1
		v1 := 100
		v2 := 200

		c.Set(k1, v1)

		tc.Sleep(2 * time.Hour)

		loader := LoaderFunc[int, int](func(_ context.Context, key int) (int, error) {
			loaderCallCount++
			if key == k1 {
				return v2, nil
			}
			return 0, ErrNotFound
		})

		ctx := context.Background()
		v, err := c.Get(ctx, k1, loader)
		require.NoError(t, err)
		require.Equal(t, v2, v)

		require.Equal(t, 1, loaderCallCount)

		tc.Sleep(time.Minute)
		loaderCallCount = 0

		v, err = c.Get(ctx, k1, loader)
		require.NoError(t, err)
		require.Equal(t, v2, v)

		require.Equal(t, 0, loaderCallCount)
	})
	t.Run("cancelComputeWithExpired", func(t *testing.T) {
		t.Parallel()

		cl := newNonTickingClock()
		counter := stats.NewCounter()
		deletions := uint64(0)
		c := Must(&Options[int, int]{
			Clock:         cl,
			StatsRecorder: counter,
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				deletions++
			},
			ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
		})
		key := 13

		c.Set(key, key+1)

		cl.Sleep(2 * time.Minute)

		v, ok := c.cache.doCompute(key, func(oldValue int, found bool) (newValue int, op ComputeOp) {
			return 2 * key, CancelOp
		}, true)
		require.False(t, ok)
		require.Equal(t, 0, v)

		snapshot := counter.Snapshot()
		require.Equal(t, uint64(0), snapshot.Hits)
		require.Equal(t, uint64(1), snapshot.Misses)
		require.Equal(t, uint64(1), deletions)
	})
}

func TestCache_Scheduler(t *testing.T) {
	t.Parallel()

	t.Run("scheduleAfterWrite", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{})

		c.cache.evictionMutex.Lock()
		defer c.cache.evictionMutex.Unlock()

		transitions := map[uint32]uint32{
			idle:                 required,
			required:             required,
			processingToIdle:     processingToRequired,
			processingToRequired: processingToRequired,
		}

		for from, to := range transitions {
			c.cache.drainStatus.Store(from)
			c.cache.scheduleAfterWrite()
			require.Equal(t, to, c.cache.drainStatus.Load())
		}

		require.Panics(t, func() {
			c.cache.drainStatus.Store(10 * processingToRequired)
			c.cache.scheduleAfterWrite()
		})
	})
	t.Run("scheduleDrainBuffers", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			MaximumSize: 1,
		})
		c.cache.executor = func(fn func()) {
		}

		transitions := map[uint32]uint32{
			idle:                 processingToIdle,
			required:             processingToIdle,
			processingToIdle:     processingToIdle,
			processingToRequired: processingToRequired,
		}

		for from, to := range transitions {
			c.cache.drainStatus.Store(from)
			c.cache.scheduleDrainBuffers()
			require.Equal(t, to, c.cache.drainStatus.Load())
		}
	})
	t.Run("drainWriteBuffer", func(t *testing.T) {
		t.Parallel()

		size := 10
		c := Must(&Options[int, int]{
			MaximumSize: size,
		})
		c.cache.withEviction = false

		c.cache.drainStatus.Store(processingToIdle)
		for i := uint32(0); i < maxWriteBufferSize; i++ {
			c.cache.writeBuffer.TryPush(&task{writeReason: addReason})
		}

		c.cache.afterWriteTask(nil)

		require.Equal(t, idle, c.cache.drainStatus.Load())
		require.Equal(t, uint64(0), c.cache.writeBuffer.Size())
	})
	t.Run("rescheduleDrainBuffers", func(t *testing.T) {
		t.Parallel()

		// Block the drain inside the executor rather than inside OnAtomicDeletion:
		// the latter runs under a hashmap lock, and if keys 1 and 2 share it
		// (depends on the random hash seed), Set(2) would deadlock.
		done := make(chan struct{})
		draining := make(chan struct{})
		var once sync.Once
		c := Must(&Options[int, int]{
			MaximumSize: 1,
			Executor: func(fn func()) {
				go func() {
					once.Do(func() {
						draining <- struct{}{}
						<-done
					})
					fn()
				}()
			},
		})
		c.SetMaximum(0)

		v1, ok := c.Set(1, 1)
		require.True(t, ok)
		require.Equal(t, 1, v1)
		<-draining

		v2, ok := c.Set(2, 2)
		require.True(t, ok)
		require.Equal(t, 2, v2)
		require.Equal(t, processingToRequired, c.cache.drainStatus.Load())

		done <- struct{}{}
	})
	t.Run("shouldDrainBuffers_invalidDrainStatus", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{})

		require.Panics(t, func() {
			c.cache.drainStatus.Store(10 * processingToRequired)
			c.cache.shouldDrainBuffers(true)
		})
	})
	t.Run("weightedSize_maintenance", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			MaximumWeight: 100,
			Weigher: func(key int, value int) uint32 {
				return uint32(key)
			},
			Executor: func(fn func()) {
				fn()
			},
		})

		for i := 0; i < 10; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		c.cache.drainStatus.Store(required)
		require.Equal(t, uint64(45), c.WeightedSize())
		require.Equal(t, idle, c.cache.drainStatus.Load())
	})
	t.Run("getMaximum_maintenance", func(t *testing.T) {
		t.Parallel()

		c := Must(&Options[int, int]{
			MaximumSize: 10,
			Executor: func(fn func()) {
				fn()
			},
		})

		for i := 0; i < 10; i++ {
			v, ok := c.Set(i, i)
			require.True(t, ok)
			require.Equal(t, i, v)
		}

		c.cache.drainStatus.Store(required)
		require.Equal(t, uint64(10), c.GetMaximum())
		require.Equal(t, idle, c.cache.drainStatus.Load())
	})
}

func TestCache_ReplaceBeforeAddIsDrained(t *testing.T) {
	t.Parallel()

	const maximum = 10
	c := Must(&Options[int, int]{
		MaximumSize: maximum,
		Executor:    func(fn func()) {},
	})
	for i := 0; i < 100*maximum; i++ {
		c.Set(i, i)
		c.Set(i, i+1)
		c.CleanUp()
	}
	require.LessOrEqual(t, c.EstimatedSize(), maximum)
}

// math.MaxInt64 is the documented way to say "never expire" or "never refresh". With a clock that
// counts from the Unix epoch, now + math.MaxInt64 used to wrap to a negative deadline: the entry
// was expired as soon as it was written, and refreshed on every read. The arithmetic is tested in
// TestNextDeadline and TestMoveDeadline; this checks that writes, reads and loads use it.
func TestCache_MaxDurationMeansNever(t *testing.T) {
	t.Parallel()

	const never = time.Duration(math.MaxInt64)
	newClock := func() *nonTickingClock {
		clock := newNonTickingClock()
		clock.Sleep(time.Duration(time.Now().UnixNano()))
		return clock
	}

	t.Run("expiry", func(t *testing.T) {
		t.Parallel()

		clock := newClock()
		c := Must(&Options[int, int]{Clock: clock, ExpiryCalculator: ExpiryAccessing[int, int](never)})
		c.Set(1, 1)
		_, _ = c.GetIfPresent(1) // a read sets the deadline again

		clock.Sleep(1000 * 24 * time.Hour)
		c.CleanUp()
		v, ok := c.GetIfPresent(1)
		require.True(t, ok, "an entry that never expires is missing")
		require.Equal(t, 1, v)
		e, ok := c.GetEntryQuietly(1)
		require.True(t, ok)
		require.Equal(t, int64(math.MaxInt64), e.ExpiresAtNano)
	})

	t.Run("refresh", func(t *testing.T) {
		t.Parallel()

		clock := newClock()
		var reloads atomic.Int64
		c := Must(&Options[int, int]{
			Clock:             clock,
			RefreshCalculator: RefreshWriting[int, int](never),
			Executor:          func(fn func()) { fn() },
		})
		c.Set(1, 1)

		clock.Sleep(1000 * 24 * time.Hour)
		loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
			reloads.Add(1)
			return 2, nil
		})
		for range 3 {
			v, err := c.Get(context.Background(), 1, loader)
			require.NoError(t, err)
			require.Equal(t, 1, v)
		}
		require.Zero(t, reloads.Load(), "an entry that is never refreshable was reloaded")
	})
}

func TestCache_ReadsWithinExpireToleranceKeepTheDeadline(t *testing.T) {
	t.Parallel()

	fs := &fakeSource{}
	c := Must(&Options[int, int]{
		Clock:            fs,
		ExpiryCalculator: ExpiryAccessing[int, int](time.Minute),
	})
	c.Set(1, 1)
	deadline := func(c *Cache[int, int]) int64 {
		e, ok := c.GetEntryQuietly(1)
		require.True(t, ok)
		return e.ExpiresAtNano
	}

	// A read within the tolerance of the last stored deadline does not write a new one, so that
	// readers of a hot key don't all write to its node. The arithmetic is tested in
	// TestMoveDeadline.
	set := deadline(c)
	fs.Sleep(expireTolerance / 2)
	c.GetIfPresent(1)
	require.Equal(t, set, deadline(c), "a read within the tolerance moved the deadline")
	fs.Sleep(expireTolerance)
	c.GetIfPresent(1)
	require.Equal(t, set+int64(expireTolerance*3/2), deadline(c), "a read past the tolerance kept the deadline")

	// The deadline the caller asks for is set exactly.
	c.SetExpiresAfter(1, time.Minute+expireTolerance/2)
	require.Equal(t, fs.NowNano()+int64(time.Minute+expireTolerance/2), deadline(c))

	runtime.KeepAlive(c)
}

// newDeferredCache returns a cache whose executor queues tasks until run is called, so that an
// expired entry stays in the table until the test lets maintenance remove it.
func newDeferredCache(
	clk Clock,
	expiry ExpiryCalculator[int, int],
	refresh RefreshCalculator[int, int],
) (c *Cache[int, int], run func()) {
	var q queuedExecutor
	c = Must(&Options[int, int]{
		MaximumSize:       10,
		Clock:             clk,
		ExpiryCalculator:  expiry,
		RefreshCalculator: refresh,
		Executor:          q.execute,
	})
	return c, q.run
}

// A write over an expired entry that is still in the table creates the entry: its refresh time is
// that of a creation, which RefreshCreating keeps through later updates.
func TestCache_WriteOverExpiredEntryIsCreation(t *testing.T) {
	t.Parallel()

	loader := LoaderFunc[int, int](func(ctx context.Context, key int) (int, error) {
		return 2, nil
	})
	writes := []struct {
		name  string
		write func(t *testing.T, cc *cacheContext)
	}{
		{"Set", func(_ *testing.T, cc *cacheContext) { cc.cache.Set(1, 2) }},
		{"SetIfAbsent", func(_ *testing.T, cc *cacheContext) { cc.cache.SetIfAbsent(1, 2) }},
		{"Compute", func(_ *testing.T, cc *cacheContext) {
			cc.cache.Compute(1, func(int, bool) (int, ComputeOp) { return 2, WriteOp })
		}},
		{"Get", func(t *testing.T, cc *cacheContext) {
			_, err := cc.cache.Get(1, loader)
			require.NoError(t, err)
		}},
		{"Refresh", func(t *testing.T, cc *cacheContext) {
			require.NoError(t, refreshNow(cc, loader).Err)
		}},
	}
	spec := cacheSpec{expiry: withExpiry, refresh: []refreshKind{refreshCreating}}
	for _, w := range writes {
		t.Run(w.name, func(t *testing.T) {
			t.Parallel()

			forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
				cc.cache.Set(1, 1)
				cc.run()
				cc.advance(2 * specExpiry) // expired, but still in the table

				w.write(t, cc)
				e, ok := cc.cache.GetEntryQuietly(1)
				require.True(t, ok)
				require.Equal(t, 2, e.Value)
				require.Equal(t, specRefresh, e.RefreshableAfter())
				cc.run()
				cc.requireDeletions(t, DeletionEvent[int, int]{Key: 1, Value: 1, Cause: CauseExpiration})
			})
		})
	}
}

// A refresh whose entry expires while it is in flight is discarded, as for an entry that was
// written or invalidated in the meantime: the expired entry is absent, so there is nothing left
// to refresh. Its value was written over the expired entry and brought the key back.
func TestCache_RefreshOfExpiredEntryIsDiscarded(t *testing.T) {
	t.Parallel()

	refreshes := []struct {
		name    string
		refresh func(t *testing.T, cc *cacheContext, loader Loader[int, int])
	}{
		{"Get", func(t *testing.T, cc *cacheContext, loader Loader[int, int]) {
			v, err := cc.cache.Get(1, loader)
			require.NoError(t, err)
			require.Equal(t, 1, v)
		}},
		{"Refresh", func(_ *testing.T, cc *cacheContext, loader Loader[int, int]) {
			cc.cache.Refresh(1, loader)
		}},
	}
	spec := cacheSpec{expiry: withExpiry, refresh: withRefresh}
	for _, r := range refreshes {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()

			forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
				tl := newTestLoader[int, int](func(ctx context.Context, key int) (int, error) {
					return 2, nil
				})
				cc.cache.Set(1, 1)
				cc.run()
				cc.advance(specRefresh + time.Second) // refreshable, not expired yet

				r.refresh(t, cc, tl)
				cc.advance(specExpiry) // expires before the refresh runs
				cc.run()
				require.Equal(t, uint64(1), tl.calls.Load())
				cc.requireValue(t, 1, 0)
			})
		})
	}
}

// A creation sees no expiration or refresh time, whether the key was absent or held an expired
// entry that is still in the table. A non-positive duration keeps the time it sees: for an
// absent key, never; over an expired entry, its deadline in the past, which made the new entry
// invisible at once and refreshable on its first read.
func TestCache_CreationOverExpiredEntrySeesNoDeadlines(t *testing.T) {
	t.Parallel()

	// The first value gets a lifetime; any other gets a non-positive duration.
	durations := func(d time.Duration) func(e Entry[int, int]) time.Duration {
		return func(e Entry[int, int]) time.Duration {
			if e.Value == 1 {
				return d
			}
			return 0
		}
	}
	clk := newNonTickingClock()
	c, run := newDeferredCache(clk,
		ExpiryWritingFunc(durations(time.Minute)),
		RefreshWritingFunc(durations(10*time.Second)),
	)
	c.Set(1, 1)
	run()
	clk.Sleep(2 * time.Minute) // expired, but still in the table

	c.Set(1, 2)
	c.Set(2, 2) // absent
	for key := 1; key <= 2; key++ {
		e, ok := c.GetEntryQuietly(key)
		require.True(t, ok, "key %d", key)
		require.Equal(t, unreachableExpiresAt, e.ExpiresAtNano, "key %d", key)
		require.Equal(t, unreachableRefreshableAt, e.RefreshableAtNano, "key %d", key)
	}

	run()
	validateCache(t, c)
}

// The timer wheel removes an entry at its deadline, when reads stop seeing it, not a bucket later.
func TestCache_CleanUpAtDeadlineRemovesEntry(t *testing.T) {
	t.Parallel()

	spec := cacheSpec{expiry: withExpiry, executor: allExecutors}
	forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
		cc.cache.Set(1, 1)
		cc.run()
		cc.advance(specExpiry) // exactly the deadline

		_, ok := cc.cache.GetIfPresent(1)
		require.False(t, ok)
		cc.cache.CleanUp()
		cc.run()
		require.Zero(t, cc.cache.EstimatedSize())
		cc.requireDeletions(t, DeletionEvent[int, int]{Key: 1, Value: 1, Cause: CauseExpiration})
	})
}

// Maintenance replays the read buffer before the write buffer, so the timer wheel sees an access
// to a node before the node's insertion, or after its removal, and must schedule it exactly once,
// or not at all.
func TestCache_ReadsReplayedAroundWrites(t *testing.T) {
	t.Parallel()

	t.Run("before the insertion", func(t *testing.T) {
		t.Parallel()

		clk := newNonTickingClock()
		c, run := newDeferredCache(clk, ExpiryWriting[int, int](time.Minute), nil)
		c.Set(1, 1)
		_, ok := c.GetIfPresent(1)
		require.True(t, ok)
		run()
		validateCache(t, c)

		clk.Sleep(time.Minute)
		c.CleanUp()
		run()
		require.Zero(t, c.EstimatedSize())
		validateCache(t, c)
	})
	t.Run("expired before the insertion", func(t *testing.T) {
		t.Parallel()

		// An access schedules a node whose insertion is still in the write buffer, and the wheel
		// can expire it before the insertion is replayed (a drain replays a bounded number of
		// writes). The insertion then finds the node dead and leaves it out of the policies.
		clk := newNonTickingClock()
		c, run := newDeferredCache(clk, ExpiryWriting[int, int](time.Minute), nil)
		c.Set(1, 1)
		n := c.cache.hashmap.Get(1)

		ci := c.cache
		ci.evictionMutex.Lock()
		ci.onAccess(n)
		clk.Sleep(time.Minute)
		ci.readMaintenanceTime()
		ci.expireNodes()
		require.Zero(t, c.EstimatedSize())
		ci.drainWriteBuffer()
		ci.evictionMutex.Unlock()

		run()
		require.Zero(t, c.EstimatedSize())
		validateCache(t, c)
	})
	t.Run("after the removal", func(t *testing.T) {
		t.Parallel()

		clk := newNonTickingClock()
		c, run := newDeferredCache(clk, ExpiryWriting[int, int](time.Minute), nil)
		c.Set(1, 1)
		run()
		_, ok := c.GetIfPresent(1)
		require.True(t, ok)
		c.Invalidate(1)
		run()
		require.Zero(t, c.EstimatedSize())
		validateCache(t, c)
	})
}

// causeRecorder is a stats.Counter that also counts evictions and their weight by cause.
type causeRecorder struct {
	*stats.Counter
	mu      sync.Mutex
	counts  map[DeletionCause]int
	weights map[DeletionCause]uint64
}

func newCauseRecorder() *causeRecorder {
	return &causeRecorder{
		Counter: stats.NewCounter(),
		counts:  make(map[DeletionCause]int),
		weights: make(map[DeletionCause]uint64),
	}
}

func (r *causeRecorder) add(cause DeletionCause, weight uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[cause]++
	r.weights[cause] += uint64(weight)
}

func (r *causeRecorder) RecordOverflow(weight uint32) { r.add(CauseOverflow, weight) }

func (r *causeRecorder) RecordExpiration(weight uint32) { r.add(CauseExpiration, weight) }

// A recorder that implements stats.EvictionCauseRecorder is given the cause of every eviction,
// whichever path removes the entry, and RecordEviction still counts all of them.
func TestCache_EvictionCauseRecorder(t *testing.T) {
	t.Parallel()

	weigher := func(_, v int) uint32 { return uint32(v%3 + 1) }
	for _, tt := range []struct {
		name string
		run  func(c *Cache[int, int], clk *nonTickingClock)
		// the cause that run must lead to, or zero if it must not evict
		cause DeletionCause
	}{
		{"overflow", func(c *Cache[int, int], _ *nonTickingClock) {
			for i := range 30 {
				c.Set(i, i)
			}
			c.CleanUp()
		}, CauseOverflow},
		{"expiration/timerWheel", func(c *Cache[int, int], clk *nonTickingClock) {
			for i := range 5 {
				c.Set(i, i)
			}
			clk.Sleep(2 * time.Minute)
			c.CleanUp()
		}, CauseExpiration},
		{"expiration/set", func(c *Cache[int, int], clk *nonTickingClock) {
			c.Set(1, 1)
			clk.Sleep(2 * time.Minute)
			c.Set(1, 2)
		}, CauseExpiration},
		{"expiration/compute", func(c *Cache[int, int], clk *nonTickingClock) {
			c.Set(1, 1)
			clk.Sleep(2 * time.Minute)
			c.Compute(1, func(int, bool) (int, ComputeOp) { return 0, CancelOp })
		}, CauseExpiration},
		{"expiration/forSize", func(c *Cache[int, int], clk *nonTickingClock) {
			for i := range 5 {
				c.Set(i, i)
			}
			c.CleanUp()
			clk.Sleep(time.Minute - time.Millisecond)
			c.CleanUp()
			// expired, but the timer wheel's tick has not been reached yet
			clk.Sleep(2 * time.Millisecond)
			for i := 5; i < 30; i++ {
				c.Set(i, i)
			}
			c.CleanUp()
		}, CauseExpiration},
		{"expiration/invalidate", func(c *Cache[int, int], clk *nonTickingClock) {
			c.Set(1, 1)
			clk.Sleep(2 * time.Minute)
			c.Invalidate(1)
		}, CauseExpiration},
		{"expiration/invalidateAll", func(c *Cache[int, int], clk *nonTickingClock) {
			for i := range 5 {
				c.Set(i, i)
			}
			clk.Sleep(2 * time.Minute)
			c.InvalidateAll()
		}, CauseExpiration},
		{"manual", func(c *Cache[int, int], _ *nonTickingClock) {
			c.Set(1, 1)
			c.Set(1, 2)
			c.Invalidate(1)
		}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu      sync.Mutex
				counts  = make(map[DeletionCause]int)
				weights = make(map[DeletionCause]uint64)
			)
			rec := newCauseRecorder()
			clk := newNonTickingClock()
			c := Must(&Options[int, int]{
				MaximumWeight:    20,
				Weigher:          weigher,
				ExpiryCalculator: ExpiryWriting[int, int](time.Minute),
				Clock:            clk,
				StatsRecorder:    rec,
				Executor:         syncExecutor,
				OnDeletion: func(e DeletionEvent[int, int]) {
					if !e.WasEvicted() {
						return
					}
					mu.Lock()
					defer mu.Unlock()
					counts[e.Cause]++
					weights[e.Cause] += uint64(weigher(e.Key, e.Value))
				},
			})
			tt.run(c, clk)

			mu.Lock()
			defer mu.Unlock()
			if tt.cause == 0 {
				require.Empty(t, counts)
			} else {
				require.Positive(t, counts[tt.cause], "nothing was removed with %v", tt.cause)
			}
			require.Equal(t, counts, rec.counts)
			require.Equal(t, weights, rec.weights)
			var total, totalWeight uint64
			for cause, n := range counts {
				total += uint64(n)
				totalWeight += weights[cause]
			}
			s := rec.Snapshot()
			require.Equal(t, total, s.Evictions)
			require.Equal(t, totalWeight, s.EvictionWeight)
			validateCache(t, c)
		})
	}
}

// An entry that has expired, but that the timer wheel has not reached yet, is reported as expired
// when it is evicted for size, as every other path reports it.
func TestCache_SizeEvictionOfExpiredEntryReportsExpiration(t *testing.T) {
	t.Parallel()

	clk := newNonTickingClock()
	var q queuedExecutor
	var deleted, atomicDeleted []DeletionEvent[int, int]
	c := Must(&Options[int, int]{
		MaximumSize:      10,
		Clock:            clk,
		ExpiryCalculator: ExpiryWriting[int, int](20 * time.Millisecond),
		OnDeletion: func(e DeletionEvent[int, int]) {
			deleted = append(deleted, e)
		},
		OnAtomicDeletion: func(e DeletionEvent[int, int]) {
			atomicDeleted = append(atomicDeleted, e)
		},
		Executor: q.execute,
	})
	run := q.run
	for k := 0; k < 10; k++ {
		c.Set(k, k)
	}
	run()
	clk.Sleep(40 * time.Millisecond) // expired, but within the wheel's current tick

	c.SetMaximum(5)
	run()
	require.Len(t, deleted, 5)
	for _, e := range deleted {
		require.Equal(t, CauseExpiration, e.Cause, "key %d", e.Key)
	}
	require.ElementsMatch(t, deleted, atomicDeleted)
	validateCache(t, c)
}

// The OnDeletion listener of an eviction or an expiration sees it counted in the statistics.
func TestCache_DeletionListenerSeesEvictionCounted(t *testing.T) {
	t.Parallel()

	check := func(t *testing.T, cc *cacheContext, remove func()) {
		t.Helper()

		var seen []uint64
		cc.onDeletion = func(DeletionEvent[int, int]) {
			seen = append(seen, cc.stats.Snapshot().Evictions)
		}
		remove()
		cc.cache.CleanUp()
		cc.run()
		require.NotEmpty(t, seen)
		for i, evictions := range seen {
			require.GreaterOrEqual(t, evictions, uint64(i+1), "deletion %d", i)
		}
	}
	t.Run("overflow", func(t *testing.T) {
		t.Parallel()

		spec := cacheSpec{
			maximum:    []maximumKind{sizeBounded, weightBounded},
			population: []populationKind{fullCache},
			executor:   allExecutors,
		}
		forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
			check(t, cc, func() { cc.cache.Set(absentKey, 1) })
		})
	})
	t.Run("expiration", func(t *testing.T) {
		t.Parallel()

		spec := cacheSpec{
			expiry:     withExpiry,
			population: []populationKind{partialCache, fullCache},
			executor:   allExecutors,
		}
		forEachSpec(t, spec, func(t *testing.T, cc *cacheContext) {
			check(t, cc, func() { cc.advance(specExpiry) })
		})
	})
}

// The policy can choose a node that a write has already replaced, while the replacement's task is
// still in the write buffer. Evicting it only drops it from the policy: the replaced value is
// reported once, as replaced, and nothing is counted as an eviction for it.
func TestCache_EvictionOfReplacedNodeReportsNothing(t *testing.T) {
	t.Parallel()

	counter := stats.NewCounter()
	var deleted []DeletionEvent[int, string]
	c := Must(&Options[int, string]{
		MaximumSize:   2,
		StatsRecorder: counter,
		OnDeletion: func(e DeletionEvent[int, string]) {
			deleted = append(deleted, e)
		},
		Executor: func(fn func()) {
			fn()
		},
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
	c.Set(1, "b")         // replaces n1; the update task stays in the buffer
	require.True(t, n1.IsRetired())
	require.Equal(t, n1.AsPointer(), ci.evictionPolicy.probation.Head().AsPointer())
	ci.evictNodes()
	require.True(t, n1.IsDead())
	ci.evictionMutex.Unlock()
	c.CleanUp()

	replaced, evictions := 0, 0
	for _, e := range deleted {
		if e.Value == "a" {
			require.Equal(t, CauseReplacement, e.Cause)
			replaced++
		}
		if e.Cause == CauseOverflow {
			evictions++
		}
	}
	require.Equal(t, 1, replaced)
	require.Equal(t, uint64(evictions), counter.Snapshot().Evictions)
	v, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, "b", v)
	validateCache(t, c)
}

func TestCache_ScheduleDrainBuffersDoesNotAllocate(t *testing.T) {
	c := Must(&Options[int, int]{
		MaximumSize: 10,
		Executor:    func(fn func()) { fn() },
	})

	allocs := testing.AllocsPerRun(100, func() {
		c.cache.drainStatus.Store(required)
		c.cache.scheduleDrainBuffers()
	})
	require.Zero(t, allocs)
	require.Equal(t, idle, c.cache.drainStatus.Load())
}

// Writers that run while Hottest, Coldest, InvalidateAll or a warm-up holds evictionMutex cannot
// take it and leave a drain required. The holder schedules it after the unlock, so an idle
// cache goes back to its maximum.
func TestCache_LockHoldersScheduleRequiredDrain(t *testing.T) {
	t.Parallel()

	const maximum = 100
	newFullCache := func(opts *Options[int, int]) *Cache[int, int] {
		opts.MaximumSize = maximum
		c := Must(opts)
		for i := 0; i < maximum; i++ {
			c.Set(i, i)
		}
		// Waits out the drains that the writes started: a late one would drain the writes made
		// during the hold.
		c.CleanUp()
		time.Sleep(50 * time.Millisecond)
		c.CleanUp()
		return c
	}
	writeMore := func(c *Cache[int, int]) {
		for i := maximum; i < maximum+50; i++ {
			c.Set(i, i)
		}
	}
	backToMaximum := func(t *testing.T, c *Cache[int, int]) {
		t.Helper()
		require.Eventually(t, func() bool {
			return c.EstimatedSize() <= maximum && c.cache.drainStatus.Load() == idle
		}, time.Second, 5*time.Millisecond, "the idle cache stays above its maximum: size=%d", c.EstimatedSize())
	}

	for _, hottest := range []bool{true, false} {
		t.Run(fmt.Sprintf("hottest=%v", hottest), func(t *testing.T) {
			t.Parallel()

			c := newFullCache(&Options[int, int]{})
			seq := c.Coldest()
			if hottest {
				seq = c.Hottest()
			}
			for range seq {
				writeMore(c)
				break
			}
			backToMaximum(t, c)
		})
	}

	t.Run("InvalidateAll", func(t *testing.T) {
		t.Parallel()

		var (
			c       *Cache[int, int]
			fired   atomic.Bool
			blocked atomic.Bool
		)
		c = newFullCache(&Options[int, int]{
			// keeps the writes out of the bucket locked for the notification
			InitialCapacity: 1 << 16,
			// runs while InvalidateAll holds evictionMutex
			OnAtomicDeletion: func(e DeletionEvent[int, int]) {
				if e.Cause != CauseInvalidation || !fired.CompareAndSwap(false, true) {
					return
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					for i := 1000; i < 1000+2*maximum; i++ {
						c.Set(i, i)
					}
				}()
				select {
				case <-done:
				case <-time.After(300 * time.Millisecond):
					blocked.Store(true)
				}
			},
		})
		c.InvalidateAll()
		if blocked.Load() {
			t.Skip("a write shared the bucket of an invalidated key")
		}
		backToMaximum(t, c)
	})

	t.Run("warm-up", func(t *testing.T) {
		t.Parallel()

		c := newFullCache(&Options[int, int]{})
		warmed := make(chan struct{})
		go func() {
			defer close(warmed)
			// many reads keep the lock held for a while
			warmUp(c, []warmKey[int]{{key: 0, reads: 3_000_000}})
		}()
		// the cache is idle, so only the warm-up holds the lock
		for c.cache.evictionMutex.TryLock() {
			c.cache.evictionMutex.Unlock()
			runtime.Gosched()
		}
		writeMore(c)
		if c.cache.evictionMutex.TryLock() {
			c.cache.evictionMutex.Unlock()
			t.Skip("the warm-up ended before the writes")
		}
		<-warmed
		backToMaximum(t, c)
	})
}

// A scheduler that resumes late must not release the lock of the next schedule: if the next
// executor then panics, that schedule must still leave the drain required.
func TestCache_LateSchedulerKeepsNextDrainRequired(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	firstRan, firstResume := make(chan struct{}), make(chan struct{})
	secondEntered, secondPanic := make(chan struct{}), make(chan struct{})
	c := Must(&Options[int, int]{
		MaximumSize: 10,
		Executor: func(fn func()) {
			switch calls.Add(1) {
			case 1:
				fn()
				close(firstRan)
				<-firstResume
			case 2:
				close(secondEntered)
				<-secondPanic
				panic("executor rejected the task")
			default:
				fn()
			}
		},
	})

	c.cache.drainStatus.Store(required)
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	go func() {
		c.cache.scheduleDrainBuffers()
		close(firstDone)
	}()
	<-firstRan
	go func() {
		c.cache.scheduleDrainBuffers()
		close(secondDone)
	}()
	<-secondEntered
	close(firstResume)
	<-firstDone
	close(secondPanic)
	<-secondDone

	require.True(t, c.cache.evictionMutex.TryLock())
	c.cache.evictionMutex.Unlock()
	for i := 0; i < 100; i++ {
		c.Set(i, i)
	}
	require.LessOrEqual(t, c.EstimatedSize(), 10)
}

// heldReadExpiry gives entries a minute, an hour after a read, and holds the read that is armed
// in ExpireAfterRead.
type heldReadExpiry[V any] struct {
	armed            atomic.Bool
	entered, proceed chan struct{}
}

func (*heldReadExpiry[V]) ExpireAfterCreate(Entry[int, V]) time.Duration { return time.Minute }

func (*heldReadExpiry[V]) ExpireAfterUpdate(Entry[int, V], V) time.Duration { return time.Minute }

func (h *heldReadExpiry[V]) ExpireAfterRead(Entry[int, V]) time.Duration {
	if h.armed.CompareAndSwap(true, false) {
		close(h.entered)
		<-h.proceed
	}
	return time.Hour
}

// A read moves the deadline only if the entry has not expired while ExpireAfterRead ran. The
// entry expires during the read, a read in between finds the key absent, and the held read then
// moved the deadline an hour ahead: the key came back without a write.
func TestCache_ReadDoesNotReviveEntryThatExpiredDuringIt(t *testing.T) {
	t.Parallel()

	clk := newNonTickingClock()
	calc := &heldReadExpiry[int]{entered: make(chan struct{}), proceed: make(chan struct{})}
	c := Must(&Options[int, int]{
		Clock:            clk,
		ExpiryCalculator: calc,
		// the tasks never run: maintenance would remove the expired entry
		Executor: func(func()) {},
	})
	c.Set(1, 1) // expires at 60s
	clk.Sleep(50 * time.Second)

	calc.armed.Store(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.GetIfPresent(1) // live at 50s
	}()
	<-calc.entered
	clk.Sleep(20 * time.Second)
	_, ok := c.GetIfPresent(1)
	require.False(t, ok)
	close(calc.proceed)
	<-done

	_, ok = c.GetIfPresent(1)
	require.False(t, ok, "the read brought back the entry that expired while it ran")
}

// A read returns the value ExpireAfterRead was shown, so it comes before an update in place that
// runs meanwhile, and the update's deadline stands. The update stores the same deadline when the
// clock has not moved, and the held read, which compared only the deadline, gave the new value
// the hour it computed for the old one (and returned the new value). Values in a word and boxed
// values are replaced in place differently.
func TestCache_ReadDoesNotMoveDeadlineOfValueWrittenDuringIt(t *testing.T) {
	t.Parallel()

	t.Run("word", func(t *testing.T) {
		t.Parallel()
		testReadDoesNotMoveDeadlineOfValueWrittenDuringIt(t, 1, 2)
	})
	t.Run("boxed", func(t *testing.T) {
		t.Parallel()
		testReadDoesNotMoveDeadlineOfValueWrittenDuringIt(t, "a", "b")
	})
}

func testReadDoesNotMoveDeadlineOfValueWrittenDuringIt[V comparable](t *testing.T, v1, v2 V) {
	t.Helper()

	clk := newNonTickingClock()
	calc := &heldReadExpiry[V]{entered: make(chan struct{}), proceed: make(chan struct{})}
	c := Must(&Options[int, V]{
		Clock:            clk,
		ExpiryCalculator: calc,
	})
	// the second write leaves the node of any value updatable in place; both expire at 60s
	c.Set(1, v2)
	c.Set(1, v1)
	n := c.cache.hashmap.Get(1)
	require.True(t, n.CanSetValue())

	calc.armed.Store(true)
	done := make(chan struct{})
	var got V
	go func() {
		defer close(done)
		got, _ = c.GetIfPresent(1)
	}()
	<-calc.entered
	c.Set(1, v2) // expires at 60s too
	require.True(t, n.AsPointer() == c.cache.hashmap.Get(1).AsPointer(), "the node was replaced")
	close(calc.proceed)
	<-done
	require.Equal(t, v1, got, "the read returned a value other than the one ExpireAfterRead was shown")

	entry, ok := c.GetEntryQuietly(1)
	require.True(t, ok)
	require.Equal(t, v2, entry.Value)
	require.Equal(t, time.Minute, entry.ExpiresAfter(), "the read of the old value moved the deadline of the new one")
	validateCache(t, c)
}

// A read compares what the node stores to tell whether the value was replaced, so it extends the
// deadline of any value, including a struct whose copies differ in their padding.
func TestCache_ReadExtendsDeadlineOfPaddedValue(t *testing.T) {
	t.Parallel()

	type word struct {
		A int8
		B int32
	}
	type boxed struct {
		A bool
		B *int
		C int8
	}
	testReadExtendsDeadline(t, word{A: 1, B: 2})
	testReadExtendsDeadline(t, boxed{A: true, C: 3})
}

func testReadExtendsDeadline[V any](t *testing.T, v V) {
	t.Helper()

	clk := newNonTickingClock()
	c := Must(&Options[int, V]{
		Clock:            clk,
		ExpiryCalculator: ExpiryAccessing[int, V](time.Minute),
	})
	// the second write leaves the node of any value updatable in place
	c.Set(1, v)
	c.Set(1, v)
	require.True(t, c.cache.hashmap.Get(1).CanSetValue())

	clk.Sleep(30 * time.Second)
	_, ok := c.GetIfPresent(1)
	require.True(t, ok)
	entry, ok := c.GetEntryQuietly(1)
	require.True(t, ok)
	require.Equal(t, time.Minute, entry.ExpiresAfter(), "the read did not extend the deadline")
}

func TestCache_ReplayBufferedReplacement(t *testing.T) {
	t.Parallel()

	// A string starts inline. Its first update replaces the node with a boxed
	// one before maintenance has seen either node.
	c := Must(&Options[int, string]{
		MaximumSize: 10,
		Executor:    func(func()) {},
	})
	c.Set(1, "old")
	c.Set(1, "new")
	c.Set(2, "removed")
	c.Invalidate(2)
	runtime.GC()
	c.CleanUp()

	value, ok := c.GetIfPresent(1)
	require.True(t, ok)
	require.Equal(t, "new", value)
	require.Equal(t, 1, c.EstimatedSize())
	validateCache(t, c)
}

// GetIfPresent never starts a refresh. Only expiration needs the current time.
func TestGetIfPresent_ClockOnlyForExpiration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		maximum int
		expiry  bool
	}{
		{0, false},
		{10, false},
		{0, true},
		{10, true},
	} {
		t.Run(fmt.Sprintf("maximum=%d/expiry=%t", tc.maximum, tc.expiry), func(t *testing.T) {
			t.Parallel()

			clock := &countingClock{nonTickingClock: newNonTickingClock()}
			opts := &Options[int, int]{
				MaximumSize:       tc.maximum,
				Clock:             clock,
				RefreshCalculator: RefreshWriting[int, int](time.Second),
				Executor:          func(f func()) { f() },
			}
			if tc.expiry {
				opts.ExpiryCalculator = ExpiryWriting[int, int](2 * time.Second)
			}
			c := Must(opts)
			defer c.StopAllGoroutines()
			c.Set(1, 42)
			clock.Sleep(time.Second)
			before := clock.calls.Load()
			v, ok := c.GetIfPresent(1)
			require.True(t, ok)
			require.Equal(t, 42, v)
			v, ok = c.GetIfPresent(2)
			require.False(t, ok)
			require.Zero(t, v)
			if !tc.expiry {
				require.Equal(t, before, clock.calls.Load())
				return
			}
			clock.Sleep(time.Second)
			v, ok = c.GetIfPresent(1)
			require.False(t, ok)
			require.Zero(t, v)
		})
	}
}
