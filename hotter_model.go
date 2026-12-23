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
	"encoding/binary"
	"math/bits"
)

// Adapted from github.com/AlexeyKupershtokh/hotter (Apache-2.0). The model
// runs on Otter's maintenance clock. All ages are measured in observed events.
const (
	hotterBins        = 128
	hotterMaxEstimate = 2*3 - 1 // Two-bit counters map to estimates of 1, 3 and 5.
)

// Both return curves together occupy 4 KiB. Fit their slopes in float64.
type hotterHistory [2]hotterCurve

type hotterCurve struct {
	ends, hits, partial, value [hotterBins]float32
}

func hotterBin(age uint32) int {
	if age < 4 {
		return int(age)
	}
	shift := bits.Len32(age) - 3
	return 4*shift + int(age>>shift)
}

// The bin containing the largest uint32 age ends at 2^32, even on 32-bit hosts.
func hotterLower(b int) uint64 {
	if b < 4 {
		return uint64(b)
	}
	return uint64(4+b%4) << (b/4 - 1)
}

// Record a completed wait in constant time. An eviction contributes time but
// no hit. A later fit accounts for the full bins to the left of the endpoint.
func (h *hotterCurve) finish(age uint32, hit bool) {
	b := hotterBin(age)
	h.ends[b]++
	h.partial[b] += float32(uint64(age) - hotterLower(b) + 1)
	if hit {
		h.hits[b]++
	}
}

// At each starting age we want the best hits/time ratio over all forward
// horizons. A lower slope followed by a higher one cannot be the best stopping
// point. Merge those intervals right to left, pushing and popping each at most once.
func (h *hotterCurve) fit() int {
	type block struct{ hits, time float64 }
	var stack [hotterBins]block
	top := 0
	longer := 0.0
	// An empty trailing bin cannot merge with a positive slope to its left.
	end := hotterBins
	for end > 1 && h.ends[end-1] == 0 && h.hits[end-1] == 0 && h.partial[end-1] == 0 {
		end--
	}
	clear(h.value[end:])
	for i := end - 1; i > 0; i-- {
		width := float64(hotterLower(i+1) - hotterLower(i))
		// One additional bin of waiting regularizes sparse observations.
		b := block{float64(h.hits[i]), (longer+1)*width + float64(h.partial[i])}
		longer += float64(h.ends[i])
		h.hits[i] *= .875
		h.ends[i] *= .875
		h.partial[i] *= .875
		for top > 0 && b.hits*stack[top-1].time <= stack[top-1].hits*b.time {
			top--
			b.hits += stack[top].hits
			b.time += stack[top].time
		}
		stack[top] = b
		top++
		h.value[i] = float32(b.hits / b.time)
	}
	return end
}

// Protect residents when returns cluster at similar long intervals. Relax
// protection when most hits already come from saturated resident counters.
func (h *hotterHistory) adapt(window, capacity uint32, saturated float64, warm bool) (guard, boost float64) {
	limit := max(h[0].fit(), h[1].fit())
	var mass, pairs, total float64
	start, end := hotterBin(window), hotterBin(capacity/4)
	for i := range limit {
		n := float64(h[0].hits[i]) + float64(h[1].hits[i])
		total += n
		if i > start {
			mass += n
			if i > end {
				pairs += n * n
			}
		}
	}
	s := min(1, pairs/max(1, mass*mass))
	x := min(1, saturated/max(1, total))
	t := 1 - s
	for range 5 {
		t *= t
	}
	g := (1 - t) * (1 - x)
	guard = g * g * g * g
	boost = 4 * (s*s*x + guard*(1-guard)*(1-s)*(1-s))
	if guard > .25 && h.repeatedBatch(capacity, total, warm) {
		return 0, 0
	}
	if scale := float32(1 - guard); scale != 1 {
		for i := range h {
			for j := range limit {
				h[i].value[j] *= scale
			}
		}
	}
	return guard, boost
}

// A second pass over a batch produces many first returns at similar ages.
// Recheck at each fit so recurring loops can recover resident protection.
func (h *hotterHistory) repeatedBatch(capacity uint32, total float64, warm bool) bool {
	lo, hi := hotterBin(capacity/4)+1, hotterBin(capacity)
	fraction := .25
	if warm {
		lo = hotterBin(capacity / 8)
		hi = hotterBin(uint32(min(uint64(capacity)*3/2, 1<<32-1)))
		fraction = 1.0 / 16
	} else if total <= max(8, float64(capacity)/16) {
		return false
	}
	var first, reused float64
	for i := lo; i <= hi; i++ {
		first += float64(h[0].hits[i])
		reused += float64(h[1].hits[i])
	}
	return first > float64(capacity)/32 && (first > total*.8 || first > total*fraction && first+reused > total*(63.0/64))
}

type hotterModel struct {
	history                    hotterHistory
	sketch                     []byte
	now                        uint64
	capacity                   uint32
	window                     int
	refresh, period            uint64
	fitted, aged               uint64
	recent                     uint64
	q, saturated, guard, boost float64
}

func (m *hotterModel) configure(capacity uint64) {
	// A weight budget can be much larger than the number of entries. The
	// histogram's final age already covers the full range of the slot clock.
	c := uint32(min(max(1, capacity), uint64(1<<32-1)))
	m.capacity = c
	m.window = max(1, int(c/100))
	m.refresh = max(128, uint64(c)/4)
	m.period = 8 * uint64(c)
}

func (m *hotterModel) advance() {
	m.now++
	if elapsed := m.now - m.fitted; elapsed >= m.refresh {
		m.saturated *= .875
		m.guard, m.boost = m.history.adapt(uint32(m.window), m.capacity, m.saturated, m.now > 3*uint64(m.capacity))
		m.q = (7*m.q + float64(m.recent)/float64(elapsed)) / 8
		m.fitted, m.recent = m.now, 0
	}
}

// The sketch grows in units of eight bytes. Halve 32 counters at a time.
func (m *hotterModel) decay() {
	m.aged = m.now
	for b := m.sketch; len(b) >= 8; b = b[8:] {
		v := binary.LittleEndian.Uint64(b)
		binary.LittleEndian.PutUint64(b, (v>>1)&0x5555555555555555)
	}
}

func hotterCounter(b []byte, j uint64) byte {
	return (b[j>>2] >> ((j & 3) * 2)) & 3
}

// Write the original minimum plus one so repeated probes are idempotent.
func setHotterCounter(b []byte, j uint64, v byte) {
	p := &b[j>>2]
	shift := (j & 3) * 2
	*p = (*p &^ (3 << shift)) | v<<shift
}

// Only the minimum counters increase, so collisions do not reinforce the
// evidence for unrelated keys.
func (m *hotterModel) observe(hash uint64) uint8 {
	const step = 0x9e3779b97f4a7c15
	b := m.sketch
	n := uint64(len(b)) * 4
	i0, _ := bits.Mul64(hash, n)
	i1, _ := bits.Mul64(hash*step, n)
	i2, _ := bits.Mul64(hash*step*step, n)
	i3, _ := bits.Mul64(hash*step*step*step, n)
	v0, v1, v2, v3 := hotterCounter(b, i0), hotterCounter(b, i1), hotterCounter(b, i2), hotterCounter(b, i3)
	low := min(v0, v1, v2, v3)
	if low == 3 {
		return hotterMaxEstimate
	}
	if v0 == low {
		setHotterCounter(b, i0, low+1)
	}
	if v1 == low {
		setHotterCounter(b, i1, low+1)
	}
	if v2 == low {
		setHotterCounter(b, i2, low+1)
	}
	if v3 == low {
		setHotterCounter(b, i3, low+1)
	}
	return 2*low + 1
}

func (m *hotterModel) score(e *hotterSlot, penalty float64) float64 {
	a := uint32(m.now) - e.last + 1
	return float64(m.history[e.class()].value[hotterBin(a)]) + (float64(e.frequency)-penalty)/(float64(m.period)+(m.q+m.boost)*float64(a))
}
