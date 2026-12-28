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
  `10MB`): a number and a unit (`B`, `KB`, `MB`, `GB` or `TB`, in powers of
  1024), from one byte to `1TB`. The data is held in memory. Since v0.56.0 a
  size that isn't a finite number (`infMB`, `nanGB`) or is over `1TB` is a usage
  error, exit 2 ([#2948](https://github.com/scttfrdmn/cargoship/issues/2948)).
  Ignored when `--file` is set.
- `--data-type` — shape of generated data: `text`, `binary`, `mixed` (default), or
  `random`. Text is highly compressible; random is not, which brackets the range
  you'll see in practice.
- `--file` — benchmark a real file instead of generated data. Use this for the
  most representative result on your workload.
- `--format` — `table` (default, human-readable) or `json` for scripting.

## Reading the results

The table lists each algorithm at levels 3, 5 and 9 (`s2` at one level), with the
compressed size, the ratio, the time it took and the speed, then names a best
overall, fastest and best-compressing entry. An illustrative run on about 300 KB
of Markdown:

```
│ ALGORITHM │ LEVEL │ COMPRESSED SIZE │ RATIO │ TIME  ( MS ) │ SPEED  ( MB / S ) │ EFFICIENCY SCORE │
│ gzip      │ 9     │ 110.7 KB        │ 2.77x │ 10.462       │ 28.6              │ 56.3             │
│ zstd      │ 3     │ 113.5 KB        │ 2.71x │ 2.003        │ 149.5             │ 176.6            │
│ zstd      │ 9     │ 105.0 KB        │ 2.92x │ 11.204       │ 26.7              │ 55.9             │
│ lz4       │ 3     │ 161.2 KB        │ 1.91x │ 0.982        │ 304.9             │ 324.0            │
│ s2        │ 5     │ 171.4 KB        │ 1.79x │ 0.731        │ 409.6             │ 427.5 ⭐         │
```

- **`SPEED`** is throughput: the input size in MB divided by `TIME`, so you can
  compare it with a link or disk speed. `Fastest` is the highest `SPEED`.
- **`TIME`** is in milliseconds, to the microsecond, so a run under a
  millisecond still shows.
- **`EFFICIENCY SCORE`** is a ranking heuristic, not a unit: 10 × the ratio plus
  `SPEED`. The highest is starred and named `Best Overall`.
- **`--format json`** prints one JSON document on stdout (`throughput_mbps` is
  the same `SPEED`) and sends the progress lines to stderr, so it pipes into
  `jq`.

Two cautions:

- **Small inputs time noisily.** At a few hundred KB, a run takes a millisecond
  or two, and `SPEED` swings from run to run. Benchmark a few hundred MB for
  stable numbers.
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
