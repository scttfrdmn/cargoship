# Cost, budget & alerts commands

Estimate spend, analyze existing buckets, track project costs, set budgets, and
configure alerts. Guides: [Estimating costs](/guides/cost/estimate),
[Cost management](/guides/cost/management), [Budgets](/guides/cost/budgets),
[Alerts](/guides/cost/alerts), [Lifecycle](/guides/cost/lifecycle).

::: tip Generated reference
Flag tables below are generated from the CLI and kept in sync by a drift check.
`cargoship budget …` and `cargoship cost budget …` are the same subcommand tree
exposed in two places.
:::

::: info Two kinds of spend
The `cost` commands report each upload's recorded estimate: one month's
storage and its requests, recorded once. A cost budget is enforced on the
accrual ledger instead, over the budget's window (a calendar month in UTC
unless `budget set --period` says otherwise), and `budget reconcile` keeps that
ledger in step with S3. See the "Budgets and the ledger in five minutes" box
near the top of [Cost management](/guides/cost/management), and
[The accrual ledger](/guides/cost/budgets#the-accrual-ledger).
:::

[[toc]]

<!-- @include: ../../gen/cli/cargoship_estimate.md -->

<!-- @include: ../../gen/cli/cargoship_analyze.md -->

<!-- @include: ../../gen/cli/cargoship_lifecycle.md -->

<!-- @include: ../../gen/cli/cargoship_lifecycle_tag-existing.md -->

<!-- @include: ../../gen/cli/cargoship_cost.md -->

<!-- @include: ../../gen/cli/cargoship_cost_estimate.md -->

<!-- @include: ../../gen/cli/cargoship_cost_upload.md -->

<!-- @include: ../../gen/cli/cargoship_cost_pricing.md -->

<!-- @include: ../../gen/cli/cargoship_cost_report.md -->

<!-- @include: ../../gen/cli/cargoship_cost_projects.md -->

<!-- @include: ../../gen/cli/cargoship_cost_project.md -->

<!-- @include: ../../gen/cli/cargoship_cost_forecast.md -->

<!-- @include: ../../gen/cli/cargoship_cost_burnrate.md -->

<!-- @include: ../../gen/cli/cargoship_cost_exhaustion.md -->

<!-- @include: ../../gen/cli/cargoship_cost_benchmark-compare.md -->

<!-- @include: ../../gen/cli/cargoship_cost_summary.md -->

<!-- @include: ../../gen/cli/cargoship_cost_history.md -->

<!-- @include: ../../gen/cli/cargoship_budget.md -->

<!-- @include: ../../gen/cli/cargoship_budget_status.md -->

<!-- @include: ../../gen/cli/cargoship_budget_set.md -->

<!-- @include: ../../gen/cli/cargoship_budget_list.md -->

<!-- @include: ../../gen/cli/cargoship_budget_remove.md -->

<!-- @include: ../../gen/cli/cargoship_budget_release.md -->

<!-- @include: ../../gen/cli/cargoship_budget_reconcile.md -->

<!-- @include: ../../gen/cli/cargoship_budget_entry.md -->

<!-- @include: ../../gen/cli/cargoship_budget_entry_close.md -->

<!-- @include: ../../gen/cli/cargoship_budget_entry_reattribute.md -->

<!-- @include: ../../gen/cli/cargoship_alerts.md -->

<!-- @include: ../../gen/cli/cargoship_alerts_config.md -->

<!-- @include: ../../gen/cli/cargoship_alerts_configure.md -->

<!-- @include: ../../gen/cli/cargoship_alerts_test.md -->

<!-- @include: ../../gen/cli/cargoship_alerts_enable.md -->

<!-- @include: ../../gen/cli/cargoship_alerts_disable.md -->
