# Hit ratio

The saved `otter-hotter` measurements on this page use the [earlier single-curve policy](https://github.com/AlexeyKupershtokh/otter/tree/4e6f497fd5b5fc10b02c36d75684aa8c24be3d1e). The current [Hotter policy](design.md#hotter) learns two return curves.

The charts compare `otter` (the default W-TinyLFU policy) with `otter-hotter` (the same cache with [Hotter](../user-guide/v2/features/eviction.md#choosing-an-eviction-policy) enabled).

Every chart also shows `optimal`, Belady's MIN policy. It knows the whole trace: it evicts the entry that is needed again furthest in the future, and it doesn't admit an entry that would be evicted first. No cache can beat it on the same trace, which makes it a useful upper bound. It levels off too, because the first access to a key is a miss for any cache.

## Gap to optimal

Each cell shows the mean of `optimal` minus the cache's hit ratio across eight capacities, in percentage points. **Lower is better.** The last column gives all eight traces equal weight.

![Mean gap to optimal by cache and trace, sorted by overall mean](../results/hit-ratio/gap.svg)

**Bold** marks the smallest gap in each column and the runner-up if it is within 0.05 percentage points. This highlights close results without implying statistical significance. The calculations use unrounded measurements.

The table and curves use the same CSV files in `benchmarks/simulator/results`. The seven original series come from a replay with [Otter's simulator adapters](https://github.com/maypok86/otter/tree/d280b153f762a84d38d6de9976dfbb33632eb008/benchmarks/simulator). We measured `otter-hotter` separately on the same traces and capacities. Each point is one run. Random sampling and asynchronous updates can lead to differences from earlier charts.

Run `make charts` to redraw all performance charts or `make hit-ratio-charts` for this page alone. To repeat the simulations, use `make hit-ratio` for all eight traces or `make hit-ratio HIT_TRACES=p8` for P8 alone.

## Traditional traces

### Zipf

![zipf](../results/hit-ratio/zipf.svg)

### S3

This trace is described as "disk read accesses initiated by a large commercial search engine in response to various web search requests.".

![s3](../results/hit-ratio/s3.svg)

### DS1

This trace is described as "a database server running at a commercial site running an ERP application on top of a commercial database.".

![ds1](../results/hit-ratio/ds1.svg)

### P8

The trace P8 was collected from workstations running Windows NT by using Vtrace
which captures disk operations through the use of device
filters.

![p8](../results/hit-ratio/p8.svg)

### Glimpse

This trace exhibits a looping access pattern.

![glimpse](../results/hit-ratio/glimpse.svg)

### OLTP

This trace is described as "references to a CODASYL database for a one-hour period.".

![oltp](../results/hit-ratio/oltp.svg)

### Scarab

Scarab Research 1 hour database trace. Frequency is a negative signal in this workload.

![scarab](../results/hit-ratio/scarab.svg)

### Mixed

This workload shifts between a recency-skewed trace (Corda) and a frequency-skewed trace (Lirs' LOOP).

![mixed](../results/hit-ratio/mixed.svg)

## Conclusion

In this replay, `otter-hotter` had the smallest average gap on seven traces. ARC led on Zipf. The largest improvements over `otter` came on P8 and Scarab, at about 3.1 percentage points each. On Glimpse the two policies differed by about 0.01 percentage points.

Both Otter's and Theine's W-TinyLFU implementations demonstrate nearly identical hit rates across most workloads. However, on the Glimpse trace, Theine exhibits unexpected hit rate fluctuations while Otter maintains stable performance.

Ristretto demonstrates solid performance on frequency-biased workloads (e.g., database page caches, search, and analytics). However, it may face challenges with recency-biased workloads (message brokers, financial applications, etc.).

Sturdyc showed limited effectiveness in these tests, regularly trailing behind basic LRU's hit rate performance.
