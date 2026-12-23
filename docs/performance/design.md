# Design

This page outlines key implementation details of Otter’s internals.

## Hash table

A core advantage of Otter lies in its optimized hash table implementation. Much of Otter’s performance stems from leveraging [xsync.Map](https://github.com/puzpuzpuz/xsync/blob/main/map.go), which provides superior efficiency for concurrent access patterns.

## Concurrency

The page replacement algorithms are kept eventually consistent with the map. An update to the map and recording of reads may not be immediately reflected in the policy's data structures.
These structures are guarded by a lock, and operations are [applied in batches](https://www.researchgate.net/publication/220966845_BP-Wrapper_A_System_Framework_Making_Any_Replacement_Algorithms_Almost_Lock_Contention_Free) to avoid lock contention.
The penalty of applying the batches is spread across goroutines, so that the amortized cost is slightly higher than performing just the `xsync.Map` operation.

### Event Tracking

Read/write operations are recorded in buffers, which drain:

- Immediately after writes
- When read buffers reach capacity
- Asynchronously to minimize latency (managed via a state machine)

Read buffers may reject entries when contended or full. While strict policy ordering isn’t guaranteed under concurrent access, single-threaded execution maintains observable consistency.

### State Management

Entries transition through three states:

- **Alive**: Present in both hash table and page replacement policy
- **Retired**: Deleted from hash table, pending policy deletion
- **Dead**: Absent from both structures

### Read buffer

Typical caches lock on each operation to safely reorder the entry in the access queue. An alternative is to store each reorder operation in a buffer and apply the changes in batches. This could be viewed as a write-ahead log for the page replacement policy. When the buffer is full an attempt is made to acquire the lock and perform the pending operations, but if it is already held then the goroutine can return immediately.

The read buffer is implemented as a striped ring buffer. The stripes are used to reduce contention and a stripe is selected by a hash of the goroutine's stack address. The ring buffer is a fixed size array, making it efficient and minimizes garbage collection overhead. The number of stripes can grow dynamically based on a contention detecting algorithm.

### Write buffer

Similar to the read buffer, this buffer is used to replay write events. The read buffer is allowed to be lossy, as those events are used for optimizing the hit rate of the eviction policy. Writes cannot be lost, so it must be implemented as an efficient bounded queue. Due to the priority of draining the write buffer whenever populated, it typically stays empty or very small.

The buffer is implemented as a growable circular array that resizes up to a maximum. When resizing a new array is allocated and produced into. The previous array includes a forwarding link for the consumer to traverse, which then allows the old array to be deallocated. By using this chunking mechanism the buffer has a small initial size, low cost for reading and writing, and creates minimal garbage. When the buffer is full and cannot be grown, producers continuously spin retrying and attempting to schedule the maintenance work, before yielding after a short duration. This allows the consumer goroutine to be prioritized and drain the buffer by replaying the writes on the eviction policy.

In scenarios where the writing goroutines cannot make progress then they attempt to provide assistance by performing the eviction work directly. This can resolve cases where the maintenance task is scheduled but not running. That might occur due to all the executor's goroutines being busy (perhaps writing into this cache), the write rate greatly exceeds the consuming rate, priority inversion, or if the executor silently discarded the maintenance task.

## Expiration (Time-based eviction)

Expiration is implemented in O(1) time complexity (using [Hierarchical Timing Wheel](https://dl.acm.org/doi/pdf/10.1145/41457.37504)).
The expiration policy uses hashing and cascading in a manner that amortizes the penalty of sorting to achieve a similar algorithmic cost.

The expiration updates are applied in a best effort fashion.
The reordering of expiration may be discarded by the read buffer if it is full or contended.

## Eviction (Size-based eviction)

Otter offers two [eviction policies](../user-guide/v2/features/eviction.md#choosing-an-eviction-policy). Both use the same hash table, maintenance buffers and expiration wheel. See the [hit ratio charts](hit-ratio.md) for a comparison.

### Adaptive W-TinyLFU

Otter defaults to [adaptive W-TinyLFU](https://doi.org/10.1145/3274808.3274816). The access queue is split into two spaces: an admission window that evicts to the main spaces if accepted by the TinyLFU policy. TinyLFU estimates the frequency of the window's victim and the main's victim, choosing to retain the entry with the highest historic usage. The frequency counts are stored in a 4-bit CountMinSketch, which requires 8 bytes per cache entry to be accurate. This configuration enables the cache to evict based on frequency and recency in O(1) time and with a small footprint.

#### Adaptivity

The size of the admission window and main space are dynamically determined based on the workload characteristics. A large window is favored if recency-biased and a smaller one by frequency-biased. Otter uses hill climbing to sample the hit rate, adjust, and configure itself to the optimal balance.

#### Fastpath

When the cache is below 50% of its maximum capacity the eviction policy is not yet fully enabled. The frequency sketch is not initialized to reduce the memory footprint, as the cache might be given an artificially high threshold. Access is not recorded, unless required by another feature, to avoid contention on the read buffer and replaying the accesses when draining.

#### HashDoS protection

Collisions in the frequency sketch can inflate the estimated popularity of an entry. To keep this from repeatedly blocking admission, W-TinyLFU gives a candidate that loses the frequency comparison a 1 in 128 chance of admission if its estimated frequency is at least six.

This admission rule applies only to W-TinyLFU. Both policies use Otter's randomly seeded hash table. Hotter also samples residents at random, but once it has selected a sample, the scores determine which entry leaves.

### Hotter

With `EvictionPolicy: otter.Hotter`, the policy estimates how many hits an entry could earn per unit of extra waiting time. It measures time in events processed by cache maintenance. A return ends a wait with a hit. Eviction ends it without a hit. Otter adapts the [M+ policy from Hotter](https://github.com/AlexeyKupershtokh/hotter/tree/289e5f7d79a14d168306316535ccb4786a078c7c) to its own map and maintenance buffers.

Hotter fits two return curves in 4 KiB. New entries start on the first curve. A hit after a gap longer than both one event and a quarter of the FIFO window closes the current interval on its original curve and moves future intervals to the second curve. Rapid hits can raise the sketch estimate, but the resident counter earns an extra increment only after a gap longer than one sixteenth of the capacity. When the histories suggest a second pass over a batch, Hotter drops the extra protection for residents until the next fit.

After twice the capacity in buffered hits without an insertion, removal or node replacement, the model records the first two hits per key and then every sixteenth. Replacements interrupt this run. If membership stays stable for twice the capacity in model events, established keys can still be sampled once in eight. In-place updates arrive through Otter's read buffer. Sampling leaves cache statistics and expiration processing unchanged.

The [Hotter guide](https://alexeykupershtokh.github.io/hotter/guide.html) traces the design to the following work.

- **How long should a key wait?** Grosof and Cordwell's CMU project report [Reuse-Based Adaptive Caching](https://www.cs.cmu.edu/afs/cs/academic/class/15740-s18/www/report/adaptive_caching) applies the Gittins index to cache replacement. Hotter estimates the best ratio of expected hits to expected waiting time across several possible deadlines.
- **Which entries should compete?** [LHD and RankCache](https://www.usenix.org/conference/nsdi18/presentation/beckmann) connect hit density with sampled eviction. Hotter compares the outgoing window entry with up to 15 sampled slots, so it avoids sorting the cache on each eviction.
- **How do new entries get a chance?** [S3-FIFO](https://www.cs.cmu.edu/~rvinayak/papers/s3-fifo-sosp-2023-fifo-queues-are-all-you-need-for-cache-eviction.pdf) uses a small FIFO to filter short-lived entries. Hotter gives new entries a short FIFO window. Hits update their scores without moving them to the back.
- **How does the policy remember popularity?** [TinyLFU](https://arxiv.org/abs/1512.00727) uses recent frequency to guide admission. Hotter estimates it with a [Count-Min Sketch](https://archive.dimacs.rutgers.edu/TechnicalReports/abstracts/2003/2003-20.html) and [conservative updates](https://web.cs.ucla.edu/~varghese/research/newdirectionstrafficmeasurementACMTOCS2003.pdf). Of the four two-bit counters for a key, only those tied for the minimum are incremented, up to saturation.
- **What adapts?** [Adaptive Software Cache Management](https://doi.org/10.1145/3274808.3274816) studies how to balance recency and frequency by changing the window size. Hotter keeps the window fraction fixed. It changes how strongly it protects residents based on how often long waits cluster at similar ages and how often hits find a resident's four-bit counter at its maximum.

The combined score and the rule for adjusting protection are Hotter's own heuristics. The papers do not establish an optimality guarantee for this combination.

## Code generation

There are many different configuration options resulting in most fields being required only if a certain subset of features is enabled. If all fields are present by default, this can be wasteful by increasing per entry overhead. By code generating the optimal entry implementation, the runtime memory overhead is reduced at the cost of a larger binary on disk.
