## cargoship benchmark

Benchmark compression algorithms

### Synopsis

Benchmark different compression algorithms to find the optimal one for your data.

This command tests various compression algorithms (gzip, zlib, zstd, lz4, s2)
with different compression levels to help you choose the best algorithm based
on your performance and size requirements.

The table shows, for each algorithm and level, the compressed size, the
compression ratio, the time, and the speed: the input size in MB divided by
the time. The efficiency score is 10 x the ratio plus the speed in MB/s; the
highest is starred and named "Best Overall". With --format json, stdout holds
only the JSON document and progress goes to stderr.

Examples:
  # Benchmark with random data
  cargoship benchmark --size 10MB

  # Benchmark with specific data type simulation
  cargoship benchmark --size 50MB --data-type text

  # Benchmark using a real file
  cargoship benchmark --file /path/to/data.tar

  # Output results in JSON format
  cargoship benchmark --size 1GB --format json

```
cargoship benchmark [flags]
```

### Options

```
      --data-type string   Type of data to simulate (text, binary, mixed, random) (default "mixed")
      --file string        Use real file instead of generated data
      --format string      Output format (table, json) (default "table")
  -h, --help               help for benchmark
      --size string        Size of test data to generate, at most 1TB (e.g., 1MB, 10MB, 1GB) (default "10MB")
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

