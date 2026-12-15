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

import "math/bits"

// Adapted from github.com/AlexeyKupershtokh/hotter (Apache-2.0). The model
// runs on Otter's maintenance clock. All ages are measured in observed events.
const hotterBins = 128

type hotterHistory struct {
	ends, hits, partial, value [hotterBins]float64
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
func (h *hotterHistory) finish(age uint32, hit bool) {
	b := hotterBin(age)
	h.ends[b]++
	h.partial[b] += float64(uint64(age) - hotterLower(b) + 1)
	if hit {
		h.hits[b]++
	}
}

// At each starting age we want the best hits/time ratio over all forward
// horizons. A lower slope followed by a higher one cannot be the best stopping
// point. Merge those intervals right to left, pushing and popping each at most once.
func (h *hotterHistory) fit() {
	type block struct{ hits, time float64 }
	var stack [hotterBins]block
	top := 0
	longer := 0.0
	for i := hotterBins - 1; i > 0; i-- {
		width := float64(hotterLower(i+1) - hotterLower(i))
		// One additional bin of waiting regularizes sparse observations.
		b := block{h.hits[i], (longer+1)*width + h.partial[i]}
		longer += h.ends[i]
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
		h.value[i] = b.hits / b.time
	}
}

// Protect residents when returns cluster at similar long intervals. Relax
// protection when most hits already come from saturated resident counters.
func (h *hotterHistory) adapt(window, capacity uint32, saturated float64) (guard, boost float64) {
	var mass, pairs, total float64
	start, end := hotterBin(window), hotterBin(capacity/4)
	for i, n := range h.hits {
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
	for i := range h.value {
		h.value[i] *= 1 - guard
	}
	return guard, boost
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

// Four two-bit counters share a byte. Increment only the minimum counters,
// so collisions do not reinforce the evidence for unrelated keys.
func (m *hotterModel) observe(hash uint64) uint8 {
	m.now++
	if elapsed := m.now - m.fitted; elapsed >= m.refresh {
		m.history.fit()
		m.saturated *= .875
		m.guard, m.boost = m.history.adapt(uint32(m.window), m.capacity, m.saturated)
		m.q = (7*m.q + float64(m.recent)/float64(elapsed)) / 8
		m.fitted, m.recent = m.now, 0
	}
	if m.now-m.aged >= m.period {
		m.aged = m.now
		for i, v := range m.sketch {
			m.sketch[i] = (v >> 1) & 0x55
		}
	}
	var pos [4]uint64
	low := byte(3)
	for i := range pos {
		j, _ := bits.Mul64(hash, uint64(len(m.sketch))*4)
		pos[i] = j
		low = min(low, (m.sketch[j>>2]>>((j&3)*2))&3)
		hash *= 0x9e3779b97f4a7c15
	}
	if low < 3 {
		for _, j := range pos {
			b := &m.sketch[j>>2]
			shift := (j & 3) * 2
			if (*b>>shift)&3 == low {
				*b += 1 << shift
			}
		}
		low++
	}
	return 2*low - 1
}

func (m *hotterModel) score(e *hotterSlot, penalty float64) float64 {
	a := uint32(m.now) - e.last + 1
	return m.history.value[hotterBin(a)] + (float64(e.frequency)-penalty)/(float64(m.period)+(m.q+m.boost)*float64(a))
}
