# Analyzing existing S3 spend

`cargoship analyze` scans an S3 bucket you already have, calculates what it costs
today, and estimates how much packing its objects into CargoShip chunks could save.
It works against AWS S3 and S3-compatible providers (Wasabi, Backblaze B2, MinIO).
The full flag list lives in the [command reference](/reference/commands/cost).

The projection assumes the **same total size**: it doesn't model compression. The
savings come from having far fewer objects: fewer requests, no per-object minimum
billable size (128 KB in STANDARD_IA, ONEZONE_IA and GLACIER_IR), and fewer
Intelligent-Tiering monitoring fees. A bucket of large objects in STANDARD shows
little or no saving.

```bash
cargoship analyze s3://BUCKET[/PREFIX]
```

## Basic analysis

```bash
cargoship analyze s3://my-bucket
cargoship analyze s3://my-bucket/data
```

CargoShip walks the bucket, tallies object counts, sizes, and storage-class
distribution, computes the current monthly cost, and projects the cost after
re-archiving. The run below is abridged. It was computed on 2026-12-16 from
the inputs in this table, for a us-east-1 bucket of 6.7 million objects, each
class's objects all the same size. Prices are the us-east-1 AWS Price List as
recorded on 2026-12-03 (CargoShip's `pkg/aws/pricing/testdata`). As on any
run, the INTELLIGENT_TIERING monitoring fee and DEEP_ARCHIVE GETs come from
the built-in table.

| Class | Objects | Size of each |
|-------|--------:|-------------:|
| STANDARD | 2,000,000 | 1 MiB |
| STANDARD_IA | 1,000,000 | 32 KiB |
| INTELLIGENT_TIERING | 3,000,000 | 1 MiB |
| GLACIER_IR | 500,000 | 64 KiB |
| DEEP_ARCHIVE | 200,000 | 4 MiB |

```
📦 Bucket Statistics:
   Total Objects:        6,700,000
   Total Size:           6.1 TB
   Average Object Size:  918 kB

💰 CURRENT MONTHLY COSTS
═══════════════════════════════════════════════════════════

   Storage Cost:         $114.89
   Monitoring Fees:      $7.50  (INTELLIGENT_TIERING)
   Request Costs:        $1.14  (estimated)

   Total Monthly Cost:  $123.53
   Annual Cost: $1482.39
   Prices: live, from the AWS Price List, and 2 from CargoShip's built-in table (verified 2026-12-03, 13 days old)

🎯 CARGOSHIP SAVINGS POTENTIAL
═══════════════════════════════════════════════════════════

📦 After migrating to CargoShip (estimated):
├─ Chunks:                586,250 (from 6,700,000 objects)
├─ Total Size:            6.1 TB (same)
└─ Projected Monthly Cost: $114.36
   ├─ Storage:            $113.61
   ├─ Monitoring fees:    $0.75  (at least 90.0% reduction)
   └─ Request costs:      FREE (amortized)
   At most: the chunks' sizes are modelled, so each is billed the most S3 can bill it (the 128 KB minimum, the monitoring fee).

🎯 Monthly Savings:  at least $9.17 (at least 7.4% reduction)
📅 Annual Savings:   at least $110.13

📊 Savings Breakdown:
   Monitoring fees:      at least $6.75/month
   Minimum size penalty: at least $1.28/month
   Request costs:        at least $1.14/month

💰 One-time Migration Cost:  $14.67
⏱️  Payback Period: at most 1.6 months
```

Total Size and Average Object Size are in decimal units (1 TB is 10^12 bytes,
1 kB is 1,000 bytes), as the output prints them. The projected storage is
$1.28 a month less than the current, the `Minimum size penalty` line; the two
storage figures are each rounded. The bucket's 1,000,000 STANDARD_IA objects of
32 KiB and 500,000 GLACIER_IR objects of 64 KiB are each billed at 128 KiB, and
its DEEP_ARCHIVE objects pay 40 KB of overhead each, which the far fewer chunks
mostly escape. `(same)` appears beside the projected storage only when the two
are equal.

The full output also shows the size and storage-class distribution, the
estimated migration time, and recommendations.

Three lines compare the projection with today's cost in a note: the
projected monitoring fees, Monthly Savings, and the dashboard Analyze view's
Potential savings. A lower projection shows the reduction as a percentage of
today's cost, as `(90.0% reduction)`. It reads `100.0%` only when the
projection costs nothing: 99.96% reads `99.9%`. A reduction that would read
`0.0%` is given to its first significant digit instead, as `(0.04% reduction)`.
That is one under 0.05%, or under 0.1% for a lower bound, which is rounded
down: 0.06% reads `0.1%`. A higher one shows how much higher, as
`(+$0.02, an increase)`, or `(an increase of under $0.01)` when it is higher
by less than half a cent. A cost of nothing today shows no percentage. A
saving under nothing prints as `-$0.50`, and Annual Savings then says it is an
increase too. When the projection saves nothing a month, the payback period is
`none`, and the recommendations don't advise migrating. CargoShip has no rates
for a `custom` provider, so there the payback period and the recommendations
say the saving isn't known. For MinIO and Wasabi, whose costs are the same
either way, and for another provider whose projection saves nothing (a
Backblaze B2 bucket of under 10 objects), the recommendations say only that
cost alone doesn't call for migrating.

The recommendations advise migrating only for a saving that matters. A saving
is negligible if Monthly Savings shows it as under $0.01, or, when a side is
a bound, as at least a fraction of a cent, or if the Payback Period
shows over 12.0 months to pay the one-time migration back
(`paybackHorizonMonths` in `pkg/aws/costs/s3_analyzer.go`). The gate uses the
figures as the table rounds them, so a saving of $0.009 shows as $0.01 and
isn't negligible on that count, and a payback of 361 days shows as 12.0 months
and isn't either. For one, the recommendations give a single `NEGLIGIBLE SAVING`
line with the saving and the payback, and no tiers, workload or migration
advice. When a side is a bound, it reads `NEGLIGIBLE SAVING SHOWN`, with the
least saving and the longest payback. The Payback Period line still gives its
figure. A STANDARD bucket of large objects is the usual case: chunking saves
it a fraction of a cent of requests a month. For 1,000 objects of 1 GiB, that
is `NEGLIGIBLE SAVING: under $0.01/month, paying back the $0.51 migration in
468 years, so migrating isn't recommended on cost`.

When the monitoring fees save more than the total, because the rest costs
more after migrating, the fee recommendation says both, as `monitoring fees
save $5.00/month; the rest costs $4.00/month more`, instead of calling the
fees' saving a share of the total.

The recommendations claim a saving only where chunking makes it, and give it:

- The GREAT FIT and PERFECT FIT lines, for over 100,000 and over 1,000,000
  objects, appear only when the monitoring fees' saving shows as a cent or
  more a month: half a cent or more, or, when a side is a bound, a least of
  a cent or more. They say how much, as `PERFECT FIT: Large object count
  (2.0M objects) - chunking saves at least $4.50/month of monitoring fees`.
- The SMALL FILES WORKLOAD line gives the minimum size penalty chunking saves.
  In a class with no minimum, such as STANDARD, it says chunking reduces the
  object count.
- The minimum size PRIMARY SAVINGS line gives that saving as a share of the
  total, or, when it is more than the total, what the rest costs, as the
  fees' line does.

Before v0.54.0 the FIT lines promised `significant` and `massive monitoring
fee savings` of any large bucket, in STANDARD too, which charges no fee. The
SMALL FILES line said chunking `eliminates minimum size penalties` in any
class, and the PRIMARY SAVINGS line said small files cost `2-4x more`
([#2537](https://github.com/scttfrdmn/cargoship/issues/2537)).

A saving under half a cent reads `under $0.01` in Monthly Savings, the Savings
Breakdown and the recommendations. When a side is a bound and the least is
under a cent, it reads `at least a fraction of a cent`. Before v0.54.0 both
read `$0.00`, as if nothing were saved.

When a side is a bound (`At least` or `At most`), the savings, the reduction
and the Savings Breakdown are the least they can be, as `at least $9.17` and
`(at least 7.4% reduction)`. An increase is the most it can be, as
`(at most $0.02 more)`, and the payback period is the longest it can be,
`at most`, or `not known` when the least saving isn't positive. A bound is
rounded the way it errs: a lower bound down and an upper bound up, to the cent,
the tenth of a percent, or the payback's unit. So `at least $9.17` is $9.17 or
more, and `(at most $0.02 more)` is $0.02 or less. Above an `At least` line,
the current Storage Cost, Monitoring Fees, Total Monthly Cost and Annual Cost
are rounded down. Above an `At most` line, the projected total, Storage and
Monitoring fees are rounded up. The dashboard's `at least` current cost and
`at most` projected cost are rounded the same way. Request costs aren't bounds,
so they stay to the nearest. So the example's projection of $114.3544 reads
$114.36, and $123.53 less $114.36 is the `at least $9.17` saved. With contract
pricing, a rounded figure's net and contract savings are each rounded the way
it errs, and its list price is their sum. So all three are bounds, and they
add up.

## How analyze prices a bucket

For AWS, `analyze` prices every cost the way [`estimate`](/guides/cost/estimate)
does: live from the AWS Price List API first, CargoShip's built-in table second,
and net of your [contract pricing](/guides/cost/pricing#contract-pricing). See
[How CargoShip prices](/guides/cost/pricing) for the rules.

- **Live first.** It reads the bucket's region's prices from the Price List with
  the credentials `--profile` names (or the default chain), which need
  `pricing:GetProducts`. A price the Price List can't give comes from the
  built-in table, and stderr says so, once per storage class, component and
  reason, with the table's date:

  ```
  ⚠️  pricing: STANDARD_IA storage priced from CargoShip's built-in table (verified 2026-12-03, 0 days old): the AWS Price List API couldn't be reached (…)
  ```

  The `Prices:` line sums up where they came from. The INTELLIGENT_TIERING
  monitoring fee and DEEP_ARCHIVE GETs always come from the table.
- **Storage:** each class at its own price per GB-month, with every object
  billed at least the class's minimum size (128 KB in STANDARD_IA, ONEZONE_IA and
  GLACIER_IR). GLACIER and DEEP_ARCHIVE add 40 KB of overhead to every object,
  8 KB of it at STANDARD's price and 32 KB at the class's.
- **Monitoring:** the INTELLIGENT_TIERING fee, $0.0025 per 1,000 objects a month,
  for objects of 128 KB or more. AWS doesn't monitor smaller ones, so a bucket of
  small INTELLIGENT_TIERING objects pays no fee and shows no saving on it.
- **Each object by its size.** Since v0.54.0 the bucket's minimum and fee are
  billed on each object by its size, which the scan counts, not on all of a
  class's objects or none by their average size
  ([#2469](https://github.com/scttfrdmn/cargoship/issues/2469)). The projected
  chunks' sizes are modelled, so in those classes each chunk is billed the most
  S3 can bill it, and the output says `At most`. The saving is then the least it
  can be, `at least`, never more than S3 would give. KB here is 1,024 bytes, as
  AWS bills it.
- **A month's requests** are modelled as a GET of 10% of the objects, at each
  class's GET rate, and LISTs numbering 1% of the objects. S3 bills a LIST at
  STANDARD's PUT-tier rate, whatever the class of the objects it lists.
- **The one-time migration** is a GET of every object at its class's GET rate, and
  a PUT of every chunk at its class's PUT rate, the chunks split between the
  classes by their bytes. Reading GLACIER or DEEP_ARCHIVE objects needs a restore
  first, which `analyze` doesn't price: see [restoring](/guides/restoring).

### Contract pricing: list, net and savings

With `cost_control.pricing` set in your [config
file](/reference/configuration#cost-control-pricing), each AWS cost is the net
cost, with the list price and the savings beside it, as in `estimate`. With an
8% EDP on the bucket above, computed the same way:

```
   Storage Cost:         $105.70 net (list $114.89, savings $9.19)
   Monitoring Fees:      $6.90 net (list $7.50, savings $0.60)  (INTELLIGENT_TIERING)
   Request Costs:        $1.05 net (list $1.14, savings $0.09)  (estimated)

   Total Monthly Cost:  $113.65 net (list $123.53, savings $9.88)
   Annual Cost: $1363.80 net (list $1482.39, savings $118.59)
   Discounts applied: EDP
   Net is after your cost_control.pricing.
…
🎯 Monthly Savings:  at least $8.44 net ($9.17 at list prices) (at least 7.4% reduction)
💰 One-time Migration Cost:  $13.50 net (list $14.67, savings $1.17)
```

The CargoShip saving is the net current cost less the net projected one, and the
payback period uses the net figures too. Without contract pricing, list and net
are equal and the text shows only the cost.

The [dashboard](/reference/commands/diagnostics)'s Analyze view (`cargoship dashboard
s3://BUCKET/PREFIX`, then `a`) prices the same way. It is a full-screen view, so
instead of warnings on stderr it shows a `Prices:` line and each price taken from
the built-in table.

The savings comparison is shown by default; pass `--show-savings=false` to
suppress it and see only the current-cost breakdown.

## Sampling large buckets

Scanning millions of objects is slow. `--sampling` estimates the totals from a
subset instead of listing every object; tune the sample with `--sample-size`
(default 10,000):

```bash
cargoship analyze s3://my-bucket --sampling
cargoship analyze s3://my-bucket --sampling --sample-size 50000
```

`--sample-size` must be 1 or more, and applies only with `--sampling`; anything
else is a usage error (exit `2`). Before v0.52.0 a size without `--sampling` was
ignored, and one of 0 or less failed the scan.

Sampled runs label their figures as estimates and note the sample size. Use a
full scan for billing-grade numbers and sampling for a quick order-of-magnitude
read on a huge bucket.

## Non-AWS providers

Point `analyze` at an S3-compatible provider with `--provider` plus
`--endpoint-url`:

```bash
# Wasabi
cargoship analyze s3://my-bucket --provider wasabi \
  --endpoint-url https://s3.wasabisys.com

# Backblaze B2
cargoship analyze s3://my-bucket --provider b2 \
  --endpoint-url https://s3.us-west-002.backblazeb2.com

# MinIO (self-hosted)
cargoship analyze s3://my-bucket --provider minio \
  --endpoint-url https://minio.example.com
```

Supported `--provider` values are `aws` (default), `wasabi`, `b2`, `minio`, and
`custom`. A provider other than AWS is priced from CargoShip's own flat rates for
it. They aren't read from the provider, aren't dated, and may be out of date, so
check them against your bill. Contract pricing is with AWS, so it never changes
them, and `analyze` reads no AWS price for them. The `Prices:` line, and
`provider_rates` in the JSON, says which rates were used:

| `--provider` | Rates |
|--------------|-------|
| `wasabi` | $5.99 per TB-month; requests included |
| `b2` | $5.00 per TB-month; $0.004 per 1,000 GET, PUT and LIST requests |
| `minio` | $0: self-hosted, no cloud charges |
| `custom` | $0: CargoShip has no rates for it, so only the object counts and the chunk projection mean anything |

## Scripting

Emit machine-readable output with `--format json` and disable the live scan
progress with `--progress=false` (handy in CI logs):

```bash
cargoship analyze s3://my-bucket --format json --progress=false
```

Each cost keeps its name and holds the net cost. Beside it, a `*_list_net` object
gives `list_cost`, `net_cost` and `savings`, as in `estimate --format json`:

| Section | Fields |
|---------|--------|
| `current_costs` | `storage_cost_list_net`, `monitoring_fees_list_net`, `request_costs_list_net`, `total_monthly_cost_list_net`, `total_annual_cost_list_net`, `by_storage_class_list_net` |
| `projected_costs` | `storage_cost_list_net`, `monitoring_fees_list_net`, `request_costs_list_net`, `total_monthly_cost_list_net`, `total_annual_cost_list_net` |
| `savings` | `monthly_savings_list_net`, `annual_savings_list_net`: the CargoShip saving at list prices and net |
| `migration_cost` | `get_request_cost_list_net`, `put_request_cost_list_net`, `total_cost_list_net` |

At the top level, `discounts_applied` names the discounts and price overrides
that changed a price, `price_sources` gives each AWS price's source
(`aws_pricing_api`, `fallback_pricing`, or `custom_pricing` for a price
override), and `fallback_table_verified_on` the built-in table's date when any
price came from it. For another provider, `provider_rates` says how it was
priced instead. `projected_costs.per_object_at_most` is `true` when the chunks
are billed the most S3 can bill them, and `current_costs.per_object_at_least`
when the bucket's objects are billed the least, their sizes not counted
(#2469).

Other flags: `--region` (auto-detected from the bucket if omitted) and
`--profile` to select an AWS credentials profile.

## Best practices

::: tip
- **Start with `--sampling`** on huge buckets to get a fast estimate, then run a
  full scan on the ones worth migrating.
- **Analyze before you migrate** — the projected cost tells you whether
  re-archiving a bucket is worth the effort.
- **Use `--format json`** to track spend over time or feed a dashboard.
- **Set `--provider`/`--endpoint-url`** for non-AWS storage so it is priced with
  that provider's rates rather than AWS's, and check those rates against your bill.
:::

## See also

- [Estimating costs](/guides/cost/estimate) — estimate an upload before you run it.
- [Cost management & reporting](/guides/cost/management).
- [Lifecycle & storage classes](/guides/cost/lifecycle) — automate transitions to cut spend.
- Reference: [Cost, budget & alerts](/reference/commands/cost).
