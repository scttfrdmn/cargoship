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
source in `cost_estimate.price_sources` (`aws_pricing_api`, `fallback_pricing`, or
`custom_pricing` for a [price override](#contract-pricing)), and the table's date
in `cost_estimate.fallback_table_verified_on` when any price is the table's.

## Contract pricing

If you have negotiated prices with AWS, such as an Enterprise Discount Program
(EDP) or a Private Pricing Addendum (PPA), put them under `cost_control.pricing`
in your [config file](/reference/configuration#cost-control-pricing). Every cost
CargoShip estimates, records or enforces then shows three figures:

- **list**: AWS's published price, from the Price List API when it answers;
- **net**: the price after your contract pricing;
- **savings**: list less net.

Budgets are enforced on **net**. `estimate`, the budget gate of `upload`, `sync`,
`create upload`, `migrate`, `resume` and `ghostship run`, `cost estimate`,
`cost pricing`, `cost report`, `cost projects`, `cost project`, `budget status`
and the budget alerts all price through the same rules.

```yaml
cost_control:
  pricing:
    discounts:
      - name: EDP
        percent: 8
      - name: PPA archive
        percent: 15
        storage_classes: [GLACIER, DEEP_ARCHIVE]
        components: [storage, retrieval]
    price_overrides:
      DEEP_ARCHIVE:
        storage_per_gb_month: 0.0008
```

**Discounts** take `percent` off the list price. They apply one after another,
in the order listed: 8% and then 15% is 21.8% off, not 23%.

- `name` (required) identifies the discount. Estimates name the discounts that
  applied, and each cost record keeps their names. Two discounts can't share a
  name.
- `percent` (required) must be at least 0 and below 100.
- `storage_classes` limits the discount to those classes. Leave it out to cover
  every class.
- `components` limits the discount to parts of the bill: `storage`, `requests`,
  `retrieval`, `egress`, `monitoring`. Leave it out to cover all of them.
  Internet egress has no storage class, so a discount that names
  `storage_classes` can't name `egress`; give egress a discount of its own.

Because discounts apply to the live list price, they never go stale: when AWS
changes a price, the net price follows.

**Price overrides** are fixed negotiated rates, for a PPA that sets a price rather
than a percentage. Each is keyed by storage class:

| Key | Replaces |
|-----|----------|
| `storage_per_gb_month` | storage, USD per GB-month |
| `put_per_1000` | PUT, COPY, POST and LIST requests, USD per 1,000. S3 bills a LIST at STANDARD's rate whatever the class, so STANDARD's override prices every LIST |
| `get_per_1000` | GET and SELECT requests, USD per 1,000 |
| `retrieval_per_gb` | retrieval from an archive class, USD per GB, every tier (not the restore requests) |
| `monitoring_per_1000_objects` | the INTELLIGENT_TIERING monitoring fee, USD per 1,000 objects a month |

**An override is taken as already net, so no discount stacks on it.** The list
price beside it is still AWS's, so the savings show what the negotiated rate is
worth, and a rate that has fallen behind a later AWS price cut shows negative
savings. An overridden price is `custom_pricing` in `price_sources`, and
[`require_live_pricing`](/guides/cost/budgets#where-the-cost-estimate-s-prices-come-from)
doesn't refuse it, since the net price isn't the built-in table's.

### Egress waiver (GDEW)

AWS's **Global Data Egress Waiver** (GDEW) waives data transfer out to the
internet for qualifying research and education institutions. If your account is
covered, say so:

```yaml
cost_control:
  pricing:
    egress_waiver:
      program: gdew   # or none
      percent: 100    # the default: covered egress is waived in full
```

Internet egress is then priced at list (gross), net of the waiver
(gross × (1 − percent/100)), and the savings between, labelled
`waived under GDEW (applied at the payer account; credit expected next month)`.
That is the restore and browse estimate of
[data transfer out](/guides/restoring#glacier). An egress discount in
`discounts` applies first, the waiver after it.

- **AWS applies GDEW at the master payer (management) account,** as a credit on
  the next month's bill. The credit may not be allocated back to your account,
  so your own account's bill can still show the egress. CargoShip doesn't model
  the waiver's cap: it is set against the payer's total spend, which a linked
  account can't see.
- **Lower `percent`** (0 to 100) if your payer passes on only part of the credit.
- **CargoShip can't check eligibility.** The setting is your word that the
  account is covered. AWS's conditions include: at least 80% of the
  organisation's data egress goes over an approved National Research and
  Education Network (NREN); the accounts are institutional; the workloads run
  in an approved Region; and some kinds of egress are excluded. Check with your
  AWS account team.
- `program` is required, `gdew` or `none`; a `percent` outside 0 to 100 stops
  every command with exit `2`.

A value CargoShip can't use stops every command with exit `2`, naming the key: a
percent outside [0, 100), a missing name or percent, an unknown storage class or
component, a negative rate, or a value of the wrong type. An unknown key inside a
discount or an override is named on stderr, as any key CargoShip doesn't read.
CargoShip can't check your contract: the prices are applied because you said so.
Credits, such as research or promotional credits, are not discounts and aren't
modelled.

With contract pricing configured, the text output adds the list price and the
savings beside each figure. For 1 TB with the configuration above, priced from
the built-in table:

```
$ cargoship estimate ./data --storage-class deep-archive
💾 Monthly Storage Costs by Class (uncompressed size):
Storage Class         Monthly Net   Annual Net   Net per GB Monthly List      Savings
--------------------------------------------------------------------------------------
Standard                   $21.67      $260.01      $0.0212       $23.55        $1.88
…
Glacier                     $2.88       $34.59      $0.0028        $3.69        $0.80
Deep Archive                $0.82        $9.83      $0.0008        $1.01        $0.19  <- --storage-class

📈 Cost Summary (DEEP_ARCHIVE, uncompressed size):
Cost Type                               Net         List      Savings
-----------------------------------------------------------------------
Upload Cost (one-time)                $0.00        $0.00        $0.00
Monthly Storage (DEEP_ARCHIVE)        $0.82        $1.01        $0.19
Annual Storage (projected)            $9.83       $12.17        $2.33
   Discounts applied: EDP, PPA archive, cost_control.pricing.price_overrides.DEEP_ARCHIVE.storage_per_gb_month
   Net is after your cost_control.pricing; budgets are enforced on net.
```

GLACIER takes both discounts (8% then 15%); DEEP_ARCHIVE is the override's
$0.0008, with neither discount on top.

In `--format json`, each figure keeps its name and is now the net figure, and a
`*_list_net` object beside it holds `list_cost`, `net_cost` and `savings`:
`total_upload_cost_list_net`, `total_monthly_cost_list_net`,
`total_annual_cost_list_net` and `storage_costs_list_net` (by class), plus
`discounts_applied`. Without contract pricing, list and net are equal.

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
