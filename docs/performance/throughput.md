# Throughput

The saved `otter-hotter` measurements on this page use the [earlier single-curve policy](https://github.com/AlexeyKupershtokh/otter/tree/4e6f497fd5b5fc10b02c36d75684aa8c24be3d1e). The current [Hotter policy](design.md#hotter) learns two return curves.

Throughput benchmarks are a Go port of the Caffeine [benchmarks](https://github.com/ben-manes/caffeine/blob/master/caffeine/src/jmh/java/com/github/benmanes/caffeine/cache/GetPutBenchmark.java), extended with workloads that evict, expire, load and don't fit in the CPU caches.

## Setup

| | |
|---|---|
| CPU | AMD Ryzen 5 5600, 6 physical cores and 12 logical processors |
| OS | Windows 11 Pro (amd64), default thread scheduling |
| Go | 1.27.5 |
| Caches | otter, otter-hotter, theine v0.6.2, ristretto v2.4.2, phuslu/lru v1.0.24, go-freelru v0.16.0, sturdyc v1.1.6, ccache v3.0.8, ttlcache v3.4.1, golang-lru v2.0.7 |
| Method | 8 rounds, each running every cache once. The charts show median operations per second. |

`otter` and `otter-hotter` use the same Otter build. Only the eviction policy changes, from the default W-TinyLFU to [Hotter](../user-guide/v2/features/eviction.md#choosing-an-eviction-policy).

Each cache has an entry limit. The sturdyc and ccache adapters use a one-hour TTL throughout. The other adapters set a TTL only in the expiration benchmark. The bar charts use `GOMAXPROCS=8`. Check hit ratios alongside throughput because a miss can cost less than a hit.

Run `bash bench.sh` in `benchmarks/throughput` to repeat the measurements and compare them with `benchstat`. Run `make perf-charts` at the repository root to redraw the charts from the saved results.

### Comparing machines

The [earlier run](https://github.com/maypok86/otter/blob/d280b153f762a84d38d6de9976dfbb33632eb008/benchmarks/throughput/results/throughput.txt) used a Ryzen 7 7840H on Linux with one hardware thread pinned per core. All series on this page were measured again on the same Windows host. Relative speeds can change across setups. For example, on Zipf eviction with six readers and two writers, Theine and Ristretto reached 58.42 and 26.91 million operations per second in the earlier run, compared with 6.63 and 35.59 million here.

## Classic benchmark

The cache is pre-populated, and the requests follow a zipf distribution. That creates hot spots as some entries are used much more often than others, just like a real cache would experience. A common mistake is a uniform policy (distribution consisting of unique elements) which evenly spreads the contention, which would imply random replacement is the ideal policy. A skewed distribution means that locks suffer higher contention so it exacerbates that as a problem, while also benefiting contention-free implementations who can better utilize the cpu cache.

The benchmark's overhead is thread-local work for an index increment, array lookup, loop, and operation counter. If we introduce a cost like data dependencies (such as by using a random number generator to select the next key), we'd see this fall sharply as we no longer allow the CPU/compiler to use the hardware's full potential.

Every key fits in the cache, so every read is a hit and every write is an update. A miss is much cheaper than a hit because there is no eviction policy to update, and with every key in the cache, a cache can't look faster by losing entries. The benchmarks below cover misses and eviction.

This micro-benchmark tries to isolate the costs to only measuring the cache in a concurrent workload. It would show bottlenecks such as due to hardware cache coherence, data dependencies, poor branch prediction, saturation of the logic units, (lack of) SIMD, waits on the store buffer, blocking and context switches, system calls, inefficient algorithms, etc.

A mix labeled 75% reads assigns six goroutines to reads and two to writes. Each goroutine runs as fast as it can. If reads are cheaper, they can account for much more than 75% of the completed operations.

=== "reads=100%"

    ![reads=100%,writes=0%](../results/throughput/reads=100,writes=0.svg)

=== "reads=75%"

    ![reads=75%,writes=25%](../results/throughput/reads=75,writes=25.svg)

=== "reads=50%"

    ![reads=50%,writes=50%](../results/throughput/reads=50,writes=50.svg)

=== "reads=25%"

    ![reads=25%,writes=75%](../results/throughput/reads=25,writes=75.svg)

=== "reads=0%"

    ![reads=0%,writes=100%](../results/throughput/reads=0,writes=100.svg)

## Thread scaling

The classic benchmark runs with `GOMAXPROCS` set to 1, 2, 4 and 8. At least 8 goroutines run in each case to preserve the same split between readers and writers. On this six-core CPU, the eight-thread runs can share physical cores.

=== "reads=100%"

    ![scaling reads=100%,writes=0%](../results/throughput/scaling_reads=100,writes=0.svg)

=== "reads=75%"

    ![scaling reads=75%,writes=25%](../results/throughput/scaling_reads=75,writes=25.svg)

=== "reads=50%"

    ![scaling reads=50%,writes=50%](../results/throughput/scaling_reads=50,writes=50.svg)

=== "reads=25%"

    ![scaling reads=25%,writes=75%](../results/throughput/scaling_reads=25,writes=75.svg)

=== "reads=0%"

    ![scaling reads=0%,writes=100%](../results/throughput/scaling_reads=0,writes=100.svg)

## Eviction

The cache holds 8,192 entries out of 32,768 keys, so reads miss and writes insert new entries and evict old ones. The requests follow a zipf or a uniform distribution.

The table shows median hit ratios with 75% of the goroutines reading and 25% writing.

| Cache | Zipf | Uniform |
|---|---:|---:|
| otter | 73.3% | 56.6% |
| otter-hotter | 73.6% | 56.5% |
| theine | 71.2% | 54.6% |
| ristretto | 72.2% | 55.2% |
| phuslu/lru | 69.0% | 50.5% |
| go-freelru | 71.1% | 52.7% |
| sturdyc | 64.9% | 44.7% |
| ccache | 69.7% | 51.7% |
| ttlcache | 66.9% | 45.9% |
| golang-lru | 67.7% | 46.5% |

### Zipf

=== "reads=100%"

    ![eviction zipf reads=100%,writes=0%](../results/throughput/eviction_zipf_reads=100,writes=0.svg)

=== "reads=75%"

    ![eviction zipf reads=75%,writes=25%](../results/throughput/eviction_zipf_reads=75,writes=25.svg)

=== "reads=50%"

    ![eviction zipf reads=50%,writes=50%](../results/throughput/eviction_zipf_reads=50,writes=50.svg)

=== "reads=25%"

    ![eviction zipf reads=25%,writes=75%](../results/throughput/eviction_zipf_reads=25,writes=75.svg)

=== "reads=0%"

    ![eviction zipf reads=0%,writes=100%](../results/throughput/eviction_zipf_reads=0,writes=100.svg)

### Uniform

=== "reads=100%"

    ![eviction uniform reads=100%,writes=0%](../results/throughput/eviction_uniform_reads=100,writes=0.svg)

=== "reads=75%"

    ![eviction uniform reads=75%,writes=25%](../results/throughput/eviction_uniform_reads=75,writes=25.svg)

=== "reads=50%"

    ![eviction uniform reads=50%,writes=50%](../results/throughput/eviction_uniform_reads=50,writes=50.svg)

=== "reads=25%"

    ![eviction uniform reads=25%,writes=75%](../results/throughput/eviction_uniform_reads=25,writes=75.svg)

=== "reads=0%"

    ![eviction uniform reads=0%,writes=100%](../results/throughput/eviction_uniform_reads=0,writes=100.svg)

## Expiration

The classic benchmark with a 1 hour expiration after write in every cache.

=== "reads=100%"

    ![expiration reads=100%,writes=0%](../results/throughput/expiration_zipf_reads=100,writes=0.svg)

=== "reads=75%"

    ![expiration reads=75%,writes=25%](../results/throughput/expiration_zipf_reads=75,writes=25.svg)

=== "reads=50%"

    ![expiration reads=50%,writes=50%](../results/throughput/expiration_zipf_reads=50,writes=50.svg)

=== "reads=25%"

    ![expiration reads=25%,writes=75%](../results/throughput/expiration_zipf_reads=25,writes=75.svg)

=== "reads=0%"

    ![expiration reads=0%,writes=100%](../results/throughput/expiration_zipf_reads=0,writes=100.svg)

## Large cache

A million entries, so the hash table no longer fits in the CPU caches. Every key fits in the cache.

=== "reads=100%"

    ![large reads=100%,writes=0%](../results/throughput/large_zipf_reads=100,writes=0.svg)

=== "reads=75%"

    ![large reads=75%,writes=25%](../results/throughput/large_zipf_reads=75,writes=25.svg)

=== "reads=50%"

    ![large reads=50%,writes=50%](../results/throughput/large_zipf_reads=50,writes=50.svg)

=== "reads=25%"

    ![large reads=25%,writes=75%](../results/throughput/large_zipf_reads=25,writes=75.svg)

=== "reads=0%"

    ![large reads=0%,writes=100%](../results/throughput/large_zipf_reads=0,writes=100.svg)

## Loading

Every request goes through the loading API of the caches that have one, on the zipf eviction workload, where part of the requests miss and load the value. The loader returns right away, so the chart shows only the overhead of the cache. ccache doesn't deduplicate concurrent loads of the same key, and the sturdyc and ccache clients build a closure per call, because their APIs take the loader per call.

![loading](../results/throughput/loading_zipf_reads=100,writes=0.svg)

## Conclusion

With eight threads, pure reads in the classic benchmark reached about 109.4 million operations per second for both Otter configurations. Their medians differed by less than 2% across all five classic mixes. In the expiration benchmark the differences stayed below 1%.

The largest difference between the two policies appeared on write-only Zipf traffic with eviction. `otter` processed 9.36 million operations per second and `otter-hotter` processed 8.48 million, a 9.4% decrease. In the loading benchmark, `otter-hotter` reached 14.34 million operations per second against 13.20 million for `otter`, an 8.7% increase.

On the read-only uniform eviction workload, `otter-hotter` processed 5.2% more operations per second, but its hit ratio was 51.3% compared with 56.5% for `otter`. The two caches performed different amounts of work per request.

phuslu/lru led the write-only workloads. At a million entries it also led the 75% reader workload, at 24.15 million operations per second compared with 22.00 million for `otter` and 21.31 million for `otter-hotter`.
