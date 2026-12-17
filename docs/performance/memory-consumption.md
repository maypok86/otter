# Memory consumption

The saved `otter-hotter` measurements on this page use the [earlier single-curve policy](https://github.com/AlexeyKupershtokh/otter/tree/4e6f497fd5b5fc10b02c36d75684aa8c24be3d1e). The current [Hotter policy](design.md#hotter) learns two return curves.

### Description

This benchmark fills a cache to its capacity with 32-byte keys and measures how much memory the cache itself needs per entry. Keys and values are allocated before the measurement starts, and the heap is measured after a garbage collection on both sides, so neither the payload nor the garbage left from filling the cache is counted. Every cache runs in its own process with a 1 hour expiration, which is how most caches are used.

Some caches keep fewer entries than their capacity: phuslu/lru and go-freelru split the capacity between shards, and sturdyc evicts in batches. The charts show the memory per entry the cache actually kept, so keeping fewer entries doesn't make a cache look smaller.

The two Otter configurations differ only in eviction policy. `otter` uses W-TinyLFU and `otter-hotter` uses [Hotter](../user-guide/v2/features/eviction.md#choosing-an-eviction-policy). Both finish pending maintenance before the second measurement.

These measurements used Go 1.27.5 on Windows 11 (amd64). Run `bash bench.sh` in `benchmarks/memory` to repeat them. Run `make perf-charts` at the repository root to redraw the charts from the saved results.

### All capacities

![memory](../results/memory/memory.svg)

### By capacity

=== "1,000"

    ![memory_1000](../results/memory/memory_1000.svg)

=== "10,000"

    ![memory_10000](../results/memory/memory_10000.svg)

=== "25,000"

    ![memory_25000](../results/memory/memory_25000.svg)

=== "100,000"

    ![memory_100000](../results/memory/memory_100000.svg)

=== "1,000,000"

    ![memory_1000000](../results/memory/memory_1000000.svg)

### Conclusion

At one million entries, `otter` used 117.02 MiB and `otter-hotter` used 131.90 MiB. Both kept every entry. The difference was about 15 bytes per entry. Hotter stores a node pointer, the last access time and a frequency counter in a 16-byte slot on amd64. The net difference also depends on the space each policy uses for its frequency sketch.

From 10,000 entries up, phuslu/lru used the least memory at 61–76 bytes per entry. It kept 95–99.4% of its capacity because each shard has its own limit.

Ristretto needs the most memory at 1,000 and 10,000 entries, because it is configured, as its docs recommend, with 10 admission counters per entry.

Ristretto also doesn't store keys: it keeps two 64-bit hashes of a key instead. This benchmark doesn't show the saving, because the keys are allocated before the measurement and other caches only keep a reference to them. With large keys the difference shows up: the other caches keep every key alive, and ristretto doesn't. The price is collisions: two keys with the same pair of hashes are treated as the same key. That is rare with the default hash function, but when it happens, `Get` returns the value of another key.
