# Benchmarking

`cargoship benchmark` measures how different compression algorithms and levels
perform on your data, so you can trade archive size against CPU time before
deciding whether to override the automatic level with `--compression-level` on
real uploads. It reports the compression ratio and time for gzip, zlib, zstd,
lz4, and s2. It runs locally and touches no AWS service.

```bash
# Benchmark against generated data of a given size and type
cargoship benchmark --size 100MB --data-type text

# Benchmark against a real file (most representative)
cargoship benchmark --file /path/to/sample.tar

# Emit machine-readable results
cargoship benchmark --size 1GB --format json
```

## Options

- `--size` — size of generated test data, e.g. `1MB`, `10MB`, `1GB` (default
  `10MB`). Ignored when `--file` is set.
- `--data-type` — shape of generated data: `text`, `binary`, `mixed` (default), or
  `random`. Text is highly compressible; random is not, which brackets the range
  you'll see in practice.
- `--file` — benchmark a real file instead of generated data. Use this for the
  most representative result on your workload.
- `--format` — `table` (default, human-readable) or `json` for scripting.

## Reading the results

The table lists each algorithm at levels 3, 5 and 9 (`s2` at one level), with the
compressed size, the ratio, and the time it took, then names a best overall,
fastest and best-compressing entry. A run on about 300 KB of Markdown:

```
│ ALGORITHM │ LEVEL │ COMPRESSED SIZE │ RATIO │ TIME  ( MS ) │ SPEED  ( MB / S ) │ EFFICIENCY SCORE │
│ gzip      │ 9     │ 110.7 KB        │ 2.77x │ 10           │ 277.5             │ 277.5            │
│ zstd      │ 3     │ 113.5 KB        │ 2.71x │ 2            │ 1352.8            │ 1352.8           │
│ zstd      │ 9     │ 105.0 KB        │ 2.92x │ 11           │ 265.8             │ 265.8            │
│ lz4       │ 3     │ 161.2 KB        │ 1.91x │ 1            │ 1905.3            │ 1905.3           │
│ s2        │ 5     │ 171.4 KB        │ 1.79x │ 0            │ 1791.4            │ 1791.4           │
```

Read the **ratio** and **time** columns. Two cautions:

- **`SPEED` and `EFFICIENCY SCORE` aren't throughput.** They are derived from the
  ratio and the time, not from megabytes per second, so don't compare them with a
  link speed. Divide the input size by `TIME` for that.
- **Generated data isn't realistic.** `--data-type text` is far more repetitive
  than real text, and gives ratios in the thousands. Use `--file` on a sample of
  your own data (a few hundred MB, so the timings aren't a millisecond or two).

CargoShip uploads use Zstandard. The four effective zstd bands are 1–2, 3–5, 6–9
and 10+, so levels 3 and 5 behave the same, and the benchmark doesn't run the 10+
band. Use the zstd rows to judge how much a higher `--compression-level` is worth
for your content.


## See also

- [Compression & content-aware](/guides/features/compression).
- [Performance tuning](/guides/features/optimization).
- Reference: [Diagnostics & utilities](/reference/commands/diagnostics).
