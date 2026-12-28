# Cost management & reporting

Once data is uploaded, CargoShip keeps a record of what it estimates each upload
cost and helps you understand where the money goes. Each record is CargoShip's
estimate, made when an upload or sync completes, not a figure from your AWS bill.
It holds the cost at list prices and net of your
[contract pricing](/guides/cost/pricing#contract-pricing), and the names of the
discounts that applied; budgets are enforced on net. See
[How CargoShip prices](/guides/cost/pricing) for where the prices come from and
[what spend means](/guides/cost/pricing#what-spend-means). Everything is organized around **projects**: an upload's cost is
recorded under the [project](/intro/concepts#project) you pass with `--project`,
and costs roll up per project. An `upload` without `--project` records nothing
until a budget store exists (after the first `budget set`). From then on it is
recorded with no project, and counts toward the
[global ceiling](/guides/cost/budgets#projects-vs-global-budgets) but toward no
project's budget.

The `cargoship cost` command tree covers reporting, forecasting, and burn-rate
analysis. For the exhaustive flag list, see the
[cost command reference](/reference/commands/cost).

::: tip Tag your uploads
Cost tracking is only as useful as your tagging. Pass `--project` on every
upload so spend attributes to something meaningful:

```bash
cargoship upload ./data s3://my-bucket/archives/ --project genomics-2026
```
:::

::: info Budgets and the ledger in five minutes
- **Two records.** The cost records on this page are each upload's estimate,
  made once: one month's storage, plus its requests
  ([What spend means](/guides/cost/pricing#what-spend-means)). Since v0.52.0 a
  cost budget isn't enforced on them. The
  [accrual ledger](/guides/cost/budgets#the-accrual-ledger) books every month
  of storage of each upload, until it is deleted, and the budget is enforced
  on that.
- **Windows.** A cost budget counts the spend in its
  [window](/guides/cost/budgets#budget-windows): a calendar month (UTC),
  unless `budget set --period` makes it quarterly, yearly, fixed dates (a
  grant's) or lifetime. A budget set before v0.52.0 is lifetime.
- **The gate.** Before an upload, the [gate](/guides/cost/budgets#the-budget-gate)
  adds up what the ledger accrued in the window, the data stored now kept to
  the window's end, and the upload, and refuses when that is over the limit.
  `budget status` gives the first of those on its `Window:` line. Its cost
  section, and the alerts, are still the cumulative records
  ([#1478](https://github.com/scttfrdmn/cargoship/issues/1478)).
- **Deleting** closes the data's ledger entries, so it stops accruing. Data
  deleted before its class's minimum storage duration (30 days for the IA
  classes, 90 for GLACIER_IR and GLACIER, 180 for DEEP_ARCHIVE) is charged the
  rest of it, so a deletion can raise the window's total
  ([Deleting data closes its entries](/guides/cost/budgets#deleting-data-closes-its-entries)).
  The records on this page never go down.
- **Reconcile regularly**, monthly say. The ledger knows only what cargoship
  did. `cargoship budget reconcile` is a dry run that lists what it would
  change, with a code for each; `--apply` writes it, so data deleted or moved
  to another class outside cargoship is counted
  ([Reconciling the ledger with S3](/guides/cost/budgets#reconciling-the-ledger-with-s3)).
  A wrong entry is changed by hand with `budget entry close` or
  `budget entry reattribute`
  ([Changing an accrual entry by hand](/guides/cost/budgets#changing-an-accrual-entry-by-hand)).
- **The volume quota** has no window and never resets: it counts everything
  recorded for the project, and deleting doesn't lower it.

The "report span" of `cost report` below is a different thing: local calendar
days, not a budget's UTC window.
:::

## List projects and their spend

```bash
cargoship cost projects
```

Lists every project that has cost records, with total cost per project, and the
total across them. Each cost is net; with contract pricing, or any recorded
savings, the list price and the savings follow it:

```
    1. genomics-2026
       Total Cost: $8.0000 net (list $10.0000, savings $2.0000)
```

Add `--json` for scripting: `projects_list_net` maps each project to its
`list_cost`, `net_cost` and `savings`, and `total_list_net` is their sum. To
drill into a single project:

```bash
cargoship cost project genomics-2026
```

This shows the project's net total, its list cost and its savings, the
discounts that applied, and the breakdown by region and storage class (each with
its list and savings), files processed, data volume and a timeline. In `--json`,
`total_cost_list_net`, `by_region_list_net` and `by_storage_class_list_net` hold
the list and net figures beside `total_cost`, `by_region` and
`by_storage_class`, which are net. (The `Effective Cost` line of earlier
releases took the savings off the total a second time, and is gone.)

## Generate a cost report

```bash
cargoship cost report --period month
```

Produces a detailed report for a report span (`today`, `week`, `month`,
`last_month`) with totals, breakdowns by service/region/storage class, trends,
and optimization recommendations. Costs are net; `total_cost_list_net` and the
`by_*_list_net` breakdowns give each at list and net, with the savings, and
`discounts_applied` names the discounts.

A report span is whole calendar days in your local time zone, from midnight to
midnight, unlike a budget's [window](/guides/cost/budgets#budget-windows),
which is UTC. That includes `yesterday` and a custom `YYYY-MM-DD_to_YYYY-MM-DD`
range (both dates included). A day that a daylight-saving change makes 23 or
25 hours long is still one day. The daily breakdown groups spend by those local
dates, even for records a fleet agent wrote in UTC.

Save it to a file or emit JSON:

```bash
cargoship cost report --period month --output report.json --json
```

::: details Grant compliance reports (NSF / NIH)
`cost report` can also generate a data-management summary for one project,
formatted for NSF or NIH grant reporting. Check it against your agency's actual
requirements before you submit it:

```bash
# NSF compliance report (JSON)
cargoship cost report --budget my-project-id --grant NSF-2024-12345 --format compliance

# NIH compliance report as human-readable text
cargoship cost report --budget my-project-id --grant R01-GM123456 \
  --format compliance --agency NIH --text
```

The report includes data provenance, reproducibility info, and the data
management plan. Use `--agency NSF` (default) or `--agency NIH`; any other
agency, or a `--format` other than `compliance`, is a usage error (exit 2).
:::

## Forecast future spend

::: warning Experimental
Forecasting is experimental. It fits a simple statistical model to the cost
estimates CargoShip has recorded, so it is only as good as that history, and the
models haven't been validated against real spending. Use it for a rough
trajectory, not for planning a budget.
:::

CargoShip fits your recorded spending history to a model and projects forward at
7, 14, 30, 60, and 90 days, with confidence intervals and model-accuracy metrics
(R², MAE, RMSE).

The history is indexed by calendar day: every day from your first recorded
upload through yesterday counts, a day with no upload at $0, and today counts
once it has an upload. A project that spent $10 on three days a month apart is
spending about $0.50 a day, not $10. The history goes back 90 calendar days from
now, to the same time of day, so a daylight-saving change doesn't move its start
by an hour.

The confidence intervals are approximate. The `linear` model's 95% interval is
the textbook least-squares prediction interval, which widens with the distance
from the middle of your history. That interval assumes the day-to-day errors
around the fitted line are independent. The model fits your *cumulative*
spend, though, and the residuals of a cumulative series aren't independent:
each day's total carries every earlier day's, so neighbouring errors move
together, and the interval likely understates the real spread. With a short
history it is also a little narrow, because it uses the normal 1.96 rather than
a Student's t. The other models' intervals are rougher still: they come from
the in-sample error, widened with the square root of the horizon.

```bash
# Forecast across all projects
cargoship cost forecast

# Forecast one project with a specific model
cargoship cost forecast genomics-2026 --model ensemble --days 60
```

Four models are available via `--model`:

| Model | Best for |
|-------|----------|
| `linear` (default) | Stable or steadily-trending spend |
| `exponential` | Accelerating / seasonal growth |
| `moving_average` | Smoothing out volatile day-to-day spend |
| `ensemble` | Combines all three |

::: tip Trust the fit, not just the number
Check the reported R² before acting on a forecast. Above 0.8 is a good fit,
above 0.9 is excellent. A low R² usually means you don't have enough history yet
(aim for at least 7 days) or a large one-off upload skewed the trend.
:::

## Analyze burn rate

Burn rate is how fast you're spending. `cost burnrate` reports current daily,
weekly, and monthly rates alongside historical stats (average, min, max,
volatility) and a trend direction with predicted future rates. Like the
forecasts, it counts every calendar day since the first upload in the span,
so idle days bring the average down. The span is `--days` calendar days back
from now, to the same time of day, across a daylight-saving change too.

```bash
cargoship cost burnrate --days 90
cargoship cost burnrate genomics-2026 --days 60
```

With a single day of history there is no trend to fit: the direction is
`insufficient_data`, the acceleration and strength are `0`, and the predicted
rates are that day's rate. The forecast models, and `cost exhaustion`, need at
least two days. With exactly two, a `linear` forecast has no confidence
interval (`null` in `--json`), since two points fit the line exactly.

## Predict budget exhaustion

Given a budget and current spend, predict the date it runs out:

```bash
cargoship cost exhaustion --budget 1000 --spent 450
cargoship cost exhaustion genomics-2026 --budget 500
```

Without `--spent`, the spend is the cost records' total: the project's, or this
month's when no project is named. `--spent 0` is a spend of 0, for a what-if or
a project that has spent nothing; before v0.56.0 it was taken for no `--spent`
([#2958](https://github.com/scttfrdmn/cargoship/issues/2958)).

Returns the exhaustion date, the days remaining, and the probability that the
budget has run out by that date. It uses a 90-day `linear` forecast. The date is
the first day the forecast spend reaches the budget, so on that date the
probability is at least 50%: near 50% when the forecast's spread is wide
against a day's spend, and higher the further the forecast passes the budget
that day, measured against that spread. When the forecast stays within the
budget for all 90 days, the probability is the chance it runs out within them
anyway.

The probability is only as good as the forecast. It treats the forecast error as
normal, with the spread of the forecast's 95% interval, so it inherits the
[experimental](#forecast-future-spend) model's assumptions. That interval is
approximate, and likely too narrow, so read a probability near 0% or 100% as
"likely" or "unlikely", not as a certainty. With exactly two days of history
there is no interval: it reads 50% on the exhaustion date, and 0% when the
forecast outlasts the 90 days.

The exhaustion date is that many calendar days from today, so a daylight-saving
change in between doesn't move it a day.

Budget projection alerts don't use this forecast: they use the simpler
projected spend `budget status` reports. To *enforce* a limit rather than just
predict it, set a budget (see below).

## From reporting to enforcement

Reporting tells you what happened; **budgets** stop overspending before it does.
The two share a data model — `cargoship cost budget …` and `cargoship budget …`
are the same subcommand tree. Once you understand your spend here, cap it in
[Budgets & volume quotas](/guides/cost/budgets) and get notified via
[Alerts & notifications](/guides/cost/alerts).

## Best practices

::: tip
- **Tag `--project` from day one** — retroactive attribution isn't possible.
- **Review `cost projects` weekly** to catch a runaway project early.
- **Treat forecasts as rough**: they're experimental; check R² before relying on one.
- **Watch the burn-rate trend, not just today's number** — acceleration is the
  early warning.
- **Pipe `--json` into your monitoring** to chart spend over time.
- **Turn insight into limits**: once a project's steady-state cost is clear, set a
  budget so surprises get blocked, not just reported.
:::

## See also

- [Estimating costs](/guides/cost/estimate) — model cost before uploading.
- [Budgets & volume quotas](/guides/cost/budgets) — enforce spending and volume limits.
- [Alerts & notifications](/guides/cost/alerts) — get notified on thresholds.
- Reference: [Cost, budget & alerts commands](/reference/commands/cost).
