# Global flags

These persistent flags are accepted by **every** `cargoship` command. The root
command entry below lists them under "Options."

::: warning `--profile` is not an AWS profile
The global `--profile` is a switch that writes CPU and memory profiles of the run.
To pick an AWS profile, set `AWS_PROFILE` (or `aws.profile` in the
[config file](/reference/configuration)). A few commands (`access-check`,
`analyze`, `balance`, `dashboard`, `fleet status`, `fleet monitor`,
`fleet lock-status`, `ghostship init` and `ghostship scuttle`) have their own
`--profile <name>` string flag, which does name an AWS profile.
:::

::: tip Generated reference
Generated from the CLI and kept in sync by a drift check.
:::

<!-- @include: ../../gen/cli/cargoship.md -->
