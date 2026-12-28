# Global flags

These persistent flags are accepted by **every** `cargoship` command. The root
command entry below lists them under "Options."

::: warning CPU profiling is `--cpu-profile`, not `--profile`
The global `--cpu-profile` is a switch that writes a CPU profile of the run to a
file in the temp directory, and logs its path. Before v0.56.0 that was the
global `--profile`. In v0.56.0 it still works, hidden from the help, and warns
on stderr that it is deprecated and to use `--cpu-profile`. It is to be removed
in the release after ([#2722](https://github.com/scttfrdmn/cargoship/issues/2722)).

To pick an AWS profile, set `AWS_PROFILE` (or `aws.profile` in the
[config file](/reference/configuration)). A few commands (`access-check`,
`analyze`, `balance`, `dashboard`, `fleet status`, `fleet monitor`,
`fleet lock-status`, `ghostship init` and `ghostship scuttle`) have their own
`--profile <name>` string flag, which does name an AWS profile. On those, the
global `--profile` isn't there to use: `cargoship --profile balance s3://b/p`
takes `s3://b/p` as the AWS profile, and fails, exit `2`, for the missing URL.
:::

::: tip Generated reference
Generated from the CLI and kept in sync by a drift check.
:::

<!-- @include: ../../gen/cli/cargoship.md -->
