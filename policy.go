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
	"cmp"
	"iter"
	"math"
	"unsafe"

	"github.com/maypok86/otter/v2/internal/deque"
	"github.com/maypok86/otter/v2/internal/generated/node"
	"github.com/maypok86/otter/v2/internal/xiter"
	"github.com/maypok86/otter/v2/internal/xruntime"
)

const (
	// The initial percent of the maximum weighted capacity dedicated to the main space.
	percentMain = 0.99
	// percentMainProtected is the percent of the maximum weighted capacity dedicated to the main's protected space.
	percentMainProtected = 0.80
	// admitHashdosThreshold is the minimum popularity for allowing randomized admission.
	admitHashdosThreshold = 6
	// The maximum number of entries that can be transferred between queues.
	queueTransferThreshold = 1_000
)

// accessKind is how the eviction policy observes a write to a key that is already in the cache.
type accessKind uint8

const (
	// accessHit is an update of a live entry: a use of the key and a hit in the climber's sample.
	accessHit accessKind = iota
	// accessReload is a write over an expired entry that has not been removed yet. The caller
	// missed, so the climber's sample takes the miss that an insertion would have recorded, while
	// the sketch still observes the use of the key.
	accessReload
	// accessQuiet is the completion of a refresh, whose request was counted by the read that
	// started it: the entry is only reordered.
	accessQuiet
)

type policy[K comparable] struct {
	sketch                    *sketch[K]
	window                    *deque.Linked
	probation                 *deque.Linked
	protected                 *deque.Linked
	maximum                   uint64
	weightedSize              uint64
	windowMaximum             uint64
	windowWeightedSize        uint64
	mainProtectedMaximum      uint64
	mainProtectedWeightedSize uint64
	climber                   windowClimber
	isWeighted                bool
	rand                      func() uint32
	// evict asks the cache to remove a node chosen for eviction, and reports whether the node
	// leaves the policy. The cache keeps a node whose weight a writer has set to zero in place
	// since the policy accounted it: a zero-weight entry is never evicted for size.
	evict func(n node.Node) bool
	// keyOffset is the offset of the key in a node: the policy reads keys for the sketch
	// without depending on the value type.
	keyOffset uintptr
}

// newPolicy returns a policy that evicts through evict. A positive expectedSize sizes the
// frequency sketch up front.
func newPolicy[K comparable](
	kind *node.Kind,
	isWeighted bool,
	expectedSize uint64,
	keyOffset uintptr,
	evict func(n node.Node) bool,
) *policy[K] {
	p := &policy[K]{
		sketch:     newSketch[K](),
		window:     deque.NewLinked(kind),
		probation:  deque.NewLinked(kind),
		protected:  deque.NewLinked(kind),
		climber:    newWindowClimber(),
		isWeighted: isWeighted,
		rand:       xruntime.Fastrand,
		evict:      evict,
		keyOffset:  keyOffset,
	}
	if expectedSize > 0 {
		p.sketch.ensureCapacity(expectedSize)
	}
	return p
}

func (p *policy[K]) keyOf(n node.Node) K {
	return *(*K)(unsafe.Add(node.PointerOf(n), p.keyOffset))
}

// access updates the eviction policy based on node accesses.
func (p *policy[K]) access(n node.Node) {
	p.accessAs(n, accessHit)
}

// accessAs observes an access of the given kind: a quiet one only reorders n, and only a hit
// counts in the climber's sample.
func (p *policy[K]) accessAs(n node.Node, kind accessKind) {
	if kind == accessQuiet {
		p.reorderNode(n)
		return
	}
	if !n.IsAlive() {
		// a stale access to an entry that has already left the cache
		return
	}
	p.sketch.increment(p.keyOf(n))
	// the region that earned the hit, before the access promotes a probation entry
	inWindow := n.InWindow()
	inProbation := !inWindow && n.InMainProbation()
	p.reorderNode(n)
	if kind == accessHit && n.PolicyWeight() != 0 {
		// A zero-weight entry earns hits without occupying capacity, so it must not steer the
		// split between the regions; the sketch still observes the key.
		p.climber.recordHit(inWindow, inProbation)
	}
}

// reorderNode moves n as an access does, without counting one in the sketch or the climber's
// sample.
func (p *policy[K]) reorderNode(n node.Node) {
	switch {
	case n.InWindow():
		reorder(p.window, n)
	case n.InMainProbation():
		p.reorderProbation(n)
	case n.InMainProtected():
		reorder(p.protected, n)
	}
}

// accessWritten observes a write to n, whose weight is accounted and within the maximum: an
// entry heavier than the window stays at its front, any other entry is accessed.
func (p *policy[K]) accessWritten(n node.Node, kind accessKind) {
	if n.InWindow() && uint64(n.PolicyWeight()) > p.windowMaximum {
		p.window.MoveToFront(n)
		return
	}
	p.accessAs(n, kind)
}

// add adds node to the eviction policy.
//
// A node's weight is accounted in the weighted sizes if and only if the node is linked into
// one of the queues, so that removing it subtracts exactly what was added.
func (p *policy[K]) add(n node.Node) {
	// the current weight, which a writer may have changed in place since the insertion
	nodeWeight := uint64(n.Weight())
	// An out-of-order write: the node was replaced or removed before its insertion was
	// replayed. The task that replaced or removed it accounts for it.
	isAlive := n.IsAlive()

	if isAlive {
		// a new node is in the window
		n.SetPolicyWeight(uint32(nodeWeight))
		p.adjustAccounted(n, 0, nodeWeight)
		if nodeWeight > p.windowMaximum {
			p.window.PushFront(n)
		} else {
			p.window.PushBack(n)
		}
		p.ensureSketchCapacity()
	}

	p.sketch.increment(p.keyOf(n))
	p.climber.recordMiss()
	if isAlive && nodeWeight > p.maximum {
		// Linked first: the eviction is declined if a writer has set the weight to zero in place
		// since it was read above, and the entry must then stay in the policy.
		p.evictNode(n)
	}
}

// A weighted cache can fill entirely through updates, without another insertion.
// Size the sketch by the number of linked entries, not their combined weight.
func (p *policy[K]) ensureSketchCapacity() {
	if p.weightedSize < p.maximum>>1 {
		return
	}
	capacity := p.maximum
	if p.isWeighted {
		//nolint:gosec // queue lengths are non-negative
		capacity = uint64(p.window.Len()) + uint64(p.probation.Len()) + uint64(p.protected.Len())
	}
	p.sketch.ensureCapacity(capacity)
}

func (p *policy[K]) update(n, old node.Node, kind accessKind) {
	if !n.IsAlive() {
		if kind == accessReload {
			p.climber.recordMiss()
		}
		// n was replaced or removed before this update was replayed. The task that replaced or
		// removed it accounts for n, so only old, which n replaced, leaves the policy. Linking n
		// here would leave a node that is no longer in the map in a queue.
		p.makeDead(old)
		return
	}
	if !p.contains(old) {
		// The replaced node is not in the policy: its insertion was replayed after it had already
		// been replaced (add skips linking non-alive nodes), or it was evicted before this update
		// was replayed. There is nothing to swap n into, so track it as a new entry. Otherwise n
		// would stay in the map and in weightedSize while being unreachable for eviction.
		// add records the miss of a reload
		p.makeDead(old)
		p.add(n)
		return
	}
	if kind == accessReload {
		p.climber.recordMiss()
	}

	nodeWeight := uint64(n.Weight())
	p.updateNode(n, old)
	n.SetPolicyWeight(uint32(nodeWeight))
	p.adjustAccounted(n, 0, nodeWeight)
	if p.isWeighted {
		p.ensureSketchCapacity()
	}
	if nodeWeight > p.maximum {
		p.evictNode(n)
		return
	}
	p.accessWritten(n, kind)
}

// updateNode puts n in the place of old, which must be linked, and stops accounting old.
func (p *policy[K]) updateNode(n, old node.Node) {
	oldWeight := uint64(old.PolicyWeight())
	n.SetQueueType(old.GetQueueType())

	switch {
	case n.InWindow():
		p.window.UpdateNode(n, old)
	case n.InMainProbation():
		p.probation.UpdateNode(n, old)
	default:
		p.protected.UpdateNode(n, old)
	}
	// n is in old's queue now
	p.adjustAccounted(n, oldWeight, 0)
	old.Die()
}

// reweigh brings the weight accounted for n in line with the weight a writer set in place.
// Replaying it any number of times, in any order relative to n's other tasks, converges to
// n's current weight.
func (p *policy[K]) reweigh(n node.Node) {
	// Not linked: its insertion has not been replayed yet (add takes the current weight), or it
	// has already left the policy. There is nothing to adjust.
	if !p.contains(n) {
		return
	}

	oldWeight := uint64(n.PolicyWeight())
	newWeight := uint64(n.Weight())
	if oldWeight == newWeight {
		return
	}
	n.SetPolicyWeight(uint32(newWeight))
	p.adjustAccounted(n, oldWeight, newWeight)
	p.ensureSketchCapacity()

	switch {
	case newWeight > p.maximum:
		p.evictNode(n)
	case n.InWindow() && newWeight > p.windowMaximum:
		p.window.MoveToFront(n)
	}
}

// contains reports whether n is present in the queue its type points to.
func (p *policy[K]) contains(n node.Node) bool {
	switch {
	case n.InWindow():
		return p.window.Contains(n)
	case n.InMainProbation():
		return p.probation.Contains(n)
	default:
		return p.protected.Contains(n)
	}
}

// evictNode evicts n for size: the cache removes it, unless it keeps it (see evict), and n is
// then unlinked. A kept node stays linked, and its reweigh task brings its accounted weight to
// zero.
func (p *policy[K]) evictNode(n node.Node) {
	if p.evict(n) {
		p.makeDead(n)
	}
}

// makeDead removes n from its queue and from the weighted sizes if it is linked (its add or
// update may not have been replayed yet, in which case it was never accounted) and marks it dead.
func (p *policy[K]) makeDead(n node.Node) {
	if n.IsDead() {
		return
	}
	if p.contains(n) {
		switch {
		case n.InWindow():
			p.window.Delete(n)
		case n.InMainProbation():
			p.probation.Delete(n)
		default:
			p.protected.Delete(n)
		}
		p.adjustAccounted(n, uint64(n.PolicyWeight()), 0)
	}
	n.Die()
}

// adjustAccounted replaces oldWeight with newWeight in the weighted size of the policy and
// of the queue n's type points to. It is the only place that changes these sizes when a node
// is linked, unlinked or reweighed; moves between queues adjust them where they happen.
func (p *policy[K]) adjustAccounted(n node.Node, oldWeight, newWeight uint64) {
	p.weightedSize = p.weightedSize - oldWeight + newWeight
	switch {
	case n.InWindow():
		p.windowWeightedSize = p.windowWeightedSize - oldWeight + newWeight
	case n.InMainProtected():
		p.mainProtectedWeightedSize = p.mainProtectedWeightedSize - oldWeight + newWeight
	}
}

func (p *policy[K]) setMaximumSize(maximum uint64) {
	if maximum == p.maximum {
		return
	}

	window := maximum - uint64(percentMain*float64(maximum))
	mainProtected := uint64(percentMainProtected * float64(maximum-window))

	p.maximum = maximum
	p.windowMaximum = window
	p.mainProtectedMaximum = mainProtected

	// The hill climber starts over: the quota it has not moved yet and the hit rate of its last
	// sample were measured for the previous maximum.
	p.climber.resized(climberMaximum(maximum))

	// The sketch never shrinks, but its sample follows the new maximum.
	if p.sketch != nil && !p.isWeighted && p.weightedSize >= (maximum>>1) {
		// Lazily initialize when close to the maximum size
		p.sketch.ensureCapacity(maximum)
	}
}

// Promote the node from probation to protected on access.
func (p *policy[K]) reorderProbation(n node.Node) {
	nodeWeight := uint64(n.PolicyWeight())

	if p.probation.NotContains(n) {
		// Ignore stale accesses for an entry that is no longer present
		return
	} else if nodeWeight > p.mainProtectedMaximum {
		reorder(p.probation, n)
		return
	}

	// If the protected space exceeds its maximum, the LRU items are demoted to the probation space.
	// This is deferred to the adaption phase at the end of the maintenance cycle.
	p.mainProtectedWeightedSize += nodeWeight
	p.probation.Delete(n)
	p.protected.PushBack(n)
	n.MakeMainProtected()
}

func (p *policy[K]) evictNodes() {
	candidate := p.evictFromWindow()
	p.evictFromMain(candidate)
}

func (p *policy[K]) evictFromWindow() node.Node {
	var first node.Node
	n := p.window.Head()
	for p.windowWeightedSize > p.windowMaximum {
		// The pending operations will adjust the size to reflect the correct weight
		if n == nil {
			break
		}

		next := n.Next()
		nodeWeight := uint64(n.PolicyWeight())
		if nodeWeight != 0 {
			n.MakeMainProbation()
			p.window.Delete(n)
			p.probation.PushBack(n)
			if first == nil {
				first = n
			}

			p.windowWeightedSize -= nodeWeight
		}
		n = next
	}
	return first
}

func (p *policy[K]) evictFromMain(candidate node.Node) {
	victimQueue := node.InMainProbationQueue
	candidateQueue := node.InMainProbationQueue
	victim := p.probation.Head()
	for p.weightedSize > p.maximum {
		// Search the admission window for additional candidates
		if candidate == nil && candidateQueue == node.InMainProbationQueue {
			candidate = p.window.Head()
			candidateQueue = node.InWindowQueue
		}

		// Try evicting from the protected and window queues
		if candidate == nil && victim == nil {
			if victimQueue == node.InMainProbationQueue {
				victim = p.protected.Head()
				victimQueue = node.InMainProtectedQueue
				continue
			} else if victimQueue == node.InMainProtectedQueue {
				victim = p.window.Head()
				victimQueue = node.InWindowQueue
				continue
			}

			// The pending operations will adjust the size to reflect the correct weight
			break
		}

		// Skip over entries with zero weight
		if victim != nil && victim.PolicyWeight() == 0 {
			victim = victim.Next()
			continue
		} else if candidate != nil && candidate.PolicyWeight() == 0 {
			candidate = candidate.Next()
			continue
		}

		// Evict immediately if only one of the entries is present
		if victim == nil {
			previous := candidate.Next()
			evict := candidate
			candidate = previous
			p.evictNode(evict)
			continue
		} else if candidate == nil {
			evict := victim
			victim = victim.Next()
			p.evictNode(evict)
			continue
		}

		// Evict immediately if both selected the same entry
		if candidate == victim {
			victim = victim.Next()
			p.evictNode(candidate)
			candidate = nil
			continue
		}

		// Evict immediately if an entry was deleted
		if !victim.IsAlive() {
			evict := victim
			victim = victim.Next()
			p.evictNode(evict)
			continue
		} else if !candidate.IsAlive() {
			evict := candidate
			candidate = candidate.Next()
			p.evictNode(evict)
			continue
		}

		// Evict immediately if the candidate's weight exceeds the maximum
		if uint64(candidate.PolicyWeight()) > p.maximum {
			evict := candidate
			candidate = candidate.Next()
			p.evictNode(evict)
			continue
		}

		// Evict the entry with the lowest frequency
		if p.admit(p.keyOf(candidate), p.keyOf(victim)) {
			evict := victim
			victim = victim.Next()
			p.evictNode(evict)
			candidate = candidate.Next()
		} else {
			evict := candidate
			candidate = candidate.Next()
			p.evictNode(evict)
		}
	}
}

// hottest returns the nodes from the most to the least likely to be retained: the protected queue
// from its most recently used end, then the probation and window queues merged by descending
// frequency.
func (p *policy[K]) hottest() iter.Seq[node.Node] {
	return xiter.Concat(
		p.protected.Backward(),
		xiter.MergeFunc(p.probation.Backward(), p.window.Backward(), func(a, b node.Node) int {
			return -p.compareFrequency(a, b)
		}),
	)
}

// coldest returns the nodes from the least to the most likely to be retained: the window and
// probation queues merged by ascending frequency, then the protected queue from its least
// recently used end.
func (p *policy[K]) coldest() iter.Seq[node.Node] {
	return xiter.Concat(
		xiter.MergeFunc(p.window.All(), p.probation.All(), p.compareFrequency),
		p.protected.All(),
	)
}

// compareFrequency orders nodes by ascending frequency. MergeFunc yields the lesser head first,
// and the first sequence on equal frequencies.
func (p *policy[K]) compareFrequency(a, b node.Node) int {
	return cmp.Compare(p.sketch.frequency(p.keyOf(a)), p.sketch.frequency(p.keyOf(b)))
}

func (p *policy[K]) admit(candidateKey, victimKey K) bool {
	victimFreq := p.sketch.frequency(victimKey)
	candidateFreq := p.sketch.frequency(candidateKey)
	if candidateFreq > victimFreq {
		return true
	}
	if candidateFreq >= admitHashdosThreshold {
		// The maximum frequency is 15 and halved to 7 after a reset to age the history. An attack
		// exploits that a hot candidate is rejected in favor of a hot victim. The threshold of a warm
		// candidate reduces the number of random acceptances to minimize the impact on the hit rate.
		return (p.rand() & 127) == 0
	}
	return false
}

func (p *policy[K]) climb() {
	maximum := climberMaximum(p.maximum)
	sampleSize := int64(min(p.sketch.sampleSize, math.MaxInt64))
	switch {
	case p.sketch.isNotInitialized():
		p.climber.resetSample()
	case p.weightedSize >= p.maximum>>1:
		//nolint:gosec // the window and the protected region are within the maximum
		p.climber.determineAdjustment(maximum, int64(p.windowMaximum), int64(p.mainProtectedMaximum), sampleSize)
	default:
		// An InitialCapacity hint creates the sketch at construction, and a cache can also empty
		// after it filled. Below half of the maximum, the size at which the sketch is created
		// otherwise, the cache is not evicting, so the hit rate says nothing about the split
		// between the window and the main space: the sample is discarded, and the next one is
		// compared with the hit rate from before the gap.
		p.climber.discardSample(maximum, sampleSize)
	}

	p.demoteFromMainProtected()
	amount := p.climber.adjustment
	if amount == 0 {
		return
	}
	if amount > 0 {
		p.increaseWindow()
	} else {
		p.decreaseWindow()
	}
}

// climberMaximum returns the maximum in the climber's signed arithmetic.
func climberMaximum(maximum uint64) int64 {
	//nolint:gosec // bounded by maxClimberMaximum
	return int64(min(maximum, maxClimberMaximum))
}

func (p *policy[K]) demoteFromMainProtected() {
	mainProtectedMaximum := p.mainProtectedMaximum
	mainProtectedWeightedSize := p.mainProtectedWeightedSize
	if mainProtectedWeightedSize <= mainProtectedMaximum {
		return
	}

	for i := 0; i < queueTransferThreshold; i++ {
		if mainProtectedWeightedSize <= mainProtectedMaximum {
			break
		}

		demoted := p.protected.PopFront()
		if demoted == nil {
			break
		}
		demoted.MakeMainProbation()
		p.probation.PushBack(demoted)
		mainProtectedWeightedSize -= uint64(demoted.PolicyWeight())
	}

	p.mainProtectedWeightedSize = mainProtectedWeightedSize
}

func (p *policy[K]) increaseWindow() {
	if p.mainProtectedMaximum == 0 {
		return
	}

	quota := p.climber.adjustment
	if p.mainProtectedMaximum < uint64(quota) {
		quota = int64(p.mainProtectedMaximum)
	}
	p.mainProtectedMaximum -= uint64(quota)
	p.windowMaximum += uint64(quota)
	p.demoteFromMainProtected()

	for i := 0; i < queueTransferThreshold; i++ {
		candidate := p.probation.Head()
		probation := true
		if candidate == nil || quota < int64(candidate.PolicyWeight()) {
			candidate = p.protected.Head()
			probation = false
		}
		if candidate == nil {
			break
		}

		weight := uint64(candidate.PolicyWeight())
		if quota < int64(weight) {
			break
		}

		quota -= int64(weight)
		if probation {
			p.probation.Delete(candidate)
		} else {
			p.mainProtectedWeightedSize -= weight
			p.protected.Delete(candidate)
		}
		p.windowWeightedSize += weight
		p.window.PushBack(candidate)
		candidate.MakeWindow()
	}

	p.mainProtectedMaximum += uint64(quota)
	p.windowMaximum -= uint64(quota)
	p.climber.carryOver(quota)
}

func (p *policy[K]) decreaseWindow() {
	if p.windowMaximum <= 1 {
		return
	}

	quota := -p.climber.adjustment
	windowMaximum := p.windowMaximum - 1
	if windowMaximum < uint64(quota) {
		quota = int64(windowMaximum)
	}
	p.mainProtectedMaximum += uint64(quota)
	p.windowMaximum -= uint64(quota)

	// A zero-weight entry frees no window capacity. Moving it to probation would
	// let a later update promote it without facing admission.
	candidate := p.window.Head()
	for remaining := queueTransferThreshold; candidate != nil && remaining > 0 && quota > 0; {
		next := candidate.Next()
		weight := int64(candidate.PolicyWeight())
		if weight == 0 {
			candidate = next
			continue
		}
		if quota < weight {
			break
		}

		quota -= weight
		p.windowWeightedSize -= uint64(weight)
		p.window.Delete(candidate)
		p.probation.PushBack(candidate)
		candidate.MakeMainProbation()
		candidate = next
		remaining--
	}

	p.mainProtectedMaximum -= uint64(quota)
	p.windowMaximum += uint64(quota)
	p.climber.carryOver(-quota)
}

func reorder(d *deque.Linked, n node.Node) {
	if d.Contains(n) {
		d.MoveToBack(n)
	}
}
