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
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/maypok86/otter/v2/internal/deque"
	"github.com/maypok86/otter/v2/internal/generated/node"
)

// validateCache checks the invariants that tie the hash table to the eviction and
// expiration policies. It replays the buffers and holds the eviction lock while checking,
// so all writers and background tasks must be finished before it is called.
func validateCache[K comparable, V any](t testing.TB, c *Cache[K, V]) {
	t.Helper()

	ci := c.cache
	if !ci.withMaintenance {
		return
	}
	ci.evictionMutex.Lock()
	defer ci.evictionMutex.Unlock()
	ci.maintenance(nil)

	var problems []string
	report := func(format string, args ...any) {
		if len(problems) < 20 {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}

	inMap := make(map[unsafe.Pointer]node.Node)
	ci.hashmap.Range(func(n node.Node) bool {
		inMap[n.AsPointer()] = n
		if !n.IsAlive() {
			report("key %v: the node in the hash table is not alive", ci.nodeManager.Key(n))
		}
		return true
	})

	if ci.withEviction {
		p := ci.evictionPolicy
		queued := make(map[unsafe.Pointer]string, len(inMap))
		var weighted, window, protected uint64
		walk := func(name string, d *deque.Linked, belongs func(n node.Node) bool, size *uint64) {
			// The walk follows the forward links; the back-links, the length and the tail must
			// agree with them.
			var prev node.Node
			linked := 0
			for n := range d.All() {
				if other, ok := queued[n.AsPointer()]; ok {
					if other == name {
						// the walk would follow the cycle for ever
						report("%s: the forward links loop back to key %v", name, ci.nodeManager.Key(n))
						break
					}
					report("key %v: the node is in both %s and %s", ci.nodeManager.Key(n), other, name)
				}
				queued[n.AsPointer()] = name
				if n.Prev() != prev {
					report("key %v: the node's back-link in %s does not point to the node before it", ci.nodeManager.Key(n), name)
				}
				prev = n
				linked++
				if !belongs(n) {
					report("key %v: the node is in %s, but its queue type is %d", ci.nodeManager.Key(n), name, n.GetQueueType())
				}
				if !n.IsAlive() {
					report("key %v: a node that is not alive is in %s", ci.nodeManager.Key(n), name)
				}
				if _, ok := inMap[n.AsPointer()]; !ok {
					report("key %v: the node is in %s, but not in the hash table", ci.nodeManager.Key(n), name)
				}
				if n.PolicyWeight() != n.Weight() {
					report("key %v: the policy accounts weight %d, but the node weighs %d", ci.nodeManager.Key(n), n.PolicyWeight(), n.Weight())
				}
				w := uint64(n.PolicyWeight())
				weighted += w
				if size != nil {
					*size += w
				}
			}
			if linked != d.Len() {
				report("%s: Len() = %d, but %d nodes are linked", name, d.Len(), linked)
			}
			if d.Tail() != prev {
				report("%s: the tail is not the last linked node", name)
			}
		}
		if h := p.hotter; h != nil {
			if h.active < 0 || h.active > len(h.slots) {
				report("invalid active prefix: %d of %d", h.active, len(h.slots))
			}
			for i, e := range h.slots {
				if _, ok := queued[e.ptr]; ok {
					report("duplicate Hotter slot %d", i)
				}
				queued[e.ptr] = "hotter"
				n, ok := inMap[e.ptr]
				if !ok {
					report("Hotter slot %d absent from map", i)
					continue
				}
				if h.slot(n) != &h.slots[i] {
					report("broken Hotter back-link at %d", i)
				}
				if n.PolicyWeight() != n.Weight() || (i < h.active) != (n.Weight() != 0) {
					report("wrong weight or region at Hotter slot %d", i)
				}
				if e.frequency == 0 || e.frequency > 15 {
					report("invalid frequency at Hotter slot %d", i)
				}
				weighted += uint64(n.PolicyWeight())
			}
		} else {
			walk("window", p.window, func(n node.Node) bool { return n.InWindow() }, &window)
			walk("probation", p.probation, func(n node.Node) bool { return n.InMainProbation() }, nil)
			walk("protected", p.protected, func(n node.Node) bool { return n.InMainProtected() }, &protected)
		}

		for ptr, n := range inMap {
			if _, ok := queued[ptr]; !ok {
				report("key %v: the node is in the hash table, but in no policy queue", ci.nodeManager.Key(n))
			}
		}
		if p.weightedSize != weighted {
			report("weightedSize = %d, but the queued nodes weigh %d", p.weightedSize, weighted)
		}
		if p.windowWeightedSize != window {
			report("windowWeightedSize = %d, but the window nodes weigh %d", p.windowWeightedSize, window)
		}
		if p.mainProtectedWeightedSize != protected {
			report("mainProtectedWeightedSize = %d, but the protected nodes weigh %d", p.mainProtectedWeightedSize, protected)
		}
		if p.weightedSize > p.maximum {
			report("weightedSize = %d exceeds the maximum %d", p.weightedSize, p.maximum)
		}
		if p.windowMaximum > p.maximum {
			report("windowMaximum = %d exceeds the maximum %d", p.windowMaximum, p.maximum)
		} else if p.mainProtectedMaximum > p.maximum-p.windowMaximum {
			report("mainProtectedMaximum = %d exceeds the main region's maximum %d", p.mainProtectedMaximum, p.maximum-p.windowMaximum)
		}
	}

	if ci.withExpiration {
		scheduled := make(map[unsafe.Pointer]bool, len(inMap))
		walked := 0
		for n := range ci.timerWheel.All() {
			// A node linked twice corrupts its bucket's list, which then never leads back to the
			// bucket's root: stop once the walk passes the number of entries.
			walked++
			if walked > len(inMap) {
				report("the timer wheel holds more nodes than the hash table: a bucket's list is corrupted")
				break
			}
			if scheduled[n.AsPointer()] {
				report("key %v: the node is scheduled in the timer wheel twice", ci.nodeManager.Key(n))
			}
			scheduled[n.AsPointer()] = true
			if !n.IsAlive() {
				report("key %v: a node that is not alive is in the timer wheel", ci.nodeManager.Key(n))
			}
			if _, ok := inMap[n.AsPointer()]; !ok {
				report("key %v: the node is in the timer wheel, but not in the hash table", ci.nodeManager.Key(n))
			}
		}
		for ptr, n := range inMap {
			if !scheduled[ptr] {
				report("key %v: the node is in the hash table, but not in the timer wheel", ci.nodeManager.Key(n))
			}
		}
	}

	if len(problems) > 0 {
		t.Fatalf("cache invariants are violated:\n%s", strings.Join(problems, "\n"))
	}
}

// fatalRecorder is a testing.TB whose Fatalf records the message instead of stopping the test,
// so that a test can check what validateCache reports.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.msg = fmt.Sprintf(format, args...)
}

// validateCache reports a broken policy: region maxima that do not fit the maximum, and a deque
// whose back-links, length or tail disagree with its forward links, or that loops.
func TestValidateCache_ReportsBrokenPolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		corrupt func(p *policy[int])
		want    string
	}{
		{"window maximum", func(p *policy[int]) { p.windowMaximum = p.maximum + 1 }, "windowMaximum"},
		{"protected maximum", func(p *policy[int]) { p.mainProtectedMaximum = p.maximum }, "mainProtectedMaximum"},
		{"back-link", func(p *policy[int]) { p.probation.Tail().SetPrev(nil) }, "back-link"},
		{"length", func(p *policy[int]) {
			// unlinked by its neighbours, which keeps the links consistent but not the length
			n := p.probation.Head().Next()
			n.Prev().SetNext(n.Next())
			n.Next().SetPrev(n.Prev())
		}, "Len()"},
		{"cycle", func(p *policy[int]) { p.probation.Tail().SetNext(p.probation.Head()) }, "forward links loop back"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := Must(&Options[int, int]{MaximumSize: 100})
			for i := range 50 {
				c.Set(i, i)
			}
			validateCache(t, c)

			c.cache.evictionMutex.Lock()
			tt.corrupt(c.cache.evictionPolicy)
			c.cache.evictionMutex.Unlock()
			r := &fatalRecorder{TB: t}
			validateCache(r, c)
			require.Contains(t, r.msg, tt.want)
		})
	}
}

// trackingExecutor runs tasks on new goroutines and lets a test wait until all of them,
// including the tasks they schedule themselves, have finished.
type trackingExecutor struct {
	wg sync.WaitGroup
}

func (e *trackingExecutor) execute(fn func()) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		fn()
	}()
}

// valueExpiry makes the expiration time depend on the value (1–50ms).
type valueExpiry[V any] struct {
	num func(v V) int
}

func (e valueExpiry[V]) ExpireAfterCreate(entry Entry[int, V]) time.Duration {
	return time.Duration(e.num(entry.Value)%50+1) * time.Millisecond
}

func (e valueExpiry[V]) ExpireAfterUpdate(entry Entry[int, V], oldValue V) time.Duration {
	return time.Duration(e.num(entry.Value)%50+1) * time.Millisecond
}

func (e valueExpiry[V]) ExpireAfterRead(entry Entry[int, V]) time.Duration {
	return entry.ExpiresAfter()
}

// wideValue has no pointers but does not fit in one word, so it is kept inline until the first
// update of its entry and behind a pointer afterwards.
type wideValue struct {
	n, pad int
	_      [8]byte
}

func TestCache_InvariantsAfterConcurrentLoad(t *testing.T) {
	t.Parallel()

	t.Run("word", func(t *testing.T) {
		t.Parallel()
		testInvariantsAfterConcurrentLoad(t, func(n int) int { return n }, func(v int) int { return v })
	})
	t.Run("inline", func(t *testing.T) {
		t.Parallel()
		testInvariantsAfterConcurrentLoad(t, func(n int) wideValue { return wideValue{n: n} }, func(v wideValue) int { return v.n })
	})
}

func testInvariantsAfterConcurrentLoad[V any](t *testing.T, toValue func(n int) V, num func(v V) int) {
	t.Helper()

	weigher := func(_ int, value V) uint32 { return uint32(num(value)%8 + 1) }
	configs := []struct {
		name string
		opts func(o *Options[int, V])
	}{
		{"size", func(o *Options[int, V]) { o.MaximumSize = 100 }},
		{"weight", func(o *Options[int, V]) {
			o.MaximumWeight = 500
			o.Weigher = weigher
		}},
		{"size_expiry", func(o *Options[int, V]) {
			o.MaximumSize = 100
			o.ExpiryCalculator = ExpiryWriting[int, V](20 * time.Millisecond)
		}},
		{"size_expiry_refresh", func(o *Options[int, V]) {
			o.MaximumSize = 100
			o.ExpiryCalculator = ExpiryAccessing[int, V](50 * time.Millisecond)
			o.RefreshCalculator = RefreshWriting[int, V](10 * time.Millisecond)
		}},
		{"expiry", func(o *Options[int, V]) {
			o.ExpiryCalculator = ExpiryWriting[int, V](20 * time.Millisecond)
		}},
		{"size_value_expiry_refresh", func(o *Options[int, V]) {
			// deadlines move both later and earlier on update, and expired entries are written again
			o.MaximumSize = 100
			o.ExpiryCalculator = valueExpiry[V]{num: num}
			o.RefreshCalculator = RefreshWriting[int, V](5 * time.Millisecond)
		}},
		{"weight_value_expiry", func(o *Options[int, V]) {
			// one reconciliation fixes both the weight and the deadline
			o.MaximumWeight = 500
			o.Weigher = weigher
			o.ExpiryCalculator = valueExpiry[V]{num: num}
		}},
	}

	// Use the same concurrent workloads for both eviction policies.
	for _, cfg := range configs {
		if cfg.name == "expiry" {
			continue
		}
		extra := cfg
		extra.name = "hotter_" + cfg.name
		extra.opts = func(o *Options[int, V]) {
			cfg.opts(o)
			o.EvictionPolicy = Hotter
		}
		configs = append(configs, extra)
	}
	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			t.Parallel()

			exec := &trackingExecutor{}
			o := &Options[int, V]{Executor: exec.execute}
			cfg.opts(o)
			c := Must(o)

			loader := LoaderFunc[int, V](func(ctx context.Context, key int) (V, error) {
				return toValue(key), nil
			})

			const (
				goroutines = 8
				keys       = 400
			)
			ctx := context.Background()
			deadline := time.Now().Add(150 * time.Millisecond)
			var wg sync.WaitGroup
			for g := 0; g < goroutines; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r := rand.New(rand.NewPCG(uint64(g), 42))
					for time.Now().Before(deadline) {
						// a skewed key space, so that some keys are written back to back
						k := r.IntN(keys) % (1 + r.IntN(keys))
						n := r.IntN(1000)
						v := toValue(n)
						switch op := r.IntN(100); {
						case op < 30:
							c.Set(k, v)
						case op < 40:
							c.SetIfAbsent(k, v)
						case op < 55:
							c.Compute(k, func(old V, found bool) (V, ComputeOp) {
								return v, ComputeOp(n % 3)
							})
						case op < 65:
							c.Invalidate(k)
						case op < 80:
							_, _ = c.Get(ctx, k, loader)
						default:
							c.GetIfPresent(k)
						}
					}
				}()
			}
			wg.Wait()
			exec.wg.Wait()

			validateCache(t, c)
		})
	}
}

// A value whose expiration time has not passed must never be removed as expired, even if
// maintenance expires the previous value of the same key concurrently with the write.
func TestCache_ExpirationKeepsFreshWrites(t *testing.T) {
	t.Parallel()

	for _, withSize := range []bool{false, true} {
		t.Run(fmt.Sprintf("size=%v", withSize), func(t *testing.T) {
			t.Parallel()

			const (
				writers = 4
				keys    = 64
				ttl     = 2 * time.Second
			)
			clk := newNonTickingClock()
			// Every value is the clock reading taken right before it was written, a lower
			// bound of the write time the cache used, so its expiration time is at least
			// value + ttl.
			var violations atomic.Int64
			var first atomic.Pointer[string]
			o := &Options[int, int64]{
				Clock:            clk,
				ExpiryCalculator: ExpiryWriting[int, int64](ttl),
				OnDeletion: func(e DeletionEvent[int, int64]) {
					if e.Cause != CauseExpiration && e.Cause != CauseOverflow {
						return
					}
					if now := clk.NowNano(); e.Value+int64(ttl) > now {
						violations.Add(1)
						msg := fmt.Sprintf("key %d: a value written %v ago with a TTL of %v was removed (%v)",
							e.Key, time.Duration(now-e.Value), ttl, e.Cause)
						first.CompareAndSwap(nil, &msg)
					}
				},
			}
			if withSize {
				// large enough that nothing is evicted by size
				o.MaximumSize = 10 * keys
			}
			c := Must(o)

			var stop atomic.Bool
			var wg sync.WaitGroup
			for w := 0; w < writers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; !stop.Load(); i++ {
						c.Set(w+(i%(keys/writers))*writers, clk.NowNano())
					}
				}()
			}
			for step := 0; step < 40; step++ {
				clk.Sleep(250 * time.Millisecond)
				c.CleanUp()
			}
			stop.Store(true)
			wg.Wait()
			c.CleanUp()

			if n := violations.Load(); n > 0 {
				t.Fatalf("%d fresh values were removed as expired, first: %s", n, *first.Load())
			}
			validateCache(t, c)
		})
	}
}
