# Lab data manager

**You are:** the person who keeps a multi-project lab's data organized and its
cloud spend attributable. Several grants, many students, one recurring headache
— *who uploaded what, to which budget, and why is storage creeping up?*

This tutorial sets up project-tagged uploads, per-project budgets with alert
thresholds, deduplication for the redundant reference files students keep
re-uploading, and monthly reporting.

## The model: one project ID per grant

CargoShip attributes cost by **project**. Give each grant a stable project ID and
have everyone pass it on every upload — that single convention is what makes
budgets, reports, and forecasts work.

::: warning What "spend" means here
CargoShip's cost figures are **estimates**, at AWS list prices, or net of your
[contract pricing](/guides/cost/pricing#contract-pricing) when
`cost_control.pricing` is set; budgets are enforced on the net figure. CargoShip
records them when an upload, sync or fleet cycle finishes. They are not your AWS
bill: they don't include retrieval, egress, KMS requests, or anything done outside
CargoShip. They are also kept per machine, in the local budget store, unless every
machine names one shared store (see [below](#one-budget-store-your-prices)).
Reconcile with AWS Cost Explorer for sponsor reporting;
[reconciling with your AWS bill](/guides/cost/pricing#reconciling-with-your-aws-bill)
says what to allow for.
:::

| Grant | Project ID | Bucket |
|-------|-----------|--------|
| NIH R01 | `nih-r01` | `chen-lab-nih-r01` |
| NSF | `nsf-grant` | `chen-lab-nsf` |
| Industry | `industry` | `chen-lab-industry` |

## One budget store, your prices

Budgets and recorded spend live in a **budget store**, by default a file on each
machine. For the lab's budgets to count everyone's uploads, every machine that
uploads, and the one you run `budget` and `cost` on, must use the same store. Set
it in each machine's `~/.cargoship.yaml`, on a prefix they can all read and write:

```yaml
format_floor: v0.58
cost_control:
  budget_store_location: s3://chen-lab-admin/budgets
```

or export `CARGOSHIP_BUDGET_STORE=s3://chen-lab-admin/budgets` in each machine's
environment. That is the store `upload`, `sync`, `ghostship run` and the other
budget-checked commands enforce from. `budget --store` names a store for that one
command only, so it isn't enough on its own: a budget set there is enforced only
where the config or the environment names the same store. Upgrade the machines
that share a store together; see
[where budgets are stored](/guides/cost/budgets#where-budgets-are-stored).

If your institution has an Enterprise Discount Program (EDP), a Private Pricing
Addendum (PPA) or the Global Data Egress Waiver (GDEW), ask your cloud office for
the terms and add them under `cost_control.pricing` on every machine, so budgets
count what the lab actually pays:

```yaml
format_floor: v0.58
cost_control:
  budget_store_location: s3://chen-lab-admin/budgets
  pricing:
    discounts:
      - name: EDP
        percent: 8          # your institution's figure
```

Leave `pricing` out and every figure is the list price, which budgets
conservatively. See
[research institutions](/guides/cost/pricing#research-institutions-edp-ppa-gdew).

## Step 1 — Set a budget per project

```bash
cargoship budget set nih-r01 --cost 2000 --volume 500 --period fixed --start 2026-04-01 --end 2027-03-31
cargoship budget set nsf-grant --cost 1200 --volume 300 --period fixed --start 2026-09-01 --end 2029-08-31
cargoship budget set industry --cost 800 --volume 200 --period yearly
```

Each grant's budget covers its own dates (`--period fixed`, both days counted,
UTC), and the industry contract an annual allocation (`--period yearly`, the
calendar year). A new budget counts its cost per calendar month (UTC) unless you
pass `--period`, so leave it out only for a monthly cap. `--cost` is a USD
ceiling on that window's cost, `--volume` a GB ceiling on everything recorded
for the project, which has no window — a budget can enforce either or both. Alert thresholds default to 80% (cost) and 75% (volume); tune with
`--cost-alert` / `--volume-alert`. See [Budgets & volume quotas](/guides/cost/budgets).

Check any project at any time:

```bash
cargoship budget status nih-r01
cargoship budget list
```

## Step 2 — A house style for uploads

Publish one command shape for the lab. Every upload carries the project ID
(`--project`) plus free-form `--tag`s for the uploader and experiment, so cost
rolls up by grant *and* slices by person:

```bash
cargoship upload ./rnaseq-liver \
  s3://chen-lab-nih-r01/james-kim/liver-rnaseq-2026-05/ \
  --project nih-r01 \
  --tag user=james-kim --tag assay=rnaseq --tag tissue=liver
```

`--tag key=value` is repeatable. The tags label the cost record that `--project`
writes for the upload, so they show up in cost reporting later without any
spreadsheet. They aren't stored in the manifest or on the objects, so `--tag`
without `--project` does nothing, and the upload warns that it was ignored.

::: tip Train the lab on two rules
1. **Always pass `--project <grant>`** — it's what makes spend attributable.
2. **Always `--tag user=<you>`** — it's what makes per-person breakdowns possible.
:::

## Step 3 — Estimate large uploads first

Before a student pushes a 400 GB screening set against a tight budget, have them
preview it:

```bash
cargoship estimate ./drug-screen-q2 --show-comparison
```

Then check headroom with `cargoship budget status industry` before running the
upload. See [Estimating costs](/guides/cost/estimate).

## Step 4 — Stop paying for duplicate reference files

The classic lab money leak: five students each upload their own copy of a 32 GB
reference genome. CargoShip can hash files during upload and store identical
content once:

```bash
cargoship upload ./project-with-shared-refs \
  s3://chen-lab-nih-r01/shared/ \
  --project nih-r01 \
  --enable-dedup
```

`--enable-dedup` adds a hashing pass and skips storing identical files more than
once **within that one upload**; it doesn't look at earlier uploads, so five
students' separate uploads still store five copies. What it saves depends on how
much of the tree is duplicated. Better still, keep genuinely
shared references (genomes, annotations, compound libraries) in **one** prefix
everyone reads from, instead of copying them into each project. See
[Deduplication](/guides/uploading#deduplication).

To audit what already exists in a bucket and find waste, analyze current spend:

```bash
cargoship analyze s3://chen-lab-nih-r01/
```

See [Analyzing existing S3 spend](/guides/cost/analyze).

## Step 5 — Monthly reporting for grant accounting

At month-end, produce a per-project cost report:

```bash
cargoship cost report --period last_month
cargoship cost projects            # spend rolled up by project
cargoship cost project nih-r01     # one project's detail
```

For sponsor-facing compliance output tied to a grant/award number:

```bash
cargoship cost report --budget nih-r01 --grant R01-GM123456 --agency NIH \
  --format compliance --text --output nih-r01-2026-05.txt
```

See [Cost management & reporting](/guides/cost/management).

## Step 6 — See spend before it becomes a surprise

Rather than discovering an overrun at month-end, watch the trajectory:

```bash
cargoship cost forecast nsf-grant --model ensemble
cargoship cost burnrate nsf-grant
cargoship cost exhaustion nsf-grant --budget 1200
```

`forecast` projects spend forward, `burnrate` shows the daily rate, and
`exhaustion` estimates when a budget runs out at the current pace — the early
warning that lets you rebalance uploads across the month. The forecasts are
experimental projections of the recorded history; use them as a rough guide.

## Recap

- One stable **project ID per grant**; everyone passes `--project` and `--tag user=`.
- One shared budget store (`cost_control.budget_store_location`) on every machine,
  and your contract pricing under `cost_control.pricing` if you have one.
- Set `budget set <id> --cost --volume --period` with alert thresholds: a
  grant's dates (`--period fixed --start --end`), not the monthly default.
- `estimate` big uploads and check `budget status` before running them.
- `--enable-dedup` plus a single shared-reference prefix kills duplicate-file waste.
- `cost report` / `cost projects` for accounting; `forecast` / `burnrate` /
  `exhaustion` to steer before overruns.

## Next steps

- [How CargoShip prices](/guides/cost/pricing) · [Budgets & volume quotas](/guides/cost/budgets) · [Cost management](/guides/cost/management) · [Analyzing spend](/guides/cost/analyze).
- [Alerts & notifications](/guides/cost/alerts) — email/Slack on threshold breach.
- Overseeing budgets at the grant-portfolio level? See [Principal investigator](/tutorials/principal-investigator).
- [`cost` reference](/reference/commands/cost).
