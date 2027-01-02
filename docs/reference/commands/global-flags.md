# Global flags

These persistent flags are accepted by **every** `cargoship` command. The root
command entry below lists them under "Options."

::: warning CPU profiling is `--cpu-profile`, not `--profile`
The global `--cpu-profile` is a switch that writes a CPU profile of the run to a
file in the temp directory, and logs its path. Before v0.56.0 that was the
global `--profile`, which v0.56.0 and v0.57.0 kept, hidden, as a deprecated
alias ([#2722](https://github.com/scttfrdmn/cargoship/issues/2722)). Since
v0.58.0 there is no global `--profile`
([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)).

To pick an AWS profile, set `AWS_PROFILE` (or `aws.profile` in the
[config file](/reference/configuration)). A few commands (`access-check`,
`analyze`, `balance`, `dashboard`, `fleet status`, `fleet monitor`,
`fleet lock-status`, `ghostship init` and `ghostship scuttle`) have their own
`--profile <name>` string flag, which does name an AWS profile. Give it after
the command: before it, `--profile` is a flag the root doesn't have, which
takes the next word, so `cargoship --profile balance s3://b/p` is the unknown
command `s3://b/p`, exit `2`.

On every other command `--profile` is an unknown flag, exit `2`, whatever
follows it. Before v0.57.0 it was the CPU-profiling switch, and the word after
it became one of the command's arguments: `cargoship download s3://b/p --profile prod`
downloaded into `./prod` with the default credentials
([#3023](https://github.com/scttfrdmn/cargoship/issues/3023)). Write
`--cpu-profile` for CPU profiling, and set `AWS_PROFILE` for an AWS profile.
:::

::: tip Generated reference
Generated from the CLI and kept in sync by a drift check.
:::

<!-- @include: ../../gen/cli/cargoship.md -->
