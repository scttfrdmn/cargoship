# How CargoShip prices

Every dollar figure CargoShip prints is an **estimate**. That covers an
`estimate`, the budget gate's check before an upload, the cost recorded after
one, a restore's retrieval and data-transfer estimate, and `analyze`. CargoShip
computes each one from AWS's published prices and, if you set it, your contract
pricing. None of it is read from your AWS bill.

This page covers four things: where the prices come from, how contract pricing
and the egress waiver change them, which commands use which prices, and what
isn't modelled.

::: tip In short
- Prices are read **live** from the AWS Price List API when your credentials
  allow `pricing:GetProducts`. Otherwise they come from a **dated built-in
  table**, and stderr says so.
- With no `cost_control.pricing` in your config file, every figure is AWS's
  **list** price. That budgets conservatively.
- With contract pricing set, every figure is **net** of it, with the list price
  and the savings beside it. Budgets are enforced on net.
- An egress waiver (GDEW) changes only the data-transfer-out estimate of
  `restore` and `browse`. Budgets never count egress.
:::

## Where the prices come from

### Live, from the AWS Price List

By default CargoShip reads current list prices for the region it is pricing,
from the AWS Price List API. That needs credentials allowed
`pricing:GetProducts`, and network access to the Price List endpoint, which is
in us-east-1 whatever region you price. It reads four Price List services:

- **Amazon S3** (`AmazonS3`): storage and request prices for every class but
  DEEP_ARCHIVE, and GLACIER's requests.
- **Amazon S3 Glacier Deep Archive** (`AmazonS3GlacierDeepArchive`): DEEP_ARCHIVE
  storage and PUT prices. Amazon S3's own listing has only Deep Archive's staging
  charge, $0.021 per GB-month. Before v0.49.0, live pricing charged DEEP_ARCHIVE
  that rate, 21 times its $0.00099 (see [upgrading](/start/upgrading)).
- **AWS Data Transfer** (`AWSDataTransfer`): data transfer out to the internet.
- **Amazon Glacier** (`AmazonGlacier`): GLACIER PUTs, from the Glacier service's
  upload rate, which is the S3 GLACIER class's PUT rate too.

Each price is the **first tier** of its class: STANDARD's first 50 TB, for
example, and the first 10 TB of internet egress. CargoShip doesn't apply volume
tiers, so a very large month errs high, never low.

`restore` and `browse` wait at most 10 seconds for their data-transfer price, so
a network that reaches S3 but not the Price List, such as a VPC with only an S3
endpoint, doesn't hold up a restore.

### The built-in table

When a price can't be read live, CargoShip takes it from a built-in table, and
says so on stderr, once per run for each storage class, component and reason:

```
⚠️  pricing: STANDARD storage priced from CargoShip's built-in table (verified 2026-12-03, 4 days old): the AWS Price List API couldn't be reached (…)
⚠️  pricing: STANDARD requests priced from CargoShip's built-in table (verified 2026-12-03, 4 days old): the AWS Price List API couldn't be reached
```

The first warning for a reason carries the error; later ones leave it out.

The warning gives the reason:

- `--offline-pricing` is set (`estimate` only);
- the credentials aren't allowed `pricing:GetProducts`;
- the Price List couldn't be reached (no credentials, no network, a timeout);
- the Price List throttled or failed the request (throttling, a 5xx or 429);
- the AWS credentials were expired or not recognized (an expired session
  token or request, an unknown access key, a bad, incomplete or missing
  signature);
- the Price List rejected the request (any other error it answers with, such
  as a query it doesn't know);
- the Price List has no S3 prices for the region;
- the Price List doesn't list that price;
- the command doesn't read live prices;
- CargoShip doesn't read that price live. Retrieval (restore) prices and the
  INTELLIGENT_TIERING monitoring fee always come from the table.

INTELLIGENT_TIERING retrieval gets a note instead of a warning: S3 bills nothing
for it, including a restore from its archive tiers. The table's $0 is that price,
checked against the Price List on its own date:

```
ℹ️  pricing: INTELLIGENT_TIERING retrieval: no fee, verified 2026-12-04 against the AWS Price List; S3 bills no retrieval for it, a restore from its archive tiers included
```

The `verified` date is the day the table's prices were last checked against the
Price List. CargoShip's CI fails once that date is more than 90 days old, which
forces the table to be checked again. `estimate --format json` gives
each price's source in `cost_estimate.price_sources`: `aws_pricing_api`,
`fallback_pricing`, or `custom_pricing` for a [price override](#price-overrides).

**To get live prices**, allow `pricing:GetProducts` for the credentials
CargoShip uses (see [AWS setup](/start/aws-setup#minimal-iam-policy)). For a run
without credentials, such as a CI job, `estimate --offline-pricing` prices from
the table on purpose and skips the API.

### Refusing the table: `require_live_pricing`

By default the budget gate enforces a cost budget on whatever prices it has,
the table's included. If the cost estimate itself fails, the gate lets the
upload through, because the volume quota is the exact control. To refuse
instead, set:

```yaml
format_floor: v0.58
cost_control:
  require_live_pricing: true
```

When a cost budget applies (the project's, or the global ceiling), an `upload`,
`sync`, `create upload`, `migrate`, `resume` or `ghostship run` cycle whose
estimate takes any price from the table, or whose estimate fails, is then
refused with exit `1` before it writes anything:

```
Error: cost_control.require_live_pricing is set, and the budget check would take these prices from CargoShip's built-in table (verified 2026-12-03) rather than the AWS Price List: STANDARD storage: the AWS Price List API refused the request (pricing:GetProducts isn't allowed) (…); allow pricing:GetProducts for these credentials, or pass --ignore-budget to skip the budget check
```

- A project with only a volume quota isn't affected: there's no cost to check.
- The INTELLIGENT_TIERING monitoring fee doesn't count. No Price List CargoShip
  reads gives it, so it would refuse every such upload.
- A [price override](#price-overrides) doesn't count either, because the net
  price isn't the table's.
- A value other than `true` or `false` stops every command with exit `2`.

It affects only the budget gate. `estimate`, `analyze` and the rest still
price from the table, with the warning.

## Contract pricing

If you have negotiated prices with AWS, such as an Enterprise Discount Program
(EDP) or a Private Pricing Addendum (PPA), put them under
`cost_control.pricing` in your [config file](/guides/config/files). Every cost
CargoShip estimates, records or enforces then has three figures:

- **list**: AWS's published price, live when the Price List answers;
- **net**: the price after your contract pricing;
- **savings**: list less net.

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

Without `cost_control.pricing`, list and net are equal, and the text output shows
only the cost. Ask your cloud or procurement office for the percentages and
rates: CargoShip can't check your contract, and applies the prices because you
said so.

[`examples/cargoship-pricing.yaml`](https://github.com/scttfrdmn/cargoship/blob/main/examples/cargoship-pricing.yaml)
is a commented file to start from. It has a shared budget store,
`require_live_pricing`, these discounts and an override, and a GDEW waiver, and
only keys the CLI reads.

### Discounts

A discount takes `percent` off the list price. Discounts apply one after
another, in the order listed: 8% and then 15% is 21.8% off, not 23%.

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

### Price overrides

An override is a fixed negotiated rate, for a PPA that sets a price rather than
a percentage. Each is keyed by storage class:

| Key | Replaces |
|-----|----------|
| `storage_per_gb_month` | storage, USD per GB-month |
| `put_per_1000` | PUT, COPY, POST and LIST requests, USD per 1,000. S3 bills a LIST at STANDARD's rate whatever the class, so STANDARD's override prices every LIST |
| `get_per_1000` | GET and SELECT requests, USD per 1,000 |
| `retrieval_per_gb` | retrieval from an archive class, USD per GB, every tier (not the restore requests) |
| `monitoring_per_1000_objects` | the INTELLIGENT_TIERING monitoring fee, USD per 1,000 objects a month |

**An override is taken as already net, so no discount stacks on it.** The list
price beside it is still AWS's, so the savings show what the negotiated rate is
worth. A rate that has fallen behind a later AWS price cut shows negative
savings.

### Egress waiver (GDEW)

AWS's **Global Data Egress Waiver** (GDEW) waives data transfer out to the
internet for qualifying research and education institutions. If your account is
covered, say so:

```yaml
format_floor: v0.58
cost_control:
  pricing:
    egress_waiver:
      program: gdew   # or none
      percent: 100    # the default: covered egress is waived in full
```

Internet egress is then priced at list (gross), net of the waiver
(gross × (1 − percent/100)), and the savings between, labelled
`waived under GDEW (applied at the payer account; credit expected next month)`.
An egress discount in `discounts` applies first, the waiver after it.

- **It changes only one figure:** the [data transfer out](/guides/restoring#glacier)
  estimate of `restore` and `browse`. Budgets count uploads, and an upload into
  S3 transfers nothing billable, so the waiver never changes a budget.
- **AWS applies GDEW at the master payer (management) account,** as a credit on
  the next month's bill. The credit may not be allocated back to your account, so
  your own account's bill can still show the egress.
- **CargoShip doesn't model the waiver's cap.** It is set against the payer's
  total spend, which a linked account can't see.
- **Lower `percent`** (0 to 100) if your payer passes on only part of the credit.
- **CargoShip can't check eligibility.** The setting is your word that the account
  is covered. AWS's conditions include: at least 80% of the organisation's data
  egress goes over an approved National Research and Education Network (NREN);
  the accounts are institutional; the workloads run in an approved Region; and
  some kinds of egress are excluded. Check with your AWS account team.
- `program` is required, `gdew` or `none`.

### Values CargoShip can't use

A value CargoShip can't use stops every command with exit `2`, naming the key:

- a percent outside [0, 100), or, for the waiver, outside 0 to 100;
- a missing name or percent;
- an unknown storage class or component;
- a negative rate;
- a value of the wrong type;
- a key CargoShip doesn't read, in `cost_control.pricing`, a discount, an
  override or `egress_waiver` (a misspelled `storage_classes`, say).

Before v0.57.0 such a key was dropped, and only `config --validate` named it
([#3022](https://github.com/scttfrdmn/cargoship/issues/3022)). So a discount
whose `storage_classes` was misspelled applied to every class, and the budget
gate counted less than the file said. The older discount keys under
`cost_control.pricing` (`global_discount`, `service_discounts`, `custom_pricing`,
and the rest) were never read, and neither are `use_aws_pricing_api`, `currency`
and `pricing_cache_duration`, the `cargoship-cost` tool's keys. Since v0.58.0
each is refused like any other key the section doesn't take; before, each run
only named them ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)).
See
[`cost_control.pricing`](/reference/configuration#cost-control-pricing) for the
full schema.

## Research institutions (EDP, PPA, GDEW)

- **Leave `cost_control.pricing` unset** and every CargoShip figure is AWS's list
  price. Budgets are then conservative: your real storage bill is lower than what
  they count.
- **Set your EDP or PPA** under `discounts` or `price_overrides` to budget on what
  you actually pay. Changing them later doesn't reprice records already written:
  each keeps the prices it was recorded at. The accrual ledger's open entries
  take the change from the next `budget reconcile --apply` on, never before it
  ([re-pricing](/guides/cost/budgets#re-pricing)).
- **GDEW changes only the restore and browse data-transfer estimate,** because
  budgets never count egress or retrieval. The credit lands on the payer account,
  a month later.
- **Ask your cloud office** for the percentages, and whether the payer passes the
  GDEW credit on in full.

## Which commands use which prices

| Command | Prices from | Contract pricing | Shows |
|---|---|---|---|
| `estimate` | The Price List, else the table; `--offline-pricing`: the table | Applied | Net, with list and savings beside when `cost_control.pricing` is set |
| The budget gate of `upload`, `sync`, `create upload`, `migrate`, `resume` and `ghostship run` | The Price List, else the table; with [`require_live_pricing`](#refusing-the-table-require-live-pricing), refuses the table | Applied; enforced on net | Records list, net and the discount names |
| `budget status`, `cost report`, `cost projects`, `cost project`, the budget alerts | The recorded figures, as priced when each upload was recorded | As recorded | Net, with list and savings |
| `cost estimate`, `cost pricing` | The Price List, else the table | Applied | Net, with list and savings |
| `analyze`, the dashboard's Analyze view | The Price List for the bucket's region, else the table | Applied | Net, with list and savings |
| `restore`, `browse`: retrieval | The table (retrieval prices aren't read live) | Applied (`retrieval`, `retrieval_per_gb`) | Net, with list and savings |
| `restore`, `browse`: data transfer out | The Price List (10 seconds at most), else the table | Applied, then the egress waiver | Net, with list and savings |
| `cost benchmark-compare` | The Price List, else the table | Applied (storage and PUT requests; before v0.51.0, not applied) | Net |
| `cost upload` | The Price List, else the table, in the class each object is stored in (read with `HeadObject`) | Applied | Net, with list and savings beside when `cost_control.pricing` is set |
| `migrate --dry-run` | The Price List, else the table, in `--storage-class` | Applied | Net |
| `lifecycle --estimate-size` (writes nothing) | The Price List for the bucket's region, else the table, in STANDARD and the template's last class, at the most the objects can cost there; INTELLIGENT_TIERING's monitoring fee from the table (both since v0.54.0) | Applied | Net, with list and savings beside when `cost_control.pricing` is set |

To plan an upload of a directory, use `estimate`. `cost estimate --size` prices a
size you give it instead, uncompressed: compression isn't modelled. Give it the
number of objects the upload stores with `--objects` (one per file for a direct
upload, one per chunk otherwise); without it, it assumes one per 100 MiB and
says so (`objects_assumed` in `--json`). The size must be at least one byte
and less than 8388608 TB (2^63 bytes). A size of zero or less, `NaN`, `Inf` or
one outside that range is a usage error, exit 2. Before v0.56.0 a negative size was priced as a
negative cost, and exited 0.

`cost estimate` gives what the data costs each month apart from what its upload
costs once. **Monthly Cost** is the storage and INTELLIGENT_TIERING's monitoring
fee, a month. **One-Time Cost** is the upload's requests and its data transfer
in, which is free. **First Month** is the two together, which is how the
[spend recorded](#what-spend-means) after an upload is figured. In `--json` they
are `monthly_cost`, `one_time_cost` and `total_cost`, each with its
`_list_net`. A cost budget is charged neither figure: its gate charges the
storage to the end of the budget's window, and the requests once (see
[The budget gate](/guides/cost/budgets#the-budget-gate)). Before v0.54.0 the
text gave the first month as `Total Cost: $X/month`, and so added the upload's
requests to every month: 1 GiB in 1,048,576 objects in STANDARD read
`$5.2659/month`, where its storage is $0.0230 a month and the $5.2429 of PUTs
is paid once ([#2546](https://github.com/scttfrdmn/cargoship/issues/2546)).

## What spend means

The spend CargoShip records is the estimate made when an upload, sync or
fleet cycle completes: **one month's storage** of the bytes S3 stores of it,
plus its requests, recorded once. The bytes S3 stores are a chunked upload's
archives, compressed, and a direct upload's files as they are. Before v0.52.0
it was priced on the size **before compression**, so for data that compresses
it was high ([#1702](https://github.com/scttfrdmn/cargoship/issues/1702)); the
records written before then keep that size. The
[volume quota](/guides/cost/budgets#the-dual-control-model) still
counts the size before compression. The cost is priced in the
storage class the upload asked for. With `--auto-tier`, which class each chunk
lands in isn't known until it is uploaded, so the budget gate prices the upload
in the class the tiers can reach under `--tier-max` that costs the most in the
budget's window. The cost recorded
afterwards is priced in the classes the objects were stored in: one record for
each class, at that class's rate, for the bytes and objects stored in it. Before
v0.51.0 the whole upload was recorded as STANDARD
([#1497](https://github.com/scttfrdmn/cargoship/issues/1497)), so for cold data
it was high. Later months of storage aren't added to the records, so the recorded spend is
roughly the first month's cost of the data you upload, not its ongoing bill.
Since v0.52.0 a cost budget isn't enforced on it: the accrual ledger books every
month of storage, and the budget gate projects the budget's window from it
([The budget gate](/guides/cost/budgets#the-budget-gate),
[#1444](https://github.com/scttfrdmn/cargoship/issues/1444)).

Changing your contract pricing doesn't reprice records already written, and
deleting an upload doesn't lower its recorded spend.

### How an upload is priced

The budget gate and the recorded cost price the objects the upload stores (each
chunk, or each file of a direct upload) as S3 bills them, as far as their
number and total size tell (see below):

- **Storage**: at least the class's minimum billable size (128 KB in
  STANDARD_IA, ONEZONE_IA and GLACIER_IR). GLACIER and DEEP_ARCHIVE add 40 KB to
  every object: 32 KB at the class's price and 8 KB at STANDARD's, so an archive
  upload also reads STANDARD's storage price. Before v0.51.0 the gate billed the
  40 KB as a minimum size, all at the class's price, so small archive objects
  were priced low.
- **Requests**: one PUT for an object under 16 MiB. A larger one is a multipart
  upload: a create, one part per 64 MiB, and a complete. DEEP_ARCHIVE bills the
  create and the parts at a tenth of its PUT price (the Price List's
  `UploadPart`); every other class bills them as PUTs. Before v0.51.0 the gate
  counted one PUT per 100 MB.
- **Monitoring**: in INTELLIGENT_TIERING, the monthly fee for each object of
  128 KB or more.

The 128 KB minimum and the monitoring fee depend on each object's size. Since
v0.53.0 an upload records how many of its objects are under 128 KB, and their
bytes, where CargoShip knows each object's size
([#2198](https://github.com/scttfrdmn/cargoship/issues/2198)). The upload is
then billed as S3 bills it: each object at no less than the minimum, and the
fee on each object of 128 KB or more. CargoShip knows each object's size in
these cases:

- The cost recorded after an `upload`, `create upload`, `sync`, `resume` or
  `ghostship run` cycle, of the chunks or direct files the run stored. It
  doesn't know them where what S3 stores of an object is an estimate, or where
  the record counts objects the run didn't size: chunks a resume found stored
  without a size, or objects a resume couldn't delete.
- Since v0.54.0, the objects a resume deleted that a stopped run stored: what
  its sweep deleted, at the size S3 lists each at, and what it left out of its
  manifest and deleted, where it knows each one's size. Their early deletion
  is booked at the minimum too
  ([#2275](https://github.com/scttfrdmn/cargoship/issues/2275)).
- Since v0.54.0, the cost recorded after a `migrate`, of the chunks it stored.
- Since v0.54.0, an upload recorded from its manifest, which a run found
  stored and nothing recorded: the manifest gives each direct file's size,
  and each chunk's where it proves it.
- Since v0.54.0, an entry `budget reconcile` opens from a listing for the
  whole of an upload's data in a class: the listing gives each object's size.
- The budget gate, for a direct upload: the scan gives each file's size.
- What a refused run left stored, which the listing sizes.

An entry with these sizes keeps them when part of it is deleted, by a
`delete`, a `dataset prune`, a `scuttle` or a `balance`, or when `budget
reconcile` corrects it. What is left is billed as if as many of its small
objects as can be are among it, which errs high. What is left is what a
listing found, though, and a listing can hold objects the entry didn't
record: copies a direct upload before v0.44.0 left, which the budget doesn't
count, objects a lifecycle rule moved into the class, or balance chunks no
entry holds. So since v0.54.0 the INTELLIGENT_TIERING monitoring fee on what
is left is charged on as many objects as the bytes can hold, which errs high
too. v0.53.0 took what was left to be part of what the entry recorded, which
could bill the fee low: from 990 objects of 4 KiB and 10 of 1 MiB, a delete
of the 990 that left 4 legacy copies of 200 KB beside the 10 was billed the
fee on 10 objects, where S3 bills 14
([#2275](https://github.com/scttfrdmn/cargoship/issues/2275)). This applies
to the entries v0.53.0 recorded too: the days since such a close that the
ledger hasn't yet settled into the project's history are re-priced up, and
the months it has settled are unchanged, but where a re-pricing replays
them, as a provisional entry's does. A v0.53.0 machine that shares the
budget store bills those days the fee on fewer objects, so the two report
different spend for them until every machine is upgraded.

Elsewhere CargoShip knows only how many objects there are and their total:

- the gate for a chunked upload, whose chunks aren't cut until it runs;
- the stored and remaining parts of a resume, at the gate of `cargoship
  resume`, `upload --resume` and `create upload --resume`: the state counts
  the files the stopped runs stored, but doesn't say which, so neither part's
  sizes are known;
- an entry `budget reconcile` opens for part of a class's data: a balance's
  chunks, or the rest of the class once they are taken out, since the listing
  doesn't count their small objects apart;
- entries recorded before v0.53.0, and, before v0.54.0, those of the cases
  above;
- `cost estimate`.

In those cases:

- **The 128 KB minimum is applied to the average object size**, which errs low
  when small and large objects mix. 900 objects of 4 KB and 100 of 5 MB, in
  STANDARD_IA, are billed about 18% low: the average, 515 KB, is over the
  minimum, so none of the 900 is billed at 128 KB. Before v0.53.0 every direct
  upload was billed this way, and direct uploads store one object per file. A
  chunked upload's chunks are mostly large.
- **The monitoring fee is charged on as many objects as the bytes can hold at
  128 KB each**, and at most on all of them, which errs high. Before v0.53.0
  it was charged on all of them or none, by their average size, which erred
  either way.

The cost recorded after an upload is priced on the objects it stored. Before
it, the gate knows a direct upload's objects (one per file); a chunked upload's
chunks aren't counted until it runs, so the gate assumes one object per
100 MiB. `cost estimate` takes the count as `--objects`, and without it assumes
the same. (So does `cargoship-cost -objects`, an internal tool built from
`cmd/cargoship-cost` that the releases don't ship.)

## What isn't modelled

- **Compression, before an upload.** `estimate` and the budget gate price the
  uncompressed size, since what S3 will store isn't known until the upload
  runs, so for compressible data the bill is lower. The cost recorded after
  it, and the accrual ledger, price what S3 stores, compressed (since
  v0.52.0). See [Compression](/guides/features/compression).
- **Volume tiers.** Every price is the first tier. Over 10 TB of egress in a
  month, for example, the estimate is high: 100 TB costs about $7,990 by the
  tiers, $9,216 at the first tier's $0.09.
- **The free 100 GB a month of data transfer out** isn't subtracted.
- **Credits**, such as research or promotional credits, aren't discounts and
  aren't modelled.
- **The GDEW cap**, set against the payer account's total spend.
- **Ongoing storage and minimum storage durations** in a budget (see
  [What spend means](#what-spend-means)).
- **KMS requests, NAT gateway processing and leftovers** such as unfinished
  multipart uploads. See [what you pay for](/intro/costs-and-safety#what-you-pay-for).
- **Anything outside CargoShip**: other tools' requests, retrieval and egress done
  by hand, and storage you already had.

## Reconciling with your AWS bill

CargoShip's figures and your bill will differ. To compare them:

1. **Match the region and the price.** If CargoShip warned that it used the
   built-in table, its prices may be a little behind AWS's. Allow
   `pricing:GetProducts` and price again.
2. **Allow for compression.** The bill charges the stored (compressed) bytes.
   Since v0.52.0 so does the spend CargoShip records, and its accrual ledger;
   a record written before then priced the bytes before compression.
   `cargoship info` shows an upload's Total Size beside its Compressed Size.
3. **Allow for time.** A recorded upload counts one month of storage, once. The
   bill charges storage every month it is kept.
4. **Look at the payer account** for EDP, PPA and GDEW credits, which may not be
   allocated back to a linked account.
5. **Use AWS Cost Explorer** (filter by service, Amazon S3, and by bucket tag if
   you tag buckets) for the actual charges. CargoShip doesn't read Cost Explorer.

## See also

- [Estimating costs](/guides/cost/estimate): `estimate`'s output, with and without
  contract pricing.
- [Budgets & volume quotas](/guides/cost/budgets): what the gate enforces.
- [Restoring files](/guides/restoring#glacier): retrieval and data-transfer
  estimates.
- [Configuration schema](/reference/configuration#cost-control-pricing): every
  `cost_control.pricing` key.
