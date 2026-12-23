# Rebuilding the performance charts

Run `make charts` from the repository root with Go 1.26 or later, Bash and Make. It reads the saved measurements and writes the SVGs in `docs/results`. It does not replay traces or run timed benchmarks. Use `make check-charts` on a clean checkout to verify that the generated files match the committed charts.

| Charts | Saved data | Calculation |
| --- | --- | --- |
| [Hit ratio and gap to optimal](../docs/performance/hit-ratio.md) | [One CSV per trace](simulator/results/) | Each row is a capacity. The first header cell names the trace. The other columns are hit percentages. Subtract each value from the matching optimal value, average over the capacities, then average the trace means. |
| [Throughput and scaling](../docs/performance/throughput.md) | [Go benchmark output](throughput/results/throughput.txt) | Median ops/s for each workload, cache, reader percentage and GOMAXPROCS. The file retains all rounds for `benchstat`. |
| [Memory](../docs/performance/memory-consumption.md) | [Tab-separated measurements](memory/results/memory.txt) | Live heap increase divided by the number of retained entries. The five fields are cache, capacity, heap increase in MiB, bytes per entry and retained entries. |

## Collecting new measurements

- `make hit-ratio HIT_TRACES=p8` replaces the P8 measurements and rebuilds the hit ratio page. Omit `HIT_TRACES` to replay all eight traces.
- Run `bash bench.sh` inside `benchmarks/throughput` or `benchmarks/memory` to replace the corresponding results. Use the same host and runtime for every cache. Avoid other CPU-intensive work during timing runs.
- Run `make charts`, review the hardware description and conclusions, and commit the data together with the regenerated SVGs.

The renderers also work separately via `make hit-ratio-charts` and `make perf-charts`.
