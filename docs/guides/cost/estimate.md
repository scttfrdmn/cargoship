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
see [what you pay for](/intro/costs-and-safety#what-you-pay-for).
Intelligent-Tiering is priced at its Frequent Access tier, STANDARD's price,
which is the most it costs: objects S3 moves to its colder tiers cost less, and
its archive tiers aren't modelled. The output says so under the class table. The
[comparison](#compare-naive-upload-vs-cargoship) below and the
[budget gate](/guides/cost/budgets) do apply the per-object rules, so for many
small files in an IA or Glacier class the gate can count more than this headline.
Where the prices come from is on [How CargoShip prices](/guides/cost/pricing). For
the full flag list, see the [cost command reference](/reference/commands/cost).

### What it prices: the objects upload would store

`estimate` asks the upload pipeline what `upload`, with its defaults, would
store, and prices and times each object:

- **A chunked upload**: the chunks the pipeline's scanner packs the files into.
  Each chunk under 16 MiB is one PUT. A larger one is a multipart upload: a
  create, one part per 64 MiB, and a complete. DEEP_ARCHIVE bills the create
  and the parts at a tenth of its PUT price.
- **A [direct upload](/intro/how-it-works#small-uploads-direct-mode)** (a small
  tree): the files, one object and one PUT each.

The headline request cost is the sum of those requests. The text output gives
the count (`Request Costs: … (one-time, N requests)`), and the JSON gives
`cost_estimate.upload_requests`. `Objects:` under Analysis Details, and
`archive_count` and `upload_mode` in JSON, say what was priced. The
estimated duration covers every object.

Before v0.51.0 the whole tree was priced as one archive, so the upload cost was
one PUT whatever the tree, and the duration was that one archive's. A tree with
a name that isn't valid UTF-8 is now refused, as `upload` refuses it.

## Compare naive upload vs. CargoShip

The most useful thing `estimate` does is show what CargoShip's chunking saves you
versus uploading files as-is:

```bash
cargoship estimate ./my-data --show-comparison
```

This compares a "naive" upload (one S3 object per file) with CargoShip's
`tar.zst` chunks, as many as upload would pack the files into, each sent with
the requests above. Both sides use the uncompressed size. A small tree that `upload` would store as a
[direct upload](/intro/how-it-works#small-uploads-direct-mode), one object per
file, is priced that way: no savings, plus what `--direct-upload=false` would
cost. For datasets with many small files, the difference in
**request costs** alone is often dramatic: thousands of PUT requests collapse
into a handful of chunk uploads.

Unlike the headline estimate, the comparison applies the per-object rules that
make small files expensive. KB, MB and GB here are binary units, as AWS bills
them: 1,024 bytes, 2^20 bytes and 2^30 bytes. STANDARD_IA, ONEZONE_IA and
GLACIER_IR bill each object at 128 KB or more. GLACIER and DEEP_ARCHIVE add
40 KB to every object, 8 KB of it at STANDARD's price and 32 KB at the class's,
and the comparison counts it for the files and the chunks alike. In
INTELLIGENT_TIERING, objects of 128 KB or more pay a monitoring fee of $0.0025
per 1,000 objects a month. Since v0.54.0 the comparison bills each file and
chunk by its size, from the scan
([#2444](https://github.com/scttfrdmn/cargoship/issues/2444),
[#2469](https://github.com/scttfrdmn/cargoship/issues/2469)). Before, it billed
the minimum and charged the fee on all of a side's objects or none, by their
average size. Take 1,000 files of 4 KB beside 10 of 10 MB, which average about
105 KB. In STANDARD_IA, ONEZONE_IA or GLACIER_IR, all 1,010 were billed at
128 KB, where S3 bills only the 1,000 at 128 KB and the 10 at their size. In
INTELLIGENT_TIERING, none paid the monitoring fee, where S3 charges it on the
10.

The upload's requests are paid once, and storage and monitoring every month,
so the comparison keeps them apart. Each side's First-Year Cost is 12 months
and the one-time requests. Total Monthly Savings is the saving each month in
storage and monitoring, with no upload in it, and Annual Savings is the first
year's, 12 months and the upload's saving once, then what each year after
saves:

```
🎯 Total Monthly Savings:  $0.00
📅 Annual Savings:         $0.25 the first year (82.5% reduction), then $0.00 a year
```

That is 50,000 files of 4 KiB in STANDARD, which bills no minimum size: the
chunks save $0.25 of PUTs once, and nothing a month. Before v0.54.0 the
monthly savings had the upload's saving in them, and the annual savings were
12 of those, so the upload was saved 12 times: this tree read `$0.25 (98.2%
reduction)` a month and `$3.00` a year
([#2522](https://github.com/scttfrdmn/cargoship/issues/2522)). Each side's
"Total Cost", its month and its upload, was given as a cost a month. When the
chunks' upload costs more, as it can for a tree of large files, each chunk a
multipart upload of several requests where a file is one PUT, the breakdown
shows a `PUT Request Cost Increase` line. In JSON, `total_monthly_savings` is
the monthly saving, `annual_savings` the first year's, and
`savings_percentage` the first year's saving as a percentage of the naive
first-year cost.

The request count beside a PUT line is what the chunks save, or how many more
they need. In DEEP_ARCHIVE a chunk's multipart create and parts are priced at
a tenth of a PUT, so chunks can need more requests and still cost less: 100
files of 100 MiB in 25 chunks read `under $0.01 (one-time, 125 more
requests, at a lower price)`. Before v0.54.0 that was `-125 requests
reduced`. The GET and LIST lines are of an access pattern the comparison
assumes, a tenth of the objects read and each listed once a month, so the
totals leave them out, and a line under them says so
([#2537](https://github.com/scttfrdmn/cargoship/issues/2537)).

A saving under half a cent reads `under $0.01`, on the breakdown's lines and
the totals alike, where it read `$0.00` as if nothing were saved. When the
sizes aren't known, and the least the chunks save is under a cent, it reads
`at least a fraction of a cent`. When each year after the first costs under a
cent more, the Annual Savings line ends `then an increase of under $0.01 a
year`.

Each line shows its reduction as a percentage of the naive cost it saves on,
the month's or the first year's, as `analyze` does: `100.0%` only when the
chunks cost nothing, and a reduction that would read `0.0%` to its first
significant digit, as `0.04%`. When the chunks would cost more, it shows the
increase instead, as `-$0.20 (+$0.20, an increase)`, or `(an increase of under
$0.01)`. A tree that costs nothing either way shows no percentage. Before
v0.54.0 it printed a negative "reduction", as `$-0.12 (-10.9% reduction)`.

The Key Benefits lines about PUT requests and INTELLIGENT_TIERING monitoring
fees give the comparison's own figures: how many fewer PUTs the chunks need, as
a percentage, and what the chunks save in monitoring fees a month. Neither
appears when chunking doesn't save it. Files under 128 KB pay no monitoring fee,
so chunks that do can raise the fees. Both percentages read as Total Monthly
Savings' does, so 99.95% fewer PUTs shows as `99.9%`, and 9 fewer of 20,010 as
`0.04%`. A monitoring-fee saving under half a cent a month shows as `under
$0.01/month`; when the sizes aren't known and the least it can be is under a
cent, the line gives no amount. The lines that say how much of the cost
chunking saves, as `saves >75% of this workload's first-year cost`, and the
`First-year savings` line, are of the first year. Before v0.54.0 they said
`cost savings` and `Annual savings`, of the figures that saved the upload 12
times.

The small-files line names the class's own charge for small objects:
STANDARD_IA, ONEZONE_IA and GLACIER_IR bill each object at least 128 KB, and
GLACIER and DEEP_ARCHIVE add 40 KB to each one. It appears only for those
classes, when the files average under 128 KB and chunking saves storage.
STANDARD and INTELLIGENT_TIERING bill no minimum size, so it doesn't appear for
them. Before v0.54.0 it said "chunking eliminates 4x minimum size penalty on
archive tiers" of small files in any class.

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
| `INTELLIGENT_TIERING` | Unknown / mixed access | Auto-tiers; priced at its Frequent Access tier, the most it costs |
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
A price it can't read live comes from CargoShip's built-in table, and stderr says
so, once per run for each storage class and component (storage, requests,
egress, ...), with the reason and the table's age:

```
⚠️  pricing: STANDARD storage priced from CargoShip's built-in table (verified 2026-12-03, 4 days old): the AWS Price List API couldn't be reached (…)
```

[How CargoShip prices](/guides/cost/pricing#where-the-prices-come-from) lists the
Price List services it reads, the reasons a price comes from the table, and the
prices that always do. For a run without credentials, or to skip the API, price
from the table directly:

```bash
cargoship estimate ./my-data --offline-pricing
```

`--real-time-pricing` is deprecated: live pricing is the default. It still works,
and `--real-time-pricing=false` still prices from the table. Passing it with
`--offline-pricing` is a usage error (exit 2).

`--format json` gives each price's source in `cost_estimate.price_sources`
(`aws_pricing_api`, `fallback_pricing`, or `custom_pricing` for a
[price override](/guides/cost/pricing#price-overrides)), and the table's date in
`cost_estimate.fallback_table_verified_on` when any price is the table's.

## Contract pricing

If you have negotiated prices with AWS, such as an EDP or a PPA, put them under
`cost_control.pricing` in your config file. `estimate` then prices every figure
net of them, as the budget gate does. The rules for discounts, price overrides
and the GDEW egress waiver are on
[How CargoShip prices](/guides/cost/pricing#contract-pricing). With this
configuration:

```yaml
format_floor: v0.58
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

the text output adds the list price and the savings beside each figure. For 1 TB,
priced from the built-in table:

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

A tree with no files to store, such as an empty directory, gives a document
whose `cost_estimate` is all zeros (`archive_count` `0`, every cost `0`), with
`size_basis` and no other sections, and "No files found to archive" on stderr.
It exits `0`. Before v0.54.0
([#2320](https://github.com/scttfrdmn/cargoship/issues/2320)) stdout was empty,
which a JSON reader fails on.

## Other options

- `--region` — region for pricing (default: `AWS_REGION` or the profile, else the config file's `aws.region`, else `us-east-1`); match your target bucket.
- `--bandwidth` — your link's bandwidth in MB/s, to model upload time. Nothing is
  measured: without it the estimated duration assumes 5 MB/s and says so, and no
  network condition is shown (`network_condition` is `not measured` in JSON).
  Before v0.51.0 the help said `0` auto-detects, and the output showed
  "Network Condition: poor" and "Confidence Level: 0%" for a link nothing had
  measured. Before v0.52.0 the upload optimization's reasoning still began "Based
  on poor network conditions (0.0 MB/s avg)"; without `--bandwidth` it now says
  there was no network measurement. A negative or NaN `--bandwidth`, or a
  negative `--max-prefixes`, is a usage error (exit `2`); they read as not set.
- `--show-recommendations` / `--show-parallel` / `--show-upload-optimization` — on by
  default; each adds an advisory section (storage-class picks, parallel-upload
  tuning, chunk sizing). Disable any you don't want in scripted output. With
  `--format json`, `--show-recommendations=false` leaves `cost_estimate.recommendations`
  empty (`[]`), as the table leaves out its section; before v0.55.0 the JSON held them
  ([#2621](https://github.com/scttfrdmn/cargoship/issues/2621)).
- `--max-prefixes` — a cap on the prefix count the parallel upload analysis
  recommends (`recommended_prefixes` in JSON), and on the concurrency it recommends
  with it; `0`, the default, is no cap. Before v0.55.0 it was ignored
  ([#2621](https://github.com/scttfrdmn/cargoship/issues/2621)).

## Best practices

::: tip
- **Always estimate before a first large upload** — it's free and takes seconds.
- **Lead with `--show-comparison`** so stakeholders see the request-count win from
  chunking. Its chunks are the ones upload would make with its defaults; flags
  that change them, such as `--auto-tier` with tier-aware chunking, aren't
  modelled.
- **Set `--region` to your bucket's region** — pricing varies by region.
- **Use `--offline-pricing` where there are no AWS credentials**, such as a CI
  job or a laptop that isn't signed in.
- **Feed estimates into budgets**: size a project budget from the estimate, then
  enforce it — see [Budgets & volume quotas](/guides/cost/budgets).
:::

## See also

- [How CargoShip prices](/guides/cost/pricing) — live prices, the built-in table, contract pricing and GDEW.
- [Cost management & reporting](/guides/cost/management) — track actual spend after uploading.
- [Budgets & volume quotas](/guides/cost/budgets) — turn an estimate into an enforced limit.
- [Lifecycle & storage classes](/guides/cost/lifecycle) — reduce storage cost over time.
- Reference: [Cost, budget & alerts commands](/reference/commands/cost).
