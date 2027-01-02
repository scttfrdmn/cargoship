# Exit codes

Every `cargoship` command exits with one of these codes. They are the contract
for scripts and CI, and are covered by tests so they don't drift.

| Code | Meaning | When |
|------|---------|------|
| `0` | Success | The command completed. |
| `1` | Runtime error | The command was invoked correctly but failed — network error, missing S3 object, verification mismatch, permission denied. Since v0.58.0, also the [format floor](/reference/format/#format-floor-since-v0-58-0)'s refusal of anything a release before v0.58.0 wrote: a manifest, local state, a cache file, a heartbeat, or a config file or fleet config without `format_floor: v0.58`; and an upload found in a tree where such a release stored uploads and no release since reads one (`p//uploads/`, `/p/uploads/`, `/p//uploads/`, `/uploads/`), or a destructive command's look there that S3 denies ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| `2` | Usage error | The invocation itself was wrong — unknown command or flag, missing required flag, bad flag value, wrong number of arguments — or the [config file](/guides/config/files) exists but can't be read or parsed, or (since v0.58.0) sets a key CargoShip doesn't read; one without the format floor's line exits `1`, since v0.58.0. Since v0.58.0, also `LOCALSTACK_ENDPOINT` set without `AWS_ENDPOINT_URL`, and a prefix that isn't canonical given to a command that writes (`upload`, `sync`, `create upload --prefix`, `migrate`, `balance`, `dataset prune`, a fleet base): one with a leading `/`, or an empty, `.` or `..` segment (`s3://b//p`, `s3://b/x//y`), refused before any request with its canonical spelling ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| `75` | Pending | A restore requested a Glacier/Deep Archive retrieval that hasn't finished, so nothing is restored yet. Only `restore`, `browse`, `restore jobs download` and `restore jobs check`. |
| `130` / `143` | Interrupted | `upload` was stopped by `SIGINT` (Ctrl-C) or `SIGTERM`. It saved its resume state first; run the same command with `--resume` to continue (since v0.47.0). `create upload` does the same since v0.52.0; a run of several directories names the one to resume, or, stopped between two, the ones it completed and didn't start. `balance --execute` stopped before its updated manifest was stored (since v0.52.0): it deleted the new chunks it wrote, and the manifest is as it was, unless S3 may still store the write, when the chunks are kept and named. `cargoship resume` (since v0.52.0), `sync` and `migrate` (since v0.54.0) save their resume state too, and name the way on: `cargoship resume <upload-id>` for a resume or a sync; for a migrate, `cargoship resume` with `--keep-temp`, else a new run. `restore` and `download` (since v0.55.0) keep the files they finished, remove the temporary files of those they were writing, and say how to finish: the same command, with `--skip-existing` unless it had `--overwrite` or `--skip-existing`. So do `browse` once its files are chosen (run it again and select them again), `restore jobs download`, which leaves its job ready, and the archive shell's `get`, which then ends the shell (since v0.55.0). The shell's `cat` and `head` end it too, and remove the temporary directory they read the file into. |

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
  `config --edit` when the edited file is invalid, or (since v0.55.0)
  became a link while it was edited, or is one commands run in its
  directory skip. Since v0.54.0, also `resume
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
  path in it exits `2` before it lists anything; one that names no upload or
  version in the listing (`abc`) exits `2` after it; a version number it
  doesn't have (`v99`) still exits `1`. Those that exit `2` listed every
  manifest under the prefix, then exited `1`; a version below 1 was taken for
  HEAD.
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
  `--allow-empty` is passed. It exits `1` too for a writer whose heartbeat
  exists but can't be read (no `s3:GetObject`, no `kms:Decrypt`, or another
  error) and for a pass whose listing of the writers fails, and since v0.54.0
  it alerts on both as well
  ([#2304](https://github.com/scttfrdmn/cargoship/issues/2304)). Since
  v0.54.0 it also exits `1` for a writer that checks in healthy but whose
  source's last cycle warned, such as one that left files out
  ([#2327](https://github.com/scttfrdmn/cargoship/issues/2327)), and for a
  budget alert that fails to send or a budget it can't check
  ([#2352](https://github.com/scttfrdmn/cargoship/issues/2352)).
  `fleet status` exits `1` only for a heartbeat it can't read: an unhealthy writer shows `HEALTHY NO` and leaves the exit code
  `0`.
- **`budget status` exits `1` when the budget gate's reservations can't be
  read** (since v0.57.0,
  [#3025](https://github.com/scttfrdmn/cargoship/issues/3025)), with or
  without `--global`: the budget can't be judged, and every upload a cost
  budget or volume quota applies to is refused until they can be. It prints
  the status all the same, each limit's status `UNKNOWN`, and `--json` gives
  why as `reservations_unreadable`. It read `OK` and exited `0`. A status no
  limit applies to has nothing to judge, and exits `0` with a warning on
  stderr: a project's, when neither its own budget nor the global one has a
  limit, and `--global`'s, when the global one has none. One reservation that
  can't be counted reads `UNKNOWN` too, and exits `0`: it is listed, with why.
- **`config --validate` exits `2` for a setting the writers refuse** (since
  v0.54.0, [#2330](https://github.com/scttfrdmn/cargoship/issues/2330)): a
  `security` policy key nothing enforces, a budget under `cost_control`, and
  the others that stop `upload`, `sync`, `create upload`, `resume`, `migrate`
  and `ghostship run` with exit `2`. The error ends `FILE has N setting(s)
  that upload, sync, create upload, resume, migrate and ghostship run
  refuse`. Any other validation error exits `1`, and a file with warnings
  only exits `0`.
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
  signal used to kill mid-run. `restore` and `download` catch both since
  v0.55.0 ([#2619](https://github.com/scttfrdmn/cargoship/issues/2619)):
  the signal killed them as they wrote a file, and left its
  `.cargoship-restore-<hex>.tmp` at the destination. A signal that lands as
  either finishes, or fails on its own, is said in a warning, and the exit
  code is the run's. So it is for `upload`, `sync`, `cargoship resume` and
  `migrate`, whose run had completed, since v0.55.0
  ([#2710](https://github.com/scttfrdmn/cargoship/issues/2710)): they hold
  the signal until the upload's cost is recorded, where it ended the
  process first and the cost went unrecorded, and then stop. They say once
  that the upload is complete, and what its cost record came to: recorded,
  tracked by no budget (no project, and no budget store), or failed, as its
  warning says. They name the steps they didn't take, as `--dvc-auto`'s
  stage annotations, and `--generate-dvc-files`, which `cargoship dvc
  export` writes later. A `--dvc-auto` or `--generate-dvc-files` step left
  untaken exits `1`, with the upload stored, as one that fails does, and
  `upload --json` names it in `skipped_steps`, with `error` and
  `exit_code`; with none, the exit code is the run's. The
  record is bounded, its saves to a budget gate's `s3://` store too, and the
  signal cuts its live prices short: it is made at CargoShip's built-in
  prices, which it warns of, and still sends the budget alerts it calls
  for. Since v0.55.0
  ([#2661](https://github.com/scttfrdmn/cargoship/issues/2661)) the same
  goes for:
  - `browse`, once its files are chosen (in the terminal UI, Ctrl-C quits
    it);
  - `restore jobs download`, which sets its job back to ready, where the
    signal left it `downloading`, which its next download refused;
  - the archive shell's `get`, `cat` and `head`. A signal during one stops
    it and ends the shell, which exits as the command did: `130` or `143`
    when the signal stopped it, `1` when it failed on its own, `0` when it
    had finished. A stopped `cat` or `head` removes the `cargoship-cat-*` or
    `cargoship-head-*` directory it read the file into.

  `balance --execute` catches both too
  since v0.52.0, and exits `0` when the signal lands once its updated
  manifest is stored, which it says. `ghostship run` stops once the cycle
  it is in has saved its state, logs `ghostship stopped` with the signal,
  and exits `0`: a stop is how the agent ends, and systemd counts an exit of
  `143` as a failed stop unless the unit sets `SuccessExitStatus=143`. With
  `--once`, a cycle the signal stopped exits `130` or `143` since v0.54.0
  ([#2392](https://github.com/scttfrdmn/cargoship/issues/2392)), so cron or a
  timer sees an interrupted backup; it exited `1`, as a failed cycle does. A
  `--once` cycle that failed on its own as the signal came still exits `1`,
  with a warning that the signal arrived. `fleet monitor` catches both too.
  Without `--once` it stops and exits `0`, as the agent does. With `--once`,
  since v0.55.0, a check the signal stopped exits `130` or `143`
  ([#2613](https://github.com/scttfrdmn/cargoship/issues/2613)), saying
  `fleet monitor --once interrupted by SIGTERM before its check completed`;
  it exited `1`, the code of an unhealthy fleet, so cron couldn't tell the
  two apart. A `--once` check whose listing of the writers completed before
  the signal still judges and alerts on them, and exits as it found the
  fleet, with a warning when it failed. Other commands are simply ended by
  the signal. A second
  signal, or systemd's `SIGKILL` after its stop timeout,
  ends the command at once; for `ghostship run` since v0.54.0, which swallowed
  every signal after the first. On Windows, Ctrl-C and Ctrl-Break are `SIGINT`,
  and closing the console is `SIGTERM`, with about 5 seconds to save; a
  logoff or shutdown usually ends the process without a signal, unless it
  runs as a service.

::: warning Changed in v0.57.0
What to do for each change below is in [Upgrading](/start/upgrading#v0-57-0).
Before you pass a flag a refusal names, or delete or release what it
names, check that the data it names is genuine, as that row says.

**New exit `1`s.** Each refuses where v0.56.0 went on:

- `balance --execute`, and `balance --dry-run` after it prints its plan, when
  the manifest names a chunk that may be another upload's: outside the upload's
  `uploads/<id>/`, read in another upload's root, in or beside a nested upload
  root, or in the bucket root's `uploads/<id>/` when that root holds anything
  besides the manifest's chunks; and when a listing of those roots fails
  ([#3010](https://github.com/scttfrdmn/cargoship/issues/3010),
  [#3079](https://github.com/scttfrdmn/cargoship/issues/3079)).
- `dataset prune`, in a dry run too, when it can't store again a kept version
  with the time `--as-of` counts it from, before it deletes anything
  ([#3005](https://github.com/scttfrdmn/cargoship/issues/3005)); and `delete`,
  in a dry run too, when it can't so store a full version that replaced what it
  deletes, unless `--allow-undated-replacement`
  ([#3053](https://github.com/scttfrdmn/cargoship/issues/3053)).
- `upload --incremental` that stores a full version in place of a chain with a
  version held rooted, when the destination holds a downgrade or an unclaimed
  seal on `--prev-manifest`'s line, or a plaintext copy of a manifest it
  records as encrypted, before it uploads anything
  ([#3053](https://github.com/scttfrdmn/cargoship/issues/3053)). Since
  v0.58.0 no such full version is stored: the upload refuses the chain, exit
  `1`, in the format floor's terms
  ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)).
- `ghostship run --once`, for a writer that lost its manifest cache, on a
  plaintext manifest of the watch path not stored as CargoShip stores one, on a
  check of its prefix that fails, and on `alias/aws/s3` for a writer that can
  see no version of the path
  ([#3001](https://github.com/scttfrdmn/cargoship/issues/3001),
  [#3062](https://github.com/scttfrdmn/cargoship/issues/3062)); and when its
  budget gate's read of the store isn't answered within 2 minutes
  ([#2987](https://github.com/scttfrdmn/cargoship/issues/2987)). In loop mode
  the cycle fails, and the agent goes on.
- `upload`, `sync`, `resume`, `create upload`, `migrate` and a fleet cycle
  refused by a volume quota that counts the uploads in flight, or, where only a
  volume quota applies, whose reservations file can't be read, used or written
  ([#2947](https://github.com/scttfrdmn/cargoship/issues/2947)).
- Those commands and the `budget` commands that read the store, for a budget
  store document over 256 MiB, and `cost history` for an upload history over
  256 MiB ([#3003](https://github.com/scttfrdmn/cargoship/issues/3003),
  [#3067](https://github.com/scttfrdmn/cargoship/issues/3067)).
- `budget status` when the gate's reservations can't be read and a cost budget
  or volume quota applies; it still prints its `--json`
  ([#3025](https://github.com/scttfrdmn/cargoship/issues/3025)).
- `resume clean` when it can't mark the reservations of a state it would
  remove, keeping every state, and `resume clean ID` of an upload whose
  reservation a run on this machine holds
  ([#3004](https://github.com/scttfrdmn/cargoship/issues/3004)).
- `restore jobs list`, `restore jobs check` and `restore jobs clean` with a job
  file they can't read
  ([#3006](https://github.com/scttfrdmn/cargoship/issues/3006)).
- `profile collect` when a profile it was asked for can't be collected
  ([#3024](https://github.com/scttfrdmn/cargoship/issues/3024)).

**Interrupted, `130` or `143`.** `ghostship run --once` stopped by a signal
while its budget gate reads the store, which v0.56.0 waited out
([#2987](https://github.com/scttfrdmn/cargoship/issues/2987)).

**New exit `2`s.** Each is a usage error, and changes nothing:

- Every command but `config --edit`, and `config --validate`, for a config
  file with a key directly under `cost_control`, `security` or `storage` that
  CargoShip doesn't know, a key under `cost_control.pricing` that nothing reads,
  a safeguard key outside its own section that would set another value than
  that section reads, a `storage.storage_class` that isn't the class the
  writers use, or a `magika.batch_size` that isn't a whole number of `0` or
  more ([#3022](https://github.com/scttfrdmn/cargoship/issues/3022),
  [#3027](https://github.com/scttfrdmn/cargoship/issues/3027),
  [#3048](https://github.com/scttfrdmn/cargoship/issues/3048),
  [#3063](https://github.com/scttfrdmn/cargoship/issues/3063),
  [#3072](https://github.com/scttfrdmn/cargoship/issues/3072)).
- `upload`, `create upload`, `sync`, `resume`, `migrate` and `ghostship run`,
  for a config file whose `cost_control` sets the global budget older docs
  showed (`enabled`, `max_budget`, `max_volume_gb`, …), unless
  `--ignore-budget` ([#3063](https://github.com/scttfrdmn/cargoship/issues/3063)).
- `ghostship run --once`, for a writer that lost its manifest cache, when its
  config would store a dataset under weaker encryption than an encrypted
  manifest stored after the versions it can read, or than the path's newest
  version records, unless `drop_encryption: true`
  ([#3001](https://github.com/scttfrdmn/cargoship/issues/3001)).
- `upload --direct-upload-workers N` with `--direct-upload-threshold-mb 0`,
  unless `--direct-upload`, `--force-direct-upload` or a resume applies
  ([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)).
- The bare `cost` with `--json` or `--region`, which printed its help, exit `0`
  ([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)).
- `restore --file ""`, which exited `1` after creating the output directory,
  and an empty `--hash`, `--git-commit` or `--dvc-stage` beside another mode,
  which was ignored ([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)).
- `budget release ''`, which exited `1`
  ([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)).
- `budget entry close` and `budget entry reattribute` with an `--at` before
  the snapshot of an entry a reconcile opened dated before it
  ([#3065](https://github.com/scttfrdmn/cargoship/issues/3065)).
- A word after the deprecated `--profile` on a command with no AWS `--profile`
  of its own, such as `download s3://B/P --profile prod`
  ([#3023](https://github.com/scttfrdmn/cargoship/issues/3023)).

**Now exit `0`.** Each exited `2` or `1`, as it says:

- An explicit `=false` beside its mutually exclusive flag, such as
  `verify --quick=false --deep`, which exited `2`
  ([#3026](https://github.com/scttfrdmn/cargoship/issues/3026)).
- `restore`, `browse` and `dataset diff` with `--version N`, in a forked
  dataset whose line crosses a full version, for a number both branches hold,
  which exited `1` ([#3007](https://github.com/scttfrdmn/cargoship/issues/3007)).
- A gate whose projection is over a cost budget or volume quota by float
  rounding alone, which exited `1`
  ([#3066](https://github.com/scttfrdmn/cargoship/issues/3066)).
- A budget store save that loses to other writers 8 or more times but lands
  within its time, which exited `1`
  ([#3096](https://github.com/scttfrdmn/cargoship/issues/3096)).
:::

::: warning Changed in v0.56.0
Each change below links to its group in [Upgrading](/start/upgrading#v0-56-0),
whose row says what to do. Before you pass a flag a refusal names, or delete
or release what it names, check that the data it names is genuine, as that
row says.

**New exit `1`s.** Each refuses where v0.55.0 went on, and deletes nothing:

- `delete` and `dataset prune`, in a dry run too, when what they would delete
  is in, or beside, an upload root nested in the deleted upload's root or a
  pruned version's (`PREFIX/uploads/<id>/…/uploads/<other>/`) that holds a
  manifest, a chunk or a file under `files/`, until you pass
  `--allow-nested-uploads`. A few genuine uploads are refused too. Where it
  can't list such a root, `delete` refuses; a prune's dry run says so and
  exits `0`, and the prune refuses. Each refuses then whatever its flags,
  `--allow-nested-uploads` included, and so it does over a manifest there a
  later release wrote, or, without `delete`'s `--allow-unreadable`, one it
  doesn't read whole as a manifest marked with its format floor (one a
  release before v0.58.0 wrote included), each object there named
  `manifest.*` read at the key it listed. The refusal names the way on from what stopped it: the grant S3
  or KMS refused, enabling the KMS key or cancelling its deletion,
  restoring an archived object, a retry, or, for one it can't judge, which a
  later release may have written, the upgrade first, then `delete`'s
  `--allow-unreadable`, or, for a prune, that this release's prune can't go
  past it: past a nested object it doesn't judge, prune names no command
  that deletes or removes it, as no CargoShip command gets past a final
  manifest it can't read yet
  ([#3226](https://github.com/scttfrdmn/cargoship/issues/3226),
  [#3227](https://github.com/scttfrdmn/cargoship/issues/3227);
  [#3166](https://github.com/scttfrdmn/cargoship/issues/3166),
  [#2877](https://github.com/scttfrdmn/cargoship/issues/2877),
  [#2935](https://github.com/scttfrdmn/cargoship/issues/2935),
  [#2964](https://github.com/scttfrdmn/cargoship/issues/2964);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-56-0-delete-prune-balance-and-scuttle)).
- `delete`, in a dry run too, of an interrupted upload, or one with no
  manifest, that a release before v0.51.0 may have begun under `/p`, when S3
  refuses its read of a final manifest under `/p/uploads/<id>/` and the
  listing there. No flag overrides it
  ([#2988](https://github.com/scttfrdmn/cargoship/issues/2988);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-56-0-delete-prune-balance-and-scuttle)).
- `upload`, `sync`, `resume`, `create upload`, `migrate` and a `ghostship
  run` cycle, refused by a cost budget that now counts what other runs have
  in flight and what stopped runs left, on every machine that shares the
  budget store; and every such gate while one of those reservations, or the
  file that holds them, can't be counted or read, or the gate can't write its
  own
  ([#2880](https://github.com/scttfrdmn/cargoship/issues/2880)). After a
  cycle's cost record gave up, a gated `ghostship run` cycle is refused too
  while the budget store can't be loaded again
  ([#2956](https://github.com/scttfrdmn/cargoship/issues/2956);
  [Budgets and the accrual ledger](/start/upgrading#v0-56-0-budgets)).
- `ghostship validate-config` of a config with `encrypt_manifest: true` that
  names `alias/aws/s3`, which `sign-config` refuses too, and, with
  `--strict`, of one that names `alias/aws/s3`, or, against `--baseline`, of
  one that moves `s3_config.kms_key_id` to `alias/aws/s3` or to only spaces
  from a key ([#2936](https://github.com/scttfrdmn/cargoship/issues/2936),
  [#2884](https://github.com/scttfrdmn/cargoship/issues/2884);
  [Fleet](/start/upgrading#v0-56-0-fleet)).
- `upload`, `sync`, `create upload` and a fleet cycle of a source that holds
  nothing but the probe files a stopped restore leaves in its destination
  (`nothing to upload: …`, or `pipeline failed for …: nothing to upload: …`
  from `create upload`). They stored those files as source files
  ([#2888](https://github.com/scttfrdmn/cargoship/issues/2888);
  [Uploads](/start/upgrading#v0-56-0-uploads)).
- `config --edit` on Windows, with a `.cmd` or `.bat` editor, of a config
  path that holds `&`, `|`, `<`, `>`, `^`, `%`, `!`, `"`, `(` or `)`. v0.55.0
  let cmd.exe split the path and run the rest as a command
  ([#2892](https://github.com/scttfrdmn/cargoship/issues/2892);
  [Configuration and the command line](/start/upgrading#v0-56-0-configuration-and-the-command-line)).

**Interrupted, `130` or `143`.** `ghostship run --once` stopped by a signal
while it loads the budget store again, after a cycle's cost record that gave
up, stops before that source's gate, so the run stores nothing more, and
exits as a `--once` cycle the signal stopped does. v0.55.0 had no such load, and a record that a budget
store held kept the agent until a second signal
([#2956](https://github.com/scttfrdmn/cargoship/issues/2956);
[Budgets and the accrual ledger](/start/upgrading#v0-56-0-budgets)).

**New exit `2`s.** Each is a usage error, and changes nothing:

- `upload` with `--direct-upload-workers N` or `--direct-upload-threshold-mb
  N` (N not `0`) where direct mode, or its automatic choice, isn't used, and
  `upload --force-restart --resume`. v0.55.0 ignored the flag, or dropped
  `--resume` ([#2895](https://github.com/scttfrdmn/cargoship/issues/2895),
  [#2894](https://github.com/scttfrdmn/cargoship/issues/2894)), and took
  `create upload --cleanup-on-failure --no-cleanup`, which is refused too
  ([#2958](https://github.com/scttfrdmn/cargoship/issues/2958);
  [Uploads](/start/upgrading#v0-56-0-uploads)).
- An explicit `--writer-id ""` while `CARGOSHIP_WRITER_ID` is set, on
  `upload`, `sync`, `ghostship init`, `ghostship iam-policy` and `ghostship
  run` ([#2890](https://github.com/scttfrdmn/cargoship/issues/2890);
  [Sync and ghostship](/start/upgrading#v0-56-0-sync-and-ghostship)).
- `sync`, `upload --incremental` and a fleet cycle that would store the next
  version of a customer-key dataset under `alias/aws/s3`, once they have read
  the version they build on
  ([#2936](https://github.com/scttfrdmn/cargoship/issues/2936);
  [Encrypted manifests and KMS keys](/start/upgrading#v0-56-0-encrypted-manifests-and-kms-keys)).
- `download --files ""`, `--pattern ""`, and a `--files` list with an empty
  path in it. v0.55.0 downloaded every file, exit `0`, or, for the list, the
  other files, then exited `1`
  ([#2891](https://github.com/scttfrdmn/cargoship/issues/2891);
  [Restore and the other readers](/start/upgrading#v0-56-0-restore-and-the-other-readers)).
- `cost budget --json` and `cost budget entry --json`, which printed help
  ([#2958](https://github.com/scttfrdmn/cargoship/issues/2958);
  [Budgets and the accrual ledger](/start/upgrading#v0-56-0-budgets)).
- `cost estimate --size` of zero or less, `NaN`, `Inf`, under one byte, or
  of 2^63 bytes or more, which v0.55.0 priced
  ([#2881](https://github.com/scttfrdmn/cargoship/issues/2881);
  [Estimates and analyze](/start/upgrading#v0-56-0-estimates-and-analyze)),
  and `benchmark --size` of a size that is not a finite number or is over
  `1TB` ([#2948](https://github.com/scttfrdmn/cargoship/issues/2948);
  [Configuration and the command line](/start/upgrading#v0-56-0-configuration-and-the-command-line)).
- Every command, for a config file whose `magika.enabled`, `enable_cache`,
  `use_mime_type` or `include_scores` is `t`, `T`, `f`, `F`, `1` or `0`, as a
  string or a YAML number, a quoted value, a value tagged `!!str`, or an empty
  value. v0.55.0 read some of them as booleans
  ([#2889](https://github.com/scttfrdmn/cargoship/issues/2889);
  [Configuration and the command line](/start/upgrading#v0-56-0-configuration-and-the-command-line)).

**Now exit `0`.** Each exited `2`, but the last:

- The `magika` booleans `yes`, `no`, `on`, `off`, `y` and `n`
  ([#2889](https://github.com/scttfrdmn/cargoship/issues/2889)), and a config
  value tagged `!!bool` in a YAML 1.1 spelling, such as `!!bool off`, in any
  key ([#2940](https://github.com/scttfrdmn/cargoship/issues/2940);
  [Configuration and the command line](/start/upgrading#v0-56-0-configuration-and-the-command-line)).
- `--shard-strategy` on `upload`, `sync` and `ghostship run` in any case:
  `HASH` is `hash` ([#2958](https://github.com/scttfrdmn/cargoship/issues/2958);
  [Uploads](/start/upgrading#v0-56-0-uploads)).
- `cost report --text=false` on the standard report, `config --generate`
  with `--show=false`, `--validate=false`, `--validate-detailed=false` or
  `--edit=false`, and `alerts configure <channel>` with another channel's flag
  set to its default
  ([#2893](https://github.com/scttfrdmn/cargoship/issues/2893);
  [Configuration and the command line](/start/upgrading#v0-56-0-configuration-and-the-command-line)).
- `config --edit` with an editor given as a command line with arguments,
  such as `code --wait`, `subl -w` or `emacsclient -t`, which exited `1`
  ([#2892](https://github.com/scttfrdmn/cargoship/issues/2892);
  [Configuration and the command line](/start/upgrading#v0-56-0-configuration-and-the-command-line)).
:::

::: warning Changed in v0.55.0
Each change below links to its group in [Upgrading](/start/upgrading#v0-55-0),
whose row says what to do. Before you pass a flag a refusal names, check that
the data or manifest it names is genuine, as that row says.

**New exit `1`s.** Each of these exited `0` before:

- `restore --dry-run` and `download --dry-run` of a version the real command
  refuses as not trusted. The plan is still printed
  ([#2617](https://github.com/scttfrdmn/cargoship/issues/2617);
  [Restore and the other readers](/start/upgrading#v0-55-0-restore-and-the-other-readers)).
- `balance --dry-run` of an encrypted upload (a `--kms-key-id` or
  `--encrypt-manifest` upload), which `--execute` refuses
  ([#2843](https://github.com/scttfrdmn/cargoship/issues/2843);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
- `upload`, `sync` and a fleet cycle of a source that holds nothing but the
  temporary files of a stopped restore or download (`nothing to upload: …`).
  They stored those files as source files
  ([#2660](https://github.com/scttfrdmn/cargoship/issues/2660);
  [Uploads](/start/upgrading#v0-55-0-uploads)).
- An `upload` whose `--dvc-auto` or `--generate-dvc-files` step it skipped
  because a signal came after the upload completed. The upload is stored, and
  `upload --json` names the step in `skipped_steps`
  ([#2710](https://github.com/scttfrdmn/cargoship/issues/2710);
  [Uploads](/start/upgrading#v0-55-0-uploads)).
- `lifecycle tag-existing` when it keeps untagged an object that
  `--allow-outside-objects` would tag and that isn't tagged yet, such as a
  file of a direct upload before v0.31.0. v0.54.0 tagged such objects. Read
  `kept_objects` in its `--json`
  ([#2770](https://github.com/scttfrdmn/cargoship/issues/2770);
  [Lifecycle tagging](/start/upgrading#v0-55-0-lifecycle-tagging)).
- `config --edit` of a file in a directory that someone other than you or root
  can create entries in, or of a file that became a link while you edited it,
  and `setup` or `config --edit` of a linked `./.cargoship.yaml`
  ([#2765](https://github.com/scttfrdmn/cargoship/issues/2765),
  [#2709](https://github.com/scttfrdmn/cargoship/issues/2709);
  [Configuration and the command line](/start/upgrading#v0-55-0-configuration-and-the-command-line)).
- `ghostship scuttle` without `iam:GetUser` on the writer's IAM user, with
  nothing deleted, and, without `--purge-data`, of a writer ID whose IAM user
  is another writer's under another case. That refusal deletes nothing.
  v0.54.0 deleted that other writer's access keys and user
  ([#2711](https://github.com/scttfrdmn/cargoship/issues/2711);
  [Fleet](/start/upgrading#v0-55-0-fleet)).
- A restore, under the default policy or `--skip-existing`, of a file whose
  name another file took after the restore checked the destination, as on a
  volume that ignores case. That file fails, and isn't replaced; the restore
  writes the rest. v0.54.0 wrote it over the other file
  ([#2615](https://github.com/scttfrdmn/cargoship/issues/2615);
  [Restore and the other readers](/start/upgrading#v0-55-0-restore-and-the-other-readers)).

These refusals exit `1` where the run used to report success with a wrong
result, or with less checked. Each deletes nothing, and changes nothing
unless the item says otherwise:

- **A version a read wouldn't trust.** `delete`, `dataset prune` and `balance`
  (`--execute`, `--dry-run` and `--repair`) judge the version chain they act
  on as a read does, in a dry run too, and refuse one a read refuses. All
  three also refuse one whose chain can't be read
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614),
  [#2653](https://github.com/scttfrdmn/cargoship/issues/2653);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
- **Objects outside the upload's own root.** `delete` and `dataset prune`, in
  a dry run too, refuse to delete an object a manifest names in no upload's
  root until you pass `--allow-outside-objects`. A direct upload before v0.31.0
  stored its files that way. `delete` also refuses when the manifest names an
  object in the root of another upload whose manifest is stored there, which
  `--allow-outside-objects` leaves in place, and one in a root with no
  manifest where something was written within the last 15 minutes, or a
  chunk is being stored. Prune judges again just before it deletes, and a
  refusal there comes after any compactions are stored, which stay valid
  ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653),
  [#2662](https://github.com/scttfrdmn/cargoship/issues/2662);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
- **A change of KMS key, for `dataset prune`.** A prune that would delete data
  under a KMS key the versions it keeps don't show, or store a compaction
  under a key nothing vouches for, is refused until you vouch for the key
  ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657),
  [#2697](https://github.com/scttfrdmn/cargoship/issues/2697),
  [#2752](https://github.com/scttfrdmn/cargoship/issues/2752)). So is a prune
  that would compact over data under more than one KMS key, or that can't
  tell how to store a compaction, as when S3 refuses its HEAD of the data
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
- **`balance`.** `--execute` refuses a chunk under a KMS key that its new
  chunks wouldn't be under, and a dry run says so
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)).
  `--execute` and `--dry-run` refuse a compacted or incremental version, or
  one that lists another upload's entries, whose manifest names an object
  whose key names no upload, or where a HEAD of its `.pre-compact.bak` can't
  tell whether the backup is there ([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)).
  `--repair` refuses when it can't tell how to store the repair: its HEAD of
  the data or the manifest object fails (S3's refusal included), either was
  stored again since the run read it, S3 reports no encryption for the
  manifest object, or the data was stored over
  ([#2654](https://github.com/scttfrdmn/cargoship/issues/2654);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
- `delete` of a version that the `.pre-compact.bak` of a compaction a prune
  hasn't checked builds on, unless you pass `--allow-dependents`
  ([#2826](https://github.com/scttfrdmn/cargoship/issues/2826);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
- `cargoship scuttle --bucket BUCKET --prefix p` and `ghostship scuttle
  --purge-data` while they can't list a rooted root of an upload under `p`
  (`/p/uploads/<id>/`, `/p//uploads/<id>/`), or while one holds an object that
  no upload's manifest there names. `cargoship scuttle` also refuses while it
  can't list the upload's root under the prefix cleaned
  ([#2656](https://github.com/scttfrdmn/cargoship/issues/2656),
  [#2713](https://github.com/scttfrdmn/cargoship/issues/2713);
  [Prefixes with doubled slashes or dot segments](/start/upgrading#v0-55-0-prefixes-with-doubled-slashes-or-dot-segments)).
  Since v0.58.0 each lists one key in each of `p//uploads/`, `/p/uploads/`
  and `/p//uploads/` instead, and refuses while one holds an object or S3
  denies that listing
  ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). Nor does
  `cargoship scuttle` list the root under the prefix cleaned since v0.58.0:
  for each upload root it lists that holds no manifest, it lists one key in
  that upload's root under each other spelling of its prefix (`x//y`,
  `x/./y`, `./x/y`, `x/y/.` for `x/y`), and refuses while one holds an
  object or S3 denies that listing; `ghostship scuttle --purge-data` does so
  once, in the `uploads/` tree under each other spelling of the writer's data
  prefix ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)).
- `migrate` of an archive whose extraction would pass 90% of the free space
  at its temp dir, or 90% of the free inodes there on ext2, ext3, ext4 and a
  filesystem type migrate doesn't know that reports some free, and of any
  archive when that filesystem reports no bytes free. It extracted with no
  limit ([#2736](https://github.com/scttfrdmn/cargoship/issues/2736),
  [#2800](https://github.com/scttfrdmn/cargoship/issues/2800);
  [Uploads](/start/upgrading#v0-55-0-uploads)).

**Interrupted, `130` or `143`.** These now catch `SIGINT` and `SIGTERM`, clean
up, and exit as `upload` does (see [Notes](#notes)). The signal killed them,
which a shell reports as `130` or `143` too, and left temporary files behind:

- `restore` and `download`
  ([#2619](https://github.com/scttfrdmn/cargoship/issues/2619)), `browse` once
  its files are chosen, `restore jobs download`, which leaves its job ready,
  and the archive shell's `get`, `cat` and `head`, which end the shell
  ([#2661](https://github.com/scttfrdmn/cargoship/issues/2661);
  [Restore and the other readers](/start/upgrading#v0-55-0-restore-and-the-other-readers)).
- `balance --dry-run`, from when it plans the moves to its last line
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).

`fleet monitor --once` stopped by a signal exits `130` or `143` too. It exited
`1`, the code of an unhealthy fleet
([#2613](https://github.com/scttfrdmn/cargoship/issues/2613);
[Fleet](/start/upgrading#v0-55-0-fleet)).

**New exit `2`s.** Each exits `2` before anything runs:

- `config --validate` and `config --show` of exactly the files a command
  refuses. `--validate` passed some of them, and failed others with exit `1`
  ([#2616](https://github.com/scttfrdmn/cargoship/issues/2616)), and now also
  refuses a relative `cost_control.upload_history_location`
  ([#2618](https://github.com/scttfrdmn/cargoship/issues/2618)).
- Every command but `config`, for a quoted boolean (`"yes"`, `'off'`) in
  `security.require_encryption`, `storage.sse_encryption` or
  `cost_control.require_live_pricing`, which v0.54.0 read as a boolean
  ([#2664](https://github.com/scttfrdmn/cargoship/issues/2664)), and for an
  unquoted number or boolean as `aws.region`
  ([#2708](https://github.com/scttfrdmn/cargoship/issues/2708);
  [Configuration and the command line](/start/upgrading#v0-55-0-configuration-and-the-command-line)).
- The new trust flags: `balance --trust-plaintext-manifest` or
  `--trust-manifest-key` without `--execute`, `--dry-run` or `--repair`
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)),
  and `cargoship resume` with either for an upload that builds on no version
  ([#2620](https://github.com/scttfrdmn/cargoship/issues/2620);
  [Resumes](/start/upgrading#v0-55-0-resumes)).

**Now exit `0`.**

- A `balance` that would move nothing, of a version with a file a
  v0.31.0–v0.51.1 balance misplaced
  ([#2658](https://github.com/scttfrdmn/cargoship/issues/2658)), or of a
  version that records no files, shards or chunks
  ([#2630](https://github.com/scttfrdmn/cargoship/issues/2630); [Delete,
  prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle)).
  Each exited `1`.
- A `restore --file` that names one file more than once, which exited `1`
  ([#2702](https://github.com/scttfrdmn/cargoship/issues/2702);
  [Restore and the other readers](/start/upgrading#v0-55-0-restore-and-the-other-readers)).
- `lifecycle tag-existing` of a direct file under the prefix cleaned, a
  rooted direct file, or a chunk at its pre-#1637 key, when its root holds a
  manifest: it keeps the object untagged and lists it in `kept_objects`, where
  v0.54.0 failed the run, exit `1`. A read it needed to judge the object that
  failed with an error other than a denial or a not-found, such as a throttle
  or a 5xx, still exits `1`
  ([#2770](https://github.com/scttfrdmn/cargoship/issues/2770),
  [#2864](https://github.com/scttfrdmn/cargoship/issues/2864);
  [Lifecycle tagging](/start/upgrading#v0-55-0-lifecycle-tagging)). Since
  v0.58.0 a manifest that records such a key is refused, as the format floor
  refuses what a release before v0.58.0 wrote, so no such object is judged
  ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)).
- An explicit `=false` of a flag that applies only with another, such as
  `balance --yes=false` without `--execute`, runs as if the flag weren't
  given. It exited `2`. `balance`'s new trust flags still exit `2` that way
  ([#2708](https://github.com/scttfrdmn/cargoship/issues/2708);
  [Configuration and the command line](/start/upgrading#v0-55-0-configuration-and-the-command-line)).
:::

::: warning Changed in v0.54.0
Each change below links to its group in [Upgrading](/start/upgrading#v0-54-0),
whose row says what to do.

**New exit `1`s.** Each of these exited `0` before:

- `upload --dvc-stage` with a `dvc.yaml` or `dvc.lock` that can't be read or
  parsed, and `upload --git-metadata` with no git installed or any other git
  failure, with git's message: its "detected dubious ownership" refusal of a
  repository another user owns, as when running as root on a NAS share, or git
  running past 15 seconds. Nothing is stored. They warned, and stored no git or
  DVC metadata ([#2317](https://github.com/scttfrdmn/cargoship/issues/2317);
  [Uploads](/start/upgrading#v0-54-0-uploads)).
- `migrate --delete-original` when the delete of the original fails
  ([#2320](https://github.com/scttfrdmn/cargoship/issues/2320);
  [Uploads](/start/upgrading#v0-54-0-uploads)).
- `upload --resume` when the resume states, or a state file that may be the
  upload's, can't be read. It started a new upload
  ([#2385](https://github.com/scttfrdmn/cargoship/issues/2385);
  [Resumes](/start/upgrading#v0-54-0-resumes)).
- `resume clean` when it couldn't remove a resume state or a parent snapshot
  ([#2319](https://github.com/scttfrdmn/cargoship/issues/2319);
  [Resumes](/start/upgrading#v0-54-0-resumes)).
- `fleet monitor --once` for a writer that checks in healthy but whose last
  cycle warned (`N of M writer(s) warned`,
  [#2327](https://github.com/scttfrdmn/cargoship/issues/2327)), and for a
  budget alert that fails to send or a budget it can't check
  ([#2352](https://github.com/scttfrdmn/cargoship/issues/2352);
  [Fleet](/start/upgrading#v0-54-0-fleet)).
- `restore jobs download --skip-existing` of a file that was at its path when
  the download judged the objects it reads, and is gone when it would be
  restored ([#2475](https://github.com/scttfrdmn/cargoship/issues/2475),
  [#2482](https://github.com/scttfrdmn/cargoship/issues/2482);
  [Restore and the other readers](/start/upgrading#v0-54-0-restore-and-the-other-readers)).
- `balance --dry-run` of a copied or moved upload, which `--execute` refuses
  ([#2450](https://github.com/scttfrdmn/cargoship/issues/2450);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-54-0-delete-prune-balance-and-scuttle)).

These refusals exit `1` where the run used to report success with a wrong
result, or with less checked:

- **A change of KMS key**, the most likely new failure after an upgrade
  ([#2300](https://github.com/scttfrdmn/cargoship/issues/2300),
  [#2363](https://github.com/scttfrdmn/cargoship/issues/2363),
  [#2415](https://github.com/scttfrdmn/cargoship/issues/2415)). `restore`,
  `restore jobs download`, `download`, `browse`, the shell, `verify --deep` and
  the `dvc` commands refuse an encrypted version sealed under another key than
  the version it builds on, or the data below it, naming both keys. `sync`,
  `upload --incremental`, their resumes and `ghostship run` refuse to build on
  one. v0.53.0 trusted any encrypted manifest it could open. Trust the keys
  with `--trust-manifest-key`, or write a full version under the new key
  ([Encrypted manifests and KMS keys](/start/upgrading#v0-54-0-encrypted-manifests-and-kms-keys)).
- An `--enable-dedup` upload in which a file changed after the scan hashed it.
  It leaves that file's copies out, as `changed`, and stores its manifest; the
  copies didn't restore
  ([#2309](https://github.com/scttfrdmn/cargoship/issues/2309);
  [Uploads](/start/upgrading#v0-54-0-uploads)).
- A resume that can't re-read a file the stopped run stored, and whose own read
  of it fails too. It trusted the file on its size and time
  ([#2369](https://github.com/scttfrdmn/cargoship/issues/2369);
  [Resumes](/start/upgrading#v0-54-0-resumes)).
- A resume of an upload whose local resume state records no
  `--encrypt-manifest`, beside an encrypted partial manifest stored for it,
  which resumed it from its plaintext partial manifest; and `create upload
  --resume`, on a host without
  the upload's resume state, when it can't check how the upload's objects are
  encrypted and has no `--kms-key-id`, or one that is an alias it must resolve
  ([#2364](https://github.com/scttfrdmn/cargoship/issues/2364);
  [Resumes](/start/upgrading#v0-54-0-resumes)).
- A `--skip-existing` restore (`restore`, `download`, `browse`, `restore jobs
  download`) where a directory, a symbolic link or another file that isn't a
  regular file is at a file's path. It counted the file as kept
  ([#2301](https://github.com/scttfrdmn/cargoship/issues/2301)).
- `browse` of a selection that holds a file outside the version's source root,
  in a chain uploaded from more than one directory. It restored the older
  directory's files under their whole path
  ([#2302](https://github.com/scttfrdmn/cargoship/issues/2302);
  [Restore and the other readers](/start/upgrading#v0-54-0-restore-and-the-other-readers)).
- `dvc export` and `upload --generate-dvc-files` with a directory, FIFO or
  other file that isn't a regular file at a sidecar's path
  ([#2366](https://github.com/scttfrdmn/cargoship/issues/2366)), or with two
  files whose sidecars would be one file, as on a directory that ignores case
  ([#2413](https://github.com/scttfrdmn/cargoship/issues/2413)). The file had
  no sidecar
  ([Restore and the other readers](/start/upgrading#v0-54-0-restore-and-the-other-readers)).
- `dataset prune`, `delete` and `balance` (`--execute` and `--dry-run`) of a
  version with a file a v0.31.0–v0.51.1 balance misplaced, which `verify
  --deep` fails, until `balance --repair`
  ([#1940](https://github.com/scttfrdmn/cargoship/issues/1940),
  [#2450](https://github.com/scttfrdmn/cargoship/issues/2450)). `verify
  --deep` finds such files in a version stored under `s3://b//p` too
  ([#2144](https://github.com/scttfrdmn/cargoship/issues/2144)).
- `dataset prune` and `balance` of a version read from its encrypted manifest
  that records no manifest encryption
  ([#2452](https://github.com/scttfrdmn/cargoship/issues/2452)), and `dataset
  prune` when another command rewrote a version's manifest after prune checked
  it ([#2470](https://github.com/scttfrdmn/cargoship/issues/2470);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-54-0-delete-prune-balance-and-scuttle)).
- `restore`, `verify`, `delete`, `info`, `list` and `dvc` of a manifest under
  `/p/uploads/<id>/` that records another prefix than `/p`
  ([#2486](https://github.com/scttfrdmn/cargoship/issues/2486)).
- `delete` when its listing of `/PREFIX/uploads/` and `/PREFIX//uploads/`
  fails, for a dataset with a version a release before v0.51.0 wrote ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141),
  [#2545](https://github.com/scttfrdmn/cargoship/issues/2545)), or its read of
  a version there ([#2543](https://github.com/scttfrdmn/cargoship/issues/2543));
  `delete --allow-relocated` of a copy of an interrupted upload whose partial
  manifest records `"/p"`
  ([#2514](https://github.com/scttfrdmn/cargoship/issues/2514)); and `delete`
  of an interrupted direct upload to `x//y` when S3 denies the listing of
  `x/y/uploads/<id>/` where its partial manifest names a file, or of the
  multipart uploads there
  ([#2568](https://github.com/scttfrdmn/cargoship/issues/2568)). It deleted,
  leaving data billed or a version unrestorable.
- `cargoship scuttle --bucket BUCKET --prefix p` and `ghostship scuttle
  --purge-data` for an upload with objects under `/p/uploads/<id>/` or
  `/p//uploads/<id>/`. They deleted the manifest and left the data billed
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141);
  [Prefixes with doubled slashes or dot segments](/start/upgrading#v0-54-0-prefixes-with-doubled-slashes-or-dot-segments)).

**Interrupted, `130` or `143`.** These now exit as `upload` does on `SIGINT`
or `SIGTERM` (see [Notes](#notes)):

- `sync` and `migrate`, which save their resume state first. The signal killed
  them, saving nothing
  ([#2314](https://github.com/scttfrdmn/cargoship/issues/2314);
  [Sync and ghostship](/start/upgrading#v0-54-0-sync-and-ghostship)).
- `ghostship run --once`, which exited `1`, as a failed cycle does
  ([#2392](https://github.com/scttfrdmn/cargoship/issues/2392)).
- `balance --execute` that moves nothing, which exited `0`
  ([#2542](https://github.com/scttfrdmn/cargoship/issues/2542)).

**New exit `2`s.** Each of these used to run with a flag or setting ignored,
or with a value it can't use. It now exits `2` before anything runs:

- `upload`, `sync`, `create upload`, `resume`, `migrate` and `ghostship run`
  with a config file that sets `security.allowed_regions`,
  `security.allowed_storage_classes`, `security.blocked_extensions` or
  `security.max_file_size`, which nothing enforces. The run went ahead with
  nothing blocked or limited
  ([#2318](https://github.com/scttfrdmn/cargoship/issues/2318)). The six-class
  `allowed_storage_classes` list an older `cargoship setup` wrote is only
  warned of, but a write to `GLACIER_IR` is refused while it is in the file.
  Since v0.58.0 that list, and every other key here, stops every command, as
  any key CargoShip doesn't read does
  ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)).
- `config --validate` of such a file, of one with a budget under
  `cost_control`, and of one with another setting those commands refuse with
  exit `2`: `security.require_encryption: true` with `storage.sse_encryption:
  false`, a relative `cost_control.budget_store_location`, or a
  `storage.default_storage_class` of `GLACIER_IR` beside that six-class list.
  It exited `0`. Other validation errors still exit `1`
  ([#2330](https://github.com/scttfrdmn/cargoship/issues/2330);
  [Configuration and the command line](/start/upgrading#v0-54-0-configuration-and-the-command-line)).
- `upload --git-metadata` of a source that isn't in a git repository with a
  commit ([#2317](https://github.com/scttfrdmn/cargoship/issues/2317)).
- `upload --resume` with a `--tag-chunks`, `--enable-dedup` or
  `--no-file-checksums` that asks for another value than the upload started
  with ([#2313](https://github.com/scttfrdmn/cargoship/issues/2313)), or a
  `--compression-level`, `--shard-strategy` or `--frame-size` that differs
  ([#2386](https://github.com/scttfrdmn/cargoship/issues/2386)); and `create
  upload --resume`, on a host without the upload's resume state, when an
  object the upload stored is under another KMS key than the run would store
  the rest under ([#2364](https://github.com/scttfrdmn/cargoship/issues/2364);
  [Resumes](/start/upgrading#v0-54-0-resumes)).
- `create upload --shards` above 32
  ([#1440](https://github.com/scttfrdmn/cargoship/issues/1440)).
- `cargoship scuttle` with an empty `--prefix`, which targeted the whole bucket
  ([#2315](https://github.com/scttfrdmn/cargoship/issues/2315)).
- `fleet monitor --once` and `ghostship run --once` with `--interval`; `upload
  --tracing-exporter`, `--tracing-endpoint` or `--tracing-sample-rate` without
  `--tracing`; `alerts configure <channel>` with a flag of another channel; and
  `--pprof-addr` without `--pprof`, or `--allow-public-observability` without
  `--pprof` or `upload --prometheus-addr`, on any command
  ([#2316](https://github.com/scttfrdmn/cargoship/issues/2316)).

**From `1` to `2`, and back**
([#2319](https://github.com/scttfrdmn/cargoship/issues/2319);
[Configuration and the command line](/start/upgrading#v0-54-0-configuration-and-the-command-line)):

- `cargoship resume` with an upload ID that can't name a state
  (`../../victim`) exits `2` before it prints anything. `dataset diff --from`
  or `--to` with a date that isn't one, a version below 1 or a selector with a
  path in it exits `2` before it lists anything; one that names no upload or
  version in the listing (`abc`) exits `2` after it
  ([#2392](https://github.com/scttfrdmn/cargoship/issues/2392) for an upload
  ID); a version number it doesn't have (`v99`) still exits `1`. Those that
  exit `2` exited `1`, except a version below 1, which was taken for HEAD.
- An error a command meets as it runs exits `1`, whatever text it quotes. One
  with `accepts `, `unknown command `, `required flag(s) ` or `requires at
  least` in it exited `2`.

**Now exit `0`** where v0.53.0 refused, exit `1`:

- `sync`, `upload --incremental` and a ghostship cycle on a chain with a
  version [held rooted](/reference/glossary#held-rooted), or whose parent's
  manifest is only under `/p/uploads/<id>/`. Each stores a full version that
  continues the dataset
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141),
  [#2486](https://github.com/scttfrdmn/cargoship/issues/2486)). Since v0.58.0
  each refuses such a chain again, exit `1`, in the format floor's terms
  ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)).
- `delete` of an upload stored under `/PREFIX/uploads/<id>/`, which it now
  deletes whole ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141);
  [Prefixes with doubled slashes or dot segments](/start/upgrading#v0-54-0-prefixes-with-doubled-slashes-or-dot-segments)).
- `dataset diff --from` or `--to` with an upload ID while another manifest
  can't be read ([#2392](https://github.com/scttfrdmn/cargoship/issues/2392)).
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
