# Principal investigator

**You are:** a PI running several grants at once. You don't touch individual
uploads — your lab manager does that. You need **budget visibility**, **early
warning before an overrun**, and **sponsor-ready reports** at renewal time, with
minimal time spent per week.

This tutorial shows the PI-facing slice of CargoShip: portfolio-level cost views,
forecasting, and compliance reporting. The day-to-day setup lives in the
[Lab data manager](/tutorials/lab-manager) tutorial.

## The prerequisites: project tags, one store, your prices

Everything below depends on three things your lab manager sets up (the
[lab-manager tutorial](/tutorials/lab-manager) covers each):

- **Uploads tagged** with a stable `--project` ID per grant.
- **One shared budget store.** Every machine that uploads, and yours, sets
  `cost_control.budget_store_location: s3://BUCKET/PREFIX` in its config file (or
  `CARGOSHIP_BUDGET_STORE`). Otherwise each machine keeps its own spend, and your
  `cost projects` sees only your own uploads.
- **Your contract pricing,** if your institution has an EDP, a PPA or the GDEW
  egress waiver, under `cost_control.pricing` on every machine. Without it every
  figure is the list price, which overstates what you pay. Ask your cloud office
  for the terms; see
  [research institutions](/guides/cost/pricing#research-institutions-edp-ppa-gdew).

If all three are in place, you can just read the numbers out.

## Step 1 — See the whole portfolio

Roll spend up across every project, then drill into any one grant:

```bash
cargoship cost projects              # every grant's spend, side by side
cargoship cost project nih-r01       # one grant in detail
cargoship cost report --period month # this month across the portfolio
```

Periods accept `today`, `week`, `month`, `last_month`. See
[Cost management & reporting](/guides/cost/management).

::: warning What "spend" means here
CargoShip's cost figures are **estimates**, at AWS list prices, or net of your
[contract pricing](/guides/cost/pricing#contract-pricing) when
`cost_control.pricing` is set; budgets are enforced on the net figure. CargoShip
records them when an upload, sync or fleet cycle finishes. They are not your AWS
bill: they don't include retrieval, egress, KMS requests, or anything done outside
CargoShip. They are also kept per machine, in the local budget store, unless every
machine sets `cost_control.budget_store_location: s3://BUCKET/PREFIX` in its config
file (or `CARGOSHIP_BUDGET_STORE`) to one shared store; see
[the prerequisites](#the-prerequisites-project-tags-one-store-your-prices).
Reconcile with AWS Cost Explorer for sponsor reporting;
[reconciling with your AWS bill](/guides/cost/pricing#reconciling-with-your-aws-bill)
says what to allow for.
:::


## Step 2 — Forecast before the money's gone

The point of forecasting is to catch a grant trending over budget while there's
still time to defer or rebalance uploads:

```bash
# Where is NSF headed this period?
cargoship cost forecast nsf-grant --model ensemble --days 90

# How fast is it burning?
cargoship cost burnrate nsf-grant

# When does the budget run out at the current rate?
cargoship cost exhaustion nsf-grant --budget 90000
```

Four forecasting models are available — `linear`, `exponential`,
`moving_average`, and `ensemble`. `ensemble` blends them and is the safe default
for a portfolio view. Treat forecasts as **experimental**: they are simple
projections of the recorded spend history, not validated predictions, and they are
only as good as that history.

::: tip The PI workflow
Skim `cargoship cost projects` weekly. Only drill into `forecast` / `exhaustion`
for a grant your lab manager flags. That's the whole time commitment — the
detailed management stays delegated.
:::

## Step 3 — Keep budgets enforced, not just observed

Forecasting tells you where things are heading; a budget with an alert threshold
makes the system tell *you*. Your lab manager sets these per grant:

```bash
cargoship budget set nsf-grant --cost 90000 --volume 20000 --cost-alert 0.8 \
  --period fixed --start 2026-09-01 --end 2029-08-31
cargoship budget status nsf-grant
```

`--period fixed` with the award's first and last days (UTC, both counted) makes
the $90k a cap on the whole award. A new budget counts its cost per calendar
month (UTC) unless you pass `--period`, so without it the same command would
allow $90k a month; use `--period yearly` for an annual allocation. The volume
quota has no window: it always counts everything recorded for the project.

::: info Budgets and the ledger in five minutes
- **Two figures.** `cost projects`, the forecasts and the reports use each
  upload's estimate, recorded once: one month's storage, plus its requests.
  Since v0.52.0 the cost cap is enforced on the
  [accrual ledger](/guides/cost/budgets#the-accrual-ledger) instead, which
  books every month of storage until the data is deleted. For data kept for
  years the two differ a lot.
- **The gate** refuses an upload when the window's total would pass the cap:
  what the ledger accrued in the window, the data stored now kept to the
  window's end, and the upload
  ([The budget gate](/guides/cost/budgets#the-budget-gate)).
  `budget status` gives the accrued part on its `Window:` line. Its cost
  section, and the 80% alert, are still the cumulative records
  ([#1478](https://github.com/scttfrdmn/cargoship/issues/1478)), so an alert
  is no early warning of a refusal.
- **Deleting** closes the data's ledger entries. Deleting data before its
  storage class's minimum storage duration charges the rest of it, so it can
  raise the window's total.
- **Reconcile monthly.** The ledger knows only what cargoship did. Your lab
  manager runs `cargoship budget reconcile` (a dry run), then `--apply`, so
  data deleted or moved to another class outside cargoship is counted
  ([Reconciling the ledger with S3](/guides/cost/budgets#reconciling-the-ledger-with-s3)).

[Cost management & reporting](/guides/cost/management) has the same box for
the whole team.
:::

At 80% of the cost ceiling, alerts fire. Wire them to email or Slack so a
threshold breach reaches you without anyone checking a dashboard — see
[Alerts & notifications](/guides/cost/alerts) and
[Budgets & volume quotas](/guides/cost/budgets).

## Step 4 — Sponsor-ready reports at renewal

When a grant comes up for renewal, sponsors want a defensible accounting of cloud
spend tied to the award. Generate a compliance report:

```bash
cargoship cost report \
  --budget nsf-grant \
  --grant NSF-DBI-2024-12345 \
  --agency NSF \
  --format compliance \
  --text \
  --output nsf-dbi-renewal-2026.txt
```

- `--budget` names the project the report covers; a compliance report needs it.
- `--grant` stamps the award/grant number onto the report.
- `--agency` selects the funding-agency format (`NSF` or `NIH`).
- `--format compliance` switches on compliance mode; add `--text` for a
  human-readable file (omit it for JSON you can feed to another tool).

This turns what used to be days of parsing AWS bills into one command whose
output you can attach to the renewal. See
[Cost management & reporting](/guides/cost/management).

## Step 5 — Rebalancing across grants

There's no automatic cross-grant transfer command — budgets are per project by
design, so reallocation is a decision you make, not a button. The tooling that
supports that decision is what you've already seen:

1. `cargoship cost projects` shows which grants are under- and over-spending.
2. `cargoship cost forecast <id>` confirms the trend is real, not a one-off spike.
3. Adjust the ceilings with `cargoship budget set` on the affected projects.
   Only the flags you pass change, so `--cost` alone raises the cost budget and
   keeps the volume quota and alert thresholds.

## Recap

- Your visibility rests on consistent `--project` tags (lab manager's job).
- `cost projects` weekly; `forecast` / `burnrate` / `exhaustion` for flagged grants.
- Budgets over the grant's dates (`--period fixed`) with `--cost-alert`, plus
  [alerts](/guides/cost/alerts), push warnings to you.
- The cap is enforced on the accrual ledger's window: `budget status` shows
  what it accrued on its `Window:` line, the alerts and the `cost` views
  don't. The ledger is reconciled monthly.
- `cost report --grant --agency --format compliance` produces renewal-ready output.
- Reallocation is a manual `budget set` decision, informed by the cost views.

## Next steps

- [Cost management & reporting](/guides/cost/management) · [Budgets & quotas](/guides/cost/budgets) · [Alerts](/guides/cost/alerts).
- [Lab data manager](/tutorials/lab-manager) — the day-to-day setup behind these numbers.
- [`cost` reference](/reference/commands/cost).
