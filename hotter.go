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
	"cmp"
	"iter"
	"math"
	"slices"
	"unsafe"

	"github.com/maypok86/otter/v2/internal/generated/node"
	"github.com/maypok86/otter/v2/internal/xruntime"
)

const (
	hotterReused uint8 = 1 << iota
	hotterSketchFull
)

// A dense array makes the four random blocks cheap to sample. No values are
// copied when an entry changes regions. Only maintenance touches these slots.
type hotterSlot struct {
	ptr       unsafe.Pointer
	last      uint32
	frequency uint8
	flags     uint8
	pending   uint8
	reads     uint8
}

func (e *hotterSlot) class() uint8 { return e.flags & hotterReused }

type hotterStore struct {
	kind   *node.Kind
	offset uintptr
	slots  []hotterSlot
	// Positive weights occupy [0,active). Zero-weight entries stay reachable
	// for iteration and reweighing without ever entering the victim sample.
	active  int
	cursor  int
	readRun uint64
	changed uint64
	hotterModel
}

type hotterPolicy[K comparable] struct {
	hotterStore
	hasher xruntime.Hasher[K]
}

func newHotterPolicy[K comparable](kind *node.Kind, weighted bool, hint uint64, keyOffset uintptr, evict func(node.Node) bool) *policy[K] {
	h := &hotterPolicy[K]{hotterStore: hotterStore{kind: kind, offset: kind.LinksOffset()}, hasher: xruntime.NewHasher[K]()}
	if hint > 0 {
		h.slots = make([]hotterSlot, 0, hint+1)
		h.sketch = make([]byte, 8*hint)
	}
	return &policy[K]{hotter: h, isWeighted: weighted, evict: evict, rand: xruntime.Fastrand, keyOffset: keyOffset}
}

// As in deque.Linked, the kind provides the offset of the policy links.
// Hotter uses the first pointer as a back-link to a slot instead of a list
// predecessor. These nodes never enter a linked eviction queue. The wheel
// uses separate links. No integers are stored in pointer fields.
func (h *hotterStore) links(ptr unsafe.Pointer) *node.Links {
	return (*node.Links)(unsafe.Add(ptr, h.offset))
}

func (h *hotterStore) slot(n node.Node) *hotterSlot {
	return (*hotterSlot)(h.links(node.PointerOf(n)).Prev)
}

func (h *hotterStore) bind(e *hotterSlot) {
	h.links(e.ptr).Prev = unsafe.Pointer(e)
}

func (h *hotterStore) swap(a, b *hotterSlot) {
	if a == b {
		return
	}
	*a, *b = *b, *a
	h.bind(a)
	h.bind(b)
}

func (h *hotterStore) resize(maximum uint64, weighted bool) {
	if weighted {
		maximum = uint64(h.active)
	}
	h.configure(maximum)
	h.cursor = 0
	h.readRun, h.changed = 0, h.now
	h.q, h.recent, h.fitted = 0, 0, h.now
}

func (h *hotterStore) reserve(weighted bool) {
	if len(h.slots) == cap(h.slots) {
		// Grow geometrically, allowing one extra slot for the incoming key.
		size := max(16, len(h.slots)*2)
		if !weighted && uint64(len(h.slots)) > uint64(h.capacity) {
			// Buffered bursts may briefly exceed the limit. Avoid doubling a full cache.
			size = min(size, len(h.slots)+int(maxWriteBufferSize)+2)
		}
		if limit := uint64(h.capacity) + 1; !weighted && uint64(len(h.slots)) < limit && uint64(size) > limit {
			size = int(limit)
		}
		next := make([]hotterSlot, len(h.slots), size)
		copy(next, h.slots)
		h.slots = next
		for i := range h.slots {
			h.bind(&h.slots[i])
		}
	}
	// Size by observed entries, never by a potentially enormous weight
	// budget. The sketch is a hint and starts cold when it grows.
	limit := uint64(h.capacity)
	if weighted {
		limit = uint64(max(16, cap(h.slots)))
	}
	if h.active >= len(h.sketch)/8 && uint64(len(h.sketch)/8) < limit {
		count := min(limit, uint64(max(16, 2*(h.active+1))))
		h.sketch = make([]byte, count*8)
		h.resetSaturation()
	}
}

// A counter can fall below saturation only on decay or sketch growth.
func (h *hotterStore) resetSaturation() {
	for i := range h.slots[:h.active] {
		h.slots[i].flags &^= hotterSketchFull
	}
}

func (h *hotterPolicy[K]) record(key K, e *hotterSlot) uint8 {
	h.advance()
	if h.now-h.aged >= h.period {
		h.decay()
		h.resetSaturation()
	}
	// Keep modular age differences unambiguous across a 32-bit wrap.
	if h.now%(1<<31) == 0 {
		now := uint32(h.now)
		for i := range h.slots {
			if now-h.slots[i].last >= 1<<31 {
				h.slots[i].last = now - (1<<31 - 1)
			}
		}
	}
	if e != nil && e.flags&hotterSketchFull != 0 {
		return hotterMaxEstimate
	}
	f := h.observe(h.hasher.Hash(key))
	if e != nil && f == hotterMaxEstimate {
		e.flags |= hotterSketchFull
	}
	return f
}

// Otter delivers buffered hits under the maintenance lock. After 2C hits
// without a mapping change, record the first two per key and each 16th after.
func (h *hotterStore) sample(e *hotterSlot, read bool) bool {
	limit := 2 * uint64(h.capacity)
	if h.readRun >= limit {
		e.reads++
		if e.reads == 18 {
			e.reads = 2
		}
		return e.reads <= 2
	}
	if read {
		h.readRun++
		if h.readRun == limit {
			for i := range h.slots[:h.active] {
				h.slots[i].reads = 0
			}
		}
	}
	// Replacements interrupt the read run, but established keys can still
	// sample one hit in eight when there have been no insertions or removals.
	if h.now-h.changed >= limit && e.frequency >= hotterMaxEstimate {
		e.pending = (e.pending + 1) % 8
		return e.pending == 0
	}
	return true
}

func (h *hotterPolicy[K]) access(n node.Node, key K, read bool) {
	e := h.slot(n)
	if e == nil {
		// Reads can precede their insertion or outlive their removal.
		return
	}
	// Zero-weight entries live outside the sampled prefix. Their sketch
	// saturation is not tracked across decays.
	resident := e
	if n.PolicyWeight() == 0 {
		resident = nil
	} else if !h.sample(e, read) {
		return
	}
	f := h.record(key, resident)
	age := uint32(h.now) - e.last
	// Finish the interval in its starting class. A spaced hit promotes the next one.
	h.history[e.class()].finish(age, true)
	if age > max(1, uint32(h.window)/4) {
		e.flags |= hotterReused
	}
	h.recent++
	if e.frequency == 15 {
		h.saturated++
	}
	// Bursts update the sketch without inflating the resident count.
	if age > h.capacity/16 {
		e.frequency++
	}
	e.frequency = min(15, max(f, e.frequency))
	e.last = uint32(h.now)
}

func (p *policy[K]) addHotter(n node.Node) {
	if !n.IsAlive() {
		return
	}
	h := p.hotter
	w := n.Weight()

	h.reserve(p.isWeighted)
	f := h.record(p.keyOf(n), nil)
	h.readRun, h.changed = 0, h.now
	n.SetPolicyWeight(w)
	p.weightedSize += uint64(w)
	h.slots = append(h.slots, hotterSlot{ptr: node.PointerOf(n), last: uint32(h.now), frequency: f})
	h.bind(&h.slots[len(h.slots)-1])
	h.changeWeight(n, 0, w)
	if uint64(w) > p.maximum {
		p.evictNode(n)
	}
}

func (h *hotterStore) changeWeight(n node.Node, old, w uint32) {
	switch {
	case old == 0 && w != 0:
		e := h.slot(n)
		e.reads = 0
		h.swap(e, &h.slots[h.active])
		h.active++
	case old != 0 && w == 0:
		e := h.slot(n)
		e.flags &^= hotterSketchFull
		h.active--
		h.swap(e, &h.slots[h.active])
	}
}

func (h *hotterStore) replace(n, old node.Node) {
	h.readRun = 0
	e := h.slot(old)
	h.links(e.ptr).Prev = nil
	e.ptr = node.PointerOf(n)
	h.bind(e)
}

func (h *hotterStore) remove(n node.Node) bool {
	if h.slot(n) == nil {
		return false
	}
	h.readRun, h.changed = 0, h.now
	h.changeWeight(n, n.PolicyWeight(), 0)
	last := len(h.slots) - 1
	h.swap(h.slot(n), &h.slots[last])
	h.links(node.PointerOf(n)).Prev = nil
	h.slots[last] = hotterSlot{}
	h.slots = h.slots[:last]
	return true
}

// The outgoing FIFO entry loses ties. Sampling neighboring slots amortizes
// random accesses while leaving the number of score computations bounded.
func (h *hotterStore) victim(residents int, random func() uint32) (candidate, victim *hotterSlot) {
	window := min(h.window, residents)
	candidate = &h.slots[h.cursor%window]
	h.cursor = (h.cursor + 1) % window
	best := h.score(candidate, .5+2*h.guard)
	victim = candidate
	if best <= 0 || residents == window {
		return candidate, victim
	}
	for block := range 4 {
		j := window + int(uint64(random())*uint64(residents-window)>>32)
		for range min(4, 15-4*block) {
			e := &h.slots[j]
			if score := h.score(e, 0); score < best {
				best, victim = score, e
			}
			j++
			if j == residents {
				j = window
			}
		}
	}
	return candidate, victim
}

// pendingStart finds the prefix that would have fit before this batch of
// writes. The final admission must not compete with itself.
func (p *policy[K]) pendingStart() int {
	h := p.hotter
	if !p.isWeighted {
		return int(p.maximum)
	}
	i := h.active
	for size := p.weightedSize; size > p.maximum; {
		i--
		size -= uint64(h.kind.FromPointer(h.slots[i].ptr).PolicyWeight())
	}
	return i
}

func (p *policy[K]) evictHotter() {
	h := p.hotter
	for p.weightedSize > p.maximum {
		residents := p.pendingStart()
		// Removal fills the hole from the tail. Reverse the excess so a
		// batch admits keys in insertion order, one FIFO turn at a time.
		for i, j := residents, h.active-1; i < j; i, j = i+1, j-1 {
			h.swap(&h.slots[i], &h.slots[j])
		}
		for h.active > residents && p.weightedSize > p.maximum {
			candidate, victim := &h.slots[h.active-1], &h.slots[h.active-1]
			if residents > 0 {
				candidate, victim = h.victim(residents, p.rand)
			}
			n := h.kind.FromPointer(victim.ptr)
			if !p.evict(n) {
				// The cache observed a zero weight under the bucket lock.
				// Account it now to guarantee progress. A queued reweigh
				// reconciles any newer weight a writer publishes.
				w := n.PolicyWeight()
				n.SetPolicyWeight(0)
				p.weightedSize -= uint64(w)
				h.changeWeight(n, w, 0)
				continue
			}
			if age := uint32(h.now) - victim.last; age != 0 {
				h.history[victim.class()].finish(age, false)
			}
			h.swap(candidate, victim)
			p.makeDead(n)
		}
	}
	if p.isWeighted {
		// A byte or cost limit is not a request count. Use the observed
		// number of evictable entries to set the next pass's time scale.
		h.configure(uint64(h.active))
	}
}

// Build the ranking when iteration starts, after maintenance has drained
// the buffers under evictionMutex. Sorting a copy preserves FIFO order.
func (h *hotterStore) order(hottest bool) iter.Seq[node.Node] {
	return func(yield func(node.Node) bool) {
		type ranked struct {
			ptr   unsafe.Pointer
			score float64
		}
		entries := make([]ranked, len(h.slots))
		for i := range h.slots {
			e := &h.slots[i]
			var d float64
			if i < h.window {
				d = .5 + 2*h.guard
			}
			score := h.score(e, d)
			if i >= h.active {
				score = math.Inf(1)
			}
			entries[i] = ranked{e.ptr, score}
		}
		slices.SortStableFunc(entries, func(a, b ranked) int { return cmp.Compare(a.score, b.score) })
		if hottest {
			slices.Reverse(entries)
		}
		for _, e := range entries {
			if !yield(h.kind.FromPointer(e.ptr)) {
				return
			}
		}
	}
}
