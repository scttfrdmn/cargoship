# Estimating costs

Before you commit to a large upload, `cargoship estimate` tells you what it will
cost to store on S3, in the storage class you plan to use and in every other
class beside it. It's read-only and touches no data, so run it as often as you
like. It reads current prices from the AWS Price List API (see
[Live pricing](#live-pricing)).

```bash
cargoship estimate ./my-data
```

CargoShip scans the directory and prints monthly storage, request, and transfer
costs. It prices the **uncompressed** size of your files. It doesn't model
[compression](/guides/features/compression), so the stored size, and the bill, is
usually lower than the estimate. Nor does it model retrieval, data transfer out,
KMS requests, per-object minimum sizes, or Intelligent-Tiering monitoring fees;
see [what you pay for](/intro/costs-and-safety#what-you-pay-for). For the full flag
list, see the [cost command reference](/reference/commands/cost).

## Compare naive upload vs. CargoShip

The most useful thing `estimate` does is show what CargoShip's chunking saves you
versus uploading files as-is:

```bash
cargoship estimate ./my-data --show-comparison
```

This compares a "naive" upload (one S3 object per file) with CargoShip's
`tar.zst` chunks, assuming about 100 files per chunk. Both sides use the
uncompressed size. A small tree that `upload` would store as a
[direct upload](/intro/how-it-works#small-uploads-direct-mode), one object per
file, is priced that way: no savings, plus what `--direct-upload=false` would
cost. For datasets with many small files, the difference in
**request costs** alone is often dramatic: thousands of PUT requests collapse
into a handful of chunk uploads.

Unlike the headline estimate, the comparison applies the per-object rules that
make small files expensive. STANDARD_IA, ONEZONE_IA and GLACIER_IR bill each
object at 128 KB or more, and GLACIER and DEEP_ARCHIVE at 40 KB or more. In
INTELLIGENT_TIERING, objects of 128 KB or more pay a monitoring fee of $0.0025
per 1,000 objects a month.

::: tip Why request count matters
S3 bills per 1,000 PUT/GET requests. Ten thousand tiny files uploaded
individually is ten thousand PUTs; the same files packed into a dozen chunks is a
dozen PUTs. `--show-comparison` makes that visible before you pay for it.
:::

## Pick a storage class

```bash
cargoship estimate ./my-data --storage-class GLACIER
```

`--storage-class` sets the class the headline totals (upload cost, monthly and
annual storage) are priced in. It defaults to `STANDARD`, the same default as
`upload`. The table above the totals prices the same data in every class, with
the chosen class marked, so you can weigh storage price against retrieval cost
and latency.

Case doesn't matter, and `-` works for `_`, so `deep-archive` is `DEEP_ARCHIVE`.
A class CargoShip doesn't model, such as `REDUCED_REDUNDANCY`, is a usage error
(exit 2) rather than an estimate at the `STANDARD` price. The classes:

| Class | Best for | Relative storage cost |
|-------|----------|-----------------------|
| `STANDARD` | Frequent access | Baseline |
| `INTELLIGENT_TIERING` | Unknown / mixed access | Auto-tiers |
| `STANDARD_IA` | Monthly access | Lower |
| `ONEZONE_IA` | Re-creatable data, monthly access, one AZ | Lower |
| `GLACIER_IR` | Archive, occasional instant retrieval | Much lower |
| `GLACIER` | Cold archive (minutes to retrieve) | Very low |
| `DEEP_ARCHIVE` | Compliance, rarely retrieved (hours) | Lowest |

See [Lifecycle & storage classes](/guides/cost/lifecycle) for choosing between
them and automating transitions.

## Live pricing

`estimate` reads current list prices from the AWS Price List API for your
region, as the [budget gate](/guides/cost/budgets) and the `cost` commands do.
That needs AWS credentials allowed `pricing:GetProducts`, and network access.
Without them, it prices from CargoShip's built-in table. For a run without
credentials, or to skip the API, price from the table directly:

```bash
cargoship estimate ./my-data --offline-pricing
```

`--real-time-pricing` is deprecated: live pricing is the default. It still works,
and `--real-time-pricing=false` still prices from the table. Passing it with
`--offline-pricing` is a usage error (exit 2).

Live prices are the first tier of each class (STANDARD's first 50 TB, for
example), since the estimate doesn't apply volume tiers. CargoShip reads four
Price List services:

- **Amazon S3** (`AmazonS3`): storage and request prices for every class but
  DEEP_ARCHIVE, and GLACIER's requests.
- **Amazon S3 Glacier Deep Archive** (`AmazonS3GlacierDeepArchive`): DEEP_ARCHIVE
  storage and PUT prices. Amazon S3's own listing has only Deep Archive's staging
  charge, $0.021 per GB-month. Before v0.49.0, live pricing charged DEEP_ARCHIVE
  that rate, 21 times its $0.00099.
- **AWS Data Transfer** (`AWSDataTransfer`): data transfer out to the internet.
  It is tiered by your account's egress in the month (in us-east-1, $0.09 per GB
  for the first 10 TB, then $0.085, $0.07 and $0.05), and CargoShip uses the first
  tier. That overstates a month with more than 10 TB out: 100 TB costs about
  $7,990 by the tiers, $9,216 at $0.09. The 100 GB a month AWS doesn't charge for
  isn't subtracted either.
- **Amazon Glacier** (`AmazonGlacier`): GLACIER PUTs, from the Glacier
  service's upload rate, which is the S3 GLACIER class's PUT rate too. GLACIER
  storage is priced from Amazon S3's listing, and its restore requests from
  the built-in table.

Every price that comes from the built-in table instead says so on stderr, once
per run for each storage class, with the reason and the table's age:

```
⚠️  pricing: STANDARD storage priced from CargoShip's built-in table (verified 2026-12-03, 4 days old): the AWS Price List API couldn't be reached (…)
```

That covers a run with `--offline-pricing`, one without credentials, and the
prices CargoShip never reads live: GLACIER and DEEP_ARCHIVE GETs, restore prices
and the INTELLIGENT_TIERING monitoring fee. `--format json` gives each price's
source in `cost_estimate.price_sources` (`aws_pricing_api` or
`fallback_pricing`), and the table's date in
`cost_estimate.fallback_table_verified_on` when any price is the table's. All
prices are list prices: discounts you have negotiated aren't applied.

## JSON output for scripts

```bash
cargoship estimate ./my-data --storage-class GLACIER_IR --format json
```

Machine-readable output for wiring estimates into CI gates, dashboards, or
approval workflows. The default `--format table` is meant for humans.

## Other options

- `--region` — region for pricing (default: `AWS_REGION` or the profile, else the config file's `aws.region`, else `us-east-1`); match your target bucket.
- `--bandwidth` — network bandwidth in MB/s to model upload time (0 = auto-detect).
- `--show-recommendations` / `--show-parallel` / `--show-upload-optimization` — on by
  default; each adds an advisory section (storage-class picks, parallel-upload
  tuning, chunk sizing). Disable any you don't want in scripted output.

## Best practices

::: tip
- **Always estimate before a first large upload** — it's free and takes seconds.
- **Lead with `--show-comparison`** so stakeholders see the request-count win from
  chunking. It assumes about 100 files per chunk; real chunks are sized by bytes,
  so treat the chunk count as rough.
- **Set `--region` to your bucket's region** — pricing varies by region.
- **Use `--offline-pricing` where there are no AWS credentials**, such as a CI
  job or a laptop that isn't signed in.
- **Feed estimates into budgets**: size a project budget from the estimate, then
  enforce it — see [Budgets & volume quotas](/guides/cost/budgets).
:::

## See also

- [Cost management & reporting](/guides/cost/management) — track actual spend after uploading.
- [Budgets & volume quotas](/guides/cost/budgets) — turn an estimate into an enforced limit.
- [Lifecycle & storage classes](/guides/cost/lifecycle) — reduce storage cost over time.
- Reference: [Cost, budget & alerts commands](/reference/commands/cost).
