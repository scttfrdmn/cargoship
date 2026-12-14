# Exit codes

Every `cargoship` command exits with one of these codes. They are the contract
for scripts and CI, and are covered by tests so they don't drift.

| Code | Meaning | When |
|------|---------|------|
| `0` | Success | The command completed. |
| `1` | Runtime error | The command was invoked correctly but failed — network error, missing S3 object, verification mismatch, permission denied. |
| `2` | Usage error | The invocation itself was wrong — unknown command or flag, missing required flag, bad flag value, wrong number of arguments — or the [config file](/guides/config/files) exists but can't be read or parsed. |
| `75` | Pending | A restore requested a Glacier/Deep Archive retrieval that hasn't finished, so nothing is restored yet. Only `restore`, `browse`, `restore jobs download` and `restore jobs check`. |
| `130` / `143` | Interrupted | `upload` was stopped by `SIGINT` (Ctrl-C) or `SIGTERM`. It saved its resume state first; run the same command with `--resume` to continue (since v0.47.0). `create upload` does the same since v0.52.0; a run of several directories names the one to resume, or, stopped between two, the ones it completed and didn't start. `balance --execute` stopped before its updated manifest was stored (since v0.52.0): it deleted the new chunks it wrote, and the manifest is as it was, unless S3 may still store the write, when the chunks are kept and named. |

The distinction between `1` and `2` is the useful part: `2` means fix your
command line, `1` means the command line was fine and something else went wrong.
Retrying is only ever sensible for `1`.

A mistyped subcommand is an unknown command at any level, so `ghostship scutle
box1` and `cost projcts` exit `2` and suggest the subcommand meant. Before
v0.51.0, only a mistyped top-level command did. Under a group such as `cost`,
`fleet`, `ghostship` or `restore jobs`, it printed the group's help and exited
`0`, having done nothing.

## In scripts

```bash
cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 --deep
case $? in
  0) echo "verified" ;;
  1) echo "verification failed or could not run — investigate, maybe retry" ; exit 1 ;;
  2) echo "bad invocation — this is a bug in the script" ; exit 2 ;;
esac
```

Because `2` signals a malformed command rather than a transient failure, a retry
loop should treat it as fatal. Pass `--resume`, so a retry continues an
interrupted upload: without it, each attempt in a script starts a new upload
under a new ID.

Since v0.53.0 an exit `1` can also mean the upload completed **without some
files**: they vanished, were replaced or changed while it read them (see
[Notes](#notes)). It stored its manifest, so there is nothing to resume, and a
retry would be a new upload of the whole tree under a new ID. With `--json`,
such a run's result has `skipped_files` and the upload's `upload_id`, so the
loop stops on it rather than retrying:

```bash
for attempt in 1 2 3; do
  out=$(cargoship upload ./data s3://my-bucket/archives/ --resume --json)
  status=$?
  [ "$status" -eq 0 ] && break
  [ "$status" -eq 2 ] && { echo "not retryable"; exit 2; }
  if [ "$status" -eq 1 ] && jq -e '.skipped_files' <<<"$out" >/dev/null; then
    echo "stored without: $(jq -r '[.skipped_files[].path] | join(", ")' <<<"$out")" >&2
    break
  fi
  sleep $((attempt * 5))
done
```

A `1` from a refusal, such as a restore into a directory that already holds the
files, or a `sync` whose previous manifest can't be read, fails the same way on
every retry. Read the message before retrying; the
[recovery runbook](/reference/recovery) covers each one.

## Pending restores (`75`)

Without `--wait`, a restore whose chunks are still archived requests their
retrieval, saves a restore job and exits `75` (`EX_TEMPFAIL` in `sysexits.h`,
"try again later"). Nothing was written. Finish it once the retrieval is done:

```bash
cargoship restore s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./out --all --json > status.json
case $? in
  0)  echo "restored" ;;
  75) echo "retrieval requested, job $(jq -r .job_id status.json)" ;;  # later: restore jobs download <id>
  *)  echo "restore failed" ; exit 1 ;;
esac
```

`restore jobs download` on a job that is still pending also exits `75`, and so,
since v0.51.0, does `restore jobs check` while any job it checked still waits; a
check that fails exits `1`, and since v0.52.0 so does one that doesn't request
an expired retrieval again because the job's download would be refused. Give
the check of that job the flag the refusal names, such as `--overwrite`, and it
records the flag with the job and requests the retrieval again. A refusal no
flag lifts, two files at one path or a selection that names no file, also marks
the job failed, unless the collision rests on a probe of the destination that
failed. A `restore jobs download` refused for such a collision exits `1` and
leaves the job ready, to download again once the destination can be written,
or to another destination with `--output`. If the
job can't be saved, the restore exits `1` instead: nothing records it, so run the
restore again later. See
[Deferred restore jobs](/guides/restoring#deferred-restore-jobs).

## Notes

- **`verify` failing a check exits `1`**, not `2` — the command ran and did its
  job; the answer was "this archive does not match". See
  [Verifying uploads](/guides/verifying).
- Commands that print their own diagnostics (again, `verify`) report failure
  through the exit code without an extra error line. The code is still `1`.
- **The error line and log lines go to stderr** (since v0.47.0), so
  `2>/dev/null` hides them. With `--json` (or `--format json`), stdout is the
  JSON document alone: progress and notices go to stderr too. Without it, a
  command's own progress lines and most of its `⚠️` notices still print to
  stdout, beside its results.
- **Partial failures exit `1`** (since v0.46.0): `delete` and `scuttle` when S3
  refused any key, `fleet monitor --once` when a writer is stale or an alert
  fails, `migrate` when it kept the original instead of deleting it, and
  `config --edit` when the edited file is invalid.
- **An upload that left files out exits `1`** (since v0.53.0): `upload`,
  `sync`, `create upload`, `migrate`, `cargoship resume` and `ghostship run
  --once`, when files vanished, were replaced or changed while the run read
  them. The run stored and recorded every other file and wrote its manifest;
  it names the files on stderr, and `--json` prints the result with
  `skipped_files`, `error` and `exit_code`. Run it again to store them. A run
  that left out more than half of its files writes no manifest
  ([#1766](https://github.com/scttfrdmn/cargoship/issues/1766);
  [what is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload)).
- **`fleet monitor --once` also exits `1` for an unhealthy writer or an empty
  fleet** (since v0.51.0): a writer that checks in but reports a refused config,
  a source with no recent successful backup, no sources, or a clock ahead of
  S3's; or a pass that finds no writers at all (`no writers found`), unless
  `--allow-empty` is passed. `fleet status` exits `1` only for a heartbeat it
  can't read: an unhealthy writer shows `HEALTHY NO` and leaves the exit code
  `0`.
- **A declined prompt exits `1`** (since v0.51.0): `delete`, `scuttle`,
  `dataset prune` and `upload --auto-tier` did nothing, and say so. So does a
  `delete --dry-run` that reports the delete would be refused. The first three,
  and the dry run, used to exit `0`.
- **A flag that doesn't apply is a usage error** (since v0.51.0), rather than
  being ignored: for example `upload --tier-max` without `--auto-tier`,
  `upload --fail-on` without `--check-access`, `cost report --period` with
  `--format compliance`, and a `--context` that isn't a context.
- **`fleet lock-status` exits `1` on any `CRITICAL` finding** (since v0.47.0),
  such as a fleet bucket without versioning or Object Lock, so a cron or CI
  check fails on it. `OK`, `WARN` and `UNKNOWN` (a check that couldn't
  complete, e.g. access denied) exit `0`. `--fail-on unknown` also fails on
  `UNKNOWN`, and `--fail-on warn` on anything that isn't `OK`. The report is
  printed, or written to stdout with `--json`, whatever the exit code.
- Interrupting with `Ctrl-C` follows the shell's usual signal convention
  (`130` for `SIGINT`, `143` for `SIGTERM`). `upload` catches both, saves its
  resume state and then exits with that code, as `create upload` and
  `cargoship resume` do since v0.52.0; `balance --execute` catches both too
  since v0.52.0, and exits `0` when the signal lands once its updated
  manifest is stored, which it says. Other commands are simply ended by the
  signal. A second signal, or systemd's `SIGKILL` after its stop timeout,
  ends the command at once. On Windows, Ctrl-C and Ctrl-Break are `SIGINT`,
  and closing the console is `SIGTERM`, with about 5 seconds to save; a
  logoff or shutdown usually ends the process without a signal, unless it
  runs as a service.

::: warning Changed in v0.51.0
Several mistakes in the command line exited `1`, and some only after an AWS
call, a scan or a report
([#1463](https://github.com/scttfrdmn/cargoship/issues/1463)). They now exit
`2` before anything runs. Among them: flags that can't be combined, such as
`--overwrite` with `--skip-existing`; a `--storage-class` S3 doesn't have, on
`upload`, `sync`, `create upload` and `migrate`; an unknown `--format`,
`--transporter`, `--tracing-exporter`, `--provider`, `--period`, alert channel
or context; a malformed S3 URL; and an out-of-range budget limit.
:::

::: warning Changed in v0.47.0
The error line (`error executing command, quitting …`) and every log line used
to go to stdout, ahead of any `--json` output and past `2>/dev/null`
([#894](https://github.com/scttfrdmn/cargoship/issues/894)). They now go to
stderr. A script that read the error from stdout should read stderr.
:::

::: warning Changed in v0.47.0
`fleet lock-status` used to exit `0` even when it reported `CRITICAL`
([#1308](https://github.com/scttfrdmn/cargoship/issues/1308)), so a job that
checked the exit code never saw an unprotected bucket. It now exits `1`. A
script that ran it only for the report, and needs it to succeed, should accept
`1` or check the `--json` report instead.
:::

::: warning Changed in v0.44.0
`restore` and `browse` used to exit `0` when the chunks were still in Glacier and
nothing was restored ([#979](https://github.com/scttfrdmn/cargoship/issues/979)).
They now exit `75`.
:::

::: warning Changed in v0.23.0
Earlier versions exited **`3`** for every failure — runtime errors and malformed
invocations alike. `3` was never documented, and a caller could not tell the two
apart. If a script checks for `3`, update it to check `1` and `2` (see
[#401](https://github.com/scttfrdmn/cargoship/issues/401)).
:::

## See also

- [Verifying uploads](/guides/verifying) — the exit code as a CI gate.
- [Troubleshooting](/reference/troubleshooting) — diagnosing a `1`.
- [Global flags](/reference/commands/global-flags).
