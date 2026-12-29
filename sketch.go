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
	"math"
	"math/bits"
	"sync/atomic"

	"github.com/maypok86/otter/v2/internal/xmath"
	"github.com/maypok86/otter/v2/internal/xruntime"
)

const (
	resetMask = 0x7777777777777777
	oneMask   = 0x1111111111111111
	// minSketchSize is the smallest table, which keeps a small cache's sample long enough for the
	// climber to measure.
	minSketchSize = 256
	// maxSketchSize bounds the table.
	maxSketchSize = math.MaxInt32 >> 1
)

// sketch is a probabilistic multiset for estimating the popularity of an element within a time window. The
// maximum frequency of an element is limited to 15 (4-bits) and an aging process periodically
// halves the popularity of all elements.
type sketch[K comparable] struct {
	table         []uint64
	sampleSize    uint64
	blockShift    int
	size          uint64
	hasher        xruntime.Hasher[K]
	isInitialized atomic.Bool
}

func newSketch[K comparable]() *sketch[K] {
	return &sketch[K]{
		hasher: xruntime.NewHasher[K](),
	}
}

func (s *sketch[K]) ensureCapacity(maximumSize uint64) {
	maximum := max(min(maximumSize, maxSketchSize), minSketchSize)
	sample := min(10*maximum, math.MaxInt32)
	if uint64(len(s.table)) >= maximum {
		// The table never shrinks, but the sample follows the maximum, so that the counters age at
		// the pace of the current one (reset tolerates the counters left by the previous pace).
		if sample != s.sampleSize {
			s.sampleSize = sample
			s.size = min(s.size, sample-1)
		}
		return
	}

	if !s.isInitialized.Load() {
		s.isInitialized.Store(true)
	}

	s.table = make([]uint64, xmath.RoundUpPowerOf264(maximum))
	s.sampleSize = sample
	// The low bits also drive rehash. Sharing them within a block makes keys
	// collide in several rows at once, especially in large sketches.
	s.blockShift = bits.LeadingZeros64((uint64(len(s.table)) >> 3) - 1)
	s.size = 0
	s.hasher = xruntime.NewHasher[K]()
}

func (s *sketch[K]) isNotInitialized() bool {
	return !s.isInitialized.Load()
}

func (s *sketch[K]) frequency(k K) uint64 {
	if s.isNotInitialized() {
		return 0
	}

	blockHash := s.hash(k)
	h := rehash(blockHash)
	block := (blockHash >> s.blockShift) << 3
	// As in increment, each byte selects a word and a counter in one pair.
	t := (*[8]uint64)(s.table[block:])
	return min(
		counterAt(t[h&1], h),
		counterAt(t[2+(h>>8&1)], h>>8),
		counterAt(t[4+(h>>16&1)], h>>16),
		counterAt(t[6+(h>>24&1)], h>>24),
	)
}

func counterAt(word, h uint64) uint64 {
	return (word >> (((h >> 1) & 15) << 2)) & 15
}

func (s *sketch[K]) increment(k K) {
	if s.isNotInitialized() {
		return
	}

	blockHash := s.hash(k)
	counterHash := rehash(blockHash)
	block := (blockHash >> s.blockShift) << 3

	// Loop unrolling improves throughput by 10m ops/s
	h0 := counterHash
	h1 := counterHash >> 8
	h2 := counterHash >> 16
	h3 := counterHash >> 24

	index0 := (h0 >> 1) & 15
	index1 := (h1 >> 1) & 15
	index2 := (h2 >> 1) & 15
	index3 := (h3 >> 1) & 15

	slot0 := block + (h0 & 1)
	slot1 := block + (h1 & 1) + 2
	slot2 := block + (h2 & 1) + 4
	slot3 := block + (h3 & 1) + 6

	added := s.incrementAt(slot0, index0)
	added = s.incrementAt(slot1, index1) || added
	added = s.incrementAt(slot2, index2) || added
	added = s.incrementAt(slot3, index3) || added

	if added {
		s.size++
		if s.size == s.sampleSize {
			s.reset()
		}
	}
}

func (s *sketch[K]) incrementAt(i, j uint64) bool {
	offset := j << 2
	mask := uint64(0xf) << offset
	if (s.table[i] & mask) != mask {
		s.table[i] += uint64(1) << offset
		return true
	}
	return false
}

func (s *sketch[K]) reset() {
	count := 0
	for i := 0; i < len(s.table); i++ {
		count += bits.OnesCount64(s.table[i] & oneMask)
		s.table[i] = (s.table[i] >> 1) & resetMask
	}
	// A sample cut by a lower maximum leaves counters filled at the old pace, which can hold more
	// odd counters than four times the cut size: the subtraction is clamped, or it would wrap and
	// stop the aging for good.
	s.size = (s.size - min(s.size, uint64(count)>>2)) >> 1
}

func (s *sketch[K]) hash(k K) uint64 {
	return spread(s.hasher.Hash(k))
}

func spread(h uint64) uint64 {
	h ^= h >> 17
	h *= 0xed5ad4bb
	h ^= h >> 11
	h *= 0xac4c1b51
	h ^= h >> 15
	return h
}

func rehash(h uint64) uint64 {
	h *= 0x31848bab
	h ^= h >> 14
	return h
}
