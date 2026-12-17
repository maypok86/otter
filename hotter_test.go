// Copyright (c) 2026 Alexey Kupershtokh and contributors. All rights reserved.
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
	"bytes"
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maypok86/otter/v2/internal/generated/node"
	"github.com/maypok86/otter/v2/stats"
)

func TestHotterOptions(t *testing.T) {
	t.Parallel()
	_, err := New(&Options[int, int]{MaximumSize: 2, EvictionPolicy: EvictionPolicy(255)})
	require.Error(t, err)
	c := Must(&Options[int, int]{MaximumSize: 2})
	require.Nil(t, c.cache.evictionPolicy.hotter)
	require.NotNil(t, c.cache.evictionPolicy.sketch)
	unbounded := Must(&Options[int, int]{EvictionPolicy: Hotter})
	require.Nil(t, unbounded.cache.evictionPolicy)
}

func TestHotterAdmission(t *testing.T) {
	t.Parallel()
	var removed, atomic []DeletionEvent[int, int]
	c := Must(&Options[int, int]{
		MaximumSize: 5, EvictionPolicy: Hotter, StatsRecorder: stats.NewCounter(),
		OnDeletion:       func(e DeletionEvent[int, int]) { removed = append(removed, e) },
		OnAtomicDeletion: func(e DeletionEvent[int, int]) { atomic = append(atomic, e) },
		Executor:         func(fn func()) { fn() },
	})
	p := c.cache.evictionPolicy
	require.Nil(t, p.sketch)
	p.rand = func() uint32 { return 0 }
	h := p.hotter
	for i := range 5 {
		c.Set(i, i)
	}
	for range 20 {
		c.GetIfPresent(0)
	}
	c.CleanUp()
	require.Equal(t, uint8(15), h.slots[0].frequency)
	now := h.now
	c.GetEntryQuietly(0)
	c.CleanUp()
	require.Equal(t, now, h.now)
	c.Set(5, 5)
	validateCache(t, c)
	require.Len(t, removed, 1)
	require.Equal(t, atomic, removed)
	require.Equal(t, CauseOverflow, removed[0].Cause)
	require.NotEqual(t, 0, removed[0].Key)
	require.Equal(t, uint64(1), c.Stats().Evictions)
	require.Equal(t, uint64(20), c.Stats().Hits)
	require.Equal(t, 5, c.cache.nodeManager.Key(h.kind.FromPointer(h.slots[0].ptr)))
	hot := slices.Collect(c.Hottest())
	cold := slices.Collect(c.Coldest())
	require.Len(t, hot, 5)
	require.Equal(t, 0, hot[0].Key)
	slices.Reverse(cold)
	require.Equal(t, hot, cold)
	// The victim entered at key+1 and waited until the new insertion.
	b := hotterBin(uint32(h.now) - uint32(removed[0].Key+1))
	require.Equal(t, float32(1), h.history[0].ends[b])
	require.Zero(t, h.history[0].hits[b])
}

func TestHotterWeightTransitions(t *testing.T) {
	t.Parallel()
	c := Must(&Options[int, int]{
		EvictionPolicy: Hotter, MaximumWeight: math.MaxUint64, Weigher: func(_, v int) uint32 { return uint32(v) },
		Executor: func(fn func()) { fn() },
	})
	for i := range 200 {
		c.Set(i, i%3)
	}
	validateCache(t, c)
	for i := range 200 {
		c.Set(i, 0)
		c.Set(i, i%2)
	}
	validateCache(t, c)
	require.Equal(t, uint64(100), c.WeightedSize())
	c.SetMaximum(4)
	validateCache(t, c)
	require.Equal(t, uint64(4), c.WeightedSize())
	require.Equal(t, 104, c.EstimatedSize())
	c.Set(201, 6)
	_, ok := c.GetIfPresent(201)
	require.False(t, ok)
	c.SetMaximum(0)
	validateCache(t, c)
	require.Equal(t, 100, c.EstimatedSize())
	for i := range 100 {
		_, ok := c.GetIfPresent(i * 2)
		require.True(t, ok)
	}
	c.SetMaximum(10)
	c.Set(2, 7)
	c.Set(4, 5)
	validateCache(t, c)
	require.LessOrEqual(t, c.WeightedSize(), uint64(10))
	c.InvalidateAll()
	validateCache(t, c)
	require.Empty(t, c.cache.evictionPolicy.hotter.slots)
}

func TestHotterLoadingAndPersistence(t *testing.T) {
	t.Parallel()
	clock := newNonTickingClock()
	opts := &Options[int, int]{
		MaximumSize: 12, EvictionPolicy: Hotter, Clock: clock,
		ExpiryCalculator:  ExpiryWriting[int, int](time.Minute),
		RefreshCalculator: RefreshWriting[int, int](time.Second),
		Executor:          func(fn func()) { fn() },
	}
	c := Must(opts)
	defer c.StopAllGoroutines()
	ctx := context.Background()
	loader := LoaderFunc[int, int](func(_ context.Context, k int) (int, error) { return k + 10, nil })
	v, err := c.Get(ctx, 1, loader)
	require.NoError(t, err)
	require.Equal(t, 11, v)
	bulk := BulkLoaderFunc[int, int](func(_ context.Context, keys []int) (map[int]int, error) {
		result := make(map[int]int, len(keys))
		for _, k := range keys {
			result[k] = 2 * k
		}
		return result, nil
	})
	vs, err := c.BulkGet(ctx, []int{1, 2, 3}, bulk)
	require.NoError(t, err)
	require.Equal(t, map[int]int{1: 11, 2: 4, 3: 6}, vs)
	c.CleanUp()
	now := c.cache.evictionPolicy.hotter.now
	r := <-c.Refresh(ctx, 2, loader)
	require.NoError(t, r.Err)
	require.Equal(t, 12, r.Value)
	c.CleanUp()
	require.Equal(t, now, c.cache.evictionPolicy.hotter.now, "a refresh is not a second hit")
	validateCache(t, c)
	var buf bytes.Buffer
	require.NoError(t, SaveCacheTo(c, &buf))
	restored := Must(opts)
	defer restored.StopAllGoroutines()
	require.NoError(t, LoadCacheFrom(restored, &buf))
	validateCache(t, restored)
	require.Equal(t, 3, restored.EstimatedSize())
	value, ok := restored.GetIfPresent(2)
	require.True(t, ok)
	require.Equal(t, 12, value)
	clock.Sleep(2 * time.Minute)
	restored.CleanUp()
	validateCache(t, restored)
	require.Zero(t, restored.EstimatedSize())
}

func TestHotterBatchAndResize(t *testing.T) {
	t.Parallel()
	var q queuedExecutor
	c := Must(&Options[int, int]{MaximumSize: 3, EvictionPolicy: Hotter, Executor: q.execute})
	for i := range 45 {
		c.Set(i, i)
	}
	q.run()
	validateCache(t, c)
	require.Equal(t, 3, c.EstimatedSize())
	_, ok := c.GetEntryQuietly(44)
	require.True(t, ok)
	for _, n := range []uint64{2, 1, 0, 1, 7, math.MaxUint64, 500, 0} {
		c.SetMaximum(n)
		for i := range 140 {
			c.Set(i, i)
		}
		q.run()
		validateCache(t, c)
		require.LessOrEqual(t, uint64(c.EstimatedSize()), n)
	}
}

func TestHotterLateTasks(t *testing.T) {
	t.Parallel()
	nm := node.NewManager[int, int](node.Config{WithWeight: true})
	p := newHotterPolicy[int](nm.Kind, true, 0, nm.KeyOffset(), func(n node.Node) bool { return n.Weight() != 0 })
	p.setMaximumSize(3)
	a := nm.Create(1, 1, 0, 0, 3)
	b := nm.Create(2, 2, 0, 0, 2)
	p.access(a)
	p.add(a)
	p.add(b)
	// Simulate a writer zeroing the chosen entry after the policy selected it.
	a.SetWeight(0)
	p.evictNodes()
	require.True(t, p.contains(a))
	require.Equal(t, uint64(2), p.weightedSize)
	p.reweigh(a)
	p.reweigh(a)
	require.Equal(t, uint64(2), p.weightedSize)
	a.Retire()
	a2 := nm.Create(1, 2, 0, 0, 1)
	p.update(a2, a, false)
	p.access(a)
	p.makeDead(a)
	require.True(t, p.contains(a2))
	require.False(t, p.contains(a))
	require.Equal(t, 2, p.hotter.active)
	require.Equal(t, uint64(3), p.weightedSize)
	a2.Retire()
	late := nm.Create(1, 3, 0, 0, 1)
	late.Retire()
	p.update(late, a2, false)
	p.add(late)
	p.makeDead(late)
	require.Equal(t, uint64(2), p.weightedSize)
	require.Len(t, p.hotter.slots, 1)
}

func TestHotterIndex(t *testing.T) {
	t.Parallel()
	var h hotterCurve
	for i := uint32(1); i <= 600; i++ {
		h.finish(i, i%3 == 0)
	}
	h.finish(math.MaxUint32, true)
	old := h
	h.fit()
	// Independently enumerate every horizon, including the final bin on 386.
	for i := 1; i < hotterBins; i++ {
		var hits, spent, best float64
		for j := i; j < hotterBins; j++ {
			hits += float64(old.hits[j])
			width := float64(hotterLower(j+1) - hotterLower(j))
			spent += width + float64(old.partial[j])
			for k := j + 1; k < hotterBins; k++ {
				spent += float64(old.ends[k]) * width
			}
			best = max(best, hits/spent)
		}
		require.Equal(t, float32(best), h.value[i])
		require.Equal(t, .875*old.hits[i], h.hits[i])
	}
}

func TestHotterClockAndSketch(t *testing.T) {
	t.Parallel()
	c := Must(&Options[int, int]{MaximumSize: 32, EvictionPolicy: Hotter, Executor: func(fn func()) { fn() }})
	c.Set(1, 1)
	h := c.cache.evictionPolicy.hotter
	h.now = math.MaxUint32
	h.slots[0].last = 1
	c.Set(2, 2)
	require.Equal(t, uint32(1<<31-1), uint32(h.now)-h.slots[0].last)
	for i := range 4096 {
		if _, ok := c.GetIfPresent(i % 40); !ok {
			c.Set(i%40, i)
		}
	}
	validateCache(t, c)
	require.Greater(t, h.fitted, uint64(1<<32))
	require.Greater(t, h.aged, uint64(1<<32))
	require.GreaterOrEqual(t, h.guard, 0.0)
	require.LessOrEqual(t, h.guard, 1.0)
}

func TestHotterIntervals(t *testing.T) {
	t.Parallel()
	c := Must(&Options[int, int]{MaximumSize: 1600, EvictionPolicy: Hotter, Executor: func(fn func()) { fn() }})
	c.Set(1, 1)
	h := c.cache.evictionPolicy.hotter
	hit := func(gap int, class, count uint8) {
		t.Helper()
		for range gap - 1 {
			c.Set(2, 2)
		}
		c.GetIfPresent(1)
		c.CleanUp()
		require.Equal(t, class, h.slots[0].class())
		require.Equal(t, count, h.slots[0].frequency)
	}
	hit(1, 0, 3)
	hit(1, 0, 5)
	hit(4, 0, 5)
	hit(5, 1, 5)
	require.Equal(t, float32(1), h.history[0].hits[hotterBin(5)])
	require.Zero(t, h.history[1].hits[hotterBin(5)])
	hit(100, 1, 5)
	hit(101, 1, 6)
	c.Invalidate(1)
	c.Set(1, 1)
	e := h.slot(c.cache.hashmap.Get(1))
	require.Zero(t, e.class())
	require.Equal(t, uint8(5), e.frequency)
	validateCache(t, c)
}

func TestHotterRepeatedBatches(t *testing.T) {
	t.Parallel()
	var history hotterHistory
	add := func(class int, age uint32, n int) {
		for range n {
			history[class].finish(age, true)
		}
	}
	add(0, 768, 256)
	guard, boost := history.adapt(10, 1024, 4, false)
	require.Zero(t, guard)
	require.Zero(t, boost)
	require.Positive(t, history[0].value[hotterBin(768)])
	add(1, 2048, 4096)
	guard, _ = history.adapt(10, 1024, 0, true)
	require.Greater(t, guard, .25)

	history = hotterHistory{}
	add(0, 1280, 128)
	add(1, 1280, 1024)
	guard, _ = history.adapt(10, 1024, 0, false)
	require.Greater(t, guard, .25)
	guard, boost = history.adapt(10, 1024, 0, true)
	require.Zero(t, guard)
	require.Zero(t, boost)
}

func TestHotterSampling(t *testing.T) {
	t.Parallel()
	c := Must(&Options[int, int]{MaximumSize: 8, EvictionPolicy: Hotter, StatsRecorder: stats.NewCounter(), Executor: func(fn func()) { fn() }})
	c.Set(1, 1)
	c.Set(2, 2)
	h := c.cache.evictionPolicy.hotter
	for range 16 {
		c.GetIfPresent(1)
	}
	c.CleanUp()
	require.Equal(t, uint64(18), h.now)
	for i := 1; i <= 34; i++ {
		c.GetIfPresent(1)
		c.GetIfPresent(2)
		c.CleanUp()
		require.Equal(t, uint64(18+2*(min(i, 2)+max(0, i-2)/16)), h.now)
	}
	c.Invalidate(1)
	require.Zero(t, h.readRun)
	c.GetIfPresent(2)
	c.CleanUp()
	require.Equal(t, uint64(27), h.now)
	require.Equal(t, uint64(85), c.Stats().Hits)
	validateCache(t, c)
}

func TestHotterSaturation(t *testing.T) {
	t.Parallel()
	c := Must(&Options[int, int]{MaximumSize: 64, InitialCapacity: 16, EvictionPolicy: Hotter, Executor: func(fn func()) { fn() }})
	c.Set(1, 1)
	h := c.cache.evictionPolicy.hotter
	hit := func() {
		c.GetIfPresent(1)
		c.CleanUp()
	}
	hit()
	hit()
	require.NotZero(t, h.slots[0].flags&hotterSketchFull)
	for i := 2; i <= 17; i++ {
		c.Set(i, i)
	}
	require.Zero(t, h.slots[0].flags&hotterSketchFull)
	hit()
	hit()
	hit()
	require.NotZero(t, h.slots[0].flags&hotterSketchFull)
	// In the stable phase only one hit in eight advances the sketch clock.
	h.now = h.period - 1
	for range 7 {
		hit()
	}
	require.Equal(t, h.period-1, h.now)
	hit()
	require.Equal(t, h.period, h.now)
	require.Zero(t, h.slots[0].flags&hotterSketchFull)
	for range 8 {
		hit()
	}
	require.NotZero(t, h.slots[0].flags&hotterSketchFull)
	validateCache(t, c)
}
