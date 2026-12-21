# Exit codes

Every `cargoship` command exits with one of these codes. They are the contract
for scripts and CI, and are covered by tests so they don't drift.

| Code | Meaning | When |
|------|---------|------|
| `0` | Success | The command completed. |
| `1` | Runtime error | The command was invoked correctly but failed — network error, missing S3 object, verification mismatch, permission denied. |
| `2` | Usage error | The invocation itself was wrong — unknown command or flag, missing required flag, bad flag value, wrong number of arguments — or the [config file](/guides/config/files) exists but can't be read or parsed. |
| `75` | Pending | A restore requested a Glacier/Deep Archive retrieval that hasn't finished, so nothing is restored yet. Only `restore`, `browse`, `restore jobs download` and `restore jobs check`. |
| `130` / `143` | Interrupted | `upload` was stopped by `SIGINT` (Ctrl-C) or `SIGTERM`. It saved its resume state first; run the same command with `--resume` to continue (since v0.47.0). `create upload` does the same since v0.52.0; a run of several directories names the one to resume, or, stopped between two, the ones it completed and didn't start. `balance --execute` stopped before its updated manifest was stored (since v0.52.0): it deleted the new chunks it wrote, and the manifest is as it was, unless S3 may still store the write, when the chunks are kept and named. `cargoship resume` (since v0.52.0), `sync` and `migrate` (since v0.54.0) save their resume state too, and name the way on: `cargoship resume <upload-id>` for a resume or a sync; for a migrate, `cargoship resume` with `--keep-temp`, else a new run. |

The distinction between `1` and `2` is the useful part: `2` means fix your
command line, `1` means the command line was fine and something else went wrong.
Retrying is only ever sensible for `1`.

A mistyped subcommand is an unknown command at any level, so `ghostship scutle
box1` and `cost projcts` exit `2` and suggest the subcommand meant. Before
v0.51.0, only a mistyped top-level command did. Under a group such as `cost`,
`fleet`, `ghostship` or `restore jobs`, it printed the group's help and exited
`0`, having done nothing.

An error a command meets as it runs exits `1`, whatever path or text it quotes.
Before v0.54.0, a message with `accepts `, `unknown command `, `required
flag(s) ` or `requires at least` anywhere in it exited `2`, so `upload "./who
accepts this" s3://B/p`, with no such directory, read as a bad command line
([#2319](https://github.com/scttfrdmn/cargoship/issues/2319)). Cobra's own
usage errors are now recognised where cobra raises them, and its wording only
at the start of a message.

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
  `config --edit` when the edited file is invalid. Since v0.54.0, also `resume
  clean` (`--completed`, `--older-than` or neither) when it couldn't remove a
  resume state or a parent snapshot: it warns of each, prints how many it
  removed, and used to exit `0`
  ([#2319](https://github.com/scttfrdmn/cargoship/issues/2319)).
- **An upload ID or version that can't name one is a usage error** (since
  v0.54.0, [#2319](https://github.com/scttfrdmn/cargoship/issues/2319)):
  `cargoship resume ../../victim` exits `2` before it prints anything, as
  `resume clean` does, where it printed `Resuming upload: ../../victim` and
  exited `1`. `dataset diff --from` or `--to` with a date that isn't one
  (`2026-13-45`), a version below 1 (`0`, `v0`, `-1`), or a selector with a
  path in it exits `2` before it lists anything, and one that names no version
  or upload in the listing exits `2` after it. Each listed every manifest
  under the prefix, then exited `1`; a version below 1 was taken for HEAD.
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
  `--allow-empty` is passed. Since v0.54.0 it exits `1` too for a writer whose
  heartbeat exists but can't be read (no `s3:GetObject`, no `kms:Decrypt`, or
  another error), for a pass whose listing of the writers fails
  ([#2304](https://github.com/scttfrdmn/cargoship/issues/2304)), and for a
  writer that checks in healthy but whose source's last cycle warned, such as
  one that left files out
  ([#2327](https://github.com/scttfrdmn/cargoship/issues/2327)).
  `fleet status` exits `1` only for a heartbeat it can't read: an unhealthy writer shows `HEALTHY NO` and leaves the exit code
  `0`.
- **A declined prompt exits `1`** (since v0.51.0): `delete`, `scuttle`,
  `dataset prune` and `upload --auto-tier` did nothing, and say so. So does a
  `delete --dry-run` that reports the delete would be refused. The first three,
  and the dry run, used to exit `0`.
- **A `restore` or `download` `--dry-run` of a version the run refuses as not
  trusted exits `1`** (since v0.55.0,
  [#2617](https://github.com/scttfrdmn/cargoship/issues/2617)). Such a version
  is a plaintext manifest over KMS-encrypted data, or an encrypted manifest
  sealed under another KMS key than the version it builds on. The dry run
  judges each object the run would read, by its `HEAD` and as the run's read
  of it judges it, without reading any data. So it exits `1` exactly when the
  run would: not for a file whose object is stored outside KMS, which the run
  reads, nor for files `--skip-existing` keeps. It prints its plan, then exits
  with the run's refusal: `dry run: restore refused: …` or
  `dry run: download refused: …`. With `--json` the plan is still on stdout,
  with the refusal as `read_refused`. It used to exit `0` and say nothing of
  it. A dry run's refusals of the destination (`⚠️  Would refuse: …`,
  `would_refuse` and `may_refuse`) still exit `0`.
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
  `cargoship resume` do since v0.52.0, and `sync` and `migrate` since v0.54.0
  ([#2314](https://github.com/scttfrdmn/cargoship/issues/2314)), which the
  signal used to kill mid-run; `balance --execute` catches both too
  since v0.52.0, and exits `0` when the signal lands once its updated
  manifest is stored, which it says. `ghostship run` stops once the cycle
  it is in has saved its state, logs `ghostship stopped` with the signal,
  and exits `0`: a stop is how the agent ends, and systemd counts an exit of
  `143` as a failed stop unless the unit sets `SuccessExitStatus=143`. With
  `--once`, a cycle the signal stopped exits `130` or `143` since v0.54.0
  ([#2392](https://github.com/scttfrdmn/cargoship/issues/2392)), so cron or a
  timer sees an interrupted backup; it exited `1`, as a failed cycle does. A
  `--once` cycle that failed on its own as the signal came still exits `1`,
  with a warning that the signal arrived. Other commands are simply ended by
  the signal. A second
  signal, or systemd's `SIGKILL` after its stop timeout,
  ends the command at once; for `ghostship run` since v0.54.0, which swallowed
  every signal after the first. On Windows, Ctrl-C and Ctrl-Break are `SIGINT`,
  and closing the console is `SIGTERM`, with about 5 seconds to save; a
  logoff or shutdown usually ends the process without a signal, unless it
  runs as a service.

::: warning Changed in v0.54.0
`upload --git-metadata` and `upload --dvc-stage` are refused, before anything
is stored, when they can't record what they ask for. They used to warn and
exit `0`, with no git or DVC metadata in the manifest
([#2317](https://github.com/scttfrdmn/cargoship/issues/2317)):

- Exit `2` for a `--git-metadata` source that isn't in a git repository with
  a commit.
- Exit `1` for a `dvc.yaml` or `dvc.lock` that can't be read or parsed, and
  for `--git-metadata` with no git installed or any other git failure, with
  git's message: its "detected dubious ownership" refusal of a repository
  another user owns, as when running as root on a NAS share, or git running
  past 15 seconds.
:::

::: warning Changed in v0.53.0
**New exit `1`s.** Each of these exited `0` before:

- `access-check` of a bucket it can't reach: no such bucket, credentials S3
  refuses, the wrong region's endpoint, or no answer from S3 to any check. It
  writes no report for that bucket
  ([#2209](https://github.com/scttfrdmn/cargoship/issues/2209)).
- `download --files` with a path the manifest doesn't hold, once it has
  downloaded the files that are there; a `--dry-run` still exits `0`
  ([#2210](https://github.com/scttfrdmn/cargoship/issues/2210)).
- An `upload --generate-dvc-files` or `--dvc-auto` step that fails. The upload
  is kept, and the error says `upload <ID> is stored`
  ([#2213](https://github.com/scttfrdmn/cargoship/issues/2213)).

These refusals exit `1` where the run used to report success with a wrong
result:

- A restore to macOS of two names that are one under Unicode case folding,
  such as `ſ.txt` and `s.txt`, which wrote both into one file
  ([#2192](https://github.com/scttfrdmn/cargoship/issues/2192)).
- `verify` of a version that holds a file and files under it, such as `d`
  beside `d/x.txt`, which no restore can write
  ([#2195](https://github.com/scttfrdmn/cargoship/issues/2195)).
- `sync`, and a `ghostship run` cycle that reads its manifests from S3, on a
  version whose dataset reads files from older data objects that are gone.
  They reported no changes
  ([#2196](https://github.com/scttfrdmn/cargoship/issues/2196)).
- A resume whose source lacks more of the files the interrupted run stored
  than its cap allows. It completed without them
  ([#2204](https://github.com/scttfrdmn/cargoship/issues/2204)).
- A reader of a plaintext manifest that builds on an encrypted version and is
  stored under another KMS key
  ([#2232](https://github.com/scttfrdmn/cargoship/issues/2232)).

A run that left files out also exits `1`, as a failed run did before, but it
has stored its manifest (see [Notes](#notes)).

**New exit `2`s.** Each of these used to run with a flag or setting ignored,
or exit `0` having done nothing. It now exits `2` before anything runs
([#2213](https://github.com/scttfrdmn/cargoship/issues/2213), unless another
issue is named):

- A config file that sets a budget under `cost_control`, on `upload`, `sync`,
  `create upload`, `resume`, `migrate` and `ghostship run`. Since v0.52.0 such
  a run was refused at the budget gate, so this adds the runs that never
  reached it and exited `0` with the budget unenforced, such as a sync with
  no changes. `sync --dry-run` isn't refused
  ([#2217](https://github.com/scttfrdmn/cargoship/issues/2217)).
- `ghostship run --public-key` or `--config-baseline-dir` without
  `--config-url`, and `ghostship run --strict` with `SOURCE_DIR S3_URL`
  ([#2208](https://github.com/scttfrdmn/cargoship/issues/2208)).
- `lifecycle --prefix` without `--template`, and `lifecycle --list-templates`
  with `--bucket`, `--prefix` or `--region`
  ([#2212](https://github.com/scttfrdmn/cargoship/issues/2212)).
- Two `config` modes at once (`--validate` or `--validate-detailed`, `--show`,
  `--edit`), `config --format` without `--show`, and `config --file` with no
  mode.
- `--region` on `cost history` and the `cost budget` commands, which read no
  prices and no bucket. `cost budget reconcile --region` is unchanged.
- `upload --dvc-output-dir` without `--generate-dvc-files`.
- `restore jobs check --job-id A B`, when the two IDs differ.
- `verify --quick --deep`.
- `balance --yes` or `--tag-chunks` without `--execute`.
:::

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
