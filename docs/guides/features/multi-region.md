# Multi-region (experimental library)

CargoShip ships an internal `multiregion` library for distributing work across
several AWS regions with load balancing, health checking, and failover. This page
describes what that library provides and, importantly, how it is and isn't wired
into the CLI today.

::: warning Experimental, not a shipping feature
The `multiregion` package is an **experimental library, not a `cargoship upload`
workflow**, and is on the roadmap rather than supported. Every command talks to a
single region (see [how the region is chosen](/start/aws-setup#region)); none
distributes an upload across regions or fails over between them. The library is
exercised only by CargoShip's internal performance and benchmark tooling. If you
need cross-region resilience today, upload to a bucket in each region (or use S3
replication) and rely on [Multi-prefix sharding](/guides/features/sharding) for
parallelism within a region.
:::

## What the library provides

The `multiregion` package implements the building blocks for region-aware
transfers:

- **Coordinator** — orchestrates region selection and dispatch across a set of
  configured regions.
- **Region selector** — chooses a target region from candidates.
- **Load balancer** — distributes traffic using strategies such as round-robin,
  weighted, latency-based, geographic, adaptive, and least-connections.
- **Health checks** — periodically probe each region and track latency and
  success so unhealthy regions can be avoided.
- **Failover** — immediate, graceful, or manual strategies for shifting away from
  a degraded region.

These pieces exist and have unit tests, but they are not surfaced as upload flags,
and the coordinator's transfer path is **simulated**: it injects artificial delays
and random failures instead of uploading to S3. Treat the package as a design
prototype.

## Working with regions today

Set the region for an upload explicitly, or let it come from the environment or,
failing that, from the bucket itself:


```bash
cargoship upload ./my-data s3://my-bucket/archives/ --region us-east-1
```

```bash
export AWS_REGION=us-east-1
cargoship upload ./my-data s3://my-bucket/archives/
```

For throughput, the lever that is fully wired into `upload` is multi-prefix
sharding, which parallelizes a single upload across many S3 prefixes in one
region.

## See also

- [Multi-prefix sharding](/guides/features/sharding) — in-region parallelism (the throughput lever today).
- [Performance tuning](/guides/features/optimization).
- Reference: [Environment variables](/reference/environment-variables) (`AWS_REGION`).
- Reference: [Uploading & sync commands](/reference/commands/upload) (`--region`).
