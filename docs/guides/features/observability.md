# Observability & tracing

CargoShip can emit OpenTelemetry traces and Prometheus metrics during an upload so
you can see where time goes across the scan, chunk, archive, and upload stages and
watch throughput on a dashboard. Both are off by default; turn them on per run with
flags on `cargoship upload`.

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --tracing --tracing-exporter otlp \
  --tracing-endpoint localhost:4317 \
  --prometheus-addr localhost:9090
```

## Distributed tracing

Tracing instruments the pipeline with OpenTelemetry spans so you can follow a run
stage by stage in a tracing backend.

- `--tracing` — enable distributed tracing.
- `--tracing-exporter` — where spans go: `stdout` (default), `otlp`, or `none`.
- `--tracing-endpoint` — collector address; **required** for the `otlp` exporter,
  which speaks OTLP over gRPC without TLS (for example `localhost:4317`).
- `--tracing-sample-rate` — fraction of traces to record, `0.0`–`1.0` (default
  `1.0`, meaning trace every run). Lower it for high-volume automation. `0`
  records none (before v0.52.0 it recorded every trace), and a rate outside the
  range is refused.

The last three apply only with `--tracing`. Since v0.54.0, passing one without
`--tracing` is a usage error (exit `2`), before anything is uploaded. Before, it
was accepted, and the upload ran with no tracing
([#2316](https://github.com/scttfrdmn/cargoship/issues/2316)).

The spans cover the upload as a whole (`upload`), each pipeline stage
(`pipeline.<stage>`) and each chunk (`pipeline.job`).

```bash
# Send spans to a local Jaeger instance through its OTLP gRPC receiver
cargoship upload ./my-data s3://my-bucket/archives/ \
  --tracing --tracing-exporter otlp \
  --tracing-endpoint localhost:4317
```

## Prometheus metrics

`--prometheus-addr` starts an HTTP endpoint that exposes CargoShip's metrics in
Prometheus format for the duration of the run. Point a Prometheus scrape or a
Grafana dashboard at it:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --prometheus-addr localhost:9090
# metrics available at http://localhost:9090/metrics
```

The endpoint is unauthenticated, so it must bind a loopback address: an address
such as `:9090` or `0.0.0.0:9090`, which listens on every interface, is refused.
To let a Prometheus server on another host scrape it, add
`--allow-public-observability`, and keep the port behind a firewall. The same rule
applies to the `--pprof-addr` profiling endpoint.

`--pprof-addr` applies only with `--pprof`, and `--allow-public-observability`
only with `--pprof` or `upload --prometheus-addr`. Since v0.54.0, either one
without the flag it applies to is a usage error (exit `2`). Before, it was
accepted and did nothing
([#2316](https://github.com/scttfrdmn/cargoship/issues/2316)).

## CloudWatch metrics

Separately from per-run tracing, the top-level `cargoship metrics` command tests
CargoShip's CloudWatch integration so you can confirm metrics reach AWS monitoring:

```bash
# Publish test metrics to CloudWatch
cargoship metrics --test

# Use a custom namespace and region
cargoship metrics --test --namespace "CargoShip/Prod" --region us-east-1
```

- `--test` — publish test metrics to CloudWatch.
- `--namespace` — CloudWatch namespace (default `CargoShip/Test`).
- `--region` — AWS region for CloudWatch (default: `AWS_REGION` or the profile, else `us-east-1`).

## See also

- [Performance tuning](/guides/features/optimization).
- [Benchmarking](/guides/features/benchmarking).
- Reference: [Uploading & sync commands](/reference/commands/upload).
- Reference: [Diagnostics & utilities](/reference/commands/diagnostics).
