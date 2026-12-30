# Budgets & volume quotas

Budgets turn cost tracking into cost *control*. CargoShip enforces two
independent limits per project — a **cost budget** in USD and a **volume quota**
in GB — and refuses an `upload`, `create upload`, `migrate`, `sync`, `resume` or
`ghostship run` cycle before it writes anything if it would exceed either one.
Nothing is uploaded and no storage charges are incurred for a refused run.
(`migrate` checks once it has downloaded and extracted the archive, the first
point at which it knows the size it would store.)

A cost budget is checked against CargoShip's own **estimate** of what its
[window](#budget-windows) will cost with the upload: what the
[accrual ledger](#the-accrual-ledger) has accrued in the window, the data stored
now kept to the window's end, and the upload kept to it, with its requests (see
[The budget gate](#the-budget-gate)). Before v0.52.0 it was checked against the
spend recorded when each upload, sync or fleet cycle completed: one month's
storage of what it stored, plus its requests (what the records still hold).
Since v0.52.0 both price storage on what S3 stores, a chunked upload's
compressed archives, where CargoShip knows it; before, they priced the files'
size before compression
([#1702](https://github.com/scttfrdmn/cargoship/issues/1702)). Where it
doesn't know it, for a chunk an older run stored without recording its size,
or a multipart upload a resume left open, the upload is still priced on the
files' size until `cargoship budget reconcile --apply` measures it. Records
written by v0.51.1 or earlier keep their raw size, and so do the accrual
entries built from them, until reconcile measures them. Both are at AWS list prices, or net of your
[contract pricing](/guides/cost/pricing#contract-pricing) when
`cost_control.pricing` is set; budgets are enforced on the net figure. Neither is
your AWS bill: retrieval, data transfer out, requests made by other tools, and
anything else outside CargoShip aren't counted. See
[What spend means](/guides/cost/pricing#what-spend-means), and
[How an upload is priced](/guides/cost/pricing#how-an-upload-is-priced) for the
per-object charges: the minimum sizes, the archive classes' 40 KB, the requests
and the monitoring fee. INTELLIGENT_TIERING is priced at its Frequent Access
tier, STANDARD's price, which is the most it costs: objects S3 moves to its
colder tiers cost less, and its archive tiers aren't modelled, so spend in it
is an upper bound ([#2444](https://github.com/scttfrdmn/cargoship/issues/2444)).

This is the canonical budget page. For the analytics behind budgets (forecasts,
burn rate, exhaustion prediction) see [Cost management](/guides/cost/management);
for getting notified when limits approach, see [Alerts](/guides/cost/alerts).

::: tip Two commands, one system
`cargoship budget …` and `cargoship cost budget …` are the same subcommand tree
exposed under two names. Use whichever reads better in your workflow.
:::

## Quick start

```bash
# Set a $5000 cost budget for a grant's year, and a 2000 GB volume quota
cargoship budget set genomics-2026 --cost 5000 --volume 2000 \
  --period fixed --start 2026-07-01 --end 2027-06-30

# Check where it stands
cargoship budget status genomics-2026

# Upload against it — the budget is checked before the upload runs
cargoship upload ./dataset s3://research-data/genomics/ --project genomics-2026
```

A new budget counts its cost per calendar month (UTC) unless you pass
`--period`, so give a grant its dates, as here, or `--period yearly` for an
annual allocation ([Budget windows](#budget-windows)). The volume quota has no
window: it always counts everything recorded for the project, and, since
v0.57.0, the [uploads in flight](#uploads-in-flight).

If the upload would push the project over either limit, it's refused with an
error that shows the limit, the current figure, what this run adds, the projected
total, and the overage, for example:

```
project volume quota exceeded: project=genomics-2026, max_volume=2000.00 GB, current_volume=1990.50 GB, additional_volume=31.20 GB, projected_volume=2021.70 GB, overage=21.70 GB
```

A cost budget's refusal (`project budget exceeded: …`) gives its window, the
projected total against the budget, and each term of it: see
[The budget gate](#the-budget-gate). Amounts are to two decimals, except one
under 0.01 that isn't zero, which shows its first two significant digits: an
overage of $0.004 reads `0.0040 USD`, not `0.00`.
With contract pricing set, a cost refusal's amounts are **net**, the figures the
budget is enforced on, with the list price beside each.
The global ceiling's refusals start `global budget exceeded` and
`global volume quota exceeded`.

## The dual-control model

CargoShip enforces budgets with two independent controls. An operation is
blocked if it would exceed **either** one.

**Cost budget (USD)** — a maximum spend, measured in CargoShip's estimate of
each upload's cost (see above), **net** of your
[contract pricing](/guides/cost/pricing#contract-pricing). Alerts by default at
80% of the limit.

**Volume quota (GB)** — a maximum data volume: the total size uploaded, as
recorded after each upload. That is the size of the files before compression,
for a chunked upload and a direct upload alike; a chunked upload adds any
archive padding to it. The cost budget prices storage on the bytes S3 stores
instead, which for a chunked upload are compressed; the volume quota stays on
the size before compression, as before v0.52.0. The check before an upload counts the source's size, the
same measure. That check, like `cargoship estimate`, can only count each file
at the size the scan found; the volume recorded, and the `Total Size` line of
the upload's summary, are the bytes read, so a file that changed size between
the scan and its read is recorded at the size it was read (since v0.52.0,
[#1820](https://github.com/scttfrdmn/cargoship/issues/1820)). `cargoship resume
list` still shows the scan's sizes. With `--enable-dedup`, a file whose content
another file has is stored once and recorded once. The `--json` result's
`bytes` is the manifest's total, which counts every file, duplicates included.
Since v0.52.0 a resumed upload records what the same upload, uninterrupted,
records; before, it recorded the manifest's total, so a resumed
`--enable-dedup` upload counted its duplicates
([#1837](https://github.com/scttfrdmn/cargoship/issues/1837)). Alerts by
default at 75% of the limit.

The volume quota is **cumulative**: it is compared with everything recorded for
the project since its first record, with the
[uploads in flight](#uploads-in-flight) counted beside it since v0.57.0, and it
never resets. The cost budget is enforced on its [window](#budget-windows): a
calendar month, quarter or year, a fixed span, or lifetime. `budget status` reports the cumulative recorded totals
of both, and on its Window line what the window has accrued. Its daily rates
are averaged over the project's recorded history, from the date of its first
record through today, and its projection carries those rates 30 days forward.

Set either or both. Use `0` for unlimited on either axis:

```bash
cargoship budget set proj --cost 1000            # cost only, volume unlimited
cargoship budget set proj --volume 500           # volume only, cost unlimited
cargoship budget set proj --cost 1000 --volume 500  # both enforced
```

### Where the cost estimate's prices come from

The budget gate prices each upload from the AWS Price List API, live, when the
credentials allow `pricing:GetProducts`. Otherwise it uses CargoShip's built-in
price table, and says so on stderr, once per run for each storage class and
component (see
[How CargoShip prices](/guides/cost/pricing#where-the-prices-come-from)):

```
⚠️  pricing: DEEP_ARCHIVE storage priced from CargoShip's built-in table (verified 2026-12-03, 4 days old): the AWS Price List API refused the request (pricing:GetProducts isn't allowed)
```

The warning gives the reason: live pricing refused, unreachable (no credentials,
no network), a region the Price List has no S3 prices for, or a price it doesn't
list. The table's `verified` date is the day its prices were last checked
against the Price List. If the cost estimate itself fails, the upload isn't
priced, rather than blocking a backup: the gate still checks the window without
it, so a window already over its budget refuses, and the volume quota is checked
exactly.

To have the gate refuse instead, set `cost_control.require_live_pricing` in the
[config file](/guides/config/files):

```yaml
cost_control:
  require_live_pricing: true
```

With it set, and a cost budget to enforce (the project's, or the global
ceiling), an upload whose estimate takes any price from the built-in table, or
whose estimate fails, is refused with exit `1`:

```
Error: cost_control.require_live_pricing is set, and the budget check would take these prices from CargoShip's built-in table (verified 2026-12-03) rather than the AWS Price List: STANDARD storage: the AWS Price List API refused the request (pricing:GetProducts isn't allowed) (…); STANDARD requests: …; allow pricing:GetProducts for these credentials, or pass --ignore-budget to skip the budget check
```

A project with only a volume quota isn't affected. Neither is the
INTELLIGENT_TIERING monitoring fee, which no Price List CargoShip reads gives, so
it always comes from the table. A value other than `true` or `false` stops every
command with exit `2`, like a config file that can't be parsed.

### Budgets are enforced on net

With contract pricing in `cost_control.pricing` (discounts such as an EDP or a
PPA, and fixed negotiated rates), the budget gate prices each upload at list and
net, and compares the **net** cost with the budget: a 10% EDP lets 10% more
through before a budget is reached. Each cost record keeps both figures and the
names of the discounts that applied, so `budget status`, the `cost` reports and
the alerts show list, net and savings. See
[contract pricing](/guides/cost/pricing#contract-pricing) for the rules.

A record made before contract pricing, or with none configured, reads as list =
net. Changing your discounts doesn't reprice records already written: each keeps
the prices it was recorded at. The accrual ledger's open entries are re-priced
only by `budget reconcile --apply`, from its snapshot on, and never before it:
a contract change counts from the reconcile that sees it
([re-pricing](#re-pricing)).

### Projects vs. global budgets

A **project** is a logical grouping of uploads — a grant, a cost center, an
experiment. Its ID is whatever you pass to `--project`; a fleet writer's project
is its writer ID.

Every limit that applies is checked, and an upload must fit all of them:

1. **Project budget**: if the upload's `--project` has a budget, its cost and
   volume limits are checked.
2. **Global budget**: an org-wide ceiling on spend, in its window, and on
   volume across all projects. It's checked for every upload, whether or not
   the project has its own budget. Once a budget store exists (after the first
   `budget set`), every completed upload and sync counts toward it, with or
   without `--project`. Set it with `--global`; like a project's, a new global
   budget's window is monthly unless you pass `--period`:

```bash
cargoship budget set --global --cost 10000 --volume 5000 --period monthly   # $10000 a calendar month, 5000 GB in all
cargoship budget status --global
```

With no budget set, nothing is enforced. CargoShip has no built-in default
cap, so no upload is refused until you set one. The `cost_control` settings in
`~/.cargoship.yaml` don't set budgets; use `cargoship budget set`. A config
file that tries to (`cost_control.project_budgets`, `global_budget`,
`budget_periods`, `max_monthly_budget` or `alert_threshold`, or the global
budget older docs showed: `enabled`, `max_budget`, `max_volume_gb`,
`volume_alert_threshold`, `period_type`, `period_start`, `period_end`,
`grant_name` or `enable_rollover`) is refused by every budget-checked command,
with exit `2`, since that budget would never be enforced.
Move each one to the budget store with `budget set`, then remove it from the
file. See [Config files](/guides/config/files#what-the-file-sets).

::: warning Check the project ID
If an upload proceeds past a limit you thought you set, confirm that the
`--project` on the upload matches the project you budgeted.
:::

## Setting and adjusting budgets

```bash
cargoship budget set [project-id] [flags]   # a project ID, or --global for the org-wide budget
```

| Flag | Meaning | Default |
|------|---------|---------|
| `--cost` | Max cost budget in USD (0 = unlimited) | 0 |
| `--volume` | Max volume quota in GB (0 = unlimited) | 0 |
| `--cost-alert` | Cost alert threshold, 0.0–1.0 (0 = no threshold alert) | 0.8 |
| `--volume-alert` | Volume alert threshold, 0.0–1.0 (0 = no threshold alert) | 0.75 |
| `--period` | The budget's window: `monthly`, `quarterly`, `yearly` (or `annual`), `fixed` or `lifetime` ([Budget windows](#budget-windows)) | `monthly` for a new budget |
| `--start`, `--end` | A `fixed` window's first and last days, `YYYY-MM-DD` (UTC), both counted | none |

Only the flags you pass change. On an existing budget, every limit and threshold
you leave out keeps its value; the defaults apply to a new budget. To remove a
limit on purpose, set it to `0` (unlimited).

```bash
# Custom alert thresholds — warn earlier on a risky grant, over its dates
cargoship budget set clinical-2026 --cost 25000 --volume 15000 \
  --cost-alert 0.90 --volume-alert 0.85 \
  --period fixed --start 2026-07-01 --end 2027-06-30

# Raise a budget when more funds are approved (the volume quota, alert
# thresholds and window above are kept)
cargoship budget set clinical-2026 --cost 30000

# Remove all limits (make unlimited)
cargoship budget set clinical-2026 --cost 0 --volume 0
```

Alert thresholds decide *when you're warned*, not when uploads are blocked —
blocking always happens at 100% of the limit. Lower thresholds for high-risk
projects, higher for stable ones.

A threshold of 0 turns off the threshold alert, for a project and for the
global ceiling alike. Going over the limit still alerts. A budget `budget set`
creates gets the defaults in the table above, so it has threshold alerts unless
you pass 0. Budgets live in the budget store only: no command reads budgets
from the [config file](/guides/config/files).

One exception, which no command creates: a project's cost alert threshold of 0
takes the `alert_threshold` of a budget period that applies to the project, if
there is one. That is a `budget_period` stored with the project's budget, or the
active `cost_control.budget_periods` entry of a program that configures
CargoShip's Go library with one. The `budget_period` that `budget set --period`
writes (the budget's [window](#budget-windows)) has an `alert_threshold` of 0,
and a window's change keeps the threshold of a period stored by hand.
`cargoship` reads no budget periods from the config file, so for a budget you
set with `--cost-alert 0` there is no cost threshold alert. The volume threshold
has no such fallback.

### Budget windows

Since v0.52.0 a budget has a window: the span of time its cost is counted
over, from the [accrual ledger](#the-accrual-ledger)
([#1474](https://github.com/scttfrdmn/cargoship/issues/1474)), and the budget
gate enforces the cost budget on it
([The budget gate](#the-budget-gate)).

| `--period` | Window |
|---|---|
| `monthly` | The calendar month that holds now. A new budget gets this. |
| `quarterly` | The calendar quarter that holds now: from January, April, July or October 1 to the end of its third month. |
| `yearly` (or `annual`) | The calendar year that holds now. |
| `fixed`, with `--start` and `--end` | The days from `--start` to `--end`, both counted, such as a grant's period. |
| `lifetime` | Everything recorded, open-ended. |

Every bound is a UTC midnight: a month runs from 00:00 UTC on its first day
to 00:00 UTC on the next month's. The window that holds now is picked on the
store's clock (S3's `Date` for an S3 store), so every machine picks the same
one at a boundary. A window counts cost; the volume quota counts everything
recorded, as before.

Without `--period`, a budget that exists keeps its window, and only a new
budget gets `monthly`. A budget set before v0.52.0 has no window, which is
lifetime: it counts everything accrued since its first record, and stays
lifetime until you pass `--period`. Its gate counts that, and the data stored
now for a month ahead or to the end of its minimum storage duration, whichever
is later, where v0.51.1 counted each upload's first month once. So a lifetime
budget whose data has been stored for months, or is still in its minimum, can
refuse an upload that v0.51.1 let through. Give it a window to cap a month, a
quarter or a year instead. Nothing is migrated or written for it, and
`budget status` and `budget list` say so on each of its lines: "lifetime, since
2026-03-04 (UTC); `budget set --period monthly -- P` to cap a month". The
`--` in that hint, and in the refusals, only keeps a project ID that starts
with `-` from being read as a flag. For any other ID,
`budget set P --period monthly` is the same command, and it is the form the
examples on this page use.

```bash
# A cost budget per calendar quarter
cargoship budget set genomics-2026 --cost 3000 --period quarterly

# A grant's budget, for its fixed period
cargoship budget set clinical-2026 --cost 50000 --period fixed --start 2026-07-01 --end 2027-06-30

# Cap everything recorded, open-ended
cargoship budget set clinical-2026 --period lifetime
```

`budget set` prints the window it applied:

```
   Window:           $50000.00 for 2026-07-01 to 2027-06-30 inclusive (UTC)
```

These are usage errors (exit 2), and nothing is written: a `--period` it
doesn't know; `daily`, `weekly`, `fiscal_year` and `grant`, which a stored
budget can hold but this release doesn't support; `custom`, which is how a
fixed window is stored; `--start` or `--end` without `--period fixed`; `fixed`
without both; a date that isn't `YYYY-MM-DD`; and a `--start` after `--end`.
Both days are counted, so `--start 2027-06-30 --end 2027-06-30` is a one-day
window.

A project's window is kept in its budget, as `budget_period`, in the store's
file or the project's S3 object: a field every release since v0.14.0 keeps as
it read it when it uploads, trims or sets another project's budget. Its
`alert_threshold` is 0, so no release's threshold fallback changes. Its
`max_budget` is the budget's cost limit (0 for none), and every `budget set`
of the project keeps it in step. A release before v0.47.0 projects a
project's spend against that figure, not the budget's own, so its
`budget status` and `fleet monitor` project the budget as one it created
itself; with a 0 there, they reported "WILL EXCEED" for any spend. A release
from v0.47.0 that changes the project's cost limit leaves the window's
`max_budget` as it was until this release next sets the budget, so a release
before v0.47.0 reading the store meanwhile projects against the old limit.
A release before v0.47.0 rebuilds a budget it sets from its flags, so its
`budget set` of the project drops the window, which is then lifetime.
`--period lifetime` stores no period, since none says lifetime to a release
before v0.52.0, so it drops a hand-stored period's `grant_name` and
`alert_threshold`, and `budget set` names what it dropped. The
global budget's window is the accrual ledger's `global_period`, in
`accrual/v1/meta.json`, or at the top of a local store's `budgets.accrual.json`;
one with no global budget is ignored, and a new global budget replaces it. A
stored period this release doesn't support (a hand edit, or a later release's)
counts as lifetime, which counts the most, and is kept as found; the status
says why.

`budget set --global` writes the global budget's limits first and then its
window. When the window can't be written, the command exits 1. It says which
limits were saved, which window wasn't and the window the budget has
meanwhile, and gives the command that retries, with the same arguments:

```
Error: the global budget's limits were saved (cost $10000.00, unlimited volume), but its window, monthly, wasn't: … Until it is, the global budget's window is lifetime. Retry with: cargoship budget set --global --period monthly --cost 10000
```

With `--period` and an accrual ledger cargoship can't use (the three cases in
[The accrual ledger](#the-accrual-ledger)), `budget set --global` exits 1
before it writes anything. A new global budget without `--period` on such a
ledger is saved, and its window shows as unknown until the ledger can be read.

What a window has accrued is the accrual ledger's cost in it: from its start
to now, or to its end for a fixed window that has ended, which is its final
total; nothing for one that hasn't started; and for a lifetime window,
everything since the first record. It books storage for each month it is
kept, where the recorded spend counts one month per upload, so for data kept
longer than a month it is the higher figure.

For such a program, a budget period's volume quota (`max_volume_gb`) alerts as
a project's does: past its `volume_alert_threshold` (0 is no threshold alert),
over the quota, and when the period's volume is projected past the quota at the
period's end. It counts the volume recorded within the period, as the check
before an upload does. Before v0.52.0 a period's volume quota never alerted.

### The budget gate

Since v0.52.0 ([#1475](https://github.com/scttfrdmn/cargoship/issues/1475)),
before an upload writes anything the gate projects the total of each cost
budget that applies, the project's and the global one, each in its own
[window](#budget-windows), and refuses the upload if that total, with it,
would be over the budget. Over is by more than the rounding of the sums: by
more than a billionth of the budget, and always when by more than a millionth
of a dollar, so a total equal to the budget passes. The volume quotas, `budget
status` and the alerts judge over the same way, in GB for a quota. Before
v0.57.0 they compared exactly, so $0.10 recorded and an upload of $0.20, which
add up to 0.30000000000000004, were refused as over a budget of $0.30
([#3066](https://github.com/scttfrdmn/cargoship/issues/3066)). The projected
total is the sum of:

- **accrued so far**: what the [accrual ledger](#the-accrual-ledger) accrued
  in the window up to now: storage, requests and early deletions;
- **existing data**: the data stored now, kept to the window's end;
- **this upload**: kept to the window's end, with **its requests**;
- **uploads in flight**: since v0.56.0, what other gates let through that
  their records don't count yet ([below](#uploads-in-flight)).

A lifetime window has no end, so it keeps the data stored now, and the upload,
a month ahead or to the end of its storage class's minimum storage duration,
whichever is later. 100 GiB of DEEP_ARCHIVE is charged its 180 days on the day
it is uploaded, and the rest of them on each day after, until they end, so
uploads a day apart can't commit more than the budget between them. Data
deleted already is in **accrued so far**, with the rest of its minimum. Each
term gives how much of it is **committed**: the storage inside a minimum
storage duration, which deleting the data wouldn't save, since S3 bills the
rest of the minimum anyway.

A refusal gives the window, the total against the budget, and each term, net
of your contract pricing, with the list price beside each amount when it saved
anything:

```
project budget exceeded: project "genomics-2026"'s fixed window, 2026-07-01 to 2027-06-30 (UTC), is projected at 5164.71 USD with this upload, 164.71 USD over its budget of 5000.00 USD:
  accrued so far: 1488.65 USD
  existing data, kept to the window's end (2027-06-30): 2397.43 USD, of which committed 0.00 USD
  this upload, kept to the window's end (2027-06-30): 1278.63 USD, of which committed 0.00 USD
  this upload's requests: 0.0041 USD
```

The total, the overage and the budget are given to one precision: to the
cent, or, when one of them is under a cent, to as many decimals as it needs,
and each term to at least that many (since v0.57.0,
[#3021](https://github.com/scttfrdmn/cargoship/issues/3021)). A refusal of a
budget of 0.009 USD, with two uploads of 286 MiB, reads `is projected at
0.0129 USD with this upload, 0.0039 USD over its budget of 0.0090 USD`,
where v0.56.0 rounded the total and the budget to `0.01`. An amount is given
to six decimals at most, so floating-point noise, as an overage of 5.55e-17
for 0.1 + 0.2 over 0.3, doesn't set the precision, and one that isn't zero
but reads as zero there reads `less than 0.000001`: an overage never reads
as none.

When the data already stored reaches the budget by the window's end on its
own, the refusal says so: every upload is then refused, however small, until
you delete data past its minimum storage duration or raise the budget, or,
for a monthly, quarterly or yearly window, the next window starts. A lifetime
budget's refusal also says what it counts, and how to give it a window
instead. A fixed window that has ended counts no upload, so each one is
refused, naming the two ways on: a new window, or `--period lifetime`.

#### Uploads in flight

Since v0.56.0 a cost budget is a cap across every machine and process that
shares the budget store, not a check that each one makes on its own
([#2880](https://github.com/scttfrdmn/cargoship/issues/2880)). Before, an
upload counted only what had been recorded, so two uploads that were checked
before either one recorded, or two fleet writers' cycles, could each fit the
budget and together go over it. Now a gate that lets an upload through
reserves what it projected, and every later gate counts the reservations
the other gates hold, in each budget they fall in: a project's budget counts
its project's uploads, and the global budget everyone's. A refusal gives
them as one more term:

```
  1 upload in flight that another gate let through, reserved until its record counts it: 1278.63 USD
```

When the data stored and the uploads in flight reach the budget on their
own, the refusal says to retry once one of them ends and its record counts
what it stored, or its reservation expires.

Since v0.57.0 a volume quota is a cap across machines in the same way
([#2947](https://github.com/scttfrdmn/cargoship/issues/2947)). Before, it was
checked on the records alone, and a gate that no cost budget applied to
reserved nothing, so two uploads that started together could each fit the
quota and together go over it. Now a gate that a volume quota applies to
reserves the upload, cost budget or not, and every later gate counts the
reservations' sizes in each quota they fall in: a project's quota counts its
project's uploads, and the global volume ceiling and a budget period's quota
everyone's. They are the same reservations, kept and dropped by the same
rules, below. A refusal gives their volume as `reserved_volume`, and how many
uploads it is:

```
project volume quota exceeded: project=genomics-2026, max_volume=2000.00 GB, current_volume=1910.50 GB, reserved_volume=60.00 GB, additional_volume=31.20 GB, projected_volume=2001.70 GB, overage=1.70 GB
  reserved_volume is 1 upload in flight that another gate let through, reserved until its record counts it
```

with a left one's way on, as a cost refusal gives it, and, when the volume
recorded and the uploads in flight alone are over the quota, that every
upload is refused until one of them ends.

- **The record replaces it.** The upload records what it stored, then
  removes its reservation, as the command (or the `ghostship run` cycle)
  returns. So does a run that stops or fails before it stores anything
  (nothing to upload, a stage that didn't start, a signal before its first
  chunk), one whose failure's cleanup confirmed the delete of everything
  it stored, its partial manifest included, and a refused run that deleted
  what it stored. A cleanup, or a refused run's delete, counts as that
  only when S3 answered each attempt of each PUT the run sent: as stored,
  or with an error, which says it stored nothing, as an `AccessDenied`
  does. A PUT that never went out stored nothing either: one whose
  credentials couldn't be had (an expired SSO session), one whose
  connection was never made (a refused dial, a name that didn't resolve),
  and one the run never sent (a file that grew past what one PUT can
  write). So a run whose every PUT S3 denied, as under a policy without
  `s3:PutObject`, or that sent none, releases its reservation, and a chunk
  whose every file the run left out (each vanished or changed while it was
  read) counts as nothing stored. A PUT whose answer was lost, that timed
  out, or that S3 answered with a 5xx, may be stored after the listing and
  the delete, and so may one S3 refused, or stored, only on a retry after
  an attempt whose answer was lost; its run leaves the reservation, a
  refused run that recorded what a listing found of it too. That holds for
  a run that, as far as it knows, stored nothing, as when its only PUT went
  unanswered: S3 may have stored it, so the run leaves the reservation,
  erring high. A record that fails is tried once more first.
- **A run that stored data no record counts leaves it.** When a signal
  stops a run after it stored data, or sent a PUT that S3 may have stored
  (its answer lost, a timeout, a 5xx), or the run fails, or its record does
  (or is skipped), what it
  stored may be counted by no record, so its reservation stays, erring
  high. The command says so on stderr, and every
  refusal that counts it names it, with the ways on:

  ```
      upload 20261227-0761351203073b89 was left at 2026-12-27 14:02 UTC by a run on host-a that stored data no record counts, and is held until 2027-01-03 14:02 UTC: resuming it (`cargoship resume 20261227-0761351203073b89` there) records it, which settles the reservation. To delete what it stored, first check that it is your stopped run's: that run's own warning named the upload, or `cargoship budget status` shows that run's host and when it stopped. Its reservation records no location, so first find where the upload is stored: the destination its run was given, as that run's command or its log names it. Give its bucket and prefix in place of BUCKET and PREFIX in each command here. Then `cargoship delete s3://BUCKET/PREFIX/uploads/20261227-0761351203073b89 --dry-run` reads it as the delete would, and deletes nothing. If it says `Will delete upload: 20261227-0761351203073b89`, it read the upload's final manifest, so the upload completed: don't delete it; ask whoever stored it, or record it: `cargoship budget reconcile research --location s3://BUCKET/PREFIX --adopt` is a dry run of its record, which writes nothing: check that it reports upload 20261227-0761351203073b89 `adopted`, and nothing you don't expect, as --adopt opens an entry for every upload under the location that no open entry stands for; then `cargoship budget reconcile research --location s3://BUCKET/PREFIX --adopt --apply` records it, and then `cargoship budget release 20261227-0761351203073b89` removes the reservation. Only `Will delete interrupted upload: 20261227-0761351203073b89` or `Will delete upload with no manifest: 20261227-0761351203073b89` is of one that didn't complete, and a dry run that fails can't tell (an encrypted manifest read without its key, a denied read, a network failure): stop, and find out why with the uploader's key or credentials. For one that didn't complete, delete what it lists (`cargoship delete s3://BUCKET/PREFIX/uploads/20261227-0761351203073b89`). If the dry run says `⛔ This delete would be REFUSED`, don't delete: it refuses one written to in the last few minutes, as a run still storing it may be, so wait, and run the dry run again; any other refusal says why. If it prints any line marked ⚠️ but its `Will delete` line, such as `⚠️ Not looked at:`, `⚠️ Not listed:` or `⚠️ Kept:`, stop, and don't delete: something of the upload may be where it didn't look, or stay stored or open after the delete, or there is something to check first, and the line says what. A `Kept:` line it doesn't mark keeps what other uploads name, which their records count. Release the reservation only once a dry run of that URL listed objects of the upload, and then, after the delete, a second dry run of that same URL says `nothing else is stored under its uploads/20261227-0761351203073b89/; check the upload ID and the prefix`: then `cargoship budget release 20261227-0761351203073b89` removes the reservation. If the first dry run already says nothing is stored, that URL is wrong, or the upload is stored elsewhere: don't release; find where it is stored (`cargoship budget status` shows its location when the reservation records one; otherwise the run's own warning or its log names it), and run the dry run there
  ```

  It is no longer renewed, and lasts 7 days, the time cargoship offers to
  resume an interrupted upload for. Once it expires, the gate that drops
  it warns that what that run stored, if it is still in S3, is counted by
  no record. It is priced from when its run stored the data, not from the
  gate that counts it, so the storage it accrues while it waits counts in
  the window. The run marks its reservation as holding stored data as soon
  as it returns, before the command ends, so a reservation whose end then
  fails isn't taken for one that stored nothing.

  **Check before you delete.** A refusal and `budget status` read the
  reservations from the shared store, which any machine using it can
  write, a fleet writer included, and `delete` removes a completed upload
  as readily as a stopped one. So each gives its checks before any delete
  ([#2988](https://github.com/scttfrdmn/cargoship/issues/2988)). The upload
  must be your stopped run's: its run's own warning named it, or `budget
  status` shows that run's host and when it stopped. Then `cargoship
  delete s3://bucket/prefix/uploads/ID --dry-run` reads the upload as the
  delete would, and says what it read. `Will delete upload: ID` means it
  read the final manifest: the upload completed, so don't delete it. Ask
  whoever stored it, or record it with `budget reconcile PROJECT
  --location s3://bucket/prefix --adopt`, a dry run, and then with
  `--apply`. Only `Will delete interrupted upload: ID` or `Will delete
  upload with no manifest: ID` is of one that didn't complete. A dry run
  that fails can't tell, as when the manifest is encrypted and the key or
  identity isn't there, S3 denies the read, or the network fails: stop,
  and find out why with the uploader's key or credentials. A delete
  refuses one written to in the last few minutes (`⛔ This delete would
  be REFUSED`), as a run still storing it may be: wait, and run the dry
  run again. Any line the dry run marks `⚠️` but its `Will delete` line,
  such as `⚠️ Not looked at:`, `⚠️ Not listed:` or `⚠️ Kept:`, means stop:
  something of the upload may be where it didn't look, or stay stored or
  open after the delete, or there is something to check first. A `Kept:`
  line it doesn't mark keeps what other uploads name, which their records
  count. Then the delete, and
  `budget release` only
  once the first dry run listed objects of the upload and a second, of
  that same URL, says `nothing else is stored under its uploads/ID/; check
  the upload ID and the prefix`. Delete says that of a wrong bucket or
  prefix too, and the URL is yours to fill in when the reservation records
  no location: if the first dry run already says it, the URL is wrong or
  the upload is stored elsewhere, so don't release. `budget status` shows
  the upload's location when the reservation records one; otherwise the
  run's own warning or its log names it. A run's own warning, which names
  its own upload, gives the dry runs, the delete and the release, without
  the check that the upload is the run's.

  <a id="a-run-stopped-in-its-first-chunk"></a>**A run stopped in its first
  chunk** may leave nothing in S3: the chunk in flight is aborted, yet the
  run leaves its reservation as one that stored data, and records no
  location in it
  ([#3018](https://github.com/scttfrdmn/cargoship/issues/3018)). So its
  warning and `budget status` print `s3://BUCKET/PREFIX` for the URL, and
  the first dry run there says nothing is stored. To tell that from a
  wrong URL, and release it:

  1. Check that the reservation is your stopped run's. With a shared
     store it may be another machine's, whose run may still be storing.
     Your run's own warning must have named the upload, or `budget status`
     must show it with your run's host and the time it stopped
     (`upload ID: stopped on HOST at TIME …`). If neither holds, don't
     release it. One shown `in flight` is a run that still renews it.
  2. Check that the URL is the run's own: the `Destination:` that
     `cargoship resume list` shows for the upload, or, with no resume state
     saved, the destination you gave the command.
  3. Wait 15 minutes from the stop, so that nothing the run sent is still
     arriving.
  4. Run `cargoship delete s3://bucket/prefix/uploads/ID --dry-run` there.
     It must say `no manifest is stored for upload ID under
     s3://bucket/prefix, and nothing else is stored under its uploads/ID/;
     check the upload ID and the prefix`, with no `can't be told`. And
     `aws s3api list-multipart-uploads --bucket bucket --prefix
     prefix/uploads/ID/` must list no upload. Then the run stored nothing
     that stayed.
  5. If you won't resume it, `cargoship resume clean ID` removes its resume
     state, if it has one. Then `cargoship budget release ID`.

  A dry run that lists objects, fails, or says it can't tell, or an open
  multipart upload, is not this case: follow the checks above.

  The way on depends on how the run ended:

  - **A completed upload whose record failed** (twice) has nothing to
    resume. `cargoship budget reconcile PROJECT --location
    s3://bucket/prefix --adopt` is a dry run of its record, which writes
    nothing: check that it reports the upload `adopted`, and nothing you
    don't expect, since `--adopt` opens an entry for every upload under the
    location that no open entry stands for. Then the same with `--apply`
    records it, and `budget release` removes the reservation. The warning,
    `budget status` and the refusals give the three commands in that order
    (since v0.57.0, [#3013](https://github.com/scttfrdmn/cargoship/issues/3013);
    v0.56.0 gave the `--apply` alone).
  - **A resume that finds its upload already completed**, by another run
    or on another host, has nothing to resume either. Its reservation
    goes once a record counts the upload, as the run that completed it
    records it. If none does yet, and it counts data the upload's earlier
    runs stored, it is left as a completed upload's, with the same three
    commands; one that counts none is released, since the run that
    completed the upload counts what it stored.
  - **A failed run that wasn't a resume** has its failure's cleanup
    delete what it stored, its partial manifest included, and remove its
    local resume state, so `cargoship resume ID` has nothing to finish it
    from. Its reservation stays when S3 may still hold some of it: a
    delete wasn't confirmed, or a PUT the run sent was never answered and
    may be stored after the cleanup. First see what S3 holds of it:
    `cargoship delete s3://bucket/prefix/uploads/ID --dry-run` lists it,
    or says nothing is stored under the ID, with no manifest to go by
    (`cargoship list` needs one). Delete that if it isn't wanted
    (`cargoship delete s3://bucket/prefix/uploads/ID`), and once a second
    dry run of that same URL says nothing else is stored under its
    `uploads/ID/`, after a first that listed objects of it, `budget
    release` it. Running the same
    command again stores it afresh, as a new upload. The warning and the
    refusals give the
    three commands, and `budget status --json` marks it
    `"state_removed": true`. So does a resume that found no partial
    manifest in S3 and fell back to a fresh run under its upload's ID,
    whose cleanup removed the state: its reservation stays for what the
    earlier runs stored, with its location (since v0.57.0,
    [#3004](https://github.com/scttfrdmn/cargoship/issues/3004)). And
    `cargoship resume clean`, which removes an unfinished upload's state
    after 24 hours by default, first marks the reservation a run on the
    same machine left for it so too, with the state's location. It marks
    only one the run left, and only one that names the machine's hostname,
    so containers that share a hostname are taken as one machine. It keeps
    the state of an upload whose reservation a run on the machine holds,
    or stopped renewing, which says to resume it. A clean that can't reach
    the budget store, or can't have the machine's hostname, removes no
    state, and fails; one that marked a state it then couldn't remove
    clears the mark ([Resuming](../resuming.md)).
  - **A `migrate` without `--keep-temp`** removes the extracted files it
    uploads from, so its upload can't be resumed: delete what it stored
    (`cargoship delete s3://bucket/prefix/uploads/ID`, after its dry run),
    then `budget release` it once a second dry run of that same URL says
    nothing else is stored under its `uploads/ID/`, after a first that
    listed objects of it.
    Running the same migration again stores the archive
    afresh, as a new upload. With `--keep-temp`, `cargoship resume ID`
    finishes it from the kept files.
  - **A run whose version a check refused** (the version it builds on
    changed while it ran, or another upload took its version number)
    deletes what it stored. When that delete fails, as under a policy
    without `s3:DeleteObject`, the budget records what is left; when it
    can't list or record that either, the reservation is left. The
    upload's local resume state is marked refused, or removed, so no
    resume completes it: delete what it stored (`cargoship delete
    s3://bucket/prefix/uploads/ID`, after its dry run), then `budget
    release` it once a second dry run of that same URL says nothing else
    is stored under its `uploads/ID/`, after a first that listed objects
    of it. Running the
    upload or sync again stores a new version, on the dataset as it is
    now.
  - **A failed `ghostship run` cycle** leaves one too. The writer can't
    delete what the cycle stored, so it stays in S3, billed, an upload of
    its own; the writer's next cycle of the same watch path stores that
    change set again as a new upload. Each later cycle's gate counts the
    failed cycle's reservation and extends it to 7 days from then, so the
    budget counts those objects for as long as the writer runs. Failed
    cycles add up: a refusal names each one by its upload ID, as objects
    still in S3. While the writer holds a cycle's resume state, which
    `fleet status` counts under `HELD`, `cargoship resume ID` on the
    writer, with the agent stopped, finishes the cycle, records it and
    replaces its reservation (see
    [What a failed cycle leaves](/enterprise/ghost-ship#what-a-failed-cycle-leaves)).
    Once the agent retires the state, `fleet status --json` names the
    upload among that writer's `unfinished_uploads`: check that it is
    there, then delete it, after its dry run, with credentials that can
    delete, which the writer's can't, and `budget release ID` once a
    second dry run of that same URL says nothing else is stored under its
    `uploads/ID/`, after a first that listed objects of it. A
    cycle whose version a check
    refused can't be resumed, and is deleted the same way, after the
    checks above. The failed cycle's error, which the agent logs, says its
    reservation stays and gives these ways on.
- **A stopped run's end is bounded.** Each read and write of the
  reservations waits up to 30 seconds for the store. After a `SIGINT` or
  `SIGTERM`, the writes that end a run's reservation (the mark its cost
  record makes, or the record's failure does, and its release or leave)
  share one bound: they end within the cost record's own, 2 minutes, of
  the signal, or within 10 seconds of the run's last cost record's end
  (a `create upload` of several directories makes one for each), if that
  is later. After a cost record that ran out of its bound, a `ghostship
  run` cycle's too, signal or none
  ([#3028](https://github.com/scttfrdmn/cargoship/issues/3028)), they end
  within those 10 seconds (since v0.57.0), so a store that stopped
  answering doesn't hold the run another minute, and one that still
  answers them takes them. A write cut short leaves the reservation as
  the store last held it, never released, erring high. The command says
  so on stderr, with until when other gates count it, and with
  `cargoship budget release ID`, the reservation's own ID, which removes
  it, once what the run stored is counted or deleted. The mark that a run
  stored data is never cut short: without it, the store would count the
  reservation only until it expires.
- **It expires.** A reservation lasts 15 minutes, and the upload renews it
  every 5 minutes while it runs, so a long upload keeps it. One whose
  process ended without ending it, such as one killed with `SIGKILL`, stops
  being counted once it expires, unless it holds data stored that no
  record counts: a resume's, which counts what the upload's earlier runs
  stored, one that replaced a left reservation and took in its data, or
  one whose run marked it as holding stored data. That one is kept, and
  counted, for 7 days from its last renewal, as long as a left one is, so
  a run that dies doesn't drop what an earlier run stored.
  `budget status` and the refusals say its run stopped renewing it, with
  the same ways on as a left one's, and `budget release ID` removes it.
  Once a record counts that data, or a listing finds none of it left, the
  run writes its reservation at once as holding none, so should the run
  then die, or its release fail, the reservation lapses at its expiry,
  not 7 days on. Should that write fail too, a failed release says how
  long other gates may still count the reservation, and gives the
  `budget release ID` command that removes it. A
  renewal that fails is logged as a warning, with the expiry the store
  still holds and how long it is counted; the reservation then lapses, or
  is kept, and a later renewal puts it back. A run that can't write the
  7-day reservation it leaves says so, with the time the store counts it
  until: at most 15 minutes on, or, once the store has it marked as
  holding stored data, 7 days from its last write.
- **A resume doesn't count itself.** A run's reservation names its upload
  once the upload has an id, and a resume's (`resume`, `upload --resume`,
  `create upload --resume`) names the upload it resumes. So a resume of an
  upload whose run left its reservation replaces that run's reservation
  instead of counting it with its own. One a run still holds, as a run of
  the same upload on another host does, is counted until it expires: that
  run may be storing still. So a resume within 15 minutes of a run that
  died (`SIGKILL`, a crash) counts both until the dead run's expires,
  which errs high, and only until then: once it has, the resume's next
  renewal replaces it, within 5 minutes, and counts what it held. A
  resume after that replaces it at its gate, as it does a left one. A
  `migrate`'s reservation names the upload the migrator stores its cargo
  under, so a `cargoship resume` of it from the files `--keep-temp` kept replaces it,
  and a gate the migrator runs again releases the one before it unless
  that one stored data. `create upload`
  with several source directories reserves each directory's upload on its
  own, so each one's record releases only its own.
- **A record of an upload settles the reservations its runs left** (since
  v0.57.0). A reservation of an upload that its run left is no longer
  counted once the ledger holds a record of that upload made after the run
  left it, whichever run made the record, such as a resume under
  `--ignore-budget`, which reserves nothing. The record must be of the same
  upload ID in the same project, and name a location: the reservation's,
  when it names one. A record that names none, as one adopted from a
  record that had no accrual entry, settles nothing. A completed upload's
  reservation that no record counted, as a resume that found its upload
  completed by another run leaves, is settled by a record of that upload
  made after the reservation was made. "After" is by the store's clock,
  which the reservations' times are by: on an S3 store, a record is dated
  by S3's clock, as its machine last read it, and the time that machine
  has counted since, which a change to its clock doesn't move, and must be
  at least a minute after. A local store has no
  clock of its own, so a record there, and one a release before v0.57.0
  made, is dated by its machine's clock, and must be at least a day after.
  A run that holds a reservation and records its upload settles them the
  same way as it ends, by its record's time.
  The gate's output says so, `budget status` no longer lists it, and the
  gate's write drops it. A reservation whose run only stopped renewing it
  is never settled this way: a run that stops renewing, its machine
  suspended or cut off from the store, may still be storing. Nor is one
  its run left after the record, or within that minute or day before it,
  as that run may have gone on storing after the record. Either stays
  counted, which errs high, until it expires, a resume of its upload
  replaces it, or `budget release` removes it. A run whose own reservation
  took in another run's reservation of its upload, at its gate or as it
  renewed it, is released by its own record when that run had left it, or
  stopped renewing it, before it was taken in, and the record was made
  after that, as a resume of a run that crashed is: the record counts all
  of it, on either store. One that run still held when it was taken in, as
  a second run of an upload in the same process does, may hold what that
  run stores until it expires, so only a record dated after that, as
  above, releases it; a record another run made, as one a resume finds,
  must be dated after the latest that any run whose reservation it took in
  may have stored. A record of what a listing found, or a listing that
  found nothing, releases it only for what its gate took in from runs that
  had stopped. Otherwise the upload is complete, but its reservation, which
  holds what its runs stored, stays counted, erring high, as a run of it
  may have stored data after the record, until it lapses, unless a later
  run of the upload records it and settles it first. So does one whose
  record, the one its run made or found, is under another project, or at
  another location, or one it couldn't read, as no record of the upload
  that its run could read counts it in its project. The run's warning
  says only that, why, and when it lapses, and `budget status` lists it
  so, with `stays_counted` in `--json` (`stored_after_record` or
  `no_record_in_project`): neither gives a reconcile, an adopt or a
  release, as each could leave what a run of the upload may still be
  storing counted by nothing. Each names `budget status` of the project,
  which needs a budget of the project's own, and `budget status --global`,
  which lists every reservation, for one with none (since v0.57.0,
  [#3012](https://github.com/scttfrdmn/cargoship/issues/3012)).
- **Where they're kept.** An S3 store keeps them in
  `prefix/accrual/v1/reservations.json`, beside the accrual ledger, which the
  `accrual/*` permissions the ledger needs already cover, with the
  `s3:ListBucket` the store needs: without it, S3 answers the read of an
  object that doesn't exist yet with `403`, not `404`. A gate whose read
  S3 denies creates the file, if it doesn't exist, with a conditional PUT,
  and refuses, naming `s3:ListBucket` with the rest, when it can't;
  `budget status` only reads it, and creates nothing. A local store keeps them in
  `budgets.reservations.json` beside `budgets.json`. Each write is a
  compare-and-swap, so two gates that reserve at once don't overwrite each
  other: the one that writes second checks again with the first's counted.
  A newer cargoship's file is refused, as a newer ledger is.
- **Each reservation is judged on its own.** An expired one isn't counted,
  whatever it holds, and the next write drops it, unless it is kept for
  data stored that no record counts, as above, until that has passed too:
  the gate that drops it then says so. One that a later release wrote in a
  storage class this cargoship doesn't price is counted high, at the
  highest storage price and the longest minimum storage duration it knows,
  and a cost budget's gate says so; a volume quota counts its size as it
  is. Only a reservation that is still counted and can't be counted at all
  (a negative size, a price that isn't a number) refuses, naming it, and
  says the accrual ledger itself is fine.
  `cargoship budget release ID`, with the reservation's own ID, which the
  refusal names, removes it, and any other with that ID that can't be
  counted either, but keeps one with that ID that can be, as a running
  upload's may be, and says so. `cargoship budget release --unreadable`
  removes every reservation that can't be counted, including one that
  names no id, which the refusal says. It keeps those whose ID another has,
  as each can be counted, and names that ID, and its release, after the
  checks below. A reservation whose ID is that of
  another the gate counts refuses too
  ([#2988](https://github.com/scttfrdmn/cargoship/issues/2988)). A run in
  flight that holds that ID writes its own in place of every reservation
  with it at its next renewal, within 5 minutes, and the gate goes on. If
  it still refuses then, `budget release ID` removes every reservation
  with that ID, not only the one named. Either way, what the runs of the
  ones it removes stored, if anything, is then counted by no record, so
  look at `budget status` first, which shows the run that made each and
  whether that run left it holding data it stored, and marks one whose ID
  another has (`"shared_id": true` in `--json`). Once they are released,
  delete's dry run of each upload tells how it ended, and deletes nothing
  ([#2993](https://github.com/scttfrdmn/cargoship/issues/2993)): record one
  that completed with `budget reconcile --adopt`, a dry run and then with
  `--apply`; resume one that didn't, which `--adopt` can't record (it
  reports it `no_final_manifest`), or delete it after the checks above.
  One with no expiry this cargoship can read is taken as
  expired, and the gate says so. One dated past what a gate writes
  (since v0.57.0,
  [#3002](https://github.com/scttfrdmn/cargoship/issues/3002)) is
  damaged, or was written by hand or by a writer whose clock is ahead.
  On an S3 store, whose clock every writer dates by, that is one its run
  holds that expires more than 30 minutes past the store's time, or a
  left one's expiry, or any one's Keep, more than 7 days and 15 minutes
  past it. A local or NFS store has no clock of its own, so each writer
  dates by its own clock there, and the slack is a day instead of 15
  minutes: a clock set to the wrong time zone, up to 14 hours off, isn't
  taken for a damaged date. It is counted as read, until its date,
  however far ahead, erring high, and never dropped: the gate, its
  refusal and `budget status` name it (`--json` marks it with
  `"dated_beyond"`, the latest a gate dates one like it), with that date.
  For one its run holds, as the store says, they say to check that run
  first: a run that still runs renews it within 15 minutes, which dates
  its expiry again, so don't release it while that run runs. One dated
  ahead whose run is gone is never taken for one that stopped, so nothing
  ends it: a resume of its upload doesn't replace it, and a release of
  the upload's ID keeps it. If `budget status --global`, 15 minutes or
  more later, still shows it renewed until the same date, no renewal of
  it has landed, which they say is a reason to check its host, not that
  its run is gone: a run that can't reach the store (its writes denied,
  cut off or failing) keeps running and looks the same. Only once no run
  on its host holds it is its run gone. Then they give the resume (`cargoship resume ID` where it ran), or delete's
  dry run at its location, which tells a completed upload, to record,
  from an interrupted one, to delete after the checks `cargoship budget
  release --help` gives, and last its release by its own ID (`cargoship
  budget release ID`). For one its run left or stopped renewing, they say
  to release it only once what its run stored is deleted or counted, by
  the ways on `budget status` gives for how its run ended, each with its
  checks first. Held or not, one whose upload completed is given its
  record, `budget reconcile --adopt`'s dry run first, at its location,
  and then its release; one whose run named no upload, which no resume or
  dry run can look at, says that only that run's output or log, on its
  host, can tell what it stored, and where it was storing, if it is
  recorded. For a left or stopped one of those two, these are the only
  steps given: `budget status` and a refusal don't print how its run
  ended beside them, whose steps differ. A command for a reservation that records no location gives
  `s3://BUCKET/PREFIX` only after saying where to find what goes there:
  the destination its run was given. A resume of its
  upload replaces it, and keeps it counted as long, so the resume's
  reservation is named so in turn. A refusal that every upload meets
  until a reservation ends points to `budget status --global`, which
  shows each, with until when it is counted. A file that can't be read at all refuses
  the same way, naming the reservations, not the ledger. Copy it aside,
  since it names the uploads whose runs left reservations in it, and
  delete it once no budget-checked upload is running against the store;
  those uploads are then counted by no record until they are resumed, or,
  for one that completed, `budget reconcile --adopt` records it. A read of the file that fails
  (S3's error, or the disk's), or a gate's write of its own reservation,
  refuses as well, naming the reservations, and says the ledger is fine:
  retry once the store answers.
- **`budget status` lists them.** A budget's status lists the reservations
  its cost budget and volume quota count: each upload in flight, with its
  host and when its renewal ends, each left one, with when it was left,
  when it expires and the way on, and each one whose run stopped renewing
  it with data stored, with when it was last renewed, until when it is
  counted, and the way on. Its volume section's `Reserved:` line gives
  their volume (since v0.57.0). `--json` gives them as `reservations`, each
  with its `"volume_gb"`, a stopped one marked `"stopped": true`, and each
  that holds data stored that no record counts, a left or stopped one among
  them, with its `"keep"`: until when it is kept, and counted, for that data
  once its run no longer renews it. Since v0.57.0
  ([#3014](https://github.com/scttfrdmn/cargoship/issues/3014)) they are
  listed under the limit that counts them: the cost budget's section, or,
  with no cost budget, the volume quota's. A budget with neither lists them
  in a `Budget Gate Reservations` section that says what counts them: the
  global budget, a project's own, or none. They were listed under the cost
  budget, which may have had no limit.
- **`budget status` says when it can't read them.** Since v0.57.0
  ([#3025](https://github.com/scttfrdmn/cargoship/issues/3025)), when the
  reservations file can't be read, the status starts with `⚠️  RESERVATIONS
  UNREADABLE: …` and why, each limit's status reads `⚠️  UNKNOWN: the budget
  gate's reservations can't be read`, `--json` gives why as
  `reservations_unreadable`, and the command exits 1. Every upload a cost
  budget or volume quota applies to is refused until the file can be read:
  see the file that can't be read at all, above. A status that no limit
  applies to has nothing to judge, and no upload is refused for it: a
  project's whose own budget has no limit, with no global limit, or
  `--global`'s with no global limit. It only warns on stderr that the file
  can't be read (`⚠️  the budget gate's reservations can't be read, but no
  …`), `--json` still gives why, and it exits 0. One reservation that can't
  be counted makes the status `UNKNOWN` too, as every gate refuses while it
  is counted; it is listed, with why, and the command exits 0. Before, the
  status read `OK`, exited 0, and only stderr said the file couldn't be
  read.
- **`budget release` keeps a running upload's.** Given an upload's ID, it
  removes the reservations its runs left, but not one a run still holds,
  as a running resume's is, which counts what the upload stored. It says
  so on stderr, with that reservation's own ID, and exits 1 if it removed
  nothing. Giving that ID removes it all the same; other gates then leave
  the upload out until its next renewal puts it back, within 5 minutes.
  One whose run stopped renewing it without leaving it, as a killed run
  does, is no longer held once it expires, and the upload's ID removes it.
  A reservation's own ID names only reservations with that own ID, not an
  upload whose ID it is too.
- **Machines that aren't updated.** No cargoship before v0.56.0 reads or
  writes this file, so it neither drops the reservations nor refuses on
  them, and its uploads keep working. It doesn't reserve its own uploads,
  though, or count the others', so the cap holds only once every machine
  that shares the store is on v0.56.0 or later. A v0.56.0 machine doesn't
  reserve an upload that only a volume quota applies to, and counts no
  reservation against a volume quota, so a volume quota holds across
  machines only once every machine that shares the store is on v0.57.0 or
  later.
- **A volume quota counts the upload's size.** A reservation holds the size
  of the upload's files before compression, with what a resume's earlier
  runs stored: what the quota records. It holds it whether or not the gate
  could price the upload, so an upload it couldn't price, which a cost
  budget is checked without, is still reserved for the volume quotas, and no
  cost budget counts it. A reservation a v0.56.0 gate made holds no size, so
  a volume quota counts it at the bytes its cost was priced on: for a
  chunked upload, its files and the archive's allowance of 2.6 to 3.1 KiB a
  file, which errs high.
- **No cost budget or volume quota, no reservation.** A command whose
  upload neither applies to writes nothing to the file. Before v0.57.0 a
  volume quota alone made no reservation either.

Where the projection errs:

- **Before compression, with the archive's overhead.** What S3 will store
  isn't known until the upload runs, so the upload is priced on its files'
  size before compression and, for a chunked upload, an allowance for what
  the archive stores beside them: for each file, a tar header, a PAX header
  (counted for every file, since the gate can't see the owner ids and names
  that need one), its padding to 512 bytes and a chunk's end blocks: 2.6 to
  3.1 KiB a file with a source path of up to 256 bytes, more for a longer
  one; and zstd's headers, about 0.04% of the size at the smallest
  `--frame-size`, 64 KiB, which a resume cuts too: a state that records a
  smaller one frames at the default
  ([#2100](https://github.com/scttfrdmn/cargoship/issues/2100)). That errs high: for data
  that compresses, and for many tiny files, whose headers zstd mostly
  compresses away. A resume counts each file left, by its state or, if its
  source has grown since, by a scan of what the resumed run uploads, with the
  upload's exclusions and its include list (an `--incremental` run's changed
  files), at 3.1 KiB with the longest path in its source; a resume or
  migration that can't scan its source, at about 7 KiB. A direct upload
  stores each file as it is, so it gets no allowance. The volume quota counts
  the files' size alone, a resume's by the same count, so a grown source's
  new files too. Before v0.52.0 a chunked
  upload's archive overhead wasn't counted, so the gate erred low for many
  tiny files that don't compress
  ([#1970](https://github.com/scttfrdmn/cargoship/issues/1970)).
- **A fixed window that hasn't started** is projected from its first day: an
  upload made before then is charged what it would accrue in the window, and
  its requests, made before the window, are counted in it, which errs high.
- **An `--auto-tier` upload** is priced in the class it can land in whose cost
  in the window is the most.

The gate fails closed. A cost budget is enforced on the accrual ledger, so
when one applies and the ledger, or the budgets themselves, can't be used,
the upload is refused, with exit `1`, and the error names why:

- **Denied**: the credentials may not read the store's `accrual/` objects. The
  error names the object, the permission, and the `accrual/*` resource the
  policy needs ([The accrual ledger](#the-accrual-ledger)), and
  `s3:ListBucket` on the bucket: S3 answers the read of one of them that
  doesn't exist yet, such as a shard with no project in it, with `403` to
  credentials without it.
- **Newer**: a newer cargoship wrote the ledger. Upgrade to read it. v0.52.0
  through v0.53.0 say so of a ledger to which v0.54.0 wrote a resumed
  upload's entry, or the small objects of a `STANDARD_IA`, `ONEZONE_IA` or
  `GLACIER_IR` upload ([The accrual ledger](#the-accrual-ledger)), and
  v0.54.0 through v0.56.0 of one to which v0.57.0's `budget reconcile
  --adopt` wrote data dated before its snapshot.
- **Corrupt**: the ledger can't be parsed. It is kept as found.
- **The mirror**: S3 couldn't be reached, and the ledger was read from its
  local copy, which may be stale. Retry once the store can be reached.
- **The budgets from the mirror**: S3 refused or failed the read of the
  budgets, and they were read from the store's local copy, which may be
  stale: a budget lowered or set since isn't in it, and neither is another
  machine's upload since. So a volume quota is refused on it too, with "the
  volume quota can't be enforced". The error gives S3's.
  When S3 denied the read, the credentials need `s3:ListBucket` on the
  bucket and `s3:GetObject` on the store's objects; otherwise, retry once S3
  can be read. `budget status`, `budget status --global` and `budget list`
  say on stderr when the budgets they show came from the mirror.

```
Error: refusing: the cost budget can't be enforced: the budget store couldn't be reached, and was read from its local mirror, which may be stale, so the accrual ledger isn't saved from it; a budget isn't enforced on a copy that may be stale, so retry once the store can be reached (pass --ignore-budget to skip the budget check, the cost budget and the volume quota both)
```

```
Error: refusing: the cost budget can't be enforced: the budgets were read from the budget store's local mirror, which may be stale (last written 2026-12-01 09:30 UTC), because S3 couldn't be read: s3://research-data/budgets/: … AccessDenied …; S3 denied the read: grant s3:ListBucket on the bucket and s3:GetObject on the store's objects (pass --ignore-budget to skip the budget check, the cost budget and the volume quota both)
```

`--ignore-budget` skips the whole check, the volume quota too. A volume quota
alone, another project's cost budget, or no budget refuses nothing for the
ledger: the volume quota is checked on the records, and the
[uploads in flight](#uploads-in-flight). When the budgets came from
the mirror, though, the records did too, so a volume quota that applies is
refused there.

When the budgets came from the mirror and no cost budget or volume quota in it
applies, the upload goes ahead, but it warns on stderr why S3 couldn't be
read, and that a budget or quota set in the store since the mirror was last
written isn't enforced on this run:

```
⚠️  budget check: the budgets were read from the budget store's local mirror, which may be stale (last written 2026-12-01 09:30 UTC), because S3 couldn't be read: s3://research-data/budgets/: … AccessDenied …; no cost budget or volume quota in it applies to this upload, so it goes ahead, but a budget or quota set in the store since 2026-12-01 09:30 UTC isn't enforced on this run
```

## Checking status

```bash
cargoship budget status genomics-2026
```

```
Budget Status for Project: genomics-2026

History: since 2026-10-12 (50 days). The volume quota and the figures below are cumulative; the cost budget is enforced on its window.
Window: fixed, 2026-07-01 to 2027-06-30 inclusive (UTC): $310.20 accrued so far

=== Cost Budget ===
  Maximum Budget:    $5000.00
  Current Spending:  $1250.50
  Remaining:         $3749.50
  Usage:             25.0%
  Daily Burn Rate:   $25.01/day
  Projected in 30d:  $2000.80
  Status:            ✅ OK
  Reserved:          2 by the budget gate, counted until their records count them
    upload 20261201-3f9a6c2e1b0d4f57: in flight on host-b since 2026-12-01 09:12 UTC, renewed until 2026-12-01 09:27 UTC
    ⚠️  upload 20261129-0761351203073b89: stopped on host-a at 2026-11-29 14:02 UTC with data no record counts; held until 2026-12-06 14:02 UTC. Resuming it records it (`cargoship resume 20261129-0761351203073b89`). To delete what it stored, first check that it is your stopped run's: …

=== Volume Quota ===
  Maximum Volume:    2000.00 GB
  Current Volume:    480.00 GB
  Reserved:          31.20 GB, by 2 of the budget gate's reservations, counted beside the volume recorded until their records count them
  Remaining:         1520.00 GB
  Usage:             24.0%
  Daily Rate:        9.60 GB/day
  Projected in 30d:  768.00 GB
  Status:            ✅ OK
```

The `Reserved:` lines appear only while the budget gate holds reservations the
budget counts: here one upload in flight on `host-b`, and one that a stopped run
on `host-a` left, with its way on ([uploads in flight](#uploads-in-flight)). The volume
quota's line is new in v0.57.0.

The Window line gives an accrual under $0.01 to four decimals, and one under
$0.0001 as `< $0.0001` (it read `$0.0000`, as if nothing had accrued, before
[#2217](https://github.com/scttfrdmn/cargoship/issues/2217)).

The totals are everything recorded for the project. The volume check uses
them. The cost budget's section gives the recorded spend, cumulative, and a
projection from it, not the window's projected total that
[the gate](#the-budget-gate) refuses on, so it can read `OK` when the gate
refuses, and `OVER BUDGET` when it doesn't
([#1478](https://github.com/scttfrdmn/cargoship/issues/1478) moves it to the
ledger). With contract pricing, or any recorded savings, the spending line gives
the net figure, then the list and savings:

```
  Current Spending:  $1125.45 net (list $1250.50, savings $125.05)
```

 The **daily burn rate** is that total divided by the
calendar days of the project's history, from its first record through today.
**Projected in 30d** carries that rate 30 days forward, so you're warned when
the *trajectory* will pass a limit even if today's usage is fine. A status can
read `WILL EXCEED` (the 30-day projection is over the limit), `ALERT TRIGGERED`
(past the alert threshold), or `OVER BUDGET` (already over). It reads `UNKNOWN`
when the budget gate's reservations can't be read, or one of them can't be
counted, as every upload the limit applies to is refused then (since v0.57.0,
[#3025](https://github.com/scttfrdmn/cargoship/issues/3025); see
[uploads in flight](#uploads-in-flight)).

Add `--json` for programmatic use:

```bash
cargoship budget status genomics-2026 --json
```

In the JSON, `period_type` is `cumulative`, `period_start` is the date of the
project's first record (empty before any), and `period_end` is empty because
the budget never ends. `days_elapsed` and `total_days` are the calendar days of
that history, and `days_remaining` is 0. `current_spend` is the recorded net spend, and `current_spend_list_net` holds it at list and net, and
the savings (`list_cost`, `net_cost`, `savings`). `projected_eop_spend` and
`projected_eop_volume` are the totals `projection_days` (30) from today, and
`target_daily_rate` is the daily spend that would reach the budget at that point.

The **Window** line is the budget's [window](#budget-windows) and what the
accrual ledger accrued in it so far: the first term of what the gate
projects. In the JSON,
`window` has its `type` (`monthly`, `quarterly`, `yearly`, `fixed` or
`lifetime`), its first and last days, `start` and `end` (`YYYY-MM-DD`, the end
counted: `end_inclusive`), `timezone` (`UTC`), and `enforced`, `true`: the
gate enforces the window. A lifetime window's `start` is its first record's day,
and it has no `end`. `unsupported` says why a stored period counts as
lifetime, and `unavailable` why the accrual ledger can't give the window's
total. `window_accrued` is that total (`list_cost`, `net_cost`, `savings`),
absent when the ledger can't be read; the global budget's window is then
`unknown`, since the ledger holds it. `budget status --global` has the same
line and fields.

## Listing and removing

```bash
# List every configured project budget, with its window
cargoship budget list

# Remove a project's budget — it falls back to global limits
cargoship budget remove genomics-2026
```

## Where budgets are stored

Budgets and recorded spend are kept in one store: `~/.cargoship/budgets.json`
by default, `$XDG_DATA_HOME/cargoship/budgets.json` when `XDG_DATA_HOME` is set.
To keep them somewhere else, such as S3, shared by every machine that uses that
location, name the store in one of two places:

1. `CARGOSHIP_BUDGET_STORE`, a local path or `s3://bucket/prefix`.
2. `cost_control.budget_store_location` in the [config file](/guides/config/files),
   an absolute path, `~/path` or `s3://bucket/prefix`. The environment variable
   overrides it.

```yaml
cost_control:
  budget_store_location: s3://research-data/budgets
```

`upload`, `create upload`, `migrate`, `sync`, `resume` and `ghostship run`
enforce budgets from that store, and `budget`, `alerts`, the `cost` reports (such as `cost projects` and `cost forecast`), `dashboard` and `fleet monitor` read it.
`cargoship budget --store X` reads and writes `X` for that one command only. When
`X` isn't the store the budget-checked commands enforce from, it says so on
stderr and says how to point them at `X`.

An S3 store is read and written with the same AWS credentials and region as the
command's other requests: the config file's `aws.profile`, unless `AWS_PROFILE`
names another profile (since v0.51.0; before, the store always used the default
credential chain). `--profile` on `dashboard` and `fleet monitor` names the
credentials for their S3 target, so it doesn't apply to the store. Every machine
that shares the store needs a profile that can read and write `s3://bucket/prefix`.

Each machine keeps a local copy of an S3 store, written on each save to it, and
read only while S3 can't be: `~/.cargoship/budget-mirrors/<id>/budgets.json`
(under `$XDG_DATA_HOME/cargoship` when that is set), one directory for each
bucket and prefix, with the copy of its [accrual ledger](#the-accrual-ledger)
beside it. A copy is never written until the store is saved to, so on a
machine that hasn't saved to an S3 store since it was upgraded, a command that
can't read S3 fails rather than serving an old copy.

::: warning Fixed in v0.52.0: an S3 store's copy replaced the local store
From v0.14.0 to v0.51.1, every S3 store's copy was the default local store's
file: `~/.cargoship/budgets.json`, or the `CARGOSHIP_BUDGET_STORE` file when
that names one ([#1776](https://github.com/scttfrdmn/cargoship/issues/1776)).
Each save to an S3 store replaced that file's whole ledger with the S3
store's: the local store's budgets, its global budget, its alert channels and
its recorded spend. From v0.47.0 that was so also for an S3 store that
`CARGOSHIP_BUDGET_STORE` or `cost_control.budget_store_location` names. And
while one S3 store couldn't be read, another's budgets could be served in its
place.

To tell whether it happened on a machine, list both stores:

```bash
cargoship budget list --store ~/.cargoship/budgets.json
cargoship budget list --store s3://research-data/budgets
```

If the first lists the S3 store's projects instead of the local store's, a
save to the S3 store replaced the local store's budgets, global budget, alert
channels and recorded spend. Move the file aside, as
[recovery](/reference/recovery#the-budget-store-can-t-be-loaded) step 3 says,
then set the budgets (`budget set`), the global budget (`budget set --global`)
and the alerts (`alerts configure`) again. The local store's earlier spend
can't be recovered: nothing kept it.

Nothing is moved or copied for you. The old file doesn't say which store it
holds, and on a machine that used both kinds it mixes the two. Moving it
would leave the local store with no budgets, so nothing would be enforced,
and copying it to an S3 store's new copy would serve the wrong store's
budgets as that store's.

On a machine that named its S3 store only with `--store`, the budget-checked
commands enforced from the default file, which was that store's copy. Nothing
updates that file now, so set `cost_control.budget_store_location`, or
`CARGOSHIP_BUDGET_STORE`, to the S3 store, and they enforce from it.
:::

::: warning Changed in v0.47.0
The budget-checked commands used to read only `CARGOSHIP_BUDGET_STORE` or the
default store, and `cost_control.budget_store_location` was ignored
([#1330](https://github.com/scttfrdmn/cargoship/issues/1330)). A budget set with
`budget set --store X` was enforced only if the environment variable named `X`
too, and nothing said so. If your config file sets
`cost_control.budget_store_location`, those commands now enforce from that store.
:::

Several cargoship processes can use the same store at once, such as an upload,
a `budget set` and a `ghostship run`, on one machine or, with an S3 store, on
many. Each process saves only what it changed (each limit it set, the budgets
it removed, and the spend it recorded), merged onto the latest copy of the store
with a compare-and-swap write, so one process never reverts or deletes another's
budgets or spend. Two overlapping `budget set` runs on one budget, such as
`--cost 200` and `--volume 50`, both apply; if both set the same limit, the later
save wins. Since v0.56.0 uploads that run at once count each other against a
cost budget too, and since v0.57.0 against a volume quota, before either
records ([uploads in flight](#uploads-in-flight)).

The store keeps the latest 10,000 spend records. When a save goes over that,
the oldest records are folded into a carried-forward total for their project
(spend, volume, record count, and the dates of the first and last), so the
totals, the history's start date and the burn rate stay the same. Only the
per-record detail is gone. A project's breakdowns by region, storage class and
DVC stage show the carried-forward spend as one `(carried forward)` entry, so
they still add up to the total. Forecasts, burn-rate analyses, period reports
and DVC stage summaries are built from the kept records; in `--json` output
they carry `"partial_history": true` when their window reaches back into the
carried-forward records. A cargoship older than 0.47.0 drops those
carried-forward totals when it saves, so update every machine that shares an
S3 store.

If the store exists but can't be parsed, for example after a hand edit or a disk
error, cargoship stops using it. `budget`, `cost` and `alerts` commands fail with
an error that names the file, and no cargoship command overwrites it. Repair the
JSON, or move the file aside to start over with no budgets. Move its
[accrual ledger](#the-accrual-ledger) (`budgets.accrual.json` beside it) aside
with it, or the ledger keeps the spend the old file recorded, and the gate's
reservations (`budgets.reservations.json`), or a reservation a stopped run left
keeps counting against the same project names for up to 7 days
([uploads in flight](#uploads-in-flight)).

A store document over 256 MiB is refused the same way, unread (since v0.57.0,
[#3003](https://github.com/scttfrdmn/cargoship/issues/3003)): the budgets, the
accrual ledger, its listing record or the budget gate's reservations, a local
file or an S3 object. Each is read to at most that, so a planted multi-GB one
can't exhaust a gate's or a fleet agent's memory, and none is served from the
local mirror in its place. cargoship writes JSON, a kilobyte or less for each
record, entry, listing or reservation, so one of its own that size holds over
262,144 of them. Before you move one aside, look at how it starts and at its
size: one that isn't JSON, or holds far fewer, another writer made. One that is
cargoship's has outgrown what the release reads: keep it, and report it.

An S3 store keeps each budgeted project in an object of its own,
`projects/<project-id>.json`. An object whose budget names another project
(its `budget.project_id`), as a hand edit or a copy can leave it, is refused the
same way: cargoship can't tell which of the two projects the budget is for, so
it enforces neither. The error names the object and both projects. Set the
`project_id` to the project the object's name has, or move the object to the
other project's name.

`upload`, `create upload`, `migrate`, `sync`, `resume` and `ghostship run` check
budgets before they write anything, so a store they can't load stops them too. That covers a store that
can't be parsed, one they can't read, and an S3 store they can't reach with no
local copy cached. They refuse to start rather than treat it as "no budgets".
Fix the store, or pass `--ignore-budget` to go ahead without the budget check.
With no store at all, there is nothing to enforce and they proceed.

What each one checks, and records once it has stored its data:

| Command | Checked against | Size checked | Recorded |
|---|---|---|---|
| `upload --project P` | `P`, then the global ceiling | the source; with `--incremental`, the new and changed files the version stores | with `--project`, or whenever a budget store exists |
| `create upload --project P` | `P`, then the global ceiling | all the `SOURCE_DIR`s together, before the first; with `--resume`, the files the resumed upload stores (an interrupted `--incremental` run's change set) | each directory's upload, under the same rule as `upload` |
| `migrate --project P` | `P`, then the global ceiling | the files extracted from the archive | under the same rule as `upload` |
| `sync --project P` | `P`, then the global ceiling | the new and changed files | with `--project`, or whenever a budget store exists |
| `resume ID` | the project the upload's state records (its `--project`; a `ghostship run` cycle's writer id, when a budget store exists), then the global ceiling | the whole upload: what is left to upload, and what the interrupted runs stored (below) | the whole upload, under the same rule as `sync` |
| `ghostship run` | the writer id, then the global ceiling | each cycle's changes | each cycle, when a budget store exists, so a per-writer quota fills |

Before v0.55.0, `upload --incremental`, and `create upload --resume` of an
interrupted `--incremental` run, checked the whole source, though they store
only the files that changed and record what they stored. A small change to
a large source was refused by a cost budget or a volume quota that the
change was well under
([#2609](https://github.com/scttfrdmn/cargoship/issues/2609)). Whether the
files are priced as one object each (a direct upload) or packed into chunks
is the choice the upload makes for the files it stores.

Since v0.53.0 `resume` checks what the interrupted runs stored as well as
what is left to upload, since it records the whole upload
([#2199](https://github.com/scttfrdmn/cargoship/issues/2199)). The volume
quota counts both. A cost budget's window counts what was stored from when
the upload's first run started (the state's start time), or from the
window's start when that is later, with what is left from now. Before, the
part already stored was recorded without ever being checked, so a resume
that fitted the budget could take it over. `upload --resume` and `create
upload --resume` checked the whole source, but priced all of it from now;
they now price the part the interrupted runs stored from the first run's
start too. (`create upload --resume` on a host without the upload's local
state takes that start, and what was stored, from the partial manifest.) A
resume that the whole upload doesn't fit is refused before it stores
anything. What the interrupted runs stored stays stored and billed either
way: delete the upload, or raise the budget, to go on.

Each of these resumes records the upload with an
[accrual entry](#the-accrual-ledger) that starts when the first run did.
From then until the resume's record, the entry books what the interrupted
runs stored, at what S3 stores of it, and from the record on it books the
whole upload. Before v0.53.0 the entry started at the resume, so the storage
between the interruption and the resume was never booked. A direct `create
upload --resume` on a host without the upload's local state books the files
its partial manifest names stored, from that manifest's start, as the gate
prices them. Before v0.54.0 it booked only what the resume swept
([#2307](https://github.com/scttfrdmn/cargoship/issues/2307)). A resume that
finds the upload already stored (its final manifest written) books the whole
upload from the first run's start. A state saved without a start time is
booked from the record, as before.

Without `--project`, only the global ceiling applies. Each of these takes
`--ignore-budget` to skip the check. It skips only the check: what the
command stores is still recorded, as the table says, unless the store can't
be loaded, which a warning then says. Before v0.52.0 `ghostship run
--ignore-budget` recorded no cycle at all, so with a budget store the writer's
quota and spend left out every cycle it ran
([#2171](https://github.com/scttfrdmn/cargoship/issues/2171)).

### The accrual ledger

Since v0.52.0, cargoship also keeps an accrual ledger beside the store's
records ([#1444](https://github.com/scttfrdmn/cargoship/issues/1444)). It holds
one entry for each recorded upload in each storage class, with the size stored
and the rate it was priced at, so that storage can be costed by the day it
accrues rather than once when the upload is recorded. An entry holds both
sizes: the files' size before compression, which the volume quota counts,
and the bytes S3 stores of them, which its storage accrues on
([#1702](https://github.com/scttfrdmn/cargoship/issues/1702)). An entry
without the stored size, such as one built from a record written before
v0.52.0, accrues on the size before compression until reconcile measures it
(`resized`). A cost budget is
enforced on it ([The budget gate](#the-budget-gate)); the volume quota on the
records.

| Store | The accrual ledger |
|---|---|
| a local file, `budgets.json` | `budgets.accrual.json` beside it (a store file of another name gets `.accrual.json` added to its name), and reconcile's [listing record](#a-move-made-with-s3-replication), `budgets.accrual-listings.json` |
| `s3://bucket/prefix` | `prefix/accrual/v1/meta.json`, which also holds the global budget's [window](#budget-windows) and the first sightings of data no project's budget counts ([attributing it by hand](#attributing-uncounted-data-by-hand)) and the re-attributes and closes by hand under way ([changing an entry by hand](#changing-an-accrual-entry-by-hand)), and up to 16 shards, `prefix/accrual/v1/shard-NN.json`, and reconcile's [listing record](#a-move-made-with-s3-replication), `prefix/accrual/v1/listings.json`, which a budget gate doesn't read; the local copy of an S3 store is a `budgets.accrual.json` beside the local copy of its records, which names the S3 location it copies. It is read only while S3 can't be reached, only for that location, and nothing is saved from it |

No cargoship before v0.52.0 reads or writes these, and the store's own files
keep the format they have always had, so a machine that hasn't been updated
yet keeps working on a shared store. A record written by such a machine, or
before the update, gets its entry once, when an updated machine next saves
the ledger: with an upload, or another recorded operation. That save may ask
the AWS Price List for the record's prices, as the upload already does for
its own. A command that only reads the store, such as `budget status` or
`cost project`, asks it nothing for the ledger.

#### When an upload's entry starts

Since v0.57.0 an upload's entry books its storage from when its run began
storing, not from its record
([#3011](https://github.com/scttfrdmn/cargoship/issues/3011)). S3 bills each
object from when it is stored, so an upload that ran for days before it
recorded was billed for those days, and no entry booked them. A cost budget's
gate counted them while the run held its reservation
([Uploads in flight](#uploads-in-flight)), so once the record released it, a
window's total dropped by the upload's size over the run. The run began
storing no earlier than when its budget gate let it through, or when its
pipeline started, and the entry starts at whichever of the two is earlier.
The gate's time is the budget store's clock's, which the reservation was
counted from, so the record takes over from the reservation without the
window's total dropping. The entry books the upload's whole size from then,
which errs high, by what the run stored later, as it went on.

The entry's minimum storage duration and its requests stay at the record.
S3 counts each object's minimum from when that object was stored, so
counted from the run's start, data deleted before its minimum ends would
book the rest of the minimum from too early, which errs low in the window
that holds the deletion. Counted from the record, an upload in a class with
a minimum that is deleted before the minimum ends books more than S3 bills,
by at most its size over the time from the run's start to its record. The
requests are booked at one time, the record's, so a window that ends while
the run is still storing holds its storage, not its requests.

This holds for `upload`, `sync`, `resume`, `upload --resume`, `create
upload` with or without `--resume`, `migrate` and each `ghostship run`
cycle, and for the record of what a failed or refused run left stored. A
resume's own run is booked the same way: from the upload's first run's
start (above) the entry books what the interrupted runs stored until the
resume began storing, and the whole upload from then. The first run's start
is the earlier of the start its saved state records and the time the
interrupted run's gate counted its reservation from, which the resume's
reservation takes over ([Uploads in flight](#uploads-in-flight)), so a
state whose start is later than that gate, or that saved none, doesn't
drop the window's total at the record either. A refused `ghostship run`
cycle's record of what it left is booked from the cycle's start, as a
completed cycle's is, whether or not a cost budget held it. A record whose run's
start isn't known starts at the record, as before v0.57.0: one an earlier
release wrote, and one whose run's start is no earlier than the record, as
a clock that went back can give. A resume that finds the upload already
stored, and a `sync` that records a version it builds on, book the whole
upload from the first run's start: the earlier of the start its saved state
records and its manifest's `created_at`, which a resume keeps, and, for
`cargoship resume`, the time the interrupted run's gate counted its
reservation from. Before v0.57.0 such a resume booked it from the record
when the state saved no start time.

`budget reconcile --adopt` dates the data it adopts from its earliest
object's `LastModified`, when the first of it was stored, rather than from
the snapshot, where the ledger holds no entry of its upload, open or closed,
and no first sighting of it. The entry is still opened at the snapshot, and
what asks when an entry was opened reads that: a later `budget reconcile`
takes it for recent within its `--min-age` of the snapshot, a deletion
record dated before the snapshot leaves it open, as it leaves any entry a
listing measured after the deletion, and its minimum storage duration
counts from the snapshot, which errs high, as an upload's from its record
does (above). Otherwise it dates it as before: a copy S3
Replication makes keeps its source's `LastModified`, so dating a copy of
data the ledger counted elsewhere from it would count that data's past
twice. A listing that gives no `LastModified` dates it from the snapshot. A
copy whose source's entries were settled away before any run listed it, or
data a lifecycle rule moved into another class, which also keeps its
`LastModified`, errs high, by the time from when the first of it was stored
to when the copy, or the class, was made.

Since v0.57.0 the same holds for every other entry `budget reconcile` opens
from a time before its snapshot
([#3065](https://github.com/scttfrdmn/cargoship/issues/3065)): an adoption
dated from the data's first sighting, a move dated from its copy's
`LastModified` or by `--moved-at`, and an entry `--attribute` opens from
TIME. Each starts then, and is opened at the snapshot. Before, each was
taken for opened at its start: a reconcile within its `--min-age` of the
run that opened it judged it, and could close it as gone from a listing
that missed it, and a deletion record dated before that run closed data
the run listed as stored, both erring low. A `budget entry close` or
`reattribute` of such an entry is refused an `--at` before that snapshot,
as one of any entry is refused an `--at` before it was recorded. So its
storage before the snapshot stays with the project the reconcile booked it
to, as any entry's before its record stays with the project it was
recorded under: a `reattribute` from the snapshot on moves the rest, and
the two projects count the data once. The continuation it opens, as the
one of any entry `budget reconcile` or `balance --execute` opened, was
opened by the same listing, and a deletion record dated before that
listing leaves it as it leaves the entry, however many times the data is
re-attributed. The continuation records that itself, so this holds once
settlement has dropped the entry it continues, and it makes its file
format 3 (below). A continuation a release before v0.57.0 opened records
nothing of the kind. While the entry it continues is in the ledger, it is
read from that entry, so such a deletion record leaves it too, and a
`reattribute` of it records it again on the next continuation. Once
settlement has dropped that entry, such a deletion record closes it, as
those releases did.

Before v0.57.0, every release from v0.52.0 on booked an upload from its
record, so each window that held part of a run booked less than S3 billed,
by the upload's size over the part of the run in it. A resume, booked from
its first run's start since v0.53.0, left out what its own run stored the
same way.
Nothing corrects those past entries: a window that held long uploads those
releases recorded was low by that much.

Each of the ledger's files (and each of an S3 store's objects) names its
format ([#2306](https://github.com/scttfrdmn/cargoship/issues/2306)).
Since v0.54.0, a file is format 2 when it holds any of these entries:

- a resumed upload's, which books what its interrupted runs stored (above,
  [#2199](https://github.com/scttfrdmn/cargoship/issues/2199));
- a `STANDARD_IA`, `ONEZONE_IA` or `GLACIER_IR` upload's that records its
  small objects ([#2198](https://github.com/scttfrdmn/cargoship/issues/2198)).
  An upload records them when it knows each object's size, as a `sync`
  always does. These classes bill each object under 128 KB at 128 KB. Since
  v0.54.0, `migrate`, a resume that deletes what a stopped run left, and an
  upload recorded from its manifest record them too, and so does an entry
  `budget reconcile` opens for an upload's whole data in such a class, with
  `--adopt` or for a class none of its entries is in
  ([#2275](https://github.com/scttfrdmn/cargoship/issues/2275)). Since
  v0.55.0, so do the continuation `budget entry reattribute` opens of such
  an entry, and the entry `balance --execute` opens for its new chunks in
  such a class ([#2608](https://github.com/scttfrdmn/cargoship/issues/2608));
- a carried-forward entry re-priced to its ceiling (below,
  [#2280](https://github.com/scttfrdmn/cargoship/issues/2280)). An older
  build would refuse that re-pricing and take the file for a damaged one.
- since v0.57.0, an upload's whose run's start is known, which books its
  storage from then ([above](#when-an-upload-s-entry-starts),
  [#3011](https://github.com/scttfrdmn/cargoship/issues/3011)): nearly every
  upload's, in any class. A build that dropped it would take the record to
  have been made when the run started: it would book the requests there,
  and `budget reconcile` would take data recorded within its `--min-age`
  for older.

Since v0.57.0, a file is format 3 when it holds any of these entries:

- one `budget reconcile` opened at its snapshot and dated before it
  ([above](#when-an-upload-s-entry-starts)): an adoption `--adopt` dated
  from its data's `LastModified` or from its first sighting, a move dated
  from its copy's `LastModified` or by `--moved-at`, or an entry
  `--attribute` opened from TIME
  ([#3065](https://github.com/scttfrdmn/cargoship/issues/3065)). Releases
  before v0.57.0 read such an entry as opened at its start: they would take
  it for older than it is, and close it from a listing or a deletion record
  made before it was opened, which errs low. An entry dated from the
  snapshot, as an adoption whose listing gives no `LastModified` is, or a
  move `--moved-at` dates at it, doesn't raise the format;
- the one `balance --execute` opens for its new chunks, booked from when it
  stored the first of them
  ([Balancing data opens a cohort](#balancing-data-opens-a-cohort),
  [#3083](https://github.com/scttfrdmn/cargoship/issues/3083)). Releases
  before v0.57.0 refuse such an entry. One booked from the balance's record,
  as one whose first store isn't known is, isn't format 3;
- the continuation `budget entry reattribute` opens of an entry `budget
  reconcile` or `balance --execute` opened, whether that entry is dated
  before its snapshot or not, and the continuation of such a continuation,
  however many times the data is re-attributed, including one of a
  continuation a release before v0.57.0 opened, while the entry that one
  continues is in the ledger
  ([above](#when-an-upload-s-entry-starts),
  [#3065](https://github.com/scttfrdmn/cargoship/issues/3065)). Releases
  before v0.57.0 read it as a continuation of an upload's own entry, and
  would close it from a deletion record dated before the listing that
  opened the entry, which errs low. An S3 store keeps it with its own
  project's entries, so its object is format 3 when nothing else in it is,
  and stays so once settlement has dropped the entry it continues. A
  continuation of an upload's own entry isn't format 3.

v0.54.0 through v0.56.0 refuse a format-3 file as one a newer cargoship
wrote, as v0.52.0 through v0.53.0 refuse a format-2 one (below): the ledger
turns to format 3 with the first such entry, so upgrade every machine that
shares the store to v0.57.0 before any of them runs `budget reconcile
--adopt --apply`, which adopts, books moves and attributes data, `balance
--execute`, or `budget entry reattribute --apply` of an entry a reconcile
or a balance opened.

Any other file is format 1, which every release since v0.52.0 reads. A
build that doesn't know these fields drops them when it saves. Without them
it would bill those two kinds of entry low. In the other classes it bills the
same or higher: `STANDARD` and the archive classes bill no object by its
size, and `INTELLIGENT_TIERING`'s monitoring fee is then charged on as many
objects as the bytes can hold.

v0.52.0 through v0.53.0 refuse a format-2 file as one a newer cargoship
wrote ([The budget gate](#the-budget-gate)): they neither read nor write the
ledger, and refuse an upload that a cost budget applies to. (A release
before v0.52.0 doesn't read the ledger at all.) The ledger turns to format 2
with the first such entry a v0.54.0 machine writes to it. Upgrade every
machine that shares a budget store to v0.54.0 before any of them makes a
resumed upload, or one to those three classes, runs `budget reconcile
--apply` on a store with such data (an entry it opens there is format 2
too), or saves a store that holds a carried-forward entry v0.52.x priced
above its ceiling (below). The v0.53.0 machines then refuse their budgeted
uploads until they are upgraded.

Since v0.57.0 nearly every upload's record is format 2, a `STANDARD`
upload's included, so v0.52.x and v0.53.0 no longer share a ledger a v0.57.0
machine writes to. Upgrade them before the first v0.57.0 machine records an
upload; until then they refuse their budgeted uploads, and record what they
upload with `--ignore-budget`, or under a volume quota alone, on the store's
records only, which a later save adopts. v0.54.0 through v0.56.0 read the
v0.57.0 entries, apart from what a resume's interrupted runs alone stored
before its own run began (`earlier`): they book the whole upload from the
first run's start instead, which errs high.

Before v0.54.0 both fields were written in format 1. A v0.52.x save
rewrote any file that held them, and dropped them for good. An entry they
were dropped from is billed on its average object size, and a resumed
upload's entry from its record, as before #2198 and #2199. Both err low. The
first v0.54.0 save writes again, in format 2, any file v0.53.0 wrote with
such an entry in it.

The entry's monthly prices are the storage rate and, where the class has
them, the archive classes' per-object overhead and Intelligent-Tiering's
monitoring fee. The entry books them every month for as long as it is
stored, and they are priced in the first of these ways that applies:

- **The AWS Price List prices the record's region and class.** The monthly
  prices are the Price List's, as an upload's own entry is priced (which
  needs `pricing:GetProducts` for the credentials), so they are exact. Nothing else changes them. The monitoring fee is
  cargoship's built-in table's, as it is for an upload.
- **It doesn't, and the record is outside `us-east-1`** (or names no region).
  The built-in table holds only `us-east-1`'s prices. Where the ledger holds
  entries of the same region and class that an upload priced from the Price
  List, theirs are the region's prices, and the storage price is theirs,
  higher or lower than the record's cost would make it; `STANDARD`'s entries
  price the archive classes' overhead the same way. Otherwise, when the
  record cost more than the table prices a month of its storage and its
  upload requests, the monthly prices are raised by as much as the record
  was dearer. This errs high: nothing tells how much of the difference was
  the region's prices and how much was requests for more objects than the
  table assumes. At the default chunk size that is about the region's
  premium; a small `--chunk-size-mb` makes many objects, and raises it
  further. Either way each monthly price is raised no further than a
  ceiling for its class, the highest premium over `us-east-1` that any
  region charged for it on 2026-12-07 (UTC), ×1.1 for headroom, then rounded
  up to two decimals, and what the record cost beyond that is booked once
  (below), not every month
  ([#2266](https://github.com/scttfrdmn/cargoship/issues/2266)). A
  `DEEP_ARCHIVE` record that live pricing charged at the staging rate (21
  times the class's price, from v0.14.0 through v0.48.0) is priced at
  `DEEP_ARCHIVE`'s ceiling, not at 21 times.

  | Class | Ceiling (× the table's) |
  |---|---|
  | `STANDARD`, `INTELLIGENT_TIERING` | 1.94 |
  | `STANDARD_IA`, `ONEZONE_IA` | 1.95 |
  | `GLACIER_IR` | 2.29 |
  | `GLACIER` | 2.34 |
  | `DEEP_ARCHIVE` | 3.56 |
  | `REDUCED_REDUNDANCY` | 1.50 |
  | `EXPRESS_ONEZONE` | 1.94 (19 regions; `sa-east-1`, 0.194 against 0.11: ×1.7636, ×1.1 = 1.94) |

  A record of a class cargoship doesn't upload to (`REDUCED_REDUNDANCY`,
  `EXPRESS_ONEZONE`, or one it doesn't know) is priced as its own class
  where the table has that class's price, and otherwise at the table's
  highest. Its evidence is `STANDARD`'s, so its ceiling is the lower of its
  class's and `STANDARD`'s.

  So a record that cost little more than the table prices it (large
  objects, or a machine that priced it from the table because it couldn't
  reach the Price List either) still gets its region's price. With no such
  entry, it keeps the table's prices, which can be below the region's. A
  region added later, or a price raised later, can exceed its class's
  ceiling, and its records are then priced below their region's price by
  the difference.

  The save that adopts such records warns once, "have no AWS Price List
  price for their region", unless the entries are provisional (below). To
  price one at its region's rate later, allow `pricing:GetProducts`, and
  run `budget reconcile PROJECT --location
  s3://bucket/prefix --apply` with the location its upload is stored in:
  an entry adopted from a release before v0.52.0 has no location, and
  reconcile re-prices it only in a run that locates it
  ([re-pricing](#re-pricing)).
- **It doesn't, and the record is in `us-east-1`.** The monthly prices are
  the table's, erring high where the table can't price the class exactly.
  The ledger's own entries can raise them, no further than 1.10 times the
  table's, since the table holds `us-east-1`'s prices: evidence above that
  is a price raised since the table was verified, or an entry priced wrongly.
  Nor further than the record's own cost over the table's, so a record that
  cost what the table prices it keeps the table's prices.

In every case the entry's first calendar month, from its start to the same
time a month on, costs at least what the record cost, at list prices: what
the monthly prices and the requests don't reach is booked once, at the
upload, as requests, so no later month books it again. Storage in that
month accrues by calendar day, as S3 bills it, so it isn't a flat month of
storage unless the two calendar months it runs over are as long. The rest
is booked against the cheaper of the two, that month or a flat month. So
where the entry's prices would book less than the record cost, its first
calendar month costs exactly what the record cost from a short month, as
from mid-February. From a long one, as from mid-January, it costs about 5%
of a month's storage more, and up to about 10% more toward the end of
January. Before v0.54.0 the floor compared the record with a flat month
only, so a record from mid-February booked about 5% of a month's storage
less than it cost in its first month, and up to about 10% less toward the
end of February
([#2455](https://github.com/scttfrdmn/cargoship/issues/2455)). An entry
adopted since then from a short month costs that much more over its life,
booked once; no entry costs less.

When the save can't get an answer from the Price List, what happens depends
on why. Either way the entry is stored, so the ledger counts the record even
if an older release later trims or wipes it, and the save warns once. After
a failure that every other lookup would meet too (no answer, or refused
credentials) it asks nothing more for 15 minutes; a query the Price List
rejects stops only that lookup.

| The Price List | The record's entry |
|---|---|
| doesn't answer (no network, a timeout, a reset connection, throttling, a server error), doesn't take the credentials (expired or not recognized), or the command was cancelled | Stored now, priced from the table as above, and marked provisional. The first later save the Price List answers re-prices it at the Price List's prices, from the record's time, the months already settled included, and clears the mark. It is re-priced once. One exception: an entry deleted in full, and settled into its project's history, before then is no longer in the ledger, and keeps its provisional prices. A cancelled command still takes a price the Price List gave earlier in the same run. |
| refuses the credentials (no `pricing:GetProducts`), lists no price for the region and class, or rejects the query | Stored now, priced from the table as above, for good, since a later save would get the same answer. |

When the upload's own entry, which failed to save, later takes over
another machine's adoption of its record, whichever row priced the
adoption, the upload's prices replace the adoption's from the record's
time, the months already settled included, unless the adoption was deleted
in full and settled first.

The warning says which: "couldn't be reached" (no response), "throttled or
failed the request", "credentials were expired or not recognized", "refused
the request", "has no S3 prices for" the region, "doesn't list this price",
or "rejected the request".

An upload's entry that failed to save is kept for the next save the same
process makes, which saves all of it, as `ghostship run` does with its next
cycle. A process that ends first, as an `upload` does, leaves the record to
a later save's adoption. The record
doesn't carry the upload's small objects or what a resume's interrupted runs
stored, so the adopted entry is billed on its average object size, and a
resumed upload's from its record. Both err low. The failed save warns of
such entries: "record what their uploads' records don't"
([#2308](https://github.com/scttfrdmn/cargoship/issues/2308)).

Records already folded into a carried-forward total become one entry for their
project. It errs high: `STANDARD`, the dearest class cargoship uploads to, on
the records' raw bytes, from the first record's time. The totals keep no
region, class or object count, so it is priced as a record that names no
region: when the records cost more than that books in its first month, its
monthly price is raised by as much as they were dearer, up to `STANDARD`'s
ceiling (×1.94 the table's), and the rest of what they cost is booked once,
in its first month
([#2278](https://github.com/scttfrdmn/cargoship/issues/2278)). Most of a
difference that large is requests for more objects than the totals count,
which no later month books again.

v0.52.0 to v0.52.2 raised a carried-forward entry's monthly price by the
whole difference, with no ceiling, and nothing re-priced it afterwards.
v0.53.0 caps a new entry, but leaves one v0.52.x stored as it was, so a store
any v0.52.x save adopted carried totals into may hold one. From v0.54.0, the
first save of the ledger (with an upload, or another recorded operation)
caps such an entry at `STANDARD`'s ceiling from that save on. Its net price
is scaled as its list price is, so the contract pricing it was stored under
is kept, whatever the saving machine's is, and never rises; an entry a
price override priced keeps the override's price. What it accrued before
the save stays as it was, including the days already settled into the
project's digest. The save logs one note per entry it re-prices to stderr,
naming the project and the old and new price per GB-month, list and net.
Each entry is re-priced once; later saves leave it alone
([#2280](https://github.com/scttfrdmn/cargoship/issues/2280)).

The re-priced entry is written in ledger [format 2](#the-accrual-ledger), so
from that save on v0.53.0 and earlier refuse the ledger, as they do any
format-2 ledger, and with it every upload a cost budget applies to, until
they are upgraded (or run with `--ignore-budget`). Any save does it, so in a
fleet the first upgraded agent's first cycle does. To tell whether a store
holds such an entry, install v0.54.0 on one machine and run a command that
only reads the store, such as `cargoship budget status <project>`: it writes
nothing, and warns once, on stderr, of each entry the next save re-prices
("… is capped at … by this release's next save of the store …"). If it
warns, upgrade every machine that shares the store together, rather than
the agents first. If it doesn't, this re-pricing doesn't change the store's
format (the other format-2 entries above still do).

A record that leaves the store keeps its entry. One folded into a
carried-forward total isn't counted a second time, and one that a release
before v0.47.0 dropped (those releases keep no total) still counts. Records
can come back, when a v0.14.0 machine saves a copy of the store it read
before another machine trimmed it, or when a backup of the store is restored.
A record that comes back keeps its one entry, and once an updated machine has
seen it back, leaving again doesn't count it again. Two cases can count such
a record twice, erring high: a record that had no entry of its own (a
carried-forward entry stood for it) is given one when it comes back, and a
record that comes back and leaves again with no updated machine seeing it in
between can be counted again by a carried-forward entry. Carried-forward
totals can shrink while their oldest record stays the same (the same
causes). That is taken as a rollback, not a new start: the records they
carried stay counted, once, and each record trimmed into them since is
counted once, by its own entry or, with none, by a carried-forward entry.
That needs an updated machine to save once between the restore and the
trims that follow it. With no such save, a record with no entry of its own
that is trimmed in that time can be lost, erring low. Only totals that start
again, from nothing or from a later record, are counted afresh.

Every machine that shares an S3 store needs `s3:GetObject` and `s3:PutObject`
on the ledger's objects as well as on the store's. A policy scoped to
`global.json` and `projects/*` is not enough:

```json
{
  "Effect": "Allow",
  "Action": ["s3:GetObject", "s3:PutObject"],
  "Resource": [
    "arn:aws:s3:::research-data/budgets/global.json",
    "arn:aws:s3:::research-data/budgets/projects/*",
    "arn:aws:s3:::research-data/budgets/accrual/*"
  ]
}
```

A ledger cargoship can't use is warned of by every command that loads the
store, naming the object, and the budget-checked commands refuse an upload a
cost budget applies to ([The budget gate](#the-budget-gate)); `--ignore-budget`
skips the check. A volume quota alone refuses nothing for the ledger, though
since v0.57.0 its gate refuses when the
[reservations](#uploads-in-flight) beside it, under the same `accrual/*`,
can't be read or written:

- **Access denied.** The warning names the object, the permission, and the
  `accrual/*` resource the policy needs. The ledger isn't written, and its
  entries are made once the policy allows it.
- **A newer cargoship wrote it.** This one doesn't read it and never writes it.
  Upgrade cargoship.
- **It doesn't parse, or holds a value no cargoship writes**, such as a negative
  size. It is never overwritten, so it is kept for diagnosis. Repair it, or move
  it aside (the local file, or the S3 objects under `accrual/`) to start the
  ledger again: the next save makes an entry for each of the store's records.

::: warning Grant the accrual permissions before you upgrade
Before v0.52.0's gate, a ledger cargoship couldn't use only warned. A machine
that uploads under a cost budget now refuses in these three cases, as it
refuses a store it can't load, so grant the `accrual/*` permissions before you
upgrade it. Since v0.57.0 a machine that uploads under a volume quota alone
needs them too, for the reservations: its gate refuses when it can't read or
write them.
:::

### Deleting data closes its entries

`delete`, `dataset prune`, `scuttle` and `ghostship scuttle --purge-data`
record what they delete in the ledger
([#1473](https://github.com/scttfrdmn/cargoship/issues/1473)), so deleted data
stops accruing there:

- Each lists the upload's objects just before it deletes them, and again
  after. What S3 confirmed deleted closes the upload's entries. What the
  listing after still finds stays open, at the size listed. An upload none of
  whose data is left is closed in full.
- Data deleted before its storage class's minimum storage duration ends books
  the rest of the minimum at the deletion, as S3 charges it. For example,
  STANDARD_IA and ONEZONE_IA have 30 days and GLACIER_IR 90. The
  `Budget store:` line gives it net, as budgets count it, with list and
  savings beside it when contract pricing is configured.
- When that early deletion takes or keeps a project's cost budget, or the
  global one, over its limit, the command warns, naming the budget, its limit
  and what its window has accrued, as `budget status` gives it. It says the
  deletion "takes" the budget over when it crossed the limit, and "adds to"
  it when the budget was already over. It never refuses the
  deletion, since what is deleted is gone either way; the budget gate refuses
  the uploads after it. Only a budget whose window holds the deletion is judged: a fixed
  window that has ended, or hasn't started, doesn't count it.
- The uploads it closes are those the deleted objects belong to, not only
  the ones it set out to delete. A version's compacted manifest names objects
  of the versions an earlier prune deleted, so a prune or delete of it closes
  what it deletes of theirs too. `scuttle` and the purge close every upload
  under the prefix they delete. A `scuttle` of a prefix inside an upload's
  root, such as `<prefix>/uploads/<id>/files/sub/`, deletes part of the
  upload: it lists the rest of the upload's root after the deletion, and the
  entry stays open on what is left there
  ([#2216](https://github.com/scttfrdmn/cargoship/issues/2216)). Before
  v0.53.0 it closed the whole entry, and a `budget reconcile` found the rest
  untracked. When S3 refuses that listing, the scuttle names the upload and
  leaves its entries open as they are.
- An object belongs to the upload whose root it is under, the outermost
  `uploads/<id>/` in its key that is an upload: one with an open entry, or
  whose manifest is listed, final or partial (an interrupted upload's). A
  direct upload of a local copy of a CargoShip bucket stores
  `uploads/<x>/files/uploads/<y>/f.txt`, which is x's: deleting it closes x,
  and leaves y open. An upload stored inside another's root, at
  `<prefix>/uploads/<x>/nested`, whose open entry records that location, is
  the exception: its objects there are its own
  ([#2687](https://github.com/scttfrdmn/cargoship/issues/2687)). A prefix may
  hold a segment named `uploads`
  (`uploads/2024/uploads/<x>/`), which isn't an upload. The one case it
  can't tell is an upload with no entry and no final or partial manifest
  that holds such a copy of an upload recorded with no location (before
  v0.52.0). Deleting the copy then closes the copied upload's entry. An
  entry recorded with a location isn't closed this way, since one recorded
  under another location is left (below).
- A direct upload before v0.52.0 to a prefix with an interior `//`, or a `.`
  or `..` segment, stored its files under the prefix cleaned
  (`x/y/uploads/<id>/` for `s3://b/x//y`), and `delete` and `dataset prune`
  delete them there. They list that root too, and count those files as the
  upload's, as `budget reconcile` does
  ([#2110](https://github.com/scttfrdmn/cargoship/issues/2110)). That
  includes counting all of an upload's files there or none. Before v0.55.0
  it also meant counting none in a root that holds another upload's
  manifest. Since v0.55.0 `delete` and `dataset prune` count every object
  in the root, whatever manifest it holds, wherever the upload may have
  stored there
  ([#2688](https://github.com/scttfrdmn/cargoship/issues/2688),
  [#2783](https://github.com/scttfrdmn/cargoship/issues/2783), below). With
  none counted, the deletion counts only the upload's objects under the
  location's own `uploads/<id>/`. That root needs `s3:ListBucket` on the prefix cleaned
  (see [Reconcile permissions](#reconcile-permissions)). When S3 refuses the
  listing, only that upload goes unrecorded: the command names it, and its
  entries stay open. What is left of it under the prefix cleaned, which no
  manifest names once the deletion removes the upload's, stays billed until
  you remove it. `budget reconcile --apply` keeps the entries open while the
  upload's root there holds objects, or S3 denies listing it, and closes them
  once nothing of the upload is stored there or under its location (see
  `manifest_only`, under [Reconciling](#reconciling-the-ledger-with-s3)).
  They count with those files the copies a resume by v0.52.0 kept there of
  the files it stored again, which the resume booked
  ([#2126](https://github.com/scttfrdmn/cargoship/issues/2126)). So a delete
  that keeps one, in an upload root below the upload's own, leaves the
  entry open on it. Since v0.55.0 it does so where that root holds an
  object named like a manifest too: the resume books the copy there, as no
  name tells whether it is this upload's or another's
  ([#2821](https://github.com/scttfrdmn/cargoship/issues/2821)). Before, such
  a copy was taken for that upload's and not counted
  ([#2165](https://github.com/scttfrdmn/cargoship/issues/2165)). They also count what the deletion leaves in the upload's
  `files/` root there that the resume's sweep keeps and books, by the
  sweep's own rule ([#2163](https://github.com/scttfrdmn/cargoship/issues/2163)).
  That is any object in an upload root below the upload's own that holds no
  manifest, which may be another upload's, so the deletion keeps it, and any
  object that is neither a file the manifest records nor a copy of one, which
  a resume may have kept and booked, or not. Since v0.55.0 it is also any
  object in an upload root below the upload's own that holds an object
  named like a manifest, the object so named included, which the resume
  keeps and books ([#2821](https://github.com/scttfrdmn/cargoship/issues/2821)). The entry stays open on them,
  and the command names them: once it removes the manifest, nothing else
  does. Once you know they are no other upload's, remove them. `budget
  reconcile --apply` keeps the entry open while the upload's root there,
  `x/y/uploads/<id>/`, holds any object, and closes it once nothing is left
  there, so the command names too what else that root holds, which it
  doesn't count. While another upload's manifest is in that root, the entry
  stays open, which errs high. An object no resume booked is counted as left
  all the same, so the close records the deletion of the files short by its
  size, the deletion being what is open less what is left, and records none
  of it when the object is at least as large as the entry. The reconcile
  that closes the entry once the object is gone books the rest: the
  deletion is booked late, and errs high until then. Before v0.55.0, of the
  objects the manifest doesn't record there, nothing in a root that holds a
  manifest was counted: it was taken for that upload's, by the name alone,
  and the resume didn't book it either. An object
  with a `.` or `..` segment in its key, which no sweep keeps, isn't counted. When the listing that tells whether such a
  root holds one fails, the upload goes unrecorded, named, and its entries
  stay open, as `budget reconcile` holds it. They count none of an upload
  whose files they count none of. In a root S3 denies them listing, they leave the copies, and the
  deletion lists the upload's root there to count them; when S3 refuses
  that too, the upload goes unrecorded, named, as above. A role whose
  `s3:ListBucket` has an `s3:prefix` condition on the prefix as typed is
  refused both, so each direct upload under such a prefix goes unrecorded,
  one stored since v0.52.0, which has no copies, too, and its entries stay
  open, which errs high, until a `budget reconcile --apply` that S3 lets list
  the prefix cleaned. The warning names the copies the deletion would have
  removed: once it removes the manifest, nothing else does. Answer no at the
  prompt, allow `s3:ListBucket` on the prefix cleaned, and run it again.
  After a `--yes` or `--force`, remove them by hand, as the warning says:
  `budget reconcile --apply` keeps the entries open until their root there
  holds nothing.
- Since v0.55.0 `delete` counts the upload's root under the prefix cleaned,
  `x/y/uploads/<id>/` for `x//y`, whole, wherever the upload may have stored
  there: where the manifest it reads records files of it there, or copies a
  resume kept of them, or where its listing of that root, before it asks,
  finds objects there. That holds on every path: an upload's with a final
  manifest, an interrupted one's, and one with no manifest, whatever the
  manifest records there. Anyone who may write under the prefix
  can put a manifest in place of a direct upload's before v0.52.0, whose
  files are there: a chunked one records none of them, and a direct one may
  record one of many. Before, the record counted only what that manifest
  recorded there, found nothing of the upload left, and closed its entry
  whole while the rest stay billed, which errs low. Now the record lists the
  root itself, before the deletion and after it, and counts every object
  there as the upload's: in `files/` and outside it (v0.31.0 to v0.43.x
  stored such an upload's files directly in the root), one stored there
  while `delete` runs too, and whatever manifest the root, or an upload root
  below it, holds. The entry stays open on them, and closes by what was
  deleted of what it measures. This replaces, for `delete`, and since
  [#2783](https://github.com/scttfrdmn/cargoship/issues/2783) for `dataset
  prune` (below), the rules above for copies and for what a resume's sweep
  keeps there. No manifest there, however it reads, is taken as proof that the
  objects are another upload's. So where the root genuinely holds another
  copy of the upload, or another upload, the entry counts those objects too,
  and books high until they're gone. `delete` lists the root once it knows
  what it deletes, and names each object there that it doesn't take as `Not
  deleted:`. A `budget reconcile` that lists the prefix cleaned may still
  close the entry by a manifest's name there
  ([#2801](https://github.com/scttfrdmn/cargoship/issues/2801)). Where the
  root holds an object named like a manifest of the upload stored at `x/y`,
  `Not deleted:` says that they may be that upload's. With a budget store, it
  names `budget reconcile --location s3://b/x/y --apply`, which finds it
  there if it is a copy of the upload, keeps the entry open, and names the
  run with `--adopt` that closes it and opens one for the copy, as S3 bills a
  move. Where an open entry of the upload at `s3://b/x/y` counts the copy
  already, as one `--adopt` opened there does, both entries bill it, which
  errs high, until that reconcile closes the deleted upload's entry as
  `gone`. Or close it by hand with `cargoship budget entry close PROJECT
  --upload ID --location s3://b/x//y --class CLASS --at TIME --note "WHY"
  --apply`, as `delete` names it. When S3 denies the record's listing of
  the root, the upload goes unrecorded, named, and its entries stay open as
  they are, which errs high. When it denies only `delete`'s own listing,
  before it asks, of a root whose files or copies the manifest records,
  `delete` says so (`Not looked at:`), and the record counts what its own
  listings find. So it does when that listing fails any other way, as on a
  503, a throttle or a timeout, whatever the manifest records there
  ([#2688](https://github.com/scttfrdmn/cargoship/issues/2688)).
  For any other upload, a chunked one of today among them, the record counts
  the delete as v0.54.0 did and nothing is said of that root, so a role
  whose `s3:ListBucket` covers only `x//y/*` has the close recorded. That
  leaves two residuals, which err low. Where S3 denies `delete`'s listing of
  the root and the manifest records nothing there, as a chunked manifest
  written over a direct upload's records nothing, the record closes the
  entry whole, while what the root holds stays billed. Allow `s3:ListBucket`
  on `x/y/uploads/` for it to be counted. And an object stored in a root
  that was empty when `delete` listed it, before it asks, isn't counted
  either ([#2816](https://github.com/scttfrdmn/cargoship/issues/2816)).
- Since v0.55.0 `dataset prune` counts the root there of each version it
  removes the same way, wherever the version may have stored there, and
  names what it leaves there as `Not deleted:`, before it asks and in a dry
  run ([#2783](https://github.com/scttfrdmn/cargoship/issues/2783),
  [#2832](https://github.com/scttfrdmn/cargoship/issues/2832)). Before, its
  record counted only what the version's manifest binds there. A chunked
  manifest written over a direct version's binds none of its files, so the
  record didn't list the root at all. A direct one recording one of the
  version's files there had it count that one alone, and nothing counted the
  rest in the v0.31.0 to v0.43.x layout, which stored them in the root
  itself, outside `files/`. And an object stored there once prune had
  planned was counted for none. Each closed the version's entry whole while
  what the root holds stays billed, which errs low. Now the record lists the
  root itself, before the deletion and after it, and the entry stays open on
  every object there, whatever manifest the root holds, as for `delete`
  above, with the same notice where the root holds an object named like a
  manifest of the upload at `x/y`, and the same residuals: a chunked version
  of today, by a role denied listing `x/y/uploads/`, has its close recorded
  as v0.54.0 did, and a root empty when prune listed it isn't counted
  (#2816). An object there that a version prune keeps reads, or that another
  manifest under the prefix names, and the copy a resume kept of such a
  file, which prune keeps with it, isn't named as `Not deleted:`. It is
  counted on a line of its own instead: `Still named: N object(s) (SIZE) in
  s3://b/x/y/uploads/<id>/ stay, named by upload ...`, with at most three
  upload IDs, then `+N more`. Before #2783, of such objects, the pruned
  version's entry counted only what its manifest bound there: the files it
  records, which it counts as left while a kept version reads them, as the
  kept version's entry counts only what that version stored
  ([#1473](https://github.com/scttfrdmn/cargoship/issues/1473)). Since
  #2783 it counts every object in the root, those another manifest names
  included, each counted in the output, and stays open on them until they
  are gone. One more
  residual errs high. Where an upload root below the version's there holds
  another upload's manifest, everything in it, a copy a resume kept there
  among it, counts on the pruned version's entry, as for `delete`. v0.54.0
  left such a copy out as the other upload's
  ([#2165](https://github.com/scttfrdmn/cargoship/issues/2165)). The rule is
  the simple one: every object left in the root counts, inside `files/` or
  outside it, whatever its key's shape. `Not deleted:` names them. A `cargoship budget reconcile --location s3://b/x//y --apply` keeps
  the entry open while that root holds any object
  ([#2136](https://github.com/scttfrdmn/cargoship/issues/2136)). So once
  you know they are the other upload's, close it by hand with `cargoship
  budget entry close PROJECT --upload ID --location s3://b/x//y --class
  CLASS --at TIME --note "WHY" --apply`.
- `delete` of an upload held rooted, whose manifest records `/p`, deletes
  its objects under `/p/uploads/<id>/` too, where a release before v0.44.0
  stored an upload to `s3://b//p`, and a v0.44.0–v0.51.1 resume of its
  state stored the data. It also deletes them under `/x/y/uploads/<id>/`
  for `s3://b//x//y`, where such a release stored a direct upload's files.
  Its record lists those roots with the others, before the deletion and
  after, and counts what is under them as the upload's
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)):
  - In the layout such a release left itself, the manifest is under
    `/p/uploads/<id>/` too (for `s3://b//x//y`, under
    `/x//y/uploads/<id>/`, with the files under `/x/y/uploads/<id>/`), and
    nothing of the upload is under `p/uploads/<id>/`. The record found
    nothing of it there before the deletion, so it recorded nothing, with no
    word, even when delete deleted all of it. It closes the entry now.
  - A delete that S3 refuses an object of there closes only what it deleted.
  - An object it keeps there because another version's manifest names it
    keeps the entry open on it.
  - So does an object under `/x/y/uploads/<id>/` that the manifest doesn't
    name (or under `/p/uploads/<id>/`, for an upload whose manifest records
    `/p/`). delete keeps it and names it `Not deleted: … may be another's`,
    since that tree is also where an upload to `s3://b//x/y` (or
    `s3://b//p`) is stored. If it is a copy's, the entry errs high on it.
    Once it is gone, the next `budget reconcile --apply` closes the entry.
  - A source file at the top of such a direct upload's tree named like a
    manifest, `/p/uploads/<id>/manifest.json`, counts as the upload's data,
    as delete takes it, not as a manifest.

  The record of an upload that isn't held rooted lists nothing there.
- `scuttle` deletes only under its prefix, so it leaves such an upload's
  files under the prefix cleaned. It names each upload's root there, what it
  holds and the scuttle of that root that deletes it, before it asks to
  confirm, in a dry run, and in its summary (`Left stored:`). The upload's
  entry stays open on those files, counted as `dataset prune` counts them
  ([#2135](https://github.com/scttfrdmn/cargoship/issues/2135)). It stays
  open, too, on what a resume of the upload by v0.52.0 kept there, counted
  as `dataset prune` counts it: the copies of the upload's files, an object in an
  upload root below the upload's own that holds no manifest, and one that
  is neither a file the manifest records nor a copy of one
  ([#2165](https://github.com/scttfrdmn/cargoship/issues/2165)). Such a
  resume stores the files again under the prefix as typed, so its manifest
  records none under the prefix cleaned, and scuttle counted none of what
  it kept there: it closed the entry whole while they stayed billed. It
  counts what is left there so for an upload no resume touched too: one
  whose files there are gone, while the root still holds such an object,
  keeps its entry open as it is, with no close, as `budget reconcile`
  holds it while the root holds anything, which errs high until the root
  is empty. Since v0.55.0 that is every object left in the root, in
  `files/` or not, whatever manifest is there or the upload's manifest
  records ([#2799](https://github.com/scttfrdmn/cargoship/issues/2799)).
  An object in two such roots, one nested in the other or one two uploads
  share (`x//y` and `x/./y` both clean to `x/y`), counts on each upload's
  entry, since no listing tells whose it is: that errs high, never low.
  Before, a root that held an object named like a manifest of the upload
  stored at the prefix cleaned was taken for that upload's, by the name
  alone, and left out, and only `files/` was counted, so a planted
  `manifest.json.gz` there, or the files the v0.31.0 – v0.43.x layout stored
  in the root itself, let the scuttle close the entry whole while they
  stayed billed. Such a root is named now with no command that deletes it,
  since its objects may be that other upload's, and the entry stays open on
  them until they are gone, which errs high where they are another
  upload's. If they are a copy of the upload, scuttle names
  `budget reconcile --location s3://b/x/y --apply`, which finds it there,
  moved or a replica, keeps the entry open, and names the run with
  `--adopt` (and `--moved-at`, for a copy S3 Replication made) that closes
  it and opens one for the copy, as S3 bills a move. Where an open entry of
  the upload at the prefix cleaned counts the copy already, as one
  `--adopt` opened there does, the scuttle's record counts it on the swept
  upload's entry too, so both entries bill it, which errs high, until that
  reconcile closes the swept upload's entry as `gone`. Or close it by hand
  with `cargoship budget entry close PROJECT --upload ID --location
  s3://b/x//y --class CLASS --at TIME --note "WHY" --apply`. Scuttle no
  longer reads the upload's manifest for this, and no longer leaves an
  upload unrecorded because its manifest can't be read or records a key it
  can't count. When that root can't be listed after the deletion, the
  upload goes unrecorded, with a warning. Either way
  the entry stays open, and `budget reconcile --apply` keeps it open while
  that root holds objects (`manifest_only`, under
  [Reconciling](#reconciling-the-ledger-with-s3)). Scuttle deletes the
  upload's manifest, which is what names those files, so scuttle the root
  first, as scuttle's line says: the scuttle of the prefix then closes the
  entry itself. After it, scuttle the root, then run `budget reconcile
  --location s3://b/x//y --apply`. A scuttle of the root records its
  deletion under the prefix cleaned, where the entry isn't (below), so it
  doesn't close it.
- An entry is matched by its upload ID and its location. One recorded under
  another location stands for another copy, and is left. An entry recorded
  with no location, as uploads were before v0.52.0, is matched by its upload
  ID alone, unless the upload is also recorded under another location.
  Entries the deletion can't tell apart stay open, which errs high, and the
  command says so. A later `budget reconcile --apply` closes them once none
  of the upload's data is listed.

It is recorded only when a budget store exists, and it needs the store's
`accrual/*` permissions, and `s3:ListBucket`, which these commands already
use. It never stops a deletion. If a listing or the store fails, the objects
are deleted anyway, the command warns, and the data accrues in the ledger
until `budget reconcile --apply` finds it gone.

Since v0.52.0, `scuttle` of a prefix that holds a direct upload from before
v0.52.0 to a prefix with an interior `//`, or a `.` or `..` segment, also
lists that upload's root under the prefix cleaned, which is outside the
prefix it scuttles. It does in a dry run too, and with no budget store, so
it needs `s3:ListBucket` on that prefix. Since v0.55.0 a root S3 refuses
listing refuses the scuttle, in a dry run too, and names the grant
([#2656](https://github.com/scttfrdmn/cargoship/issues/2656)), so a policy
that limits `s3:ListBucket` with an `s3:prefix` condition on the prefix as
typed needs it on the prefix cleaned too. Before v0.55.0, with a budget
store, scuttle also read the upload's manifest (`s3:GetObject` on
`<prefix>/uploads/*/manifest.json*`) to tell which objects there are its
files, and left an upload whose manifest it couldn't read unrecorded. It no
longer reads it for this: every object in the root counts on the upload's
entry ([#2799](https://github.com/scttfrdmn/cargoship/issues/2799)).

Since v0.54.0, a `scuttle` of a prefix that holds uploads, and a
`ghostship scuttle --purge-data`, also list, for each upload prefix `p`
under it, `/p/uploads/` and `/p//uploads/`, where a release before v0.44.0
stored an upload to `s3://b//p`, and `/x/y/uploads/` too for a prefix such
as `x//y` that `path.Join` changes. They list each once, then the root there
of each upload found
([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). They do in a
dry run too, and with no budget store. Where S3 refuses the listing of one
of those prefixes, the root of the first upload under it is listed alone;
when S3 refuses that too, each other root there is taken as refused, with
no request. Each upload is judged by the manifest restore reads, an
encrypted one decrypted with the caller's own KMS access, or, for an
interrupted upload, by its partial manifest, decrypted the same way when it
is encrypted. One copied or moved from another upload ID is judged by the
prefix and keys it records. One that records another prefix than `/p`, and
names no key under a rooted root, lets the scuttle go on. While a root holds
objects, or its listing fails for any reason (S3 refusing it, a throttle, an
error of S3's, a listing cut short), of an upload whose manifest records
`/p`, names a key there, or can't be read, the scuttle refuses and deletes
nothing.

So a caller needs `s3:ListBucket` on those prefixes. Without it, as under a
policy that limits `s3:ListBucket` to the prefix as typed, the manifest of
every upload under the prefix is read, one GET each, and a KMS Decrypt for
an encrypted one: the caller needs `s3:GetObject` on all of them, and
`kms:Decrypt` on the key of each encrypted one. A scuttle is then refused
for each upload whose manifest or partial manifest can't be read:

- one S3 refuses the GET of, or whose data key KMS won't decrypt: for want
  of `kms:Decrypt`, or because the key is disabled or pending deletion;
- an encrypted one copied or moved from another upload ID, which its
  encryption binds it to, so it doesn't decrypt as this one;
- one whose read fails otherwise: a throttle, an error of S3's or KMS's, an
  object too large or corrupt;
- an upload whose root under the prefix holds neither a final nor a partial
  manifest, as one that holds only a compaction's backup of one.

The refusal names the grants that would tell: `s3:ListBucket` on
`/p/uploads/` and `/p//uploads/`, and `kms:Decrypt` on the manifest's key
when KMS refused the decrypt. It names the `cargoship delete` of the upload
when three things hold: the manifest is the upload's own, not one copied or
moved from another upload ID; it records `/p`; and the root is one S3 listed
and the delete deletes (`/p/uploads/<id>/` for `/p`, `/p//uploads/<id>/` for
`/p/`, and `/x//y/uploads/<id>/` and `/x/y/uploads/<id>/` for `/x//y`). That
delete deletes the upload's objects there too, and records that here. For
any other root, it names the scuttle of the root, which records nothing:
the scuttle of the prefix, or the purge,
closes the upload's entry after it. Until then the entry stays open on what
the root's scuttle deleted, which errs high.

### Balancing data opens a cohort

`balance --execute` rewrites some of an upload's chunks
(`shard-N/chunk-rebalance-M.tar.zst`) and deletes the chunks it vacated.
S3 bills the new chunks from the day they are written, with a fresh minimum
storage duration, and bills the deleted ones the rest of theirs. Since
v0.52.0, once the balance's manifest is stored, the ledger records both
([#1473](https://github.com/scttfrdmn/cargoship/issues/1473)):

- The new chunks open an entry of their own in the class they are written
  in, a cohort of the upload's data named by the range of their chunk IDs
  (M). It is priced at the current price, its minimum starts at the balance,
  and it books the S3 requests the balance made and the bytes it read of an
  infrequent-access class. Since v0.55.0 it records the new chunks' sizes
  under 128 KB (its small objects), so in `STANDARD_IA`, `ONEZONE_IA` and
  `GLACIER_IR` a small last chunk is billed at 128 KB, as S3 bills it, not
  on the chunks' average size
  ([#2608](https://github.com/scttfrdmn/cargoship/issues/2608)). Each request is priced at the tier of the class
  of the object it touched: the chunks' class, or STANDARD for the
  manifests it writes and reads. It adds nothing to the volume quota: the
  upload's data is no larger.
- Since v0.57.0 that entry books the new chunks' storage from when the
  balance stored the first of them, not from its record
  ([#3083](https://github.com/scttfrdmn/cargoship/issues/3083)), as an
  upload's entry does from its run's first store
  ([above](#when-an-upload-s-entry-starts)). That is when `balance
  --execute` sent its first request storing a new chunk, by this host's
  clock, moved onto the budget store's clock, which dates the record. The
  entry books their whole size from then, which errs high by what the
  balance stored later. Its minimum storage duration and requests stay at
  the record. Before, the storage S3 billed over the balance's run, from
  the first new chunk to the record, was booked by no entry, which erred
  low. Such an entry is accrual-ledger format 3, which releases before
  v0.57.0 don't read: v0.54.0 through v0.56.0 refuse such a ledger as one
  a newer cargoship wrote ([the accrual ledger](#the-accrual-ledger)), so
  upgrade every machine that shares the budget store before any of them
  runs `balance --execute`.
- What S3 confirmed deleted of the vacated chunks closes the entry each was
  in, as a deletion does ([above](#deleting-data-closes-its-entries)), with
  any early deletion, and the warning when that takes or keeps a cost budget
  over. That is the upload's own entry or an earlier balance's cohort.
  Since v0.55.0 a balance moves only the upload's own files
  ([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)), so it never vacates a pruned version's chunk that a
  compacted manifest names. Before, it could, and closed that chunk against
  the pruned version's entry, booking its early deletion.
- An object is in the cohort whose open entry's range holds its chunk ID.
  Every other object is the upload's own. So a later delete, prune or
  reconcile judges each entry by its own objects, after any number of
  balances, instead of finding two open entries in one class
  (`shared_class`).

A balance whose manifest isn't stored records nothing. When S3 may still
store the manifest it keeps the new chunks it wrote, and no manifest may name
them. A balance before v0.52.0, or one run with no budget store, recorded no
cohort either. `budget reconcile` counts such chunks in the upload's own
entry, and reports them under "Unattributed balance chunks" (`unattributed`
in `--json`). This errs low. The entry counts them only from the reconcile
that finds them, and its minimum started before theirs, so an early deletion
of them can be charged less than S3 charges, or not at all. A balance before
v0.52.0 also booked nothing for the chunks it vacated. The recording needs
the same permissions as a deletion's, and never stops the balance.

### Reconciling the ledger with S3

The ledger knows what cargoship recorded. Data deleted outside cargoship, moved
to another class by a lifecycle rule, or stored at a size the record didn't
measure isn't in it until `cargoship budget reconcile` checks it against an S3
listing ([#1477](https://github.com/scttfrdmn/cargoship/issues/1477)):

```bash
# What would change: a dry run, which writes nothing
cargoship budget reconcile project1

# Write it
cargoship budget reconcile project1 --apply

# The plan as JSON, with a code for each change
cargoship budget reconcile --json
```

::: warning Known open issues
Each of these errs high, booking more than is stored, a deletion that didn't
happen, or an early-deletion charge S3 doesn't bill, never low. All three concern an upload under a prefix with an interior
`//`, which reconcile lists at both spellings: as typed (`x//y`) and
[cleaned](/reference/glossary#cleaned-prefix) (`x/y`). Each is still open:

- Where a `balance` stored chunks in the upload's root at `x/y`, the files that
  `x//y`'s listing counts are counted at `x/y` too, once per run, until one of
  the entries closes
  ([#2772](https://github.com/scttfrdmn/cargoship/issues/2772)).
- Where `x//y`'s entry booked an object beside `files/` in the upload's root at
  `x/y`, and `x/y`'s listing measures that object too, the run cuts `x//y`'s
  entry by it. The cut is booked as a deletion, with any early-deletion charge,
  for an object that is still stored and still counted at `x/y`
  ([#2768](https://github.com/scttfrdmn/cargoship/issues/2768)).
- Where the upload's entry is placed at `x/y` and a run leaves `x/y`'s listing
  whole, `--apply` can grow an entry at `x//y` for the upload's files, or
  `--apply --adopt` open one, while `x/y`'s entry still counts them. A later
  run then moves the files to the entry at `x//y`, whose minimum storage
  duration in an IA class starts again from when it was grown or adopted, so a
  deletion of those files can book an early-deletion charge S3 doesn't bill
  ([#2860](https://github.com/scttfrdmn/cargoship/issues/2860)).

Run without `--apply` first, and read what it would change at both spellings.
:::

It lists `<prefix>/uploads/` under the location of each open entry, and sums
each upload's data objects by storage class. An upload stored inside another
upload's root, at `<prefix>/uploads/<A>/nested` say, whose open entry records
that location, is counted in the listing of that location, and its objects
are left out of A's, as `delete` takes them
([#2694](https://github.com/scttfrdmn/cargoship/issues/2694)). They are
counted so only once the run has listed that location. Where S3 denied
the run the listing of it, as it may another project's, A's listing can't
tell the nested upload's objects from A's own. That holds for an upload
nested deeper, inside one nested in A, too, whatever the run listed between
them. The run then counts none of A's data there, and neither raises nor
cuts A's entries: it skips them as `manifest_only`, with the reason `S3
denied listing "<location>", where an upload stored inside its root is
recorded, …`. They stay as booked until a
run lists the location. That run books a deletion of A's own data
meanwhile from its snapshot, late, which errs high, and growth of it from
its snapshot on too, as any reconcile books growth, which errs low for as
long as the location stays denied. One whose entry records no location
(before v0.52.0) is still counted in A's. Where A's root there holds no
data of A's own, only the nested upload's objects, A isn't left
unmeasured: the run finds nothing of A there, as a run that lists the
nested upload's location does, so it doesn't name A as stored there, where
its entries elsewhere may have been moved, nor record it there in the
listing record ([#2753](https://github.com/scttfrdmn/cargoship/issues/2753)).
A run that S3 denies a location closes no entry as gone, so A's entries
are closed once a run lists every location.

A run while the nested upload is still storing its objects, before its
entry is recorded, counts them in A's entry, since nothing else stands for
them yet. A run with `--apply` records that in the listing record: the
size of A's entry it measured, and each of the nested upload's objects it
counted there, as listed (its key, ETag, size and LastModified, hashed).
The first `--apply` after the nested upload records its entry leaves them
out, and where A's entry is still at the size measured, with no close
since, it closes A's share of those objects still stored as they were
listed as `nested_counted`: a count made twice, with nothing deleted and
no early deletion
([#2729](https://github.com/scttfrdmn/cargoship/issues/2729)). What else
A's entry counts is judged on the same run, as any entry's is: a deletion
of A's own data beside them is `resized`, with its early deletion, and an
entry with nothing of A's own left is closed as `gone` or `class_closed`.
Where the record doesn't show the count (it wasn't written, A's entry has
changed since, or an object was written again), or `--adopt` finds A
moved (`moved_closed`), the cut by them is booked as deleted, with their
early deletion, once, which errs high, and the reason names the nested
upload's objects. Nothing else tells that cut from a deletion of A's own
data, so it is booked as one, which errs high rather than low. The objects'
LastModified can't tell it either: a multipart upload's is when the upload
began, not when the object was stored, and S3 Replication keeps the
LastModified of what it copies.

**Upgrading from v0.52.0 to v0.54.x.** A reconcile by one of those
releases counted a nested upload's objects in A's entry even after the
nested upload's entry was recorded, and opened an entry of A's for its
manifest, so the ledger counted the nested upload twice. Those releases
record no measure in the listing record, so the first `reconcile --apply`
after upgrading cuts those objects from A's entry as `resized`, booked as
deleted, and closes A's entry for the manifest. Where their class has a
minimum storage duration, the cut books an early deletion that didn't
happen: once, which errs high. A dry run shows it first. The `resized`
line of A's entry ends `… upload "<nested id>" stores N objects (… B) in
its class inside its upload's root, which their entries count: where this
entry counted them too, as a reconcile before v0.55.0 did, and the listing
record doesn't show it, the cut by them is booked as deleted, with its
early deletion, once, which errs high`, followed by `early deletion $…`
for the charge. Every object under
`uploads/<id>/` is data except cargoship's manifests, partial manifests
(`manifest.partial*`) and compaction backups (`*.pre-compact.bak`). That
covers a chunked upload's `shard-N/` chunks and a direct upload's files,
wherever its release put them: `uploads/<id>/files/<path>` from v0.44.0,
and `uploads/<id>/<path>` from v0.31.0 to v0.43.x. A direct upload before
v0.52.0 to a prefix with an interior `//`, or a `.` or `..` segment, stored
its files under the prefix cleaned (`x/y/uploads/<id>/` for `s3://b/x//y`),
outside the location's `uploads/` (#2052). Under such a prefix reconcile
lists that root of each upload whose root holds no chunk. When it holds
anything, or S3 denies the listing, reconcile reads the upload's manifest,
and counts each file the manifest records there (#2095). An upload stored
since v0.52.0 has nothing there, so its manifest isn't read, and it is
counted as under any other prefix
([#2123](https://github.com/scttfrdmn/cargoship/issues/2123)). A resume by
v0.52.0 of such an upload stores each file again under the location's own
`uploads/<id>/files/`, and keeps the stopped run's copy of it under the
prefix cleaned, which the resume booked (#2125). Reconcile counts those
copies too, as the resume books them: the copy of a file the manifest
records under the location, at the same path, in the upload's root under
the prefix cleaned. Since v0.55.0 a root there that holds an object named
like a manifest leaves the upload unmeasured (`manifest_only`), its entry as
booked, whatever its manifest records there
([#2801](https://github.com/scttfrdmn/cargoship/issues/2801)). Before, the
root was taken for another upload's by that name alone, and the upload was
counted without what is there, so a planted `manifest.json.gz` over a
chunked manifest at the location had `--apply` book a direct upload's files
there deleted while they stayed billed. A copy in an upload
root below the upload's own, as a file from under a source directory named
`uploads/` is, counts when that root holds no manifest either
([#2149](https://github.com/scttfrdmn/cargoship/issues/2149)). `delete`
keeps such a copy, so its entry stays open on it. The resume's sweep of the
upload's `files/` root there also keeps and books any other object a stopped
run left in such a nested root that holds no manifest: it may be the file of
an upload stored inside `files/` whose manifest is under another spelling of
its prefix. Reconcile counts those too, by the sweep's own rule
([#2160](https://github.com/scttfrdmn/cargoship/issues/2160)). It counts no
other object there: not one in a root that holds a manifest, which may be
that upload's (since v0.55.0 it holds the upload, below), nor one with a
`.`, `..` or empty segment, nor one outside `files/`. Any other object in `files/` there, neither a file the manifest
records nor a copy of one, in no upload root that holds a manifest, may be
one a resume kept and booked: because S3 denied it the check of its roots,
or the delete, or because a `ghostship` cycle keeps such objects until a
role with `s3:DeleteObject` removes them. It may as well be one no resume
booked: a resume sweeps only what a stopped run left before it began, and
nothing when its listing fails, and an upload no v0.52.0 resume ran on was
never swept. A listing can't tell these apart, so reconcile can't tell what
the entry counts. It leaves that upload unmeasured (`manifest_only`), its
entry as booked, with a warning naming the first such object and how many
more there are. If they aren't another tool's objects, remove them, for
example with `aws s3 rm`, and the next run measures the upload. Since
v0.55.0 an object in the upload's root there beside its `files/`, which the
manifest doesn't record, in no upload root that holds a manifest, leaves the
upload unmeasured too
([#2696](https://github.com/scttfrdmn/cargoship/issues/2696)): a direct
upload from v0.31.0 to v0.43.x stored its files there, not under `files/`,
and a manifest stored again over the upload's may record none of them.
Before, reconcile neither counted such an object nor held the upload, so
`--apply` booked such a file deleted while S3 billed it. The warning names
the first such object, and how many more objects beside `files/` the
manifest doesn't record there are, which reconcile doesn't check for an
upload root that holds a manifest once one holds the upload: find out whose
each is before you remove it. A check of such an object's roots that fails,
S3 denying it or not, holds the upload too, and doesn't stop the run, as no
release before checked such an object; so does one of an object in `files/`
with a `.`, `..` or empty segment (below). Run reconcile again once S3 answers. When the run lists the prefix cleaned too, and the
upload has an entry open both there and at the location, that entry counts
the object, so it holds nothing, as long as that listing counts the object
itself in the upload, and what it measures the entry by holds it. When S3
denies it (where only another project's entries are recorded, so the run
goes on), or it leaves the upload unmeasured for another reason, or holds a
balance's chunks of it, or counts the object in an upload nested in the
upload's root, or in none, the object holds the upload as before. The
upload's files under the prefix cleaned are still taken out of that
listing, as counted twice, while the held entry books at least as much as
them. Since v0.55.0 an object in an upload root below the upload's own
there that holds an object named like a manifest, in `files/` or beside it,
which the manifest doesn't record, holds the upload the same way
([#2806](https://github.com/scttfrdmn/cargoship/issues/2806)), and so does
the object named like a manifest itself. Before, the root was taken for
another upload's by that name alone and what it holds wasn't counted, so a
`{}` stored there under the name hid the upload's own files there, and
`--apply` booked them deleted while S3 billed them. So an upload with
another upload stored inside its root under the prefix cleaned is now held
as booked rather than measured, which errs high; the other upload is still
measured at its own location, on its own entry, so nothing is counted
twice. The warning names the first such object, the root that holds it,
and how many more objects there are in such roots. Find out whose they are
before you remove anything there: while a genuine upload's are stored
there, the entry stays as booked. If the object named like a manifest is no
upload's, removing it lets the next run measure the upload. One beside
`files/` is taken as one in no such root is when the run lists the prefix
cleaned too. Since v0.55.0 an object in `files/` there with a `.`, `..`
or empty segment, such as `files/d//e.txt`, in no upload root that holds a
manifest, holds the upload the same way. No release stores a file at such a
key, and a resume's sweep leaves one unbooked, but reconcile can't tell
whose it is. Before, it was left out without a word. Remove it with
`aws s3api delete-object`, which sends the key exactly as given. A folder
marker, the zero-byte `files/d/` that the S3 console's Create folder writes,
is passed over, in `files/` or beside it, as before: it holds no bytes, and
no file has an empty name. A key ending in `/` that holds bytes, or has an
empty segment before its last, isn't a folder marker.
It counts all of an upload's files or none, under
either root, since a file it passed over would be booked as deleted. It
counts none when the manifest records a key shaped like a chunk or a
manifest, or a key in neither of the upload's roots, or when the upload's
root there holds an object named like a manifest, whatever the manifest
records there, since no name tells whether what is there is this upload's
or another upload's stored at the cleaned prefix (since v0.55.0,
[#2801](https://github.com/scttfrdmn/cargoship/issues/2801); before, only
when the manifest recorded a file there). It counts
none either when it can't read the manifest, the manifest records another
upload ID, or S3 denies listing the upload's root there and the manifest
records a file there, or a file under the location's own
`uploads/<id>/files/`, which may have a copy there, or when S3 denies a
listing that tells whether the root of a nested copy, or of another nested
object, holds a manifest. A role
whose `s3:ListBucket` has an `s3:prefix` condition on the prefix as typed is
denied the listing of the upload's root there, so each direct upload under
such a prefix is left unmeasured, whichever release stored it, even one
stored by v0.52.0 with no copies there. That errs high. Each such upload is
warned of and left unmeasured
(`manifest_only`), even its files under the location's own `uploads/`. An
entry of it recorded under another location, where none of it is stored, is
left open too (`manifest_only`), naming where it is: it may have been moved
there, and `--adopt` books no move it can't size. That isn't so where an
open entry of the upload in the same project is recorded at the location
that holds it: the data is known to be there, so the other entry's is gone,
and it closes as it would for a copy counted there. An
upload resumed by v0.52.0 can have files under both roots.
When the run lists the prefix cleaned too (`s3://b/x/y`), because
`--location` names it or an entry is recorded there, its listing leaves out
what the listing of `s3://b/x//y` counted there. Before v0.54.0 it reported
those files again, as untracked data of an upload with no final manifest
there (`no_final_manifest`), in the report and in `--json`'s `untracked`,
while the upload's entry counted them. `--adopt` didn't adopt them there,
as it adopts no data without a final manifest. But an entry recorded
before v0.52.0 records no location, and a reconcile places it at the one
listed location that holds its upload: a run that listed `s3://b/x/y` and
not `s3://b/x//y` placed it at `s3://b/x/y`, where the files are. A later
run with both listed and `--adopt` then opened a second entry for the same
files at `s3://b/x//y`, which counted them twice, erring high. Since
v0.54.0 a run that lists both places such an entry at `s3://b/x//y`, and
opens no second entry beside one placed at `s3://b/x/y` before, so the
files are counted once
([#2110](https://github.com/scttfrdmn/cargoship/issues/2110)). A known
limit: where the listing of `s3://b/x/y` also holds a balance's chunks of
the upload, it is left whole, since a class's counts don't tell which of
its objects the listing of `s3://b/x//y` counted. The files are then counted
at both locations, so reconcile books them high, never low, until the
balance's chunks are gone
([#2772](https://github.com/scttfrdmn/cargoship/issues/2772)). The two
listings aren't made at one time, and the run lists `s3://b/x/y` first.
Since v0.55.0 it leaves that listing whole, too, where the two didn't find
the same objects in the upload's root there, at the same sizes and in the
same classes: a file stored, resized or moved to another class between
them. Before, what the second listing counted was taken out of the first
by class totals, the upload's other objects there covered the difference,
and `--apply` could cut an entry at `s3://b/x/y` below what is stored
there, erring low. Left whole, the files are counted at both locations on
that run, erring high; the next run that finds them unchanged counts them
once ([#2793](https://github.com/scttfrdmn/cargoship/issues/2793)). Where
an entry of the upload is open at `s3://b/x/y`, the run also counts none
of the upload's data under `s3://b/x//y`, and a warning names it: no entry
is adopted, grown or cut there on that run, and the upload's entries there
are left as they are (`manifest_only`), so the files can't move to
`s3://b/x//y` because of a race. Where none is, as when its one entry is
at `s3://b/x//y`, it counts none of the upload's data under `s3://b/x/y`
on that run instead, and the entry at `s3://b/x//y` counts the files. The
proof doesn't depend on the order a store lists the objects in. For an
entry at `s3://b/x//y`, what else is stored in the upload's root at
`s3://b/x/y` is still reported. An entry
placed at `s3://b/x/y` keeps counting them there, as its upload's own
entry: the run counts the files under `s3://b/x/y`, and its listing of
`s3://b/x//y` holds the upload's manifest and whatever else it counted
there ([#2457](https://github.com/scttfrdmn/cargoship/issues/2457)).
So it does while the upload's entries recorded at `s3://b/x//y` stand
for what else of it is stored there alone, as one `--adopt` opens for
it there: the files stay counted at `s3://b/x/y`, and nothing is closed
or opened for them
([#2480](https://github.com/scttfrdmn/cargoship/issues/2480)). A run
with `--apply` that keeps them there says so in its [listing
record](#a-move-made-with-s3-replication), and later runs keep them there
while an entry of the upload at `s3://b/x/y` is open, whatever the
entries at `s3://b/x//y` count. A run that can't decide, as when the
upload's manifest can't be read, keeps what the record says. Otherwise an entry `--adopt` opened there
for copies of the files, deleted since, held as much as the files, and
was taken to stand for them: the entry at `s3://b/x/y` was closed as
`counted_twice`, and the copies' deletion, with its early deletion, was
booked nowhere. Now the entry of the copies is closed as `gone`, at the
snapshot, with its early deletion, and the entry at `s3://b/x/y` keeps
the files ([#2539](https://github.com/scttfrdmn/cargoship/issues/2539)).
The upload's entries at `s3://b/x/y` stand for what else is stored in its
root there too: a class none of them is in gets one (`class_opened`),
so none of it is reported as untracked. Where an entry of the upload
recorded at `s3://b/x//y` stands for the files too, as `--adopt` opened
one before v0.54.0, the two counted them twice. Whether they stand for
them is asked of what they count in all classes, in bytes and in
objects, so a lifecycle rule that moved the files since doesn't change
the answer, and no entries stand for empty files. The files are then
counted at `s3://b/x//y`, and the entry at `s3://b/x/y` is closed, or
cut to what else is stored there, as `counted_twice`, naming
`s3://b/x//y`: none of the files was deleted. An entry at `s3://b/x/y`
priced on its raw size is judged by its objects alone, as its bytes
aren't what S3 stores, where it records them. One that doesn't is
judged by its bytes, so the gap between its raw size and what is stored
is closed as what may have been deleted, which errs high. Where that
entry counted nothing else, its close books no early deletion. Where
the entry at `s3://b/x/y` counted more than is stored there besides the
files, the rest may have been deleted. The part `s3://b/x//y` counts
too is closed as a count made twice, with no early deletion, and only
the rest is closed as any reconcile close is, early deletion with it.
Either close is at the snapshot, as any reconcile close is, so what the
two entries counted before the run stays counted twice, which errs high.
When the entries at `s3://b/x//y` began to count the files can't be
told from what they hold: one opened for copies of the files, deleted
since, holds as much, and a close dated where it began would leave the
files counted by neither from then
([#2496](https://github.com/scttfrdmn/cargoship/pull/2496)).
The entry of the upload's record, from before v0.52.0, records no
location. A run places it at `s3://b/x//y` by its upload ID, where the
listing finds the upload (`located`). An entry `--adopt` opened there,
beside it while it had no location, for all of the upload stored there,
counts the same data. Before v0.54.0 both were left as `shared_class` on
every run, so the two counted the upload twice for good. Since v0.54.0,
where that entry counts at least all of their class stored there, the
record's entry is closed as `counted_twice`, naming that entry, at the
snapshot. The part that entry counts is closed as a count made
twice, with no early deletion. Only what the record's entry counted beyond
it is closed as any reconcile close is, early deletion with it
([#2532](https://github.com/scttfrdmn/cargoship/issues/2532)).
Under a prefix that cleans to the bucket root (`s3://b/x/..`, `s3://b/.`),
such files aren't counted, and the upload's entry is left as booked
(`manifest_only`). A direct upload before v0.52.0 stored them at the bucket
root's `uploads/<id>/files/`, the keys a bucket-root upload's files have,
and nothing tells the two apart, so no command takes them for the upload's:
restore, `verify`, `delete` and a resume look for its files under the prefix
as typed (#2095), and reconcile keeps to the same rule. A run that lists the
bucket root too finds them there, as untracked data with no final manifest
(`no_final_manifest`). Since v0.54.0 its reason names the upload's manifest
at the prefix, and says they may be the upload's only copies; before, it
said they were an upload's still running, or interrupted. The entry counts the
files as the upload booked them, which is right while they are stored. Once
you remove them, as [Resuming](/guides/resuming#copies-at-the-bucket-root-from-before-v0-52-0)
describes, it errs high until `cargoship delete` of the upload closes it. An
upload resumed by v0.52.0 stored its files again under the prefix as typed,
and is measured by them. The copies at the bucket root count in none of its
entries ([#2110](https://github.com/scttfrdmn/cargoship/issues/2110)).
What it
finds is written as closes, re-pricings and new entries dated at the snapshot,
the store's time when the listing began. Nothing already in the ledger is
rewritten.
Without `--apply` it only says what it would write; with it, it says exactly
what it wrote.

Locations are compared in one form, `s3://bucket/prefix` with no slash at
either end of the prefix, so `s3://b/p/` and `s3://b/p` are the same location.
The output quotes every location, bucket, upload ID and project it names, so a
character that changes how a line reads, such as a bidi override or a
zero-width space, shows as an escape.

| Code | What it found | What it writes |
|---|---|---|
| `gone` | none of the upload's objects is stored where its entry is recorded, nor under another location listed that no other open entry of it is recorded under (`moved`) | a close of its entry at the snapshot |
| `class_closed`, `class_opened` | the upload's data is in another class now | a close of the old class's entry, which charges the rest of that class's minimum storage duration, as S3 bills a transition, and a new entry in the class it is in now |
| `counted_twice` | the upload's files under a prefix path.Join cleans (`s3://b/x/y` for `s3://b/x//y`) are counted by its entry where its final manifest is, which stands for them too, as `--adopt` opened one before v0.54.0 ([#2480](https://github.com/scttfrdmn/cargoship/issues/2480)). Or an entry of the upload's record is in one class beside an entry reconcile opened (as `--adopt` does) while the record's had no location, which counts all of that class stored there, so the two count the same data ([#2532](https://github.com/scttfrdmn/cargoship/issues/2532)) | a close of its entry under the prefix cleaned, or a cut to what else is stored there; or a close of the record's entry. None of the files was deleted: where the entry counted nothing else, the close books no early deletion; where it counted more, the part counted there too is closed so, and only the rest books early deletion. Either is at the snapshot, so what the two entries counted before it stays counted twice. An entry priced on its raw size is judged by its objects, where it records them |
| `resized` | it stores another size in its entry's class | a correction to the size listed, from the snapshot on. If a measured entry shrank, the difference is charged as deleted, with any early deletion. An entry priced on its raw size is measured from then on, and its past stays as recorded. The objects of an upload stored inside the upload's root (`<prefix>/uploads/<A>/nested`), which its own entry counts, are left out ([#2694](https://github.com/scttfrdmn/cargoship/issues/2694)): a cut by those this entry may have counted too, which the listing record doesn't show it did, is charged as deleted, once, which errs high, and the reason names them |
| `nested_counted` | objects of an upload stored inside its upload's root, which their own entry counts now, are left out of the listing of its upload, and the listing record shows this entry counted them: a run with `--apply` measured it while they were stored with no entry of their own, and it hasn't changed since ([#2729](https://github.com/scttfrdmn/cargoship/issues/2729)) | a close of its share of them at the snapshot, as a count made twice: none of them was deleted, so nothing is charged as deleted, and no early deletion is booked. Where they were all it counted, it is closed. What else it counts is judged on the same run, as any entry's is |
| `located` | an entry with no location was matched by its upload ID to one location, where its upload's other open entries are recorded or a location listed holds the upload: one that holds it, or that a `--location` names | the location, so later runs check it unasked. It is reconciled with the upload's other entries there, as one upload |
| `adopted` | with `--adopt`, data no open entry stands for | a new entry in the project named |
| `moved_closed`, `moved_opened` | with `--adopt`, an upload moved outside CargoShip (`moved`, below) | a close of each of the project's entries of it when the move ended, which charges the rest of each one's minimum storage duration there, and a new entry for its data where it is now, per class, from when its copy there in that class began, or from when `--moved-at` dates the copy, or, for a copy made by S3 Replication, from the later of an earlier listing that found none of it there and its earliest LastModified there, the entries then closed at the snapshot ([bounded](#a-move-made-with-s3-replication)), at that location's region, in the project named: S3 bills a move as a copy there and a delete here ([moves](#an-upload-moved-outside-cargoship)) |
| `attributed` | with `--adopt` and `--attribute UPLOAD:CLASS=TIME`, data counted by no project's budget, whose it is no run can tell | a new entry for it in the project named, from TIME, at that location's region, recorded as made by hand with `--note` ([attributing it by hand](#attributing-uncounted-data-by-hand)) |
| `repriced` | its data didn't change, but the AWS Price List or a price override prices it otherwise, or the contract pricing changed its net price | a re-pricing of its entry: the new rate from the snapshot on ([re-pricing](#re-pricing)) |

**A close dates the deletion at the snapshot, so it errs high.** The data left
at some time between when the ledger last saw it (its upload, or the last
correction of its size, which the output gives) and the snapshot. Its storage
is counted to the snapshot. Before the class's minimum storage duration it
makes no difference, since the rest of the minimum is charged either way.
After it, the overcount is the storage from when the data left to the
snapshot. A move's close is dated when the move ended instead
([moves](#an-upload-moved-outside-cargoship)).

An entry it opens is priced at today's prices: the AWS Price List's where it
answers, otherwise the built-in table's, which the output warns of, with the
table's date. It books no requests, since the data wasn't uploaded then. Its
class's minimum counts from the snapshot, later than S3 counts it, so an
early deletion of it can be charged more than S3 charges, or when S3 charges
none (errs high). A move's entry is opened from when its copy began
instead.

**It leaves an entry as it is when it can't tell.** Each such entry is listed
with its code and the reason:

- `bucket_not_found`: S3 answered that the bucket doesn't exist. A wrong
  endpoint, or an S3-compatible endpoint, can answer that for a bucket that
  does exist, and closing every entry in it would undercount spend. So nothing
  is closed until `--bucket-gone BUCKET` confirms it. The entries are listed
  under their bucket, and the command exits 1 while any are left.
- `recent`: the upload was recorded, or an entry of it closed, within
  `--min-age` (15 minutes) of the snapshot. Another machine's clock can be
  behind the store's, and the listing may have missed what it was storing.
  The next run judges it.
- `manifest_only`: its manifest is stored, but nothing else is under
  `uploads/<id>/`. A direct upload before v0.31.0 stored its files at
  `<prefix>/<path>`, outside it, so reconcile can't tell whether they are
  still there. So did a direct upload before v0.52.0 to a prefix that cleans
  to the bucket root, at the bucket root's `uploads/<id>/files/`, which
  reconcile doesn't count (above), and the reason says so since v0.54.0. Or, under a prefix with an interior `//`, or a `.` or `..`
  segment, reconcile can't count all of a direct upload's files, so it
  counts none of them. That includes one whose root under the prefix
  cleaned holds an object that is neither a file the manifest records nor
  a copy of one, which a resume may have kept and booked, or not
  ([#2160](https://github.com/scttfrdmn/cargoship/issues/2160)), or one
  beside its `files/` there that the manifest doesn't record, which may be a
  file a release from v0.31.0 to v0.43.x stored there
  ([#2696](https://github.com/scttfrdmn/cargoship/issues/2696)): the entry
  is left as booked. A warning says why, and so does the reason.
  Or, under such a prefix, an open entry's upload has no manifest stored at
  the entry's location, as after a `delete`, a `dataset prune` or a
  `scuttle` that deleted it and left files of it under the prefix cleaned,
  or copies a resume kept there, and the
  upload's root there holds objects but no final manifest, or S3 denies
  listing it ([#2136](https://github.com/scttfrdmn/cargoship/issues/2136)).
  With no manifest to name its files, reconcile can't tell which objects
  there are the upload's, or another upload's stored at the prefix cleaned,
  so it counts none of the upload, and leaves the entry as it is. The
  reason names that root. A denied listing holds the entry on every run
  until it is allowed, which errs high. Once the root is empty, the next run
  closes the entry as `gone`. A root that holds a final manifest of the
  upload, plain or encrypted, is the upload stored at the prefix cleaned
  (`s3://b/x/y`). When the run lists that location, because an entry is
  recorded there or `--location` names it, reconcile judges the upload
  there as any copy of it: the entry is a `replica`, and `--adopt
  --moved-at` books a move to it. When the run doesn't list it, the entry
  is held as it is, and the reason names the `--location s3://b/x/y` that
  judges it. That is one more LIST of one page per such
  upload on each run, and one of its `manifest.` keys when that page holds
  no final manifest and more follow.
  Or an open entry's upload has no manifest stored at the entry's location
  `s3://b/p`, and objects are under one of its rooted roots:
  `/p/uploads/<id>/`, where a release before v0.52.0 stored an upload to
  `s3://b//p`, `/p//uploads/<id>/`, where one stored a sync of
  `s3://b//p/`, or, under a prefix with an interior `//`, or a `.` or `..`
  segment, `/x/y/uploads/<id>/`, where one stored a direct upload's files
  for `s3://b//x//y`. A v0.44.0 to v0.51.1 resume of such a release's
  state stored the data there and the manifest under `p/uploads/<id>/`, so
  once that manifest is removed, nothing under `p` is left of it
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). Before
  v0.54.0 reconcile closed the entry as `gone` while S3 billed those
  objects. Now, for each location, it lists each rooted uploads prefix
  (`/p/uploads/`, `/p//uploads/`, and `/x/y/uploads/` where it applies)
  once, with the delimiter `/`, for the uploads stored under it: a request
  per prefix and per 1,000 uploads there, however many entries the ledger
  holds. It then lists the root there of each upload with an open entry at
  the location that it found, for one key. It holds the entry as it is
  while that root holds objects, whatever the entry's origin, since the
  objects carry the upload's ID. It holds it too while S3 denies listing
  the prefix, as it denies a role whose `s3:ListBucket` covers only `p/*`,
  for an upload that may have data there. The reason names each root that
  holds objects, or each prefix S3 denied. Once the roots are empty, the
  next run closes the entry as `gone`. Where S3 denies the listing, the
  reason says what to do: allow `s3:ListBucket` on the prefixes it names,
  or, when no manifest of the upload is stored at the location, once
  nothing of the upload is stored there, close the entry by hand with
  `cargoship budget entry close … --note "…"`. A run lists the prefixes only
  when an upload with an open entry at the location may have data under
  them. Since v0.52.0 no storing command stores under a rooted root, so an
  upload is known to have none while a record of the command that stored it
  is in the ledger at the location, open or closed: a lifecycle class change
  or a move closes that record and opens a reconcile's entry of the same
  data. It
  isn't known so when an entry of it keeps the location as `s3://b//p`, as
  a record of a version found stored whose manifest records `/p` does, or
  when an entry of it adopted from a release before v0.52.0, opened by a
  change by hand, of carried totals, or of an origin this build doesn't
  know is open there. An entry of `balance --execute` stands for the chunks
  it wrote under `p/uploads/<id>/`, and says nothing of the rest.
  Settlement drops a closed record from the ledger a month or more after
  its close. Since v0.54.0 the upload stays known so: the record's project
  keeps the upload ID and location the record names, for as long as an
  entry of the upload is open
  ([#2587](https://github.com/scttfrdmn/cargoship/issues/2587)). Both must
  match, since two datasets can share an upload ID. Two cases have no such
  proof. A record settled before v0.54.0 kept none. And v0.53.0 doesn't
  know the field, so one save by a v0.53.0 binary anywhere on the store
  writes every part of the ledger again without it. The field leaves the
  ledger's format as it was, format 1 where nothing else raised it, so
  v0.53.0 still reads and saves the ledger. Losing the field only brings
  back the hold described here, which errs high, and never closes an
  entry. Without the proof, each run lists the prefixes for the upload
  again. Under a role whose `s3:ListBucket` doesn't cover them, such an
  upload whose manifest can't be read in plaintext (an encrypted one, or
  one a lifecycle rule moved to GLACIER or DEEP_ARCHIVE with the data) is
  held on every run from then on, which errs high: a later class change of
  its data, or a deletion of it outside CargoShip, isn't booked until you
  allow `s3:ListBucket` on the prefixes the reason names. Of the objects
  under a rooted root, those another upload's manifest names are that
  upload's data, as `delete` says of those it keeps (`Kept: … other uploads
  name …`): don't delete them by hand. The entry stays open on them until
  that upload is deleted.
  It holds such an upload whose manifest is stored at `s3://b/p` too: such
  a resume stored the chunks it made under `p/uploads/<id>/`, and left the
  others under `/p/uploads/<id>/`. Before v0.54.0 reconcile counted the
  first alone, and booked the rest as deleted. While a rooted root holds
  objects, it holds the entry as it is. Where S3 denies listing the
  prefixes, it reads the manifest, under `p/uploads/<id>/` or
  `p//uploads/<id>/`, and holds the entry only when the manifest records
  `/p`, as such a resume's does, or names a chunk or file under a rooted
  root, or isn't stored in plaintext (an encrypted one), or can't be read.
  One that records `p` and names nothing there, as an upload's since
  v0.44.0 does unless it resumed a rooted state, leaves the upload as the
  listing has it. That is one GET for each such upload, or up to four when
  none in plaintext is stored.
- `not_found`, `ambiguous`: an entry with no location isn't under any
  location listed, or is matched only by where its upload's other entries
  are recorded, or is under, or its upload is recorded under, more than one
  location. It is never closed for that, since it may be stored anywhere.
  One matched only by where its upload's other entries are recorded names
  that location, and `--location` with it checks it there: it is closed with
  them if none of the upload is stored. Such an entry stands for its
  upload's data at a location listed only if the upload is at one location
  no other open entry stands for, and it counts at least what is stored
  there, class by class, in bytes and in objects. Otherwise the data is
  reported untracked, naming the entry, and `--adopt` opens entries for it
  beside it, which errs high.
- `moved`: none of the upload is stored where the entry is recorded, or its
  bucket is gone, but another location this run lists holds the upload in a
  class no open entry recorded there is in, and none of the upload's open
  entries in the entry's project is recorded there. It may have been moved
  there outside CargoShip. So when one project's share of an upload is moved,
  and its new entry is recorded where the upload is now, another project's
  entries of it are still `moved`, not `gone`: the data they stand for is
  there, in their class. Without `--adopt`, nothing changes: its entries
  stay open, counted at their recorded rates. They are reported, naming where
  the upload is, on each run that lists it there, and closed once no location
  listed holds it. The reason names the run that books the move,
  `budget reconcile "P" --adopt`
  ([below](#an-upload-moved-outside-cargoship)). Until then, whether the data
  there is reported depends on what they count:
  - If the upload is at one such location, and its open entries, with any of
    its entries that have no location, count at least what is stored there,
    class by class, in bytes and in objects, the data there isn't reported,
    since adopting it beside them would count it twice.
  - Otherwise they may count less than is stored: it is in another class
    there, or is larger, or is stored at more than one location. Then the
    data there is reported untracked, naming the entry that stays open.

  With `--adopt`, its entries stay `moved` only when the move can't be
  booked, and the reason says why. Where a run with `--adopt` would refuse
  the move, a run without it gives that reason, and names no run. While the
  move waits for data it can't read yet, such as data with no final
  manifest, the data it would adopt elsewhere is reported `moved` too, and
  isn't adopted ([waiting](#an-upload-moved-outside-cargoship)).
- `replica`: it was `moved`, but its data where the upload is now was last
  modified no later than the ledger knows its entries' data was written, so
  the move may have been made with S3 Replication, and its listing can't
  date it. Nothing is booked, with or without `--adopt`, on this run or any
  later one: its entries stay open, counted at their recorded rates, and the
  data there isn't adopted, but reported `replica`, until a run with
  `--moved-at` dates the move
  ([replication](#a-move-made-with-s3-replication)). Data that may be such
  a copy of what entries already closed stood for is reported `replica` too.
  Where whose that copy is can't be told, it is reported as counted by no
  project's budget, with its rate and a month of it: that errs low, and the
  budget gate doesn't see it.
- `unlisted`: in a run with a project, none of the upload is stored where
  the entry is recorded, or its bucket is gone, but S3 denied listing a
  location where only other projects' entries are recorded. The upload may
  have been moved there, so the entry stays open, and isn't closed as `gone`
  or in a move. The reason names the location and what lists it:
  `s3:ListBucket` on its bucket for these credentials, or a run as an
  identity that has it.
- `mixed_projects`, `shared_class`, `empty_objects`, `bad_location`: its
  upload can't be matched to one entry, or its location can't be listed. An
  upload whose entries are in more than one project is still closed, `gone`
  or `bucket_gone`, when none of it is stored. Where such an upload's data is
  in a class none of its entries under that location is in, data that is no
  one project's by its class is reported `mixed_projects`, and an entry there
  none, or less, of whose data is in its class now stays open as
  `mixed_projects` while that data may be its own
  ([moves](#an-upload-moved-outside-cargoship)).

Any other listing failure, such as access denied, stops the reconcile before
it writes anything. The one exception is a run with a project that S3
denies listing another project's location: it carries on, as `unlisted`
above ([permissions](#reconcile-permissions)).

**Entries with no location.** An entry adopted from a release before v0.52.0
has none: that release's records don't say where an upload is stored.
`--location s3://bucket/prefix` lists that location too, and matches each such
entry to it by its upload ID:

```bash
cargoship budget reconcile project1 --location s3://research-data/backups --apply
```

An entry with no location is also matched to every location the run lists
that holds its upload, given or not, such as one listed for another upload's
entry.

An upload can have both kinds of entry: one adopted with no location, and
one recorded since with a location, or located by a reconcile of another
project's entries. Then the entry with no location is matched by its upload
ID to where the other entries are recorded, and reconciled with them as one
upload ([#1926](https://github.com/scttfrdmn/cargoship/issues/1926)), when
the listing there holds the upload, with or without `--location`. So no
entry is opened for data it already stands for. If none of the upload is
stored where they are recorded, the entry with no location is closed with
them only when `--location` names that location: that its siblings' copy is
gone says nothing of where it is, so without `--location` it stays open
(`not_found`), and the reason names the `--location` that checks it
([#1969](https://github.com/scttfrdmn/cargoship/issues/1969)). Nor is it
given a location in a bucket S3 says doesn't exist. If the upload is
recorded under more than one location, or another location listed holds
it, the entry stays open (`ambiguous`).

Entries in more than one project leave the upload as `mixed_projects`, as a
deletion leaves it, and two open entries of it in one class and cohort
leave it as `shared_class`: they are reported, not merged, since which of
the data listed is whose can't be told. The one exception is an entry of
the upload's record beside one reconcile opened, which counts at least all
of their class listed there. Reconcile opens an entry only in a class none
of the upload's open entries there is in, so the record's entry was placed
there later, by its upload ID. The two count the same data, and the
record's entry is closed as `counted_twice`
([#2532](https://github.com/scttfrdmn/cargoship/issues/2532)). An `ambiguous` entry doesn't stop its
upload's other entries from being reconciled where they are recorded, and a
class none of them is in from opening there. Each errs high: the entries
left open accrue as before, beside any opened.

**Untracked data.** An upload under a listed location that no open entry
stands for is reported as untracked. `--adopt` opens entries for it in the
project named, from the snapshot (or from when a run first listed it counted
by no project's budget, where one did: [its first
sighting](#attributing-uncounted-data-by-hand)), once it has a final manifest, was stored
before `--min-age`, and no entry of its upload, under any location or
project, was closed within it. Until then a run reports it as
`no_final_manifest` or `recent`, with or without `--adopt`, and whichever
project the run is of, even where the data is another project's to adopt, so
the report names an `--adopt` run only for data that run adopts:

```bash
cargoship budget reconcile project1 --location s3://research-data/backups --adopt --apply
```

**A run with a project lists every project's locations**, not only its own
([#1969](https://github.com/scttfrdmn/cargoship/issues/1969)). So it judges
its project's entries on what every location holds, as a run of every
project does: an upload moved to a location where only another project's
entries are recorded is `moved` there, not `gone`. It changes only its own
project's entries.

It adopts data only into a project whose entries may stand for it. Those
are the entries the reason names (a `moved` entry, or one with no
location), or else the upload's other open entries, whose data this is
another copy of. Data none of whose upload has an open entry anywhere is
adopted by a run of a project with entries under that location, or one that
`--location` names. Otherwise the data is reported untracked, naming the run
that adopts it (`budget reconcile "p" --adopt`). So adopting doesn't move an
upload's spend from one project to another. An upload with entries in more
than one project is adopted by a run of either, since whose it is can't be
told; but where its entries of either may have been moved there, each run
adopts only the data in its own project's classes
([moves](#an-upload-moved-outside-cargoship)).

A run doesn't adopt data whose upload has an open entry under a location the
run doesn't list, since that entry may stand for it. It says so first, before
any wait, because only a run that lists that location changes it. Nor is a
copy under another location marked `moved` while its entries' bucket is
`bucket_not_found`. That copy is reported untracked and adoptable, which
errs high until `--bucket-gone` closes the entries in the missing bucket.

**Where it errs, and which way:**

- **A versioned bucket errs low.** A delete there leaves a delete marker, and
  the objects' noncurrent versions are still stored and billed until a
  lifecycle rule expires them. Reconcile lists current objects only, so it
  closes the upload as `gone`, and the ledger then undercounts what S3 bills
  for those versions. Expire noncurrent versions with a lifecycle rule, or
  budget for them separately.
- **An S3-compatible endpoint that doesn't report storage classes errs
  high.** One that lists every object as STANDARD, or with no class, makes
  an entry in GLACIER, DEEP_ARCHIVE or another class look moved:
  `class_closed` books the rest of its minimum storage duration, and
  `class_opened` opens a STANDARD entry. Run reconcile against such an
  endpoint only for entries in STANDARD.
- **An object that isn't CargoShip's, under `uploads/<id>/`, errs high.**
  Everything there except CargoShip's control objects is counted as the
  upload's data. That includes an object you stored there yourself, and a
  directory marker a console or a tool such as rclone created (`shard-0/`).
  A marker is 0 bytes, but it counts as one of the upload's objects. A class
  billed per object (a minimum object size, an archive's overhead per
  object, Intelligent-Tiering's monitoring fee) then prices the entry on one
  object more, and a raw-basis entry's correction counts it.
- **A file named like a control object errs low.** A direct upload from
  v0.31.0 to v0.43.x whose source root held a file named `manifest.json`,
  `manifest.partial…` or `<final manifest>.pre-compact.bak` stored it at the
  upload's root. Reconcile takes it for a control object, so that file's
  size isn't counted.
- **Deleting a copy CargoShip didn't record errs low.** A deletion
  ([above](#deleting-data-closes-its-entries)) matches an entry with no
  location by its upload ID alone. Say you copied an upload elsewhere outside
  CargoShip, with `aws s3 sync`, and then deleted the copy. The deletion
  closes the entry, which stood for the original, still stored. Once
  `--min-age` has passed, `budget reconcile <project> --location <original>
  --adopt --apply` opens it again.
- It doesn't see incomplete multipart uploads.

#### An upload moved outside CargoShip

S3 has no move. Moving an upload with `aws s3 mv`, or a copy and a delete, is
billed as a copy to the new location, whose objects start their own minimum
storage duration there, and a delete at the old one, which charges the rest
of each class's minimum not yet stored, as early deletion. A run of the
project with `--adopt` books a `moved` upload that way ([#1979](https://github.com/scttfrdmn/cargoship/issues/1979)):

```bash
cargoship budget reconcile project1 --adopt --apply
```

- `moved_closed`: each of the upload's open entries of the project is
  closed when the move ended, which charges the rest of its minimum there,
  as a deletion does. A move deletes each object once it is copied, so the
  move ended at the latest LastModified of the upload's data where it is
  now, in the classes the run adopts. If a snapshot the ledger holds saw the
  entry's data stored later (a correction of its size, or a re-pricing), it
  is closed there instead.
- `moved_opened`: the data where the upload is now is opened in the project,
  per class, from the earliest LastModified of its data there in that class,
  when its copy began, priced at that location's region, with a minimum of
  its own.

The move is dated from the classes the run adopts alone. So where two
projects' shares of an upload were moved at different times, each run dates
its own share's move from its own data.

So the ledger counts each object at its old location until the move ended,
and at its new one from when the move began. **It errs high by at most the
dearer of the two rates over the move's own duration**, from the first copy
to the last: an object copied partway through is counted at both locations
for the rest of the move. An upload of one object, copied at once, is
counted exactly as S3 bills it. **It errs low if the old copy was deleted
after the move ended, and after every snapshot that saw it**: copied, then
deleted later. A copy made with S3 Replication isn't dated this way at all
([below](#a-move-made-with-s3-replication)). A move that ended before the
months the ledger has settled ([the accrual ledger](#the-accrual-ledger)) is
closed where they end, since they already hold the old copy's storage to
there: that errs high by the old class's rate from the move's end to there.

These aren't in the accrual ledger, so a budget doesn't count them: restoring
a GLACIER or DEEP_ARCHIVE object, which S3 needs before it can copy one (the
retrieval fee, and the restored copy's storage while it is kept), the
requests the copy and the delete made, and the data transfer between regions
that a move to another region pays. Budget for them separately.

An upload moved to more than one location listed is booked at each: its
entries are closed once, and the data at each location is opened, since S3
bills each copy. The rule below that an upload stored under more than one
location stops the move applies only to an entry of it with no location.

An entry of the upload with no location may stand for part of it. It is
closed in the move too, when the move ended, with the same early-deletion
rule, when it is the run's project's, was recorded before `--min-age`, and
the upload is stored under only one location listed, the one it was moved
to. If what it stood for is the data there, not data moved, what it books
is counted twice, since the data there is opened from its copy: it errs
high by at most its whole minimum, or its storage up to the last snapshot
that saw it, if that is longer. Left open beside the data adopted, its
class would be counted twice for good.

**An upload whose entries are in more than one project** is moved one
project at a time, each by its own run, and each adopts only its share. The
data where the upload is now is attributed to a project by its class: the
class of that project's entries that may stand for it, when no other
project's is in that class. Those are its moved entries, its entries with no
location, and its entries recorded there none, or less, of whose data is in
their class now, which may be in another class: such an entry may stand for
data in any class. That holds on every path, so a run never opens data into
its project, as `class_opened` or as `adopted`, that is another project's by
its class. So with project P's entries in STANDARD and Q's in GLACIER, P's
run closes P's entries and adopts the STANDARD data, and reports the GLACIER
data as Q's, naming `budget reconcile "Q" --adopt`. Q's entries stay `moved`
until Q's run moves them; P's new entry where the upload is now doesn't
close them as `gone`. Data in a class that is no one project's, such as one
a copy into another class, or a lifecycle rule, leaves, is reported
`mixed_projects`, naming the projects, and isn't adopted; a project whose
entries' class isn't there books no move, and the reason says why.

An entry where the upload is now none, or less, of whose data is in its
class there now isn't closed, or corrected, while data there in a class
none of the entries there is in is another project's, or no one's: its data
may be there, in another class, and closing it would leave its share to the
other project, or to no one. It stays open as `mixed_projects`, counted at
its recorded rate. That errs high where a lifecycle rule moved its data into
a colder class, as one does, and low where a copy moved it into a dearer
one. Such an entry may stand for data in any
class there, so that data is no one project's by its class, and no run books
it: no project's move is booked there, and the entry stays open for as long
as that data is listed there so, unless it is re-attributed by hand to the
project whose data it is now ([below](#changing-an-accrual-entry-by-hand)),
whose next run books the data.

Say project P's entry is recorded where the upload is now, in STANDARD, and
a lifecycle rule moved its data there into GLACIER; and project Q's entry,
GLACIER where the upload was, was moved there too. All of the upload there
is GLACIER: P's entry may stand for some of it, and Q's for the rest. P's
run holds P's entry open (`mixed_projects`), Q's run books no move of Q's
(`moved`), and both entries stay open at their recorded rates on every run
while that GLACIER data is listed there.

If that GLACIER data is all Q's now, re-attribute P's entry to Q, from when
it became Q's:

```bash
cargoship budget entry reattribute P --to Q --upload 1a2b3c \
  --location s3://new-bucket/backups --class STANDARD --at 2026-11-30 \
  --note "Q took the dataset over" --apply
```

All of the upload's open entries are then Q's, and the hold ends. Q's next
run closes Q's entry where the upload was as `gone`, since a Q entry is now
recorded where the upload is, so that is no longer a move of it. It books
the continuation's class change (`class_closed` STANDARD, `class_opened`
GLACIER, both GiB), dated at its snapshot, as any class change is: the
ledger counts P's GiB as STANDARD until then, which errs high where the
rule moved it into a colder class, as one does. A run after that books
nothing. Nothing is counted twice, and Q's budget pays for P's GiB from
`--at`.

Otherwise no part of the move is booked: the entries stay `moved`, and the
reason says why. That happens when:

- the data at a location where the upload is now can't be adopted yet: it
  has no final manifest, it was stored within `--min-age`, an entry of its
  upload was recorded or closed within it, or it isn't the project's to
  adopt (see **Untracked data** above, and the projects' shares above);
- the listing there gives no time the data was stored (an S3-compatible
  endpoint that lists no LastModified), so when it was moved can't be told;
- the upload's entries under two locations may have been moved to
  different locations listed, so which data is whose can't be told;
- an entry of the upload with no location can't be closed with the rest: it
  is another project's, was recorded within `--min-age`, or the upload is
  stored under more than one location listed. Closing the rest without it
  would leave it beside the data adopted, counted twice for good.

A run without `--adopt` reports such a move as `moved` too, with the reason
a run of the entries' project with `--adopt` would refuse it, and names no
run, since none books it.

**A move waits** while the data at a location it adopts can't be read yet:
that data has no final manifest, or it was stored within `--min-age`, or an
entry of its upload was recorded or closed within it. Nothing of the move is
booked then, and the data at the other locations the upload may have been
moved to isn't adopted either, with or without `--adopt`. So the moved
entries count it, once, at their recorded rate. The report gives that data
as `moved`, naming the entries and the location the move waits for, and the
entries' reason says why it waits. The first run with `--adopt` that can
adopt that data books the whole move, dated from the copies, as if it hadn't
waited, except across a settled month: a move that ended before the months
the ledger has settled is closed where they end, so a wait that crosses one
errs high, by the moved entries' rate from the last copy to that boundary.
Adopting part of it would err low by the data not yet read, which a
budget gate would let through. A move waits only for its own data: another
project's data at the same location, in a class that is that project's, is
reported as that project's run would book it. An upload that never completes leaves the
move waiting, its entries counted at their recorded rate, until its data is
deleted. A move refused for good doesn't wait, whether that data is ready or
not, and the first run reports that refusal
([#2053](https://github.com/scttfrdmn/cargoship/issues/2053)). That covers an
entry of its upload under a location the run doesn't list. It also covers an
entry of its upload with no location that can't be closed in the move: either
the upload is stored under more than one location listed, or the entry is
another project's. And it covers a copy whose data is ready, where the
upload's entries are in more than one project and which of that data is the
project's can't be told: a ready copy's classes are final, so another copy
that isn't ready yet doesn't hold that refusal back. A wait holds back the
adoption of the upload's other copies, and a refusal doesn't, so a ready
copy that is the project's is adopted on the first run, as the next
paragraph says, not on the run after the other copy is ready.

While an entry of its upload is under a location the run doesn't list, no
run adopts its data anywhere. Every run, with `--adopt` or
without, reports that first for each copy of it, before the data isn't
ready or an entry was recorded or closed within `--min-age`. Only a run that
lists that location changes it.

The data where the upload is now may still be adopted when the move is
refused for good, not waiting: when it is the project's, by its class, and
adoptable, as untracked data is. That happens when an entry of the upload
with no location stops the move, or another location the upload may have
been moved to holds data that isn't the project's. The moved entries that data counts all of, in their
class, in bytes and objects, are then closed as `gone`, at the snapshot, in
the same run, since it is adopted in their place from then. So the ledger
counts their old rate in place of the new one until the snapshot.

A moved entry the data adopted counts less of stays open, `moved`, beside it,
since it may stand for more than that data. Part of what it counts is then
counted twice, which errs high. It stays open while another location it may
have been moved to holds its upload, and closes as `gone` once none does.

A move made with S3 Replication books nothing either, until `--moved-at`
dates it, and its entries are `replica`, not `moved`
([below](#a-move-made-with-s3-replication)).

A run that S3 denied listing a location where only other projects' entries
are recorded books no move: the upload may be there too, so its entries are
left open as `unlisted` ([permissions](#reconcile-permissions)). The data
where the upload is now is adopted beside them only when they count less
than it, as before.

##### A move made with S3 Replication

A copy made with S3 Replication, or Batch Replication, keeps the
LastModified of the object it copies. So the listing where the upload is now
shows the times the upload was written, not when it was copied, and dating
the move from them would book the old copy's storage, and the new one's, as
far off as the upload's age. Reconcile doesn't date such a move from its
listing ([#1979](https://github.com/scttfrdmn/cargoship/issues/1979)).

It takes a move for one made with replication when the earliest
LastModified of the data where the upload is now, in the classes the run
would adopt, is no later than the latest the ledger knows its entries' data
was written: when each entry was recorded, which CargoShip does once the
upload's data is stored, or a later correction of its size that found more
of it stored. A copy made by hand can't be older than that, so one made
after the upload was recorded, even a minute after its last object, is
dated from its listing, as above. S3 lists LastModified to the second, so a
copy made in the same second as the record is taken for a replica. The
guard rests on the recording machine's clock: one behind S3's by more than
the time from the upload's last object to its record can make a replica
look like a copy made by hand.

Nothing of such a move is booked, with or without `--adopt`, unless an
earlier listing bounds it (below): the entries stay open, `replica`, counted
at their recorded rates where they are recorded, and the data where the
upload is now is reported `replica`, not adopted. No later run books it
another way: its entries aren't closed as `gone`, corrected or re-priced
while that data is listed, nor is the data there opened from its
LastModified. So until the move is bounded or dated, the ledger counts the
upload at its old location's rate, not its new one's, and books no early
deletion of the old copy, nor the new copy's minimum.

**An earlier listing bounds it**
([#2029](https://github.com/scttfrdmn/cargoship/issues/2029)). Each run with
`--apply` records, beside the accrual ledger, each location it listed in
full: its snapshot, and the uploads storing data there (the listing record,
`accrual/v1/listings.json` on an S3 store, `budgets.accrual-listings.json`
beside a local store's file). For each upload, it keeps when a recorded
listing first found it there, and the recorded listing just before that,
which found none of it: its last absence there. Both are written once, and
later listings that find the upload there carry them unchanged. Every
object of the upload there was copied after its last absence, and no copy
of an object is made before the object was written, which S3 Replication
keeps as its LastModified. So a run of the project with `--adopt` books the
move:

- each class there is opened (`moved_opened`) from the later of the
  upload's last absence there and the earliest LastModified of its data
  there, which never errs low: it errs high by the new copy's rate from then
  to the copy;
- the entries are closed (`moved_closed`) at this run's snapshot, with the
  rest of their minimum, which errs high by the old copy's rate from its
  deletion to the snapshot.

Both errors are within the time from the upload's last absence there to
this run. A class any of whose data there was last modified after the
entries' data was written, as the ledger knows it, was rewritten there
after the copy, at least in part, such as by an in-place copy that changed
its class. Its earliest LastModified may then be a rewritten object's copy,
made after its own source was written, so LastModified bounds nothing: it is
opened from the last absence instead. A class whose objects there were
rewritten in place after the copy, each no later than the ledger knows the
entries' data was written (a later correction of their size can move that),
isn't caught that way, and errs low by up to the time from the copy to the
rewrite. No CargoShip operation does that: one that writes a moved upload's
objects there records an entry of the upload there, and the upload isn't
moved there then. On a store whose replication stamps each copy with the
time it was made, the earliest LastModified is the first copy's, so the
opening is exact; the entries' close still errs high, to the snapshot.

**What keeps a bound, and what ends it.** Any run with `--apply` that lists
the location after the copy keeps the upload's last absence there: a run
without `--adopt`, another project's run, the project's own run while the
move waits (no final manifest yet, or within `--min-age`), or a run that
lists the copy beside its source, before the source is deleted. So a run
without `--adopt` reports a move a listing bounds as one the project's run
with `--adopt` books, and that run books it, however many runs list the
location in between. A recorded listing that finds none of the upload there
drops its times; if it is copied there again, the bound is the latest
listing that found none of it. A run reads the record when it begins, before it lists anything, so a listing
another run records meanwhile doesn't bound this run's move: that listing
may have come after this run's, and after the copy this run found was
deleted, which would err low.

A move to a location no run with `--apply` listed before the copy, such as
one made before this release, or one where the first recorded listing found
the upload there already, as each since did, books nothing, as above, and
the reason says why. Give the location where the upload will be copied with
`--location` on runs with `--apply` before the copy, so a later move there
is bounded. A listing S3 denied, or one of a bucket S3 says is missing,
isn't recorded, and that location's older record stands. On a local store,
the record's times are the snapshot this machine's clock gives, not S3's:
a clock ahead of S3's dates each last absence that much late, which can err
low by as much. On an S3 store, they are S3's.

`--moved-at UPLOAD=TIME`, with `--adopt` and a project, dates it where you
know when the copy was made, bounded or not:

```bash
cargoship budget reconcile project1 --adopt --moved-at 1a2b3c=2026-11-30T09:00:00Z --apply
```

TIME is when the copy where the upload is now was made, as RFC 3339 or a
date (midnight UTC). The data there is opened from TIME, and the entries are
closed at TIME, or where a later snapshot the ledger holds saw them, with
the rest of their minimum, and the settled months' rule above. If the old
copy was deleted well after TIME, its storage from then to its deletion,
past the last snapshot that saw it, isn't booked: that errs low.

`--moved-at` may be given once for each upload. It exits 2, changing
nothing, when it isn't given with `--adopt` and a project, when the run
finds no move of the upload's entries in the project, when that move is
dated from its listing (not one made with replication) or can't be booked
for another reason, or when TIME is before the latest of the entries the
move closes was recorded, before the upload's last absence where it is now
(a recorded listing that found none of it there), or after the snapshot.
Uploads it doesn't name that were moved with replication book nothing
unless a listing bounds them, and other moves are booked from their
listings, on the same run.

For a direct upload before v0.52.0 to a prefix `path.Join` changes
(`s3://b/x//y`), the record also says where the run counted the files it
stored under the prefix cleaned (`files_at`, `s3://b/x/y`), where the run
kept them counted with the upload's entry there
([#2539](https://github.com/scttfrdmn/cargoship/issues/2539)). The
upload's entries at `s3://b/x//y` then stand for its own data there alone,
such as copies of the files that `--adopt` adopted, so once that data is
deleted, they are closed as `gone`, with any early deletion. Each run that
can decide records the decision again, with the upload at `s3://b/x//y`
even when nothing else of it is stored there, which bounds a later move
there less tightly, never wrongly. A run that can't decide, as when the
upload's manifest at `s3://b/x//y` can't be read or S3 denies the listing
of `s3://b/x/y`, keeps the record's decision, and moves no data. The
decision holds while an entry of the upload is open at `s3://b/x/y`, and
lapses once none is. **Losing it bills low:** a run with no decision
recorded decides from its listing alone, and once the upload's own data at
`s3://b/x//y` is deleted, its entry there holds as much as the files, so
the run takes it to stand for them: it closes the entry at `s3://b/x/y` as
`counted_twice`, and books the deletion nowhere, nor its early deletion. A
record that says so is format 2, which a release before v0.54.0 can't
read: its `budget reconcile --apply` is refused, asking for an upgrade,
and its dry run is bounded by no listing. Nothing else reads the record,
so its uploads and budget gates don't change. A record that says it of no
upload is still format 1.

The record also keeps, for each location, the measures that show an entry
counted the objects of an upload stored inside its upload's root
(`measured`, [#2729](https://github.com/scttfrdmn/cargoship/issues/2729),
[above](#reconciling-the-ledger-with-s3)): the entry, the run's snapshot,
its size then, how many closes it had, and those objects, as listed. A
later run that leaves the entry so carries the measure on, and one that
finds it changed drops it. A measure needs no newer format: a release
before v0.55.0 drops it when it writes the record, and a cut it would have
shown is then booked as deleted, with its early deletion, which errs high.

The listing record is written after the ledger. If that write fails, the
run prints what the ledger got and exits 1, saying the ledger was written,
or had nothing to change, and the record wasn't; the older record stands.
That bounds a later move less tightly, or not at all, and never wrongly,
but it doesn't hold a `files_at` decision the run made, which is lost
until a run with `--apply` records it, and losing it bills low (above).
Nor does it hold a measure the run made: a cut it would have shown is
booked as deleted, with its early deletion, which errs high.
Fix the cause and run again with `--apply`. A
run with `--apply` whose ledger has nothing to change still records its
listings, and says so. The count it gives (`listings_recorded`) leaves out
a location whose record is of a later listing already, another run's,
which stands; a dry run counts against the record as it began.

A record that can't be read is never written over. A dry run warns of it,
and its `replica` reasons say so, and it is bounded by no listing; a run
with `--apply` is refused, and writes nothing. What to do depends on why,
and the message says which:

- written by a newer cargoship: upgrade. Moving it aside would lose the
  newer release's record.
- S3 denied the read: grant `s3:GetObject` on the store's `accrual/*`, or
  run as an identity that has it.
- the read failed: retry once the store can be read.
- corrupt: move it aside. Without it, no listing bounds a move until a run
  with `--apply` records another, and its `files_at` decisions are lost,
  which bills low (above): a run decides each again only while the
  upload's own data at the prefix as typed is still stored.

**A run that doesn't list where the upload is now** can't see it there, and
closes its entries as `gone`, at its snapshot, as it closes any entry whose
upload it doesn't find. A later run that lists that location again doesn't
book the copy as new, which would book the move another way. Where all of
the upload's entries under a location are closed, data elsewhere, in a class
none of the open entries there is in, whose earliest LastModified is no
later than the latest the ledger knows their data was written, is taken for
a copy of what they stood for, made with replication. It isn't adopted, nor
opened in a class beside an entry there (`class_opened`), on any run. It is
reported `replica`, and the reason names when those entries were closed.

`--moved-at UPLOAD=TIME` then opens it from TIME, which must be at or after
that close, since their storage is booked to there, and at or after the
latest close of the upload's entries where the copy is now, in its class,
since that storage is booked there to then (the refusal, and the reason,
name the time). So the old copy is counted to its close and the new one
from TIME, and never both at once. From
when the copy was really made to the close, the ledger counts the old
copy's rate, not the new one's. That errs low when the new class or region
is dearer, and high when the old one is. If those entries are another
project's, the reason names that project's run.

If they are in more than one project, each class of the copy is attributed
to the project whose entries were in that class, and each project dates its
own share with `--moved-at` in its own run. That share's TIME must be at or
after the close of that project's entries, and after they were recorded, so
no project is booked before its entry existed. So with P's entry in
GLACIER_IR and Q's in GLACIER, P's run books the GLACIER_IR copy and Q's run
books the GLACIER one.

A class goes to that project only where the copy counts no more than its
entries in the class stood for, in objects, and in bytes where they were
measured. A replication rule can set the destination's storage class, which
puts copies of entries in different classes into one. So with P's GiB in
STANDARD and Q's GiB in GLACIER copied as 2 GiB of STANDARD, the STANDARD
there is more than P's entries stood for, and whose it is can't be told (see
the next paragraph).

An open entry of the upload elsewhere counts too: a copy in its class may be
a copy of it. Where it is the only entry that was in that class, and no
closed one was, the copy there is another copy of that open entry's data,
not a copy of the closed entries. It is adopted, from the snapshot, by the
open entry's project's run with `--adopt`, as an extra copy is, and
`--moved-at` doesn't date it.

Where entries of more than one project were in a class, or none was, or the
copy there is more than the one project's entries in it stood for, whose
that copy is can't be told, and no run books it. It is reported on every run,
in a section of its own, as counted by no project's budget. The report gives
its size, its class, its rate there and an estimate of a month of it at that
rate (`rate` and `uncounted_monthly` with `--json`), and when a run first
listed it so (`first_listed`). Each run also warns on stderr. **That errs
low, and the budget gate doesn't see it,** so a budget may let through
spend this copy should have counted, until you attribute it by hand to the
project whose it is ([below](#attributing-uncounted-data-by-hand)).

Two cases are reconciled as before:
- **A class change.** Where an entry there has less of its data in its
  class now, a lifecycle rule, which keeps LastModified too, may have moved
  that data into another class. So that data is booked as a class change.
- **The upload is still where it was recorded.** Data where some of the
  upload's entries are still open is an extra copy, not a move. It is
  adopted, from the snapshot, as untracked data is. So is data under the
  location where the closed entries were recorded.

**A copy in a class an entry there is in** can't be told from that entry's
own data, whether its entries elsewhere are open or closed. Where an entry
of the upload is recorded where the copy is, in the class the copy is in,
the copy is booked as that entry's growth (`resized`), from the snapshot.
The entries it was copied from are closed as `gone`, at the snapshot too,
once their data is deleted. Until the snapshot, the ledger counts the old
copy's rate in place of the new copy's, so it is off by at most the dearer
of the two rates from the copy to the snapshot. It errs high only when the
old class (or region) is dearer and the old copy was deleted soon after the
copy; otherwise it errs low. S3 billed both copies from the copy to the old
copy's deletion, and the ledger counts one of them at a time.
`--moved-at` can't date it: the run finds no move of the upload to book, so
it exits 2.

Give the location where the upload is now with `--location` on each run
until the move is dated, so its entries aren't closed as `gone` meanwhile.

##### Attributing uncounted data by hand

Data counted by no project's budget is opened in a project by a run of
that project with `--adopt` and `--attribute UPLOAD:CLASS=TIME`, with
`--note` saying why:

```bash
cargoship budget reconcile project1 --adopt --attribute 1a2b3c:GLACIER_IR=2026-11-30 \
  --note "replicated for project1, by the bucket's tags" --apply
```

The run opens UPLOAD's data in CLASS there in the project, from TIME, at
that location's region, and reports it `attributed`. The entry is recorded
as made by hand, with the run's snapshot and the note. Later runs
reconcile it as any other entry, and no longer report the data as counted
by no project's budget. `--attribute` may be given once for each upload and
class. It is read from the right: the last `=` splits off TIME and the last
`:` before it CLASS, so an upload ID holding either is read as given.

TIME is when the copy there was made, as RFC 3339 or a date (midnight UTC).
It is bounded on both sides:

- **No earlier than the latest close, or record, of the entries it may be a
  copy of,** in every project, nor than the latest close of the upload's
  entries at that location in CLASS (an earlier attribution closed by hand,
  say), since their storage is booked to there. So the old copy and the new
  one are never both counted at once, nor two entries there. The report
  gives the bound, and so does the refusal.
- **No later than when it was first listed so.** A run with `--apply` that
  reports data as counted by no project's budget records the snapshot that
  first listed it there, for its upload, location and class, unless one is
  recorded already. The report gives it, and so does the refusal. Where
  none is recorded yet, the bound is this run's snapshot. A dry run says it
  would record one ("first sightings ... recorded" on the summary line).

So a TIME after the copy was really made errs low by at most the time from
the copy to the first run with `--apply` that listed it. The record is
removed when a run that lists that location finds the data gone, or counted
there: an open entry of its upload there in its class, which `--attribute`,
`--adopt` or a move opened. It is kept otherwise, whatever the run reports
the data as. Once the entries it may be a copy of settle away, the data is
plain `untracked`, and the first run with `--adopt` adopts it from that
record, the earliest it is known to have been there, not from its own
snapshot, so the time it was counted by no project's budget isn't left out;
the reason says so. One at a location the run doesn't list, or in a bucket
S3 says is missing, is kept.

`--attribute` exits 2, changing nothing, when it isn't given with `--adopt`
and a project, or without `--note`, when `--note` is given without it, when
`--moved-at` names the same upload, when the run finds no data of UPLOAD in
CLASS counted by no project's budget, when TIME is outside the bounds above,
or when the data there can't be adopted yet: it has no final manifest, or
it was stored, or an entry of its upload was recorded or closed, within
`--min-age`. Where that data is a project's by its class, the
refusal names the run that books it with `--moved-at`; `--moved-at` given
for uncounted data names `--attribute`.

#### Reconcile permissions

Reconcile needs `s3:ListBucket` on each bucket it lists. With `--apply` it
also needs the store's `accrual/*` permissions above. Under a prefix with an
interior `//`, or a `.` or `..` segment, it also lists each direct upload's
root under the prefix cleaned (`x/y/uploads/<id>/` for `s3://b/x//y`), so a
policy that limits `s3:ListBucket` with an `s3:prefix` condition must allow
that prefix too. When that root holds anything, or S3 denies the listing, it
reads the upload's manifest, which needs `s3:GetObject` on
`<prefix>/uploads/*/manifest.json*` (#2123). An upload stored since v0.52.0
holds nothing there, so the listing is enough to count it. With the
listing denied, the manifest alone can't say so, as a resume may have kept
copies of its files there (#2149): each direct upload under such a prefix
is left unmeasured then, whichever release stored it. An upload
with files there that reconcile can't list or read is warned of and left
unmeasured (`manifest_only`), and the run carries on (#2095). For an entry
that may stand for data a release before v0.52.0 stored under a rooted root
(`/p/uploads/<id>/` for `s3://b/p`, under `manifest_only` above), it lists
the rooted uploads prefixes too, `/p/uploads/` and `/p//uploads/` (and
`/x/y/uploads/` for `s3://b/x//y`), so a policy that limits `s3:ListBucket`
to `p/*` must allow them as well. Until it does, each run holds such an
entry whose upload has no manifest at its location, or whose manifest
records `/p`, names a key under a rooted root, or is encrypted, which errs
high (#2141). For the last it reads the manifest, which needs
`s3:GetObject` on it.
Which buckets it must list depends on the run:

- **A run of every project** lists every bucket an open entry is recorded
  in, and each `--location`'s. A listing that fails stops it before it
  writes anything, and the error names the location.
- **A run with a project** must list its own project's buckets and each
  `--location`'s, under the same rule. It needs another project's buckets
  to see an upload of its own moved there: to close its entries as `gone`
  or in a move, and, with `--adopt`, to adopt the data there. If S3 denies
  listing a location where only other projects' entries are recorded, the
  run warns, names that location, and carries on. On that run it closes
  none of its project's entries as `gone` or `bucket_gone`, or in a move,
  since their uploads may have been moved there. Each is left open as
  `unlisted`, and the reason names the location and the permission a run
  needs to list it. That errs high.
  So a project's operator who can list only that project's buckets can
  still reconcile it. Any other failure there stops the run, as above.

```json
{
  "Effect": "Allow",
  "Action": "s3:ListBucket",
  "Resource": "arn:aws:s3:::research-data"
}
```

A run with a project costs what a run of every project does: one
`ListObjectsV2` request per 1,000 objects under each location's `uploads/`,
billed at the LIST request price (in us-east-1, $0.005 per 1,000 requests).

#### Re-pricing

An entry whose data didn't change is re-priced when its price did
([#1883](https://github.com/scttfrdmn/cargoship/issues/1883)). That happens when
the AWS Price List prices its class in its region at another rate than the one
in force, when a price override applies to it now or no longer does, or when
the contract pricing changed its net price. The dry run lists each one as
`repriced`, with the rate it accrued at and the one it accrues at now.
`--apply` writes it.

- **It counts from the snapshot on, never before it.** What the entry accrued
  before keeps the rate it accrued at. A contract change counts from the
  reconcile that sees it, not from when the contract began.
- **It is one entry with a dated rate, not a close and a new entry.** Its
  minimum storage duration still counts from its upload, so a price change
  books no early deletion and no second minimum. A later early deletion is
  charged once, at the rate in force when the data is deleted. A balance's
  entry keeps its range of chunks, so later runs still count each chunk in
  the entry it belongs to. A deletion, prune, balance or reconcile that
  closes an entry at a time before a re-pricing that another machine has
  already saved drops that re-pricing, since it no longer prices anything.
- **Only the AWS Price List or a price override re-prices an entry, never the
  fallback table.** The table is a dated stand-in for a Price List that didn't
  answer, not a price change, so an entry priced from the Price List never
  moves to it. Such an entry keeps its rate, and is counted under "Not
  re-priced" with the code `fallback_price`, by reason. With the Price List
  down that is every unchanged entry, so the text gives one line a reason;
  `--verbose` lists each entry, and `--json` gives them all. The Price List may
  not have answered, or may give no price for the class in that region. The
  entry may record no region, or be in a class CargoShip doesn't model. Where
  a price override applies and the Price List doesn't answer, the override is
  the net price, beside the list price in force.
- An entry the same run corrects (`resized`) is re-priced by the next run. A
  provisional adoption isn't re-priced by reconcile: the first save the Price
  List answers re-prices it from its start
  ([the accrual ledger](#the-accrual-ledger)). An entry with no location
  that the run locates (`located`) is re-priced in the same run, where it
  is located. One the run doesn't locate isn't re-priced: a run with no
  `--location` counts it among the entries that "record no location, so
  they weren't checked, or re-priced". Every entry adopted from a release
  before v0.52.0 has no location, so give `--location` where its upload is
  stored.
- **A `moved` entry isn't re-priced**, and isn't counted under "Not
  re-priced" either. None of its upload is where it is recorded, so it keeps
  its recorded rate, at the region it is recorded in, until a run with
  `--adopt` closes it, and opens the data where its upload is now, at that
  location's region ([moves](#an-upload-moved-outside-cargoship)).
- **The contract pricing and price overrides are the ones in the config of
  the machine that runs reconcile.** Two machines with different configs
  re-price the same entries back and forth on each run, each to its own
  prices. Run reconcile from one place, or keep the pricing config the same
  on every machine that runs it.
- Intelligent-Tiering's monitoring fee is the built-in table's, not the Price
  List's, as it is for an upload. It changes with a CargoShip release, not by
  reconcile: a change of the fee alone doesn't re-price an entry. An entry
  re-priced for its storage price takes the fee in force then, as a new
  upload does.

### Changing an accrual entry by hand

Where no reconcile run can change an entry, `budget entry` does
([#2036](https://github.com/scttfrdmn/cargoship/issues/2036)): `close` ends
it, and `reattribute` makes its data another project's, each from a time you
give with `--at`. Each change is recorded as made by hand, with when the
command ran and `--note`, so a later reconcile, or anyone reading the
ledger, tells it from a change a listing made.

```bash
# What a close by hand would write
cargoship budget entry close project1 --upload 1a2b3c --location s3://my-bucket/backups \
  --class STANDARD --at 2026-11-30 --note "deleted with the bucket's console"

# Make an entry's data another project's from 30 November
cargoship budget entry reattribute project1 --to project2 --upload 1a2b3c \
  --location s3://my-bucket/backups --class STANDARD --at 2026-11-30 \
  --note "project2 took the dataset over" --apply
```

The entry is named by its project, `--upload`, `--location` (or
`--no-location`, for one recorded with none) and `--class`, as reconcile
reports it. `--entry ID`, in full or the 12 characters a report prints, picks
one where more than one open entry matches: a balance's cohort, or two
entries of an upload in one class. `--at` is RFC 3339 or a date (midnight
UTC), and `--note`, at most 500 printable characters, says why. A note that
holds any other character is refused, and the error names that character by
its code point and position. The refused characters include a no-break space
(U+00A0), an ideographic space (U+3000) and an emoji's zero-width joiner
(U+200D): cargoship v0.52.0 to v0.55.0 would find a ledger holding one of
them corrupt. Type an ordinary space (U+0020) instead. Since v0.56.0, a
stored note may hold any of those characters and is still read. A note that
holds a control character, a line or paragraph separator, or a bidirectional
override or isolate is refused when given and found corrupt when read. Each is a
dry run unless `--apply` is given: it says what it would write, and each
project's budget window total before and after, as the budget gate projects
it, and writes nothing. `--json` gives the same as one document. A change
the ledger holds already writes nothing again, so the same command is safe
to run twice.

- **`close`** counts the entry's storage to `--at`, and books the rest of its
  class's minimum storage duration then as early deletion, as S3 bills a
  delete. It is for data that is gone, or counted by another entry, where
  no reconcile closes it. Where the data wasn't deleted, that errs high. Data that is still listed is untracked once its entry is
  closed, so the next reconcile with `--adopt` adopts it into that run's
  project, from the snapshot. Where the upload's entries elsewhere are
  closed in more than one project, as for data [attributed by
  hand](#attributing-uncounted-data-by-hand), it is reported counted by no
  project's budget again instead, and is attributed again from no earlier
  than this close. Where the data is another project's, use `reattribute`
  instead.
- **`reattribute PROJECT --to OTHER`** closes the entry at `--at` with no
  early deletion, and opens a continuation of it in OTHER. The continuation
  keeps the entry's start, so its minimum still counts from the upload, and
  its class, region, location, size and the rate in force at `--at`, with
  its later re-pricings. It accrues from `--at` and books no requests, since
  the entry did. Since v0.55.0 it also keeps the entry's small objects (its
  objects under 128 KB), so it bills each object as the entry did
  ([#2608](https://github.com/scttfrdmn/cargoship/issues/2608)). Where part
  of the entry was deleted before `--at`, which objects are left isn't
  known. The continuation then records a bound worked out from the entry's
  small objects, which bills what is left as the entry billed it and errs
  high. So the two projects count what the entry counted alone:
  PROJECT to `--at`, and OTHER from it. OTHER needs no budget set. The
  continuation is an open entry like any other, which reconcile moves,
  corrects, re-prices and closes; whichever project's it is when its data is
  deleted pays the early deletion. Since v0.57.0, a continuation of an
  entry `budget reconcile` or `balance --execute` opened, or of such a
  continuation, records that, so a deletion record dated before the listing
  that opened the entry leaves it as it leaves the entry
  ([#3065](https://github.com/scttfrdmn/cargoship/issues/3065)); it makes
  the ledger format 3, which releases before v0.57.0 refuse
  ([the accrual ledger](#the-accrual-ledger)).

**Only cost moves.** Volume quotas count the legacy records, which keep
their project, so a re-attribute doesn't change either project's volume.
With `--apply`, a change that puts a project over its cost budget is warned
of on stderr, since the budget gate then refuses its uploads.

**A re-attribute is two saves**, the continuation first, on either store,
since on an S3 store the two projects may be in different shards. If the
second fails, both projects count the data from `--at`, which errs high,
and every other change of the entry is refused, naming the command that
finishes it: the same command, run again. That finishes it whatever became
of the entry since. Where a later month's settlement, or a reconcile's
close, took the entry past `--at`, its close is at the latest of them, and
the command says when: both projects count the data from `--at` to then,
which errs high. Where another change closed the entry, there is no close
to write. Where a reconcile listing, or a delete, closed the continuation
since, the data is gone from OTHER's count as from PROJECT's, so the
command finishes with the entry's re-attribute close, which books no early
deletion, since the continuation's close booked the rest of the minimum.
Where the continuation was closed by hand, or settled into OTHER's digest,
the command is refused, since closing the entry too would leave the data
counted by neither project; if its data is gone, close the entry by hand
instead, which books the rest of its minimum a second time and errs high.

**One re-attribute of an entry is under way at a time.** The first save
marks it under way in the ledger (`reattributing`, which an S3 store keeps
in `meta.json`), and the second clears it. A re-attribute of the same entry
begun meanwhile, from another host, say, with another `--to`, is refused
and writes nothing, so the ledger never holds two continuations of one
entry, which would count its data twice from `--at`. Where the continuation
is closed, or settled into OTHER's digest, before the second save, the
mark is dropped when the ledger is next settled, so the entry can be
changed again.

**Changes by hand are serialized.** A close by hand marks itself under way
too (`closing`, also in `meta.json`), in its one save. The mark stays until
a later change by hand finds the entry closed or gone; a settlement keeps
it. On an S3 store a change by hand that marks or clears one so writes
`meta.json` first, before the entries' shards, so two run at once from
different hosts, a close and a re-attribute of one entry, say, don't both
succeed: the second to save re-reads the ledger and is refused, naming the
command that finishes the first if it is still under way.

Where a close's save wrote its mark but not the entry's close (a failed
write of the entry's shard, say), the entry stays open, and every other
change of it is refused, naming the command that finishes it: the same
close, run again. As for a re-attribute, that finishes it whatever became
of the entry since. Where a later month's settlement, or a reconcile's
close, took the entry past `--at`, its close is at the latest of them, and
the command says when (`closes_at`): its storage is counted from `--at` to
then, which errs high.

It exits 2, changing nothing, when:

- no entry of the project matches, or the one that matches isn't open, or
  more than one does and `--entry` isn't given (the message lists them);
- `--at` is missing or malformed, after now (the budget store's time), or
  before the entry was recorded (for one `budget reconcile` opened, the
  snapshot that opened it; its storage before then stays with the project
  it was recorded under), before a continuation took its data over,
  before where the ledger has settled its accrual into the project's digest,
  or before a close a reconcile listing made of it (the command that
  finishes a re-attribute or a close under way is exempt from these last
  two, as above);
- `--note` is missing or invalid, or `--to` is missing or the entry's own
  project;
- the entry is a carried entry, which stands for trimmed records' totals,
  not an upload, or, for a re-attribute, a provisional adoption the Price
  List hasn't priced yet;
- the entry's re-attribute is done, or half done, or under way, with
  another `--to` or `--at` (for a half-done one, the message names the
  command that finishes it);
- for the command that finishes a half-done re-attribute, its continuation
  was closed by hand since, or settled into OTHER's digest;
- a close by hand of the entry is under way, and this isn't that close run
  again (the message names the command that finishes it).

Reconcile treats a hand close as any other close: it never reopens,
corrects or re-dates it. One dated within `--min-age` holds adoption of its
upload back, as any recent close does. A dry run needs only read access to
an S3 store; `--apply` needs its `accrual/*` permissions above.

## Common patterns

**Per-grant tracking.** Give each grant its own project and budget, over the
grant's budget period, then check status for quarterly reporting:

```bash
cargoship budget set nih-r01-genomics --cost 10000 --volume 5000 --period fixed --start 2026-04-01 --end 2027-03-31
cargoship budget set nih-r01-imaging  --cost 5000  --volume 2000 --period fixed --start 2026-04-01 --end 2027-03-31
cargoship budget status nih-r01-genomics --json \
  | jq '{window: .window.type, start: .window.start, end: .window.end, accrued: .window_accrued.net_cost, limit: .max_budget}'
```

Report `window_accrued` against `max_budget`, not `budget_used`: `budget_used`
is the cumulative recorded spend over the limit, the cost section's figure,
which isn't what the gate enforces
([#1478](https://github.com/scttfrdmn/cargoship/issues/1478) moves it to the
ledger). `window_accrued` is the first term of the gate's figure, not all of
it: the gate adds the data stored now kept to the window's end, and the run
([The budget gate](#the-budget-gate)). `budget status` doesn't show that
total; only a refusal states it. Alerts (`--cost-alert`) are judged on the
cumulative recorded spend too, so they don't warn of a window refusal.

**Cost-center allocation.** One project per business unit, scripted monthly
review:

```bash
for cc in engineering rnd datascience; do
  cargoship budget status costcenter-$cc --json
done
```

**Strict overrun prevention.** Low alert thresholds plus a hard limit means the
project warns early and blocks before any overage:

```bash
cargoship budget set clinical-trial --cost 25000 --cost-alert 0.90 \
  --period fixed --start 2026-01-01 --end 2028-12-31
```

When an upload is blocked, your options are to raise the budget (if funds
allow), upload less, delete data past its minimum storage duration, or pass
`--ignore-budget` to go ahead deliberately. A monthly, quarterly or yearly
window starts afresh with the next one; a fixed or lifetime window doesn't
([The budget gate](#the-budget-gate)). The volume quota never resets.

## Exporting for external monitoring

`--json` makes budget data easy to push into CloudWatch, dashboards, or custom
alerting:

```bash
ACCRUED=$(cargoship budget status proj1 --json | jq -e '.window_accrued.net_cost') &&
aws cloudwatch put-metric-data --namespace CargoShip/Budget \
  --metric-name WindowAccrued --value "$ACCRUED" --dimensions Project=proj1
```

Alarm on it against the budget's limit (`max_budget`), knowing it understates
what the gate refuses on, as [Common patterns](#common-patterns) says. `jq -e`
fails, and nothing is pushed, when `window_accrued` is absent because the
accrual ledger can't be read. Until
[#1478](https://github.com/scttfrdmn/cargoship/issues/1478), `budget_used` is
the cumulative recorded spend, so a metric of it measures something the gate
doesn't enforce.

For built-in notification channels (email, Slack, webhook, CloudWatch), use
[Alerts & notifications](/guides/cost/alerts) instead of rolling your own.

::: details How enforcement works under the hood
Every checked run goes through this sequence before transferring data:

1. **Check the volume quota** — would the run's size (before compression) push
   the projected volume past the limit? The volume recorded afterwards is the
   same measure, plus any archive padding.
2. **Estimate** the run's cost from its size, object count, storage class and
   region, at list prices, or net of your contract pricing when
   `cost_control.pricing` is set.
3. **Check the cost budget** — would the window's projected total, with the
   run, be over the limit? That total is what the accrual ledger accrued in
   the window, the data stored now kept to the window's end, and the run
   ([The budget gate](#the-budget-gate)).
4. **Proceed or refuse.**

When the run completes, its estimated cost and size are recorded in the budget
store, and its entry in the accrual ledger; nothing is reconciled with your AWS
bill afterwards. Only recorded runs count, as the table above says; other tools
are never recorded. Programmatic access to the same checks
(`CheckWindowBudgets`, `ProjectWindow`, `CheckProjectVolumeQuota`,
`SetProjectBudget`, `GetProjectBudgetStatus`) lives in the
`github.com/scttfrdmn/cargoship/pkg/aws/cost` package.
:::

## Best practices

::: tip
- **Budget per project, not globally**, once you have more than one workstream —
  it's the only way to attribute and cap spend independently.
- **Set both cost and volume limits** for grants; volume is often the harder
  constraint on shared storage allocations.
- **Alert early (75–80%), block at 100%** — the defaults are sensible; tighten
  alerts for high-risk projects.
- **Set a global budget** (`budget set --global`) so uploads without a project
  budget still hit a ceiling.
- **Watch the Window line for the cost budget**, not the cost section: until
  [#1478](https://github.com/scttfrdmn/cargoship/issues/1478) the cost
  section, its `Projected in 30d` included, is the cumulative recorded spend,
  which the gate doesn't enforce. For the volume quota, `Projected in 30d` is
  the trajectory of what is enforced, so it does catch trouble early.
- **Wire `window_accrued` from `--json` status into your monitoring**
  ([Exporting for external monitoring](#exporting-for-external-monitoring)).
- **Reconcile the accrual ledger regularly**
  ([Reconciling the ledger with S3](#reconciling-the-ledger-with-s3)), so the
  window also counts data deleted, or moved to another class, outside cargoship.
:::

## See also

- [How CargoShip prices](/guides/cost/pricing) — where the gate's prices come from, and list vs. net.
- [Estimating costs](/guides/cost/estimate) — size a budget before setting it.
- [Cost management & reporting](/guides/cost/management) — forecasts and burn rate.
- [Alerts & notifications](/guides/cost/alerts) — get told when limits approach.
- [Config files & precedence](/guides/config/files) — CargoShip's other settings.
- Reference: [Cost, budget & alerts commands](/reference/commands/cost).
