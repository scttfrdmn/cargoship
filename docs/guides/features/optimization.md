# Performance tuning

CargoShip's defaults are tuned to be fast on many-file workloads — adaptive
[sharding](/guides/features/sharding), streaming [compression](/guides/features/compression),
and request pacing all work without configuration. This guide covers the knobs
worth reaching for when you're pushing a large or unusual workload, and how to
tell which one to turn.

::: info Few large files
On a handful of large files there's little for packing to save, and a plain
parallel copier such as `s5cmd` measured faster than CargoShip
([benchmarks](/reference/benchmarks)). CargoShip's value there is the manifest,
verification and cost tracking rather than speed.
:::

::: tip Measure before you tune
Change one thing at a time and time it. The right settings depend on your link
speed, CPU, and file mix — a knob that helps a TB of video hurts a directory of
tiny logs. See [Benchmarking](/guides/features/benchmarking) for a repeatable
harness.
:::

On EC2, check the network path first: see [Running on EC2](/guides/features/ec2)
for the S3 gateway endpoint and the instance types that exceed 5 Gbps.

## Find the bottleneck first

Every upload is limited by one of three things. Identify which before tuning:

- **Network-bound** — link is saturated, CPU idle. Compress *harder* to send
  less; more shards won't help.
- **CPU-bound** — cores pegged, link underused. Compress *lighter* so the
  pipeline can feed the network.
- **Request/latency-bound** — many tiny files, low throughput despite spare CPU
  and bandwidth. Let CargoShip pack files into chunks, which it does by default;
  don't force direct upload, which sends one request per file.

[Prometheus metrics or tracing](/guides/features/observability) show which stage
is starving the others.

## Compression vs. bandwidth

The single biggest lever. `--compression-level` (zstd 1–22) pins every compressed
chunk to one level, trading CPU for smaller uploads. Without it, CargoShip picks a
level per chunk from its content, from 1 to 9.

```bash
# Network-bound: send less
cargoship upload ./logs s3://my-bucket/archives/ --compression-level 12

# CPU-bound or already-compressed data: keep the pipeline fast
cargoship upload ./media s3://my-bucket/archives/ --compression-level 3
```

Content-aware selection already avoids wasting CPU on incompressible files, so
this mostly matters for uniformly text-heavy or uniformly pre-compressed
datasets. Full detail in [Compression](/guides/features/compression).

## Parallelism via shards

Upload parallelism comes from [multi-prefix sharding](/guides/features/sharding).
The count is adaptive (4–32) based on file count, data size, CPU, and memory —
leave it on auto unless benchmarking:

```bash
# Pin more shards for a large dataset on a fast link
cargoship upload ./big-dataset s3://my-bucket/archives/ --shard-count 24
```

More shards add upload concurrency; they don't create bandwidth. If you're
already network-bound, adding shards does nothing.

## Direct-upload mode for small trees

Direct-upload mode bypasses the archive/compression pipeline and stores each file
as its own object, uploaded with high worker concurrency. For a handful of files
that is quicker than packing; for many files it is slower and far more expensive,
because every file costs a request. On real S3, packing 5,000 tiny files was
measured about 830× cheaper in request cost than one object per file
([#466](https://github.com/scttfrdmn/cargoship/issues/466)).

So CargoShip chooses direct mode automatically only when a tree has **at most
1,000 files, under 500 MB in total, and under 5 MB per file on average**. Each
direct object is one `PutObject`, which S3 caps at 5 GiB, so automatic direct mode
isn't chosen for a tree holding a larger file, and `--direct-upload` /
`--force-direct-upload` refuse one before anything is sent. (Chunked uploads have
no such cap: a chunk too big for 10,000 parts of 64 MiB, about 625 GiB, is sent
with larger parts, up to S3's 5 GiB per part, which costs that upload more buffer
memory.)

```bash
# Raise the total-size limit for automatic direct mode (default 500 MB)
cargoship upload ./a-few-big-files s3://my-bucket/data/ \
  --direct-upload-threshold-mb 1000

# Force it on regardless of the thresholds (benchmarking)
cargoship upload ./data s3://my-bucket/data/ --force-direct-upload
```

- `--direct-upload` / `--force-direct-upload` — use direct mode whatever the
  thresholds say.
- `--direct-upload=false` — never use direct mode: pack every file into chunks,
  however small the tree (since v0.47.0; before, it only left direct mode
  unforced). Without the flag, the choice is automatic.
- `--direct-upload-threshold-mb` — max total size for *automatic* direct upload
  (default 500). `0` turns automatic direct mode off (since v0.47.0; before, it
  meant the default). The 1,000-file and 5 MB-average limits are fixed.
- `--direct-upload-workers` — worker count for direct mode (default 256; `0`
  means the default, and a negative count is refused since v0.52.0).

`--encrypt-manifest` always packs. So does setting a flag that shapes chunks:
a `--compression-level` other than `0`, `--shard-count`, `--shard-strategy`,
`--enable-dedup` or `--frame-size`. Direct mode makes no chunks, so before
v0.51.0 automatic direct mode dropped those flags with no warning.
`--compression-level 0` is the default, content-aware selection, so since
v0.52.0 it doesn't pack, nor conflict with `--direct-upload`; in v0.51.0 it did
both. With `--direct-upload` or
`--force-direct-upload`, or on the resume of a direct-mode upload, those flags
are a usage error (exit 2).

The reverse is refused too, since v0.56.0
([#2895](https://github.com/scttfrdmn/cargoship/issues/2895)): a direct-mode
tuning flag where it can't apply exits 2 before anything is sent. Before, the
flag was accepted and dropped without a word:

- `--direct-upload-workers` or `--direct-upload-threshold-mb` with
  `--direct-upload=false` or `--encrypt-manifest`, which pack every file into
  chunks, or beside a chunk-shaping flag on an upload that isn't
  `--incremental`. An incremental of a direct dataset keeps direct mode beside
  a chunk-shaping flag, so there they are accepted.
- `--direct-upload-threshold-mb` with `--direct-upload` or
  `--force-direct-upload`. Those choose direct mode outright, so the threshold
  for the automatic choice isn't used. `--direct-upload-workers` is.
- `--direct-upload-workers` with `--direct-upload-threshold-mb 0`, since
  v0.57.0 ([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)). Threshold 0 turns
  the automatic choice off, so only `--direct-upload`, `--force-direct-upload`
  or a `--resume` of a direct upload uses direct mode. Without one of them,
  every file is packed into chunks, on an `--incremental` of a direct dataset
  too, and v0.56.0 took the workers and used them nowhere.

A value of `0` is accepted with any of these. `--direct-upload-workers 0` is
the default, and `--direct-upload-threshold-mb 0` turns the automatic choice
off, which each of these leaves off too.

Where only the run can tell, `upload` warns on stderr instead, since v0.56.0
([#2937](https://github.com/scttfrdmn/cargoship/issues/2937)). An
`--incremental` keeps the mode of the dataset it builds on, and `--resume` the
mode of the upload it continues. So `--direct-upload-threshold-mb` isn't used
there, nor, when the mode kept packs files into chunks,
`--direct-upload-workers`. The warning names each flag that isn't used and the
mode kept, and prints under `--quiet` too. The upload goes on.

Since v0.52.0 these thresholds choose the mode of a full version only. An
incremental of `upload`, `sync` or `ghostship run` keeps the mode of the
dataset it builds on, whatever the tree's size now, so a chunk-only flag on an
incremental of a direct dataset applies from the next full version, and the
command says so. A file over 5 GiB still packs an incremental of a direct
dataset into chunks, and `upload`'s `--direct-upload`, `--force-direct-upload`,
`--direct-upload=false` and `--direct-upload-threshold-mb 0` still choose an
incremental's mode outright. Either mixes the dataset's modes, which
`dataset prune` can't compact; see
[how it works](/intro/how-it-works#small-uploads-direct-mode).

## Transporter and memory

The `--transporter` flag selects the upload engine: `basic` (the default),
`optimized`, or `none` (the SDK transfer manager, without a transporter).
`staging` and `adaptive` always uploaded through the basic transporter, were
deprecated aliases of `basic`, and since v0.58.0 are refused as an invalid
`--transporter` (exit 2). `--disable-staging`, which had no effect, is gone too. On
a memory-constrained machine, cap memory instead:

```bash
# Cap total memory (slower, avoids OOM on tight hosts)
cargoship upload ./data s3://my-bucket/archives/ --memory-limit 2GB
```

The high-level `--optimization` flag (on by default) enables the bundle
of adaptive behaviors; leave it on unless you're isolating a variable in a
benchmark.

## TCP congestion control on long or lossy links

`--congestion-control` sets the kernel's TCP congestion-control algorithm on
every S3 connection. This works on **Linux** only; on other platforms the OS
default applies and an explicit value prints a warning.

| Value | Effect |
|---|---|
| `auto` (default) | `bbr` if the kernel has it and this process may use it, otherwise the kernel default |
| `bbr` | BBR on every S3 socket, or a warning that names the reason and the fix |
| `cubic` | CUBIC on every S3 socket |

`upload` prints the algorithm in effect, for example
`TCP congestion control: bbr (requested auto)`.

**It matters most on a NAS or other host uploading over a long or lossy WAN.**
On a clean path the algorithm barely matters. With loss, CUBIC collapses: on a
+100 ms path with 0.1% packet loss, the sister project aws-elastic-gcs measured
**0.16 Gbps with CUBIC against 0.97 Gbps with BBR**.

To make BBR available to an unprivileged process, once per boot (or
persistently in `/etc/sysctl.d/`):

```bash
sudo modprobe tcp_bbr
sudo sysctl -w net.ipv4.tcp_allowed_congestion_control="reno cubic bbr"
# Optional host-wide tuning (ESnet fasterdata): BBR as default, fq pacing,
# and TCP buffers that can grow to 32 MB.
sudo sysctl -w net.core.default_qdisc=fq net.ipv4.tcp_congestion_control=bbr
sudo sysctl -w net.core.rmem_max=33554432 net.core.wmem_max=33554432
sudo sysctl -w net.ipv4.tcp_rmem="4096 87380 33554432" net.ipv4.tcp_wmem="4096 65536 33554432"
```

A container uses its host's kernel, so for Docker or a NAS app this is set on
the host. Within those limits, cargoship sets the algorithm per socket itself.

::: info Separate from upload pacing
`--optimization` (on by default) also runs an application-level pacer that
backs off when S3 returns `503 SlowDown`. That pacer is independent of the TCP
algorithm above. Before v0.41.0, `--congestion-control` only reached the pacer
and never changed TCP, despite what these docs said (#881).
:::

## Storage class is a cost knob, not a speed knob

Choosing `GLACIER_IR` or `DEEP_ARCHIVE` cuts storage cost but doesn't change
upload speed. Pick storage class for access pattern and cost — see
[Lifecycle & storage classes](/guides/cost/lifecycle) — and tune speed with the
levers above.

## Best practices

::: tip
- **Identify the bottleneck** (network / CPU / requests) before changing anything.
- **Network-bound? Compress harder. CPU-bound? Compress lighter.** Shards don't add
  bandwidth.
- **Leave shard count on auto** unless a benchmark says otherwise.
- **Let CargoShip pack many small files**; don't force direct upload for them.
- **`--memory-limit`** is for tight hosts — it trades speed
  for safety, so only use it when memory is the constraint.
- **Change one variable at a time** and time each run; keep the settings that
  actually moved the number.
:::

## See also

- [Multi-prefix sharding](/guides/features/sharding) — how parallelism scales.
- [Compression](/guides/features/compression) — the main CPU-vs-bandwidth tradeoff.
- [Benchmarking](/guides/features/benchmarking) — measure the effect of a change.
- [Observability & tracing](/guides/features/observability) — find bottlenecks with metrics.
- Reference: [Uploading & sync commands](/reference/commands/upload).
