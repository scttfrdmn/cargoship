# Changelog

All notable changes to CargoShip will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.57.0] - 2026-12-30

**CargoShip is alpha.** v0.58.0 will be an alpha reset (#3111): it removes compatibility code, and
refuses data, state and stores written by v0.57.0 and older, with a message naming the release.
Restore such data with v0.57.0's signed binary. The budget subsystem is frozen while it is
redesigned (#3109), and the manifest format will be redesigned once before beta (#3112).

The fixes from audit 9 (#2999) and docs review 9 (#3000). A key CargoShip doesn't know under
`cost_control`, `security`, `storage` or `cost_control.pricing`, a safeguard key outside its own
section that would set another value than that section reads, and the global budget keys older docs
showed now stop every command, exit 2 (#3022, #3048, #3063, #3072). `balance` refuses a chunk its
manifest names that may be another upload's (#3010, #3079), and a fleet writer that lost its
manifest cache no longer stores a dataset under weaker encryption than its prefix shows (#3001,
#3062). A volume quota counts the uploads in flight (#2947), a budget entry books its storage from
its run's first store (#3011, #3083), and every read of a budget store document is bounded (#3003,
#3067). `dataset prune`, `delete` and a new full version keep the time `--as-of` counts a version
from, in a new manifest field, `not_before` (#3005, #3053); the manifest format stays 2.3. The
accrual ledger gains format 3 entries, written by a balance and by some `budget reconcile` entries,
which v0.54.0 to v0.56.0 refuse. What to do for each change is in the upgrading page's
[v0.57.0 section](https://cargoship.app/start/upgrading#v0-57-0).

### Known issues
Found after the release candidate, by an external formal-assurance review. Each is in v0.56.0 too,
and v0.58.0 fixes them first.
- **A fresh upload whose final manifest write goes unanswered can lose its data** (#3136). When
  every attempt ends in a timeout, a lost response or a 5xx, and reading the key back finds no
  manifest, the run deletes what it stored. But S3 can still store that write afterwards,
  publishing a manifest that names deleted chunks. If `upload` exits 1 saying the final manifest
  wasn't written, run the upload again, and don't rely on the earlier upload.
- **Two runs of one upload at once can delete each other's data** (#3137). Nothing stops two
  `upload --resume` or `resume` runs of the same upload, and one run's failure cleanup can delete
  chunks the other's manifest names. Run one at a time.
- **On an S3-compatible store without conditional writes, manifest writes fall back to plain
  writes** (#3138). On such a store, don't run `balance --execute` or `dataset prune` while another
  command writes to the same dataset. AWS S3 is not affected.
- **`delete` and `dataset prune --keep-last` don't fence a version being published while they run**
  (#3139). Don't run them while an upload or sync builds on a version they remove.
- **A file can span several zstd frames, though the format docs say a file lies within one**
  (#3140). CargoShip's own readers handle it. A third-party reader built from the format docs does
  not.

### Security
- **A safeguard key outside its own section is refused when it would set another value** (#3072,
  #3077). `security.require_encryption`, `storage.kms_key_id` or `sse_encryption`, or
  `cost_control`'s `budget_store_location`, `require_live_pricing`, `upload_history_location` or
  `pricing`, written in or merged into another section, stops every command, exit 2, when the value
  it would set differs from the one its own section reads, its own or else the default. v0.56.0
  only warned, so `aws: {<<: *defaults}` with `require_encryption: true` in the defaults and no
  `security` section uploaded with no KMS key. One at the value read, or that sets nothing, is only
  warned of, and a quoted boolean is compared by its spelling.
- **A key under `cost_control` or `security` that CargoShip doesn't know is refused** (#3048,
  #3052): every command exits 2, naming the key, its line and the keys the section takes, even when
  a read key aliases its value. v0.56.0 named it on stderr and went on, so
  `security.require_encrypton: true` left the writers running with no KMS key, and
  `cost_control.budget_stor_location` left the gate on the default store.
- **A key under `storage` that CargoShip doesn't know is refused too** (#3063, #3077), so a
  misspelled `kms_key_id` no longer leaves uploads on S3's default encryption, nor a misspelled
  `default_storage_class` in `STANDARD`; so are an old plan's `lifecycle_enabled` and
  `replication`. The older user guide's `storage.storage_class` is refused, with the rename, when
  its class isn't the one the writers use. `StorageConfig`'s unread keys are still only warned of.
- **The global budget older docs showed under `cost_control` is refused** (#3063, #3077):
  `enabled`, `max_budget`, `max_volume_gb`, `volume_alert_threshold`, `period_type`,
  `period_start`, `period_end`, `grant_name` and `enable_rollover` stop `upload`, `create upload`,
  `sync`, `resume`, `migrate` and `ghostship run`, exit 2, naming `cargoship budget set` and
  `--ignore-budget`. No release read them, so that budget was never enforced; v0.56.0 only warned.
- **A key under `cost_control.pricing` that nothing reads is refused** (#3022, #3030): every
  command exits 2, naming the key, its line and the keys allowed there, in the section, a discount,
  a price override or `egress_waiver`. v0.56.0 dropped it, so a misspelled `storage_classes`
  applied a discount to every class and the budget gate under-projected. The old discount keys and
  the cost tool's own keys are still only warned of.
- **`balance` refuses a chunk its manifest names that may be another upload's** (#3010, #3079;
  #3033, #3087): one outside the upload's `uploads/<id>/`, read in another upload's root, in or
  beside a nested upload root, or in the bucket root's `uploads/<id>/` (its key before #1637) when
  that root holds anything besides the manifest's chunks. `--execute` exits 1; `--dry-run` prints
  its plan, says `--execute` would be refused, and exits 1. A listing of those roots that fails
  refuses too, and a vacated chunk outside the upload's roots is kept and named. v0.56.0 moved such
  a chunk's files into the upload and deleted it, exit 0.
- **A fleet writer that lost its manifest cache doesn't store a dataset weaker than its prefix
  shows** (#3001, #3060). A write-only writer with no usable cache entry for the watch path (a
  replaced state volume, `--no-manifest-cache`) lists its prefix and reads its plaintext manifests,
  unless its config names a customer key with `encrypt_manifest`. It refuses the cycle, writing
  nothing, when its config would store less than an encrypted manifest stored after every version
  it can read, or than the path's newest version records, and on a plaintext manifest not stored as
  CargoShip stores one; `drop_encryption: true` goes past. v0.56.0 stored the dataset under the
  weaker setting, with only a warning.
- **A fleet writer that can see no version of its watch path is refused `alias/aws/s3`** (#3062,
  #3081), after it loses its manifest cache, where S3 refused it a listing or a manifest read and
  it found neither a version of the path nor an encrypted manifest. The refusal names the grant its
  role lacks; with no key or no `encrypt_manifest` the cycle goes ahead, and the heartbeat says it
  couldn't check. v0.56.0 stored the dataset under `aws/s3`.
- **`profile collect` creates each profile file `0600`** (#3024, #3036), readable by its owner
  only. v0.56.0 created them `0666` less the umask, so others could read a heap profile or trace.

### Fixed: uploads
- **`upload` refuses `--direct-upload-workers` after `--direct-upload-threshold-mb 0`** (#3027,
  #3045), exit 2, unless `--direct-upload`, `--force-direct-upload` or a resume applies; an
  `--incremental` is refused too. v0.56.0 stored every file in chunks and used the workers nowhere.

### Fixed: sync and ghostship
- **A full version records the time `--as-of` counts the version it replaced from** (#3053,
  #3089). `sync --force`, a fleet cycle's full version and an `upload --incremental` in place of a
  chain with a version held rooted store it as `not_before` when it is later than their own, so the
  full version keeps that time however the replaced version is removed. A fleet writer that can't
  list its manifests takes it from its cache entry (`effective_at`, new), and from an entry v0.56.0
  wrote it records a lower bound, which the heartbeat note names. v0.56.0 recorded nothing. Such an
  `upload --incremental` now refuses its full version, exit 1, before it uploads anything, when the
  destination's listing shows, on `--prev-manifest`'s line, a manifest refused as a downgrade, an
  unclaimed seal, or a plaintext copy of the manifest `--prev-manifest` records as encrypted; a
  listing or a read that fails only warns that it records no `not_before`. v0.56.0 read none of the
  destination's manifests there, and stored the full version, exit 0.

### Fixed: delete, prune, balance and scuttle
- **`dataset prune` keeps the time `--as-of` counts a kept version from** (#3005, #3035) when it
  removes the version that one continues. A compaction records it in `newest_created_at`, and a kept
  full version is stored again with `not_before`, shown as a `Stamp:` line in the plan, in a dry run
  too. A stamp it can't store refuses the prune, exit 1, before any delete. v0.56.0 let such a
  version count from its own clock, so a date before the removed version took it.
- **`delete` keeps the `--as-of` time of a full version that replaced what it deletes** (#3053,
  #3076), storing it again with `not_before`, shown as a `Stamp:` line, in a dry run too. Where it
  can't (an encrypted manifest, a key from before v0.44.0, a manifest changed since it was read, a
  HEAD or a write that fails), it refuses, exit 1, unless the new `--allow-undated-replacement`,
  which deletes as v0.56.0 did and names each version it leaves undated. A dry run checks all of
  this but the write.
- **`delete`'s rooted-read refusals say to dry-run first once the reads are granted** (#2994,
  #3037), and that `Will delete upload: <id>` in that plan means the upload is complete; `delete
  --help` says the same. v0.56.0 named only the grants, after which a retry with `--yes` deleted a
  completed upload.
- **`delete` writes each upload ID and key it read from S3 on the line that names it** (#3054,
  #3068): on a terminal and in its errors, a newline or tab shows as `\n` or `\t`, in the dependency
  guard's report, the `Kept:`, copy and live-writer lines, the refusals' rows and the keys S3
  didn't delete, in `dataset prune` and `ghostship scuttle` too. v0.56.0 started a line for it.

### Fixed: restore and the other readers
- **In a forked dataset, `--as-of` and `--version N` follow the latest version's line across a
  full version** (#3007, #3029), to the version it records it replaced, in `restore`, `browse` and
  `dataset diff`. v0.56.0 ended the line there: a date before it took the other branch's version,
  and `--version N` refused a number both branches hold, exit 1.
- **Restore jobs are saved atomically, and a job file that can't be read is named** (#3006,
  #3039): `restore jobs list` shows it as `unreadable`, `check` counts it as failed and `clean`
  leaves it, each exiting 1. v0.56.0 left such a file out and exited 0, though it may track a
  billed Glacier retrieval.
- **On a terminal, `restore`, `download`, `restore jobs list` and `verify --deep` keep each name on
  its row** (#3008, #3043): a newline or tab shows as `\n` or `\t` in their lists of names, in
  `browse` and `restore jobs download` too. v0.56.0 started a row for it. Piped stdout is unchanged.
- **`restore` refuses an empty mode** (#3027, #3043), exit 2, before any AWS call and before it
  creates the output directory: `--file ""`, `--hash ""`, `--git-commit ""` or `--dvc-stage ""`.
  v0.56.0 created the directory and exited 1 for an empty `--file`, and ignored another empty mode
  given beside a mode.
- **`verify --deep` of a direct upload finds each object's files once** (#3009, #3041), so its
  time grows with the number of files, not their square: 100,000 files take about 0.3 s, where
  v0.56.0 hadn't finished in 20 s. What it reports is unchanged.

### Fixed: budgets and cost
- **A volume quota counts the uploads in flight, as a cost budget does** (#2947, #2991; #2989).
  Each gate a volume quota applies to reserves the upload at its files' size and counts the other
  gates' reservations; the refusal adds `reserved_volume=` and names each left reservation, and
  `budget status` adds a `Reserved:` line. v0.56.0 counted only the records, so two uploads at once
  could each fit a quota and together go over it. Where only a volume quota applies, a reservations
  file that can't be read, used or written refuses the gate, exit 1, with `the volume quota can't be
  enforced`, as it does for a cost budget; v0.56.0 read no reservations for a volume quota.
- **A budget entry books its storage from its run's first store, not its record** (#3011, #3061;
  #3083, #3093): for `upload`, `sync`, `resume`, `create upload`, `migrate`, each `ghostship run`
  cycle and `balance --execute`. The minimum storage duration and the requests still count from the
  record. v0.56.0 booked from the record, so a window holding part of a long run was low.
- **A budget store document over 256 MiB is refused unread** (#3003, #3056; #3067, #3069): the
  budgets, the accrual ledger, its listing record, the reservations, the upload history and the
  alert cooldowns, local or in S3. The writers and `budget` commands exit 1 on one, and `cost
  history` on such a history; `upload` warns and records no history. v0.56.0 read each whole, so a
  multi-GB object planted in the store could exhaust a gate's memory.
- **An amount is over its budget or quota only by more than float rounding** (#3066, #3078), in
  every gate, `budget status`, the alerts and the warnings: so $0.10 recorded plus a $0.20 upload
  passes a $0.30 budget, which v0.56.0 refused, exit 1. An amount that isn't finite counts as over,
  and its refusal says the budget can't be judged.
- **`budget status` says when the gate's reservations can't be read** (#3025, #3014; #3051): it
  starts `⚠️  RESERVATIONS UNREADABLE`, each limit reads `UNKNOWN` (`reservations_unreadable` in
  `--json`), and it exits 1 where a limit applies. v0.56.0 printed `✅ OK`, exit 0, while every gate
  refused. Reservations are listed under the limit that counts them.
- **A reservation dated past what a gate writes is named, with its date and its release** (#3002,
  #3058), in the gate's notes, its refusals and `budget status` (`dated_beyond` in `--json`), and
  is still counted. v0.56.0 counted it until its date, however far ahead, and said only to retry
  then.
- **No left reservation says to resume an upload whose resume state is gone** (#3004, #3046):
  after a fallback resume's cleanup or a `resume clean`, its advice gives the check, the delete and
  the release. `resume clean` keeps every state, exit 1, when it can't mark their reservations, and
  keeps one a run on this machine holds. v0.56.0 removed them, exit 0.
- **Reservation advice gives each way on with its check first** (#3013, #2993, #3021, #3027;
  #3059; #3067, #3069): a completed upload's left reservation gives `budget reconcile … --adopt`'s
  dry run, and what it must report, before `--apply` and the release; a reservation that can't be
  counted says `delete`'s dry run tells a completed upload from an interrupted one; and a resumable
  run's own warning has you check `delete --dry-run` before you delete. Refusals give their amounts
  at one precision, and `budget release ''` is a usage error, exit 2, where v0.56.0 exited 1.
- **A ghostship cycle's budget gate gives up on its read of the store after 2 minutes, or at a stop
  signal** (#2987, #3090), and the cycle is refused. In v0.56.0 a store that never answered held
  the agent past SIGTERM.
- **`create upload`'s cost record, and that of an upload a `--resume` finds completed, are
  bounded** (#2992, #3090): an `s3://` store's calls give up after 2 minutes with `cost tracking
  failed`, leaving the reservation, and the run names the `budget reconcile … --adopt` and `budget
  release` commands. v0.56.0 hung after the upload, printing nothing.
- **A ghostship cycle whose cost record gave up ends its reservation within 10 s of the record's
  end** (#3028, #3050; #3049), against an `s3://` store that stopped answering; v0.56.0 waited 30 s
  for its mark and 30 s for its leave. A write cut short leaves the reservation counted, and the log
  names `budget release`.
- **A budget store save that other writers keep beating retries for a set time, not 8 attempts**
  (#3096, #3097): 30 s, and at least 8 attempts, logging once after 5 s that the store is busy.
  v0.56.0 gave up after about 1 to 2 s, so 16 or more uploads finishing at once on one store could
  fail to record their cost.
- **`budget reconcile` opens each entry it dates before its snapshot at the snapshot** (#3065,
  #3088): an adoption dated from its first sighting, a move dated by its copy or `--moved-at`, and
  an `--attribute` entry, so `--min-age`, a deletion's date and the minimum storage duration count
  from the snapshot. v0.56.0 could close such an entry as gone within `--min-age`. `budget entry
  close` and `reattribute` refuse an `--at` before that snapshot, exit 2. Settlement keeps the
  early-deletion charge of a deletion dated before its entry's record, which v0.56.0 dropped.
- **A run stopped in its first chunk says it may have stored data, at its own URL** (#3018,
  #3047). Every gate records the upload's location in its reservation, so the run's warning,
  `budget status` and every refusal name the run's own URL, a killed run's included, and a run whose
  writes S3 never confirmed as a stored chunk or file says it *may have* stored data. For that
  reservation only, once its run left it, the ways on release it when `delete --dry-run` at that URL
  finds nothing, and again 15 minutes after the run stopped. v0.56.0 said it "stored data" at
  `s3://BUCKET/PREFIX`, and took a dry run that found nothing to mean the URL was wrong.
- **A run of an upload to another location doesn't replace the reservation its earlier run left**
  (#3018, #3047): both are counted, each names its own location, and their ways on give
  `budget release` with the reservation's own ID. `budget release UPLOAD_ID` warns on stderr when
  it removes two or more of the upload's reservations at different locations, or one of them with
  none. v0.56.0's gate replaced any left reservation of the upload; a v0.57.0 gate still replaces
  one that records no location, as every one v0.56.0 left does.
- **`resume` refuses a local state that names no bucket** (#3018, #3047), exit 1, once the state is
  loaded, before its budget gate and any S3 call; only a damaged or edited state names none. v0.56.0
  went through the gate and failed at its first S3 call.

### Fixed: the CLI
- **A word after the deprecated `--profile` is refused on a command with no AWS `--profile`**
  (#3023, #3032), exit 2, before anything runs, with the advice to use `AWS_PROFILE` or
  `--cpu-profile`. v0.56.0 took the word as an argument, so `download s3://B/P --profile prod`
  downloaded into `./prod` with the default credentials, and `create upload … --profile prod`
  uploaded `./prod` as a second source.
- **`profile collect` exits 1 when a profile it was asked for fails** (#3024, #3036), naming each
  with its reason, and keeps no file for it, a CPU profile or trace cut short by a failed write
  included. v0.56.0 logged the failure and exited 0, leaving an empty or truncated file.
- **An explicit `=false` beside its mutually exclusive flag is taken** (#3026, #3040):
  `verify --quick=false --deep`, `balance --execute=false --dry-run`,
  `create upload --cleanup-on-failure=false --no-cleanup`, and `--overwrite`/`--skip-existing` on
  `restore`, `download`, `browse` and `restore jobs`. v0.56.0 refused them, exit 2. Two flags that
  each ask are still refused, now with `--quick and --deep can't be used together; give one`.
- **The bare `cost` refuses `--json` and `--region`** (#3027, #3045), exit 2, naming a subcommand;
  v0.56.0 printed its help, exit 0. Its help's budget example is now `cost budget status`.
- **`magika.batch_size` takes only a whole number of 0 or more** (#3027, #3045, #3092): a
  fraction, a quoted number, a boolean or a negative value stops every command, exit 2. v0.56.0
  read `1.5` as 1, `"100"` as 100, `true` as 1 and `-1` as the default. `config --show` gives the
  batch size used, 100 for 0, where v0.56.0 gave the value set.
- **`config --show` and `config --validate` of a `--file` no other command reads say so** (#3027,
  #3045): `only config refuses --file PATH`, where v0.56.0 said every command but `config --edit`
  refused to run with it.
- **The warning for a skipped `./.cargoship.yaml` names every setting to check** (#3020, #3042),
  `storage.default_storage_class` and `storage.sse_encryption` among them, which v0.56.0 left out.
- **A source holding only a restore's temporary files is refused with all four of their forms
  named** (#3019, #3042), the temporary file's and the three probes'; v0.56.0 named only the first.
- **A chain's errors and the lists of unreadable manifests keep each ID on its line** (#3071,
  #3073): the `resolve chain: …` errors, and those lists in `balance`, `dataset prune`, `list` and
  `versions`, `restore`, `browse`, `dataset diff` and `lifecycle`'s tagging, escape a newline, tab
  or control character. v0.56.0 started a line for it.

### Changed
- **A manifest can record `not_before`** (#3005, #3035; #3053, #3076, #3089), the time `--as-of`
  counts the version from when it is later than its own; the format stays 2.3. The fleet manifest
  cache records `effective_at` (#3089).
- **The accrual ledger gains format 3 entries** (#3011, #3061; #3083, #3093; #3065, #3088),
  written by a balance, by `budget reconcile`'s adoptions dated by their objects or first sighting,
  its moves and `--attribute` entries, and by a re-attribute of an entry a reconcile or balance
  opened. v0.54.0 to v0.56.0 refuse a ledger that holds one, and then refuse uploads under a cost
  budget, exit 1; v0.52.x and v0.53.0 also refuse this release's format 2 upload entries. Upgrade
  every machine that shares a budget store first.
- **The fleet writer policy may read the bucket's default encryption** (#3064, #3080): the policy
  `ghostship init` (with `--mint` too) and `ghostship iam-policy` emit grants
  `s3:GetEncryptionConfiguration` on the bucket, in a new `WriterBucketEncryptionRead` statement,
  so a writer with no `kms_key_id` that lost its cache can show the bucket's default is the
  dataset's key. A writer keeps its old policy until it is applied again.
- **Go API:** `restore.Store.NewJob` takes a `fill` argument, and `List`, `Load` and
  `CleanCompleted` return a `*restore.UnreadableJobsError` for a job file they can't read (#3039).

### Added
- **`delete --allow-undated-replacement`** (#3053, #3076) deletes as v0.56.0 did where `delete`
  can't keep a replacing full version's `--as-of` time, naming each version it leaves undated.

### Documentation
- **Docs review 9** (#3000): the nested-upload and rooted refusals, budget reservations (a run
  stopped in its first chunk), the fleet cost record's bound, and v0.56.0's `aws/s3` and fsync
  guarantees on the pages a reader opens (#3016, #3034); `config --validate`'s report of a skipped
  file, the probe names, the `aws/s3` sync refusal, the rooted delete refusal and reservations in
  the glossary, the `budget status` sample, recovery and security pages (#2997, #3017, #3038); and
  Check once rows for #2988 and #2936, and for four older fixes a widened release-prep grep found
  (#3015, #3031).
- **v0.56.0's real-AWS report row** in the verification report (#2998).

### Testing
- **`pkg/s3optimization`'s unit tests no longer send requests to S3** (#3074, #3075). Their client
  goes to a local server that answers S3's 403 and dials nothing else; v0.56.0's sent GETs and PUTs
  to a bucket named `test-bucket` that someone else owns. A new guard in `internal/testenv` fails a
  test S3 client built with no endpoint of its own.
- **Flaky tests fixed:** a record's end bound gives a slow runner's local store 2 s (#3055, #3057),
  and the group-bound test tells the bounds apart by their bound, not the wall clock (#3101,
  #3102); the ledger trim's concurrent writers can't run out of save attempts (#3091, #3095); the
  signal-during-reload test signals from the read that counts a load (#3050, #3082); and the #1965
  state-directory tests lock the directory only once the cycle's state is saved (#3098, #3103).

### Dependencies
- **`klauspost/compress` 1.21.0** (#3086, #3094), with `--compression-level` 18 and up kept at
  the library's best level, as before; unpinned, 1.21.0 would send them to its new ultra level, 5
  to 40 times slower and about 100 MB for each encoder. What each level writes is unchanged.
- **Go modules** (#3084): grpc 1.86.0, `x/net` 0.65.0 with `x/crypto` 0.61.0, grpc-gateway
  2.35.0, mapstructure 2.6.0, objx 0.9.0, `modernc.org/libc` 1.83.3 and otlp 1.12.0, with the
  genproto pins they need. The AWS SDK and smithy-go bumps (#2968, #2969), which move S3's requests
  onto smithy-go's new schema serialization, are held for a real-AWS check.

## [0.56.0] - 2026-12-29

The fixes from audit 8 (#2875) and docs review 8 (#2876). A cost budget is a cap across every
process and machine that shares its budget store: each gate reserves what it lets through, so
uploads in flight count, and the new `cargoship budget release` removes a reservation a stopped run
left (#2880). `delete` and `dataset prune` refuse, exit 1, to delete over an upload stored inside
the roots they delete from, unless the new `--allow-nested-uploads` (#2877, #2935, #2964), and
`delete` refuses an upload that looks interrupted, or has no manifest, when its final manifest may
be under `/PREFIX/uploads/<id>/`, where S3 won't let it read or list, and a release before v0.51.0
may have begun it (#2988). `sync`, `upload --incremental` and a fleet cycle refuse to store a
customer-key dataset's next version under the AWS managed key `aws/s3`, and a pulled fleet config
that moves to it needs `allow_scope_expansion` (#2884, #2936). `config --edit` runs `$VISUAL` or
`$EDITOR` with its arguments, as git does, and on Unix with only the absolute entries of `PATH`
(#2892). The local state files v0.55.0 replaced by a rename without a sync, the manifest cache and
the budget store among them, are synced first, so a power loss leaves them whole (#2959). On a
terminal, a newline or tab in a listed name or key stays on its row (#2879, #2938). CPU profiling is
the new `--cpu-profile`, and the global `--profile` a deprecated alias for it (#2722). Flags and
config values that were dropped or misread are refused as usage errors, or read as documented
(#2881, #2889, #2890, #2891, #2893, #2894, #2895, #2940, #2948, #2958). The manifest format stays
2.3, and the budget store keeps its formats, with a new reservations file beside its ledger that
releases before v0.56.0 neither read nor write (#2880); this release reads a stored budget note that
v0.55.0 found corrupt, and writes only notes v0.55.0 reads (#2941).

### Upgrade notes
What to do for each change is on the upgrading page (`docs/start/upgrading.md`), in its v0.56.0
section.
- **`delete` and `dataset prune` refuse over an upload stored inside the roots they delete from**
  (#2877, #2935, #2964): exit 1, deleting nothing, in a dry run too. The refusal names each upload
  root nested in one of the command's own (`PREFIX/uploads/<id>/…/uploads/<other>/`) that holds a
  `manifest.*` object, a chunk under `shard-N/`, a file under `files/` or, for `delete`, a multipart
  upload, where something the command would delete or abort is in that root or beside it. The
  refusal gives three checks for each root (#2982), the first ten, each in the spelling the root's
  keys use: `cargoship list s3://BUCKET/<root>`, `aws s3 ls --recursive s3://BUCKET/<root>/` and
  `aws s3api list-multipart-uploads --bucket BUCKET --prefix <root>/`. Run all three. `list` reads
  only a final manifest, so a root it can't read may still hold an upload, an interrupted or
  still-running one: a direct upload or a `sync --writer-id` run that has saved no manifest yet, or
  a chunked upload with only a partial manifest. `aws s3 ls` shows what the root holds and when
  each object was written, but no multipart upload that hasn't completed, as a running upload's
  chunk or large file is until it is stored: `list-multipart-uploads` lists those, and when each
  began. CloudTrail's `PutObject` and `CreateMultipartUpload` events say who wrote them. If
  anything there is recent, an object or a multipart upload, wait, then check again. Pass
  `--allow-nested-uploads`, which deletes as v0.55.0 did, only once you are sure that nothing
  stored there is wanted. The inner upload's budget entries then close only in a budget store here
  that records them at that location: run `cargoship budget reconcile` with any other store that
  tracks it.
- **Some of those refusals are false**, and each says how to tell who wrote the file it names (`aws
  s3api head-object`, or CloudTrail's `PutObject` events): a direct upload or version of a tree
  that itself holds a file named `manifest.*`, or one under a `shard-` directory, in an
  `uploads/<x>/` directory, such as a web site's `uploads/x/manifest.json`; a `delete` of an
  interrupted direct upload of a tree that holds `uploads/<x>/files/`, for a file it stored there
  after its last partial manifest, or for each such file where the upload has no manifest or its
  partial manifest can't be read (`--allow-unreadable`); and a direct upload or version from
  v0.31.0 to v0.43.x whose tree holds `uploads/<x>/files/`. The refusal names at most one file for
  each root, and three in all, and the flag deletes every file in the root. So pass
  `--allow-nested-uploads` only once your own upload wrote every file in that root that no manifest
  of it names, its `files/` included: `aws s3 ls --recursive` of the root lists them, with when each
  was written, and CloudTrail's `PutObject` events say who wrote them.
- **`delete` refuses an interrupted upload, or one with no manifest, where it can't look under
  `/PREFIX/uploads/<id>/`** (#2988): exit 1, deleting nothing, in a dry run too. That is where S3
  refuses its read of a final manifest of the upload there (or under `/PREFIX//uploads/<id>/`) and
  the listing there, as it refuses a role whose `s3:GetObject` covers only `PREFIX/*` and whose
  `s3:ListBucket` covers only the prefix `PREFIX/`, and the upload may be one a release before
  v0.51.0 began: its ID isn't in the shape each release since makes, a date and 16 hex digits (each
  before made 8), or a version under `PREFIX/uploads/`, or its own partial manifest, records the
  prefix `/PREFIX` or a manifest format before 2.3. An upload with no manifest whose objects or
  multipart uploads there S3 won't list is refused on the same terms. Allow `s3:GetObject` on
  `arn:aws:s3:::BUCKET//PREFIX/uploads/*` (and `arn:aws:s3:::BUCKET//PREFIX//uploads/*` when the
  refusal names `/PREFIX//uploads/<id>/`), and `s3:ListBucket` on the prefix the refusal names
  (`s3:ListBucketMultipartUploads` on the bucket, for the multipart uploads); no flag overrides it.
  Then run delete again, as a dry run first. If it says `Will delete upload: <id>`, it read the
  upload's final manifest under `/PREFIX/uploads/<id>/`: the upload is complete, and a version built
  on it may be there too, so don't delete it unless you mean to remove that completed upload. Only
  `Will delete interrupted upload:` or `Will delete upload with no manifest:` is of one that didn't
  complete. A role that may list there but not read there is refused with `its manifest is at …`.
  An upload a release since v0.51.0 began, in a dataset only such releases wrote, deletes as in
  v0.55.0. The ID can't tell an upload a release before v0.51.0 began under an ID given by hand in
  the shape since (`create upload --resume --upload-id` with no saved progress, or a program that
  set its ID): for one you began so under `/PREFIX`, check `/PREFIX/uploads/<id>/` yourself before
  you delete it.
- **A cost budget counts the uploads in flight** (#2880): an upload, sync, resume, `create upload`,
  `migrate` or ghostship cycle gated while another is in flight counts that one, and may be refused
  where v0.55.0 let both through. Update every machine that shares a budget store: v0.55.0 neither
  reserves its uploads nor counts others', though it keeps working. The reservations are a new file,
  `accrual/v1/reservations.json` on an S3 store, under the `accrual/*` permissions it already needs,
  or `budgets.reservations.json` beside a local store. A run that stops after it stored data that no
  record counts leaves its reservation for 7 days, and says so on stderr with the way on. Resume the
  upload, which records it. For a completed upload whose record failed, run
  `cargoship budget reconcile PROJECT --location s3://BUCKET/PREFIX --adopt` as a dry run, check
  that it reports the upload `adopted` and nothing you don't expect, run it again with `--apply`,
  then `cargoship budget release <upload-id>`. To delete what it stored instead, or where no resume
  can finish it, first check that it is your stopped run's: its own warning named the upload, or
  `budget status` shows that run's host and when it stopped. The ID and location a refusal names
  come from the shared budget store. Then run
  `cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id> --dry-run`, which reads the upload as the
  delete would. `Will delete upload: <upload-id>` means it read a final manifest, so the upload
  completed: don't delete it; ask whoever stored it, or record it with `budget reconcile --adopt`,
  dry run first. Only `Will delete interrupted upload:` or `Will delete upload with no manifest:` is
  of one that didn't complete, and a dry run that fails can't tell: find out why with the uploader's
  key or credentials. A dry run that says `⛔ This delete would be REFUSED` says why; for an upload
  written to in the last few minutes, wait, and run it again. Stop at any line it marks ⚠️ but
  its `Will delete` line. Run `budget release` only once that dry run listed the upload's objects
  and, after the delete, a second one of the same URL says
  `nothing else is stored under its uploads/<upload-id>/; check the upload ID and the prefix`. If
  the first already says so, the URL is wrong or the upload is stored elsewhere: don't release. A
  failed ghostship cycle's objects stay in S3, and the writer's later cycles keep its reservation
  counted. While the writer holds the cycle's resume state, which `cargoship fleet status` counts
  under HELD, `cargoship resume <upload-id>` there, with the agent stopped, finishes and records it.
  Once the agent retires the state, `fleet status --json` names the upload among the writer's
  `unfinished_uploads`: check that it is there, then delete it as above, with credentials that can,
  as the writer's can't.
- **CPU profiling is the global `--cpu-profile`** (#2722). The global `--profile` still turns it
  on, hidden from the help, and prints on stderr `Flag --profile has been deprecated, use
  --cpu-profile; for an AWS profile, set AWS_PROFILE or use the command's own --profile`; it is to
  be removed in a later release. Replace `cargoship --profile <command>` with `cargoship
  --cpu-profile <command>` in scripts. On the nine commands with an AWS `--profile` of their own
  (`access-check`, `analyze`, `balance`, `dashboard`, `fleet lock-status`, `fleet monitor`, `fleet
  status`, `ghostship init` and `ghostship scuttle`), `--profile` names the AWS profile, as before.
- **`config --show` prints only the keys the commands read, under the file's key names** (#2896),
  in `--format json` too, where v0.55.0 used Go's field names (`AWS`, `KMSKeyID`). A script that
  reads it must use the file's names (`aws`, `kms_key_id`), and expect no `upload`, `metrics`,
  `logging` or `cargohold` section; `aws.secret_access_key` and `aws.session_token` aren't shown.
- **`config --edit` reads `$VISUAL` before `$EDITOR`** (#2892), and runs either with its arguments.
  To keep `EDITOR`'s editor, unset `VISUAL` or make it the same. Quote a program path that has a
  space when you give it arguments (`EDITOR='"/path/my editor" -w'`). On Unix the editor runs with
  the absolute entries of `PATH` only, or `/usr/bin:/bin` if there are none: name any directory it
  needs by its absolute path. On Windows, where the editor is a `.cmd` or `.bat` file (`code` runs
  `code.cmd`) and the config file's path holds one of `&`, `|`, `<`, `>`, `^`, `%`, `!`, `"`, `(`
  or `)`, set `VISUAL` or `EDITOR` to the editor's `.exe`.
- **Local state files v0.55.0 didn't sync are synced before they replace the old one** (#2959),
  among them the manifest cache, the local budget store, resume state and the incremental hash
  cache, and so is their directory after. A failed sync of the temp file now fails the write, where
  v0.55.0 went on without it; a filesystem that can't sync at all is no error. If a write now fails
  on such a sync, move the state directory (`~/.cargoship`, or a fleet container's
  `cargoship-state` volume) to a filesystem that can make a write durable.
- **Fleet configs and `aws/s3`** (#2884, #2936). A pulled config that moves `s3_config.kms_key_id`
  from a customer managed key to `alias/aws/s3` needs `allow_scope_expansion: true`, as a removed
  key does, and `ghostship validate-config --baseline` reports it as `WIDENS-SCOPE` (`--strict`
  fails). `validate-config` warns of `aws/s3` on its own, and with `encrypt_manifest: true` it is an
  error, which `sign-config` and the agent refuse. A refused config leaves the agent on its last
  good config, with the refusal in the heartbeat's `config_error`. If the move is meant, set
  `allow_scope_expansion: true` and sign the config again; otherwise keep the customer managed key.
- **New exit 2s:** `upload --force-restart --resume` (#2894); `upload`'s `--direct-upload-workers`
  or `--direct-upload-threshold-mb` where direct mode can't apply (#2895); `download --files ""`,
  `--pattern ""` and a `--files` list with an empty path (#2891); `--writer-id ""` while
  `CARGOSHIP_WRITER_ID` is set, on `upload`, `sync`, `ghostship init`, `ghostship iam-policy` and
  `ghostship run` (#2890); `cost estimate --size` of zero or less, `NaN`, `Inf`, under one byte or
  of 2^63 bytes or more (#2881), and a `benchmark --size` that isn't finite or is over `1TB`
  (#2948); `cost budget --json`, `cost budget entry --json` and `create upload --cleanup-on-failure
  --no-cleanup` (#2958); a quoted value, a number, an empty value, or `t`, `T`, `f` or `F`, for a
  `magika` boolean in the config file, on every command (#2889); and `sync` or
  `upload --incremental` that would store a customer-key dataset's next version under `aws/s3`,
  which a ghostship cycle refuses too (#2936).
- **New exit 1s:** `delete` and `dataset prune` over a nested upload (above); `delete` of an
  interrupted upload, or one with no manifest, where S3 won't let it read or list under
  `/PREFIX/uploads/<id>/` and a release before v0.51.0 may have begun it (#2988);
  `ghostship validate-config` and `sign-config` of a config that names `aws/s3` with
  `encrypt_manifest`, and `validate-config --strict` of one that names it or moves to it (#2884,
  #2936); and, on Windows, `config --edit` with a `.cmd` or `.bat` editor on a config path `cmd.exe`
  would misread (#2892).
- **Exit 0 where it was 2:** `cost report --text=false`; `config --generate` with `--show=false`,
  `--validate=false`, `--validate-detailed=false` or `--edit=false`; `alerts configure <channel>`
  given another channel's flag at its default, such as `--smtp-use-tls` (#2893); `--shard-strategy`
  in any case, such as `HASH` (#2958); and a config file with `yes`, `no`, `on` or `off` (or `y` or
  `n`) for a `magika` boolean (#2889), or a value tagged `!!bool` in a YAML 1.1 spelling, such as
  `!!bool off`, in any key (#2940). Such a file is now read whole: a
  `security.require_encryption: !!bool on` in it is enforced.
- **Output:** on a terminal, the rows that list names or keys show a newline or tab in one as `\n`
  or `\t` (#2879, #2938); piped stdout and `--json` are unchanged. `config --validate` counts each
  config file the search found and didn't read as a warning, and starts its report with a
  `Config File:` section (#2897). The skip warning for a `./.cargoship.yaml` says to check its
  settings before the `chmod` or move it gives (#2898). `dataset diff` lists a file it can't compare
  by a checksum, stored again at the same size, as modified, unverified, in `--json`'s `modified`
  too, and the summary line adds their count, `~N modified (M unverified)` (#2887). `upload` warns
  on stderr, under `--quiet` too, of a tuning flag the mode it keeps leaves unused (#2937). A
  refused budget `--note` names its character by code point (#2941). A budget refusal counts the
  uploads in flight as a term of its own and names each reservation a stopped run left, and
  `budget status` lists the reservations under a new `Reserved:` line, and in `--json`'s
  `reservations` (#2880). Each `Not listed:`, `Not looked at:`, `Not deleted:` and `Not aborted:`
  line of `delete`'s and `dataset prune`'s plan and result starts `⚠️ ` in place of three
  spaces, and so does each `Kept:` line of what may be the upload's own (at an earlier release's
  keys, files a prune before v0.52.0 merged, copies, or objects under the prefix with its `//`, `.`
  or `..` collapsed) and the `Kept, pre-v0.44.0:` line of an upload's or a resume's summary; a
  `Kept:` line of what other uploads name is unchanged (#2988). Where `delete` couldn't list
  `/PREFIX/uploads/<id>/` of an upload whose ID has the shape releases since v0.51.0 make, v0.55.0's
  warning `⚠️  Upload … has no manifest, and S3 refused the listing of …` and its
  `Not looked at:` line beside the result are each a `Rooted roots:` note (#2988). A script that
  matches these texts should match the new ones, and a marked line by its label alone.

### Security
- **`delete` refuses over an upload stored inside its root** (#2877, #2964). Where an object it
  would delete, or a multipart upload it would abort, is in an upload root nested in one of its own
  roots (`uploads/<id>/` below it, in any spelling, its rooted `/PREFIX/` root included), or beside
  one, under the prefix the inner upload was stored under, it exits 1, in a dry run too, deletes
  nothing and names each such root. A root is nested when it holds what CargoShip writes in an
  upload's root: an object named `manifest.*` directly in it, a chunk under a `shard-` directory, a
  file under its `files/`, as a direct upload stores before its first manifest (unless the root is
  in a direct upload's own `files/` and its manifest names the file), or a multipart upload. Roots
  are matched with `//`, `.` and `..` collapsed too, as a direct upload before v0.52.0 stored its
  files, and it looks again just before it deletes. v0.55.0 deleted the inner upload whole, its
  manifest too, aborted its stale multipart uploads and exited 0, for a complete, an interrupted
  (`--allow-unreadable` too) or a manifest-less outer upload. `--allow-nested-uploads`, new on
  `delete`, deletes as v0.55.0 did.
- **`dataset prune` refuses over an upload stored inside a pruned version's root** (#2935, #2964),
  by the same rule, before it changes anything, in a dry run too, and again just before it deletes;
  it takes no multipart upload as a mark, since it aborts none. v0.55.0 judged only the objects
  outside the pruned versions' own roots, so a version planted or altered with `s3:PutObject` alone
  could have it delete an upload stored inside one, or the data a dataset compacted there still
  reads, and exit 0. A dry run that can't list those roots says so and exits 0; the prune then
  refuses. `--allow-nested-uploads`, new on prune, prunes as v0.55.0 did.
- **A customer-key dataset's next version isn't stored under the AWS managed key** (#2936). `sync`
  and `upload --incremental` refuse, exit 2, and a ghostship cycle refuses too, to write it under
  `alias/aws/s3` or its alias ARN, which every principal in the account may use through S3, so that
  `s3:GetObject` alone would read it, where the version it builds on records its data under another
  key. v0.55.0 stored it there. The way past is a full version: `sync --force`, an upload without
  `--incremental`, or `drop_encryption: true` on the watch path. Where that version records the key
  ARN of `aws/s3` itself, which only KMS can tell from another key's, it is refused too: give that
  ARN again. `ghostship validate-config` warns of `kms_key_id: alias/aws/s3` (`--strict` fails),
  and with `encrypt_manifest: true`, where every cycle would fail to seal its manifest, it is an
  error, which `sign-config` and the agent refuse.
- **A pulled fleet config's move to the AWS managed key is a scope widening** (#2884). `ghostship
  validate-config --baseline` reports a move of `s3_config.kms_key_id` from a customer managed key
  to `alias/aws/s3` or its alias ARN as `WIDENS-SCOPE` (`--strict` fails), and an agent refuses such
  a config unless it sets `allow_scope_expansion: true`, as it refuses a removed key. It refuses one
  too after a config that named no key, where it stored under its own `--kms-key-id` or
  `storage.kms_key_id` (a customer managed key), which `validate-config` can't see. A key of only
  spaces is no key, as the cycles already took it. v0.55.0 took the move for a rotation and adopted
  it.
- **`config --edit` runs nothing from the current directory through `PATH`** (#2892). On Unix the
  editor is looked up, and runs, with the absolute entries of `PATH` only, or `/usr/bin:/bin` where
  there are none, and a note on stderr names the entries dropped, so neither `/bin/sh` nor anything
  the editor starts (`env`, `nice`, a script) reaches a program there; v0.55.0 passed `PATH` on as
  it was. A value with shell syntax, such as `~/bin/vim`, runs through `/bin/sh`, which expands it;
  v0.55.0 took it for a path under the current directory, and ran a file planted there under that
  name. On Windows, an editor that is a `.cmd` or `.bat` file isn't run, exit 1, on a config path
  holding a character `cmd.exe` reads as its own (`&`, `|`, `<`, `>`, `^`, `%`, `!`, `"`, `(`, `)`);
  v0.55.0 ran it, and `cmd.exe` opened another file and ran the rest of the path as a command.
- **On a terminal, a name or key holding a newline or tab stays on its row** (#2879, #2938). `list`,
  `info`, `dataset diff`, the archive shell's `ls`, `find`, `stage` and `stat`, the lists of keys
  `delete` and `dataset prune` print and ask you to approve, the warning of a dataset whose files
  don't share one source root, the note of files under two spellings of a Windows root, and a
  restore dry run's list of the copies it leaves out show it as `\n` or `\t`, on stderr always and
  on stdout when it is a terminal. In v0.55.0 it started a row of its own, which a manifest planted
  under the prefix could use to pass for another file or key. Piped stdout and `--json` are
  unchanged.
- **The warning for a `./.cargoship.yaml` the search skips says to check it first** (#2898): its
  AWS profile and region, `storage.kms_key_id`, `security.*`, `magika.binary_path` and
  `cost_control.*` settings, which anyone who could write to it may have changed, before the `chmod
  o-w`, `chmod g-w` or move it gives. `config --edit`'s note on a file it saved that the search
  will skip says the same. v0.55.0 gave only the `chmod` or the move.

### Fixed: uploads
- **`upload` refuses a direct-mode tuning flag where it can't apply** (#2895), exit 2, before any
  request: `--direct-upload-workers N` or `--direct-upload-threshold-mb N` with
  `--direct-upload=false`, with `--encrypt-manifest`, or beside a chunk-shaping flag without
  `--incremental`, and `--direct-upload-threshold-mb N` with `--direct-upload` or
  `--force-direct-upload`. A value of 0 is still taken. v0.55.0 accepted them and ignored them.
- **`upload` warns when the mode it keeps leaves a tuning flag unused** (#2937). Where
  `--incremental` keeps its dataset's transfer mode, or a resume the upload's, it names on stderr,
  under `--quiet` too, each `--direct-upload-threshold-mb` or `--direct-upload-workers` it doesn't
  use, and goes on. v0.55.0 dropped them without a word.
- **`upload --force-restart --resume` is refused** (#2894), exit 2. v0.55.0 dropped `--resume` and
  started a new upload, leaving the interrupted one's chunks and resume state in place, still
  billed. An explicit `=false` of either flag is still taken.
- **An explicit `--writer-id ""` while `CARGOSHIP_WRITER_ID` is set is refused** (#2890), exit 2, by
  `upload`, `sync`, `ghostship init`, `ghostship iam-policy` and `ghostship run` in every mode, with
  a message naming both. v0.55.0 let the variable fill in the empty flag, whose help says "empty =
  single-writer layout", and stored the data under `writers/<id>/` with no word. With the variable
  unset, `--writer-id ""` is the single-writer layout, as before.
- **A stopped restore's probe files aren't backed up** (#2888). `upload`, `sync`, fleet cycles,
  `create upload` and `estimate` leave out the empty probes a restore makes in its destination,
  `.cargoship-case-probe-<12 hex>-Aa`, `.cargoship-norm-probe-<12 hex>-é` and, on Windows,
  `.cargoship-restore-probe-<24 hex>.tmp`, as they leave out #2660's temporary files: named on
  stderr and counted in `skipped.restore_temp_files`. v0.55.0 stored them as source files.
- **A file that can't be opened decides nothing for its extension's compression** (#2957). It is
  still judged compressible, but no longer counts among its extension's 8 samples or stops the probe
  of the extension's later large files, so those are judged on their own bytes. In v0.55.0 one such
  file made each large, incompressible file of its extension be zstd-framed.
- **`--shard-strategy` is read in any case** (#2958) on `upload`, `sync` and `ghostship run`, and
  so is `cargohold.shard_strategy` by `config --validate`: `HASH` is `hash`. v0.55.0 refused a flag
  value not in lower case, exit 2, and `config --validate` warned that such a key was invalid.

### Fixed: delete
- **`delete` refuses an interrupted upload whose final manifest may be under
  `/PREFIX/uploads/<id>/`, where it can't look** (#2988), exit 1, in a dry run too, deleting
  nothing. A completed upload that a release before v0.44.0 stored for `s3://BUCKET//PREFIX` has its
  final manifest there, and a resume of it until v0.51.1 may have left objects under
  `PREFIX/uploads/<id>/`. S3 refuses the read of that manifest, and the listing there, to a role
  whose `s3:GetObject` covers only `PREFIX/*` and whose `s3:ListBucket` covers only the prefix
  `PREFIX/`. So v0.54.0 and v0.55.0 took the upload for an interrupted one, or one with no manifest,
  said `Will delete interrupted upload` or `Will delete upload with no manifest`, deleted those
  objects and exited 0. Where S3 refuses that read, `delete` now lists the upload's rooted roots: a
  final manifest found there refuses the delete, saying where it is, and so does a listing that
  fails, unless S3 refused it and nothing says a release before v0.51.0 may have begun the upload.
  What says so is an ID not in the shape each release since makes, a date and 16 hex digits (each
  before made 8), or a version under `PREFIX/uploads/`, or the upload's own partial manifest, that
  records the prefix `/PREFIX` or a manifest format before 2.3. The refusal names the grants that
  let delete look there, and no flag overrides it. With them, delete reads that manifest and plans
  the completed upload's delete, `Will delete upload: <id>`, so run it as a dry run first.
  - An upload with no manifest whose objects or multipart uploads under `/PREFIX/uploads/<id>/` S3
    won't list is refused on the same evidence. v0.54.0 and v0.55.0 refused it only on the version
    evidence, and otherwise warned and deleted it.
  - Without the evidence, the delete goes on as in v0.55.0, and says where it couldn't look in a
    `Rooted roots:` note, in its plan and beside its result: so a role scoped to `PREFIX/*` deletes
    an upload a release since v0.51.0 began, in a dataset only such releases wrote. The ID can't
    tell an upload a release before v0.51.0 began under an ID given by hand in the shape since
    (`create upload --resume --upload-id` with no saved progress started a fresh upload under it,
    and a program could set its ID): unless a version or its partial manifest says otherwise, it is
    deleted as in v0.55.0.

### Fixed: restore and the other readers
- **`--as-of` dates a full version by the version it replaced** (#2886), in `restore`, `browse` and
  `dataset diff --from/--to DATE`: a full version (`sync --force`, or a fleet cycle after its cache
  expired) counts as made no earlier than the version it records it replaced, and so do the versions
  built on it. After a writer's clock stepped back, v0.55.0 could take it for a date before that
  version. A full version that records none, as a forked dataset's or one stored before v0.52.0
  does, still counts from its own time, and a version recorded with a clock ahead now dates a full
  version that records it replaced too.
- **`dataset diff` lists a same-size re-store it can't verify as modified, unverified** (#2887): a
  file of the same size in both versions, with no SHA-256 or MD5 on both sides to compare, that the
  versions store as another object or with another modification time. It prints `~ PATH
  (unverified: …)`, and a summary line of `~N modified (M unverified)`, and `--json` lists it in
  `modified` and the new `modified_unverified`. v0.55.0 counted it unchanged, in a dataset synced
  with `--no-file-checksums` or a version before v0.38.0.
- **`download` refuses an empty selector** (#2891), exit 2, before it fetches anything: `--files
  ""`, `--pattern ""`, and a `--files` list with an empty path in it. For an empty `--files` or
  `--pattern`, v0.55.0 downloaded every file and exited 0.
- **The archive shell's `cat` and `head` say a read or write error** (#2878) that no signal caused,
  and `head` shows a line of any length. v0.55.0 printed nothing for either, and `head` of a file
  whose first line is over 64 KiB showed no lines.

### Fixed: budgets and cost
- **A ghostship cycle's cost record is bounded, signal or none** (#2956), as a `sync`'s already
  was. In v0.55.0 the agent saved each cycle's record to an `s3://` budget store with no time
  limit, under a context its SIGTERM doesn't cancel, so a store that took the save and never
  answered held the agent until a second signal or a supervisor's SIGKILL, which lost the record.
  A record now gives up 2 minutes after it starts, logged as `cost tracking failed` with
  `(the budget store didn't answer within 2m0s, the bound of a cycle's cost record)`. A SIGTERM
  during it cuts its live price lookups short, and the dated built-in table's prices are used, with
  the usual warning. A cycle's budget alerts are sent after a SIGTERM, which in v0.55.0 dropped
  them. A failed record's log names the `cargoship budget reconcile ... --adopt --apply` command
  that records the cycle and, where its gate reserved it, the `cargoship budget release` command to
  run after it. Reading the manifest of the version a cycle builds on, to record it (#1934), has no
  time limit, as in v0.55.0.
  - After a record gives up, the agent loads the budget store again, by the rules it starts with,
    before it next gates or records. A load that fails, or doesn't answer, is the error of the
    cycle's other sources too, which don't load again. A load that succeeds ends any wait.
  - Without `--ignore-budget`, a cycle is refused where a starting agent would refuse to start, and
    so is one whose load doesn't answer within 2 minutes. The agent loads again at every cycle,
    with no backoff, so the first cycle after the store recovers runs gated.
  - With `--ignore-budget`, a load that fails refuses nothing. The next is made at the first cycle
    that starts 1 minute or more after the failed load's cycle began, the wait doubling at each
    failure in a row up to 1 hour, and ending when either the wall or the monotonic clock reaches
    it. The cycles in between run unrecorded, each logging `cost tracking skipped:` with the
    reconcile command that records it.
  - With no budget store, and a cost manager that can't be loaded either, the cycle runs with its
    check skipped, as a starting agent does, and its cost isn't recorded. That sets no wait, so the
    cycle's next source, and the next cycle, load again. A SIGTERM or SIGINT during a load stops the
    agent before the cycle starts, and a `--once` run exits 143 or 130.
- **A cost budget's gate counts the uploads other gates let through** (#2880). Each gate, for
  `upload`, `sync`, `resume`, `create upload`, `migrate` and a ghostship cycle, reserves what it
  lets through in the budget store, and checks with the other gates' live reservations counted: a
  project's budget counts its project's, and the global budget every project's. Of two gates that
  race, the second counts the first. In v0.55.0 each gate checked only its own read of the store,
  and an upload records its spend only once its data is stored, so two uploads, or two fleet
  writers, gating against one budget at once both passed, and together went over it.
  - A reservation is held while its run goes on, renewed every 5 minutes, and lapses 15 minutes
    after its last renewal. It goes once a record counts what the run stored, or once the run stored
    nothing, or once its cleanup confirmed deleting all it stored and S3 had answered every PUT it
    sent. A cleanup doesn't yet release it where one of the run's multipart uploads was aborted
    after some of its parts were answered, or a file changed during a PUT that S3 answered: the
    reservation is kept 7 days, erring high, and #2985 tracks it.
  - A run that stops with stored data no record counts (a signal, a failure, or a cost record that
    failed or was skipped) leaves its reservation for 7 days, as long as a resume is offered, named
    by its upload; a resume replaces it and records the upload. A run killed outright leaves its
    reservation to lapse, unless it already held stored data no record counts, as a resume's does:
    that one is kept 7 days too.
  - A failed ghostship cycle's reservation stays counted while the writer cycles the same watch
    path, plus 7 days, since its objects stay in S3. `create upload` reserves each source directory
    on its own. An upload no cost budget applies to reserves nothing.
  - A refusal names each reservation a stopped run left, with the way on, whose delete comes after
    the checks the upgrade note gives, and the gate that drops an expired one warns that its data,
    if still stored, is counted by no record. A reservation that can't be counted at all, or whose
    ID a counted one has too, makes every gate refuse until it expires or `budget release` removes
    it; a gate also refuses when it can't read the reservations file, use it (as one a newer
    cargoship wrote), or write its own reservation to it. Each such refusal names the reservations,
    and says the accrual ledger itself is fine, which the gate checks first: don't move the ledger
    aside. Of two that share an ID, a run in flight that holds it writes its own in place of both at
    its next renewal, within 5 minutes, so wait that long first. If the gate still refuses,
    `budget release` of that ID removes every reservation with it, a live run's included, and
    `--unreadable` removes neither, so check `cargoship budget status --global` first (`shared_id`
    in `--json`). Releasing a reservation leaves any data its run stored counted by no record, so
    check `budget status` first, which shows the run that made it and whether that run left it
    holding data it stored. Once it is released, resume its upload. `budget reconcile --adopt`
    records only an upload that completed, which its dry run reports `adopted`; one with no final
    manifest it reports untracked (`no_final_manifest`), though the refusal and `budget status`
    offer it for either, which #2993 tracks. Otherwise delete what the run stored, with the checks
    the upgrade note gives. cargoship doesn't overwrite a reservations file it can't parse. Once no
    budget-checked upload is running against the store, the file can be deleted, and the next gate
    starts it afresh, but copy it aside first: it names the uploads whose stored data no record
    counts.
- **`cost estimate --size` refuses a size that is no size** (#2881), exit 2, saying why: zero or
  less, `NaN`, `Inf`, under one byte, or 2^63 bytes (8388608 TB) or more. v0.55.0 priced a negative
  size as a negative cost and exited 0, and priced `NaN`, `Inf` or an oversized value from an
  undefined conversion.
- **`cost exhaustion --spent 0` is a spend of 0** (#2958). v0.55.0 took it for no `--spent`, and
  used the cost records' total; leave `--spent` out for that.
- **`cost budget --json` and `cost budget entry --json` are usage errors** (#2958), exit 2, as
  `cost budget set --json`, `cost budget remove --json` and the new `cost budget release --json`
  are; `cost budget status` and `cost budget list` take `--json`. v0.55.0 printed the group's
  help, exit 0.
- **A stored budget note is read by a wider rule, and a refused `--note` names its character**
  (#2941). The accrual ledger reads a note that holds a space other than U+0020, a format
  character, or a private-use or unassigned character, such as a no-break space or an emoji's
  zero-width joiner; it still refuses a control character, U+2028, U+2029 and a bidirectional
  override, embedding or isolate. With such a note, v0.55.0 found the whole ledger corrupt, and
  refused each upload a cost budget applies to (`--ignore-budget` skipped the check). A new
  `--note` for `budget entry close`, `budget entry reattribute` or `budget reconcile --attribute`
  still takes only what v0.52.0 to v0.55.0 read, so no store they share breaks, and its refusal
  names the character by code point and position. This is the first step of #2882; taking such
  characters in a new `--note` waits on #2946.

### Fixed: local state
- **Local state files survive a power loss whole** (#2959). These state files, which CargoShip
  replaces by a temp file and a rename, are now synced before the rename, and their directory
  after: the manifest cache's entries, pending versions, last scans and rewrites, the local budget
  store, alert cooldowns, the upload history, resume state and parent snapshots, the incremental
  hash cache and the legacy-keys file. In v0.55.0 a power loss could leave one zero-length or
  stale: a fleet writer then uploaded its whole source again as a new dataset, and a zero-length
  budget store blocked every gated run. A failed sync of the temp file fails the write; a
  filesystem that can't sync, or a directory sync that fails once the file is in place, is no
  error. A fleet writer's config baseline and its list of unfinished uploads already synced before
  the rename in v0.55.0, and now also sync their directory (#2983).

### Fixed: the CLI
- **`config --edit` runs `$VISUAL` or `$EDITOR` as git does** (#2892): `VISUAL` first, and a value
  with arguments, such as `code --wait`, `subl -w` or `emacsclient -t`, which v0.55.0 failed to
  start, exit 1. On Unix a value with shell syntax runs through `/bin/sh`; a value that names a
  program as a whole, an unquoted path with spaces included, runs as that program, as before. With
  no config file yet, an editor that isn't run creates none, and one that fails removes the example
  it created while it still holds the example unchanged, with a note on stderr; v0.55.0 left the
  example in place for every later command to read.
- **`config --validate` counts a config file it didn't read** (#2897): a `./.cargoship.yaml` the
  search skipped, a `.cargoship` file in another format, or a `~/.config/cargoship` file an
  `$XDG_CONFIG_HOME` one is read in place of, each a warning naming it, in a new `Config File:`
  section that opens the report. Where the file it would have read was skipped, the report ends
  saying so, not `Configuration is valid!`; it still exits 0, as the commands run without the file.
  v0.55.0 named them on stderr only, and didn't count the skip among its warnings (`Warnings: 0`
  when there was nothing else).
- **`config --show` shows the keys the commands read** (#2896), each with the value the commands
  take from the file, or its default, under the file's key names in both formats, the
  `cost_control` keys v0.55.0 left out included. It no longer shows the keys no command reads, nor,
  with `--format json`, Go's field names.
- **The `magika` booleans are read as the other boolean keys are** (#2889): `yes`, `no`, `on` and
  `off` (and `y` and `n`) are read, where v0.55.0 stopped every command, exit 2, and a quoted value,
  a number or an empty value stops every command, exit 2, where v0.55.0 turned detection on for
  `"true"` or `1`. `t`, `T`, `f`, `F`, `1` and `0`, quoted or not, which v0.55.0 read as booleans
  there, now exit 2, as they do for every other boolean key: write `true` or `false`.
- **A config value tagged `!!bool` in a YAML 1.1 spelling is read as that boolean** (#2940), in any
  key: `!!bool off`, `!!bool 'yes'`, `!!bool N`. v0.55.0 stopped every command on it, exit 2. A
  value tagged `!!bool` that is no boolean is still refused.
- **An explicit `=false`, and another channel's flag at its default, ask for nothing** (#2893).
  `cost report --text=false` on the standard report, and `config --generate` with `--show=false`,
  `--validate=false`, `--validate-detailed=false` or `--edit=false`, run as without the flag, and
  `alerts configure <channel>` takes another channel's flag set to its default, such as
  `--smtp-use-tls` or `--smtp-port 587`; any other value of it, `--smtp-use-tls=false` included,
  still exits 2. v0.55.0 exited 2 on each.
- **`create upload` refuses `--cleanup-on-failure` with `--no-cleanup`** (#2958), exit 2. v0.55.0
  took both, and `--no-cleanup` won.
- **`benchmark --size` refuses a size that isn't finite or is over `1TB`** (#2948), exit 2, before
  it generates anything, and says why. In v0.55.0 a non-finite or oversized size passed on arm64,
  which then panicked or ran out of memory, and a size over `1TB` tried to allocate that much.

### Changed
- **The budget store gains a reservations file** (#2880): `accrual/v1/reservations.json` under an
  S3 store's prefix, which the `accrual/*` permissions the ledger needs cover, or
  `budgets.reservations.json` beside a local store. It is format 1; the ledger and the store's other
  documents keep their formats. A cargoship before v0.56.0 neither reads nor writes it, so it
  neither reserves its uploads nor counts others'.
- **The global `--profile` is a deprecated alias of `--cpu-profile`** (#2722), hidden from the
  help, with a notice on stderr when it is given. The nine commands with an AWS `--profile` of their
  own keep it, and their help says it isn't CPU profiling. The profiler's errors name
  `--cpu-profile`.
- **Messages:** `config --show` and `config --validate` say of a file the commands refuse that
  "every command but config --edit refuses to run with it", where v0.55.0 said "every command but
  config" (#2898); the help of `--writer-id` on `upload`, `sync`, `ghostship run`, `init` and
  `iam-policy` names its default, `CARGOSHIP_WRITER_ID` (#2890).
- **Go API:**
  - `pkg/config` gains `Search`, `PassedOver` and `LoadConfigSearch` (#2897), `ReadMagika` (#2889),
    and `StartConfigEditWith` and `ConfigEdit.RemoveUnedited` (#2892); `Manager.ReadConfig`
    lower-cases `cargohold.shard_strategy` (#2958).
  - `pkg/encryption` gains `AWSManagedS3Key` and `IsAWSManagedS3Key`; `launch.WatchScopeWidenings`
    reports a move to that key (#2884), and `launch.ValidateConfig` flags it (#2936).
  - `manifest.FileDiff` gains `Unverified` (#2887), and `manifest.IsRestoreTempName` matches a
    restore's probe names (#2888).
  - `pipeline.ResolveWriterID` takes whether the flag was given, and refuses an empty one while
    `CARGOSHIP_WRITER_ID` is set (#2890).
  - `cost.PricingManager.EstimateArchivalCost` refuses a negative, NaN or infinite size (#2881).
  - `pkg/aws/cost` gains the budget gate's reservations (#2880): `Manager.ReserveUploads` and
    `ReserveWindowBudgets`, which return a `BudgetHold`; `Manager.ReleaseReservations` and
    `ReleaseUnreadableReservations`, which return `ReleasedReservation`s, with `Countable` set on
    one a release kept as it can be counted (#2988); `Manager.GateReservations`; and
    `GateReservation`, with `SharedID` set on one whose ID another has (#2988), which the new
    `BudgetStatus.Reservations` and `Projection.ReservedLeft` list. `Projection` gains `Reserved`,
    `ReservedUploads` and `ReservedHigh`. `pipeline.Result` gains `Cleaned`, `SentUnanswered` and
    `ResumeStateRemoved`, and `migration.MigratorConfig` gains `UploadStarting` and `UploadRan`.
  - `pkg/aws/cost` gains the commands and texts of a reservation's ways on (#2880, #2988):
    `ReleaseCommand`, `ReconcileCommand`, `ReconcileDryRunCommand`, `CheckUploadCommand`,
    `DeleteUploadCommand`, `StoppedReservationText`, `DeleteWaysText` and `CycleWaysText`.
  - `manifest.MayPredateV051UploadID` reports whether a release before v0.51.0 may have made an
    upload ID (#2988).

### Added
- **`--allow-nested-uploads`** on `delete` (#2877) and `dataset prune` (#2935).
- **`--cpu-profile`**, the global flag for CPU profiling (#2722).
- **`dataset diff --json`'s `modified_unverified`** (#2887).
- **`config --validate`'s `Config File:` section** (#2897).
- **`cargoship budget release <upload-id>`**, and `cost budget release` (#2880), which removes the
  budget gate's reservation of an upload once its data is deleted or counted otherwise, or, by a
  reservation's own ID, the reservations with that ID and no upload's; `--unreadable` removes every
  reservation that can't be counted at all. By the upload's ID, it keeps one a run still holds, as a
  running resume's, says so, and names that one's own ID, which removes it. Where one of the
  reservations an own ID names can't be counted, it removes only those that can't, and keeps one
  that can, saying so; the same ID again removes it. Otherwise an own ID removes every reservation
  with it, a live run's included, as of two that share it (#2988). Its help gives the checks to make
  before you delete what a reservation names (#2988). A usage error exits 2; an ID that names no
  reservation, or only ones a run holds, exits 1.
- **`budget status`'s reservations** (#2880): the reservations each cost budget counts, in flight
  and left, with how each ends and the way on, and in `--json` a `reservations` array, each with
  `upload_id`, `id`, `project`, `host`, `made`, `left`, `expires`, `keep`, `stopped`, `series`,
  `completed`, `location`, `no_resume`, `refused`, `state_removed`, `unreadable` and `shared_id`
  (#2988) where they apply.

### Documentation
- **Docs review 8** (#2876): Check once rows for five v0.55.0 fixes that leave earlier data in
  place (#2899); how to tell that data is genuine before `--allow-outside-objects` or a `chmod`, and
  a From v0.54.x section on the upgrading page (#2900); v0.55.0's exit codes, troubleshooting rows
  and capability rows (#2901); what v0.55.0 changed on the pages for `delete`, `dataset prune`,
  `balance`, `scuttle` and `lifecycle tag-existing`, and how to prune after a change of key
  (#2902); glossary terms, the compression rule, `budget reconcile`'s known limits, scuttle's
  rooted-root rules, and the `kms:DescribeKey` and `s3:GetObject` grants `dataset prune` can need,
  on the AWS setup page (#2927); and the round-2 review notes, with `lifecycle tag-existing`'s help
  naming `kept_cleaned_copies` (#2951).
- **`ghostship validate-config`'s help no longer lists enabling source deletion as a widening**
  (#2883), and the QNAP guide's troubleshooting row names what the agent refuses.
- **What to check before you delete what a budget reservation names** (#2988): the budget guide's
  "Check before you delete", with each of its steps that ends in a delete running the dry run first
  and releasing only after a second, and the ghostship case's HELD, `cargoship resume` and
  `unfinished_uploads`. The troubleshooting page gains a row for each of the budget gate's
  reservation messages, and its `can't be enforced` row sends those to them, not to a repair of the
  accrual ledger. Its rows for `delete`'s refusals under `/PREFIX/uploads/<id>/` say who is refused.
- **v0.55.0's real-AWS report row** in the verification report (#2874).

### Testing
- **The `magika` booleans' tagged YAML 1.1 forms are tested** (#2949), now that they are read: the
  spelling matrix no longer skips them.
- **Test binaries clear `VISUAL` and `EDITOR`** (#2892), in `internal/testenv`, so a developer's
  editor can't reach a test.
- **`internal/fsync/fsynctest`** checks that a write syncs its temp file before the rename and its
  directory after (#2959).
- **CI:** `scripts/ci/check-doc-versions.sh` fails a tree whose `version.txt` names a release with
  no `Changed in` box on the exit-codes page and no line saying none changed (#2951).
- **Flaky test fixed** (#2980, #2981): a budget gate test compares its two projections at one
  instant, on a pinned clock, so it no longer fails near the end of a month.

### Dependencies
- Docker: the `golang:1.27.5-alpine` (#2930) and `alpine` 3.25 (#2931) digests.
- CI: `aws-actions/configure-aws-credentials` 6.3.3 (#2934), `golangci/golangci-lint-action` 10.0.0
  (#2933), `actions/upload-pages-artifact` 5.0.1 (#2932).

### Corrections
- **Correction to v0.55.0's entries "`delete` deletes only the upload's own objects" and "`dataset
  prune` deletes only what the versions it removes hold", and its upgrade note "Objects outside an
  upload's own root"** (#2877, #2935). Their rule that no flag deletes another upload's object
  didn't hold for an upload stored inside one of the roots the command deletes from, at
  `PREFIX/uploads/<id>/…/uploads/<other>/`: v0.55.0's `delete` deleted such an upload whole, its
  manifest too, and exited 0, and its `dataset prune` deleted what a pruned version's manifest named
  there. From this release both refuse, exit 1, and `--allow-nested-uploads` deletes as v0.55.0
  did, so that flag can delete another upload's objects.
- **Correction to v0.55.0's upgrade note "`dataset prune` after a change of KMS key needs you to
  vouch for the new key", and to its note "New permissions", which points to it** (#2657, #2903).
  They say to vouch once `dataset versions` shows that the version under the new key is the one
  your own sync wrote. `dataset versions` shows no key: its columns are the version, upload ID,
  type, files, size, a relative `CREATED` time and the manifest's form. The refusal names the kept
  version's upload ID and its key. Vouch only once `dataset versions` (with `--json`, its
  `created_at`) or your sync's log shows that this upload ID is the one your own sync wrote, at
  that time, and that the key the refusal names is the one you gave that sync.
- **Correction to v0.55.0's entry "Everything the CLI prints, its log and its errors escape the
  characters a terminal acts on", its upgrade note "Output", and its summary, which says the
  same** (#2879). They left a newline and a tab, which are control characters too, unescaped
  everywhere but in `browse` and `dashboard`, so on a terminal a name or key holding one started a
  row of its own, which could pass for another entry. From this release the rows of names and keys
  show them as `\n` and `\t` on a terminal (#2879, #2938); other text, an error's included, still
  keeps them.
- **Correction to v0.55.0's entry "Boolean spellings are read alike", and to the new exit 2 for a
  quoted boolean in its upgrade note "Other exit codes"** (#2889). Neither held for the four
  `magika` booleans (`enabled`, `enable_cache`, `use_mime_type`, `include_scores`), which v0.55.0
  read more loosely: a quoted `"true"` or a `1` there turned detection on, and `yes`, `no`, `on` or
  `off` (or `y` or `n`) stopped every command with exit 2. This release reads them as the other
  boolean keys.
- **Correction to v0.55.0's entry "Flag and region lows", and to the exit 0 for an explicit
  `=false` in its upgrade note "Other exit codes"** (#2893). Two sites still refused one, exit 2:
  `cost report --text=false` on the standard report, and `config --generate` with `--show=false`,
  `--validate=false`, `--validate-detailed=false` or `--edit=false`. This release accepts them.
- **Correction to v0.55.0's entry "A `./.cargoship.yaml` is read only when it is yours alone"**
  (#2709, #2898, #2900), which says a shared directory could set the bucket, endpoint or KMS key of
  a command run there. No command reads a bucket or an endpoint from the config file. What one can
  set is the AWS profile and region, `storage.kms_key_id`, `default_storage_class` and
  `sse_encryption`, `security.require_encryption`, the `magika` keys, among them
  `magika.binary_path`, the program an upload or sync with `magika.enabled` runs, and the
  `cost_control` keys: check those in a file the search skipped before you make it private.
- **Correction to v0.55.0's entry "Each file's content decides its compression"** (#2812, #2957). A
  file that couldn't be opened wasn't judged on its bytes: it counted as a compressible one among
  its extension's first 8, and stopped the probe of the extension's later large files, so each
  large, incompressible file of that extension was zstd-framed, and once 8 such files had failed,
  the extension's files weren't read at all. This release judges only the files it opens.

## [0.55.0] - 2026-12-24

The fixes from audit 7 (#2606) and docs review 7 (#2607). `dataset prune`, `balance` and `delete`
judge the version chains they act on as a read does (#2614, #2641, #2653), and remove only what is
the upload's own: another upload's objects are never deleted, and an object in no upload's root
needs the new `--allow-outside-objects` (#2662, #2769, #2781). `lifecycle tag-existing` tags only
what is provably the naming upload's (#2770). A prune stores a compaction only under a KMS key its
chain shows or the operator vouches for, and refuses to delete KMS data its kept chains don't show
(#2655, #2657, #2697, #2752). `budget reconcile`, `delete`, `dataset prune` and `scuttle` count what
a cleaned or rooted root holds, and a nested upload's objects, on the right entry (#2656, #2687,
#2694, #2799, #2832). A `./.cargoship.yaml` is read only when it is yours alone (#2709). `migrate`
bounds an archive's extraction by the space and inodes at its temp dir (#2736, #2743). `restore`,
`download`, `browse`, `restore jobs download` and the shell stop cleanly on a signal (#2619, #2661).
Every S3 listing asks for URL-encoded keys (#2610), and everything the CLI prints, its log and its
errors escape what a terminal acts on, on stderr always and on stdout when it is a terminal (#2827,
#2829, #2779, #2815). The manifest format stays 2.3, with new optional fields that older releases
ignore (#2659, #2700, #2701, #2747); the accrual ledger and listing record keep their format
versions, and the listing record gains the optional `measured` (#2763).

### Upgrade notes
What to do for each change is on the upgrading page (`docs/start/upgrading.md`).
- **`dataset prune` after a change of KMS key needs you to vouch for the new key** (#2657, #2697,
  #2752), once `dataset versions` shows that the version under it is the one your own sync wrote, by
  its upload ID and time. After `sync --force --kms-key-id NEW`, pass `--trust-manifest-key NEW`
  (prune's `--kms-key-id` doesn't help there), or `--trust-manifest-key none` after you moved the
  data out of KMS. After `sync --kms-key-id NEW` without `--force`, or a move into KMS, the next
  prune that compacts needs `--kms-key-id NEW` or `--trust-manifest-key NEW` once, unless
  `storage.kms_key_id` or the bucket's default key already names the new key. A deletion-only
  version after a rotation needs `--kms-key-id NEW`, or `storage.kms_key_id` set to it.
- **New permissions** (#2614, #2641, #2653, #2656, #2657, #2659, #2689, #2697, #2711). `dataset
  prune` HEADs the data it deletes, and the data a compaction names, which takes `s3:GetObject`:
  without it, a prune that compacts refuses, whether or not the data is under a KMS key (where a
  trust flag let a version of the chain through on that run, it stores the compaction with SSE-S3
  instead), and so does a prune of a KMS dataset that removes a version below a full version, unless
  `--trust-manifest-key` vouches for the kept versions' key once you know they are genuine (by
  `dataset versions`, as above). `s3:ListBucket` on `/PREFIX/uploads/` and `/PREFIX//uploads/` is
  needed to `delete` a version `dataset prune` compacted, for `budget reconcile` to measure the
  uploads under `PREFIX` that their own records don't account for there, which it otherwise holds as
  booked, and for `cargoship scuttle --bucket B --prefix PREFIX` and `ghostship scuttle
  --purge-data`, which refuse without it: a role scoped to `PREFIX/*` that could scuttle in v0.54.0
  now exits 1. Under a prefix such as `x//y` both scuttles and `budget reconcile` also list
  `/x/y/uploads/`, and `scuttle` and `budget reconcile` list `x/y/uploads/`. Reading a compacted
  direct version under `x//y` takes `s3:ListBucket` on `x/y/uploads/` and its other spellings, and
  `balance`'s HEAD of the `.pre-compact.bak` of a version whose manifest names objects outside every
  `uploads/<id>/`, and records no other sign of a merge, takes it on the bucket. `balance --execute`
  of chunks under a KMS key, and a prune that relies on the bucket's default key, need
  `s3:GetEncryptionConfiguration`, and `kms:DescribeKey` where that default is the AWS managed key
  (for `balance`, an alias too). `ghostship scuttle` needs `iam:GetUser`, and so does `ghostship
  init --mint` when a writer's IAM name already exists.
- **Objects outside an upload's own root** (#2653, #2662, #2769, #2770, #2781). `delete` and
  `dataset prune` refuse, exit 1, to delete an object a manifest names in no upload's root, such as
  a direct upload's file from before v0.31.0, unless `--allow-outside-objects` is passed, and
  `lifecycle tag-existing` keeps it untagged without that flag. No flag deletes or tags another
  upload's object. `lifecycle tag-existing` also needs the flag, once, for an object in an upload
  root that holds no manifest, such as a compacted version's pruned ancestors' chunks, which v0.54.0
  tagged with no flag. Check first that each manifest that names such an object is one your own
  upload wrote, by the upload ID and time `cargoship info` shows for it.
- **A `./.cargoship.yaml` is skipped unless it is yours alone** (#2709): owned by you, with no other
  hard link, and writable by no one else but your own private group. The warning says why and what
  to run. `$XDG_CONFIG_HOME/cargoship/` is searched before `~/.config/cargoship/`, and `config
  --edit` refuses a file in a directory others can create entries in (#2765).
- **Budget stores** (#2608, #2687, #2763). Upgrade every machine that shares a budget store to
  v0.54.0 or later before any of them runs `budget entry reattribute` or `balance --execute` on an
  upload in STANDARD_IA, ONEZONE_IA or GLACIER_IR: either can write the store in format 2, which
  v0.52.0 through v0.53.0 refuse. If you store an upload inside another upload's root, run `budget
  reconcile` without `--apply` first: the first `--apply` after upgrading can book an early deletion
  that didn't happen, once.
- **New exit 1s:** `dataset prune`, `balance` and `delete` of a version a read wouldn't trust, and
  `balance` and `delete` of one whose chain can't be read (#2614, #2641, #2653); a prune or delete
  that would take an object in no upload's root, and a prune that would delete KMS data its kept
  chains don't show or store a compaction under a key nothing vouches for (#2653, #2657, #2662,
  #2697, #2752), or compact over data under more than one KMS key, or can't tell how to store a
  compaction (#2614); `delete` of an upload whose manifest names an object in another upload's root
  that holds its manifest and that no other manifest names, unless `--allow-outside-objects`, which
  leaves it (#2653); `balance --dry-run` of an encrypted upload (#2843); `balance --execute` of a
  chunk under a KMS key its new chunks wouldn't be under, which a dry run reports, exit 1 (#2641);
  `balance --execute` and `--dry-run` of a compacted or incremental version, or one listing another
  upload's entries, whose manifest names an object outside every `uploads/<id>/`, or where a HEAD of
  its `.pre-compact.bak` can't tell whether it is there (#2659); a `balance --repair` whose read of
  how its data or manifest is stored fails (#2654); `restore --dry-run` and `download --dry-run` of
  a version the real command refuses (#2617); a restore of a file whose name was taken after it
  checked the destination (#2615); `delete` of a version an unchecked `.pre-compact.bak` builds on,
  beside a compaction this release stored (#2826), of a compacted version within 15 minutes of a
  write in its pruned ancestors' roots, or of one whose pruned ancestors' rooted roots can't be
  listed (#2653); `scuttle` and `ghostship scuttle --purge-data` while a rooted root can't be
  listed, or holds an object no other upload's manifest there names, and `scuttle` while its root
  under the prefix cleaned can't be listed (#2656, #2713, #2774), where the purge checks before it
  revokes the writer's IAM identity, and again after, and deletes no data when either check refuses;
  `ghostship scuttle` without `iam:GetUser`, and, without `--purge-data`, of a writer ID whose IAM
  user is another writer's under another case (#2711); `migrate` past its extraction limits, or with
  no bytes free at its temp dir (#2736, #2743, #2800); `config --edit` in a directory others can
  create entries in, or of a file that became a link while you edited it, and `setup` or `config
  --edit` through a linked `./.cargoship.yaml` (#2709, #2765); an `upload` or `sync` of a source
  holding only a stopped restore's temporary files (#2660); a run whose `--dvc-auto` or
  `--generate-dvc-files` step a signal skipped (#2710); and `lifecycle tag-existing` of an object
  that now needs `--allow-outside-objects` and isn't tagged yet (#2770), except a resume's copy in a
  root under the prefix cleaned that S3 denies listing, which fails nothing, as in v0.54.0, and is
  listed in `kept_objects`.
- **Exit 130 and 143 on SIGINT and SIGTERM, after cleaning up:** `restore`, `download`, `browse`,
  `restore jobs download` and the shell's `get`, `cat` and `head` (#2619, #2661), and `balance
  --dry-run` (#2641), which the signal killed (a shell reported that as 130 or 143 too); and `fleet
  monitor --once`, which exited 1 (#2613).
- **Other exit codes.** Exit 0 where it was 1: a balance that would move nothing, of a version with
  a misplaced file (#2658) or that records no files, shards or chunks (#2698); `restore --file`
  naming one file twice (#2702); and `lifecycle tag-existing` of a direct file under the prefix
  cleaned, a rooted direct file (#2143) or a chunk at its pre-#1637 key, when its root holds a
  manifest, which it now keeps untagged (#2770), unless a read it needed to judge the object failed
  with an error other than a denial or a not-found, such as a throttle or a 5xx, which still exits 1
  (#2864). Exit 0 where it was 2: an explicit `=false` of a flag that applies only with another
  (#2708), except `balance`'s new trust flags, which still exit 2 on it. New exit 2s: `config
  --validate` and `config --show` for exactly the files a command refuses (#2616), and a quoted
  boolean in the config file, whatever it spells (#2664).
- **Output:** everything the CLI prints, its log and the error a command exits with escape control
  characters, C1 controls and bidi overrides, on stderr always and on stdout when it is a terminal
  (#2827, #2829, #2779, #2815). Piped or redirected stdout isn't escaped, and the CLI's own styling
  (a header's bold, a chart's colors, a progress line's `\r`) is written as it is, with the values
  in it escaped. `cargoship shell` with no archive URL prints a command's error on stderr (#2827),
  though an error in splitting the line into words still goes to stdout, and a command's own `-v`
  turns on debug logging (#2708). On a terminal the archive shell's `cat` and `head` show a file's
  control characters as escapes: `cat` shows a CRLF file's lines ending in `\r` (#2815). To see its
  bytes, pipe the shell's output to a file or `xxd` (not through `cat` to a terminal), or `get` the
  file.

### Security
- **`dataset prune` judges each chain it keeps as a read does** (#2614). Before it prints its plan
  or changes anything, in a dry run too, it refuses (exit 1) a plaintext manifest that isn't stored
  under its data's KMS key, unless `--trust-plaintext-manifest`, new on prune. v0.54.0 pruned and
  compacted such a version.
- **`balance` judges the upload's version chain as a read does** (#2641). `--execute` and `--repair
  --execute` refuse (exit 1) an untrusted plaintext manifest before they plan or write anything; a
  dry run, and `--repair` without `--execute`, show their plan, then say the run would be refused,
  exit 1. Each fails, exit 1, on a version whose chain can't be read. `--trust-plaintext-manifest`
  and `--trust-manifest-key` are new on `balance`. `--execute` refuses to move files out of a chunk
  under a KMS key that its new chunks, written under the bucket's default encryption, wouldn't be
  under, where v0.54.0, for an upload whose manifest records no key (it refused one that records a
  key, #903), rewrote them outside the key and deleted the chunk.
- **`delete` judges the manifest it deletes by as `restore` does** (#2653), in a dry run too, with
  the new `--trust-plaintext-manifest` and `--trust-manifest-key`. It refuses a version whose chain
  can't be read, unless its parent isn't stored, it links into another dataset, or
  `--allow-unreadable` is passed.
- **`delete` deletes only the upload's own objects** (#2653, #2781, #2807). A manifest that names
  an object in no upload's root, such as a direct upload's file from before v0.31.0, or one at a
  balance's pre-#1637 chunk key in a bucket named `uploads`, is refused (exit 1, nothing deleted)
  unless `--allow-outside-objects`, new on `delete`. An object in the root of another upload that
  holds its manifest, or in an upload root outside the prefix's own `uploads/` trees, is never
  deleted, whatever the flags: it is kept and listed as Not deleted, or it refuses the delete.
  v0.54.0 deleted such objects, so a manifest planted with `s3:PutObject` alone could have a
  delete take another dataset's data.
- **`dataset prune` deletes only what the versions it removes hold** (#2662, #2734, #2762, #2769,
  #2795). An object a pruned version's manifest names in the root of an upload whose manifest is
  stored there, that manifest, or any key with `uploads/<segment>/` in it outside the prefix's own
  `uploads/` trees, such as a chunk a balance from v0.42.0 to v0.51.1 stored under the prefix
  `uploads`, is kept, listed as Not deleted and warned of on stderr; the prune goes on, exit 0, and
  no flag deletes it. v0.54.0 deleted them, so a version planted under a prefix that ends in
  `/uploads` could delete a chunk of the dataset one level up. An object in no upload's root refuses
  the prune, exit 1, when it plans, before it changes anything, and again just before it deletes,
  after any compaction is stored, unless `--allow-outside-objects`, new on prune, which is how a
  direct upload from before v0.31.0 is pruned now.
- **`dataset prune` refuses to delete KMS data its kept chains don't show** (#2657). Where a
  removed version's data, below a full version, is under a KMS key none of a kept chain's data is
  under, as after a plaintext version planted at the head, prune refuses (exit 1) until
  `--trust-manifest-key`, new on prune, names the key the kept versions show their data under, or
  `none` where they show none. It HEADs the data it deletes to tell; without `s3:GetObject` there,
  it reads only the manifests' records. v0.54.0 deleted such data without asking.
- **A prune stores a compaction only under a key its chain shows or the operator vouches for**
  (#2655, #2697, #2752). A compaction is stored under the KMS key of the data a read judges it by,
  with that object's algorithm and Bucket Key setting, or as the version's manifest is stored where
  none of the data is under KMS; its `.pre-compact.bak` and an undo are stored as the version's
  manifest was. v0.54.0 used the KMS key the head's manifest recorded for all of them, when its
  content recorded one. Where the chain's base doesn't show the data's key, or a compaction or
  backup would be under a key none of the data is under, prune refuses, exit 1, before it changes
  anything, unless prune's new `--kms-key-id`, `storage.kms_key_id` or the bucket's default key
  vouches for that key (for the data's key, `--trust-manifest-key` does too). It refuses too, exit
  1, to compact a version with no data of its own under KMS over data under more than one key, and
  one where S3 refuses a HEAD of the data the compaction names, under a KMS key or not, or dates the
  data that shows its key after its manifest (#2614); where a trust flag let a version of the chain
  through on that run, either of the last two stores the compaction with SSE-S3 instead. The way out
  of the first is a full version (`sync --force`) under the current key, checked with `verify
  --deep`, then a prune with a `--keep-last` that keeps it and the versions after it, and
  `--trust-manifest-key` naming the key you wrote it under (`none` for one stored outside KMS),
  which removes the versions before it (#2865).
- **`balance --repair` stores a repair as its data or manifest object is stored** (#2654, #2841),
  not under the key the manifest's content records, which whoever wrote it chose. It HEADs that
  evidence first, and exits 1 with nothing changed where the HEAD fails or the object was stored
  again since the read; a repair of a manifest that records no key is stored as the evidence shows,
  with a warning where nothing does.
- **A refusal names a KMS key only where something other than the manifest's content shows it**
  (#2844): the data stored under it, or, for a resume of a completed upload, this machine's resume
  state of it. The refusal of a `sync`, `upload --incremental`, fleet cycle or resume that would
  store the next version without a key no longer always names the key the version's manifest
  records, which is only its writer's word; otherwise it says to pass the key the data is stored
  under.
- **A chunk's decode is bounded by what its manifest entry records** (#2701, #2725). A restore
  without `--no-verify`, `verify --deep`, `balance --execute` and the check of files an old balance
  moved fail a chunk that decodes to more, where the chunk records the release that wrote it
  (`written_by`), as each chunk an upload or a balance writes now does unless it holds archive
  padding. A chunk an earlier release wrote is decoded as before, and so is every chunk under
  `restore --no-verify`.
- **`lifecycle tag-existing` tags only what is provably the naming upload's** (#2770, #2795). Before
  it tags anything, in a dry run too, it judges every key of each object a manifest names outside
  the naming upload's roots, and keeps the rest untagged, listed with its reason (`kept:`,
  `kept_objects`). An object in no upload's root, or in an upload root that holds no manifest (a
  compacted version's pruned ancestors' chunks, or a rooted or cleaned root's files), needs the new
  `--allow-outside-objects`, where v0.54.0 tagged it with no flag; no flag tags another upload's
  object. An object a read failed to judge, with an error other than a denial or a not-found (a
  throttle or a 5xx), is kept untagged and fails the run, exit 1, whatever the flags, as v0.54.0
  failed it (#2864; `"unjudged": true` in `kept_objects`): run it again once S3 answers.
- **`scuttle` judges a rooted root by what another upload's manifest there names** (#2713, #2755,
  #2696, #2774). For an upload whose manifest records `p` and names nothing under
  `/p/uploads/<id>/`, it refuses while that root holds any object no other upload's manifest there
  names at the size S3 lists, and counts what another manifest credits there on the upload's
  entries, listed as Not deleted. v0.54.0 took that manifest at its word: it left the root unjudged,
  deleted the manifest, closed the entry and exited 0, leaving what the root held billed with
  nothing naming it.
- **`scuttle` refuses while it can't list a root it must judge** (#2656, #2780), for a denial, a
  throttle or another S3 error: a rooted root of an upload under the prefix, or its root under the
  cleaned prefix, whatever the manifest records. Grant `s3:ListBucket` on the prefixes the refusal
  names (Upgrade notes). For a rooted root it didn't list, it no longer gives `cargoship scuttle
  --bucket BUCKET --prefix <root>` as the way forward, which deleted the root unjudged, and it
  decrypts an encrypted manifest there as the root's upload.
- **A `./.cargoship.yaml` is read only when it is yours alone** (#2709). One others can write to,
  with another hard link, or owned by another user is skipped with a warning, so a shared directory
  can no longer set the bucket, endpoint or KMS key of a command run there. `setup` and `config
  --edit` don't write through a linked one, a config `config --edit` creates is `0600`, and `sudo
  cargoship setup` keeps the file's owner where the file system lets root give a file away (on FAT,
  exFAT or NFS with `root_squash` it warns that the file "is owned by root now" and to run `sudo
  chown UID:GID FILE` "to give it back"; that chown fails there too, so write the file again without
  sudo, as the user who owns it).
- **`config --edit` refuses a file in a directory others can create entries in** (#2765), before
  the editor starts: a link made there while it runs could send its save into another of your
  files. It fails, exit 1, when the file became a link while you edited it (#2709).
- **`migrate` bounds an archive's extraction** (#2736, #2743, #2761, #2785). It stops once what it
  writes, in the filesystem's allocation unit, 4 KiB at least, would pass 90% of the free space at
  its temp dir, or, on ext2, ext3, ext4 and a file system of a type it doesn't know, once it would
  create more entries than 90% of the free inodes there, and stores nothing. Where the file system
  makes inodes as it needs them (XFS, btrfs, ZFS, APFS, HFS+, NTFS), each entry counts a block
  instead, and each hard link it makes counts at least 4 KiB. v0.54.0 had no extraction limit, and
  an archive's size says nothing of what it decodes to.
- **An extraction replaces an existing path, rather than writing into it** (#2749), as GNU tar
  does, so an appended tar's later entry no longer rewrites the file an earlier hard link points
  to.
- **Everything the CLI prints, its log and its errors escape the characters a terminal acts on**
  (#2827, #2829, #2779, #2815): a control character, C1 control or bidi override in a bucket, key,
  upload ID or tag is written as `\x1b`, `\r` or `\u202e`, on stderr always and on stdout when it is
  a terminal, and `browse` and `dashboard` show a newline or tab in a name as `\n` or `\t`. Piped or
  redirected stdout isn't escaped, and the CLI's own styling (a header's bold, a chart's colors, a
  progress line's `\r`) is written as it is, with the values in it escaped. Scuttle's warnings and
  rooted refusals, and `delete`'s and `dataset prune`'s notes of what they leave under the prefix
  cleaned, print no `cargoship scuttle`, `cargoship delete`, `budget reconcile` or `budget entry
  close` command whose ID, root or location holds such a character, and say why.
- **The shell's `cat` and `head` show a file's control characters as escapes on a terminal**
  (#2815), so a file anyone who may store objects under the prefix planted can't clear the screen,
  set the clipboard or draw a fake prompt. Piped or redirected, `cat` writes the file's bytes and
  `head` its first lines, as v0.54.0 did, and `get` downloads the file as it is.
- **Every S3 listing asks for its keys URL-encoded** (#2610), and decodes them. In v0.54.0 a key
  with a control character failed the listing, and a carriage return, as in macOS's `Icon\r`, read
  as a line feed: the object was taken for missing, or the misread key was deleted and booked while
  the object stayed.
- **A ghostship `follow_root_symlink` watch path that is a directory is pinned to itself** (#2740,
  #2712) in pull mode, on its first cycle, so a link made there later is refused as a move until a
  config with `allow_scope_expansion: true`. A re-pin to another directory is logged at WARN and
  recorded in the heartbeat, which `fleet status` shows and `fleet monitor` alerts on. v0.54.0
  pinned such a link wherever it pointed, and logged a re-pin at INFO.
- **`ghostship scuttle` no longer revokes another writer whose ID differs only in case** (#2711). It
  reads the IAM user first (`iam:GetUser`) and leaves that writer's user, access keys and policy
  untouched, deleting only a policy of the scuttled writer's own name that no principal holds.
  Without `--purge-data` it then exits 1; with it, it purges only the writer's data and config.
  v0.54.0 deleted the other writer's access keys and user. `ghostship init --mint` of such an ID
  names that writer, where v0.54.0 advised a scuttle.
- **The `compose.yaml` `ghostship init` writes hardens the agent** (#2699): a read-only root
  filesystem with a `tmpfs` at `/tmp`, `cap_drop: [ALL]` and `no-new-privileges:true`.
  `ghostship run --config-url` refuses an unenforced security policy before it pulls a config, so
  the writer's baseline stays as it was.

### Fixed: uploads
- **Each file's content decides its compression** (#2812). `upload` and `sync` judge each of an
  extension's first 8 `.dat`, `.bin` or `.tmp` files, and of an extension CargoShip doesn't know, on
  its own first bytes, and their majority decides the rest; in v0.54.0 the first such file decided
  for every file with its extension. A chunk of the same data can now be stored compressed where
  v0.54.0 stored it as `.tar`, or the reverse.
- **A stopped restore's temporary files aren't backed up** (#2660). `upload`, `sync`, fleet cycles,
  `create upload` and `estimate` leave out a regular file named `.cargoship-restore-`, 24 lower-case
  hex digits, `.tmp`, and name it on stderr. An `upload`, `sync` or fleet cycle of a source that
  holds nothing else fails, exit 1, and writes nothing. v0.54.0 stored them as source files.
- **A signal after a run completes, before its cost is recorded, waits for the record** (#2710).
  `upload`, `sync`, `cargoship resume` and `migrate` record the cost, say the upload is complete,
  name the steps they skipped and exit with their own code; a skipped `--dvc-auto` or
  `--generate-dvc-files` step exits 1. v0.54.0 ended at once and left the cost unrecorded.
- **`migrate` refuses before it extracts anything when its temp dir reports no bytes free** (#2800),
  naming the archive and the temp dir. Without `--temp-dir`, v0.54.0 started the extraction, which
  failed part-way unless the archive held only empty files and directories. A filesystem that
  reports no size at all, as some FUSE mounts do, is warned of and extracted to with no byte limit,
  and is no longer refused under `--temp-dir`.
- **A pipeline chunk's throughput, tracing span and log figures are the bytes it stored** (#2611),
  where they were 0 or the chunk's uncompressed size.

### Fixed: resumes
- **A resume stores again a direct file whose object S3 lists at another ETag** (#2700). A direct
  upload records each file's PUT ETag, and a resume no longer keeps an object at the recorded size
  whatever bytes it holds. A partial manifest from v0.54.0 or earlier records no ETags, and is
  still judged by size.
- **`cargoship resume` takes `--trust-manifest-key` and `--trust-plaintext-manifest`** (#2620), so a
  sync interrupted after a change of KMS key can be resumed with the `cargoship resume` command its
  interruption names, which names them. v0.54.0 refused both as unknown flags, and only the `upload
  --resume --incremental ... --prev-manifest` form its refusal named resumed such a sync. `create
  upload --resume`'s refusal of a version it doesn't trust names that `cargoship resume` command
  (#2664).
- **A resume under a prefix such as `x//y` books what its sweep keeps in a nested root** (#2821).
  A resume of a direct upload a release before v0.52.0 stopped books on the upload's entry each
  object it keeps in an upload root under `x/y/uploads/<id>/files/` that holds an object named like
  a manifest, and the parts of a multipart upload left open there, and names them on stderr;
  `delete` and `dataset prune` then keep the entry open on them. v0.54.0 took them for another
  upload's and booked none.

### Fixed: sync and ghostship
- **A full version in place of a chain sync can't build on is numbered after every version of the
  dataset** (#2705), so it is the dataset's HEAD. v0.54.0 numbered it among the chain's versions
  only, and a version recorded for another source directory could stay HEAD.
- **A `sync` interrupted before it stored anything in S3 says so** (#2627). One that saved its
  resume state says only that state is kept, and that `cargoship resume` starts the upload over,
  where v0.54.0 said it kept what it stored and a partial manifest; one that saved none says nothing
  is kept, where v0.54.0 could say to `cargoship delete` what it stored.
- **A file renamed only in case on a source that ignores case leaves one name** (#2703, #2747,
  #2789) in the dataset's latest version, when the renaming version records that its source ignores
  case and the versions before it held only the old name there, so a restore no longer needs
  `--newest-name-wins` for it. A compaction and a fleet writer's manifest cache keep, in the new
  `unstored_files`, a file entry that records no stored data where that rule still counts it, so a
  compacted dataset merges as the versions it replaces.
- **Under `--allow-mixed-roots`, Windows roots that differ only in case are one root** (#2828),
  whatever the newest version's root, so a file one of them deleted no longer comes back in a
  restore of HEAD. A compaction or fleet cache at a macOS or Linux root that holds a Windows
  writer's file keeps its root's case, so a merge no longer drops `/data/x` for a newer `/Data/x`.
  `dataset prune` no longer names as dropped a file a kept version holds outside the newest
  version's root (#2741).
- **A fleet writer's manifest cache keeps what its merged view knows of each version's keys**
  (#2704), so a write-only writer no longer takes a direct version stored before v0.52.0 under a
  prefix with `//`, `./` or `../`, or a copied version, for lost and uploads a full version.
- **`ghostship validate-config --baseline` warns of a key move the config doesn't trust** (#2612):
  an `s3_config.kms_key_id` moved with `encrypt_manifest` whose baseline key `trust_manifest_keys`
  doesn't list, so `--strict` exits 1. v0.54.0 said `OK`, and every cycle of the config was then
  refused.
- **A pulled fleet config that turns on `delete_after_archive` is adopted** (#2699), not refused
  as a scope widening: nothing reads the key.
- **`ghostship run --no-manifest-cache` warns that a `--manifest-cache-dir` is ignored** (#2698).

### Fixed: delete, prune, balance and scuttle
- **`balance` counts and moves only a version's own files** (#2659). A version `dataset prune`
  compacted leaves the merged versions' files where they are, so balance no longer writes their
  bytes again under its root or deletes another upload's chunk. It refuses a compacted or
  incremental version, or one listing another upload's entries, whose manifest names an object
  outside every `uploads/<id>/`. A compaction records itself in its manifest (`compaction`), and
  `verify` no longer warns falsely of a compacted version's shard with no chunks.
- **A balance that wouldn't lower the imbalance moves nothing** (#2629), and says `No rebalancing
  possible`. One of a version holding a file an old balance misplaced no longer refuses when it
  would move nothing, and exits 0 (#2658), and a version that records no files, shards or chunks,
  such as a deletion-only one, has nothing to balance, exit 0 (#2698).
- **`balance --dry-run` of an encrypted upload says its `--execute` would be refused, and exits 1**
  (#2843), as `--execute` already refused it.
- **`delete` refuses a version an unchecked `.pre-compact.bak` builds on** (#2826), beside a
  compaction this release's prune stored, which records `compaction`, in a dry run too, as `dataset
  prune` keeps it. v0.54.0 deleted it, and an undo of that compaction then chained to a manifest
  that was gone. `--allow-dependents` deletes it anyway. Beside a compaction an earlier release
  stored, no backup is read, as in v0.54.0: check for a `.pre-compact.bak` by hand before you delete
  a version it builds on.
- **`delete` of a version `dataset prune` compacted lists its pruned ancestors' rooted roots**
  (#2653), `/PREFIX/uploads/<id>/` and `/PREFIX//uploads/<id>/`, before it takes their objects, and
  takes them only once nothing has been written in their roots for 15 minutes.
- **`delete`'s refusal of the last version that holds some files names no prune that would keep
  it** (#2802). It reads the dataset's `.pre-compact.bak` backups first, and names no `dataset prune
  --keep-last` where an unchecked one builds on the version, since that prune would prune nothing.
- **`dataset prune` no longer compacts a kept version whose parent only a backup's pin keeps**
  (#2707).
- **`dataset prune`'s advice for a `.pre-compact.bak` follows the version's manifest** (#2659): mark
  a backup beside a compaction checked and keep it, and delete one beside a manifest that builds on
  the version before it. v0.52.0 to v0.54.0 said to copy it elsewhere and delete it, which, from
  this release, leaves a compaction an earlier release stored with nothing that tells `balance` it
  is one.
- **A compacted version's compressed size counts its merged chunks** in `list`, `info`, `delete`'s
  plan and `cost upload` (#2679, #2686), so `info`'s "Space Saved" no longer claims a saving that
  isn't there.

### Fixed: restore and the other readers
- **`restore` and `download` stop cleanly on Ctrl-C and SIGTERM** (#2619), and so do `browse`,
  `restore jobs download` and the shell's `get`, `cat` and `head` (#2661). Each keeps the files it
  finished, removes the temporary files of those it was writing, and exits 130 or 143; a stopped
  `restore jobs download` leaves its job `ready`. In v0.54.0 the signal killed them, leaving a whole
  or part-written `.cargoship-restore-<hex>.tmp` at the destination, or, for the shell's `cat` and
  `head`, a `cargoship-cat-*` or `cargoship-head-*` directory in the system's temporary directory. A
  restore names any such temporary file already where it writes.
- **A restore no longer replaces a file that took a name after it checked the destination** (#2615),
  under the default policy and `--skip-existing`, such as the second of `sub/A.txt` and `sub/a.txt`
  in a directory under the destination that ignores case: that file fails, exit 1.
- **`restore --dry-run` and `download --dry-run` exit 1 for a version the real command refuses**
  (#2617), where they exited 0. The plan is still printed, and `restore --dry-run --json` carries
  the refusal as `read_refused`.
- **`restore --file` naming one file twice restores it once** (#2702), exit 0.
- **A compacted direct version under a prefix such as `x//y` restores** (#2689, #2857). The files a
  prune merged into it, which a direct upload before v0.52.0 stored under the cleaned prefix, are
  read there where their entries record a SHA-256, and checked against it, with `--no-verify` too;
  v0.52.0 to v0.54.0 failed on them. One whose entry records none (an upload with
  `--no-file-checksums`, or a sync before v0.38.0) is read under `x//y` as before. When an object
  named like an upload's manifest is stored in an upload root under `x/y`, or under `/x/y`, those
  files aren't read, and the refusal names that object. It may instead be a file a direct upload
  from v0.31.0 to v0.43.x stored at the top of its source, which is refused too, and the refusal
  says so.
- **A version whose `--enable-dedup` duplicate outlived its original restores** (#2745, #2830), for
  a direct upload from v0.31.0 to v0.51.1 under a prefix with `//`, `.` or `..`, checked against
  its SHA-256. v0.54.0's readers got a 404, and `verify --deep` called it MISSING.
- **A plaintext version over an encrypted one is judged by the key the encrypted one records, as a
  key** (#2727), not as a string, where none of the data below it is seen under a KMS key, by a read
  and by a sync or fleet cycle that builds on it: one whose record is a bare key ID, or, for the
  writer that recorded it, its own alias, is no longer refused or noted as stored under another key.
  A read judges an alias as before. v0.54.0 compared the record with the key ARN S3 reports.
- **`--as-of` counts a compaction from the newest version it merged** (#2706), in `restore`,
  `browse` and `dataset diff`. After a writer's clock stepped back, a date before a change the
  compaction holds could select it. A compaction stored before v0.55.0 is counted as before.

### Fixed: budgets and cost
- **`upload --incremental`'s budget check prices the files the version stores** (#2609), not the
  whole source, so a small change to a large source is no longer refused by a budget it is under.
- **A reattributed entry's continuation, and a balance's new chunks, record their small objects**
  (#2608), so STANDARD_IA, ONEZONE_IA and GLACIER_IR bill each at 128 KB or more; either makes the
  budget store's file or shard format 2.
- **An upload nested in another upload's root is booked on its own entry** (#2687, #2694, #2753,
  #2763). A deletion or balance of its objects is booked to it, where v0.54.0 closed the outer
  upload's entries, and `budget reconcile` counts its objects in its own entry alone, where v0.54.0
  counted them in the outer one's too. An outer upload whose root holds data of its own is held
  `manifest_only` on a run S3 denies listing a location nested in it. A share counted twice closes
  as the new `nested_counted`, with no early deletion.
- **`budget reconcile` holds an upload it can't count whole** (#2656, #2696, #2764, #2801, #2806):
  under a role whose `s3:ListBucket` doesn't cover `/p/uploads/` and `/p//uploads/` (and
  `/x/y/uploads/` under `x//y`), whatever its manifest records, and under a prefix such as `x//y`
  where its cleaned root can't be listed, or holds an object beside `files/`, or an object named
  like a manifest, at its top or in an upload root nested in it. Each is left `manifest_only`, its
  entry as booked, with a reason or a warning, where v0.54.0 could book billed data deleted. It
  lists each upload's cleaned root, a chunked upload's too: one more LIST per upload per run.
- **`budget reconcile` cuts `x/y`'s listing by what `x//y` counted only where both listings found
  the same objects in the upload's root** (#2793). v0.54.0 cut it by class totals, so a file
  stored, resized or moved to another class between the two listings let `--apply` cut the entry
  at `x/y` below what is stored there. Where they differ in that root, the upload is held for that
  run, with a warning naming it: at `x//y` where an entry of it is open at `x/y`, else at `x/y`, so
  nothing of it is adopted, grown or cut there and its entries there show as `manifest_only`.
- **`delete`, `dataset prune` and `scuttle` count a cleaned root whole** (#2782, #2783, #2832,
  #2799). Under a prefix such as `x//y`, an upload's root `x/y/uploads/<id>/`, where the upload may
  have stored there, is counted on its budget entry whatever manifest is there, and the entry stays
  open on what is left. `delete` and `dataset prune` name what they leave there as `Not deleted:`,
  and `scuttle` lists such a root before it asks. v0.54.0 counted only what the manifest recorded
  there, and could close the entry whole while files stayed billed. Where S3 denies `delete`'s
  listing of that root and the manifest records nothing there, the entry still closes whole, as in
  v0.54.0. A scuttle keeps a chunked upload's entry open on what is left under the cleaned root too
  (#2656).

### Fixed: estimates and analyze
- **`estimate --max-prefixes` caps the recommended prefix count** (#2621), and
  `--show-recommendations=false` empties `--format json`'s `cost_estimate.recommendations`. v0.54.0
  ignored `--max-prefixes`, and `--show-recommendations=false` under JSON.

### Fixed: fleet
- **`fleet monitor --once` stopped by a signal exits 130 or 143** (#2613), where it exited 1 as for
  an unhealthy fleet.

### Fixed: the CLI
- **`config --validate` and `config --show` read the config file as the commands do** (#2616, #2618,
  #2628), and exit 2 for exactly the files a command refuses; an invalid value of a key no command
  reads is a warning. `config --edit --file F` opens the editor on a file whose values those checks
  refuse, so you can fix it. The warnings no longer list the `security` keys the writers refuse
  among the keys that "have no effect" (#2628).
- **Boolean spellings are read alike** (#2618, #2664). `CARGOSHIP_UPLOAD_HISTORY` and
  `cost_control.upload_history_location` take `True`, `yes`, `on`, `false`, `no` and `off` as
  booleans, where v0.54.0 took them for a relative path. The variable also takes `0` as off: in
  v0.54.0, `0` or `false` in it turned the history on, at `./0` or `./false`. A quoted boolean in
  the config file is refused, exit 2, whatever it spells.
- **Flag and region lows** (#2708): an explicit `=false` of a flag that applies only with another is
  accepted, except for `balance`'s new trust flags; `--profile`'s CPU profile is written when the
  command fails; a command's own `-v` turns on debug logging; an unquoted number or boolean as
  `aws.region` is refused, and a region that isn't an AWS Region's name is warned of, unless an S3
  endpoint is set.

### Changed
- **The manifest gains optional fields**, which releases before v0.55.0 ignore, in format 2.3: a
  compaction's `compaction` record, with `newest_created_at` (#2659, #2706), `unstored_files`
  (#2747), a direct file's `object_etag` (#2700) and a chunk's `written_by` (#2701, #2725). An older
  release drops them if it rewrites the manifest.
- **The listing record gains the optional `measured`** (#2763), and `budget reconcile` the code
  `nested_counted`. A release before v0.55.0 drops `measured` when it writes the record, which errs
  high.
- **A fleet writer's manifest cache entry gains `view` and `view_sha256`** (#2704), the baseline
  `dir_pins`, `repin_from` and `repins`, and a heartbeat entry `repinned_from`, `repinned_to` and
  `repinned_at` (#2712, #2740). A release before v0.55.0 ignores them, and drops them when it
  rewrites the cache entry or saves the baseline. An entry whose view a later build saved is set
  aside, not refused: its view is read from S3 again, or a write-only writer uploads one full
  version (#2848).
- **Messages:** `balance --execute`'s refusal of an encrypted upload begins `refusing to rebalance:`
  (#2843); a scuttle's refusal quotes each upload ID it names (#2774); `delete`'s `Not deleted:`
  replaces the record's warning that the entry stays open on what a resume kept (#2782).
- **Internal: `dataset prune` and `delete` share one containment helper** (#2735), which places each
  key a manifest names; it adds no rule of its own, and each command keeps its own policy.
- **Go API:**
  - `extraction.ExtractorConfig` gains `MaxBytes`, `BlockSize`, `EntryBlock`, `MaxEntries` and
    `EntryBlocks`, with `ErrMaxBytes`, `ErrDecodeLimit` and `ErrMaxEntries`; `NewExtractor` refuses
    a negative `MaxBytes`, `BlockSize`, `EntryBlock` or `MaxEntries`, and an extraction replaces an
    existing entry (#2736, #2743, #2749, #2761, #2785).
  - `manifest.Manifest` gains `Compaction` (a `CompactionRecord`) and `UnstoredFiles`, `FileEntry`
    gains `ObjectETag`, and `ChunkEntry` gains `WrittenBy` (#2659, #2700, #2701, #2706, #2747).
    `KeepLastOf` takes the versions a backup pins (#2802).
  - `cost.ListingRecord` gains `Measured` (`ListingMeasure`), with `ObjectIdentity` and
    `ReconcileNestedCounted` (#2763).
  - `pkg/config` gains `ParseBool` (#2664) and `LoadConfigFile` (#2709), and `pkg/aws/config`
    gains `IsRegionName` (#2708).

### Added
- **`--allow-outside-objects`** on `delete` (#2653), `dataset prune` (#2662) and `lifecycle
  tag-existing` (#2770).
- **`--trust-plaintext-manifest` and `--trust-manifest-key`** on `dataset prune` (#2614, #2657),
  `balance` (#2641), `delete` (#2653) and `cargoship resume` (#2620), and **`--kms-key-id`** on
  `dataset prune` (#2697).
- **`lifecycle tag-existing --json`'s `kept_objects` and `outside_objects`** (#2770), with
  `unjudged` for a kept object a read failed to judge (#2864), and **`kept_other_uploads`**, always
  present (#2795).
- **`skipped.restore_temp_files`** in `upload --json` and `sync --json` (#2660), and
  **`skipped_steps`** in `upload --json` (#2710).
- **`restore --dry-run --json`'s `read_refused`** (#2617).
- **`budget reconcile`'s `nested_counted` code** (#2763).
- **`balance --format json`'s `NoGain`, `OtherUploadsFiles`, `OtherUploads`, `UnattributedEntries`
  and `UnattributedKeys`** (#2658, #2659), and **`balance --repair --format json`'s `refused`,
  `shard_stats_kept` and `shard_stats_moved`** (#2659).
- **`XDG_CONFIG_HOME`**: `$XDG_CONFIG_HOME/cargoship/` is searched before `~/.config/cargoship/`
  (#2709).

### Documentation
- **Docs review 7** (#2607): v0.54.0's exit codes, refusals and guarantees on the exit-codes,
  troubleshooting, verification and keep-it-current pages (#2625); the upgrading page's section for
  this release, with corrections to five of v0.54.0's rows (#2623, #2626); aws-setup's rooted-prefix
  grants and `kms:DescribeKey`, and the resuming guide's bucket-root steps for v0.31.0 to v0.43.x
  (#2624); Check once rows for nine v0.54.0 fixes, and a Check once section in the PR template
  (#2622); and the remaining P2 items, among them new glossary entries and the security page's
  sealed-key summary, whose limits now cite #2575 and #2586 (#2626).
- **Documented residuals:** a manifest planted under a prefix that `path.Join` cleans, claiming the
  ID of a direct upload stored at the cleaned prefix, reads that upload's files as its own (#2738,
  #2778), and one that records format 2.2 can read its manifest and chunks too (#2856); a type hide
  under `--allow-mixed-roots` hides an older root's file that keeps case (#2833); and `budget
  reconcile` books an upload high where a listing holds both its files and a balance's chunks
  (#2772).
- **`delete_after_archive` removes no file** (#2723), as the example configs now say, with why
  archival-rule widening stays a scope widening.
- **v0.54.0's real-AWS report row** in the verification report (#2605).

### Testing
- **Flaky tests fixed** (#2604, #2691, #2721, #2766, #2784, #2788, #2805, #2869): a wait for a
  later second by S3's clock; a test proxy that never forwards a write held past the signal; a hold
  timed from the hold, not the test's start; both clocks pinned in a trailing-store overrun subtest;
  a balance test that puts its chunks in order itself; test data that never looks compressed; stage
  tests that wait for the stage to finish, not a fixed sleep; and a test that compares a command's
  prints across runs masks each time of the run they print.
- **The Substrate emulator is v0.137.0** (#2715), which keeps twin keys such as `x//y/k` and
  `x/y/k` apart, with a guard test that fails on an older pin; the tests that relied on its
  aliasing play such a store themselves, and comments no longer say it folds them (#2724).
- **A view's type-hide records are pinned bounded** (#2842).
- **CI:** the compat lane runs for any change to the code it builds (#2678), the fuzz burst bounds
  its minimizing and trims its costliest targets so it finishes (#2853),
  `scripts/ci/check-raw-output.sh` fails a print straight to `os.Stdout` or `os.Stderr` in any
  package the CLI builds (#2815), and the Trivy scan ignores orjson's two unfixed CVEs
  (CVE-2026-120506, CVE-2026-111182) until 2027-03-31, when it fails on them again: orjson is only
  in the DVC plugin's test environment, not in the binaries or the published wheel (#2737).

### Dependencies
- Go: aws-sdk-go-v2 1.49.1, s3 1.118.1, kms 1.64.1, sts 1.56.1, iam 1.71.0, cloudwatch 1.78.1 and
  pricing 1.52.0; smithy-go 1.29.0; otel's stdouttrace 1.48.0; x/term 0.49.0 and x/text 0.45.0,
  with the nested modules tidied (#2685); substrate 0.137.0 (#2715).

### Corrections
- **Correction to v0.54.0's entry "A left-out direct file's earlier object is deleted or counted"**
  (#2311, #2602). Over HTTPS, aws-sdk-go-v2 sends a PUT's checksum as a trailer computed from the
  bytes as they are sent, so S3 stores a file that changed while it was read, and answers `200`;
  only CargoShip's own checks of the file find the change. The object is deleted when any of the
  file's uploads stored one, or may have, whichever upload that was.
- **Correction to v0.54.0's entry "A resume sweeps the stopped run's object of a direct file it
  leaves out"** (#2311, #2602). Over HTTPS the resume's uploads store over that object, and it is
  deleted once the manifest is stored, as an upload's is; a run that doesn't or can't delete it
  names it on stderr and counts it in the budget. Only where S3 refused each of the resume's
  uploads, as it can over plain HTTP, does the sweep remove it.
- **Correction to v0.52.0's upgrade note on a `.pre-compact.bak` left by an earlier release**
  (#1853, #1905, #2659), which says to copy it elsewhere and delete it if no prune is running. That
  is right only for a backup beside a manifest that builds on the version before it. From this
  release, a backup beside a compaction, a manifest that records no `previous_manifest_id`, is what
  marks a compaction an earlier release stored as one to `balance`: once it is gone, `balance` can't
  tell, for a version whose merged entries are in a layout it doesn't attribute, and can move or
  delete another upload's data. Run the check this release's `dataset prune` prints on the version's
  manifest first: keep and mark the backup where it prints `COMPACTION`, delete it only where it
  prints `BUILDS-ON`, and do neither otherwise.
- **Correction to v0.52.0's entry "A direct upload stores its files under the prefix as typed"**
  (#2052, #2689), which says the readers and `delete` find the files of the uploads stored before,
  from v0.31.0 on. For a version a `dataset prune` before v0.52.0 compacted, the readers didn't read
  the merged versions' files under the cleaned prefix, and failed, until this release, and `delete`
  keeps those files and names them.

## [0.54.0] - 2026-12-20

The fixes from audit 6 (#2295). Reads now judge the KMS key an encrypted manifest is sealed under,
and the data below it, and the writers judge the versions they build on: a change of key is trusted
only when both keys are, or after a full version under the new key (#2300, #2363, #2415, #2416,
#2515, #2569, #2575). A resume reads again what the interrupted run stored, and stores again a file
whose bytes changed (#2369). `sync` and `migrate` stop cleanly on a signal (#2314). `dataset prune`,
`delete` and `balance --execute` refuse a version with a file an old balance misplaced, until
`balance --repair` (#1940, #2450). `delete`, `scuttle` and `budget reconcile` handle the uploads
that releases before v0.52.0 stored under a doubled-slash or rooted prefix (#2141, #2484, #2486,
#2545, #2568). `estimate`, `analyze` and `cost estimate` keep the one-time upload out of their
monthly figures, and claim only what chunking saves (#2522, #2537, #2546). The manifest and archive
formats are unchanged, apart from one new optional manifest field (#2297). The accrual ledger and
the listing record gain format 2, which v0.52.0 through v0.53.0 refuse (#2306, #2275, #2280, #2539).

### Upgrade notes
What to do for each change is on the upgrading page (`docs/start/upgrading.md`).
- **Upgrade every machine that shares a budget store together** (#2306, #2275, #2280, #2539). The
  accrual ledger is written in format 2 once it holds a resumed upload's entry, a STANDARD_IA,
  ONEZONE_IA or GLACIER_IR entry that records its small objects, or a carried-forward entry this
  release re-prices to its ceiling. v0.52.0 through v0.53.0 refuse a format-2 store, and every
  upload a cost budget applies to. Run `cargoship budget status <project>` with this release on one
  machine first: it writes nothing, and warns of an entry the next save re-prices. A
  `budget reconcile --apply` can write the listing record in format 2, which older releases'
  `budget reconcile --apply` refuses.
- **A change of KMS key needs both keys trusted, or a full version** (#2300, #2363, #2415, #2416).
  After a move to a new key, pass `--trust-manifest-key OLD --trust-manifest-key NEW` to reads and
  `--trust-manifest-key OLD` to `sync` and `upload --incremental`, or list the old key in a signed
  fleet config's `trust_manifest_keys`. Or write one full version:
  `sync --force --kms-key-id NEW --encrypt-manifest` (for a fleet writer, the one a refused cycle
  names in full).
- **`delete` lists `/PREFIX/uploads/` and `/PREFIX//uploads/` for a dataset with a version a release
  before v0.51.0 wrote** (#2141, #2545), and for one with a version that records a rooted prefix. A
  role whose `s3:ListBucket` covers only `PREFIX/*` is refused, and nothing is deleted, with no flag
  past it: allow those two prefixes too.
- **New exit 2s:** a config file that sets one of the `security` keys nothing enforces
  (`allowed_regions`, `allowed_storage_classes`, `blocked_extensions`, `max_file_size`) refuses
  `upload`, `sync`, `create upload`, `resume`, `migrate` and `ghostship run`, and
  `config --validate` exits 2 for those keys and for a budget under `cost_control` (#2318, #2330).
  Also: `upload --resume` with a `--tag-chunks`, `--enable-dedup`, `--no-file-checksums`,
  `--compression-level`, `--shard-strategy` or `--frame-size` other than the upload's (#2313,
  #2386); `create upload --shards` over 32 (#1440); `--interval` with `--once` (#2316); tracing,
  alert-channel and observability flags that do nothing (#2316); `scuttle --prefix ""` (#2315);
  `upload --git-metadata` outside a git work tree (#2317); and `dataset diff` with a selector that
  can't name a version, or that names nothing in the listing, though one naming a version number the
  listing lacks (`v99`) still exits 1 (#2319).
- **New exit 1s:** `fleet monitor --once` for a writer that warned or a budget it couldn't check
  (#2327, #2352); `upload --resume` when the resume states can't be read (#2385); a failed
  `upload --dvc-stage` or git run (#2317); `migrate --delete-original` whose delete failed (#2320);
  `resume clean` that couldn't remove everything (#2319); `balance --dry-run` of a copy (#2450);
  `delete` whose listing of `/p/uploads/` or `/p//uploads/`, for the versions that depend on the
  upload, fails, and of an upload with no manifest whose objects are under a rooted root (#2141,
  #2545); `delete` of a copy of an interrupted upload whose partial manifest records the rooted
  prefix (#2514), and of an upload a version under `/p/uploads/` it can't read may build on (#2543),
  both of which v0.53.0 deleted with exit 0; a `delete` that ends in `Deletion incomplete` as its
  role may list the cleaned prefix but not delete there (#2568); `scuttle` while a rooted root holds
  an upload's data (#2141); and an error a command meets as it runs, whatever path it quotes, which
  exited 2 (#2319).
- **Signals:** `sync`, `migrate` and `ghostship run --once` exit 130 or 143 on SIGINT or SIGTERM
  (#2314, #2392).
- **Output:** warnings from uploads, syncs and resumes are on stderr (#2420, #1440). On Windows,
  printed commands are quoted for PowerShell (#2046). The text of `estimate --show-comparison`,
  `analyze` and `cost estimate` changes, and so do what three of `estimate`'s JSON figures mean
  (#2522).
- **Don't downgrade while a restore job saved by this release waits** (#2458).

### Security
- **The key an encrypted manifest is sealed under is judged** (#2300, #2396, #2415). An encrypted
  manifest sealed under another KMS key than the version it builds on, or than its data, or whose
  data is stored outside KMS, is refused by `restore`, `restore jobs download`, `download`,
  `browse`, the shell, `verify --deep` and the `dvc` commands, and warned of, for a change of key
  between manifests, by the commands that read only manifests. v0.53.0 trusted any encrypted
  manifest it could open. A change of key is trusted only when `--trust-manifest-key` names both
  keys; an encrypted version's own data under another key needs only the key it is sealed under.
  Data stored before v0.44.0 with its version gets a warning instead.
- **Writers judge the encrypted versions they build on** (#2363, #2416). `sync`, `upload
  --incremental`, their resumes and `ghostship run` build only on encrypted versions sealed under
  their own key, or one `--trust-manifest-key` (or a signed config's `trust_manifest_keys`) names,
  and judge an encrypted version over a plaintext one by the data below it. They refuse a version
  read from an encrypted manifest whose content records no manifest encryption.
- **A sealed version is judged by the plaintext versions below it** (#2515, #2541, #2562, #2569,
  #2575, #2579, #2586). A move to a new key through plaintext versions, or through a sync that only
  deleted files (#2501), is a change of key. A plaintext version below one whose data can't be
  checked, is missing, was stored over, is under another key than its manifest records, has sampled
  objects under two or more KMS keys, or has its own data outside KMS since v0.52.0 under a recorded
  key, leaves the sealed version unchecked or refused. Where no key can name that data, no trust
  flag gets past it. A recorded alias is resolved with `kms:DescribeKey`; where the role can't
  resolve it, data S3 dates after that manifest, when the manifest isn't stored under the data's
  key, shows no key, and the seal key is refused until it is trusted, for writers under their own
  key too. `--trust-plaintext-manifest` trusts no key through a plaintext version whose own check it
  gets past. Data a sealed version names under another upload's root, under another key, is a change
  of key when the version builds on another, whether or not its own data is seen (#2579).
- **Data stored over since its manifest isn't taken as evidence of a version's key** (#2397, #2562).
  A version's next data objects are judged when one outside KMS is dated after its manifest, and a
  `HEAD` that fails at any sample counts: a throttle, 5xx or network failure leaves the version
  unchecked, and a read says to run it again. Data under a KMS key that S3 dates after a manifest
  that records no key, and isn't stored under that key, is stored over too, where v0.53.0 took that
  key as the version's: one written before v0.44.0, which v0.53.0 read with a note, is refused
  unless `--trust-plaintext-manifest` is passed.
- **A version that stores no data of its own is judged by what it names** (#2495): a compacted
  deletion-only version by the pruned versions' objects, and a version naming no data by how its
  manifest is stored.
- **A resume trusts a partial manifest only when it is sealed under the upload's key** (#2364). A
  plaintext partial beside an encrypted one is refused, and `create upload --resume` on another
  host checks how up to 8 stored objects are encrypted before it stores the rest.
- **A restore no longer retrieves, reads or prices a chunk whose read it would refuse** (#2148,
  #2458): an archived chunk, or a GLACIER_IR, STANDARD_IA or ONEZONE_IA one, under a manifest it
  doesn't trust. A job's download HEADs each object, and doesn't read one its restore didn't price
  under `--max-restore-cost`.
- **Every zstd decoder's window is bounded** (#2303): 8 MiB for chunks, which is the most any
  release writes, and 128 MiB for `migrate`'s archives. Before, a frame declaring more made the
  decoder allocate up to 512 MiB per chunk.
- **A ghostship cycle reads its watch path through one handle** (#2273), so a link put on the path
  between its checks no longer has the cycle store another tree.
- **A saved fleet config baseline keeps its one config per version** (#2408). A pulled config with
  the same version and other bytes, or unbound over a bound baseline, is no longer saved over it.
- **Writer IDs from S3 keys are checked and made printable** (#2305). A key under `writers/` with an
  ID no agent can have is shown unhealthy and alerted on, and its heartbeat isn't used. The alert
  email, the Slack project field (#2352) and `fleet status` drop characters that don't print.
- **Printed paths and IDs drop control characters** in `delete`'s and `dataset prune`'s dropped-file
  warnings and refusals (#2387, #2299), and printed commands quote what the shell would act on
  (#2046).
- **`browse` and the shell's `get`, `cat` and `head` refuse a file outside the version's source
  root** of a chain uploaded from more than one directory, as `download` does (#2302, #2366).

### Fixed: uploads
- **Warnings are on stderr** (#2420, #1440). A failed partial-manifest save or deletion, a failed
  resume listing, a local state that couldn't be saved, deleted or marked completed, a failed
  workload estimate and cleanup's warnings were printed on stdout without `--json`.
- **A left-out direct file's earlier object is deleted or counted** (#2311). When an earlier upload
  of a file left out for changing stored an object and later ones were refused, the object stayed
  billed, with no warning and no count.
- **An `--enable-dedup` copy whose original changed after it was hashed is left out** (#2309),
  exit 1, where it was recorded and didn't restore. A file that became a copy after the scan is
  recorded as it was hashed.
- **On Windows, a file's ChangeTime is compared too** (#2418), in each check of whether a file
  changed, so a same-size rewrite whose writer set the last write time back is caught there as it
  is on Linux and macOS.
- **A failed `--git-metadata` or `--dvc-stage` extraction is refused** before anything is stored
  (#2317): exit 2 for a source outside a git work tree, or in one with no commit, exit 1 when git
  fails or a `dvc.yaml` or `dvc.lock` can't be read. Each only warned, and the upload went on
  without the metadata.
- **An upload stopped by a signal before it stored anything says so** (#2392), where it said to
  run the command with `--resume`, which found no state.
- **`create upload --shards` is capped at 32**, as `upload --shard-count` is (#1440).
- **`migrate`** says when its final manifest may or may not be stored, and names the upload to
  check before migrating again (#2314, #1622). `--delete-original` exits 1 when the delete of the
  original fails (#2320).
- **A 32-bit build's `hash_based` load balancing no longer panics** (#2560, library only):
  `pkg/aws/s3` takes its batch index in `uint32`.

### Fixed: resumes
- **A resume re-reads what the interrupted run stored** (#2369). It skipped a stored file on its
  size and mtime, so a file rewritten at the same size with its mtime put back kept its old bytes.
  Where checksums were recorded, it now reads each stored file again and compares it, checks the
  file is still the one it read, and stores again a file that changed or that it can't read.
- **A resume sweeps the stopped run's object of a direct file it leaves out** (#2311), which no
  manifest named and which stayed billed, uncounted.
- **A resume doesn't store over or sweep what another upload's manifest it can read names** (#2381,
  #2417, #2422). It is refused when another upload's manifest names an object stored under its ID,
  or the upload has a manifest under another spelling of its prefix. It keeps each object another
  manifest names, and books those it keeps when the manifests can't be read.
- **A resume reports the copies a direct run before v0.44.0 left** (#2312), which no manifest
  names, without deleting them, and refuses to store at such a copy's key.
- **A resume replaces the entry of a file that became a copy** under `--enable-dedup`, and of one
  that stopped being one (#2310).
- **`upload --resume` keeps the upload's settings** (#2313, #2386): `--tag-chunks`,
  `--enable-dedup`, per-file checksums, compression level, shard strategy and frame size. A flag
  that asks for another value exits 2. It took them from its flags.
- **`upload --resume` refuses when the resume states can't be read** (#2385), exit 1, where it
  started a new upload under a new ID.
- **A resume state that can't be made private is saved, with a warning** (#1440), where the save
  failed and the run kept no state.
- **`cargoship resume` refuses an upload ID that can't name a state**, exit 2, and `resume clean`
  exits 1 when it couldn't remove everything (#2319).

### Fixed: sync and ghostship
- **`sync` and `migrate` stop cleanly on SIGINT and SIGTERM** (#2314). Each keeps what it stored,
  saves its partial manifest and resume state, aborts its multipart uploads, and exits 130 or 143.
  The signal killed them. A sync (without `--writer-id`) saves a partial manifest while it runs.
- **`ghostship run --once` exits 130 or 143 on a signal** (#2392), and the heartbeat of a cycle a
  signal stopped is written. A second signal ends `ghostship run` at once (#2314).
- **A chain with a version held rooted gets a full version** (#2141). `sync`, `upload --incremental`
  and a ghostship cycle that reads its manifests store a full version that continues the dataset,
  where v0.53.0 refused. `upload --incremental` gains `--max-delete-percent`, and `--json` gains
  `sync_type` and `full_version_reason`.
- **A chain whose parent's manifest is only under the rooted prefix is read** (#2486), and a full
  version is stored, where v0.53.0 refused with NoSuchKey.
- **The chain-data check lists the uploads tree once** (#2298), not each version's root and its
  legacy twin: 2 LISTs on a chain of 30 versions, where it made 60. A cycle finds the versions a
  prune left without a manifest in one listing too (#2378).
- **A file/directory change whose names differ only in case is replaced** on a source that ignores
  case (#2297). Each version records `source_folds_case`.
- **A ghostship cycle stopped by a signal names the interruption** in its `last_error` (#2314).

### Fixed: delete, prune, balance and scuttle
- **A version with a file an old balance misplaced is refused** by `dataset prune`, `delete` and
  `balance --execute` and `--dry-run`, until `balance --repair` (#1940, #2450).
  `--accept-unresolved` accepts a file whose order can't be told.
- **`dataset prune` refuses a version read sealed that says it isn't**, and so does `balance`,
  with the writers' tampering message (#2452, #2463). Prune planned such a version as plaintext.
- **`dataset prune` checks the objects its compactions name before it writes anything** (#2438).
  It compacted a version, then refused the deletes and blamed another command.
- **`dataset prune` refuses to compact a copy whose keys name the bucket it was copied from**
  (#2154), and doesn't compact a version another command changed since it listed it (#2470).
- **`dataset prune` names a file/directory type change** as the cause of an unrecorded-drops
  refusal (#2299).
- **`dataset prune`'s refusal of a dataset held rooted names the way to prune it** (#2594): move
  each such version's objects under `PREFIX/uploads/<id>/`, or `delete` the version (once a full
  version builds on none of them, deleting the versions before it newest first). v0.52.0 and v0.53.0
  said to keep its versions until #2141 was fixed, and #2141's fix doesn't change prune.
- **`balance --execute` that moves nothing stores nothing** (#2542).
- **`delete` deletes an upload stored under `/p/uploads/<id>/`** by a release before v0.44.0
  (#2141), where v0.53.0 refused, and records what it deletes there in the budget store (#2583). It
  lists there for dependents, and refuses an upload with no manifest that has objects there, saying
  what it knows: a manifest listing that failed, or a refused read (#2549).
- **`delete` aborts a multipart upload left open under the rooted prefix** (#2484), refuses a copy
  of an interrupted upload whose partial manifest records the rooted prefix (#2514, #2577), and
  refuses when S3 refuses the read of a version there that may build on the upload (#2543).
- **`delete` deletes an interrupted direct upload's files under the cleaned prefix** (#2568), for
  a prefix with an interior `//`, `.` or `..`, where v0.53.0 left them billed and said `Deletion
  complete!`.
- **`delete --allow-relocated` names the copy it deletes**, not its original (#2521).
- **A delete of an interrupted upload counts as `Already gone` only what it looked for** (#2521),
  and says how many objects its partial manifest names outside the roots it lists.
- **A root holds a manifest only by a manifest object's name** (#2169), not any `manifest.…` file.
- **`.pre-compact.bak` is found for a version stored under `/p/uploads/`** (#2144).
- **`scuttle` refuses while a rooted root holds an upload's data**, in `ghostship scuttle
  --purge-data` too (#2141). It deleted the manifest and left the data billed. It refuses an empty
  `--prefix`, which targeted the whole bucket (#2315).
- **`delete` of an upload with nothing stored says so** (#2331), not `NoSuchKey` twice.
- **A self-built 32-bit binary's `balance --execute` refuses chunk IDs an int can't hold** (#2500),
  before it writes anything. A windows/386 build of v0.52.0 to v0.53.0 numbered about half of its
  runs' new chunks with negative IDs: accrual refuses those chunks, and their keys weren't
  recognized as a balance's. Release builds weren't affected.

### Fixed: restore and the other readers
- **`--skip-existing` keeps only a regular file** (#2301). A directory or symbolic link at a file's
  path counted as kept.
- **The shells split a command line as a POSIX shell does** (on Windows, as Windows programs read
  their arguments) (#2366), and a restore names the chunk it can't decode or check.
- **`dvc export` keeps only a regular `.dvc` file** (#2366), and refuses an export whose two files
  share one sidecar on a disk that ignores case (#2413).
- **`restore --dry-run` says when the restore would be refused** (#2146), without writing at the
  destination, with the restore's reason on a read-only mount (#2476, #2504).
- **A Glacier restore tries writing at the destination before it requests a retrieval** (#2459).
- **A file `--skip-existing` kept, and that is gone by the read, isn't restored unpriced** (#2475,
  #2482, #2512). A job's download no longer restores one it kept when it judged the objects it
  reads, and a restore no longer reads one its pre-flight kept, whatever the object's storage class.
  Each fails the file and says to run again.
- **A restore names a probe or temporary file it couldn't remove** from the destination (#2490,
  #2533).
- **An upload a `sync` before v0.44.0 stored under `/p//uploads/` is read** by `info`, `list`,
  `verify`, `restore` and `delete` (#2545).
- **A manifest under `/p/uploads/<id>/` that records another prefix is refused** (#2486).

### Fixed: verify
- **Plain `verify` judges the key of a version whose data it didn't find** (#2464), and when a
  `HEAD` of that data failed too, it says both: the key refusal, then the failed `HEAD` on a line of
  its own (#2505).
- **Plain `verify` HEADs a compacted deletion-only version's pruned objects** (#2495), and an
  encrypted version's own data (#2300).
- **`verify --deep` reports the files a version's mark accepted as unresolved** (#1940).
- **A plaintext version judged by an older version's data says its own wasn't seen** (#2570), in
  every reader's refusal and in plain `verify`, and to check that its data objects are there and
  readable before trusting it, where it blamed the key. The verdict is unchanged.

### Fixed: budgets and cost
- **Accrual documents with `resumed`, or with `small_objects` in STANDARD_IA, ONEZONE_IA or
  GLACIER_IR, are written in format 2** (#2306). A v0.52.x save erased the fields, and v0.53.0 then
  billed those entries low. This corrects v0.53.0's note that older releases ignore them.
- **Each small object is billed at its class's minimum** in `migrate`, manifest records,
  reconcile's entries and a resume's deletions (#2275).
- **A carried-forward entry stored above its ceiling is re-priced once, to it** (#2280).
- **An adopted entry's first calendar month is floored at its record's cost** (#2455).
- **A failed accrual save warns what adoption would lose** (#2308).
- **A `create upload --resume` books what the interrupted runs stored** from the partial
  manifest's start (#2307, #2365).
- **`budget reconcile` no longer counts a pre-v0.52.0 direct upload's files twice** (#2110, #2457,
  #2480, #2532). The new `counted_twice` code closes one of the two entries at the run's
  snapshot, with no early deletion for the part counted twice.
- **A deletion of an upload's own data at `x//y` is booked** (#2539). The listing record records
  `files_at`, which makes it format 2.
- **`budget reconcile` holds an entry whose data is under its rooted root** (#2141), and keeps a
  settled record's upload and location so it doesn't hold it after this release settles it (#2587).
- **No figure is gated on a fused float's rounding** (#2556, #2576): `will_exceed_*`, the
  recommendation tiers and `PricingManager`'s shares are false or the tier below exactly at their
  threshold, on every architecture.
- **`cargoship-cost`** (internal, not shipped): a `--config` file keeps the defaults of the keys it
  leaves out (#2395), and its region and `s3.storage_class` take effect (#2400).

### Fixed: estimates and analyze
- **`estimate --show-comparison` saves the one-time upload once, in the first year** (#2522). The
  monthly and annual savings, and `savings_percentage`, no longer add the upload's PUTs to every
  month.
- **`cost estimate` gives each month apart from the upload's one-time cost** (#2546).
- **An increase is said to be one** (#2488, #2503), not a negative or `-Inf%` reduction, and a
  bound is rounded the way it errs.
- **Only what chunking saves is claimed** (#2503, #2537), and a saving under a cent reads as one. A
  negligible saving is no reason to migrate (#2506).
- **Minimums and the monitoring fee are billed by each object's size** (#2444, #2469) in
  `estimate`, `analyze` and `lifecycle --estimate-size`, else at the bound that errs against
  CargoShip.

### Fixed: fleet
- **`fleet monitor` alerts on an unreadable heartbeat, a failed listing** (#2304), **a writer
  whose last cycle warned** (#2327) **and a budget check that failed** (#2352). `--once` exits 1 for
  the last two.
- **An agent's refusal says what its full-version command stores** (#2497, #2518): for an agent with
  no KMS key, or with a key and no `encrypt_manifest`, that it stores a plaintext manifest; v0.53.0
  said it kept the source's encryption.
- **A cycle says an ancestor held rooted is held rooted**, not deleted or lost (#2492).
- **`ghostship run` tightens its unfinished-uploads directory**, and warns once when it can't
  (#1440).

### Fixed: the CLI
- **The `security` policy keys nothing enforces are refused** (#2318), and `config --validate`
  fails what the commands refuse (#2330).
- **Flags that do nothing are refused, exit 2** (#2316): tracing flags without `--tracing`, another
  channel's flags on `alerts configure`, `--pprof-addr` without `--pprof`,
  `--allow-public-observability` without `--pprof` or `--prometheus-addr`, and `--interval` with
  `--once`.
- **Exit codes** (#2319): an error a command meets as it runs exits 1, whatever path it quotes, and
  `dataset diff` with a selector that can't name a version exits 2 before it lists anything.
  `dataset diff` with an upload ID goes ahead while another manifest can't be read (#2392).
- **`--json` gaps and stdout slips** (#2320): the error object for errors raised before the run,
  `dry_run` and `direct` in `sync --json`, a document for an empty tree from
  `estimate --format json`, and `migrate`'s errors and `download --files`' warning on stderr.
- **Printed remedy commands are quoted for the platform's shell** (#2046): PowerShell on Windows.
- **Wording:** `budget status` says `(1 day)`, `budget set --period fixed` logs `period=fixed`
  (#2331), time hints use a past date (#2391, #2328), and sync's `--exclude` help no longer says
  "leave out" (#2357).

### Changed
- **The accrual ledger and the listing record gain format 2** (#2306, #2275, #2280, #2539), which
  v0.52.0 through v0.53.0 refuse. The ledger gains the optional `duplicate` (#2480) and `recorded`
  (#2587) fields, which keep it format 1.
- **The manifest gains the optional `source_folds_case`** (#2297). Older releases ignore it.
- **A restore job records `refused_chunk_keys`, `read_classes` and `max_restore_cost`** (#2148,
  #2458). An older release that saves the job drops them.
- **`info` and `verify` print the key** an encrypted manifest is authenticated as sealed under
  (#2300).
- **Go API:**
  - `pipeline.Job.ArchiveSize` is an `atomic.Int64`, aligned on 32-bit platforms (#2534).
  - `compression`'s `Decompress` refuses a zstd window above `compression.MaxZstdWindow` (8 MiB);
    the new `compression.NewForeignDecompressor` accepts up to `MaxForeignZstdWindow` (128 MiB)
    (#2303).
  - `pkg/staging` and the staging transporter (library only; the CLI never stages): constructors
    return errors for a part or chunk size under 5 MiB (#2025); a staged part holds every byte
    (#2439); a duplicate shares the bytes it duplicates, and a similar chunk is staged with its own
    bytes, as a plain store (#2449); `MaxStagingMemoryMB` is a byte cap, and a cap under one part is
    refused (#2477, #2481); the deduplicator compares MinHash sketches, keeps no copy of a chunk's
    bytes, and deprecates `ChunkHashInfo.ChunkData` (#2494); `EnableContentAnalysis` is honoured
    (#2498); patterns are cached by the whole window (#2535); and concurrent analyses of the same
    bytes keep one entry (#2540).
  - `cost.SavingsBreakdown`, from `PricingManager.EstimateWithComparison`, takes
    `estimate --show-comparison`'s new meanings of `TotalMonthlySavings`, `AnnualSavings` and
    `SavingsPercentage` (#2522).
  - `pkg/testutils` (`LeakDetector` and the goroutine snapshot helpers) is removed (#2473).

### Added
- **`--trust-manifest-key`** on the readers (`browse`, `dataset diff/list/versions`, `download`,
  `dvc export/stages/status`, `info`, `list`, `restore`, `restore jobs download`, `shell` and
  `verify`; #2300), and on `sync`, `upload --incremental` and `ghostship run` with
  `SOURCE_DIR S3_URL` (#2363), and **`trust_manifest_keys`** in a signed fleet config (#2416), which
  `ghostship validate-config` warns of when an entry is the config's own `kms_key_id`, needed only
  where a refused cycle names it (#2562).
- **`upload --incremental --max-delete-percent`**, and `sync_type` and `full_version_reason` in
  `sync --json` and `upload --incremental --json` (#2141).
- **`--accept-unresolved`** on `dataset prune` and `delete` (#1940), and with `balance --execute`
  and `--dry-run` (#2450).
- **`lifecycle --estimate-objects`** (#2444, #2469), and `projected_costs.per_object_at_most` in
  `analyze --json` (#2469).
- **`restore --dry-run --json`'s `may_refuse`** (#2146) and **`refused_chunks`** (#2148).
- **`cost estimate --json`'s `monthly_cost`, `one_time_cost`, `monthly_cost_list_net` and
  `one_time_cost_list_net`** (#2546).
- **`budget reconcile`'s `counted_twice` code** (#2480).
- **`fleet monitor`'s `unreadable`, `list_failed` and `warned` conditions**, and `unreadable=` and
  `warned=` in its pass summary (#2304, #2327).

### Documentation
- **Docs review 6** (#2296): the upgrading page framed for v0.53, with a release step that keeps it
  framed (#2321); a "Changed in v0.53.0" box on the exit-codes page (#2323); v0.53.0's guarantees in
  the capability matrix (#2325); a "Backing up live data" page, linked from the snapshot advice
  (#2326); v0.53.0's recovery scenarios, and how to remove a left-out file's object (#2324); an exit
  1 with `skipped_files` explained (#2322); `use_aws_pricing_api`, past-dated examples and the #2209
  claim corrected (#2328, #2391); the #2204 troubleshooting row's delete command; and the remaining
  P2 items (#2329).
- **Fleet monitor's new conditions** on the alerts and exit-codes pages (#2304, #2327).
- **v0.53.0's real-AWS report row** in the verification report (#2190).
- **Where `allow_scope_expansion` goes, and removing what an interrupted v0.31.0–v0.43.x direct
  upload to a prefix such as `x//y` left under `x/y/uploads/<id>/`**, in the resuming guide and a
  troubleshooting row (#2596).

### Testing
- **Date-dependent tests fixed** (#2350, #2445, #2446): budget gate and adoption tests used the
  wall clock, so they failed on some days of the month.
- **Flaky tests fixed:** the held-chunks restore's heap is read after each collection (#2436), two
  load tests wait on the work, not a duration (#2462), and an interrupt test counts only the held
  save as abandoned (#2599).
- **32-bit builds are built and vetted in CI** (#2500), and the dry run's reasons are proved on real
  read-only mounts (#2508).

### Dependencies
- Go: aws-sdk-go-v2 1.49.0, config 1.33.26, s3 1.117.1, transfermanager 0.6.2, iam 1.70.0 and sts
  1.55.0; substrate 0.134.0; otel 1.48.0; x/sys 0.51.0, sqlite 1.64.0, go-git 5.19.4, bubbletea
  1.3.11 and go-strftime 1.2.0, with the nested modules tidied (#2281–#2290, #2343).

## [0.53.0] - 2026-12-14

The fixes from audit 5 (#2190). A file that vanishes, is replaced or keeps changing while a run
reads it is left out: the run stores and records the rest, and exits 1 (#1766). A file rewritten
in place while it is read is no longer stored torn (#2200, #2235). Every resume checks that what it
skips is still stored, and refuses a source that lacks more of the stopped run's files than its
cap allows (#2201, #2204). Budgets book a resumed upload from its first run, bill small objects at
their class's minimum size, and no longer book an overstatement every month, for a record adopted
outside us-east-1 or for carried-forward totals (#2198, #2199, #2266, #2278). A restore compares
names as the destination does, and refuses more of what it would fail before any Glacier
retrieval (#2192, #2193, #2234, #2235). The plaintext-manifest guard judges a version over an
encrypted one by the dataset's key (#2232). The manifest and archive formats are unchanged. The
accrual ledger's entries gain two optional fields, which releases before this one ignore (#2198,
#2199).

### Upgrade notes
What to do for each change is on the upgrading page (`docs/start/upgrading.md`).
- **New exit 1s:**
  - A file that vanishes after the scan, is replaced, or changes during each of its reads or PUTs
    is left out (#1766). `upload`, `sync`, `create upload`, `resume` and `migrate` store every
    other file, write the manifest without it, name it on stderr and in `--json`
    (`skipped_files`), and exit 1. A sync or ghostship cycle that left files out is a heartbeat
    warning, not an error, and `sync` and `ghostship run --once` exit 1. A run that leaves out
    more than its cap (50%, or `--max-delete-percent` / `max_delete_percent`) still fails with no
    manifest.
  - A file that changes while a chunked upload reads it is left out, after up to three reads in a
    chunk of three or more files (#2200). A direct upload now compares the file's change time too
    (#2235). An active log, database or VM image can be left out of runs that stored it, torn,
    before.
  - A resume whose source lacks more than half of the files the stopped run stored, or more than
    the sync's cap, is refused (#2204).
  - `sync`, and a ghostship cycle that reads its manifests, refuse a chain whose older versions
    lost data objects (#2196). A write-only writer uploads a full version instead (#2233).
  - `access-check` of a bucket it can't reach (#2209), `download --files` naming a path the
    manifest doesn't hold (#2210), and an `upload` whose `--generate-dvc-files` or `--dvc-auto`
    step fails (#2213). The upload is kept.
- **New exit 2s:** a config file that sets a budget now refuses `upload`, `sync` and `resume`
  before they print anything, including runs with nothing to upload, which went through with the
  budget unenforced (#2217). More flags are refused where nothing read them (#2208, #2212, #2213):
  `ghostship run --public-key` or `--config-baseline-dir` without `--config-url`, and `--strict`
  with `SOURCE_DIR S3_URL`; `lifecycle --prefix` without `--template`; two `config` modes at once;
  `--region` on `cost history` and `cost budget`; `upload --dvc-output-dir` without
  `--generate-dvc-files`; `restore jobs check --job-id A B`; `verify --quick --deep`; and
  `balance --yes` or `--tag-chunks` without `--execute`.
- **Budgets can read higher:**
  - A resumed upload's accrual entry starts when its first run started, so a window counts the
    storage between the interruption and the resume (#2199). Every resume's gate prices the stored
    part from then, and `cargoship resume`'s gate now counts the whole upload, in the volume quota
    too.
  - Where the run knows each object's size, an object in STANDARD_IA, ONEZONE_IA or GLACIER_IR is
    billed at no less than 128 KB, and INTELLIGENT_TIERING's monitoring fee is charged on each
    object of 128 KB or more (#2198). The gate prices a direct upload this way.
  - Either can refuse an upload or a resume the gate passed before: raise the budget, or pass
    `--ignore-budget`.
  - Two figures read lower:
    - A legacy record adopted outside us-east-1 with no Price List price for its region accrues
      at no more than its class's dearest regional rate, not at its cost over the table's every
      month: about 21 times DEEP_ARCHIVE's rate for one charged at the staging rate (#2266,
      #1391). Entries already adopted keep their rates until `budget reconcile --location …
      --apply` re-prices them.
    - A new carried-forward entry accrues at no more than STANDARD's ceiling, ×1.94 its table
      rate, after its first month (#2278). Carried entries already stored keep their rate, and
      no command re-prices them yet (#2280).
- **Plaintext manifests:** a plaintext version over an encrypted one that is stored under another
  KMS key is refused by every reader and writer, and plain `verify` warns of it (#2232). A
  deletion-only version written after a key rotation reads again (#2194).
- **Restores:** on a case-insensitive APFS volume, names that Unicode case folding makes one
  (`ſ.txt` and `s.txt`) are refused as two files at one path (#2192). Before, one silently
  replaced the other. A file that other files restore under is refused as a whole (#2235).
- **Fleet:** `fleet status` shows a writer whose heartbeat is stale as `NO (stale)` (#2207). On
  Windows, a junction or volume mount point in a watch path needs `follow_root_symlink` (#2205).
- **`create upload --skip-existing`** is deprecated and has no effect: every resume checks what it
  skips (#2201).

### Security
- **A plaintext version planted over an encrypted one is refused** (#2232). Any principal that may
  write to the bucket can store objects under the AWS managed `aws/s3` key. With it, a principal
  without the dataset's key could plant a plaintext HEAD over a dataset written with
  `--encrypt-manifest`, with a dummy data object of its own, or none, and tombstones over the real
  files. It could also plant a version that names an encrypted version's objects. Every reader
  accepted both. A plaintext version that builds on an encrypted one is now judged against that
  version's data key. Stored under another key, it is refused by `restore`, `download`, `browse`,
  the shell, `verify --deep`, `sync`, `upload --incremental` and a ghostship cycle, and plain
  `verify` warns. One written before v0.52.0's release is noted instead. A dataset without
  `--encrypt-manifest` stays open to such a plant. `docs/project/security.md` says so, with a
  bucket-policy mitigation.
- **A Windows junction in a ghostship watch path is a link** (#2205). Since Go 1.23, `Lstat` gives a
  junction or volume mount point no `ModeSymlink`. So a junction in a watch path, or above it,
  needed no `follow_root_symlink`, wasn't pinned, and was followed after it was repointed, which
  reopened #1417's scope escape. `mklink /J` needs no privilege. Such a path is now refused without
  `follow_root_symlink: true`, and pinned with it.
- **A ghostship cycle checks its watch root again before and after the scan** (#2206). A local user
  who could write to a directory above the watch path could swap it for a link between the cycle's
  check and its scan, and the cycle backed up another tree under the watch path's name. The cycle
  now pins the directory and checks it just before the scan, just after it and just before the
  upload, and stores nothing if it changed. On Linux this also catches a share mounted or
  unmounted at the watch path during a cycle.
- **`ghostship run --public-key` needs `--config-url`** (#2208). Only a pulled config is verified,
  so `--config FILE --public-key KEY` ran the file unverified while the key suggested a check. It
  now exits 2, as do `--config-baseline-dir` without `--config-url` and `--strict` with
  `SOURCE_DIR S3_URL`.

### Fixed: uploads
- **A file that vanishes, is replaced or keeps changing no longer fails the run** (#1766). A file
  deleted after the scan, one another file was renamed over (#1732), and one that changed during
  each of its reads or PUTs failed its chunk, and so the whole run, which recorded nothing. On a
  live share every busy sync failed. The file is now left out. The run stores and records every
  other file and writes its manifest without it, names it on stderr (the first 50) and in `--json`
  (`skipped_files`, with `error` and `exit_code`), and exits 1. The rest of its chunk is stored,
  and a chunk whose every file is left out stores nothing. In direct mode, the object of a file
  that changed during every PUT is deleted once the manifest is stored; a ghostship writer, which
  can't delete, warns and books it as undeleted. A run that leaves out more than its cap still
  fails, with no manifest, as a share unmounted mid-run would look: 50% for `upload` and `create
  upload`, `--max-delete-percent` for `sync`, `max_delete_percent` for a ghostship cycle. `migrate`
  exits 1 when its upload left files out, and `--delete-original` keeps the original archive.
- **A file rewritten in place while it is read is no longer stored torn** (#2200, #2235). A chunked
  upload checked a file only before reading it, so a same-size rewrite (a database, a VM image) was
  stored as old bytes then new ones, under the old modification time and the torn bytes' checksum,
  and `verify --deep` passed it. Both archiver paths now check the open file's size, modification
  time and, except on Windows, status change time again after the read. In a chunk of three or
  more files a file that changed is read again, up to three reads in all. One that keeps changing,
  and one in a chunk of one or two files, is left out (#1766). A direct upload compared only size
  and modification time after its PUT, so a rewrite whose writer set the time back was stored torn.
  It now compares the change time too, and a `chmod` or `chown` during the PUT sends the file again.
  `verify --deep` can't find a file an earlier release stored torn.
- **On Windows, a source path that is a junction or volume mount point is followed** as a symbolic
  link is (#2235). `sync` failed with "source path … is not a directory", and `upload` with "nothing
  to upload". The manifest now records the directory as `source_path` and the junction as
  `source_link`. A junction that doesn't resolve, or points to a file, is refused, exit 1.
- **`upload --check-access` fails when its checks can't reach the bucket** (#2209), with "access
  check failed: can't reach the bucket", before anything is uploaded. A bucket that doesn't exist
  still stops the upload earlier, at its own bucket check ("bucket B is not accessible: …"), as
  before.
- **A failed DVC step fails the upload** (#2213). A `--generate-dvc-files` or `--dvc-auto` step that
  failed was a warning, and `upload` exited 0. It now exits 1, and the error says the upload is
  stored. A `--generate-dvc-files` with no manifest to read, which was silent under `--quiet`, fails
  the same way.

### Fixed: resumes
- **Every resume checks that what it skips is still stored** (#2201, #2270). A resume skipped each
  chunk, or direct-mode file, its partial manifest records, without asking S3, unless `create
  upload --resume --skip-existing` was given, which sent a HEAD for each. A resume after a partial
  `cargoship delete` then completed with a manifest naming chunks that were gone. Every resume now
  checks each one against a listing of the upload's `uploads/<id>/`, one LIST request per 1,000
  objects, made once by a resume that skips something. One that is missing, or listed at another
  size, is uploaded again, under a fresh chunk ID. The listing needs `s3:ListBucket` on the
  upload's prefix, which a resume's sweep already needs, and no `s3:GetObject` on data, so a
  `--write-only` fleet writer still resumes. A listing that fails is made again, up to three
  times; after that the resume warns once and checks each object with a HEAD, and a HEAD that
  fails other than with a 404 fails the resume, exit 1. A chunk recorded by a partial manifest
  before format 2.1, whose size is an estimate, is checked for existence only.
- **A resume refuses a source that lacks too many of the stopped run's files** (#2204). Only a
  source with none of those files was refused (#1959). With one there, as when a sub-mount is
  missing, the resume left the rest out of the upload, deleted the objects that held them, and
  exited 0. It now exits 1, before it stores or deletes anything, when more of them are gone than
  the sync's `--max-delete-percent` (or the watch path's `max_delete_percent`) allows, 50% for an
  upload, and names the first ones.
- **A resume's sweep takes its cutoff from S3's clock** (#2203). The sweep leaves what S3 dates
  from the second the resume started, by this host's clock. With the host behind S3, a stopped
  run's last objects stayed billed and uncounted; ahead of it, a concurrent run's objects could be
  deleted. The cutoff now comes from the `Date` S3 sends with the sweep's listings. Each object and
  multipart upload kept for its date, or for having none, is named on stderr and counted in the
  budget.
- **A resume keeps the `--git-metadata` and `--dvc-stage` provenance** (#2202). `cargoship resume`
  and `create upload --resume` wrote a manifest with no `git_metadata` or `dvc_pipeline`, and so did
  `upload --resume` without the flags, so `restore --git-commit` found none of the files. A state
  saved by an earlier release recorded neither, so its resume still records none.
- **A resume of a `sync --exclude` leaves the excluded files out of its plan** (#2197). It said the
  source had changed when only excluded files were added, read excluded directories, and was
  refused when one couldn't be read, such as a NAS `#recycle`.
- **`cargoship resume clean <upload-id>` removes a state file that can't be read** (#2211). It
  failed on such a file, exit 1, and nothing else removed it. The warning every resume and `resume
  list` prints for one now names the command.

### Fixed: sync and ghostship
- **A chain whose older versions lost data objects** (#2196, #2233). A sync checked only that the
  version it builds on holds its own data. When an older version kept its manifest but lost data
  objects, as an interrupted `delete --allow-dependents`, a lifecycle rule or a removal by hand
  leaves it, `sync` and a ghostship cycle reported no changes, then recorded the lost files as
  unchanged, and a restore of HEAD failed. `sync`, and a cycle that reads its manifests, now
  refuse, exit 1, naming the objects and the files that don't restore, and the `sync --force` that
  stores a full version. A write-only writer, which diffs against its manifest cache, uploads a
  full version in the same dataset, with a heartbeat warning, and builds on a version a `balance
  --execute` rewrote. Each run lists the upload roots of the older versions the dataset reads
  from: one LIST per 1,000 objects in each.

### Fixed: restore and the other readers
- **A restore compares names as the destination folds case** (#2192). On a case-insensitive APFS
  volume, `ſ.txt` and `s.txt`, `ς` and `σ`, `µ` and `μ`, `ß` and `ss`, or `ﬁ` and `fi`, are one
  name, and `strings.ToLower` doesn't make them one. A restore wrote both into one file, reported
  both restored, and exited 0. They are now refused as two files at one path before anything is
  written, or handled as a rename when they come from different versions. Names that APFS or NTFS
  keep apart but `ToLower` merged (`İ` and `i`, and on Windows the Kelvin sign and `k`), which were
  refused, now restore. On Windows, names are compared by the system's uppercase table.
- **A path that changed between a file and a directory restores** (#2195). A sync without
  `--track-deletes` records no tombstones, so after a directory `d` became a file the dataset held
  `d` beside the stale `d/x.txt`, and a restore of HEAD failed with `file exists`, while `verify
  --deep` passed. A newer version's file at a path now hides older versions' entries above and
  below it, in every reader, so such datasets restore with no rewrite. `restore --version` of the
  older version is unchanged. `verify` fails a version that holds a file and other files under it,
  as a `dataset prune` compaction of such a chain before this fix can.
- **A file other files restore under is refused as a whole** (#2235), before anything is fetched or
  written: `src/data` beside `src/data/a.txt`. Before, the restore wrote one and failed the other
  partway, after fetching its chunk.
- **A file whose destination blocks it fails before anything is fetched for it** (#2193): one under
  a regular file or a symbolic link at the destination, or, under `--overwrite`, one whose own path
  is a symbolic link or a directory. A restore or `browse` from Glacier or Deep Archive requested
  and paid for the retrieval, then failed such a file and the files after it in its chunk. Under
  `--overwrite`, a directory at the path failed only after the whole file was written. Through a
  symlinked directory, the default policy no longer refuses the whole restore over a file the link
  leads to.
- **`restore --skip-existing` from Glacier or Deep Archive requests no retrieval of a chunk that
  only kept files need** (#2234). Their retrieval was paid for and never read.
- **8.3 short names on Windows are compared as NTFS upcases them** (#2235). A directory listing was
  keyed with `strings.ToUpper`, which maps `ſ` to `S` and `ı` to `I` where NTFS doesn't. So a stored
  `SONGFI~1.TXT` beside a file `ſongfi~1.txt` at the destination was taken for a file of its own
  name, though the volume opens it as `SongFileName.txt`: the default policy refused the whole
  restore, and `--skip-existing` counted the file kept. Names were also grouped lower-cased, which
  refused a pair across directories named with the Kelvin sign and `k`.
- **A deletion-only version written after a KMS key rotation is trusted** (#2194). After `sync
  --kms-key-id K1`, a deletion, and `sync --kms-key-id K2 --track-deletes`, every reader and every
  later sync refused the dataset as not trusted, unless given `--trust-plaintext-manifest`. A
  version that names no data, records a KMS key and is stored under one is now judged by how its
  manifest is stored.
- **A Glacier restore job records `--trust-plaintext-manifest`** (#2214). `restore jobs download`
  refused the manifest the restore had been told to trust, and left the job ready, until given the
  flag again. A job saved by an earlier release still needs it.
- **`download --files` naming a path the manifest doesn't hold exits 1** (#2210), after it downloads
  the files that are there. It printed "Download complete!" and exited 0.

### Fixed: budgets and cost
- **A resumed upload is booked from its first run** (#2199). Its accrual entry started at the
  resume, so the storage S3 billed between the interruption and the resume was never booked, and
  `cargoship resume`'s gate checked only what was left to upload. Every resume's entry now starts
  when the first run started and books what the stopped runs stored from then. A resume that finds
  the upload already stored books all of it from then. The gate of every resume prices the stored
  part from then too, and `cargoship resume`'s counts it in the volume quota.
- **Small objects are billed at their class's minimum size** (#2198). STANDARD_IA, ONEZONE_IA and
  GLACIER_IR bill each object at no less than 128 KB, and INTELLIGENT_TIERING charges its
  monitoring fee on each object of 128 KB or more. The ledger, the record and the gate applied both
  rules to an upload's average object size, which bills a mix of small and large objects low: a
  direct upload of 40 files of 4 KB and 4 of 1 MiB to STANDARD_IA was booked 39% low. The record
  after an `upload`, `create upload`, `sync`, `resume` or ghostship cycle now bills each object it
  sized, and so does the gate of a direct upload. Where the sizes aren't known, the monitoring fee
  is charged on as many objects as the bytes can hold at 128 KB each, which errs high; it was
  charged on none when the average object was under 128 KB.
- **A config-file budget is refused before anything is printed** (#2217). `upload`, `sync` and
  `resume` printed their configuration, scan or state first. A run that never reached the gate,
  such as a `sync` or `upload --incremental` with no changes, a `sync` that recorded only
  deletions, or a `resume` of an upload that had completed, exited 0 with the budget unenforced.
  They are refused now, exit 2. `sync --dry-run` isn't.
- **A `scuttle` of a prefix inside an upload's root closes only what it deleted** (#2216). With a
  budget store, it closed the upload's whole accrual entry, and `budget reconcile` then found the
  rest untracked. It now lists the rest of the upload's root after the deletion, and the entry stays
  open on what is left. `ghostship scuttle --purge-data` gets the same fix.
- **dvc-cargoship's `enable_budget_check` judges a cost budget on its window** (#2237). It compared
  the project's cumulative `current_spend` with `max_budget`, so on a monthly, quarterly or yearly
  budget it refused pushes that CargoShip's gate allowed. It now reads `window_accrued.net_cost`.
  Without that figure it warns (`BudgetWindowWarning`) and checks the cumulative figures, as
  before.
- **`budget status` shows an accrual under $0.0001 as `< $0.0001`** (#2217), not `$0.0000`.
- **A record adopted outside us-east-1 no longer books its overstatement every month** (#2266).
  When the AWS Price List gave no price for a legacy record's region (or it had none), adoption
  into the accrual ledger scaled every monthly price by the record's cost over the table's,
  uncapped. For a DEEP_ARCHIVE record that live pricing charged at the staging rate (#1391), that
  is about 21 times DEEP_ARCHIVE's rate, every month, in every budget window. Such a record now
  accrues at its region's rate where the ledger's Price-List-priced entries show it, and otherwise
  at the record's cost over the table's, capped either way at its class's ceiling (×3.56 for
  DEEP_ARCHIVE, ×1.94 for STANDARD). The rest of its cost is booked once, at its upload, as in
  us-east-1, and the ledger's evidence can now lower a price as well as raise it. The save that
  adopts such records warns once. `budget reconcile`'s "record no location" line now says those
  entries weren't re-priced either. Entries already adopted keep their rates until a `budget
  reconcile PROJECT --location s3://BUCKET/PREFIX --apply`, run where `pricing:GetProducts` is
  allowed, re-prices them.
- **A carried-forward entry no longer books its records' overstatement every month** (#2278).
  The entry a save makes for a project's carried-forward totals is priced as STANDARD on the
  records' raw bytes, one object per record. Its monthly price was then scaled by the records'
  cost over that, with no ceiling, so totals of many small objects accrued many times STANDARD's
  rate every month, in every window: about ×23 for 1 GiB in 100,000 objects. The monthly price
  is now raised by no more than STANDARD's ceiling, ×1.94 the table's, and the rest of what the
  records cost is booked once, in the entry's first month. A carried entry already in the ledger
  keeps the rate it was stored with, and no command re-prices one yet (#2280).

### Fixed: fleet
- **`fleet status` and the dashboard show a stale writer as unhealthy** (#2207). A writer whose last
  heartbeat was 30 days old showed `HEALTHY yes`, while `fleet monitor` alerted on it as stale. It
  now shows `NO (stale)`, judged as `fleet monitor` judges it.

### Fixed: the CLI
- **Flags accepted and then ignored are refused, exit 2** (#2212, #2213):
  - `lifecycle --remove --prefix x` ignored `--prefix` and removed every CargoShip rule in the
    bucket, including a template applied to another prefix. `--prefix` now needs `--template`, and
    `--list-templates` takes no `--bucket`, `--prefix` or `--region`.
  - `config` takes one mode. A second of `--validate`, `--show` and `--edit` was dropped, and
    `config --format json` alone printed the help and exited 0. `--format` needs `--show`, and
    `--file` needs a mode.
  - `cost history` and the `cost budget` commands refuse `--region`, which they never read.
    `cost budget reconcile --region` is unchanged.
  - `upload --dvc-output-dir` needs `--generate-dvc-files`. `restore jobs check --job-id A B`
    refuses two IDs that differ, where the positional one won. `verify --quick --deep` is refused.
    `balance --yes` and `--tag-chunks` need `--execute`.
- **`access-check` exits 1 for a bucket it can't reach** (#2209), and writes no report for it, as
  its help says: no such bucket, credentials S3 refuses, another region's endpoint, or no answer at
  all. It marked every check unknown and exited 0. A bucket whose settings the role may not read
  still gets a report.
- **Output** (#2217). `info` and `cost` write no ANSI bold off a terminal or under `NO_COLOR`.
  `config --validate` lists only the `upload`, `metrics`, `logging` and `cargohold` keys the file
  sets, not their defaults. An upload URL whose ID is `uploads` says the ID is reserved, not that it
  is empty.

### Changed
- **`create upload --skip-existing` is deprecated** (#2201). It has no effect, since every resume
  checks what it skips, and it is hidden from help. It is still refused without `--resume`.
- **The accrual ledger's entries gain `small_objects` and `resumed`** (#2198, #2199), both optional.
  A release before this one ignores them: it bills such an entry on the average object size, and a
  resumed upload's entry as if the whole upload had been stored from the first run's start, which
  errs high.
- **Go API:**
  - A `pipeline.Pipeline` run that leaves files out succeeds, with them in `Result.SkippedFiles`.
    `Result.SkippedError()` returns a `*pipeline.SkippedFilesError` for them (#1766).
    `PipelineConfig.SourceFiles` sets what the cap is measured against.
  - `PipelineConfig.SkipExisting` is removed (#2201).
  - `access.Checker.Check` returns no report and an error wrapping `access.ErrUnreachable` for a
    bucket it can't reach (#2209).
  - New methods: `fleet.WriterStatus.Stale` and `HealthyAt` (#2207),
    `manifest.SelectiveExtractor.SkippedTargets` (#2234) and `pipeline.IncrementalScanner.Exclude`
    (#2197). New functions: `manifest.PathTypeCollisions` and `CheckPathTypes` (#2195).
  - New fields: `restore.Job.TrustPlaintext` (#2214), `resume.UploadSettings.GitMetadata` and
    `DVCPipeline` (#2202), `manifest.SourceLinkError.Mode` (#2235), and
    `manifest.UnauthenticatedManifestError.Over` (#2232).
  - Cost: the `pricingfallback.SmallObjects` type, `cost.AccrualEntry.Small` and `Resumed`,
    `cost.ClassUsage.Small` and `Resumed`, and `cost.NewUpload.Small` and `StoredSince` (#2198,
    #2199).

### Added
- **`fleet status --threshold`**, and `stale` in `fleet status --json` (#2207).
- **`skipped_files`, `error` and `exit_code`** in `upload --json` and `sync --json`, and
  `skipped_files` in `create upload --progress-format json` (#1766).
- **dvc-cargoship:** `BudgetWindowWarning`, and `DVCBudgetExceededError.window` (#2237).

### Documentation
- **Docs review 5** (#2191): troubleshooting rows for the audit-5 refusals (#2268); budget examples
  that give each grant its window (#2219); v0.52's refusals, accrual ledger and vocabulary on the
  pages that lacked them (#2231); the upgrading page framed for v0.52, with a fleet move that keeps
  writer IDs (#2224) and corrections to the v0.52.0 rows (#2260); a definition of done for pull
  requests (#2260); and example upload IDs in the 16-hex form, in help and docs (#2262).
- **`docs/project/security.md`** says a plaintext HEAD with data of its own under the AWS managed
  `aws/s3` key passes the guard in a dataset without `--encrypt-manifest` (#2194, #2232).

### Testing
- **Flaky test fixed** (#2257, #2261). A fleet lock test matched `99999` in the error, which also
  names the lock file, so it failed when its temp directory's random name held that number.
- A test that wrote a corrupt resume state into the test binary's shared state directory now
  removes it, so later uploads in the package no longer warn about it (#1766).

### Dependencies
- Docker: `alpine` 3.25 (#2176).
- CI: `actions/setup-node` 7.2.0 (#2188), `aws-actions/configure-aws-credentials` 6.3.2 (#2187),
  `astral-sh/setup-uv` 10.4.2 (#2186).

## [0.52.2] - 2026-12-13

The product code is identical to v0.52.0 and v0.52.1. This release exists so that the current
version carries a passing real-AWS verification report. Before the tag, the real-AWS suite was run
on `main`.

### Fixed
- **v0.52.1's real-AWS lane failed on a test, not on CargoShip** (#2182). The 20-file corpus
  round-tripped byte-identical, and 55 of 56 suites passed.
  `TestResume_SweepsAStoppedDirectRunUnderAnInnerDoubleSlash` failed because of clock skew:
  - A resume sweeps an unnamed object only if S3 dates it before the second the resume started,
    by the host's clock.
  - The test waited only until the next second of the runner's clock.
  - With S3's clock ahead, S3 dated the stopped run's copy to the resume's second, and the sweep
    rightly kept it.

  The test now also waits past S3's date of that copy. **No product code changed.** The failed
  report stays attached to the v0.52.1 release, and its row in the verification table is kept.

## [0.52.1] - 2026-12-13

Identical product code to v0.52.0. It is released so that the current version carries a passing
real-AWS verification report.

### Fixed
- **v0.52.0's real-AWS lane failed on a test, not on CargoShip** (#2178). The 20-file corpus
  round-tripped byte-identical, and 55 of 56 suites passed. `TestResume_StoredBytesCountTheChunksItSkipped`,
  new in v0.52.0, interrupted its first run as soon as a second chunk request was held. It did not
  wait for the first chunk's PUT to finish, which on real S3 can still be in flight. The interrupt
  then stored nothing, and the resume rightly started fresh and skipped nothing. The test now waits
  until the first chunk is recorded. **No product code changed.** The failed report stays attached
  to the v0.52.0 release, and its row in the verification table is kept.

## [0.52.0] - 2026-12-12

The fixes from audit 4 (#1603), and budgets that follow what S3 bills (#1444). A budget store now
keeps an accrual ledger: stored data accrues month by month, a deletion closes what it deleted and
books any early-deletion charge, each budget has a window, and the gate refuses an upload that would
take the window's projected total over budget. `budget reconcile` checks the ledger against S3. A
direct upload to a prefix with a `//`, `.` or `..` segment now stores its files beside its manifest,
and every command finds what older releases stored elsewhere. The three resume paths run one set of
guards and keep the settings the upload started with. A restore refuses before any Glacier retrieval
what it would refuse later, including names Windows can't create. The manifest format is still 2.3.
It gains four optional fields, which readers before v0.52.0 ignore (#1757, #1842, #1940). The
archive format is unchanged.

### Upgrade notes
What to do for each change is on the upgrading page (`docs/start/upgrading.md`).
- **Budgets** (#1444):
  - A cost budget is enforced on its window's projected total (#1475). A budget set before v0.52.0
    is a lifetime window that counts stored data a month ahead, so one with months of stored data
    can now refuse uploads. Check it with `budget status`, then give it a window (`budget set
    PROJECT --period monthly`) or raise `--cost`.
  - Every machine that shares an S3 budget store needs `s3:GetObject` and `s3:PutObject` on the
    store's `accrual/*`, and `s3:ListBucket` on its bucket (#1472, #1475). Without them, the gate
    refuses uploads under a cost budget, and `delete`, `dataset prune`, `scuttle` and `balance
    --execute` warn and leave the ledger to `budget reconcile --apply` (#1473).
  - A budget set in the config file under `cost_control` is refused, exit 2, by every budget-checked
    command (#1694). Such budgets were never enforced. Set them with `budget set`, or pass
    `--ignore-budget`.
  - Each S3 budget store's local copy is now a file of its own (#1776). Before, a save to any S3
    store replaced the default local store's whole file: compare `budget list --store
    ~/.cargoship/budgets.json` with the S3 store's to see whether yours was replaced.
  - Recorded storage is priced on the bytes S3 stores (#1702), and the gate adds a chunked upload's
    archive overhead (#1970), so it can refuse an upload of many small files it let through before.
    Run `budget reconcile --location s3://BUCKET/PREFIX --apply` to measure older records.
  - A `ghostship run --ignore-budget` before v0.52.0 recorded no cycle (#2171). To count those
    cycles, run `budget reconcile <writer-id> --location s3://BUCKET/PREFIX/writers/<writer-id>
    --adopt --apply`.
  - The alerts that follow each run are now sent (#1679). A threshold of 0 means no threshold alert,
    and the webhook's threshold fields are percents (#1609).
- **Prefixes with `//`, `.` or `..`:**
  - `upload`, `sync`, `create upload` and `migrate` refuse, exit 2, a destination prefix that cleans
    to the bucket root or above it, such as `s3://b/x/..` (#2095). Give no prefix for the bucket
    root.
  - A new direct upload to such a prefix stores its files under the prefix as typed (#2052). Point
    your own tools and lifecycle rules there.
  - `delete`, `dataset prune`, `scuttle`, `sync`, `upload --incremental` and a ghostship cycle
    refuse an upload an older release stored with a rooted or slashed prefix while its files are
    under another root, and name that root (#2132, #2143). These commands, and resumes, need
    `s3:ListBucket` on the cleaned prefix too (#2095, #2126, #2135).
  - `cargoship resume` and `create upload --resume` refuse an upload saved with a prefix that starts
    with `/` or ends in `//` (#2132).
- **Resume:** a resume refuses, exit 2, flags that disagree with the upload it continues: an
  `--incremental` or `--prev-manifest` (#1623), `--storage-class` or a `--tier-*` flag (#1628,
  #1887), `--shards` or `--chunk-size-mb` (#1887, #1968), `--project` or `--tag` (#1896), another
  KMS key (#1624), and chunk flags on a direct upload (#1856, #2022). Resume without them. A resume
  of an upload that already completed exits 0 (#1756). A refused ghostship cycle's state can't be
  resumed (#2055).
- **Restore and verify:**
  - Plain `verify` exits 1 when a data object is missing (#2133).
  - `verify --deep` can now fail a version that `balance --execute` moved files out of after a
    `dataset prune`, before v0.52.0 (#1930, #1940). Run it before any further prune, delete or
    balance of such a dataset. To repair it, run `cargoship balance
    s3://BUCKET/PREFIX/uploads/UPLOAD_ID --repair` to see the repair, then the same command with
    `--execute`.
  - `restore` refuses a version whose chain was uploaded from two source directories, unless
    `--allow-mixed-roots` is given (#1713). It refuses a file that one version records, with
    different bytes, under two spellings of a Windows root until `--keep-copy` chooses one (#1972).
  - `--max-restore-cost 0` no longer means no cap: omit the flag (#1651). `--cache-gb` is deprecated
    on `restore`, `browse` and `restore jobs download` (#2008).
  - `restore jobs check` needs a job ID, and takes the flags a refused job needs (#2128).
  - `download`'s errors now say "download failed" (#2047), and a restore's error ends "and N more
    failed file(s)" (#2104).
- **Delete and prune:**
  - `delete` aborts open multipart uploads first, so its role needs `s3:ListBucketMultipartUploads`,
    `s3:ListMultipartUploadParts` and `s3:AbortMultipartUpload` (#1616).
  - `delete` and `dataset prune` refuse to drop the last copy of files when the dataset's syncs
    don't track deletes; `--allow-dropping-files` overrides (#1757, #1891). `delete` refuses the
    parent of an interrupted upload (#1625), and an interrupted upload written to in the last 5
    minutes (#1621).
  - `dataset prune` can exit 1 with nothing deleted when another command changed the dataset. A
    `.pre-compact.bak` left by an earlier release stops the next prune: if no prune is running, copy
    it elsewhere and delete it (#1853, #1905).
  - `delete`, `dataset prune` and `scuttle` exit 1 on an endpoint that doesn't confirm its deletes
    (#2015, #2037).
- **Sync, ghostship and fleet:**
  - The writer policy grants read access only to the writer's own config and signature (#1610).
    Re-emit it with `ghostship iam-policy --write-only` and attach it. Outside the `aws` partition,
    regenerate it with `--region` (#1763). Regenerate one made from a `--kms-key-arn` that wasn't a
    key ARN (#1651).
  - A fleet base with a `.` or `..` segment, a `fleet` segment followed by another, or `*`, `?` or
    `$` is refused, exit 2 (#1610, #1611). Move such a fleet before you upgrade its agent.
  - A signed `scan_interval` sets the cycle (#1612): remove the `--interval` and `1h` lines from an
    existing bundle's `compose.yaml`.
  - One agent runs per writer (#1614): drop a cron `--once` beside a daemon. Watch paths must be
    absolute and clean.
  - A cycle refuses to weaken an encrypted dataset's encryption (#1641); set `drop_encryption` to
    start a new dataset on purpose. A full version is held to `max_delete_percent` (#1639).
  - `sync` and `ghostship run` refuse to build on a chain whose plaintext manifest `restore` refuses
    (#1629). Pass `sync --trust-plaintext-manifest` for a genuine one, or run `sync --force` once.
  - `fleet status` has new `INSTANCE`, `UNFINISHED` and `HELD` columns (#1613, #1907).
- **Uploads and the CLI:**
  - Config keys set through YAML aliases or merge keys, or spelled in another case, are now read
    (#1644, #1614). Check your config with `config --validate`.
  - More mistakes exit 2: out-of-range numbers (#1651), a `--frame-size` under 64 KiB (#1627), an
    upload ID holding `/`, `\` or `..` (#1620, #1614), a `scuttle` positional argument (#1645),
    arguments to commands that take none (#1646), and `create upload --upload-id` or
    `--skip-existing` without `--resume` (#1648).
  - `upload --incremental` refuses a parent with an untrusted plaintext manifest, or weaker
    encryption than the parent's (#1652): pass the parent's `--kms-key-id` and `--encrypt-manifest`.
  - On a small tree, chunk flags now pack `sync`, `ghostship run` and `create upload` into chunks,
    and `migrate` always does (#1647, #1811). `upload --compression-level 0` no longer forces
    chunks; use `--direct-upload=false`.
  - Some messages moved from stdout to stderr (#1622, #1906, #1959).

### Security
- **Builds use Go 1.27.5 and `golang.org/x/net` v0.64.0** (#2166). govulncheck reported six
  vulnerabilities, published 2026-12-10, that reach CargoShip's code: GO-2026-7037 and GO-2026-7049
  in `net/http`, GO-2026-7038 in `encoding/json`, GO-2026-7039 in `mime/multipart`, and GO-2026-7051
  and GO-2026-7052 in `net/http` and its internal HTTP/2. The last two are also in
  `golang.org/x/net` v0.63.0. `golang.org/x/crypto` moves to v0.60.0, and the Docker build images to
  `golang:1.27.5-alpine`. The module's `go 1.27.0` directive is unchanged.
- **The plaintext-manifest guard judges the whole chain** (#1615). Every plaintext manifest in a
  version's chain is judged against the KMS key of the data it decides, the HEAD above all. Before,
  a planted plaintext HEAD that named no data of its own passed `verify --deep`, and `restore`
  exited 0 with files missing. A chain that links into another dataset's upload is refused, with no
  override. A version whose manifest is encrypted, or stored under its own data's key, vouches for
  the older-key objects it names, so a dataset synced under one key and then another, then pruned,
  reads again (#1618).
- **Writers judge the chain they build on as readers do:** `sync` and `ghostship run` (#1629), and
  `upload --incremental` (#1652). They chained a new version to a plaintext manifest that `restore`
  refuses, so no later version restored. `sync --trust-plaintext-manifest` and `upload
  --trust-plaintext-manifest` accept a genuine one. `upload --incremental` also refuses, exit 2, a
  version with weaker encryption than its parent's or a later version's.
- **Source files are opened without following links** (#1711, #1755). The archiver opens each file
  one path component at a time, following no symbolic link or reparse point below the source root,
  and checks that it is the file the scan found. Before, a directory swapped for a link, or a file
  renamed over the scanned one, between the scan and the read could archive a file the upload
  excluded under the scanned name. The `--enable-dedup` hash, the `upload --incremental` comparison,
  magika and the chunking estimate read the same way: through a swapped link, dedup could reveal
  whether a file outside the tree matched one inside. A FIFO no longer hangs the scan, and a Windows
  Data Deduplication file is refused.
- **Encryption that was dropped:**
  - `create upload --resume` without `--kms-key-id` stored the rest of a KMS upload under SSE-S3,
    while its manifest recorded the key (#1624). It now keeps the key and refuses another.
  - A `ghostship run` cycle could write the next version of an encrypted dataset with weaker
    encryption, at a manifest-cache expiry too (#1641).
  - A config that set its `security:` section through a YAML alias (`security: *common`) didn't
    enforce `require_encryption` (#1644).
- **Fleet:**
  - The writer policy granted `s3:GetObject` on all of `BASE/fleet/<id>/`, so a fleet nested under
    another's control prefix was readable by that fleet's writer (#1610). It now grants only
    `config.yaml` and `config.yaml.sig`. A wildcard `--kms-key-arn`, which granted every matching
    key, is refused.
  - `ghostship scuttle --purge-data` on a base such as `s3://B/a/..` deleted the bucket root's
    `writers/<id>/` and `fleet/<id>/` (#1611). Every fleet command now refuses a dot segment, and
    the purge refuses a data prefix that holds another fleet at any depth (#1610, #1699).
  - A watch path with `..` after a symbolic link was read without being pinned (#1614).
  - Two agents for one writer shared its config baseline (#1614). An agent now holds a lock on it,
    and a save never replaces a newer baseline.

### Fixed: uploads and resume
- **A failed final-manifest write no longer deletes a stored upload** (#1622, #1934). The run reads
  the key back first. If S3 stored the manifest anyway, `upload` and `sync` succeed, and the budget
  records the upload once. Before, the run failed and deleted the objects that the stored manifest
  names, silently in a sync. If the key can't be read back, the run deletes nothing, keeps its
  resume state, and exits 1, saying the final manifest is unconfirmed. A failed upload's cleanup
  also deletes chunks whose PUT response was lost (#1628).
- **A run whose final-manifest write is refused keeps what a resume needs** (#1899, #1860). With
  cleanup off (`create upload --cleanup-on-failure=false`), in a resumed run, and in a ghostship
  cycle, it keeps the partial manifest and the local resume state. `cargoship resume <id>` said
  "state file not found".
- **Files are grouped into chunks the same way on every run** (#1626), directories in name order, so
  a resume skips every chunk the stopped run stored. A resume of a tree with several directories
  uploaded most of them again. An upload stopped under an earlier release still does, once.
- **Resumes keep the settings the upload started with:**
  - `upload --resume` keeps the storage class and the `--auto-tier` settings (#1628). `create upload
    --resume` keeps the class and shard count (#1887), the KMS key (#1624) and the chunk size
    (#1968), and `upload --resume` the chunk size too. Before, the rest of an upload went to
    STANDARD, or a fixed-size upload stored every file again.
  - Every resume checks the budget of, and records under, the project and `--tag` values its state
    records (#1896). An interrupted `sync --project P` now records `P` in its state (#1897). `create
    upload --resume` with no local state keeps the class its stored objects are in.
  - A resumed `--auto-tier` upload is gated at its dearest class and recorded per class (#1607,
    #1887). It tiers the files it hasn't stored by the access times the first run read, not ones a
    read since refreshed (#1825). The state drops each file's record once it is stored, and is now
    one line of JSON (#1851).
  - A resumed `--enable-dedup` upload records each stored file once in the budget (#1837).
  - A state that records a frame size under 64 KiB frames the chunks it stores at 16 MiB (#2100).
  - A resumed `--auto-tier` upload from a state saved before v0.44.0 lists the `p//uploads/<id>/`
    root, so its chunks are recorded in the class S3 holds them in (#2064).
- **All three resume paths run one set of guards** (#1740, #1625, #1773, #1827). `cargoship resume`,
  `upload --resume` and `create upload --resume` check the version the upload builds on: deleted or
  rewritten exits 1, and its number taken by another upload exits 2. They hold the encryption to the
  parent's and later heads', judge the chain as `restore` does, and check the source root. `upload
  --incremental`, `sync` and ghostship cycles save a snapshot of the parent beside the resume state
  for this (`~/.cargoship/state/<id>.parent`). Before, no resume checked the parent, and `create
  upload --resume` ran none of the guards: it could record a version on a deleted parent or under a
  taken number. A refusal keeps the state, and names `cargoship delete` and the new `cargoship
  resume clean UPLOAD_ID`. A denied listing names `s3:ListBucket` on both `uploads/` prefixes.
- **A resume refuses what it can't continue:**
  - `upload --resume` with an `--incremental` or `--prev-manifest` the stopped upload didn't have
    exits 2 (#1623): a full upload resumed as incremental recorded a version with no parent. So does
    a resume of a `sync` that recorded deletions, which lost them. A resume with nothing left to
    upload exits 1 and names the `delete` for what it stored.
  - Chunk flags on a direct upload exit 2 (#1856, #2022). When the state records no mode, the resume
    judges by the partial manifest or a listing. It ignored the flags, or packed the rest into
    chunks and left the direct objects billed and named by no manifest.
  - A refused ghostship cycle, or one whose parent check couldn't run, marks its state, and every
    resume of it exits 1 before writing (#2055).
- **A resume of an upload that already completed exits 0** (#1756). It marks the state completed and
  prints "already completed — nothing to resume". It exited 1 and left a state that `resume clean
  --completed` couldn't remove. Once the source has changed, `upload --resume` starts a new upload.
- **A resume cleans up after the stopped run** (#2004, #1959, #2113):
  - Once its final manifest is stored, it deletes the objects under `uploads/<id>/` that no manifest
    names and that predate the resume, and aborts multipart uploads quiet for 15 minutes. It says
    what it removed. A ghostship cycle's resume deletes nothing, and names what it leaves.
  - A file deleted from the source before the resume is left out of the version, and the chunk that
    held it is deleted (#1959). A source that holds none of the stored files is refused. An
    incremental resume plans again against its parent, and `--track-deletes` deletions are held to
    the sync's `--max-delete-percent`.
  - It deletes a chunk it uploaded again only when the key is the upload's own (#2113). A partial
    manifest that named another upload's object got that object deleted.
- **A resumed run keeps saving its local state** (#1722), so `resume list` and the prompt show how
  far it got. `cargoship resume` names the errors that failed it, and stops on Ctrl-C or SIGTERM,
  keeping its state (#1628).
- **A direct upload's partial manifest records each file whole** (#1628). A save between separate
  calls could record a file with no mode or MD5, which a resume kept, so restore wrote it 0644. A
  resume sends such an entry again.
- **An interrupt lets a partial-manifest save in flight finish** before its own (#1779). An older
  save stored last made a resume upload files again.
- **Recorded sizes are the bytes archived** (#1820). A file that changed size between the scan and
  its read was recorded at the scan's size in the chunk, the shard, `compression_ratio` and the
  budget. It is now recorded as read, with a warning.
- **`upload --enable-dedup`** no longer fails with "no files to chunk" on a batch of 1000 files that
  are all duplicates (#1627).
- **Uploads under a prefix or in a bucket named `uploads`** resolve to where their chunks are
  (#1637). `restore`, `verify --deep`, `delete` and `dataset prune` looked where nothing is. The
  `balance` chunks stored at the old key are found and removed, and readers try an object's other
  keys after a 403 too.

### Fixed: sync and ghostship
- **A version built on a parent that is missing data is refused** (#1638, #1746). `sync`, a cycle
  that reads its manifests, and `upload --incremental` exit 1 when the parent still has its manifest
  but some of its data objects are gone, as an interrupted `delete` leaves it. The new version
  recorded the missing files as unchanged, and later syncs reported no changes. A write-only writer
  uploads a full version instead. A no-change `upload --incremental` checks the parent's data
  objects too (#1755).
- **A parent rewritten during the run is caught** (#1978, #1796, #1967, #1861). `sync`, ghostship
  cycles and `upload --incremental` hold the ETag of the parent manifest as read. A `balance
  --execute` or `dataset prune` rewrite before the write fails the run, which records nothing and
  deletes what it stored. So does a final manifest stored meanwhile at a key a read tries first. The
  refusal names a balance when one was the cause.
- **Stores whose listings carry no ETags** (#2026, #2075, #2111). On some S3-compatible stores and
  proxies, `sync`, `upload --incremental` and ghostship cycles HEAD the parent manifest at the read
  and at the write. A write-only writer without HEAD rights compares its size. They recorded a
  version on a rewritten manifest. A store that stops listing ETags during a run no longer has the
  version refused as rewritten. Each run costs one more HEAD on such stores.
- **A refused cycle deletes nothing and counts what it leaves** (#2039). A cycle refused because its
  parent changed sent a delete the writer's role refuses. It now names what it stored, and the
  budget counts it.
- **Full versions are guarded** (#1639, #1757, #1894). A `sync --force`, or a ghostship full version
  at a cache expiry or after a cached version's delete, is refused past `--max-delete-percent` (50%
  by default), so a partly mounted source can't become the newest version. A write-only writer
  checks an expired 30-day cache entry against S3 and keeps chaining when everything is stored.
  Every expiry uploaded a full version, which without `track_deletes` left out deleted files that a
  later prune then removed. A full version's heartbeat names the files it leaves out. `sync --force
  --allow-empty-source` of an emptied source is refused, and an empty source on a full-version path
  no longer reports "no changes".
- **A write-only writer sees what changed under it** (#1643, #1751, #2012, #1952). When a version
  its chain runs through is deleted (`delete --allow-dependents`), it uploads a full version in the
  same dataset; it chained versions that don't restore. It builds on a version `balance --execute`
  rewrote, with a heartbeat warning. After a cycle whose manifest write it couldn't confirm, it
  looks for that manifest before storing the change again. A cache entry written before v0.52.0
  records no chain, so a writer that can't read its manifests leaves a heartbeat `note` until the
  entry expires.
- **Refusals give advice that works** (#1849, #1784). An unreadable manifest's refusal no longer
  advises `sync --force`, which the next run refused the same way: it says how to make the manifest
  readable, or how to remove it and what that gives up. A fleet refusal names a `docker compose exec
  … sync --force` with the watch path's excludes, encryption and chunk flags, not a bare `sync
  --force`, which backed up the excluded files. A manifest of a newer major format is refused as
  needing a newer cargoship, not reported as damaged.
- **A deletion-only version whose manifest write fails** settles by what S3 stored (#1933): it
  succeeds when its manifest is there, and says so when it can't tell. It failed with only `record
  deletions: …`.
- **Sources and roots:**
  - A relative or unclean watch path (`./data`, `/srv/./data`) made every later cycle upload every
    file again, and restore write each file under the whole path (#1782).
  - On a chain with two source roots, a sync uploads a full version instead of one that didn't
    restore, and its deletion guard counts only its own root (#1870).
  - Modification times truncated to 1 ms, or rounded up to FAT's 2 s, count as unchanged (#1643).
  - A tracked file that is now a symbolic link or a special file isn't recorded deleted under
    `--track-deletes`; the previous copy stands (#1864).
  - A source spelled in another case than a dataset's root, on a case-insensitive volume, warns that
    it starts a new dataset and names the spelling to give (#1973).
- **`upload --incremental` compares with the whole chain** (#1723). A file unchanged since an
  earlier version was uploaded again, and an unchanged tree wrote a new version.
- **`upload --incremental` of another directory exits 2** (#1713), and so does one on a chain that
  already has two source roots (#1827). `--allow-mixed-roots` records it anyway, with a warning.
  `info` names a chain's roots.
- **A version written on a direct upload that was copied or moved restores** (#2151). `sync` and
  `upload --incremental` versions read their parents' files at the new prefix with the old one kept,
  and failed with 404 though every write reported success. A chunked upload from before v0.16.0
  copied to another bucket reads too. A new version whose chain would be read at another key is
  refused.

### Fixed: delete, prune, scuttle and balance
- **`delete` aborts an upload's open multipart uploads** (#1616), before it deletes any object, and
  refuses while one received a part in the last 15 minutes. Their parts stayed billed, and `delete`
  printed "Deletion complete!".
- **`delete` and interrupted uploads** (#1625, #1621, #1714). An interrupted upload's partial
  manifest counts as a dependent of its parent, so `delete` refuses that parent; a later resume
  finished the version on a missing parent. An interrupted upload is refused while anything under
  its `uploads/<id>/` was written in the last 5 minutes. `delete --allow-unreadable` removes one
  whose partial manifest can't be read.
- **`delete` and `dataset prune` name the files they would drop** (#1757, #1891). Each version a
  `sync` or ghostship cycle writes records whether it tracks deletes. A prune names the files only
  the pruned versions hold, and a delete those only its version holds. When every remaining version
  records that its sync doesn't track deletes, they are refused unless `--allow-dropping-files` is
  given. A prune after a full version removed such files without a word. Versions written before
  v0.52.0 record nothing, so on them it only warns.
- **A delete counts only what S3 confirms deleted** (#2015, #2037, #2061): `delete`, `dataset
  prune`, `scuttle`, a resume and a failed upload's cleanup. An endpoint that answered with an empty
  200 got "deleted 3 object(s)" and "Scuttle complete!", exit 0, with nothing deleted. They now name
  the keys and exit 1.
- **`dataset prune`:**
  - It stores a compaction only over the manifest it read, and checks that every object its kept
    versions name is stored before it deletes anything (#1853, #1905). A balance between the read
    and the write left a compacted version naming deleted chunks. `upload --dvc-auto` writes the
    same way. Prune exits 1 with nothing deleted when another command changed the dataset, and
    refuses a version that already has a `.pre-compact.bak`.
  - It refuses to strand an interrupted upload that builds on a version it would remove, or names an
    object it would delete (#1714).
  - It deletes the chunks a concurrent balance stored for a version it prunes, and lists each
    version it removes (#1865). It deletes a pruned version's partial manifest (#2004).
  - It refuses a dataset that mixes direct and chunked versions only when a chain it compacts mixes
    them (#1817). It refused such a dataset for good.
- **`balance --execute`:**
  - Of a version `dataset prune` had compacted, it could read a moved file from another version's
    chunk with the same chunk ID, and store those bytes as the file (#1930). It finds each file's
    chunk by its own key, and checks each file's SHA-256 before it writes anything.
  - Every file it moved was written with mode 0644 (#1954): a 0600 file restored readable by every
    user. Moved files keep their mode, owner and group.
  - It deletes the chunks it wrote when a later step fails (#1781); they stayed billed. It stores
    the manifest only if unchanged since read, so of two overlapping runs one fails.
  - It stops on Ctrl-C or SIGTERM, deleting its new chunks, exit 130 or 143 (#1994).
  - It counts only the vacated chunks that existed (#1715), and stores a manifest that records no
    bucket in the bucket it was read from; that write failed (#2090).
- **`scuttle --bucket B test-data/`** ignored the argument, targeted the whole bucket, and deleted
  it with `--force` (#1645). A positional argument now exits 2.

### Fixed: prefixes with `//`, `.` or `..`
- **A direct upload stores its files under the prefix as typed** (#2052). For `s3://b/x//y`, the
  files went to `x/y/uploads/<id>/files/` while the manifest went under `x//y/`, so `restore`
  failed, `verify --deep` found every file missing, and `delete` exited 0 having removed only the
  manifest. New uploads store them beside the manifest. The readers and `delete` find the files of
  uploads stored before, from v0.31.0 on. `delete` and `dataset prune` keep such a file, under
  `Kept:`, when it may be another upload's. Prune refuses to compact a chain that reads such files.
- **A destination prefix that cleans to the bucket root or above it is refused** (#2095):
  `s3://b/.`, `s3://b/x/..`, `..` or `../x`, by `upload`, `sync`, `create upload`, `migrate` and
  their resumes, exit 2. v0.51.1 took `s3://b/x/..`, stored the manifest under `x/../` and a direct
  upload's files at the bucket root. `cargoship resume <id>` still finishes such an upload, under
  the prefix as typed. `upload --writer-id` refuses a dot segment, as `sync --writer-id` does.
- **Uploads with a rooted prefix are read** (#2132, #2143). An older release recorded `/p` for
  `s3://b//p` before v0.44.0, `create upload --prefix /p` in v0.44.0–v0.44.1, and a resume of either
  up to v0.51.1. `info`, `list`, `verify`, `restore`, `browse`, `download`, `shell` and the DVC
  commands read such an upload and say where it is stored; they failed with NoSuchKey. A direct one
  to `s3://b//x//y`, whose files are under `/x/y/uploads/<id>/`, is read too, and `lifecycle
  tag-existing` tags it. While such an upload's other root holds objects, `delete`, `dataset prune`,
  `scuttle` (and its dry run), `sync`, `upload --incremental` and a ghostship cycle refuse it,
  naming that root: v0.51.1's `delete` reported its files "Already gone" and left them billed. #2141
  tracks lifting these refusals.
- **A resume refuses an upload saved with a stray prefix** (#2132), one that starts with `/` or ends
  in `//`, as releases before v0.44.0, and `create upload` before v0.45.0, saved them. It reported
  such an upload complete although a chunked or rooted one couldn't be restored. The refusal names
  where the stopped run's objects are.
- **What older releases left under the cleaned prefix is found** (#2095, #2111, #2126, #2135):
  - A resume of a direct upload started under `x//y` before v0.52.0 finds the files under `x/y/`,
    keeps the upload direct, and sweeps and aborts there what the stopped run left.
  - `delete` and `dataset prune` remove the copies such a resume keeps under the cleaned prefix, and
    list them in dry runs, and `lifecycle tag-existing` tags them. A copy in a root that holds a
    manifest is kept and named.
  - `scuttle` and `ghostship scuttle --purge-data` of a prefix such as `x//y` name, before
    confirming and under `Left stored:`, the files left under the cleaned prefix, and the scuttle to
    run for them first. v0.51.1 deleted everything under `x//y/` and left those files silently.
  - The budget records of `budget reconcile`, `delete`, `dataset prune` and `scuttle` count these
    files, and keep an upload's entry open while they remain (#2110, #2123, #2136, #2149, #2160,
    #2163, #2165).

### Fixed: restore and verify
- **A restore's memory is bounded** (#2008, #2024). `restore`, `download`, `browse` and `restore
  jobs download` keep no chunk once its files are written, and their 16 groups share a 256 MiB cap
  on what they hold at once. v0.51.1 kept every chunk of up to 64 MiB until the restore ended, up to
  `--cache-gb` (10 GB), and read about 16 whole chunks at once: on a small NAS, an out-of-memory
  kill. `--cache-gb` is deprecated on these commands and has no effect.
- **A restore that would be refused is refused before any retrieval** (#2128). From GLACIER,
  DEEP_ARCHIVE or an INTELLIGENT_TIERING archive tier, `restore` and `browse` refuse two files at
  one path, an older version's name, or files already at the destination before they request, wait
  on or save a retrieval, and say "no retrieval was requested". v0.51.1 requested and billed it, and
  refused at the download. A job records `--overwrite` and `--skip-existing`, and `restore jobs
  check` takes them, `--newest-name-wins` and `--keep-copy`, and checks again before it requests a
  retrieval again.
- **Names Windows can't create:**
  - On Windows, a restore refuses up front, naming the rule broken, a name with `< > : " | ? *` or a
    control character, a device name such as `CON` or `NUL`, or a directory that ends in a space,
    two or more dots, or a space and a dot (#2072). The chunk's other files restore; the restore
    stopped partway. A backslash in a name stored on Linux or macOS is refused rather than taken as
    a separator. `--flatten` restores a file only a directory name blocks.
  - On Windows, two names that differ only in trailing dots or spaces (`report.txt` and
    `report.txt.`) are refused (#1621). v0.51.1 wrote both to one file.
  - On a volume with 8.3 short names, two stored names the volume opens as one file (`LONGFI~1.TXT`
    beside `LongFileName.txt`) are refused before anything is written (#2071); the second replaced
    the first. A stored 8.3-form name that opens a file already there fails under every
    existing-file policy, and that file is kept (#2105): `--overwrite` replaced it through the
    alias, and `--skip-existing` counted it kept. Each such name is checked again just before its
    write.
  - A GLACIER or DEEP_ARCHIVE `restore` or `browse` on Windows requests, prices and bills no
    retrieval for a chunk needed only by such files (#2104, #2112). A dry run names them, and
    `--dry-run --json` lists them under `would_fail`.
- **Two spellings of a Windows root are one root** (#1826, #1943, #1982, #1972): `C:\Data` and
  `c:\data`, or `\\server\share` and `//SERVER/share`. A chain's newer copy of a file replaces the
  older, and `--track-deletes` deletions recorded under the other spelling apply. v0.51.1 kept both,
  restored the older under its whole path, and synced the older spelling's files again. A version
  that a v0.51.1 `dataset prune` wrote with one file under two spellings restores one copy: of
  identical copies, the one read; of copies that differ, none until `--keep-copy PATH` chooses. The
  refusal comes before any write or retrieval, and `list` and `verify` name such files.
- **Mixed source roots are loud** (#1713, #1827, #1785). A version whose chain was uploaded from two
  directories, or whose compaction left files outside its root, is refused by `restore` without
  `--allow-mixed-roots`: files a newer version replaced came back, and the older root's files were
  written under their whole path. `browse`, `download`, `shell`, `list`, `info` and `verify` name
  each root. `download` and `dvc export` refuse files outside the root, and `dataset prune` refuses
  to compact such a chain. A Windows writer's relative and UNC roots are judged on any OS.
- **A Windows writer's relative root restores as a tree on macOS and Linux** (#1836). `.\data`'s
  files were written as flat names holding backslashes, `restore --file sub/y.txt` found nothing,
  and `dvc export` didn't convert the paths.
- **`shell` on an archive written on Windows before v0.45.0** shows the tree `restore` writes
  (#1620). `cat`, `head` and `get` failed.
- **Relocated uploads** (#1619, #1715). A Glacier job saved by `restore --allow-relocated` records
  the flag, and `restore jobs download` and `shell` take `--allow-relocated`. The download was
  refused, with a hint to a flag it didn't have, after the retrieval was paid for.
- **`--as-of` dates a version by its chain** (#1640): by the newest creation time of it and its
  ancestors, on HEAD's line of a fork. After a clock stepped back, it could pick a version holding
  later changes.
- **`verify`:**
  - Plain and `--quick` `verify` exit 1 when S3 has no object at a data key they check (#2133). They
    printed PASS.
  - `verify --deep` reads the object an `--enable-dedup` duplicate restores from (#1617). It
    reported MISSING, exit 1, for a file `restore` wrote intact.
  - `verify --deep` checks the files that a `balance --execute` before v0.52.0 moved out of a
    compacted version (#1940), which could hold another version's bytes and still pass (#1930). A
    file whose bytes differ is `MISBALANCED`, and one nothing vouches for is `UNRESOLVED`. Both exit
    1, and to repair them, run `cargoship balance s3://BUCKET/PREFIX/uploads/UPLOAD_ID --repair` to
    see the repair, then the same command with `--execute`.
- **Old chunk keys** (#1656). An archive from before v0.16.0, whose chunk keys are path-style URLs,
  restores and verifies when the bucket is named like the prefix's first segment.
- **An endpoint that ignores HTTP `Range`** sends each framed chunk once, not once per frame
  (#2023).
- **A file in an archived chunk** fails with where the chunk is and "run cargoship restore first",
  not S3's `InvalidObjectState` (#2047), in `download`, `restore`, `browse`, `shell` and `restore
  jobs`.

### Fixed: budgets and cost
- **The alerts that follow each run are sent** (#1679, #1605, #1606, #1680). The project and global
  budget alerts after `upload`, `create upload`, `migrate`, `sync`, `resume` and a ghostship cycle
  were sent only when the legacy monthly budget was set. The cooldown is per scope, alert type and
  channel, so a stale-writer alert no longer silences an over-budget critical for 24 hours, and it
  is kept per host and store in the data directory. A budget reports its worst cost alert and its
  worst volume alert.
- **`ghostship run --ignore-budget` records each cycle** (#2171). The flag skips only the per-writer
  budget check, as its help says, but the agent also recorded no cycle, so with a budget store the
  writer's spend and volume left out every cycle it ran. With a budget store, each cycle is now
  recorded under the writer id, as `sync --ignore-budget` records its sync. When the store can't be
  loaded, the flag still doesn't refuse the run, and the agent warns once that no cycle's cost is
  recorded.
- **Each S3 budget store keeps a local copy of its own** (#1776), under `budget-mirrors/` in the
  data directory. Every S3 store used the default local store's file, and each save replaced it
  whole: budgets, the global budget, alert channels and recorded spend. One store's budgets could be
  served for another's. Nothing is migrated.
- **Budget refusals** (#1694, #1682, #1688). A budget in the config file under `cost_control` is
  refused, exit 2; it was warned of and ignored. `upload` and `create upload` refuse a source the
  check can't size, which was priced at 0 bytes. An amount under a cent shows two significant
  digits, not `0.00`.
- **Counts and limits** (#1609). An upload stored in several classes counts once in `cost project`
  and the compliance report. `budget set --cost inf` exits 2. The global ceiling alerts past its
  threshold, not at it, and a threshold of 0 means no threshold alert. The webhook's
  `threshold_percent` and `volume_threshold_percent` are percents. A read of the S3 store retries
  past a concurrent `budget set` or `budget remove`, and fails after 5 tries rather than use a
  partial view.
- **`cost report`** no longer fails with `+Inf` when a period stored 0 bytes, and computes
  `growth_rate` in date order (#1608). `cost project` prints 0%, not `NaN%`.
- **The Price List fallback warning says why** (#1472): a throttled or failed request, credentials
  expired or not recognized, a rejected request, or no response. It said "couldn't be reached" for
  each.

### Fixed: fleet
- **A signed `scan_interval` sets the agent's cycle** (#1612, #1650). The `compose.yaml` that
  `ghostship init` writes passed `--interval 1h`, which overrode it. `--interval 0`, which panicked
  after the first cycle, exits 2. An interval under 1m runs every minute, with a warning, and
  `sign-config` refuses `scan_interval` below 1m. `fleet monitor` and `delete` judge a writer live
  by twice its reported cycle, up to 7 days.
- **`fleet status` and `fleet monitor`** (#1613, #1592, #1614). A `config_error` writer shows as
  unhealthy, with its refusal. `fleet monitor` alerts when two agents run as one writer, and calls a
  writer stale whose first backup keeps crashing. `fleet status --json` reports a heartbeat that
  names another writer as `wrong_writer_id`, and omits a zero `updated_at`.
- **`ghostship scuttle`** deletes a writer policy's other versions before the policy, so it no
  longer fails with DeleteConflict (#1613). When another principal holds the policy, it revokes the
  writer's user and keys, leaves the policy, names it and exits 1 (#1704).
- **One fleet base parser** (#1611). `sync --writer-id` and `ghostship run SOURCE_DIR S3_URL` refuse
  a `writers` segment and dot segments, as the other commands do. v0.51.1's `sync --writer-id`
  resolved `s3://B/a/..` to the bucket root.
- **Policies in other partitions** (#1763). `ghostship init` and `iam-policy` wrote `arn:aws:` ARNs,
  so an aws-cn or aws-us-gov writer's policy granted no S3 access. They use the partition of
  `--region` or `--kms-key-arn`. `--kms-key-arn` must be a key ARN: a key ID or alias gave a policy
  that granted no key (#1651).
- **Failed cycles' resume states are retired** (#1907). An agent removes them once a later cycle of
  the watch path completes, and otherwise keeps the newest 3. It reports the uploads they left in
  its heartbeat and in `fleet status`. They piled up until `resume clean`.
- **Heartbeats** (#1889, #1939, #1888). A failed cycle no longer leaves the previous cycle's
  `warning`. A write-only writer warns when a cycle starts a new dataset, and why. The version that
  gives a dataset its first encrypted manifest warns that `dataset prune` will refuse the dataset.
- **A relative watch path** is backed up by its absolute path (#1614), and its v0.51.1 cache entry
  moves to the new key (#1939). Watch paths that aren't absolute and clean are refused by
  `validate-config` and `sign-config`.

### Fixed: the CLI
- **Numbers that were accepted and then changed or ignored exit 2** (#1651, #1627). `download
  --shard-ids 0,999` dropped 999. A negative `--tier-*-days` stored new files in a colder class.
  `--tracing-sample-rate 0` recorded every trace, and now records none. `--restore-days` below 1
  became 7, `--max-restore-cost 0` turned the cap off, and an out-of-range `--cache-gb` became the
  10 GB default. `upload --frame-size` must be 0 or at least 64 KiB: `--frame-size 16` meant 16-byte
  frames.
- **Arguments and URLs** (#1646, #1620, #1614, #1648, #1834). `verify` and `access-check` check
  every URL given, not only the first, and `access-check --format json` writes an array for several.
  24 commands that read no arguments refuse them. An upload ID holding `/`, `\` or `..`, or equal to
  `uploads`, is refused before any request: `info --upload-id a/b` read `uploads/a/b/`. `create
  upload --upload-id` and `--skip-existing` need `--resume`; they ran a new upload under a new ID.
  `create upload --resume=false DIR1 DIR2` no longer exits 2.
- **`--json` keeps stdout one document** (#1649). `upload --json --tracing` writes its spans to
  stderr, and `cost budget set` and `remove` refuse `--json`.
- **Config files** (#1644, #1614, #1630, #1651). Keys set through YAML aliases and merge keys are
  read, and so are keys in any case: `Default_Storage_Class` was ignored. A key set twice, a list
  where one value goes, or recursive aliases exit 2, naming the line. `config --validate` counts set
  but unread keys as warnings, marks them "(not read)", and reads `storage.default_storage_class` as
  the writers do.
- **Output** (#1631, #1651, #1906, #1622). The AWS SDK's "Response has no supported checksum" lines
  no longer print on stderr. An error before a command starts, such as an unknown flag, is logged in
  the CLI's format. An unreadable resume state is warned of once, on stderr; it printed on every
  lookup and over the dashboard. A direct upload prints "Storage: direct" instead of a shard plan.
  `alerts config` says whether the Slack and webhook variables are set.
- **Signals** (#2038, #1898). A Ctrl-C or SIGTERM that lands as `upload` finishes is no longer lost,
  and one during a failure reports the failure, exit 1. `create upload` stops on Ctrl-C or SIGTERM
  as `upload` does, exit 130 or 143, keeping its resume state and naming the directory to resume.
- **`lifecycle --bucket`** no longer panics on a date-based transition or a rule with no ID, and
  shows the filters and expirations it left out (#1921).
- **`dvc status`** opens files as an upload does (#1821, #1829). A link or special file reports
  `cannot compare (not a regular file)`, and an unreadable file `cannot compare (unreadable)`; they
  were `missing`, and a FIFO hung the command. A `LOCAL_PATH` that isn't a directory exits 2.
- **`dataset versions`** lists an encrypted first version it can't decrypt as unreadable (#1937). It
  left it out, or failed with "no dataset … found".

### Changed
- **Budgets follow the accrual ledger** (#1444):
  - Recorded spend prices storage on the bytes S3 stores, the compressed archives for a chunked
    upload, not the files' raw size (#1702). An entry whose stored size is partly estimated stays
    raw until `budget reconcile --apply` measures it. Records from v0.51.1 or earlier keep their raw
    size until then. The volume quota still counts raw bytes.
  - The gate refuses an upload when it would take the cost budget's window over budget (#1475). The
    projected total is what the ledger accrued in the window, plus the stored data kept to the
    window's end, plus the upload and its requests. The gate fails closed when a cost budget applies
    and the ledger is denied, corrupt or from a newer release, and when a cost budget or volume
    quota came from the S3 store's local copy. `budget status` and `list` say on stderr when budgets
    came from that copy.
  - The gate adds a chunked upload's archive overhead, about 2.6 to 3.1 KiB per file (#1970), and a
    resume prices a source that has grown since its state was saved.
- **Transfer mode** (#1647, #1811, #1628). On a tree small enough for direct mode, chunk flags pack
  a full version of `sync` or `ghostship run`, and `create upload --shards`, into chunks, as they do
  for `upload`. An incremental keeps its dataset's mode, so the mode changes only at a full version.
  A version that mixes its dataset's modes warns, under `--quiet` and in the heartbeat too. `upload
  --compression-level 0` no longer forces chunks. `migrate` always packs into chunks, as its help
  says, and reports the shards they are in. An incremental sizes its mode and progress totals by its
  change set instead of walking the whole tree again.
- **New optional manifest fields**, in format 2.3: `track_deletes` (#1757), `replaces_manifest_id`
  (#1842), and `rebalanced_from` and `rebalance_check` (#1940). `balance --execute` marks its chunks
  with the S3 metadata `cargoship-rebalance: by-key`, and `dataset prune` marks each compaction
  backup `cargoship-compaction: checked` (#1940, #1853).
- **Deprecated:** `--cache-gb` on `restore`, `browse` and `restore jobs download` (#2008), and
  `create upload --http2-max-streams`, now hidden, which never had an effect (#1651).
- **Go API:**
  - `manifest.Builder.RecordDirect` replaces `RecordDirectFile`, `SetFileContentHash` and
    `SetFileMode` (#1628).
  - `GlacierRestorer.AltKey` is now `AltKeys`, and `SelectiveExtractor.LegacyObjectKey`
    `AlternateObjectKeys`. `manifest.NewObjectKeys`, `ReadAtAlternates` and `StoredUploads` are new
    (#1637).
  - `manifest.DVCLocalPath` takes the manifest (#1836). A `manifest.NewSelectiveExtractor` cache
    size of 0 no longer means 10 GB; pass `manifest.DefaultChunkCacheSize` (#2008).
  - `resume.ListStates`, `FindStateBySource` and `DetectInterruptedUpload` also return the states
    they skipped, and `CleanupOldStates` takes a writer (#1906).
  - `migration.MigratorConfig.BeforeUpload` takes `pipeline.ArchiveMembers` (#1970).
  - `CongestionController` and `CongestionControlCore` gain `ReleaseResources` (#1695).
  - `NewPipeline` refuses `ChunkingConfig.EnableFileSplitting`, which an upload can't store (#1628).
  - `HTTPTransportConfig`'s unapplied HTTP/2 and buffer fields, `SetTCPBuffers`, and
    `FileDeduplicationIndex.FindFileByPath` and `UpdateFileLocationByPath` are removed (#1648,
    #1821). A fleet config's `s3_config.http_transport` now warns.

### Added
- **The accrual ledger** (#1472, #1473). A budget store keeps it under `accrual/` on S3, or in
  `budgets.accrual.json` beside a local store, with conditional writes. Every recorded upload writes
  an entry with the upload's location, and the records from before v0.52.0 are adopted once, priced
  from the AWS Price List where it answers. With a budget store, `delete`, `dataset prune`,
  `scuttle` and `ghostship scuttle --purge-data` close what S3 confirmed deleted. Data deleted
  before its class's minimum storage duration books the rest of that minimum, and an overrun it
  causes is warned of. `balance --execute` opens an entry for its new chunks and closes what it
  vacated.
- **Budget windows: `budget set --period`, `--start` and `--end`** (#1474): `monthly`, `quarterly`,
  `yearly`, `fixed` or `lifetime`, in UTC. A new budget gets a monthly window. `budget status` and
  `list` show the window and what accrued in it.
- **`budget reconcile`** (#1477, #1883, #1979, #2029, #2036) checks the ledger against an S3 listing
  of each entry's location. It closes uploads that are gone, follows class transitions, corrects
  sizes, re-prices an unchanged entry when its price changed, and with `--adopt` opens data no entry
  stands for. It books a move made outside CargoShip as S3 bills a move, dating one S3 Replication
  made by an earlier listing or by `--moved-at`. `--attribute` opens data no project counts. It is a
  dry run unless `--apply`, with `--json` codes, `--location`, `--min-age` and `--bucket-gone`.
- **`budget entry close` and `budget entry reattribute`** (#2036) end an entry by hand, booking the
  rest of its minimum, or move its data to another project. Both are dry runs unless `--apply`, and
  record `--note`.
- **`balance --repair`** (#1940) points each file `verify --deep` reports `MISBALANCED` back at its
  original chunk, when that chunk still holds the file's bytes. It writes and deletes no chunk, and
  is a dry run unless `--execute`. `--accept-unresolved` marks the version checked with files it
  can't repair. `dataset prune` checks the files an old balance moved before it compacts, and marks
  the compaction checked.
- **`--keep-copy PATH`** on `restore`, `download`, `browse`, `restore jobs download` and `restore
  jobs check` (#1972, #2128).
- **`--allow-mixed-roots`** on `restore`, `download`, `restore jobs download`, `dvc export`,
  `dataset prune` and `upload --incremental` (#1713, #1827).
- **`--allow-dropping-files`** on `delete` and `dataset prune` (#1757, #1891).
- **`--trust-plaintext-manifest`** on `sync` and `upload --incremental` (#1629, #1652).
- **`sync --exclude`** (#1784).
- **`ghostship run` options:** `--allow-empty-source` and `--max-delete-percent` for `SOURCE_DIR
  S3_URL` (#1632), and `--drop-encryption`, or the watch-path key `drop_encryption` (#1641).
- **`ghostship iam-policy --region`** (#1763).
- **`--allow-relocated` on `shell` and `restore jobs download`** (#1715, #1619).
- **`restore jobs check --overwrite`, `--skip-existing` and `--newest-name-wins`** (#2128).
- **`cargoship resume clean UPLOAD_ID`** (#1740).
- **New columns and fields:**
  - `fleet status`'s `INSTANCE` (#1613), `UNFINISHED` and `HELD` (#1907) columns, and
    `sources[].note` in `--json` (#2012).
  - A `MANIFEST` column in `dataset versions`, with `manifest_encrypted` and `readable` in `--json`
    (#1937).
  - `would_fail` (#2104), and `copies_left_out` and `would_refuse` (#1972), in `restore --json`.
    `root_spelling_copies` in `list --json` (#1972), and `mixed_source_roots` in `info --json` and
    `list --json` (#1827).
  - The `cleaned_copies` fields in `lifecycle tag-existing --json` (#2126), `archived_backups` in
    `verify --deep --json` (#1940), and `already_completed` in `upload --json` (#1756).
  - `scan_interval_seconds` and `cycle_interval_seconds` in the heartbeat (#1612).

### Documentation
- **The docs site builds again, and every pull request builds it** (#2155). Six wrapped lines on
  three pages began with a placeholder such as `<upload-id>`, which VitePress read as an unclosed
  tag, so the /dev docs stopped updating.
- **Audit 4's docs items** (#1604):
  - Troubleshooting lists every refusal v0.51.0 added, the security page has a section on plaintext
    manifests over KMS-encrypted data, and recovery covers a manifest refused as not trusted.
  - The docs no longer call CargoShip beta, and give format 2.3 and 16-digit upload IDs. Help text
    drops unsourced figures.
  - The upgrading page has v0.51 before-you-upgrade items and data checks.
  - The fleet docs say a write-only writer reads its own manifests, and list `fleet monitor`'s
    alerts and exit codes (#1592).
- **The deployment guide documents the logfmt fields** of `ghostship run` and `fleet monitor`
  (#1651).
- **The v0.51.1 real-AWS verification row** (#1602).

### Testing
- **Cross-version fixtures written by the released v0.24.0, v0.30.0, v0.31.0, v0.44.0 and v0.51.1
  binaries**, in an isolated environment (#2007): chained, compacted, balanced and encrypted sets,
  direct and chunked, each restored byte-identical. v0.43.1 fixtures cover rooted prefixes (#2132).
- **A released-binary compatibility lane for the budget store** (#1444): v0.51.1, v0.44.0 and
  v0.14.0 share a store with this build. It isn't a required check.
- **New pins:** a file changed between scan and read (#1741), a stopped run's in-flight chunk writes
  and their multipart uploads (#1983), a relative `lnk/../x` watch path (#1614), and the checked
  numeric flags (#1651).
- **Flaky tests fixed:** #1598, #1599, #1689, #1692, #1780, #1839, #1904, #1918, #1945, #1946,
  #1985, #2082, #2117 and #2129. No test recovers a nil-client panic any more (#870).

### CI
- **`cmd/cargoship/cmd`'s integration tests run in shards** (#2098, #1862, #1804, #1742). A gate
  job, "Integration (emulator)", passes only when every shard passes, and fails by name when one was
  cancelled. Each test drops its emulator bucket.
- **The pre-commit quality report lints once** and fails a lint timeout by name (#1947).

### Dependencies
- Go 1.27.5 and `golang.org/x/net` v0.64.0, under Security (#2166).
- Go modules (#1911, superseding #1872 and #1874–#1882): aws-sdk-go-v2 1.48.2 (s3 1.117.0,
  cloudwatch 1.77.0), smithy-go 1.28.11, klauspost/compress 1.20.5, sethvargo/go-retry 0.7.0,
  charmbracelet bubbles 1.0.1, log 1.0.1, lipgloss 1.1.1 and x/ansi 0.12.0, afero 1.16.0, otel
  auto/sdk 1.2.2, and modernc memory 1.13.1; the nested modules tidied.
- dvc-cargoship: `filelock` 4.3.0 (#1600).
- CI: `sigstore/cosign-installer` 4.1.4 (#1738), `aws-actions/configure-aws-credentials` 6.3.1
  (#1737), `anchore/sbom-action/download-syft` 0.24.4 (#1736).

### Internal
- **Library-only fixes**, which no command reaches:
  - `pkg/staging`: the compression selector's prediction cache has its own lock, and the buffer
    manager's `Shutdown` fails queued requests instead of panicking (#1742). A pipeline run ends its
    staging or adaptive transporter's goroutines (#1991).
  - `pkg/aws/s3`: `StagingTransporter` fills each multipart part in a buffer of its own, and fails a
    short or stalled stream (#2020). The coordinator gives back the congestion slot a full prefix
    queue refused (#1695).
  - `pkg/pipeline`: an optimized multi-prefix upload stops its BBR prober (#1868), and the
    single-prefix uploader's cleanup deletes a chunk whose PUT response was lost (#1643).
  - Budget periods, which only library callers set: a period's volume quota alerts at its threshold,
    over it, and on a projection past it (#1716).
- **The dead `calculateTransferCost` is removed** (#1681). It assumed a 1 GB free egress tier.
- **The `NewPipeline` godoc says multi-prefix upload is the default** (#2013).

## [0.51.1] - 2026-12-05

Identical product code to v0.51.0. It is released so that the current version carries a passing
real-AWS verification report.

### Fixed
- **The real-AWS verification run no longer fails on a test helper's mistake** (#1593). v0.51.0's
  run failed: 53 of 54 suites passed, and the 20-file corpus round-tripped byte-identical. Two
  `pkg/aws/cost` tests failed in the goroutine-leak helper. It ran its check when the test started,
  so it flagged the idle HTTPS keep-alives that earlier tests had left, and it never checked the
  test itself. It now checks when the test ends, ignores goroutines that were running before the
  test, and ignores idle keep-alive connections. No real leaks were found across its 75 call sites.
  **No product code changed.** The failed report stays attached to the v0.51.0 release, and its row
  in the verification table is kept.
- **The verification report's byte-identity cells come from the round-trip test's own result**
  (#1594). v0.51.0's report printed "Byte-identity failures: ≥1" over a round-trip that passed,
  because the cell came from the run's overall status. "Files round-tripped byte-identical"
  printed the corpus total even when files differed. Both cells now come from
  `TestRoundTripProperty`. A failure shows how many files differ, or "see CI" when the test failed
  before comparing, or "unknown" when its result isn't in the log.

## [0.51.0] - 2026-12-05

The fixes from audit 3 (#1415). Writes can no longer land on another upload, or on a dataset version
that changed under them. `delete` finds what failed and interrupted runs left. Every reader refuses
a plaintext manifest substituted over KMS-encrypted data. Many inputs that were accepted and then
ignored are now read or refused. The manifest format is now 2.3 (#1504): a manifest lists in
`required_features` what a reader must understand, and readers from this release refuse one they
don't. Readers up to v0.50 still read a 2.3 manifest. The archive layout is unchanged.

### Upgrade notes
What to do for each change is on the upgrading page, under "v0.51.0".
- **A plaintext manifest not stored under its data's KMS key is refused** (#1560, #1581) by
  `verify --deep`, `restore`, `restore jobs download`, `download` (and the DVC remote), `browse` and
  the archive shell. Plain `verify` warns. For a genuine one, written since v0.44.0's release by an
  older CargoShip or by hand, pass `--trust-plaintext-manifest`.
- **`sync` and `ghostship run` refuse an empty source, and a version that records more than half
  the files deleted** (#1450). Pass `--allow-empty-source` or `--max-delete-percent`, or set
  `allow_empty_source` or `max_delete_percent` on the watch path. Upgrade agents before you sign a
  config that sets either.
- **A resume that can't continue the upload it names is refused**: another source's upload (#1435),
  a change of encryption (#1527, exit 2; `--force-restart` starts over), or another shard count
  (#1439, exit 2).
- **The config file's `storage.kms_key_id`, `security.require_encryption` and
  `storage.default_storage_class` apply to `create upload`, `migrate`, `resume` and `ghostship run`
  too** (#1459, #1532). Under `require_encryption` they refuse to run without a key. With a class
  set, they store in it.
- **More mistakes exit 2, before any AWS call** (#1460, #1461, #1463, #1464, #1493). These include
  a mistyped subcommand, a config boolean that isn't an unquoted `true` or `false`,
  `use_transfer_acceleration: true`, and flags that don't apply. `ghostship sign-config` refuses
  the settings only the legacy daemon read (#1462).
- **Fleet:**
  - `ghostship run SOURCE_DIR S3_URL` needs a writer id (#1448).
  - A fleet base with a `writers` segment is refused, and the ids `fleet` and `writers` are
    reserved (#1424).
  - A watch path reached through a symbolic link in a parent directory needs
    `follow_root_symlink` (#1417).
  - `fleet monitor` alerts on an unhealthy writer, and on a fleet with no writers unless
    `--allow-empty`, and `--once` exits 1 for either (#1420, #1421).
  - The write-only writer policy grants read access to the writer's own manifests, by exact name
    (#1561). An existing writer gets it when its policy is regenerated with `ghostship iam-policy
    --write-only` and attached; `init --mint` refuses a writer that exists.
- **A failed `cargoship sync` deletes what it stored** (#1563), so its role needs `s3:DeleteObject`
  on the prefix. `delete` removes an interrupted upload (#1534) and one that saved no manifest
  (#1563), and refuses while one may still be running.
- **Cost figures change:**
  - The budget gate and the estimates bill GLACIER and DEEP_ARCHIVE's per-object overhead, and
    multipart requests, as S3 does (#1445, #1528).
  - `estimate` prices every object `upload` would store (#1529).
  - The restore cost cap counts restore requests and the IR/IA retrieval fees (#1442).
  - Forecasts count idle days (#1443).
  - An `--auto-tier` upload is gated at its dearest class and recorded per class (#1443, #1497).
  - An `s3://` budget store is read with the command's credentials (#1564).
- **`balance --execute`** keeps the chunks' storage class, refuses archived or mixed-class chunks,
  and asks before deleting chunks younger than their class's minimum storage duration. Pass `--yes`
  in scripts (#1531).
- **Go API:** `pipeline.RebalanceConfig.StorageClass` and `MinShardSize` are removed (#1531, #1571),
  and `cost.Manager.RecordOperationCost` takes an object count (#1528).

### Security
- **A plaintext manifest substituted over an `--encrypt-manifest` upload's is refused** (#1560,
  #1581). Since v0.44.0, every manifest of an upload whose data is under a KMS key is stored under
  that key. Storing an object under a key takes the right to use it. So a plaintext manifest written
  since then and stored without the key may have replaced an encrypted one, for example to leave a
  file out. Every command that reads data refuses it. Plain `verify` reads how one data object is
  stored (one HEAD, two for KMS data) and warns. A manifest written before v0.44.0 gets a warning.
- **Encryption settings that weren't applied:**
  - `create upload`, `migrate`, `resume` and `ghostship run` ignored `security.require_encryption`
    and `storage.kms_key_id`, and wrote under the bucket's default encryption (#1459).
  - `require_encryption: "true"` (quoted), `1` or an empty value read as unset (#1460).
  - A resume could add a key or `--encrypt-manifest`, leaving one upload encrypted two ways
    (#1527).
- **The local resume state is private** (#1440). `~/.cargoship/state/` is `0700` and each file in
  it `0600`. They were readable by any local user, and they hold the KMS key ID, bucket, prefix and
  file names.
- **Fleet:**
  - A heartbeat's writer id is taken from its key, not its body, so one writer can't report as
    another (#1423).
  - Under the base `s3://B/writers`, a writer named `fleet` could write the control prefix (#1424).
  - An agent that couldn't save its config baseline lost rollback and scope-widening protection
    on every restart (#1419).
  - A watch path reached through a symbolic link in a parent directory was followed without being
    pinned (#1417).
- **The fleet image runs `apk upgrade` and is Trivy-scanned** (#1422). The images up to 0.50.0
  carry 7 HIGH findings, since fixed, in busybox, ssl_client, libssl3 and libcrypto3. The cargoship
  binary doesn't use libssl.

### Fixed: data loss and orphaned objects
- **An upload never writes over another with the same upload ID** (#1436). A fresh upload checks
  that `uploads/<id>/` is unused before its first write. The final manifest is written create-only
  (`If-None-Match: *`). Upload IDs now carry 64 random bits. When the response to that PUT is lost,
  the upload reads the manifest back and recognises it as its own (#1515).
- **An upload copied to another upload ID is refused** (#1426). Read as the copy, its manifest
  named the original's objects: `verify --deep` passed after the copy's data was gone, and `delete`
  removed the original's chunks. `--allow-relocated` reads such a copy from its own objects.
- **A sync or `upload --incremental` fails when its parent version is deleted or rewritten while
  it runs** (#1506, #1562). It used to record a version on a manifest that was gone. It now deletes
  what it stored. `upload --incremental` also numbers its version after the dataset's HEAD (#1562).
- **Sync keeps one dataset:**
  - It builds on the chain head, not on the version with the newest timestamp, so a writer's clock
    stepping back no longer forks it (#1453).
  - `sync --force` and an expired fleet cache keep the dataset ID (#1454).
  - A chain from before v0.31.0 keeps its dataset when a read fails (#1455).
  - A write-only writer whose cache entry a newer CargoShip wrote fails the cycle instead of
    starting a new dataset (#1582). One whose entry an older cache schema wrote keeps its dataset
    through the full sync that follows (#1586).
  - A write-only writer whose dataset HEAD `delete` removed writes a full version in the same
    dataset instead of chaining to the missing one, and its heartbeat says so (#1561). `delete`
    warns when a writer's recent heartbeat shows it building on the upload.
  - A cycle diffs against the manifest cache only when every unreadable manifest is an access
    denial (#1455).
- **`delete` finds what failed and interrupted runs left:** objects under `uploads/<id>/` that the
  manifest doesn't name (#1432), an interrupted upload, from its partial manifest (#1534), and an
  upload that saved no manifest (#1563). Objects that another upload's manifest names are kept. A
  failed `cargoship sync` now cleans up after itself (#1563).
- **An interrupted upload aborts its open multipart uploads** (#1437), on a fresh context. Their
  parts were billed and didn't show in object listings.
- **Resume:**
  - It refuses another source's upload (#1435).
  - It records the scan's totals, so `upload` offers to resume (#1438).
  - It keeps the shard count, and treats a signal during the final manifest write as an interrupt
    (#1439).
  - It drops a stored chunk it replaced from the manifest, and deletes the chunk (#1440).
  - Writable files uploaded on Windows record 0644, not 0666 (#1439).
- **`restore --dataset-id`, `browse --dataset-id`, `dataset diff` and `dataset list` refuse to pick
  the newest version while a manifest can't be read** (#1428). `--version N` naming a readable
  version goes ahead, with a warning.

### Fixed: verify and restore
- **Frames:**
  - `verify --deep` checks each frame's uncompressed span, and restore slices a frame only at a tar
    header that names the file (#1427).
  - Restore checks the frame checksum when the endpoint ignores `Range` (#1429).
  - A frame's decode is bounded by its recorded size, so a small frame can't decode to hundreds of
    megabytes in memory (#1430).
- **A file without a checksum of its own is refused when its archived size differs from the
  manifest's** (#1434).
- **Restore retrieves chunks in INTELLIGENT_TIERING's archive tiers** (#1434). Their retrieval is
  reported as no fee, verified against the AWS Price List on 2026-12-04, instead of with a table
  warning (#1535).
- **A dedup duplicate restores with its own mode** (#1431): uploads record it, and restore applies
  it.
- **Two names from different versions that differ only in case or Unicode normalization are
  refused** (#1433) by restore, download, browse and `restore jobs download`. On a destination that
  can't tell them apart, one was silently left out. `--newest-name-wins` keeps the newer.
- **`verify` passes on pruned datasets** (#1451). `dataset prune` accepts a chunked dataset with a
  deletion-only version (#1452), and counts only objects that exist (#1454).
- **`--version N` in a forked dataset** picks the version HEAD descends from, or refuses and names
  the candidates (#1454).
- **exFAT's 10 ms modification times** no longer make sync take every restored file for changed
  (#1454).
- **`list` and `info` show an incremental version's whole dataset** (#1433).
- **`--pattern` matches paths relative to the source**, such as `data/*.csv` (#1433).
- **`dataset diff` dates are local days, and the archive shell no longer panics on a recorded hash
  shorter than 8 characters** (#1433).

### Fixed: budgets and cost
- **`ghostship run` and `fleet monitor` re-read the budget store** at every gate check and monitor
  pass (#1441). A budget set after start is enforced, and agents sharing a ceiling see each other's
  spend.
- **Pricing and records (#1443):**
  - A table price taken after a failed Price List lookup stands for 15 minutes, not 24 hours.
  - Forecasts and the burn rate count idle days.
  - A cost that can't be saved to the store is reported.
  - `cost upload`, `migrate --dry-run`, `lifecycle --estimate-size` and the help text price from
    the one table, live first and net of contract pricing.
  - `cost estimate` no longer claims compression savings.
- **`--auto-tier`** is gated at the dearest class its tiers can reach (#1443), and recorded in each
  class it stored in (#1497).
- **The restore cost cap counts restore requests and the GLACIER_IR, STANDARD_IA and ONEZONE_IA
  retrieval fees** (#1442). 1,000 GLACIER chunks at Expedited were estimated at $0.29 against a
  $10.29 bill.
- **Objects are priced as S3 bills them:**
  - GLACIER and DEEP_ARCHIVE add 40 KB to every object: 8 KB at STANDARD's price and 32 KB at the
    class's. The estimates (#1445) and the budget gate (#1528) now price it that way.
  - Uploads are counted as one PUT per object under 16 MiB, and a multipart upload of 64 MiB parts
    above that (#1528).
  - `estimate` prices and times every object `upload` would store, not one archive (#1529).
- **Cost windows are calendar days across DST changes:** `cost report` and `cost project --period`
  (#1528), and `cost burnrate --days` and the forecasts' history (#1565).
- **The budget gate's Price List lookups time out after 30 s** and fall back to the table (#1528).
- **An `s3://` budget store is read and written with the command's credentials** (#1564), not the
  default credential chain.
- **`lifecycle --estimate-size` estimates only** (#1446). It used to apply the template first.
- **`estimate` on an empty tree says so, and each fallback warning is per class and component**
  (#1445).
- **`cost benchmark-compare` is net of contract pricing** (#1449).

### Fixed: fleet
- **`fleet monitor` alerts on unhealthy writers, empty fleets and fast clocks** (#1420, #1421,
  #1418). A heartbeat's age takes S3's clock into account, not just the writer's.
- **`ghostship`:**
  - `sign-config` refuses, and `validate-config` and `run` warn about, the settings only the legacy
    daemon reads (#1462).
  - `run` needs a writer id for `SOURCE_DIR S3_URL` (#1448), and checks `--storage-class` (#1532).
  - A scope widening adopted at startup is logged (#1425).
- **`ghostship validate-config --strict` counts every warning** in its summary (#1533).

### Fixed: `--auto-tier` and access times
- **`--auto-tier` tiers from access times as CargoShip found them** (#1539, #1516, #1551).
  - The shard estimate's sample reads no longer send those files to STANDARD.
  - On Linux, source files are read with `O_NOATIME`, so CargoShip's own reads don't make a later
    upload tier them warmer. That covers the archiver, the estimator, the content and dedup hashes,
    the resume validator, and the `dvc.yaml` and `dvc.lock` reads.
  - A tier-aware resume groups each stored file in the class S3 lists it in.
  - The tier-aware chunker no longer leaves out a file grouped in a class outside its fixed order.

### Fixed: the CLI
- **Usage errors exit 2, before any AWS call** (#1463). These include flag-group conflicts,
  `--storage-class` typos (now checked, case-insensitive), malformed URLs and output formats across
  commands, and negative budgets.
- **Input that was accepted and then ignored** (#1461, #1464, #1492, #1493):
  - A mistyped subcommand under a group command exits 2.
  - Chunk flags pack a small tree into chunks.
  - `create upload --progress-format json` keeps stdout JSON, and `--chunk-size-mb` sizes the
    chunks.
  - `multipart_threshold` takes effect, and `cost_control.upload_history_location` is read.
  - A bad `magika:` value refuses the run.
  - A command takes one file selection.
  - The cost commands use your profile and region.
  - `alerts test` fails when nothing is delivered.
  - Failure reports go to stderr, and a declined prompt exits 1.
- **`dashboard --profile` and `--region` need an S3 target** (#1533).
- **Next steps suggest `verify --deep`, `cost upload` takes the upload URL, and `estimate` no longer
  reports a network condition it didn't measure** (#1449).
- **A bad `storage.default_storage_class` is reported by the key and the file** (#1532, #1565), not
  as `--storage-class`.
- **A manifest records the compression the upload achieved** (#1447). `info`, `list` and
  `cost upload` show it. They showed 100% and level 3 for every upload.
- **`balance`:**
  - It keeps the source chunks' storage class instead of writing STANDARD (#1531).
  - It refuses archived and mixed-class chunks, and confirms early-deletion charges (#1531).
  - Its dry run projects the balance the plan leaves (#1571).

### Changed
- **Manifest format 2.3** (#1504). When a manifest uses `frames`, `direct` or `encrypted-manifest`,
  `required_features` lists it; `direct` and `encrypted-manifest` are new names in
  `format_features` too. A reader refuses an unknown required feature with "this archive needs a
  newer cargoship". The refusal of a newer major format version now starts the same way (#1582).
- **Upload IDs are the date plus 16 hex digits** (#1436). 8-digit IDs stay valid.
- **Go API:** `pipeline.RebalanceConfig.StorageClass` (#1531) and `MinShardSize` (#1571) are
  removed, and `RebalanceConfig.Confirm` is new. `cost.Manager.RecordOperationCost` takes an object
  count (#1528).

### Added
- **`--trust-plaintext-manifest`** on `verify`, `restore`, `restore jobs download`, `download`,
  `browse` and `shell` (#1560, #1581).
- **`--allow-relocated`** on `verify`, `restore`, `download`, `browse`, `info` and `list` (#1426).
- **`sync --allow-empty-source` and `--max-delete-percent`**, and the watch-path keys
  `allow_empty_source` and `max_delete_percent` (#1450).
- **`--newest-name-wins`** on `restore`, `download`, `browse` and `restore jobs download` (#1433).
- **`create upload --kms-key-id` and `migrate --kms-key-id`** (#1459).
- **`fleet monitor --allow-empty`** (#1421), and `stored_at` in `fleet status --json` (#1418).
- **`balance --yes`** (#1531).
- **New JSON and output fields:**
  - `cost estimate --objects` and `cargoship-cost -objects`, with `objects` and `objects_assumed`
    in the JSON (#1528).
  - `upload_requests` and `upload_mode` in `estimate --format json` (#1529).
  - `incremental`, `version_files` and `version_bytes` in `list --json`, and a Dataset Version
    section in `info` (#1433).
  - `retrieval_no_fee` in the restore dry run's JSON (#1535).
- **`dataset diff --from` and `--to` take an upload ID** (#1454).

### Documentation
- **New pages: How CargoShip prices, and Limits and sizing** (#1416).
- **Updated pages** (#1416):
  - Troubleshooting, recovery and upgrading cover the budget, pricing and fleet refusals.
  - The examples are current and runnable, and the committed binary is gone.
  - The fleet docs show `fleet status`'s VERSION and CONFIG columns, and a signing-key rotation
    order that keeps agents running.
- **Large files aren't split across chunks** (#1495): the docs that said so are corrected.

### CI
- **staticcheck runs on its own** in the pre-commit hook (#1536) and in the lint job, with and
  without the integration tags (#1566), since golangci-lint honours `//nolint`.
- **A `docker-build.yml` HEALTHCHECK check that passed on a missing image is fixed** (#1566).
- **A data race in a failover test is fixed** (#1494).

## [0.50.0] - 2026-12-03

Consistent pricing in `analyze`, fleet-config and fleet-status fixes, multiregion data races, and
a real-AWS report pipeline that can't hide a failed attach. The archive and manifest formats are
unchanged (2.2).

### Upgrade notes
- **`analyze`'s numbers change for everyone** (#1397, #1405), even without contract pricing: it now
  prices like `estimate` — live Price List first, the dated table as fallback, net of
  `cost_control.pricing` — with each class's own request rates, its minimum billable size, the
  Intelligent-Tiering monitoring fee only on objects of 128 KB or more, and GLACIER_IR priced as
  itself. Migration estimates rise accordingly (requests and PUTs per class).
- **A fleet config that sets `include_patterns`, `min_age` or `recursive` on a watch path** (#710,
  #1407): those keys were never applied. `sign-config` now refuses such a config, `validate-config`
  warns (`--strict` fails), and `ghostship run` warns (`--strict` refuses). Remove the keys and
  re-sign before upgrading an agent that runs with `--strict`. Configs signed earlier still run.
- **`fleet status` has two new columns, `VERSION` and `CONFIG`** (#706, #1410). Scripts that split
  the table by position must account for them; `--json` is unchanged.

### Fixed
- **A LIST request is priced at STANDARD's rate** whatever the class (#1397), as S3 bills it; #1291
  had used each class's own PUT rate, up to 10× high for DEEP_ARCHIVE.
- **`analyze` charged the Intelligent-Tiering monitoring fee on small objects and priced GLACIER_IR
  as GLACIER** (#1397).
- **Data races in `pkg/multiregion`** (#708, #1406): one lock now guards region state and callers
  get copies. Library-only; the CLI doesn't use it.
- **`sync --checksum` exits 2** (usage error), not 1 (#1402, #1403).
- **The `compose.yaml` from `ghostship init` sets `hostname:`** from the writer ID and quotes
  `--writer-id` (an ID such as `007` made `docker compose` reject the file) (#703, #1409). The NAS
  guide's Docker discovery now picks one path or fails loudly, and warns that upload IDs don't sort
  by time within a day.
- **A flaky region test** matched "301" inside a random upload ID (#1404, #1412).

### Added
- **`fleet status` `VERSION` and `CONFIG` columns**, a `Version` column in the dashboard's Fleet view,
  and a hint to try the bucket root when no writers are found below it (#706, #1410).
- **`analyze` list, net and savings**, a `Prices:` line, and JSON `*_list_net`, `discounts_applied`,
  `price_sources` and `provider_rates` (#1397, #1405).

### CI
- **The real-AWS report is attached by its own job** (#717, #1411): a failed attach no longer looks
  like a failed verification, a FAILED report is attached too, the job waits for the release to be
  published (backing off to a 5-minute cap, up to an hour), and a manual run can re-attach an earlier
  run's report. The published verification-reports page is built from `main`, so a filled-in row
  shows without waiting for the next release.

## [0.49.0] - 2026-12-03

Pricing you can trust (#1391): prices are read live from the AWS Price List first, a price from
the built-in table is dated and announced, negotiated contract pricing (EDP/PPA discounts, fixed
rates) and the GDEW egress waiver are applied on top, every cost output shows list, net and
savings, and budgets are enforced on net. The archive and manifest formats are unchanged (2.2).

### Upgrade notes
- **DEEP_ARCHIVE spend recorded by v0.14.0–v0.48.0 may be 21× too high** (#1391, #1393, #1394).
  With credentials allowed `pricing:GetProducts`, live pricing took the Storage family's only "Glacier
  Deep Archive" product, the *staging* rate of $0.021 per GB-month, for DEEP_ARCHIVE storage
  ($0.00099). The budget gate overstated DEEP_ARCHIVE uploads accordingly: it could refuse uploads
  that fit a cost budget, and alerts fired early. It never undercounted. Credentials without that
  permission, including the write-only fleet-agent role, priced correctly from the table. Upgrading
  does not repair existing records; a DEEP_ARCHIVE record whose cost / size is about $0.021 per GB
  was priced at the staging rate.
- **`estimate` prices live by default** (#1393). Pass `--offline-pricing` to price from the built-in
  table without an API call; `--real-time-pricing` is deprecated.
- **Contract pricing is new config** (#1396): `cost_control.pricing.discounts` and `price_overrides`.
  The old keys `global_discount`, `service_discounts`, `custom_pricing`, `reserved_instance_discounts`,
  `savings_plans_discounts` and `enterprise_discount` were never read by the CLI and are removed; a
  config that still has them gets a warning naming the replacement. A bad value in
  `cost_control.pricing` stops every command with exit 2, like an unparseable config (#1349).
- **With contract pricing set, budgets enforce on net cost** (#1396), so an upload refused at list
  price may now pass. Existing records are not repriced.
- **`restore --max-restore-cost` compares the net retrieval cost** (#1398) when contract pricing is set.

### Added
- **Contract pricing** (#1391, #1396): `discounts: [{name, percent, storage_classes, components}]`,
  compounded in the order listed (10% then 20% is 28% off), and `price_overrides` for fixed negotiated
  rates per class (`storage_per_gb_month`, `put_per_1000`, `get_per_1000`, `retrieval_per_gb`,
  `monitoring_per_1000_objects`). An override is taken as already net: discounts don't stack on it.
- **GDEW egress waiver** (#1391, #1398): `cost_control.pricing.egress_waiver: {program: gdew, percent:
  100}`. GDEW is applied at the master payer account, so a covered account's internet egress is
  waived in full by default; lower `percent` if your payer passes back only part of the credit. The
  15% cap is not modelled. CargoShip can't verify eligibility; the setting is your assertion.
- **List, net and savings** in `estimate`, `cost estimate`, `cost project(s)`, `cost report`, `budget
  status` and budget alerts, text and JSON (`*_list_net` fields, `discounts_applied`) (#1396). Cost
  records keep net (`cost`), list and the discount names.
- **`restore` and `browse` estimate data transfer out** (#1398): a `Data transfer out` line, net and
  list, that assumes the data leaves AWS (EC2 in the bucket's region transfers nothing billable).
- **`cost_control.require_live_pricing`** (#1395): the budget gate refuses to enforce on a price from
  the built-in table.
- **A dated built-in price table** (#1395): `verified_on` 2026-12-03, a stderr warning naming the
  class, the reason and the table's age whenever a price comes from it, price sources in JSON, and a
  CI check that fails when the table is more than 90 days old.

### Fixed
- **DEEP_ARCHIVE storage and PUTs, and internet egress, are priced live from their own services**
  (`AmazonS3GlacierDeepArchive`, `AWSDataTransfer`) (#1394); GLACIER storage and PUTs are now live
  too (#1393, #1395). One Price List class mapping, pinned to recorded AWS responses, replaces two
  divergent ones (#1277, #1393).
- **Live prices were reported for table prices, marked up 10% outside the US**, and any region
  outside an 11-region list was priced as us-east-1 (#1395).
- **Restore request prices corrected** against the Price List (#1394): DEEP_ARCHIVE standard $0.10
  and bulk $0.025 per 1,000 (were $0.025 / $0.0025); GLACIER bulk retrievals and requests free; the
  fallback table's GLACIER ($0.0036) and INTELLIGENT_TIERING ($0.023) storage prices corrected.
- **A failed price lookup is cached** for 15 minutes and bounded at 30 s (#1393), so a run without
  pricing credentials makes one API call, not ~20.
- **`cost project` subtracted the savings twice** in its "Effective Cost" line (#1396).

## [0.48.0] - 2026-12-03

The follow-ups deferred from the audit-2 remediation (#968): symlinked source roots, fleet
monitoring of silent writers, mode 0000 files, the forecast's exhaustion probability, cleanup
reporting, and the Dependabot backlog. The archive and manifest formats are unchanged (2.2);
manifests gain one optional field, `source_link`.

### Upgrade notes
- **`--quiet` no longer prints the `✅ Manifest uploaded` line** (#1300, #1380), on `upload`, `sync`,
  `create upload` and `migrate`. Read the upload ID from `--json`. A dvc-cargoship older than
  v0.47.0 scraped that line and must be upgraded.
- **`fleet monitor` alerts on writers that have data but no usable heartbeat** (#1342, #1381), and
  `--once` exits 1 for them. A writer still on its first backup, newer than `--threshold`, is in a
  grace state.
- **Budget exhaustion probabilities change meaning** (#1367, #1378): they are now the chance of
  running out, not of staying within budget. Any alert threshold set on the old value was reading the
  inverted number.

### Behaviour changes
- **A source that is a symbolic link to a directory is followed** by `upload`, `create upload` and
  `sync` (#1359, #1386), like `find -H`: only the root is resolved; links inside the tree are still
  skipped. The manifest records the resolved directory in `source_path` and the link as given in the
  new optional `source_link`. When a link now points somewhere else than at the previous sync, `sync`
  warns and starts (or attaches to) the dataset of the new target; it never adds one directory's
  files to another's dataset. A link that doesn't resolve to a directory fails, naming its target.
- **`ghostship` follows a symlinked watch path only when the signed config sets
  `follow_root_symlink: true` on it** (#1359, #1387). The first cycle pins the resolved target in the
  agent's baseline; a later cycle whose link resolves elsewhere is refused and the baseline is left
  unchanged. A config version with `allow_scope_expansion: true` clears the pins. Turning the key on
  for an already-watched path counts as scope widening.
- **A file archived as mode 0000 restores as 0000** (#1342, #1379), not 0644. Direct uploads record
  `"mode": 0` for it; manifests without a mode restore as before.
- **A failed upload reports what its cleanup left** (#1359, #1385): it counts only real deletions,
  names each object S3 refused to delete, and says "cleanup incomplete" in its error.
- **Linear-forecast confidence intervals are wider** (#1382, #1384): they are now the standard OLS
  prediction interval, and documented as approximate. The exhaustion date is counted in calendar
  days, so it is no longer a day off across a DST change.
- **A normal upload no longer logs `INFO … created … S3 transporter`** (#1382, #1383); `--verbose`
  still does.

### Fixed
- **A resume from a v0.46-or-earlier state, interrupted during its first PUT, kept the wrong transfer
  mode** and orphaned that object (#1359, #1385). With no recorded mode, the resume now lists the
  upload's objects once and keeps the mode it finds.
- **Recording each direct-upload file scanned the whole manifest** (#1342, #1377): 47 µs per file at
  20,000 files (26.7 s at 100,000). An index keeps it at ~80 ns per file.

### Dependencies
- Go modules in one commit (#1376, superseding #1126–#1135): aws-sdk-go-v2 (s3 1.116.0, kms 1.63.0,
  iam 1.68.0, sts 1.53.0 and internals), `golang.org/x/crypto` 0.59.0, `golang.org/x/net` 0.63.0,
  `modernc.org/sqlite` 1.63.0 with `modernc.org/libc` 1.82.12, substrate 0.130.0, lz4 4.1.34,
  go-diff 1.4.5, grpc-gateway 2.34.0, charmbracelet/x/ansi 0.11.10; the six nested modules tidied.
- dvc-cargoship: `semver` 3.1.3 (CVE-2026-140095) (#1375).
- CI: `actions/setup-go` 7.1.0 (#1109), `astral-sh/setup-uv` 10.4.0 (#1108); Docker
  `golang:1.27.4-alpine` digest (#1089).

## [0.47.1] - 2026-12-01

Identical code to v0.47.0, released so that the current version carries a passing real-AWS
verification report.

### Fixed
- **The real-AWS verification run no longer fails on a test's URL-style assumption** (#1371,
  #1372). v0.47.0's run failed: 52 of 53 suites passed, and the 20-file corpus round-tripped
  byte-identical. `TestUpload_InterruptKeepsResumeState` read the stored chunk's key from the
  request path as if every request were path-style (`/bucket/key`), as the emulator's are. Real S3
  is virtual-hosted (`/key`), so the test looked up the key with a leading `/` and missed it. **No
  product code changed**: on real S3 the interrupted upload kept its chunk, and `--resume` skipped
  it and completed. The failed report stays attached to the v0.47.0 release, and its row in the
  verification table is kept.

## [0.47.0] - 2026-12-01

The fourth milestone of the audit-2 remediation (#968): the docs overhaul (#969), and the defects
that checking every page against the CLI turned up. Many have the recurring shape: a flag, config
key or store that was accepted, then read by nothing. Each fix has a regression test that fails
without it. The archive and manifest formats are unchanged (2.2). New direct uploads add an optional
per-file `mode`, which earlier releases ignore.

### Upgrade notes
- **Upgrade every machine and fleet agent that shares a budget store at the same time** (#1275,
  #1285). Past 10,000 spend records, the oldest are folded into a carried-forward total per project.
  A cargoship older than v0.47.0 drops those totals when it saves the store, so recorded spend and
  volume go down and budgets stop less than they should.
- **Run `cargoship config --validate` on every machine first**, fleet agents and cron hosts
  included (#1349, #1360). A config file that can't be read or parsed now stops every command with
  exit 2. It used to be skipped with a warning, which dropped every key in it,
  `security.require_encryption` included. A missing file still means defaults.
- **Fleet configs:**
  - `ghostship sign-config` refuses a config with a key nothing reads (#1306, #1314). Run
    `ghostship validate-config` on each config, fix or remove the keys it names, then re-sign.
    Configs signed earlier still run, with a warning.
  - An agent refuses a different config at the version it already runs, including an unversioned
    config edited in place (#1337, #1350). Bump `version` to change a config.
  - `fleet lock-status` exits 1 on a CRITICAL finding (#1308, #1320).
- **Scripts that read stdout:** the error line, log lines and flag-deprecation notices go to stderr
  (#894, #1288; #1341, #1358). `upload`, `sync` (#1279, #1295) and `list` (#1300, #1312) gain
  `--json`. Read the upload ID from `--json`, not from the `Manifest uploaded` line.
- **Many command-line mistakes now exit 2, not 1** (#1309, #1326; #1331, #1346; #1348, #1366).
  Treat them as fatal in retry loops.
- **The dvc-cargoship plugin needs CargoShip v0.47.0** (#1240, #1268; #1279, #1295): it reads the
  upload ID from `upload --json`. Upgrade both together.
- **Budgets:**
  - `budget set` is a partial update (#1307, #1321): it changes only the limits you pass.
  - `budget --store` and `cost_control.budget_store_location` are honoured by the budget gates
    (#1330, #1343) and the cost reports (#1347, #1365). A budget kept in a store the gates didn't
    read is now enforced, so an upload that used to go through can be refused.
- **`--auto-tier` needs `--yes` when there is no terminal** (#1242, #1274). `--quiet` no longer
  skips the prompt.
- **Direct uploads made before v0.47.0 restore every file as 0644** (#1241, #1264): they recorded no
  modes. `chmod` the files that need it after a restore, or upload again.
- **Check your data for two data-loss bugs:**
  - **A direct upload of a tree with a top-level directory whose name starts with `..`** (#1335,
    #1345), such as the `..data/` or `..2026_01_01_…/` of a Kubernetes ConfigMap or Secret mount,
    stored each file in it under its file name alone. The file could overwrite another file of that
    name, or be overwritten by it, and the upload still reported success. Every earlier release
    with direct mode has this bug. Run `cargoship verify --deep` on such uploads, and upload again
    any that fails.
  - **`sync` or `ghostship run` of a source that is a symbolic link to a directory backed up
    nothing** (#1336, #1351). It reported "No changes detected", with a healthy heartbeat, on every
    run. Point it at the directory itself and sync again.

### Behaviour changes
- **Output and exit codes:**
  - The error line, log lines (INFO, WARN, ERRO) and flag-deprecation notices go to stderr, not
    stdout (#894, #1288; #1341, #1358). With `--json`, `restore`, `balance --format json` and
    `analyze --format json` print their progress on stderr too, and `restore --json --dry-run`
    prints JSON.
  - More command-line mistakes exit 2, not 1, with a `usage error:` prefix, before any AWS call
    (#1309, #1326; #1331, #1346; #1348, #1366). Among them:
    - `budget set` or `budget status` with no project and no `--global`;
    - `upload --encrypt-manifest` without `--kms-key-id`;
    - a malformed S3 URL, including one with no bucket (`s3://`, `s3:///p`);
    - an invalid `--writer-id`, `--frame-size` or `--shard-strategy`;
    - `upload`'s `--tier-max`, `--tier-strategy` and `--tag` mistakes, and `--auto-tier` with
      `--storage-class`;
    - `ghostship run` and `ghostship scuttle` flag mistakes, and the `cost` subcommands' flag
      mistakes.
  - `cost report` refuses a `--format` other than `compliance`, and an `--agency` other than NSF or
    NIH (#1331, #1346). `--agency DOE` produced an NSF report.
  - `restore`, `download`, `browse`, `shell` and the `dvc` commands read their URL as `info` does
    (#1238, #1259). The bucket-root URL `s3://BUCKET/uploads/ID` works. A URL without `uploads/ID`
    is a usage error; it was read as an upload ID.
  - An upload URL is split at its last `/uploads/`, and a `--bucket`, `--prefix` or `--upload-id`
    that disagrees with the URL exits 2 (#1340, #1353). The flag used to win, so
    `delete s3://b/p/uploads/A --upload-id B` deleted B.
- **Config:**
  - A config file that can't be read or parsed stops every command with exit 2 (#1349, #1360).
  - An environment variable named after a config key, such as `CARGOSHIP_AWS.REGION` or `MAGIKA`,
    no longer overrides the file (#1256, #1292).
  - `--context` applies to one invocation and is never saved (#1315, #1327). `cargoship shell` no
    longer leaves the stored context at `repl`.
  - `magika.batch_size` and `magika.use_mime_type` take effect (#1322, #1352). `magika_mime` is
    recorded only with `use_mime_type: true`.
- **Uploads and sync:**
  - A source with nothing to upload fails (#1239, #1261; #1303, #1305). A tree holding only
    symbolic links, or only FIFOs, sockets and devices, exits 1 and writes no manifest, and a
    `ghostship run` cycle over it fails. Each skipped entry is named on stderr. A `sync` source that
    is a symbolic link to a directory is refused the same way (#1336, #1351).
  - `--direct-upload=false` packs every file into chunks, and `--direct-upload-threshold-mb 0` turns
    automatic direct mode off (#1243, #1267). A negative threshold, or `--direct-upload=false` with
    `--force-direct-upload`, exits 2.
  - The direct-mode choice counts dotfiles, as the upload stores them (#1283, #1284). A tree near a
    threshold can now be packed instead, and a dataset whose next version flips mode becomes a mixed
    chain, which `dataset prune` refuses.
  - New direct uploads record each file's mode, and restore applies it (#1241, #1264). Setuid,
    setgid and sticky are never restored.
  - Ctrl-C or SIGTERM saves `upload`'s resume state, keeps the stored chunks and exits 130 or 143
    (#1244, #1271). The state is first saved after the first chunk, not after 30 seconds.
  - A resumed upload keeps its transfer mode (#1282, #1286). `upload --resume` with a mode flag that
    contradicts the saved upload exits 2.
  - `--auto-tier` without a terminal needs `--yes` (#1242, #1274). `--quiet` and a piped `y` no
    longer get past the prompt, and a run without `--yes` exits 2 and uploads nothing.
  - `--compression-level` defaults to 0, content-aware, on `upload`, `sync` and `migrate` (#1254,
    #1296). An out-of-range value exits 2.
  - `--quiet` drops the pipeline's informational lines on `upload`, `sync`, `create upload` and
    `migrate` (#1254, #1296). The `✅ Manifest uploaded` line still prints.
- **Restore and inspection:**
  - `download --files` matches as `restore --file` does: the recorded path, a unique suffix or a
    unique name (#1250, #1262). An ambiguous path is refused before anything downloads.
  - `restore` needs exactly one mode (#1254, #1296). Two modes, or none, exit 2 before any AWS call.
  - With `XDG_DATA_HOME` set, restore jobs live in `$XDG_DATA_HOME/cargoship/restore-jobs` (#1245,
    #1263). The first restore command moves the jobs saved in the old place.
  - Direct uploads are reported as one object per file, not as chunks and shards, by `verify`,
    `info`, `list`, the upload summary, restore, browse and download (#1310, #1325). `delete` counts
    and deletes only the objects that exist, for every upload, and needs its listing to succeed.
  - `dataset list` FILES and SIZE are the whole dataset, not the newest version's changes (#1254,
    #1296). `dvc status` prints each file's local path.
- **Budgets and cost:**
  - `budget set` changes only the limits you pass, on a project or `--global` (#1307, #1321). On an
    existing budget, `budget set` with no flags prints the limits and changes nothing.
  - The budget gates read the configured store: `CARGOSHIP_BUDGET_STORE`, else the config file's
    `cost_control.budget_store_location`, else the default store (#1330, #1343). `budget --store X`
    says on stderr when the gates read another store. A relative `budget_store_location` exits 2.
  - `budget --store` with a local path reads and writes that file (#1317, #1324). A `gs://`,
    `S3://` or `file://` store, or `s3://` with no bucket, exits 2.
  - The `cost` reports, the dashboard's cost views and `fleet monitor` read the store the gates use
    (#1347, #1365). With an S3 store they need S3 access.
  - `budget status` reports the cumulative totals it enforces, with no monthly period (#1247,
    #1265). The burn rate and the 30-day projection come from that history.
  - Totals carry trimmed records forward (#1275, #1285). `cost project` breakdowns show a
    `(carried forward)` line, and the `--json` of forecasts, burn rates, `cost report` and DVC stage
    summaries gains `partial_history` (#1291, #1293).
  - `create upload` and `migrate` are budget-gated and recorded (#1249, #1270). `migrate` checks
    after its download and extraction, so a refused migration has read the source but writes
    nothing.
  - An upload without `--project` counts toward the global budget when a store exists (#1211,
    #1220). `budget status --global` shows the volume ceiling.
  - Estimates, the budget gate and recorded spend count more of what S3 bills, so they go up; see
    "Fixed: budgets and cost" below. A budget can be reached sooner.
  - `cost report` with no `--period` reports the current month (#1297, #1301).
- **Fleet:**
  - `ghostship sign-config` refuses a config with an unknown key, and `validate-config --strict`
    fails on one (#1306, #1314). `ghostship run` warns, or refuses with the new `--strict`.
  - An agent refuses a different config at the version it has adopted (#1337, #1350). A saved
    config that can no longer run, or a damaged saved-config file, still guards: the pulled config
    is refused instead of adopted.
  - `ghostship validate-config --baseline` exits 1 for what an agent would refuse: a rollback, a
    different config at the same version, or an unbound signature after a bound one (#1354, #1357).
    `sign-config` warns about an unversioned config.
  - `fleet lock-status` exits 1 on a CRITICAL finding (#1308, #1320).
  - A fleet writer with a KMS key stores its heartbeat SSE-KMS under it (#1212, #1219). Readers need
    `kms:Decrypt`, and a heartbeat that can't be read makes `fleet status` and `fleet monitor` exit
    1 instead of skipping the writer.
  - `balance --execute` refuses an upload copied to another bucket (#1209, #1218).

### Added
- **`upload --json` and `sync --json`** (#1279, #1295). One result object on stdout when the run
  ends: the upload ID, bucket, prefix, manifest key, counts, mode, storage class and skipped
  entries. `sync` adds the dataset ID and version. A failure prints `{"error", "exit_code"}`.
- **`list --json`** (#1300, #1312), with `direct` and `stored_bytes` (#1310, #1325).
- **`ghostship run --strict`** refuses a config with unknown keys (#1306, #1314).
- **`fleet lock-status --fail-on critical|unknown|warn`** (#1308, #1320), default `critical`.
- **`verify` prints a `Checksums:` line** saying what the manifest records (#1329, #1333).
- **`cost pricing --json` gains `price_sources`** (#1300, #1312).
- **`estimate --show-comparison` shows the upload mode** (#1310, #1325). With `--format json` it
  adds `upload_mode` and, for a direct tree, `packed_upload_cost`.
- **`context show` adds a `Stored:` line** when `--context` overrides it (#1315, #1327).
- **CloudWatch publishes `BudgetProjectedPercent` and `VolumeProjectedPercent`** (#1248, #1266). A
  webhook's projection alert gains `projected_spend` or `projected_volume_gb`.
- **`dvc status --json` adds `local_path`** beside the recorded `path` (#1254, #1296).

### Fixed: data loss and orphaned objects
- **A direct upload could store two files on one key** (#1335, #1345), overwriting one of them. A
  file whose key another file of the upload holds is now refused before its PUT. `migrate` also
  extracts a Kubernetes mount's `x.txt -> ..data/x.txt` links, which it refused.
- **`sync` and fleet agents stored nothing from a symlinked root** (#1336, #1351).
- **`balance --execute` on a copy in another bucket overwrote the original's manifest** (#1209,
  #1218), while it moved the copy's chunks.
- **A failed direct upload left its files in S3** (#1338, #1356), unreferenced and billed, with no
  manifest for `delete` to find. It now deletes them and its partial manifest, as a failed chunked
  upload does.
- **A resumed upload could switch between direct and chunked** (#1282, #1286; #1338, #1356). The
  objects stored in the first mode were then referenced by nothing: billed, and never restored. A
  resume of a state saved by v0.46.0 or earlier, which records no mode, keeps the mode of the
  objects already stored.
- **A resumed direct upload re-sent every file** (#1318, #1328): a direct upload saved no partial
  manifest. It now saves one after its first file, periodically and on an interrupt.
- **An interrupted upload saved nothing** (#1244, #1271), and a cancelled run whose scan had
  finished went on to try to write a final manifest listing files whose chunks were never sent.
- **`upload` hung before it started on a source holding a FIFO** (#1283, #1284), in the automatic
  shard calculation.

### Fixed: budgets and cost
- **Raising one limit with `budget set` removed the others** (#1307, #1321), so raising a cost
  budget turned volume enforcement off, and the description was dropped. Two overlapping partial
  updates of one budget lost one of them (#1339, #1361).
- **Budgets set with `budget --store`, or in `cost_control.budget_store_location`, were never
  enforced** (#1330, #1343), unless `CARGOSHIP_BUDGET_STORE` named the same store. A local-path
  `--store` was ignored in favour of the default file (#1317, #1324), and the cost reports read only
  the local file (#1347, #1365).
- **Trimming the ledger at 10,000 records lowered every total** (#1275, #1285), so a project at 95%
  of its budget could fall below it and keep uploading.
- **`budget status` divided all-time spend by this month's days** (#1247, #1265), so a project with
  older spend read `WILL EXCEED`.
- **`create upload` and `migrate` bypassed budgets and recorded nothing** (#1249, #1270), and an
  upload without `--project` never counted toward the global ceiling (#1211, #1220).
- **Estimates, the budget gate and recorded spend were too low:**
  - `--real-time-pricing` took the Price List's per-request price for a per-1,000 price, 1,000× low
    (#1252, #1258).
  - DEEP_ARCHIVE PUTs were priced at the Standard rate on the live path, 10× low (#1253, #1260).
  - The Glacier Instant Retrieval request tier was read as GLACIER (#1208, #1224).
  - `--real-time-pricing` took storage prices by a shared attribute, at a random tier, from the
    first page only (#1277, #1289).
  - The Intelligent-Tiering monitoring fee was dropped, ONEZONE_IA and GLACIER_IR had no 128 KB
    minimum, and GET had one price for every class (#1276, #1287).
  - The gate and recorded spend ignored minimum object sizes and the monitoring fee, and LIST had
    one flat price (#1291, #1293).
  - Every upload was modelled as one object per 100 MB, so many small files in direct mode were
    priced far below what S3 bills (#1294, #1311).
- **CloudWatch projection alerts failed** on every check (#1248, #1266).
- **`cost report` with no `--period` failed** with `unsupported period: all` (#1297, #1301). A
  `--store` value no longer leaks into later store loads in the same process.
- **`cost pricing` reported `aws_pricing_api`** after every lookup had fallen back to the table
  (#1300, #1312).
- **`cost estimate --storage-class GLACIER_IR` was refused** (#1348, #1366).
- **`cost burnrate`, `cost forecast --model linear` and `cost exhaustion` failed with `--json`** on a
  short history (`json: unsupported value: NaN`) (#1364, #1368). One or two days now give a zero
  trend, `insufficient_data` and `null` confidence intervals.

### Fixed: verify, restore and output
- **Plain `verify` warned falsely on every chunked upload** (#1329, #1333): "No chunk checksums
  present" for framed chunks, and one "Shard N has no chunks" per empty shard.
- **`verify --deep` marked a framed chunk with no frame checksums OK** (#1334, #1344). It is now
  STRUCTURE ONLY; PASS/FAIL and the exit code are unchanged.
- **Direct uploads were described as chunks** (#1310, #1325): `verify` gave false warnings, `info`
  showed "0 B compressed", and `delete` counted objects that didn't exist.
- **An upload under a prefix with an `uploads` segment resolved every object key wrong** (#1340,
  #1353), so restore and `verify --deep` failed and `delete` called the upload relocated. `balance`
  now accepts the bucket-root URL.
- **`download --files` never matched a relative path** (#1250, #1262), including its own help's
  example.
- **`cargoship help` and shell completion hid most commands** (#1298, #1302): the default context
  listed 9 of 33.
- **`benchmark` showed impossible speeds, and its `--format json` wasn't valid JSON** (#1246,
  #1273).
- **`upload`'s summary named `manifest.json.gz` under `--encrypt-manifest`** (#1300, #1312), an
  object that doesn't exist.
- **`info`, `delete` and `resume` printed "ago ago"** (#1254, #1296).

### Fixed: DVC and fleet
- **The dvc-cargoship remote drove CLI forms the binary refuses** (#1240, #1268): listing was always
  empty, pulls failed, and a batched push recorded no files.
- **DVC 3 reported CRLF text files as modified** (#1189, #1229): generated `.dvc` files now record
  `hash: md5`.
- **A fleet whose heartbeats a reader couldn't decrypt looked empty** (#1212, #1219).
- **The shipped ghostship example configs carried keys nothing reads, and one didn't parse**
  (#1323). They now validate and sign.

### Fixed: other
- **A data race in the upload pacer's bandwidth prober** (#1299, #1304). Pacing is unchanged.
- **`profile collect --output-dir` and `profile list --dir` shared one variable** (#1318, #1328).

### Changed
- **`dvc export --cache-dir` and `upload --dvc-cache-dir` are deprecated** (#1188, #1232). They
  never had an effect.
- **Help text matches the CLI** (#1254, #1296): the compression bands (1–2, 3–5, 6–8, 9–22);
  `restore --tier`'s Deep Archive timings; the `--prometheus-addr` example (`localhost:9090`);
  `--optimization`; `scuttle`'s scope; the `fleet` commands' `S3_URL`; and real upload IDs in
  examples. "CargoHold" is retired.
- **`dataset prune`'s mixed-chain refusal gives the real causes** (#1251, #1280).
- **`verify`'s missing-target errors match `info`, `list` and `delete`** (#1210, #1226).
- **`analyze` says "migrating to CargoShip"**, not "re-gration" (#1300, #1312; #1254, #1296).

### Removed
- **`CARGOSHIP_COMPRESSION_HISTORY`** (#1256, #1292). No command used it.
- **`CARGOSHIP_REPL_MODE`** from the docs (#1315, #1327). Nothing read it.
- **`man` and `mddocs` from help and completion** (#1298, #1302).
- **`upload`'s "Expected S3 capacity" line** (#1254, #1296).
- **The scheduled 365-day cost-record purge** (#1278, #1290). Nothing called it, and it would have
  lowered cumulative totals.

### Security
- **A config file with a syntax error turned `security.require_encryption` off** (#1349, #1360).
  The file was skipped with a warning, and an upload stored its data without a KMS key. The command
  now refuses to run.
- **A misspelled fleet-config key was dropped silently** (#1306, #1314). With `exclude_pattern`
  for `exclude_patterns`, a signed config backed up the `.ssh` it meant to exclude.
- **A fleet agent whose saved config could no longer run adopted any pulled config** (#1337,
  #1350): a replayed older version, an unbound signature or a wider scope. A damaged saved-config
  file was ignored the same way.
- **Fleet heartbeats ignored the fleet's KMS key** (#1212, #1219).
- **`ghostship iam-policy` overstated what its policy prevents** (#1254, #1296). A writer can't
  delete, but it can overwrite its own objects. Only S3 Versioning or Object Lock keeps the old
  bytes, which `fleet lock-status` checks.

### Documentation
- **Every docs page was checked against v0.46 behaviour and corrected** (#969): getting started
  (#1222), the intro pages and a new "What is and isn't backed up" page (#1223), the core workflow
  guides (#1227), the config and cost guides (#1230), the feature and DVC guides (#1235), the
  tutorials (#1236), the reference pages (#1221), the archive and manifest spec (#1225), fleet
  (#1107, #1228), security and contributing (#1237), and the maturity, integrity and verification
  claims (#1233).
- **A new "Upgrading and behaviour changes" page** lists every user-visible change per release from
  v0.40 (#1233, #1257, #1313).
- **The technical-writer re-review's P1 and P2 items** (#969, #1316, #1319).
- **The v0.46.0 verification-report row** (#1217).

### Testing
- **Tests write no git identity**, and `testenv.Isolate()` clears `GIT_DIR` and its relatives
  (#1255, #1272).
- **An integration race lane** in CI (#1299, #1304).
- **dvc-cargoship is tested against the real binary** (#1240, #1268).
- **A manifest 2.2 fixture**, and `FileEntry.Path`'s comment says the path is absolute (#1256,
  #1281).
- **The failover timeout test is driven from a channel**, not wall time (#1332, #1355).
- **The integration build compiles again** after two PRs each added a `dataKeys` helper (#1362,
  #1363).

### Internal
- **The pre-commit hook runs the suite once** and reports a timeout (`CARGOSHIP_HOOK_TEST_TIMEOUT`)
  instead of exiting silently (#1215, #1216).
- **`check-nested-modules.sh` loads every package** (#1203, #1231), so a missing transitive `go.sum`
  entry fails it.
- **`verify` resolves its URL with `resolveUploadTarget`** (#1210, #1226).
- **Hygiene:** dead cost calculators and a test's deprecated `math/rand.Read` are gone (#1278,
  #1290). The `--tag`-without-`--project` comment gives the current reason (#1191, #1234).
- **Library API:**
  - `fleet.WriteStatus` takes a KMS key ID (#1212, #1219).
  - The cost methods take an object count (#1294, #1311).
  - `manifest.DVCGenerateOptions` loses `CacheDir` (#1188, #1232).
  - Unused exported cost constants are removed (#1276, #1287).

## [0.46.0] - 2026-12-01

The third milestone of the audit-2 remediation (#968): documented features that silently did
nothing now work. Each fix has a regression test that fails without it.

### Behaviour changes
- **Region resolution** (#986). `--region` defaults to empty on every command. The region comes from
  the first of these that is set:
  1. `--region`;
  2. `AWS_REGION`, `AWS_DEFAULT_REGION` or the profile's region;
  3. the config file's `aws.region`;
  4. the bucket's own region;
  5. us-east-1.

  A wrong configured region is followed to the bucket's region with a note, instead of failing. The
  old per-command defaults (us-west-2 for some commands, us-east-1 for others) are gone.
- **The config file is read** (#989).
  - `aws.region`, `aws.profile`, `storage.default_storage_class` and `storage.kms_key_id` are
    honoured for upload and sync.
  - `security.require_encryption` refuses an unencrypted upload or sync.
  - Keys nothing reads are listed once per run on stderr and by `config --validate`.
  - `setup` asks only for what is read, and `config --generate` writes every read key commented out.
- **`sync` and `ghostship run` can encrypt under a KMS key** (#990). `--kms-key-id` and
  `--encrypt-manifest` are available on both commands and in the signed fleet config (`kms_key_id`,
  `encrypt_manifest`). Dropping encryption from an encrypted dataset needs `--force`. **Fleet
  writers provisioned earlier need their IAM policy regenerated** to use a key.
- **Fleet config signatures are bound to the writer and control prefix** (#1027). The agent keeps
  its last-good config across restarts, and refuses a rolled-back version or an unapproved scope
  widening on every run, including `--once`. `ghostship sign-config` now needs `--config-url`.
  Configs in the old signature format are accepted, with a warning, until the writer adopts a bound
  one, so **upgrade agents before re-signing**.
- **Writer IDs are allow-listed** (`[A-Za-z0-9._-]`) (#1028). `.`, `*` and `?` are refused.
- **Budgets cover `sync`, `resume` and every ghostship cycle** (#991). `sync` gains `--project` and
  `--ignore-budget`. Global budget alerts are sent (#1079).
- **New uploads record each file's MD5** (#987), so `restore --hash`, `dvc export`,
  `--generate-dvc-files` and `dvc status` (modified, unchanged, missing) work. `upload
  --incremental` reads each same-size file once to hash it, to catch edits that keep the mtime.
- **`list` and `delete` accept the `s3://…/uploads/<id>` URL** that upload prints (#994).
- **`estimate` prices the headline in `--storage-class`** (#995) and models GLACIER_IR. An unknown
  class exits 2.
- **`lifecycle --export` writes the bucket's real rules, and `--import` merges them back** (#996).
- **`--tier bulk` and `--tier expedited` are honoured** (#998). These lowercase spellings were sent
  and priced as Standard. `--tier expedited` on DEEP_ARCHIVE is refused, and `--older-than` takes
  days (`7d`).
- **Exit codes report failure as failure:**
  - `delete` and `scuttle` with failed keys (#1029);
  - `fleet monitor --once` with stale writers, and `migrate` with a refused delete (#1045);
  - `config --edit` with an invalid config (#1045).
- **`ghostship iam-policy` scopes data like `init`** (#997). `ghostship run --shard-count` must be
  1–100 (#1170).

### Fixed
- **Config writes:** `setup` and `config --edit` write the config file in use, through symlinks,
  instead of always `~/.cargoship.yaml` (#982).
- **DVC:**
  - `--dvc-auto` annotates stages again (#1085).
  - `dvc status` compares by source-relative path (#984).
  - dvc-cargoship passes `--tag` only with a project (#1172).
- **Restore:** a file without its own checksum in a framed chunk is verified by its frame checksums
  (#1167).
- **Fleet and lifecycle:**
  - `fleet lock-status` checks an AbortIncompleteMultipartUpload rule's scope.
  - The ghostship init README no longer replaces a bucket's lifecycle rules.
  - Scuttle removes an orphan mint policy (#1029).
- **`balance` and `download`:**
  - `balance` removes the legacy `p//uploads` manifest once the rebalanced one is stored (#1171).
  - `download --workers` sets the restore pool size (#1173).

### Internal
- **Shared helpers:** one bounded-body helper and one member-size rule are shared by restore and
  verify (#1163).

## [0.45.0] - 2026-11-30

The second milestone of the audit-2 remediation (#968): verify and restore you can trust, and
restore that scales. Each fix has a regression test that fails without it.

### Behaviour changes
- **`verify` says what it checks** (#1153). Plain `verify` checks only the manifest. `--deep` reads
  and re-hashes the data. A missing bucket, a missing upload ID or a bad S3 URL now exits 2.
- **`verify --deep` reports more accurately** (#1033, #1040, #980, #1046):
  - A healthy sync chain no longer reports CORRUPTED.
  - A member whose size disagrees with the manifest is CORRUPTED, with both sizes shown.
  - Names like `x.part1.rar` verify as themselves.
  - An unrestored Glacier object is ARCHIVED (counted separately), not MISSING.
  - Chain completeness is a real check.
- **Restore resolves a case- or normalization-only rename across versions newest-wins** (#1043). It
  reports the older name as superseded (`superseded` in `--json`). `--as-of YYYY-MM-DD` is a local
  day, through its last instant.
- **Restore refuses NFC/NFD name collisions** on macOS's normalization-insensitive filesystems
  (#981).
- **A plaintext manifest that claims to be encrypted is refused** (#1039). `verify` and `info` say
  which form they read.
- **An over-limit manifest fails the upload** (#1035) instead of leaving an archive readers reject.
- **`upload --incremental` refuses a `--prev-manifest` the destination doesn't hold** (exit 2)
  (#1087).
- **Flags that did nothing are wired, refused or deprecated** (#1044):
  - `--direct-upload=false` works.
  - `--shard-count` is validated: sync 1–100, upload 0–32.
  - `--tracing` produces spans.
  - `--transporter staging|adaptive` and `--disable-staging` are deprecated (they behave as
    `basic`); the default transporter is `basic`.
  - `--tag` without `--project` warns.
  - `create --destination` moved to `create keys`.
- **`--auto-tier` picks each direct-mode object's class** (#1014), so small uploads can now land in
  GLACIER or DEEP_ARCHIVE too.
- **`create upload dirA dirB` makes one upload per directory** (#1017).
- **`create upload` and `migrate` record per-file checksums and frames** (#1038); `migrate
  --compression-level` is honoured.
- **Archives made on Windows use `/` names** (#1047), and restore on Unix rebuilds a Windows
  archive's tree instead of flat files. Files too large for S3's part or object limits are refused
  or re-planned before any bytes are sent.

### Fixed: restore and verify
- **Restore and `verify --deep` stream chunks** instead of holding them in memory (#1034). A 96 MiB
  file needed about 335 MiB to restore and now needs about 5 MiB; deep verify of a 64 MiB member
  went from 159 MiB to 1 MiB.
- **Small-file restore fetches each frame once** for all the files it holds (#1036), instead of once
  per file (it was 834× amplification).
- **Pre-v0.24 plain `.tar` chunks of many small files restore** (#976).
- **The whole-chunk checksum is verified** for files that have no checksum of their own (#978).
- **`download --verbose` works,** and the shell reports failures and reaches every file of an upload
  (#983).
- **The restore dry run counts a prefixed or direct archive's data**, and a partial restore is no
  longer reported complete (#1119).
- **`balance` reads and cleans up chunks a pre-#1012 slashed-prefix sync stored at `p//uploads/`**
  (#1121).

### Fixed: security
- **Git remote URLs lose any embedded credentials** before they're stored, and `config --show`
  redacts `secret_access_key` and `session_token` (#1042).
- **`verify --deep` bounds the superseded-member hash copy** by its declared size (#1168).

### Fixed: other
- **Leading-slash prefixes (`s3://b//p`) are normalized at every S3 URL parser** (#1118).
- **`IncludeOnlyFiles` lookups are a set**, so the first sync of a large tree is linear (#1013).
- **Upload, sync, resume, create and migrate build their pipeline config from one constructor**
  (#1038).

### Testing
- **The e2e harness removes its built binary** (#1162).
- **A budget-store lock test no longer flakes** under load (#1169).

## [0.44.1] - 2026-11-30

Identical code to v0.44.0, released so that the current version carries a passing real-AWS
verification report.

### Fixed
- **The real-AWS verification run no longer fails on emulator-only tests** (#1136, #1125). v0.44.0's
  run failed: 52 of 53 suites passed and the 20-file corpus round-tripped byte-identical. The
  failing suite held four chunk-tag tests that read object tags, which the CI role is not granted.
  Those tests now skip against real AWS. **No product code changed**: chunk tagging is opt-in
  (`--tag-chunks`) and a default upload needs no tagging permission. The failed report stays
  attached to the v0.44.0 release, and its row in the verification table is kept.

## [0.44.0] - 2026-11-30

The first milestone of the second deep correctness audit (#968). It fixes every critical and
data-loss finding, the money-spending bugs, and the high-severity security findings. Each fix has a
regression test that fails without it.

Two key layouts change for new uploads; this release reads both the old and the new form:
- direct-upload objects move into a `files/` sub-namespace (#1020), which earlier releases still
  read through the key the manifest records;
- a bucket-root upload's manifest moves from `/uploads/` to `uploads/` (#1012), which earlier
  releases do not find.

### Upgrade notes
- **Chunks uploaded before this release with `--storage-class` may be stored as STANDARD** (#1000):
  the default transporter dropped the class. Re-class the chunk objects in place, leaving the
  manifests in STANDARD:
  `aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive --exclude '*' --include '*.tar.zst' --include '*.tar' --storage-class DEEP_ARCHIVE --metadata-directive COPY`
  (add `--sse aws:kms --sse-kms-key-id KEY` for KMS uploads). Check first with
  `aws s3api head-object` (`StorageClass`).
- **Archives synced to a trailing-slash prefix (`s3://bucket/prefix/`) restore only with this
  release or later** (#1105): their chunks were stored at `prefix//uploads/…`.
- **Lifecycle templates tier only tagged chunks.** Upload with `--tag-chunks` (needs
  `s3:PutObjectTagging`), and run `cargoship lifecycle tag-existing s3://bucket/prefix` once for data
  uploaded earlier (#1077).

### Behaviour changes
- **`delete --force` no longer bypasses safety guards** (#1026). `--yes`/`-y` skips the prompt.
  `--allow-dependents` and `--allow-unreadable` override the dependents and unreadable-manifest
  guards explicitly. `--force` is a deprecated alias for `--yes`. A failed listing is always fatal.
- **`delete` refuses a copied or moved upload** unless `--allow-relocated` is given (#1023). Prune
  and `balance --execute` refuse relocated data.
- **`sync` fails on an unreadable previous manifest** (#992) instead of silently re-uploading
  everything. Use `--force` for a deliberate full sync. Fleet agents fail the cycle (heartbeat not
  OK) when the chain is broken, and use the manifest cache only when S3 denies access (#1024).
- **`restore`/`browse` exit 75 (EX_TEMPFAIL) while chunks are still in Glacier** (#979). `--json`
  prints a `pending` status.
- **Restored files keep their archived permissions** (#974). `--overwrite` no longer turns a 0600
  file into 0644.
- **File names that aren't valid UTF-8 are refused** (#1003). They are named on stderr and the run
  fails. Lossless storage is tracked in #1049.
- **No hidden $1000/month budget** (#988). With no budget configured, uploads are never refused, and
  a 0 limit means unlimited (#1030). A budget store that exists but can't be read stops `upload` and
  `ghostship run` (#1078). Use `--ignore-budget` to override.
- **Lifecycle templates never archive manifests** (#993), and they apply to your `--prefix`. They
  tier only objects tagged `cargoship-object=chunk`. **Tagging is opt-in:** upload with
  `--tag-chunks` (or `tag_chunks: true` in a fleet config, which needs `s3:PutObjectTagging`), and
  run `cargoship lifecycle tag-existing` once for data uploaded before this release (#1077).
- **`--encrypt-manifest` never uses direct upload** (#1037): small encrypted uploads are chunked, so
  object keys don't reveal file names. Combining it with `--direct-upload` is a usage error.
- **Manifest objects are stored with SSE-KMS under `--kms-key-id`** (#1016). Reading them needs
  `kms:Decrypt` on that key.
- **`upload --incremental` requires `--prev-manifest`** (#1002), and with no changes it uploads
  nothing.
- **`s3://b/p/` and `s3://b/p` are the same location** (#1012).

### Fixed: data loss and unrestorable archives
- **A scanner error wrote the final manifest; cleanup then deleted its chunks** (#999). A later sync
  then treated those files as backed up.
- **The scanner could lose a walk error** (exit 0 with files missing), or panic (#1005, #1006). It
  now tolerates what the delta scan tolerates: excluded unreadable dirs, files deleted mid-walk
  (#1007).
- **A failed resume deleted the partial manifest** recording earlier runs' chunks (#1009).
  `cargoship resume` now rebuilds every upload setting, including per-file checksums and exclude
  patterns (#1011).
- **Direct upload:** a source file named `manifest.json.gz` was overwritten by the manifest (#1020).
  The recorded checksum could disagree with the stored bytes (#1015).
- **Restore:**
  - `--enable-dedup` duplicates from chunked uploads failed to restore (#970).
  - Chains rooted in v0.16–v0.23 failed after a newer version was added (#971); prune compaction now
    records real chunk sizes for them.
  - Chains mixing chunked and direct uploads failed (#1106).
  - Archives synced to a trailing-slash prefix were never restorable (#1105).
- **Prune and delete:**
  - Prune lost a forked dataset's HEAD (#1019).
  - Prune deleted a kept file named `manifest.json` (#1021).
  - An aborted prune plus a `delete` stranded later versions (#1022).
  - Delete destroyed the original when deleting a relocated copy (#1023).
  - Delete didn't re-check dependents after the prompt (#1025).
  - Delete and prune left a slashed-prefix upload's `p//uploads` chunks behind (#1117).
- **Bucket-root and trailing-slash prefixes made manifests invisible** (#1012). Every sync was then
  a full re-upload, and the delete guard failed open.
- **Windows:**
  - The sync delta mixed `\` and `/` paths, causing full re-uploads, and `--track-deletes` dropped
    subdirectory files (#1004).
  - NTFS 100 ns timestamps read as changes.
- **A deletion-only `--track-deletes` cycle recorded nothing** (#1018).

### Fixed: cost
- **`--storage-class` was ignored on the default transporter path:** chunks were stored and billed
  as STANDARD (#1000). See the release notes for a recipe to re-class existing objects.
  `--auto-tier` now applies its tiers on the chunked paths (#1014, partial).
- **`restore --dry-run` and `--max-restore-cost` still requested Glacier retrievals** (#973).

### Fixed: security
- **Under `--encrypt-manifest`:**
  - `--dvc-auto` wrote a plaintext manifest beside the encrypted one (#1001).
  - Direct upload exposed file names in object keys and metadata (#1037).
- **Partial and final manifest objects** weren't SSE-KMS under `--kms-key-id` (#1016). Neither was
  prune's backup copy (#1086).
- **Alert errors printed webhook and Slack URLs** (#1041). A failed alert also started the 24-hour
  cooldown.
- **The archiver's parallel path bypassed source containment** and hung on FIFOs (#1010).

### Fixed: other
- **Budget store:**
  - Concurrent saves lost each other's budgets and spend (#1031).
  - An unparseable store was silently wiped.
  - Windows sharing errors broke saves.
- **Others:**
  - `browse` restored twice, from the wrong bucket (#972).
  - `download`, `shell` and `dvc` read only a version's delta (#975).
  - `verify --deep` and restore of a copied archive read the original (#1032).
  - Tar member sizes are now checked before allocation (#985).
  - Long file names (over ~219 bytes) failed to restore (#977).
  - The partial-manifest save raced the uploaders (#1008).

### Testing
- **Tests no longer touch your real home directory or AWS profile** (#1048): `internal/testenv`
  isolates every test binary, and a CI guard enforces it.
- **Magika tests skip under `-short`.**

## [0.43.1] - 2026-11-26

Identical code to v0.43.0, released so that the current version carries a passing real-AWS
verification report.

### Fixed
- **The real-AWS verification run no longer fails on emulator-only tests** (#965, #964). v0.43.0's
  run failed: 50 of 52 suites passed and the 20-file corpus round-tripped byte-identical. The two
  failing suites held four KMS tests that create KMS keys and use a placeholder key ARN, which only
  the local emulator accepts. Those tests now skip against real AWS. **No product code changed.**
  The failed report stays attached to the v0.43.0 release, and its row in the verification table
  is kept.

## [0.43.0] - 2026-11-26

Finishes the data-loss audit (#900): every remaining finding, #911–#921, is fixed, plus a
security bug found along the way. `--kms-key-id` was applied only by the optional transporter, so
direct uploads, `--transporter none` and resumed uploads stored data without SSE-KMS under the
customer's key (#946). Each fix has a regression test that fails without it. **The archive and
manifest formats are unchanged.** The partial manifest of an `--encrypt-manifest` upload is now
encrypted too.

**Behaviour change:** restore, `download`, `browse`, `restore jobs download` and shell `get` no
longer replace existing local files. If a destination file exists the restore is refused before
anything is written; pass `--overwrite` or `--skip-existing`. Also refused now, where they used to
lose data:
- `delete` and `dataset prune` when a manifest can't be read;
- resuming an encrypted upload without its KMS settings;
- `ghostship scuttle --purge-data` without a fleet base;
- `migrate --delete-original` unless the new upload holds the whole archive.

### Security
- **A resumed `--encrypt-manifest` upload stays encrypted** (#913).
  - **Plaintext partial manifests:** the partial manifest an upload saves for resume was always
    written in plaintext, so an interrupted encrypted upload left its full file list readable in
    S3. It is now encrypted (`manifest.partial.encrypted.json.gz`), and a plaintext one left by an
    earlier version is deleted when the upload completes.
  - **Plaintext final manifest after resume:** resuming dropped the upload's encryption settings, so
    the final manifest was written in plaintext while the success message named the encrypted file.
    `resume` and `upload --resume` now carry the saved KMS key and `--encrypt-manifest` through.
    Resuming an encrypted upload without its KMS settings is refused.
  - **Silent plaintext fallback:** an upload that asks for manifest encryption but has no KMS key or
    client now fails instead of falling back to a plaintext manifest.
  - **Detached from its dataset:** resume also kept the upload's dataset chain (previous version,
    dataset ID, ordinal), deletions and writer ID, which it had dropped. That could detach a resumed
    version from its dataset.
  - **Display crash:** `resume` no longer crashes displaying a KMS key shorter than 20 characters
    (an alias).
- **`--kms-key-id` now encrypts every data object, not just those written by the transporter**
  (#946). Only the optional transporter applied the key. Direct uploads (the default for up to 1000
  files), uploads with `--transporter none`, and every resumed upload stored their data with the
  bucket's default encryption instead of SSE-KMS under the customer's key, while the manifest
  recorded the data as KMS-encrypted. That data was outside the key's policy, auditing and
  revocation. All data writes now use the key, and direct uploads also honour `--storage-class`,
  which they ignored. **Objects already uploaded keep the encryption they were stored with**: to
  re-encrypt them, copy them in place with SSE-KMS, or upload again.

### Changed
- **Restore no longer replaces existing local files unless you ask it to** (#915). This changes the
  default behaviour.
  - **Before:** `restore`, `download`, `browse`, `restore jobs download` and shell `get` overwrote
    existing files with no prompt or flag, so restoring into a working copy silently replaced newer
    local edits with the backed-up version.
  - **Now:** if any destination file already exists, the restore is refused before anything is
    written, and the conflicts are listed.
  - **New flags:** `--overwrite` replaces existing files (atomically), and `--skip-existing` keeps
    them and restores the rest. In `cargoship shell`, `get -f` overwrites. `restore --json` reports
    `skipped`.
  - **Restore jobs:** a job refused this way stays ready to retry with a flag.

### Fixed
- **`sync` backs up a file replaced by an older copy of the same size** (#918). A file counted as
  changed only if its size changed or its modification time was newer. A same-size copy with an
  older time (`cp -p`, `rsync -t` of an earlier version, a snapshot restore) looked unchanged, so
  its current content was never uploaded. Any time difference now counts. A time that is just the
  recorded one rounded down to a coarser filesystem's precision (1µs, 1s, FAT's 2s) still matches,
  so restoring onto such a filesystem doesn't make every file look changed.
- **`restore jobs download` writes where the restore was asked to** (#917). The saved job kept the
  output directory as typed, so `./out` was later resolved against whatever directory `jobs
  download` ran in, writing into (and overwriting files in) the wrong project. The job also dropped
  `--flatten` and `--no-verify`, ignored a `--dataset-id` version, and loaded only the version's
  own manifest rather than its full chain. Jobs now store an absolute directory, the resolved
  upload and the restore options, and downloads resolve the chain like `restore` does. A job saved
  earlier with a relative directory is refused, with a new `--output` flag to say where it should
  go. A restore that can't save its job now says so instead of failing silently.
- **`dvc export` and `--generate-dvc-files` write only inside their output directory and keep
  existing `.dvc` files** (#916).
  - **The bug:** each manifest path was joined onto the output directory as recorded. An entry
    with `..` could overwrite a `.dvc` file elsewhere, such as a git-tracked one with a `remote:`
    field. Because uploads record absolute paths, `--generate-dvc-files` built a nested
    `<source>/Users/...` tree inside the user's data, which the next sync then uploaded.
  - **Now:** the `.dvc` path is taken relative to the upload's source directory, and every write
    stays inside the output directory. Entries that would leave it are refused. An existing `.dvc`
    file is kept and reported, unless `dvc export --force`.
- **A chunk's upload pipe is reused only after its archiver has finished with it** (#914).
  - **The bug:** the multi-prefix uploader returned a job's pipe to the pool as soon as it had read
    it, while the archiver goroutine could still be closing it. Returning a pipe to the pool also
    reset the old writer's closed flag. A stale writer from one chunk could then write into, or
    close, the next chunk's reused pipe, which meant a panic or a silently truncated chunk whose
    checksum still matched.
  - **Now:** the pipe goes back only after the archiver goroutine has exited, and the old reader
    and writer stay closed.
- **`lifecycle` and `scuttle --prefix` no longer touch other people's data on a shared bucket**
  (#920, parts 2 and 3).
  - **`lifecycle`:** applying a template replaced the bucket's whole lifecycle configuration,
    deleting every other team's rules. `--remove` deleted all of them. Templates now merge:
    CargoShip's own rules (ID prefix `cargoship-`) and any rule with the same ID are replaced, and
    everything else is kept. `--remove` removes only CargoShip's rules. If the current rules can't
    be read, nothing is written.
  - **`scuttle --prefix backup`:** this also matched `backup-2024/...`. A prefix now matches whole
    path segments only (`backup/...`).
- **`ghostship scuttle --purge-data` can't delete another fleet's backups** (#920, part 1).
  - **The bug:** the purge deleted `writers/<id>/` at the bucket root. Every fleet in the bucket
    with a writer of that name shares that path, so purging one fleet's writer could delete
    another's backups.
  - **Now:** the purge needs the fleet base (`s3://BUCKET/BASE`) and deletes only
    `<BASE>/writers/<id>/` and `<BASE>/fleet/<id>/`. Data an agent wrote from a signed config,
    which still lands at the bucket root (#958), is reported with the command to delete it,
    instead of being deleted.
- **Low-severity data-safety hardening from the audit** (#921):
  - **Manifest version:** a manifest with a newer major format version (3.x) is refused with
    "upgrade cargoship" instead of being misread.
  - **Ambiguous restore targets:** `restore --file a/b.txt` that matches more than one file
    (`x/a/b.txt`, `y/a/b.txt`) fails and names the candidates, instead of restoring the first.
  - **Signing keys:** `ghostship config-keygen` checks both key files before writing either, so it
    can't leave a mismatched pair.
  - **Upload IDs:** an upload ID that would leave the resume state directory is refused. Before,
    `../x` made state cleanup delete a file outside it.
  - **Rebalance:** each writer is closed exactly once.
- **`delete` and `dataset prune` refuse when a manifest can't be read** (#919). The guard that
  stops `delete` from stranding a newer version that depends on the upload skipped any manifest it
  couldn't read, and so did prune's membership scan. That covered throttling, a 403, an oversized
  object, a KMS denial, or a corrupt file, which was even reported as missing. They then decided it
  was safe from the readable versions alone. Now an unreadable manifest under the prefix makes
  `delete` refuse, naming it, unless `--force`, and makes `prune` refuse. A manifest that exists but
  can't be parsed is reported as such rather than as `NoSuchKey`.
- **Encrypted manifests stay readable after their KMS alias is re-pointed** (#912).
  - **The bug:** the manifest recorded the key ID you passed. With `--kms-key-id alias/my-key`
    that's the alias, and `Decrypt` named it. After the alias was re-pointed to a new key (AWS's
    manual rotation), KMS refused to decrypt, so every older encrypted manifest became unreadable,
    though the data was intact. The decrypt error was then swallowed and reported as `NoSuchKey`,
    which looked like a missing archive.
  - **Now:** the manifest records the key ARN KMS actually used, and `Decrypt` names a key only when
    it's a specific key, so manifests that already recorded an alias decrypt again too. An
    encrypted manifest that exists but can't be read now reports that, with the KMS error, instead
    of claiming the manifest is missing.
- **`migrate --delete-original` no longer deletes an archive it didn't fully migrate** (#911).
  - **The bug:** the extractor silently skipped hard links, and the original archive was deleted
    whenever the re-upload reported success. An archive holding a file and a hard link to it
    migrated one of the two names and then deleted the only complete copy. Symlinks and special
    files (devices, FIFOs) were lost the same way, and a failed write's `Close` error was ignored.
  - **Extraction:** hard links are now restored, as a real hard link where the filesystem allows
    it and otherwise as a copy. Entries that can't be extracted are counted and named, and the
    `Close` error is checked.
  - **Deleting the original:** it happens only when every extracted file is in the new upload at
    its size and the archive held nothing the new format can't store. Otherwise the original is
    kept, the reason is printed, and `migrate` exits non-zero.

## [0.42.0] - 2026-11-24

Fixes the ten critical and high-severity findings from a data-loss audit of the whole codebase
(#900). Each one could lose data silently, or report success over a loss: an upload retry that
stored an empty chunk, a failed upload that wrote a manifest hiding its failed files, resume binding
files to the wrong chunks, `balance --execute` deleting chunks still in use, deletes aimed at the
wrong keys, restores that destroyed the existing file or dropped same-named files, `setup`
replacing the config, and files that changed while being archived. Every fix has a regression test
that fails without it. **The archive and manifest formats are unchanged**, and archives from
earlier releases restore as before; restore now also catches some damage in them that it used to
miss.

Behaviour changes, each refusing something that used to lose data:
- restore fails loudly when a requested file is missing, truncated or short, and refuses when two
  files would land on the same output path (`--flatten`, or case-only differences on macOS and
  Windows);
- resuming an upload that already completed is refused, and `--skip-existing` no longer skips a
  chunk just because an object exists at its key;
- `balance --execute` refuses encrypted uploads;
- `setup` needs a typed `yes` or `--force` to update an existing config, and `--non-interactive`
  refuses without `--force`.

### Fixed
- **A file that changes between scan and upload is archived and restored correctly** (#910).
  - **Before:** the manifest kept the scan-time size while the archive held the file's new length.
    - A shrunk file restored padded with the next file's bytes (with `--no-file-checksums`, unnoticed).
    - A grown one was cut short.
    - In chunks of one or two files, a shrunk file left a truncated tar that went unnoticed, because
      the tar and zstd `Close` errors were discarded.
  - **Now:** each file is archived whole as it is when read, and the manifest records that size and
    modification time, so the next sync uploads it again.
    - A file that changes during the read itself fails the chunk with a clear reason.
    - The tar and encoder `Close` errors fail the upload.
    - Restore cross-checks the tar header's size before slicing a file out of a frame, which also
      protects archives written by earlier versions.
- **`setup` no longer replaces an existing configuration with defaults** (#909). It started from the
  built-in defaults, never read `~/.cargoship.yaml`, treated an empty answer or end of input as
  "yes", ignored `--non-interactive`, and rewrote the whole file.
  `cargoship setup --non-interactive </dev/null` exited 0 having lost the region, profile, default
  bucket, `cost_control` budgets and comments. Now:
  - the existing file's values are the defaults;
  - updating an existing file needs a typed `yes` or the new `--force`, and end of input never
    confirms;
  - only the sections setup asks about (`aws`, `storage`, `upload`, `metrics`, `logging`) are
    written, merged key by key, so other sections, unknown keys and comments survive, and the
    previous file is kept as `.bak`;
  - `--non-interactive` really accepts every default without prompting;
  - the file is written atomically, keeping its mode, and a new one is created `0600`.
- **Restore refuses instead of silently losing files that map to the same path** (#908). With
  `--flatten`, `src/a/config.txt` and `src/b/config.txt` both became `config.txt`, and nothing checked.
  Restore could report both restored with one on disk and exit 0. The same happened without
  `--flatten` on case-insensitive filesystems (macOS, Windows) for `README` and `readme` from a Linux
  source. Restore now checks every output path before writing anything. Paths are compared
  case-folded when the destination ignores case (probed, not assumed). If two different files would
  collide, restore refuses and lists them.
- **A failed restore no longer deletes the file it was restoring over** (#907). Restore opened the
  destination with `O_TRUNC` and removed it when the write failed. Restoring over an existing file
  from a truncated chunk, onto a full disk, or through a crash therefore emptied the user's file and
  then deleted it: the restore failed and the local copy was gone. Each file is now written to a
  temporary file in the same directory, synced, closed (with its error checked, which it wasn't),
  and renamed over the destination. On failure only the temporary file is removed.
- **`delete`, `dataset prune` and failure cleanup now delete the right objects** (#906). Manifest
  keys are relative to the upload prefix, but these paths used them as full keys. Under a prefix they
  missed the upload's own objects, reporting them deleted while they stayed in S3 and kept costing
  money, and they could delete an unrelated object at the bucket root under the same key (certain
  with an explicit or reused upload ID). Keys are now resolved against the manifest's prefix, as
  restore resolves them, and failure cleanup deletes exactly the keys the uploader wrote.
- **`balance --execute` no longer deletes chunks that still hold files** (#903). Execution extracted
  only the files it moved, but then deleted every source chunk it had touched, so the files that
  stayed pointed at deleted objects. At the bucket root the audit lost 3000 of 3000 files; under a
  prefix the command failed with a 404 because keys were used without the prefix. Now:
  - a source chunk is deleted only when no entry references it any more, and only **after** the
    updated manifest is stored;
  - chunk keys are resolved against the manifest's prefix, and new chunks get keys relative to it
    (and `.tar` rather than `.tar.zst` when uncompressed), with IDs that can't collide;
  - new chunks record a whole-object SHA-256, so `verify --deep` and restore can check them;
  - an encrypted upload is refused, since its new chunks and manifest would not carry its
    encryption (`--dry-run` still works).
- **Resume no longer binds files to the wrong chunks** (#904). Resume skipped a chunk whenever a
  stored chunk had the same ID, and bound files to chunks by ID. Chunk IDs come from a per-run counter
  and are not stable between runs, so after any change to the source (and sometimes without one), a
  resumed upload could report success with files bound to objects that don't hold them, or bound to
  nothing: the audit saw 1506 of 2506 files missing. Now:
  - a chunk is skipped only when a stored chunk holds exactly the same files, with the same sizes and
    modification times; otherwise it is uploaded and its files are rebound to it by path;
  - new chunks are numbered above every stored one, so they can't overwrite a stored chunk. `verify`
    now checks that each file's chunk exists, rather than that its ID is below the chunk count, so it
    accepts the non-contiguous IDs this produces;
  - resume uses the interrupted run's saved chunk size again;
  - resuming an upload that already completed is refused, instead of re-uploading under the same ID
    over the finished archive;
  - `--skip-existing` no longer skips a chunk just because an object exists at its key. It now adds
    a check that a matched chunk's stored object still exists at its recorded size.
- **A failed upload no longer writes a final manifest that hides its failed files** (#902). When a
  chunk failed, the run still wrote `manifest.json.gz`, listing that chunk's files with no S3 key,
  and deleted the partial manifest and local resume state. The next `sync` saw those files as
  unchanged and never uploaded them, `--resume` had nothing to resume from, and in a version chain
  the unstored entry hid the previous version's good copy. Now:
  - the final manifest is written only when every chunk succeeded;
  - on failure the local resume state is kept, and so is the partial manifest, which gets a last
    snapshot. The exception is a run that cleans up after a failure (`upload`, and `create` with
    `--cleanup-on-failure`), which deletes the partial upload as before;
  - `sync` exits non-zero when the upload did not succeed, instead of printing "Sync complete!";
  - a manifest entry with no S3 key counts as not stored: delta uploads it again, and merging a
    version chain no longer lets it shadow an older stored copy.
- **A retried chunk upload no longer stores an empty object while reporting success** (#901). The
  archive is a one-shot stream, but a failed upload attempt was retried by re-reading it. Once the SDK's
  own retries were exhausted (e.g. by 500s or 503 SlowDown), the retry sent whatever was left, often
  nothing. S3 stored a 0-byte or partial chunk, the manifest recorded its full size and checksum, and
  the upload reported success, so only `verify --deep` could notice. An attempt that has read any of
  the stream is no longer retried: the job fails and says why, and the chunk is uploaded again from
  source next time. (Restore also rejects such short chunks since #905.)
- **Restore now fails loudly when files are missing** (#905). A chunk that ended cleanly without a
  requested file used to count as success, so `restore` (and `download`, `browse`,
  `restore jobs download`) could exit 0 with files silently absent. That defeated the
  `restore && rm -rf ./local` safety, and it hid the upload-side bugs found by the #900 audit.
  Now:
  - a requested file absent from its chunk is a failure;
  - a chunk object smaller than its recorded size (an empty or truncated upload) is rejected, where
    the manifest's size is trustworthy (format 2.1+ with a whole-object checksum or frames);
  - a direct-upload object whose size differs from the file's is rejected (unless `--no-verify`);
  - failed restores print the **reasons**, not just a count, and `restore --json` includes an
    `errors` array;
  - `download` and `restore jobs download` no longer print a success banner over failures, and a
    partially failed restore job is recorded as failed.
- **The docs site no longer stays on the previous release after a tag** (#898). The release-prep
  merge and its tag are the same commit. The main-push docs run deployed first, with the previous
  tag's root tree, and GitHub Pages then kept serving that deployment even after the tag run deployed
  the same commit. After v0.41.1, cargoship.app showed v0.41.0 for about 70 minutes. While a release
  is pending (the version at HEAD has no tag yet), the main-push run now builds but leaves the deploy
  to the tag run.

### Changed
- Dependency updates: the ten Dependabot bumps (#927–#936) batched with the nested-module tidy. That
  covers the aws-sdk group (aws-sdk-go-v2 1.48.0, sts 1.52.0, iam 1.66.0, cloudwatch 1.76.0 and their
  internals), smithy-go 1.28.9, modernc libc 1.81.2 and memory 1.13.0, substrate 0.129.0 (the test
  emulator), brotli 1.3.0, prometheus/common 0.74.0, x/term 0.48.0 and x/text 0.44.0.
- **klauspost/compress 1.20.4** (#933). Its zstd changes (literal-table reuse #1299, stream state on
  reset #1266, faster decoders) touch the archive path, so it was checked with the cross-version codec
  harness against 1.20.3. The corpus was 11 hostile inputs, encoded at all four archive levels with
  concurrency 1 and NumCPU. It covered streaming writes, `Close`/`Reset` framing within one stream as
  the framer does, a pooled encoder reused across inputs via `Reset`, and `EncodeAll`, plus s2.
  - All 275 encodings are **byte-identical** to 1.20.3's.
  - Every encoding decodes under both versions: 539 checks in each direction, 0 mismatches.

## [0.41.1] - 2026-11-20

A patch release for a **data-loss bug**: on any earlier version, `cargoship config --show` rewrote
`~/.cargoship.yaml` and could delete your global budget settings. **If you have run
`config --show`, check that your `cost_control:` block is still in your config file.** No
changes to the archive format, uploads or `verify`.

### Fixed
- **`config --show` no longer rewrites your config file** (#891). With the default YAML format it
  re-marshalled the loaded config over `~/.cargoship.yaml` (or the file it loaded) and read it back
  to print it. That silently deleted comments and every key the config struct doesn't model,
  including the documented **`cost_control:` global budget block**, so later uploads ran without
  their budget. It now prints to stdout and never writes. **If you ran `config --show` on an
  earlier version, check that your `cost_control` settings are still there.**
- **Config files are YAML only, and both config readers now agree on which file is in use** (#890).
  The startup reader searched for `.cargoship` with *any* extension, so a `~/.cargoship.toml` (or
  `.json`) was "used", while `config --show`/`--validate` then decoded the same file as YAML and
  failed. Now a non-YAML `.cargoship.*` is ignored with a warning naming the YAML file to create,
  `config --file x.toml` is a usage error (exit 2), and the startup reader searches the same three
  documented locations as `config`. A YAML config that exists but fails to parse is now reported;
  it used to be silently skipped.

### Changed
- Dependency updates (#889): grpc 1.85.0, grpc-gateway 2.33.0, otlp 1.11.1, otlptracehttp 1.47.0,
  procfs 0.23.0, modernc libc 1.80.2, go-abnf 0.5.5, objx 0.8.0 (test-only), and go-toml 2.4.3. go-toml
  2.4 reimplements the TOML parser; TOML decoding through viper was checked byte-identical to 2.2.4.

## [0.41.0] - 2026-11-16

Acts on what the sister project aws-elastic-gcs learned about AWS transfer limits.
`--congestion-control` now really sets the kernel's TCP algorithm on Linux, which matters most for
a NAS uploading over a long or lossy WAN. The docs no longer overstate S3's request ceiling, and a
new guide covers running on EC2. **No changes to the archive format, the upload pipeline's data
path or `verify`**, so archives from earlier releases restore identically.

Behaviour change: on Linux, the default `--congestion-control auto` now uses **BBR** for S3 sockets
when the kernel offers it to unprivileged processes. Previously every socket used the kernel default.
Pass `--congestion-control cubic` to keep CUBIC.

### Fixed
- **`--congestion-control` now actually sets TCP congestion control** (#881). It used to be
  accepted, validated, and then only reach an application-level pacer, so `bbr` and `cubic` behaved
  identically and every S3 socket used the kernel default, despite the docs. On Linux, cargoship
  now sets the algorithm on each S3 socket.
  - `auto` (the default) uses BBR when the kernel offers it and the process may use it, otherwise
    the kernel default.
  - An explicit `bbr` or `cubic` that can't be honoured prints a warning naming the fix
    (`modprobe tcp_bbr`, `net.ipv4.tcp_allowed_congestion_control`).
  - An unknown value is a usage error (exit 2).
  - `upload` reports the algorithm in effect.
  - This matters on long or lossy WANs: at +100 ms and 0.1% loss, kernel CUBIC fell to 0.16 Gbps
    against 0.97 Gbps for BBR in the sister project aws-elastic-gcs's measurements. The optimization
    guide now covers host tuning for NAS and fleet boxes.

### Documentation
- **Running on EC2** (#883), a new guide covering the S3 gateway endpoint (without one, S3 traffic is
  capped at 5 Gbps through the internet gateway on most instances under 32 vCPUs, or pays NAT gateway
  per-GB processing), the `*8in` instance families, and the fact that `estimate` doesn't include
  NAT or cross-region transfer charges.
- **Sharding** (#882): corrected why sharding helps. S3's ~3,500 PUT/s per prefix is reached only
  after S3 scales a prefix, and new prefixes throttle far lower. The shard count's real effect is
  upload concurrency (shards × 2 workers × 4 parts). The "×3,500 PUT/s" arithmetic and the "8×
  request rate capacity" claim are removed from the docs and README.

### Changed
- Dependency updates: nine Dependabot bumps batched with the nested-module tidy (#869):
  smithy-go 1.28.8, sqlite 1.62.0 (modernc libc 1.80.1), brotli 1.2.8, chi 5.5.0, x/sys 0.50.0 and
  others. Also the alpine base digest for the Docker images (#853).
- The release workflow's publish step now has its repository context (#866/#867). v0.40.0's publish
  job failed with "not a git repository" after every check had passed, and that release was promoted
  by hand.
- **klauspost/compress 1.20.3** (#860), held back from v0.39.1/v0.40.0 because it rewrites the zstd
  encode/decode hot loops for speed. It was validated separately against 1.20.2 with a cross-version
  codec harness: 182 encoded outputs (zstd at all four archive levels via the streaming writer with
  concurrency 1 and NumCPU, `EncodeAll`, and s2) over a hostile corpus. Every output decodes
  byte-identical under **both** versions (728 checks, 0 mismatches), so archives written by this
  release stay restorable by older cargoship binaries. Encoder output bytes differ for 48 of 182 but
  are never more than 1% larger. That's harmless: frame checksums are computed over the compressed
  bytes at write time, and `sync` decides changes by source size/mtime. Also passes the e2e
  cross-version restore suite, emulator integration and the fuzz targets.

## [0.40.0] - 2026-11-16

The first release whose **macOS binaries are Developer ID signed and notarized** by Apple,
and the first published to Homebrew as a **cask**. Downloaded darwin binaries now run
instead of being silently killed by Gatekeeper, and Homebrew installs gain shell
completion. Also carries security fixes for the zstd decoder, `net/http` and two
dvc-cargoship dependencies. **No changes to the archive format, the upload pipeline or
`verify`**, so archives from earlier releases restore identically.

**Homebrew 7 users:** run `brew trust scttfrdmn/tap` once (see Fixed). Existing formula
installs move to the cask automatically on `brew upgrade`.

### Fixed
- **Homebrew install instructions** (#846): Homebrew 7 refuses to load anything from an untrusted
  third-party tap, so the documented `brew install scttfrdmn/tap/cargoship` failed for every new user.
  The docs now run `brew tap scttfrdmn/tap && brew trust scttfrdmn/tap` first.

### Security
- **macOS binaries are now signed with an Apple Developer ID and notarized**
  ([#381](https://github.com/scttfrdmn/cargoship/issues/381)). Previously they
  carried only an ad-hoc linker signature, which is fine until the file picks up
  `com.apple.quarantine` — as anything downloaded by a browser does. Gatekeeper's
  response to that is not a warning dialog: it **SIGKILLs the process**, rc=137,
  no output and no diagnostic. Measured on the published v0.22.0 `darwin_arm64`
  binary, so "cargoship does nothing at all" was a real and undiagnosable
  experience for anyone who installed from a direct download.

  Signing runs on the existing `ubuntu-latest` runner — goreleaser uses `quill`,
  a pure-Go Mach-O signer, not Apple's `codesign`. A new macOS job then downloads
  the draft release's actual artifacts and asserts all four properties (Developer
  ID authority, hardened runtime, `spctl` notarization verdict, and that the
  binary *runs* while quarantined) **before** the release is promoted, so a
  release that would be killed on a user's Mac cannot become public. Note that
  `codesign --verify --strict` is not used for this: it returns success for an
  ad-hoc signed binary too, so it cannot tell signed from unsigned.

  This also unblocks migrating the Homebrew formula to a cask, which was waiting
  on notarization because casks propagate quarantine and formulae do not.

- **klauspost/compress 1.20.2** (#824) fixes GO-2026-6865 (CVE-2026-116591): the zstd decoder's
  `fse`/`huff0` stages could panic on a crafted two-block frame, so a malicious or corrupted chunk
  could crash `restore` or `verify`. It never affected archive bytes. 1.20.3, which rewrites the
  zstd hot loops for speed, is deliberately held back for separate round-trip validation.
- **golang.org/x/net 0.62.0** fixes CVE-2026-78661, a DoS in `x/net/html`. CargoShip never
  calls that package (govulncheck reports nothing), but the module ships in the binaries and Trivy
  flags it.
- **Built with Go 1.27.4** (#842), fixing GO-2026-6859 (CVE-2026-97054): an `net/http` HTTP/1
  server could crash on a MaxBytesReader header race. CargoShip's only HTTP servers are the
  optional metrics and pprof endpoints. The Docker image bases now pin `golang:1.27.4-alpine`.
- dvc-cargoship: `constraint-dependencies` floors for hydra-core ≥ 1.3.8 (GHSA-wf6j-7hvr-gr93,
  HIGH) and setuptools ≥ 84.1.0 (GHSA-xmj3-9gf7-h52w, low) (#827).

### Changed
- **Homebrew now installs CargoShip as a cask** (#381), replacing the formula. goreleaser
  deprecated binary-installing formulas, and the switch waited until the macOS binaries were
  notarized, because a cask quarantines what it downloads. Existing installs are moved across
  automatically on `brew upgrade` via the tap's `tap_migrations.json`. The cask also installs
  **bash, zsh and fish completion**, generated from the binary. The completion guide had claimed
  Homebrew and `.deb`/`.rpm` installs already did this; neither was true, and no `.deb`/`.rpm`
  packages are published, so the guide no longer mentions them.
- `id-token: write` is now scoped to the one release job that runs cosign, rather
  than the whole workflow. It was workflow-level when the workflow had a single
  job; it now has three, and neither the notarization nor the publish job needs to
  assert an identity.
- Dependency updates, including the aws-sdk-go-v2 group and `feature/s3/transfermanager` 0.4.3 →
  **0.5.2** on the upload path. That version is pre-1.0, so it was validated with the emulator
  integration and e2e round-trip suites (#828, #848). Also substrate 0.124.0 (test emulator),
  sqlite 1.61.1, lz4 4.1.33, prometheus client_golang 1.25.0 and pinned CI action bumps.
  `spf13/pflag` is held at 1.0.10, because 1.1.0 rewrites every boolean flag in `--help` as
  `--flag[=true|false]` (#851). klauspost/compress 1.20.3 is held for separate round-trip
  validation.

## [0.39.0] - 2026-10-27

A security and toolchain release. **No changes to the archive format, the upload pipeline or
`verify`**, so archives written by v0.38.x restore identically. It's a minor bump because two
minimums moved: the Go module now needs **Go 1.27**, and the dvc-cargoship plugin needs
**Python 3.11+**. The prebuilt binaries are unaffected by either.

### Security
- **Built with Go 1.27.3.** Clears GO-2026-6809 (crypto/x509: man-in-the-middle via untrusted
  intermediate certificates, fixed in 1.26.10/1.27.3). `go.mod` now requires Go 1.27. The Docker
  images had also been building on **go1.26.8**: their `golang:1.26-alpine` base was pinned by
  digest, and #775's Go bump missed it, so they carried four HIGH stdlib CVEs that the released
  binaries didn't. The bases now pin `golang:1.27.3-alpine` by digest, so the tag names the patch
  the image actually contains.
- **dvc-cargoship: patched filelock, certifi and gitpython** (#799), each raised by a
  `constraint-dependencies` floor: filelock ≥ 4.2.1 (CVE-2026-112940, HIGH), certifi ≥ 2026.10.18
  (GHSA-6q48-6c7w-9gw2, CRITICAL: compromised emSign roots) and gitpython ≥ 3.2.1
  (CVE-2026-114145, HIGH: RCE).
- **golang.org/x/net 0.60.0** (#775) fixes four HTTP/2 *server* advisories (GO-2026-6617, -6612,
  -6611, -6603). Practical exposure was low: CargoShip ships no HTTP/2 server, and its optional
  metrics and pprof listeners are plain HTTP with no TLS, so h2 is never negotiated. Go was also
  pinned to an exact patch in CI from this change on, because a minor-version spec had silently
  kept CI on a stale cached Go.
- dvc-cargoship: aiohttp 3.14.4 (#793) and multidict/hydra-core (#774).

### Changed
- **dvc-cargoship now requires Python 3.11+.** filelock's fix exists only in releases that need
  Python ≥ 3.11, so a 3.10 install couldn't be patched. Python 3.10 reached end-of-life in
  October 2026.
- `pkg/aws/config` sets `http.Transport.Protocols` instead of calling the deprecated
  `http2.ConfigureTransport` (#761). HTTP/2 behaviour is unchanged.
- Dependency updates: the aws-sdk-go-v2 group (#764, #770, #801), klauspost/compress 1.20.1
  (#802), modernc.org/sqlite 1.60.1 and libc 1.79.0, gopenpgp 2.11.1, go-git 5.19.3, brotli 1.2.6,
  chi 5.4.0, grpc-gateway 2.31.0, otel/metric 1.47.0, bubbles 1.0.0 and substrate 0.120.0 (test
  emulator), plus pinned CI action bumps.
- The documentation site's hero image went from 2.4 MB to 314 KB (#760).

### Fixed
- The experimental `pkg/multiregion` parallel failover discarded each region's error and returned a
  bare "all parallel failover attempts failed". The per-region errors are now joined into the
  returned error. (Found by golangci-lint v2.15.0, which CI now uses because older releases can't
  lint Go 1.27 code.)

## [0.38.2] - 2026-10-05

Documentation and CI. **No code changes to the archiver, uploader or verifier** — the binaries are
functionally identical to v0.38.1.

This release exists mainly to *publish* a fix. The documentation site's root tree is built from the
newest tag, so the asset fix below could not reach cargoship.app on merge — the logo, hero image
and Open Graph card kept 404'ing in production until a tag carried them.

### Fixed
- **The site's static assets were never committed, so cargoship.app served a 404 for its
  logo/favicon, its landing-page hero image and its Open Graph card** — every link shared to
  Slack, Twitter or Discord rendered with no preview. `.gitignore` had an unanchored `public/`
  under "temporary development artifacts", intended for a stale generated tree at the repo root
  but also matching `docs/public/`, VitePress's static-asset *source* directory. The files existed
  only on a maintainer's disk, so the site built correctly locally and shipped broken. The same
  pattern swallowed `docs/public/CNAME`, making the deploy workflow's CNAME handling a no-op.
  Guarded in CI against the built tree, since the build exits 0 either way.

- **Documentation claims about `verify --deep` overstated its strictness.** v0.38.0 made a file
  with no per-file checksum *pass* as "covered by chunk digest" when its chunk digest verifies
  (#713), but the integrity page, the verifying guide and the format spec all still said such data
  fails. For the integrity page that is the dangerous direction to be wrong in. Replaced with the
  three real outcomes and what each proves.

- **The archive format spec said "a file never spans a frame" (#627)**, false since v0.24.4 added
  mid-entry frame cuts (#502), and its single-file read procedure told readers to find *the* frame
  containing a file — instructions that would silently truncate any file larger than
  `--frame-size` for a third-party reader implementing against the spec.

- **`exclude_patterns` was documented nowhere**, despite shipping in v0.37.0, being how `.aws` and
  `.ssh` are kept out of an archive, and being the remedy named in v0.38.1's unreadable-source
  error message. The fleet page now has a `watch_paths` reference marking which fields work and
  which are accepted-but-ignored (#710).

- **The "short, credential-free" unit lane no longer makes live AWS Pricing calls (#731).**
  `TestEnforceBudgetCaps` built its cost manager from `DefaultAWSConfig()`, which enables the AWS
  Pricing API, so every run of that lane issued a real `GetProducts` request. It failed with
  `MissingAuthenticationTokenException`, fell back to the static table and passed — so the only
  symptom was a warning nobody read, plus a unit lane that depended on the network.

  Disabling it is more than test hygiene: the static fallback **is** the production path for every
  fleet writer, whose write-only IAM policy deliberately excludes `pricing:GetProducts`.
  Exercising the fallback exercises what actually ships.

## [0.38.1] - 2026-10-05

Follow-up to v0.38.0's integrity work, plus the last of the "reports success, did nothing" bugs.

### Upgrade notes

1. **A cycle whose source cannot be fully read now FAILS where it previously reported success**
   (#705). If an agent has been quietly backing up less than you expected — a directory it lacks
   permission to read — it will start failing loudly and naming the path. That is the intended
   behaviour, but it will look like a new failure on upgrade. The remedy is in the error: grant
   read access (in a container, run as the uid that owns the data) or exclude the path
   deliberately via `exclude_patterns`.
2. **Fleet agents stop writing an empty dataset version on idle cycles** (#716). Existing empty
   versions are harmless and are not removed; `dataset prune` can clear them if the chain has
   grown. Nothing needs to be re-uploaded.
3. **`ghostship init` emits one new bundle file**, `bucket-lifecycle.json` (#715). Apply it once
   per bucket — the writer's IAM cannot, by design. Existing deployments are unaffected until you
   choose to apply it; `cargoship fleet lock-status` reports whether it is in place.

### Added
- **`ghostship init` now emits `bucket-lifecycle.json`, a rule that aborts incomplete multipart
  uploads (#715).** A cycle interrupted mid-upload leaves in-progress multipart uploads that are
  never aborted: the parts are billed as storage indefinitely, they are **invisible to
  `aws s3 ls`**, and they **survive `aws s3 rm --recursive`** — so a purged prefix can read as 0
  objects while still accruing cost. That asymmetry is how two of them went unnoticed on a real
  deployment.

  Applied by the operator, not the writer: the writer's IAM policy deliberately excludes
  `s3:AbortMultipartUpload` to keep the delete-free guarantee simple and auditable, so the agent
  cannot clean up after itself even in principle. A lifecycle rule is the right layer — set once
  at provisioning, needing no permission the writer holds, and self-healing however the agent
  dies, including SIGKILL where no shutdown hook would run either.

  The bundle README gains an apply step with the exact command. `cargoship fleet lock-status`
  already reports the rule's absence as a warning, so the gap was detectable; what was missing was
  anything to apply.

### Fixed
- **An unreadable source no longer reports "no changes; nothing to back up" (#705).** The scan's
  walk callback swallowed every error — under a comment claiming it logged, which it did not — so
  an unreadable source root produced zero files, an empty delta, and a successful cycle that
  backed up nothing. On an unattended agent that is the worst possible outcome: a healthy
  heartbeat over a backup that is not happening.

  An unreadable root is now a hard error naming the source. Unreadable entries *below* the root
  fail the cycle too, listing up to five paths: silently omitting files the source contains is the
  one thing a backup must never do, because nothing downstream can distinguish "not backed up"
  from "never existed". Failing is loud, persists until fixed, and uploads nothing meanwhile, so
  it cannot corrupt the dataset or the version chain.

  Two deliberate exceptions. A path that **vanishes mid-walk** is normal churn on a live
  filesystem and is skipped silently, so an agent is not flaky on exactly the changes it exists to
  capture. And a path matched by **`exclude_patterns` is pruned before it is read**, so the escape
  hatch the error recommends actually works.
- **`cmd/cargoship/cmd` is buildable on Windows under `-tags integration` again (#699).**
  `filesystem_integration_test.go` used `syscall.Statfs_t`, which does not exist on Windows, so
  the whole package failed to compile for anyone running the integration tag there. Split behind
  build tags (`integration && unix` / `integration && !unix`), with the non-Unix side skipping —
  a runtime `GOOS` check cannot guard a missing symbol.

  Also closes the hole that let it through: `check-build-tags.sh` only ever vetted the **host**
  platform, so a tagged file that cannot compile on another `GOOS` passed silently, and nothing
  else builds that combination either. It now cross-vets the whole tag matrix for `windows` and
  `darwin`. Verified in both directions — reverting the fix makes the gate exit 1 naming
  `undefined: syscall.Statfs_t`.

- **An unchanged cycle no longer writes an empty manifest version (#716).** The delta applied no
  exclusions while the uploader did, so every excluded file was reported `New` on every cycle: it
  is never stored, so it is never in the previous manifest, so it is `New` again next time.
  `HasChanges()` was therefore true forever, the no-changes path was never reached, and each cycle
  uploaded nothing while still writing a new (empty) dataset version. On the deployment that
  exposed this, 12,622 excluded files produced one empty version every 6 hours and the chain grew
  without bound — which also inflates chain-resolution cost for every restore and `verify`, and
  makes `dataset prune --keep-last N` keep mostly empty versions.

  `ScanLocalFilesExcluding` now applies the uploader's exclusions, and **prunes excluded
  directories** with `filepath.SkipDir` rather than walking and discarding them — on that
  deployment it stops re-scanning a 20 GB / 12,237-file recycle bin every cycle.

  This is the same defect #693 fixed for non-regular files, in the same function: anything the
  delta reports that the pipeline will not store prevents the delta from converging. The
  exclusion matcher now lives in one place (`manifest.MatchesExcludePattern`) and is called by
  both the scanner and the delta, so they cannot drift apart again.

- **`SyncOptions.IgnorePatterns` now does something (#716).** It was declared and never read, so a
  caller supplying its own file list had no way to express exclusions — the same
  accepted-but-ignored shape as `exclude_patterns` (#711), `--checksum` (#678) and
  `FileChecksums` (#725).

## [0.38.0] - 2026-10-04

Four integrity fixes found by running a real NAS backup. Three of them meant `verify --deep` gave
the **wrong answer about healthy data**, and one meant the fleet agent was recording less than it
promised.

### Upgrade notes

1. **`verify --deep` starts passing on datasets it used to fail.** If you have been treating a
   `FAIL` from `--deep` as a signal about your data, re-run it: on every chunked dataset written
   since v0.27.0 it reported all files `UNVERIFIABLE`, and on every direct-upload dataset it
   reported all files `MISSING`. Neither was true of the data.
2. **`sync` and `ghostship` now record a per-file SHA-256.** Nothing changes for data already
   uploaded — it keeps verifying at chunk granularity — but new and re-uploaded files become
   verifiable per file. To upgrade an existing dataset in place, clear the agent's manifest cache
   (or `sync --force`) once so it re-uploads with checksums. Measured cost: ~0.35 s of CPU per GB
   against an upload path doing 58 MB/s, so roughly 2%, overlapped with transfer.
3. **`verify` output wording changed**, including the final PASS line, which now states the
   *granularity* proven. Anything scraping that text needs updating; `--json` consumers gain a
   `covered_by_chunk` count and a per-file `detail` field.
4. **The fleet image no longer declares a `VOLUME`.** If you relied on the implicit anonymous
   volume at `/home/cargoship/.cargoship`, declare the mount explicitly in your compose file —
   and note that relying on it silently disabled your manifest cache whenever the container ran
   as a uid other than 65532.

### Fixed
- **`verify --deep` no longer reports every file MISSING on direct-upload datasets (#724).** The
  small-file fast path stores one S3 object per file and records no chunks, but `VerifyFiles`
  resolved files only through their chunk, so a chunk-less manifest matched nothing and the
  closing "never seen in its chunk" sweep marked all of them missing. Deep verification then
  failed, announcing data loss for data that restored byte-identically — the worst available
  wrong answer from an integrity command, on the workload this project is measured fastest at:

  ```
  📊 File Verify: 0 OK, 0 corrupted, 26 missing, 0 unverifiable (of 26 files)   ← before
  📊 File Verify: 26 OK, 0 corrupted, 0 missing, 0 unverifiable (of 26 files)   ← after
  ```

  A file whose key belongs to no chunk is now verified as its own object: fetched, hashed, and
  compared to the per-file checksum. Absence is still reported Missing, so real data loss stays
  visible; a size that contradicts the manifest is reported as corruption even when no checksum
  was recorded; and a dataset with no recorded checksum is reported Unverifiable — still a
  failure, since nothing vouches for those bytes — with a message stating that the object **is**
  present and correctly sized, so it cannot be mistaken for loss.

  The chunk phase is now reported as **not applicable** rather than failed when a manifest records
  no chunks. `DeepVerifyResult.Passed()` requires `TotalChunks > 0` so an empty manifest cannot
  pass vacuously, which is correct, but combined with "both phases must pass" it meant a
  direct-upload dataset could never pass however cleanly its files verified. The equivalent guard
  on the file side (`TotalFiles > 0`) still prevents a vacuous pass.

  Each file-level finding now carries a `detail` explaining it, because the same status arose for
  materially different reasons and the bare word was what made this dangerous.
- **`sync` and `ghostship` now record per-file checksums, which they never did (#725).**
  `PipelineConfig.FileChecksums` documents itself as "on by default, `--no-file-checksums` opts
  out", but was set in exactly one place in the tree — `upload`. `newSyncPipelineConfig` never set
  it, so it took Go's zero value `false`, and that config backs both `cargoship sync` and every
  ghostship fleet agent. Measured on one corpus at one version: `upload` recorded 3/3 per-file
  checksums, `sync` recorded 0/3. A live 410-file NAS backup had 0/410.

  This was backwards from intent. The unattended, write-only fleet path — nobody watching, data
  sitting longest, and an identity that cannot read objects back to check them — had the *weaker*
  guarantee, while the interactive path a human supervises had the stronger one. And it was an
  opt-*out* flag nobody opted out of: `sync`/`ghostship` exposed no such flag, so fleet users took
  the no-checksum trade silently with no way to decline. It is also CSH-SEC-002, so the guarantee
  had been signed off as present.

  `sync` now gains `--no-file-checksums` for parity with `upload`. The ghostship agent records
  them **unconditionally** and deliberately exposes no knob: a signed config should not be able to
  quietly downgrade an integrity guarantee. The cost is about 0.35 s of CPU per GB (SHA-256
  measured at ~2.9 GB/s) against an upload path measured at 58 MB/s on the deployment that
  motivated this — roughly 2%, overlapped with transfer.

  Datasets already uploaded are unaffected and keep verifying at chunk granularity (#713);
  re-running a sync records checksums for everything it re-uploads.
- **`verify --deep` no longer fails on healthy backups (#713).** Every dataset written since
  v0.27.0 reported `UNVERIFIABLE: no checksum recorded` for all of its files and exited FAIL —
  on a real 410-file NAS backup, `0 OK, 410 unverifiable (of 410 files)`. #548 stopped recording
  per-file SHA-256 on framed chunks for upload throughput, and deep verify was never updated, so
  the integrity command condemned data it had no reason to doubt. Worse, plain `verify` passed
  and then recommended `--deep`, so following the tool's own advice reported a broken backup.

  Chunk-level digests were being recorded the whole time. Deep verify now falls back to them: a
  file with no checksum of its own is reported **covered by chunk digest** when its chunk hashed
  byte-identical to the manifest's digest for that chunk, which proves that file's bytes. The
  weaker property is only the *granularity of localisation* — a corrupt chunk implicates all of
  its files rather than naming one — so it is reported under its own name and in the summary
  line, never folded into OK.

  The gate is the same one chunk verification applies, so a file is never called covered by a
  chunk that `verify --deep` would itself reject: either a matching whole-object checksum, or a
  frame index in which **every** frame carries a checksum, the frames tile the object, and each
  frame's bytes hash to its recorded value. `Unverifiable` still fails where nothing vouches for
  the bytes, and an unrecomputable checksum algorithm cannot launder itself into a pass
  (CSH-SEC-005) — the cross-version guard that `--deep` must refuse to certify pre-#270 archives
  still holds, because those manifests record no algorithm.

- **The fleet image no longer declares a `VOLUME`, which silently defeated the manifest cache
  (#714).** `docker/Dockerfile.fleet` declared `VOLUME ["/home/cargoship/.cargoship"]` as a
  safety net for an operator who forgets `-v`. A declared volume is created from the image, so it
  is owned by uid 65532, **and it shadows a bind-mounted parent**. On a NAS the container must run
  as the uid that owns the data (e.g. `user: "1027:100"`), so the agent could not create
  `.cargoship/manifest-cache` even with a correctly bind-mounted writable home:

  ```
  Warning: Failed to save local state: ... mkdir /home/cargoship/.cargoship/state: permission denied
  level=WARN msg="manifest cache" note="... manifest-cache: permission denied" delta_source=none
  ```

  The cache then never persisted and **every cycle re-uploaded the entire source** — behind a
  `backup cycle complete` log line and a healthy heartbeat. That defeated the write-only manifest
  cache for exactly the deployment shape it was built for. It also orphaned one anonymous volume
  per container recreate: the state the emitted compose tells operators to KEEP was the state
  being discarded.

  The net was mostly illusory anyway — the compose file `ghostship init` emits always declares the
  mount explicitly, so reaching the fallback meant hand-rolling `docker run` without `-v`, where
  losing state costs a recoverable re-upload. The state directory is still created and chowned, so
  the image works out of the box for its own uid. A CI guard asserts the built image declares no
  volume and that the state directory is writable.

### Changed
- **Plain `verify` no longer says "verified" for a check that downloads nothing (#713).** It now
  reports `Manifest is consistent and describes N files`, because that is what it establishes;
  the previous `All N files verified successfully` claimed per-file integrity from a
  manifest-only check. The `--deep` hint now says it downloads the stored data and checks it
  against the manifest's checksums.

## [0.37.1] - 2026-10-04

Documentation-only release. No code, dependency or format changes; the binaries are
functionally identical to v0.37.0.

### Fixed
- **The published verification-report table showed the three most recent releases as
  unverified when all three had passed (#717).** `docs/project/verification-reports.md`
  carried `⏳ Run in progress` rows for v0.36.0, v0.36.1 and v0.37.0. That page defines a
  pending row as meaning "the run has not passed and the release should be treated as
  unverified", so cargoship.app was understating the verification status of every current
  release — including the one a visitor would download. All three lanes had in fact passed
  (20 files, 61.01 MB, direct + chunked, 51 suites, 0 failures).

  v0.36.1 also had no report attached: its real-AWS lane failed **only** on the attach step
  (GitHub 503s during that release left an incomplete draft, which was deleted and re-run
  while the lane was mid-retry). The report survived as a workflow artifact attesting the
  exact tag commit `d90b721`, so it was uploaded to the release rather than regenerated,
  preserving the rule that a report comes from the run that gated its release.

  This release exists because the root documentation tree is built from the newest **tag**,
  so the corrected table on `main` could not reach cargoship.app until a new tag was cut —
  the same republish-only reason as v0.35.1. Verified on the live site, not inferred:
  `/dev` was already correct while the root still read `⏳`.

### Known issues
- `verify --deep` reports every file as `UNVERIFIABLE: no checksum recorded` and exits FAIL
  on healthy datasets produced by this version (#713). Per-file checksums stopped being
  recorded in v0.27.0 (#548); chunk-level checksums **are** recorded, so stored bytes remain
  verifiable at chunk granularity, but deep verify does not yet use them. Plain `verify`
  (manifest + chunk presence) is unaffected and passes.
- The fleet image declares `VOLUME /home/cargoship/.cargoship`, which shadows a bind-mounted
  home with a volume owned by uid 65532 (#714). A container running as any other uid cannot
  write the manifest cache, so it silently never persists and every cycle re-uploads the
  whole source behind a healthy heartbeat. Workaround: mount that path explicitly.

## [0.37.0] - 2026-10-04

### Upgrade notes

- **If your signed fleet config already contains `exclude_patterns`, those exclusions now
  take effect.** They were previously accepted, validated and silently ignored, so a config
  that looked like it filtered did not. Files matching them will stop being backed up, and
  the next cycle will record them as deleted if `track_deletes` is on. Review
  `watch_paths[].exclude_patterns` before upgrading an agent.
- **Exclusion matching changed from basename-only to relative-path-and-segment.** A pattern
  like `cache` previously matched only an entry literally named `cache`; it now also matches
  any directory named `cache` and everything beneath it. This is the change that makes
  subtree exclusion possible at all. Nothing in the shipped code set exclusion patterns
  before, so no default behaviour changes.
- `include_patterns`, `min_age` and `recursive` remain accepted and **not implemented**
  (#710). Do not rely on them.


### Fixed
- **`exclude_patterns` in a signed fleet config is now honoured, and can exclude a whole
  subtree (#710).** The field was accepted by the config, validated by
  `ghostship validate-config`, signed, uploaded — and then silently ignored, so an operator
  could sign exclusions and the agent would back everything up anyway. An inert field on an
  artifact the operator explicitly signs is the worst version of that failure.
  - It is now wired from `watch_paths[].exclude_patterns` through to the scanner.
  - Matching changed from **basename-only** to the **relative path and every path
    segment**, which is what makes subtree exclusion expressible at all. Previously
    `#recycle` matched the directory entry while every file inside it (basename
    `invoice.pdf`) was archived regardless. Nothing in the tree set `ExcludePatterns`
    before, so no existing behaviour changes.
  - Patterns use `filepath.Match` syntax (`*`, `?`, `[...]`), are written with forward
    slashes, and a trailing `/` is accepted. A pattern containing a separator matches the
    relative path and its subtree; one without matches any single segment. `**` is not
    supported — segment matching already covers subtree exclusion.
  - Still unwired and tracked on #710: `include_patterns`, `min_age`, `recursive`.

## [0.36.1] - 2026-10-03

### Upgrade notes

- **If a cycle ever reported success while its manifest upload failed, that dataset is not
  restorable and the agent will not have retried it.** Before this release a failed manifest
  PUT was a warning, so the cycle looked successful and the manifest cache recorded the
  dataset as complete. To check a writer: list `writers/<id>/uploads/<id>/` and confirm a
  `manifest.json.gz` exists beside the chunks. If one is missing, delete that upload prefix
  (the chunks are unreachable without it), clear the agent's manifest cache
  (`~/.cargoship/manifest-cache/` inside the state volume), and let the next cycle
  re-establish the baseline.


### Fixed
- **A failed manifest upload left uploaded data UNRESTORABLE while reporting success (#704).**
  The manifest PUT was a printed warning that left `Result.Success` true. Since the manifest
  cache is written on success, the cache then recorded a dataset whose manifest never
  reached S3 — so every later cycle reported `no changes` while the chunks already uploaded
  had no manifest, making them invisible to `restore` and `verify`: billed, unrecoverable,
  and never retried. Found on a real Synology as 23 chunk objects (2.49 GiB) present,
  `manifest.json.gz` returning 404, and the next cycle reporting no changes with 26 GB still
  unprotected behind a healthy heartbeat.
  - A manifest failure now fails the cycle: `Success = false`, the error is recorded in
    `Result.Errors`, and the log says plainly that the chunks are not restorable without it.
    Failing is the recoverable outcome — the next cycle re-uploads.
  - This closes the gap left by #691's cache guard, which covered chunk failures but not
    manifest failures, the worse of the two.

## [0.36.0] - 2026-10-03

### Upgrade notes

- **File counts may DROP, and that is a correction, not data loss.** `ScanLocalFiles` now
  emits only regular files (#693). Symlinks, FIFOs, sockets and device nodes were previously
  *counted* as work to do but were never archivable — the pipeline has always refused them —
  so a tree containing them will now report fewer files per cycle. Nothing that was being
  stored has stopped being stored.
- **One extra full sync on first run after upgrading, for write-only fleet agents.** The
  manifest cache now holds the *effective* dataset rather than a single cycle's increment
  (#691), so `manifestcache.SchemaVersion` is **2** and v1 entries are rejected rather than
  misread. The next cycle re-establishes the baseline and subsequent cycles are incremental
  again. No action needed.
- **A minted bundle now requires one extra deploy step.** `chown 65532:65532 aws-credentials`
  on the host (keep `0600`) — the agent runs as uid 65532 and could never read an
  operator-owned `0600` file (#692). The bundle README, the emitted compose file and the NAS
  guide all state it, and `ghostship run` now fails fast naming the file instead of timing
  out against EC2 IMDS.


### Fixed
- **Symlinks (and every other irregular entry) were permanently "New" in the delta (#693).**
  `ScanLocalFiles` walks with `filepath.Walk`, which uses `Lstat` and therefore hands over
  directories, symlinks, FIFOs, sockets and device nodes. The pipeline skips symlinks in its
  scanner and rejects every non-regular file at open time, so those entries were counted as
  work to do, never stored, never present in the resulting manifest — and New again on the
  next cycle. The delta could not converge and *every* cycle produced an upload; at the 30s
  interval a real NAS deployment uses, thousands a day with nothing changed. The scan now
  emits only regular files, which is exactly what the pipeline can archive.
- **The cycle log reported `bytes=0` after uploading real data (#694).** `Result.TotalBytes`
  is summed from `job.ArchiveSize`, which only the archiver ever set — so the direct-upload
  fast path reported zero bytes, making the heartbeat's `bytes` field useless for precisely
  the small-file workloads that path exists for. It is now set from the bytes each job
  actually uploaded, counted per file on success so a partial failure cannot claim bytes
  that never landed.
- **Incremental sync did not converge: the cycle after any increment re-uploaded the whole
  dataset (#691).** An incremental manifest lists only **its own increment**, and the delta
  was computed against that single manifest instead of the chain-resolved dataset — so
  every file stored by an earlier version looked New again. Readers (`restore`, `verify`)
  already resolved the chain via `ResolveEffective`/`MergeChain`; the delta was the one
  place that did not, and that asymmetry was the bug.
  - On a real Synology this presented as uploads alternating **26 → 0 → 26 → 0** files with
    the source never changing. Reproducible on the emulator in seconds with
    `delta_source=s3`, so it affected the ordinary read-capable path too — not just
    write-only agents, the manifest cache, or NAS deployments.
  - **Integrity was never at risk**: restoring from a 0-file manifest still returned every
    file byte-identical, because readers merge the chain. This was a bandwidth, storage and
    request-count defect.
  - Fixed in both `ghostship run` and **`cargoship sync`**, which shared the flaw.
  - For write-only agents the manifest cache now stores the **effective** dataset rather
    than the per-cycle increment, merged in memory so an agent that cannot read S3 still
    gets a correct baseline. `manifestcache.SchemaVersion` is **2**; v1 entries are
    rejected, which costs one full sync and then self-corrects.

### Fixed
- **A freshly minted bundle could not start an agent: the container cannot read its own
  credentials (#692).** `ghostship init --mint` writes `aws-credentials` **0600 owned by the
  operator**, and the emitted compose mounts it into a container running as **uid 65532** —
  which cannot read it. The AWS SDK then fell through to its last resort and the agent
  crash-looped reporting an **EC2 IMDS timeout**, an error naming neither the file nor
  permissions. #668 fixed the credential *path* (`/root` → `/home/cargoship`) but not the
  *ownership*, so `docker compose up -d` from a bundle had never actually worked. Found on a
  real Synology on the first deploy cycle.
  - `ghostship run` now **fails fast** with the path, the file's mode and owner, this
    process's uid, and the `chown 65532:65532` remedy. A *missing* credentials file stays
    legitimate (env vars, instance roles, web-identity tokens) — only "present but
    unreadable" is reported. A bind-mount that silently created a **directory** at the
    credentials path is reported too, since the SDK's error for that is equally opaque.
  - The bundle `README.md`, the emitted `compose.yaml`, and the NAS guide all now state the
    `chown` as a required deploy step, and say to change the owner rather than loosen 0600.
- **The emitted compose file described the state volume wrongly (#694).** It still said
  losing it "only costs a re-scan, never data"; since v0.35.0 that volume holds the manifest
  cache, so on a write-only writer losing it costs a **full re-upload**. `qnap.md` was
  corrected at the time, but the template an operator actually reads was missed.
- **NAS guide: Synology deploy commands do not match DSM (#694).** Compose there is a
  standalone `docker-compose` binary, not a `docker compose` subcommand, and `docker` is not
  on `PATH` for non-interactive SSH. The guide had claimed Synology was "the same picture"
  as QNAP.

## [0.35.1] - 2026-10-02

### Fixed
- **The published install page pinned the previous release (#687 follow-up).** cargoship.app's
  root docs tree is built from the newest release **tag**, so the v0.35.0 pin fix — which
  landed on `main` shortly *after* that tag — never reached the published page. Anyone
  following the copy-pasteable `curl` commands downloaded **v0.34.1**: the one release where
  a strict write-only fleet agent still re-uploads everything every cycle, so a NAS tester
  would have hit the exact problem v0.35.0 fixed and reported it as unfixed. Homebrew and
  `go install` were unaffected. This release exists to republish a correct install page.
  - The recurrence is now gated rather than remembered: `check-doc-versions` **Check 7**
    asserts every `releases/download/` URL and archive filename in `install.md` names the
    current version, and it runs on the release PR — the same PR that bumps `version.txt`.
    A future release therefore cannot tag with stale pins.

## [0.35.0] - 2026-10-02

### Added
- **Beta tester brief** (`docs/project/beta-testing.md`) — what is worth exercising, what is
  already known-rough (so a tester does not rediscover it), and what a useful report
  contains. Written for someone evaluating CargoShip who did not build it.
- **Local manifest cache: write-only fleet agents now sync incrementally (#604).** A strict
  write-only identity has `PutObject` but no `GetObject` on its own data, so it could not
  read its previous manifest; the delta was computed against nothing, every file was marked
  new, and each cycle re-uploaded the entire source. Correct, but unusable past a few
  hundred GB — the documented workaround was to drop `--write-only` and grant read access.
  CargoShip now records each successful cycle's manifest locally (`~/.cargoship/manifest-cache`,
  inside the fleet container's `cargoship-state` volume) and diffs against it when S3 cannot
  be read. On by default; `--no-manifest-cache` disables it and `--manifest-cache-dir` moves it.
  - **S3 stays authoritative** — the cache is consulted only when the previous manifest
    cannot be read, and never overrides a readable one. `--force` ignores both, so a full
    rebuild is always reachable.
  - **Trusted for 30 days**, because the cache cannot detect that objects it vouches for were
    deleted or lifecycled; expiry forces a periodic full re-establish.
  - **Fails closed**: an entry that is corrupt, expired, from another schema, or describing a
    different destination is refused, and the cycle falls back to a full sync. A needless full
    upload costs bandwidth; trusting a bad entry would silently skip files.
  - A cycle's heartbeat now reports `delta_source` (`s3` / `cache` / `none`) so an operator can
    tell a cycle verified against S3 from one that trusted local state.

### Changed
- **Documentation accuracy sweep ahead of outside beta testing.**
  - `docs/project/maturity.md`: the fleet row described the pre-v0.32 ghost-ship design.
    Split into **Ghostship fleet mode (Beta)** — naming what actually shipped across
    v0.32.0–v0.34.1 — and **Legacy ghost-ship agents (Removed)**, so "removed in v0.20.0"
    is no longer attached to a capability that currently ships.
  - `docs/start/install.md`: the download commands pinned **v0.32.0**, two releases stale,
    so anyone following the page literally installed an old binary. Now v0.34.1.
  - `docker/Dockerfile.{ghost-ship,qnap,astrapi}` carry a **LEGACY** header. They build the
    dormant `cmd/ghost-ship` daemon, not the fleet agent, and sat beside the real
    `Dockerfile.fleet` with nothing to distinguish them.
  - `maturity.md` now also states three previously undocumented limits: unnotarized macOS
    binaries, no fleet recovery-time objective, and `dataset prune` refusing
    encrypted-manifest datasets.

### Fixed
- **Bumped the OpenTelemetry otlptrace exporter to v1.46.0 (GO-2026-6505, #649).** govulncheck
  began reporting the advisory as *reachable* rather than merely present — the exporter was
  pinned at v1.40.0 while otel core had moved to v1.46.0, and the entry point is
  `tracing.NewTracerProvider` → `otlptracegrpc.New`. Informational-leak only (exporter config
  logging may emit endpoint URLs into info logs) and CargoShip's tracing is opt-in, so
  real-world exposure was low; it is fixed here because it tripped the zero-known-vulnerability
  gate. The coupled otlptrace family moved together rather than to the minimum patched version.
- **Fixed a timing-flaky failover test that could block a release (#671).** The experimental
  `pkg/multiregion` suite set a 100 ms failover budget while the implementation spent ~85 ms of
  hardcoded sleeps against it, leaving ~15 ms for scheduler jitter — and its immediate path's
  hardcoded 1 s propagation delay could never fit 100 ms at all. The simulated pauses are now
  injectable so tests shrink the *work* instead of the *deadline*; margin went from ~15 ms to
  ~500×, and the suite got faster. Timeout/cancellation tests deliberately keep the production
  delays, since they need the work to outlast the budget.
- **`sync --checksum` was inert and is now rejected (#678).** The flag promised SHA-256
  content comparison — the long help recommended it ("Use --checksum for guaranteed
  accuracy") with a worked example — but `manifest.hasChanged` accepts `SyncOptions` and
  never reads `UseChecksum`, so detection was always size + modification time. The case the
  flag exists for (same size, same mtime, different content) was exactly the case it failed
  to catch. Setting it is now a usage error naming the issue; `--checksum=false` stays
  valid, and the help no longer claims content is hashed. An integrity option that silently
  does nothing manufactures false confidence, so refusing is the honest interim behaviour
  until it is implemented. Only `sync` exposed it — fleet agents were never affected.
- **macOS: a downloaded binary is SIGKILLed with no explanation, and installation docs did
  not say so (#407).** Gatekeeper quarantines un-notarized downloads and kills them with a
  bare `Killed: 9`. `install.md` now explains the symptom, how to confirm it
  (`xattr -p com.apple.quarantine`), how to clear it — and that clearing it is exactly what
  you would do to run a tampered binary, so verify the cosign signature first.

## [0.34.1] - 2026-10-01

### Fixed
- **A version bump desynced the vendored CLI reference, which wedged the docs site (#674).**
  v0.34.0 pointed `ghostship init --image` at the newly published GHCR image by making its
  default embed the binary's version — and cobra prints a flag's default verbatim into
  `docs/gen/cli`, so from then on *every* version bump left that page stale. The v0.34.0 tag
  shipped it stale, the "Deploy Documentation" build failed, and because the deploy job is
  skipped when the build fails, **nothing published**: the site kept serving v0.33.0 content,
  including an `--image` default (`cargoship:latest`) that exists nowhere. The displayed
  default is now version-independent; the actual default still pins the emitting binary's
  version, so bundles stay reproducible.
- **The CLI-reference drift gate was structurally blind (#674).** It validated only the newest
  release *tag's* tree, so a desyncing commit passed its own PR and every later push to `main`,
  surfacing only once a release promoted it to "latest" — at which point the tag is immutable
  and no commit can fix it. The same check now also runs against `main`, where the failure
  lands on a commit that can still be corrected. This release exists to move the site's
  "latest" pointer onto a self-consistent tree.

## [0.34.0] - 2026-10-01

### Added
- **Published multi-arch container image for the fleet agent (#604 follow-up).** Releases now
  push `ghcr.io/scttfrdmn/cargoship:<version>` (and `:latest`) as a **linux/amd64 + linux/arm64**
  manifest list, so one reference resolves on both Intel and ARM NAS hardware. The image runs
  `cargoship` as a non-root user (uid 65532) and opens no inbound port. This is what
  `docs/enterprise/qnap.md` and the `ghostship init` bundle now deploy.

### Changed
- **The QNAP/NAS deployment guide now deploys fleet mode (#604 follow-up).** It previously
  described the legacy per-file daemon: build `Dockerfile.astrapi` locally, `docker save`,
  `scp` the tarball to the NAS, `docker load`, and run it against a `ghost_ship.yaml` with
  long-lived credentials from `~/.aws`. It now pulls the published multi-arch image and walks
  the real flow — signing key, `ghostship init` bundle, write-only IAM, signed config over S3,
  read-only data mounts, `fleet status` from the control machine, a restore rehearsal, and the
  Object Lock backstop. Keeps the NAS-specific knowledge that was still true (Container
  Station's docker path, exec-format and region traps, credentials at the container user's
  home) and states up front that the strict write-only policy re-uploads everything each
  cycle, so multi-TB NAS deployments should use the non-strict policy.

### Fixed
- **`ghostship init` emitted a compose file that could not start (#604 follow-up).** It
  defaulted to `cargoship:latest` — an image published nowhere — so `docker compose up -d`
  failed on the pull; and it mounted credentials/state under `/root`, which the non-root image
  cannot read or write, so even a hand-built image would have started with no AWS credentials.
  The default is now the published GHCR image pinned to the emitting binary's version, and the
  mounts target the image's real `HOME` (`/home/cargoship`). A commented read-only data mount
  was added as the NAS operator's remaining TODO.
- **`ghostship config-keygen --out DIR` failed when DIR did not exist**, which is step one of
  the documented fleet setup, so the first command a new operator ran did not work on a fresh
  machine. It now creates the directory, as `ghostship init --out` always did.

## [0.33.0] - 2026-09-20

### Added
- **Ghostship data-path torture subtests (#654).** The real-S3 torture matrix now covers the
  fleet byte path, which was previously only exercised against the in-process emulator (and
  there by basename, without SHA verification). Four new `TestTorture/ghostship_*` subtests,
  all verifying byte-identity **by relative path**: concurrent **multi-writer isolation**
  (three writers with distinct corpora sharing one base prefix — each restores byte-identical,
  no cross-prefix leakage); **real sync cycles** (composing `FindLatestManifestForSource` →
  `ScanLocalFiles` → `ComputeDelta` → `NextVersion` under a writer-folded prefix, full →
  no-change → incremental, then a chain-resolved restore of the whole current dataset — the
  no-change assertion is a direct #624 regression guard); **repeated write-only full syncs**
  (the #613 trade-off: no previous-manifest read ⇒ every cycle full, and later fulls must not
  corrupt earlier versions); and **heartbeat/data coexistence** (`status.json` in the data
  prefix must disturb neither manifest discovery, delta, nor restore). Passed on the emulator
  and against real S3. Stays in the manual/periodic `torture` lane, not CI.
- **Getting-started now covers keeping backups current (#631).** A new
  [Keep it current](https://cargoship.app/start/keep-it-current) step slots into the Get
  Started arc between "Verify & restore it" and "Clean up", completing the intended
  first upload → verify → restore → **sync** → **schedule** path: incremental `cargoship
  sync` (with `--dry-run`/`--checksum`/`--track-deletes`), scheduling via cron, when to
  graduate to an unattended ghostship fleet instead, and setting budget guardrails before
  leaving backups unattended. Previously `sync` was reference-only and scheduling appeared
  nowhere in the getting-started flow.

- **Live IAM minting for `ghostship init --mint` + `ghostship scuttle` (#613, slice 2).** `init`
  gains an opt-in `--mint`: it provisions the writer identity live via the AWS IAM SDK —
  creates the `cargoship-writer-<id>` user, attaches the write-only policy, creates an access
  key, writes it into the bundle's `aws-credentials` (0600), and runs the #529 access preflight.
  Fails closed: an existing user/policy is not clobbered. Default `init` still makes no AWS
  calls. New `cargoship ghostship scuttle <writer-id>` decommissions a writer — deletes its
  access keys, detaches + deletes the cargoship-managed policy, and deletes the user
  (idempotent; only the cargoship policy is deleted, other attached policies are left intact);
  `--purge-data s3://BUCKET/BASE --yes` also deletes that writer's `writers/<id>/` data and
  `fleet/<id>/` config. Completes #613 (adds the `aws-sdk-go-v2/service/iam` dependency).

### Changed
- **Fleet trust claims re-graded after a real-IAM smoke (#655).** The capability ledger's
  live-minting row moved **Beta → Verified**, and a new row records that the **write-only agent
  guarantee is now proven against real IAM** rather than inferred from the emitted policy JSON:
  with a minted key, `PutObject` on its own prefix and reading its own config are allowed, while
  GetObject-on-own-data, DeleteObject, bucket-wide ListBucket, cross-writer writes, DeleteBucket,
  and writing its own config prefix are all denied.
- **Corrected an invalid CLI example in the contributor instructions (#656).** `CLAUDE.md`
  documented `budget set --max-budget/--max-volume-gb`; neither flag exists (the real form is
  `budget set <project-id> --cost N --volume N`, plus `--global`). Added the fleet command block
  and a note that examples in that file are not drift-gated, so they must be checked against the
  generated `docs/gen/cli/` reference.
- **Trust/verification docs cover the fleet model (#631).** The integrity, security, and
  recovery pages (and root SECURITY.md) now document the fleet trust posture:
  write-only/delete-free per-writer IAM (no Delete, no Decrypt), signed config-over-S3 with
  keep-last-good and no silent scope-widening, the `fleet lock-status` immutability audit,
  whole-writer `restore --all` via a separate break-glass role, and the CMK-custody recovery
  SPOF. Previously these pages predated the fleet work and described only single-identity
  encryption/IAM.
- **Docs corrected for v0.32.0 fleet mode (#631).** The enterprise docs and roadmap no longer
  describe the old per-file, `archival_rules`-as-primary "autonomous agent" model or classify
  the fleet as removed/deferred: `docs/enterprise/ghost-ship.md` (intro, config example, and
  deployment now lead with `ghostship run` directory-sync + the `init` compose flow;
  `archival_rules` documented as advisory-only in sync mode), `docs/enterprise/index.md` (fleet
  overview + fleet-tutorial link), `docs/project/roadmap.md` (ghostship fleet + dashboard Fleet
  tab marked shipped in v0.32.0), and `docs/project/verification.md` (new "Fleet mode" capability
  ledger with test/E2E evidence). Refreshed the stale `v0.23.0` binary pins in
  `docs/start/install.md` to `v0.32.0`.

### Fixed
- **A healthy write-only fleet cycle no longer logs AccessDenied warnings (#657).** A successful
  `ghostship run` under the strict write-only identity emitted three permission failures per
  cycle — on every writer, forever — which made a working backup look broken and trained
  operators to ignore real warnings. Two causes, both fixed:
  - **Partial-manifest cleanup attempted a delete that was never needed.** The partial manifest
    is written only when `EnablePartialManifest` is set, but cleanup ran unconditionally. This
    was invisible for most identities (S3 `DeleteObject` on a missing key succeeds) and only
    surfaced as a 403 for a delete-free agent. Cleanup is now gated on the same condition that
    gates the write.
  - **Pricing fallback warned on every lookup.** Falling back to the static pricing table is
    designed, non-fatal behavior (a write-only agent has no `pricing:GetProducts` by design), so
    it now warns **once** per manager and logs at debug thereafter. The storage-price path also
    now **caches** its fallback like the request path already did, so a failing or unauthorized
    pricing API is no longer re-called on every single lookup.

## [0.32.0] - 2026-09-17

### Fixed
- **Alert configuration now persists and the notifier uses it (#630).** Previously
  `cargoship alerts configure`/`enable` mutated an in-memory config that was discarded on
  exit (`GetAlertConfig`/`UpdateAlertConfig` were stubs), and the Manager's notifier was
  frozen to all-channels-disabled defaults — so configured alerts delivered to nobody.
  Alert config now persists in the budget store (a new `alert_config` field on the ledger
  state, wired through both the local and S3 stores), and the notifier is (re)built from it
  at construction and on update. **Secrets are never written to disk** (SMTP password, Slack/
  webhook URLs stay `json:"-"`); they are sourced from the environment
  (`CARGOSHIP_SMTP_PASSWORD`, `CARGOSHIP_SLACK_WEBHOOK_URL`, `CARGOSHIP_WEBHOOK_URL`) at send
  time, matching how the fleet delivers credentials. (Periodic evaluation / fleet
  stale-writer alerting land next, with #615.)
- **Incremental sync re-uploaded unchanged files every cycle (#624).** `ComputeDelta`
  keyed the previous manifest by the full (source-prefixed) `FileEntry.Path` the scanner
  stores, but looked files up by the source-relative path `ScanLocalFiles` produces — an
  exact-match miss classified every unchanged file as *New*, so `cargoship sync`,
  `cargoship ghostship run`, and `cargoship upload --incremental` re-transferred the whole
  tree each run (and, with `--track-deletes`, spuriously reported everything deleted). Fixed
  by normalizing the manifest path to source-relative on the read side via a new
  `manifest.RelativeToSource` (also used to fix the twin miss in `pipeline.IncrementalScanner`);
  the stored absolute path and manifest format are unchanged, and `--track-deletes` still
  emits full paths for chain tombstones. Regression tests added in `pkg/manifest`,
  `pkg/pipeline`, and the ghostship E2E (a no-change cycle now uploads nothing).

### Added
- **End-to-end fleet onboarding tutorial (#631).** A new task-oriented guide,
  `docs/enterprise/fleet-tutorial.md` ("Stand up a ghostship fleet"), walks the full
  lifecycle: create the signing key → `ghostship init` a writer bundle → attach the
  write-only IAM identity → fill/validate/sign/upload the config → deploy → watch with
  `fleet status`/`monitor`/dashboard → verify the immutability backstop → add writers →
  change configs safely (version bump + scope-widening guard) → recover data → control-side
  retention. First slice of the #631 docs sweep (core getting-started, trust-page updates,
  and legacy pruning remain).
- **Dashboard "Fleet" tab (#615).** `cargoship dashboard s3://bucket/prefix` gains a 🚢 Fleet
  view alongside Inventory and Analyze: it reads every ghostship writer's heartbeat and shows
  each writer's age (time since last check-in), health, source count, running config version,
  and any stale-config/last error — refreshing on the normal dashboard tick. Purely read-only
  over `fleet.ListWriterStatuses`; the tab appears only with an S3 target (`--view fleet` opens
  on it). Completes the #615 observability arc's UI surface.
- **`cargoship ghostship init` writer bundles + a strict write-only IAM policy (#613).** A new
  `ghostship init s3://BUCKET/BASE --writer-id ID --public-key pub.pem` scaffolds a deployable,
  per-writer bundle — a **write-only** IAM policy, a signed-config skeleton, a `compose.yaml`
  that mounts AWS credentials as a **file (never env)**, the baked config-signing public key,
  and a README — with no AWS calls (attach the policy with your own tooling). The write-only
  policy (also available as `ghostship iam-policy --write-only`) grants `s3:PutObject` on the
  writer's own prefix, scoped `s3:ListBucket`, read-only `s3:GetObject` on its config, and
  `kms:GenerateDataKey` **without** `kms:Decrypt` — a compromised writer can neither read back,
  decrypt, nor delete any data. Trade-off: incremental sync degrades to a full re-scan each
  cycle (the previous manifest can't be re-read); a local manifest cache to restore incremental
  under write-only is future work. `WriterIAMPolicy` now takes a `WriterPolicyOptions` struct.
- **No silent scope-widening for pulled configs (#614, slice 3).** A validly-signed config
  pulled in `--config-url` mode is now refused if it **widens** what the writer reads or
  deletes — adding/broadening watch paths, flipping `recursive` on, adding includes, removing
  excludes, or enabling `delete_after_archive` — relative to the config it is replacing,
  **unless** it carries an authenticated `allow_scope_expansion: true`. A signature proves the
  operator authored the config, but expanding a fleet's footprint now takes a second, explicit,
  signed opt-in; otherwise the daemon keeps the last-good config and surfaces the refusal in its
  heartbeat (`config_error`). This completes the config-over-S3 trust arc (#614).
- **Config keep-last-good for ghostship pull mode (#614, slice 2b).** In `--config-url` mode
  the daemon now re-pulls, re-verifies, and re-validates its signed config **every cycle** and
  swaps only if it is a valid signed config. On any refresh failure — unreachable S3, unsigned,
  bad signature, or invalid config — it **keeps running the last-good config**, keeps backing
  up, and surfaces the failure in its heartbeat (`config_error`) while continuing to report the
  version it is actually running. A fleet therefore stays up on the last config it trusted
  rather than stopping or adopting a bad one, and a stale/rejected config is visible via
  `cargoship fleet status`.
- **Signed config-over-S3 pull for ghostship (#614, slice 2a).** `cargoship ghostship run`
  gains a third mode, `--config-url s3://BUCKET/BASE --public-key pub.pem --writer-id ID`:
  the agent pulls its config from a **separate control prefix** (`BASE/fleet/<id>/config.yaml`
  + `.sig`), verifies the ed25519 signature against the baked public key, and validates it
  before running — an unsigned, wrong-key, or tampered config is refused (fail-closed) and
  nothing is backed up. The control prefix is distinct from the `writers/<id>/` data prefix
  (different blast radius), and `cargoship ghostship iam-policy` now emits a **read-only**
  `s3:GetObject` grant on `fleet/<id>/*` so the delete-free writer can read — never write —
  its config. (Next: per-cycle re-pull with keep-last-good, then enforce no silent
  scope-widening.)
- **Signed fleet configs — signing primitives + `config_version` (#614, slice 1).** Groundwork
  for config-over-S3 trust: an operator can now sign a ghostship config with an ed25519 key and
  agents/tooling can verify it. `cargoship ghostship config-keygen` writes an ed25519 keypair
  (PEM; private 0600, never overwrites), `cargoship ghostship sign-config CONFIG --key priv.pem`
  validates then emits a detached signature sidecar (`CONFIG.sig`), and
  `cargoship ghostship validate-config --public-key pub.pem` verifies it (fail-closed: a bad,
  wrong-key, or tampered signature errors). Signing uses stdlib `crypto/ed25519` (no new
  dependency) and is separate from the GPG file-encryption keys. A new authenticated
  `version` field on the config travels inside the signed bytes, and each writer now reports
  the **config version it is running** in its heartbeat (`config_version`) so a bad rollout is
  visible fleet-wide. (Next: the daemon pulls + verifies its config from a `fleet/<id>/`
  control prefix with keep-last-good, then enforces no silent scope-widening.)
- **Fleet-bucket immutability audit + `cargoship fleet lock-status` (#616).** A new read-only
  control-side command audits whether a fleet bucket can resist a stolen delete-capable
  credential: **S3 Versioning**, **Object Lock** (enabled? mode + default retention, with a
  governance-bypass caveat), and a lifecycle **AbortIncompleteMultipartUpload** hygiene rule
  (the agent is delete-free and can't clean up failed uploads itself). It prints a
  findings table with an overall rollup + remediation, or `--json`; a check it can't complete
  (e.g. AccessDenied) is reported as `UNKNOWN` rather than failing the audit. Changes nothing
  on the bucket. Paired with a new operator guide covering **control-side retention** (why
  `dataset prune` runs off the control machine, not the agent), **lifecycle hygiene**, the
  **versioning + Object Lock backstop**, and the **CMK-custody recovery SPOF** (losing the
  fleet CMK = losing the data). Retention/deletion deliberately stays off the write-only
  agent; enabling Object Lock is guided setup, not agent code.
- **Stale-writer monitoring + `cargoship fleet monitor` (#630).** A new control-side
  `cargoship fleet monitor S3_URL` periodically reads every writer's heartbeat and fires a
  **stale-writer alert** (new `stale_writer` alert type) for any writer that hasn't checked
  in within `--threshold` (default 2h) — a down/stuck/offline agent can't report on itself,
  so this runs on the control machine, not the agent. Alerts go out through the same
  configured channels as budgets (webhook/Slack/email/CloudWatch, see `cargoship alerts`)
  and are de-duplicated per writer by the alert cooldown; each pass also evaluates budgets,
  so one monitor loop covers both fleet-freshness and budget alerting. With no channel
  configured it still logs the fleet state each pass. Runs on `--interval` (default 15m);
  `--once` does a single pass for cron. Completes the #615/#630 observability arc's
  write→read→alert path.
- **Fleet heartbeats + `cargoship fleet status` (#615).** Every `cargoship ghostship run`
  cycle now writes a small `writers/<id>/status.json` heartbeat (writer id, hostname, a
  per-boot instance id, cargoship version, and per-source result: OK, last error, last
  success, upload id, file/byte counts, sync type). The write is best-effort — a failed
  heartbeat is logged and never aborts the backup — and stays write-only (no read of the
  bucket), preserving the outbound-only, delete-free agent posture. A new control-side
  `cargoship fleet status S3_URL` reads every writer's heartbeat under a fleet prefix and
  shows each writer's age (time since last check-in), health, source count, and last error
  (`--json` for the raw records). It only needs bucket read/list — never an agent's write
  identity. This is slice 1 of the fleet observability arc; a stale-writer monitor/alert
  (#630) lands next.
- **Budget/volume caps now enforce before an upload (#629).** Previously the enforcement
  code existed but had no caller, so a configured cost budget or volume quota only *recorded
  and alerted* after the fact — nothing stopped a runaway upload. `cargoship upload`,
  `cargoship ghostship run`, and the fleet sync path now run a **pre-write cap gate**: if the
  cycle would exceed the configured volume quota (exact) or cost budget (best-effort via the
  pricing fallback), it aborts before any bytes move with a clear `VolumeQuotaExceededError`/
  `BudgetExceededError`. `ghostship run` keys caps per **writer id** (each agent bounded
  independently, no schema change). No-op when no cap is configured; `--ignore-budget`
  overrides for emergencies. (Alerting delivery — #630 — is reviewed and sequenced next: the
  alert channels are built but currently dormant.)
- **`cargoship restore --all` + disaster-recovery runbook (#617).** A new `--all` flag
  restores every file recorded in an upload's manifest in one command — whole-upload
  recovery without enumerating paths. This makes fleet disaster recovery a one-liner
  (`cargoship restore s3://…/writers/<id>/uploads/<uid> ./out --all`) needing only bucket
  read + the decryption key, not the box (or writer id) that wrote it. Documented as a DR
  runbook (`docs/enterprise/ghost-ship.md`) and proven end-to-end by
  `TestGhostshipRun_DisasterRecovery`. `--all` is standalone (rejects combining with
  `--hash`/`--file`/`--git-commit`/`--dvc-stage`).
- **Writer isolation (`--writer-id`, #520)** — opt-in per-agent isolation for a fleet
  sharing one bucket. `cargoship upload`/`sync` accept `--writer-id <name>` (or
  `CARGOSHIP_WRITER_ID`; `auto` derives a stable opaque per-host id), which folds a
  `writers/<id>/` segment into the S3 prefix so each writer's objects live under its
  own subtree and never collide — resolving the cross-writer/same-path overwrite. The
  manifest records `writer_id` (advisory attribution) with a `"writers"` format-feature
  marker; the format stays **2.2** (additive). Omitting the flag is byte-identical to the
  previous layout. `writer_id` is deliberately **not** bound into the manifest encryption
  scheme (CSH-SEC-004) so archive relocation (#335) still works. Backbone of the ghostship
  fleet epic (#604); cross-writer fleet enumeration lands with the fleet view (#615).
- **`cargoship ghostship iam-policy` (#613)** — emits the least-privilege, **delete-free**
  IAM policy for one fleet writer, scoped to `writers/<id>/` (reuses `--writer-id`).
  Grants only `s3:PutObject`/`GetObject`/`AbortMultipartUpload` on the writer's subtree +
  `s3:ListBucket` gated to that prefix, and — with `--kms-key-arn` — `kms:GenerateDataKey`
  and `kms:Decrypt` on that one key (both are required by AWS for SSE-KMS multipart
  uploads). No `s3:DeleteObject` and no cross-writer access, so a compromised writer can
  only append to its own prefix. Attach it to the IAM identity behind a ghostship agent or
  a cron'd `sync --writer-id`. First slice of the ghostship provisioning tooling (#604).
- **`cargoship ghostship validate-config` (#614)** — validates a ghostship config before
  deploy with real enum/range/glob checks and a warning when `delete_after_archive` is
  paired with a broad matcher (destructive + broad). With `--baseline PREV.yaml` it also
  reports how the config **widens watch scope** vs the deployed one (new/broadened watch
  paths, recursive flips, added includes, removed excludes, newly-enabled source deletion);
  `--strict` fails on warnings/widenings. Read-only, no AWS. The scope-widening check is the
  primitive the fleet's config-over-S3 pull will enforce (config signing + keep-last-good
  land with the daemon).
- **`cargoship ghostship run SOURCE_DIR S3_URL` (#604, engine convergence)** — an
  unattended, writer-isolated backup daemon that drives the **real incremental sync
  engine** (chunked archives, manifests, dataset versioning) on an interval — the same
  engine as `cargoship sync`, just scheduled and headless. Each cycle uploads only what
  changed since the previous manifest; `--writer-id` isolates objects under `writers/<id>/`;
  `--once` runs a single cycle (for cron). Outbound-only (no listeners), stops cleanly on
  SIGINT/SIGTERM. This is the daemon-mode convergence onto the shipping engine (the
  separate `pkg/launch` per-file wrapper is untouched and slated for retirement). Also
  fixed the stale hardcoded version string in the legacy `ghost-ship` binary to use
  `internal/version`.
- **`cargoship ghostship run --config box.yaml` (#604)** — config-file, multi-source mode
  for the backup daemon. One file per box lists several `watch_paths`, each backed up as its
  own writer-scoped incremental sync under `writers/<id>/` (per-source `storage_class`
  honored; writer id from `--writer-id` > config `writer_id` > `id` > env). Reuses the
  existing `GhostShipConfig` type, so `ghostship validate-config` and the scope-widening
  guard apply directly to what the daemon runs. `archival_rules` are now **optional** and
  **ignored in sync mode** (a warning is logged if present) — they belong to the legacy
  per-file model. The single-source flag form (`run SOURCE_DIR S3_URL`) is unchanged.
- **Writer-isolation round-trip on real S3 (#520/#604)** — a new `integration`-tagged
  round-trip (`TestWriterIsolationRoundTrip`) proves an upload scoped to `--writer-id`
  lands under `writers/<id>/uploads/` and restores byte-identical, exercising the same
  pipeline `ghostship run`/`sync` use. It runs against the emulator per-PR and against real
  S3 in the release/weekly real-AWS lane, and now surfaces as a **"Writer isolation"** line
  in the per-release verification report (without disturbing the fixed-corpus byte totals).
- **Ghostship end-to-end tests (emulator)** — the `ghostship` daemon is now exercised
  end-to-end through the real binary against the in-process S3 emulator (in the existing
  Quick Start E2E lane): a writer-scoped round-trip (`ghostship run --once --writer-id` →
  `restore`, byte-verified), the writer-scoped **incremental chain** (a later cycle finds
  the prior manifest under `writers/<id>/` and chains to it), and config-file multi-source
  runs. Closes the gap where fleet code was unit-tested but never round-tripped.

## [0.31.3] - 2026-09-15

**Dataset-versioning reaches the interactive TUI (#603).** Additive, backward-
compatible.

### Added
- **`dashboard` inventory shows dataset + version (#603).** The completed-uploads
  view gained **Dataset** and **Ver** columns, so you can see at a glance which
  uploads are versions of the same dataset (they share a `DatasetID`) and their
  order. Derived from the manifest's `DatasetID`/`VersionOrdinal`, with the
  chain-root fallback for legacy uploads; `cargoship dataset list` remains the
  collapsed per-dataset summary.
- **Version-aware `browse` (#603).** `cargoship browse --dataset-id ID
  --version N` (or `--as-of DATE`) opens the interactive browser on a specific
  historical version of a dataset, mirroring `restore --version/--as-of` — the
  `S3_URL` is then a bucket/prefix. Resolves to that version and browses its full
  effective view.

## [0.31.2] - 2026-09-15

**Data-completeness fix for the interactive browser.**

### Fixed
- **`browse` now shows the full dataset for an incremental sync (#603).** The
  interactive browser loaded a single manifest without following the
  `PreviousManifestID` chain, so browsing an incremental-sync upload listed only
  that version's delta — unchanged files carried in ancestor versions were
  invisible, and a browser-driven restore would miss them (the same class as the
  #552 restore bug, which `restore`/`verify` already fixed). `browse` now resolves
  the chain to the effective dataset, via a shared `loadEffectiveManifest` helper
  it uses in common with `restore` so the two can't diverge again.

## [0.31.1] - 2026-09-15

**Documentation, safety-guidance, and CI-gate follow-ups from an external
v0.31.0 re-review.** No archive-format or behavioral change beyond CLI help text
and a corrected (safety-relevant) storage-reclaim recommendation.

### Fixed
- **Incremental-sync storage-reclaim guidance corrected (archival safety).** The
  sync guide recommended an age-based S3 lifecycle *expiration* rule to clear old
  chunks — unsafe now that a retained version can reference objects from older
  versions (expiring by age can make a kept version unrestorable). It now directs
  users to reference-aware `dataset prune`, and limits S3 lifecycle to
  storage-class transitions.
- **`dataset` help no longer claims all subcommands are read-only** — `prune`
  performs destructive GC; the group help now says so. The mixed-mode `prune`
  refusal also explains the limitation and that the data remains restorable.

### Documentation
- **Manifest format version synchronized to 2.2 across the docs** (maturity,
  format spec/index/manifest, capability matrix, JSON Schema description) and a
  new doc-consistency guard asserts these "current format version" claims track
  `manifest.ManifestVersion`, so they can't drift again.
- **Capability-verification ledger now covers dataset versioning** (identity,
  chain resolution, tombstones, historical restore, diff, chain-aware delete,
  reference-aware prune), marked **Beta**.

## [0.31.0] - 2026-09-15

**Dataset versioning, plus two incremental-backup data-integrity fixes.**
Incremental `sync` already chained manifests; this release names that chain a
"dataset" and makes it first-class: browse versions, diff them, restore any
historical version by number or date, and garbage-collect old ones to bound
storage growth (`cargoship dataset list|versions|diff|prune`, version-aware
`restore --version/--as-of`). Versioning is entirely opt-in — a plain `upload` is
a standalone one-version dataset and users who never touch `dataset` see no
change. Manifest format is 2.2 (additive; older readers ignore the new fields).
Also fixes two ways an incremental-backup workflow could lose data: direct-upload
object clobber (#591) and a chain-unaware `delete` (#592).

### Added
- **Dataset versioning — garbage collection (#521, phase 3).** `cargoship dataset
  prune s3://… --dataset-id ID --keep-last N` reclaims storage by deleting old
  versions, keeping the newest N. It removes **only** objects that no kept version
  still references (mark-sweep by `S3Key`): the oldest kept version is first
  rewritten self-contained (compaction via the chain merge — original backed up to
  a `.pre-compact.bak` object and the rewrite verified) so pruned manifests can go
  without stranding it. `--dry-run` previews; deletion needs confirmation or
  `--force`; a version appearing mid-prune aborts before any delete. This bounds
  the otherwise unbounded growth of incremental `sync` chains. First cut:
  `--keep-last N` on chunked, unencrypted-manifest datasets (mixed-mode and
  encrypted chains are refused).
- **Dataset versioning — compare & version-aware restore (#521, phase 2).**
  `cargoship dataset diff s3://… --dataset-id ID --from V --to V` reports the
  files added/removed/modified between two versions (comparing their full
  effective views; `V` is a version number, `vN`, a `YYYY-MM-DD` date, or omitted
  for the latest). `restore` gains `--dataset-id` with `--version N` or `--as-of
  DATE`, so you can restore any historical version by number or date without
  hunting for its upload ID (`restore s3://bucket/prefix ./out --dataset-id ID
  --version 2`); it resolves to that version and restores its full dataset. Both
  build on the existing chain-merge, so restoring an older version yields exactly
  that version's state.
- **Dataset versioning — inspection (#521, phase 1).** Incremental `sync` already
  builds a version chain (`PreviousManifestID`); this names it and makes it
  browsable. Each manifest now records a `DatasetID` (the chain's stable identity —
  the root upload's ID, inherited by every version) and a 1-based
  `VersionOrdinal`. New read-only commands: `cargoship dataset list s3://…`
  (datasets under a prefix, with version count and head size) and `cargoship
  dataset versions s3://… --dataset-id ID` (a dataset's versions, newest first);
  both support `--json`. The fields are `omitempty` and inert — a plain `upload`
  is a standalone one-version dataset and users who never run `dataset` see no
  change; legacy manifests (no `DatasetID`) are handled by deriving the identity
  from the chain root. Manifest format bumped to 2.2 (`versioning` feature marker);
  older readers ignore the new fields. Versioning is entirely opt-in; comparison
  (`diff`) and garbage-collection (`prune`) land in later phases.

### Fixed
- **Direct-upload mode no longer clobbers objects across uploads (#591).** Direct
  uploads keyed objects at `<prefix>/<relpath>` with no per-upload segment, so two
  uploads of the same relative path to the same bucket/prefix — across hosts, or
  one host re-uploading a changed tree — wrote the same object key and the second
  silently overwrote the first, leaving the older upload unrestorable. Direct
  objects are now isolated under `<prefix>/uploads/<upload-id>/<relpath>`,
  matching the chunked path. Restore is unaffected (it resolves the manifest's
  recorded key; both old and new layouts resolve correctly), so existing archives
  keep restoring.
- **`delete` is now chain-aware and won't strand incremental versions (#592).**
  `cargoship delete <upload>` removed only that upload's own objects with no
  awareness of the `PreviousManifestID` chain, so deleting an ancestor of an
  incremental `sync` chain silently removed chunks that newer versions reference
  by `S3Key` (and the manifest their chain resolution walks), making those
  versions unrestorable. `delete` now enumerates the other uploads under the
  prefix (decryption-aware, so encrypted-manifest chains are covered) and refuses
  to delete an upload that a newer version chains through, listing the dependents;
  `--force` overrides. Standalone uploads and chain heads delete as before.

## [0.30.0] - 2026-09-14

**External security-audit remediation.** Closes the remaining findings from the
v0.29.0 security review (the contained fixes shipped in v0.29.1). Two changes are
compatibility-affecting and are why this is a minor bump: the observability
endpoints now refuse a public bind by default, and newly-written **encrypted**
manifests are cryptographically bound to their upload — an encrypted manifest
written by this release cannot be decrypted by an older binary (only the opt-in
`--encrypt-manifest` path; data chunks and unencrypted manifests are unaffected;
new code still reads older archives). `main` and `v*` tags are now protected by
strict repository rulesets and releases are cut through pull requests
(CSH-SEC-006; see CONTRIBUTING).

### Security
- **Observability endpoints refuse a public bind by default (CSH-SEC-007).**
  The pprof and Prometheus endpoints are unauthenticated; a non-loopback
  `--pprof-addr`/`--prometheus-addr` now fails fast with a clear message unless
  the operator passes `--allow-public-observability`. Defaults were already safe
  (pprof binds localhost, Prometheus is unset), so this only guards an explicit
  public address. External audit Low.
- **Bounded manifest and object reads (CSH-SEC-003).** Restore, deep verify, and
  manifest loading read whole S3 objects and decompressed gzip streams with no
  ceiling, so a hostile or corrupt archive/manifest could force an unbounded
  allocation (memory-exhaustion DoS, CWE-400/409). Reads are now capped: manifest
  objects and their decompressed JSON have finite limits; chunk/object reads are
  bounded to the manifest's declared size (validated against S3's reported
  ContentLength up front, then enforced on the read); and manifest entry counts
  have finite ceilings. Over-limit reads fail with an explicit "exceeds safety
  limit" error. External audit Medium.
- **Encrypted manifests are cryptographically bound to their upload (CSH-SEC-004).**
  Manifest encryption used sound primitives but bound the ciphertext to nothing
  (no KMS `EncryptionContext`, nil GCM AAD), so an attacker with S3 write could
  substitute another upload's legitimate encrypted manifest and it would decrypt
  cleanly (CWE-345). New encrypted manifests now bind the DEK and the GCM layer
  to the upload identity; decryption derives that identity from the location
  being read, so a substituted manifest from a different upload fails to decrypt.
  **Forward-incompatibility caveat:** an encrypted manifest written by this
  release cannot be decrypted by an older cargoship binary — this is inherent to
  binding and affects only the opt-in `--encrypt-manifest` path (data chunks and
  unencrypted manifests are unaffected). New code still reads older, unbound
  encrypted manifests (`binding_version` absent). External audit Medium.

## [0.29.1] - 2026-09-14

**Security hardening (contained fixes from an external review) plus
cross-platform correctness.** Three findings from a v0.29.0 security review are
fixed in place; the new macOS/Windows CI lane also caught two real Windows
restore bugs. The archive format is unchanged and fully compatible with v0.29.0.

### Security
- **Source-file reads are confined to the scan root (CSH-SEC-001).** The scanner
  validated a path at walk time but consumers reopened it by path later, so a
  path swapped to a symlink in between was followed — on a shared filesystem an
  attacker could redirect a read to an out-of-tree file (SSH key, creds) and have
  it streamed to S3. All source reads now open through an `os.Root` anchored at
  the source dir, refusing symlinks that escape it and rejecting a symlink at the
  leaf. External audit High.
- **Direct-upload mode now records per-file checksums (CSH-SEC-002).** Direct
  mode bypassed the archiver and produced no `FileEntry.Checksum`, silently
  dropping the integrity guarantee the CLI implies (checksums on by default).
  It now records each file's SHA-256, matching packed mode; `--no-file-checksums`
  remains the only way to opt out. External audit Medium.
- **Restore and verify now fail closed on a checksum algorithm they cannot
  recompute (CSH-SEC-005).** A manifest declaring an unrecognized
  `checksum_algorithm` (a future format, or a tampered manifest) previously
  caused restore to skip integrity verification silently and write the unchecked
  bytes, and caused `verify` to skip framed-chunk checks — an attacker could set
  the field to any unknown value to switch integrity checking off while still
  presenting plausible checksums. Restore now refuses such a file (unless
  verification is explicitly disabled), and `verify` reports the chunk
  Unverifiable rather than passed. External audit Low.

### Fixed
- **Windows restore correctness (surfaced by the new cross-platform CI).** Two
  path bugs affected restore on Windows: the extractor rejected absolute symlink
  targets with `filepath.IsAbs`, which missed Unix-absolute targets like
  `/etc/passwd` on Windows — now rejected regardless of path convention; and
  `restore --file` matched manifest paths using OS-native separators, so a
  backslash host could not match the archive's slash-separated paths — now
  matched on slashes. The archive format itself was already portable.
- **README round-trip example was broken.** `info`/`verify` require the
  `/uploads/<id>` suffix and `restore` takes `S3_URL OUTPUT_DIR` (no `--output`);
  the examples are corrected and now guarded in CI.

### Changed
- **CI now builds and runs `go test -short` on macOS and Windows** on every
  change, so cross-platform regressions are caught before release rather than by
  users.

## [0.29.0] - 2026-09-13

**Incremental-sync trust story, completed.** With the restore fix in v0.28.0
(#552), `verify` and deletions now also understand the `PreviousManifestID`
chain: verify validates the whole dataset of an incremental chain, and
`--track-deletes` finally persists deletions so a removed file is honored on
restore.

### Fixed
- **`verify` now validates the full dataset of an incremental sync (#554).** It
  previously validated only the latest (delta) manifest, under-reporting a
  chained incremental dataset. `verify` now follows the `PreviousManifestID`
  chain: it validates each version individually (the structural invariants hold
  per-manifest) and runs the summary + `--deep` checks against the merged
  full-dataset view. Deep file verification also now joins files to chunks by
  `S3Key` instead of `(shard_id, chunk_id)` — correct across a chain that unions
  chunks from multiple uploads (which reuse those ids), and strictly more correct
  for single manifests too (the format contract mandates the `s3_key` join).

### Added
- **`sync --track-deletes` now persists deletions and restore honors them (#555).**
  Incremental `sync` recorded deletions only for display; they never reached the
  manifest, so the chain-resolved restore of a later version still reconstructed a
  removed file. Deletions are now written to the manifest (`deleted_paths`) and the
  chain-merge (`ResolveEffective`) treats them as tombstones — a file deleted in a
  version is absent from the reconstructed dataset unless a still-newer version
  re-adds it. Default stays opt-in (`--track-deletes`, off): additive-backup by
  default, mirror semantics when enabled. No change for existing (full or
  non-tracked) uploads.

## [0.28.1] - 2026-09-13

**Access-check security fix.** Closes false negatives in the v0.28.0 bucket
access-control posture detection that could report a genuinely public bucket or
KMS key as "ok".

### Fixed
- **`access-check` no longer reports a genuinely public bucket/KMS key as "ok".**
  A focused security pass on the v0.28.0 access checks found false negatives in
  the policy-exposure detection: a **single-object** `Statement` (valid AWS
  grammar, not just arrays) failed to parse and was reported clean; **any**
  `Condition` — even a non-principal one like `aws:SecureTransport` — exempted a
  wildcard `Principal`; and `NotPrincipal` Allow statements (grant-to-everyone-
  except) were never inspected. The policy parser now normalizes single-object
  statements, treats an **unparseable** policy as `unknown` (never `ok`), only
  credits a wildcard as scoped when the `Condition` carries a principal-narrowing
  key (`aws:PrincipalOrgID`, `kms:ViaService`, …), and flags `NotPrincipal`
  Allow. Most impactful for the KMS key-policy check, which has no `IsPublic`
  backstop. The `ok` wording now notes cross-account grants aren't evaluated, and
  `upload --fail-on` help clarifies that `warn`/`critical` don't trip on
  unevaluated checks.

## [0.28.0] - 2026-09-13

**Access controls & an incremental-restore data-integrity fix.** Adds a
read-only bucket access-control posture report (standalone and as an upload
preflight), and fixes a bug where restoring the latest incremental `sync` could
silently omit unchanged files.

### Added
- **`cargoship access-check s3://bucket/prefix`** — a read-only report on the
  access-control posture of a target bucket: Block Public Access (bucket +
  account), wildcard-principal grants in the bucket policy and ACL, object
  ownership, and the scoping of the default SSE-KMS key policy. Each check
  degrades gracefully — a check the caller lacks permission for reports
  `unknown` with the IAM action it needs, and the rest still run. Report-only:
  exits 0 on findings, exits 1 only if the bucket is unreachable. `--format json`
  for machine output. Scoped to user/group access controls, not a general
  security audit. (#529)
- **`cargoship upload --check-access`** — runs the same posture report as a
  preflight before uploading. With `--fail-on <none|unknown|warn|critical>` it
  aborts the upload when the worst finding meets the threshold (e.g. refuse to
  write to a bucket whose policy is world-readable). (#529)

### Fixed
- **Incremental-sync restore no longer silently omits unchanged files.** An
  incremental `sync` uploads only changed files, so the newest manifest is a
  delta chained to its predecessor via `PreviousManifestID` — but restore read a
  single manifest and never followed the chain, so any file unchanged since an
  earlier version was unrestorable from the latest version. Restore now resolves
  the version chain into an effective full-dataset view (newest-wins per path,
  each file fetched from the chunk that stores it), fixing already-written
  incremental archives with no format change. `verify` chain-awareness is a
  tracked follow-up. (#552)

## [0.27.0] - 2026-09-12

**Upload efficiency.** Systematic profiling of a real-S3 upload (#522) found the
CargoShip-specific CPU cost concentrated in redundant hashing and streaming-pipe
overhead. This release closes those without weakening integrity: it drops two
redundant checksum passes and widens the internal pipe handoff.

### Changed
- **Dropped the redundant per-upload CRC32.** The AWS SDK computed a CRC32 over
  every upload on top of CargoShip's own SHA-256 integrity. The SDK's
  `RequestChecksumCalculation` is now `WhenRequired`, removing that ~5% of upload
  CPU. SHA-256 integrity is
  unchanged. (#522, #545)
- **Framed chunks no longer carry a redundant whole-object checksum.** A framed
  `.tar.zst` chunk's per-frame `FrameEntry.Checksum`es already tile the entire
  compressed object (a strict superset, including tar metadata), so the separate
  whole-object `ChunkEntry.Checksum` is no longer computed for framed chunks —
  removing a full SHA-256 pass over the compressed stream. `verify --deep`
  verifies a framed chunk via its frames. **Manifest contract:**
  `ChunkEntry.Checksum` is now **optional** — present for unframed chunks
  (object-level integrity), omitted for framed chunks (their frame checksums
  cover the object). External readers should treat an empty `checksum` on a
  framed chunk as "covered by frames," not "unverifiable." Unframed / plain-tar
  chunks are unchanged and still carry it. (#522, #548)
- **Widened the upload pipe's internal handoff from 32 KiB to 256 KiB.** The
  archiver→uploader stream copies data through a channel in fixed-size chunks;
  32 KiB incurred tens of thousands of channel sends, pool operations, and
  goroutine wakeups per multi-GB chunk. Widening to 256 KiB (still 256-slot
  backpressure over the 64 MiB window) measured ~25% higher pipe throughput and
  ~7.6× fewer allocations in isolation. No change to bytes or byte-exactness.
  (#522, #549)
- **Dependency updates.** aws-sdk group (17 updates, incl.
  `feature/s3/transfermanager` v0.3.9→v0.4.3), `klauspost/compress` 1.19.1→1.20.0
  (zstd byte path, validated byte-exact), gopenpgp/go-crypto, and CI action pins.
  (#534, #544, #532, #533)

## [0.26.0] - 2026-09-12

**Migrations, resume & dashboard.** Migrates the upload path off a deprecated AWS
SDK API, fixes resume accounting, and adds S3-backed dashboard views.

### Added
- **Dashboard: completed-uploads inventory + on-demand bucket analyze.** Passing
  an S3 target (`cargoship dashboard s3://bucket/prefix`) adds a 🗂️ Inventory view
  (completed uploads read from the manifests under the prefix) and a 🔎 Analyze
  view (an on-demand bucket cost/savings scan, triggered with `a`). Without a
  target the dashboard is unchanged. (#449)

### Changed
- **Migrated the upload path off the deprecated `feature/s3/manager` Uploader to
  `feature/s3/transfermanager`** across all five call sites. Resolves the SA1019
  deprecation warnings and unblocks the aws-sdk dependency group bump (#370).
  Behavior preserved: validated with the emulator integration + torture suites and
  a real-AWS multipart upload + byte-identical restore. transfermanager is pinned
  at v0.3.9 (pre-1.0). (#384)

### Fixed
- **Resume accounting.** Chunks skipped on resume are now counted in
  `ChunksSkipped` (previously miscounted as uploaded), and resuming no longer
  re-adds already-recorded files to the manifest (the builder now dedups by file
  identity). (#447)

## [0.25.0] - 2026-09-11

**Performance comparison & verified claims.** The competitor-comparison harness is
complete: CargoShip is now measured head-to-head against `s5cmd`, `rclone`, and
`tar+zstd+aws s3 cp`, and the "fastest / most cost-efficient" claims move from
Aspirational to **Verified — scoped to where the data supports them.**

### Added
- **Measured competitor comparison**, published in `docs/reference/benchmarks.md`
  with full provenance (tool versions, machine, OS, date). Competitor uploads are
  byte-verified (SHA-256 round-trip) and their server-side S3 request counts are
  read from CloudWatch (`pkg/s3metrics`) and priced with the same model as
  CargoShip's (`pkg/s3cost`). On many-small-file workloads CargoShip is fastest
  and cheapest — roughly 700× fewer S3 requests than one-object-per-file movers;
  on few-large-file workloads it is competitive. (#495)
- **Stated goal** in the README and ROADMAP: the fastest and most efficient — in
  both S3 operations and dollars — way to move data into and out of S3, without
  compromising trust. (#519)

### Changed
- The [capability matrix](docs/project/verification.md) marks fastest /
  most-cost-efficient **Verified for many-small-file workloads** (previously
  Aspirational), citing the measured run; competitive elsewhere — not a blanket
  claim. (#516)

### Fixed
- De-flaked `TestPipeline_TimeBreakdown`: it asserted a stage's share of
  wall-clock exceed a fixed threshold, but the pipeline stages run concurrently
  and the test data is tiny, so the ratio was scheduling noise. Now asserts the
  stable invariant that every stage did positive work. (#518)

## [0.24.5] - 2026-09-11

**Frameless already-compressed files.** A patch completing the large-file random
access work for already-compressed content, reported by the lith random-access
reader.

### Fixed
- **Already-compressed files (CRAM/BAM/BCF) were wrapped in a pointless zstd
  frame.** A `.cram` slipped past the already-compressed detector and was framed
  into `.tar.zst`, so a random-access reader had to decode a frame to read content
  zstd can't shrink. `.cram`/`.bam`/`.bcf` are now recognized as already
  compressed (by extension and, for CRAM, by magic bytes), and any large
  unknown-extension file whose first ~1 MiB barely compresses (<5%) is also stored
  frameless — served by a direct range GET with no decode. (#511)

### Documentation
- Documented that chunk packing preserves source (tree/sort) order as contiguous
  runs, so a tree-order reader stays within one chunk at a time. (#512)

## [0.24.4] - 2026-09-11

**Large-file random access.** A patch fixing the Format 2.1 frame index for large
files, reported by an external random-access reader (lith).

### Fixed
- **A large file was compressed into one giant, non-seekable zstd frame.** The
  framer cut frames only at file boundaries, so a single big file (e.g. a 3.5 GB
  CRAM) became one multi-GB frame. Because a zstd frame isn't seekable, a
  random-access reader had to fetch and decode the entire frame to read any byte,
  defeating the Format 2.1 random-access promise for exactly the files where it
  matters most. The archiver now cuts sub-frames *inside* a large file at
  `--frame-size`, so the file spans many independently-decodable ~`frame-size`
  frames and a byte range is served from only its covering frames. No manifest
  format change — the frame index already carries the offsets a reader needs — and
  restore is byte-identical (concatenated zstd frames decode the same). Validated
  on real S3: a 250 MB file now records 16 frames (previously ~1) and round-trips
  byte-identically. (#502)

## [0.24.3] - 2026-09-11

**Data-integrity release.** A sustained bug-hunt — a real 811K-file / 46 GB
`~/src` dog-food plus two adversarial audits — found and fixed a class of upload
paths that could silently lose or corrupt data. Every fix was reproduced and
re-validated on real S3, ships with a regression test, and the whole class is now
guarded in CI (the torture suite verifies by relative path and covers repeated
basenames, deduplication, and multi-batch uploads).

### Fixed
- **Data loss on chunked uploads over 1000 files.** Scan batches numbered their
  chunks locally, so `chunk-{id}` S3 keys collided across batches and later chunk
  objects overwrote earlier ones. Chunk IDs are now globally unique. (#468)
- **Silent corruption on the direct-upload path.** Objects were keyed by
  basename, so two files with the same name in different directories (e.g. two
  `README.md`) overwrote each other and restore returned the wrong bytes. Direct
  uploads now key by the path relative to the source root. (#480)
- **`--enable-dedup` made duplicates unrestorable.** Duplicate files were recorded
  with an empty S3 key, which aborted the whole restore. Their real location is
  now patched in after upload. (#481)
- **`--encrypt-manifest` uploads could not be verified, inspected, or restored.**
  `verify` looked for the wrong object and the decrypt path never decompressed the
  manifest. Both fixed; `balance`/`cost`/`delete`/`dvc` now read encrypted
  manifests too. (#474, #479)
- **`restore --file` failed for files with common basenames** (`__init__.py`,
  `index.js`): the resolver bailed on basename ambiguity before matching the full
  path. (#475)
- **`delete` orphaned direct-upload objects** (and `cost` undercounted them): both
  enumerated only chunk objects, which a direct upload has none of. (#487)
- **`balance` failed on mixed-compressibility uploads**, decoding plain `.tar`
  chunks by the manifest's top-level compression type. (#482)
- **`estimate` billed for upload data transfer** — S3 ingress is free. (#451)
- `ResolveObjectKey` is now idempotent when a bucket-strip exposes a scheme-like
  path segment. (#471)
- `verify` no longer warns "compressed size exceeds uncompressed size" for
  incompressible `.tar.zst` chunks (a small overhead is expected). (#491)

### Added
- **`archive_offset` is now recorded for every file in a chunked upload**,
  including plain `.tar` chunks, so a random-access reader can locate a file with
  a single ranged GET and no tar-header walk. (#492)
- The format spec documents that a chunk's identity is `(shard_id, id)` or
  `s3_key`, never `id` alone. (#494)

### Changed
- **Direct-upload heuristic prefers packing for many small files.** Measured on
  real S3, packing beats one-object-per-file on upload cost, restore speed, and
  request count; direct upload is now reserved for genuinely small file counts. (#466)
- **Selective restore downloads chunk groups concurrently** — a direct-upload
  restore is roughly 15× faster (1.2 → 18 MB/s in a 500-file measurement). (#472)
- Bumped the Substrate test emulator to v0.110.0.
- Removed the dead `pkg/resume/multipart.go` (superseded by chunk-level resume);
  hardened the release lane's verification-report attach to fail loudly instead of
  swallowing an upload error. (#448, #458)

_Development tooling (not shipped in the release binary): a CargoShip-only
speed + cost benchmark harness (`cmd/cargoship-bench`, reproducible corpora,
exact middleware-counted S3 request costs) and its methodology doc._

## [0.24.2] - 2026-09-10

**Restore the real-AWS verification lane.** No user-facing behavior change — this
patch fixes the CI/test issue that turned the per-release real-AWS verification
lane red for v0.24.0 and v0.24.1, so releases once again carry an attached,
green verification report.

### Fixed

- **Real-AWS verification lane failed on the CloudWatch metrics tests**
  ([#459](https://github.com/scttfrdmn/cargoship/issues/459)). The metrics
  integration tests routed the CloudWatch client at the in-process Substrate
  emulator, whose CloudWatch emulation doesn't implement the `rpc-v2-cbor`
  protocol current AWS SDKs use — so every call failed to deserialize once the
  SDK moved to CBOR. The tests now exercise **real** CloudWatch (gated on the
  real-AWS integration flag) and skip in the emulator-only lane; the CI role was
  granted least-privilege CloudWatch permissions. Filed
  [scttfrdmn/substrate#785](https://github.com/scttfrdmn/substrate/issues/785)
  for the missing emulator support. The upload/restore/verify data path was never
  affected.

## [0.24.1] - 2026-09-10

**Restore & verify correctness, found dog-fooding a real backup.** Backing up a
real, mixed-compressibility directory surfaced bugs that the homogeneous test
corpora never could — because a mixed upload produces both compressed
(`.tar.zst`) and plain (`.tar`) chunks under a single manifest, a case the
synthetic corpora didn't create.

### Fixed

- **Files in plain `.tar` chunks of a mixed upload were unrestorable**
  ([#452](https://github.com/scttfrdmn/cargoship/issues/452)). Restore and
  `verify --deep` chose the decompressor from the manifest's top-level
  `compression_type` ("zstd"), so they wrapped a zstd reader around a plain tar
  and recovered nothing. They now decode each chunk by its **key extension** —
  the authoritative per-chunk signal the format spec documents — falling back to
  the manifest type only for an extensionless key. Verified on real S3: a file
  that failed to restore now round-trips byte-identical.
- **`verify --deep` failed on multi-shard uploads**
  ([#455](https://github.com/scttfrdmn/cargoship/issues/455)). Chunk IDs are
  unique only within a shard, so a multi-prefix upload writes repeated
  `ChunkEntry.ID`s. Verify keyed on the ID alone — flagging bogus "duplicate
  chunk" errors and resolving files against the wrong chunk object. It now keys
  on the `(ShardID, ID)` composite. (Restore was already safe — it groups by the
  unique S3 key.)
- **`verify --deep` false "compressed size exceeds uncompressed" warnings**
  ([#453](https://github.com/scttfrdmn/cargoship/issues/453)). Since 0.24.0
  records the true compressed size, a plain `.tar` chunk's stored size
  legitimately exceeds its raw file-byte sum (tar headers + padding); this is no
  longer flagged for uncompressed chunks.

## [0.24.0] - 2026-09-10

**Trust & Verification.** This release is the outcome of a project-wide audit of
"advertised vs actually-wired": features that were simulated, unreachable, or
fabricated were either wired for real or removed, and two CI guards now keep them
from creeping back. It also introduces **manifest format 2.1** — frame-indexed
random access with per-frame content checksums — so a reader can fetch and verify
a single file's bytes without downloading the whole chunk. The entire byte path
is now covered by a byte-exact torture suite that has been run green against real
Amazon S3.

### Added

- **Format 2.1: frame-indexed random access**
  ([#436](https://github.com/scttfrdmn/cargoship/issues/436)). A new
  `--frame-size` flag (default 16MiB; `0` = single frame = the pre-2.1 layout)
  cuts a compressed chunk's zstd stream into independently-decodable frames at
  file boundaries and records a frame index (`ChunkEntry.frames`,
  `FileEntry.archive_offset`, `Manifest.format_features`). `cargoship restore
  --file` fetches and decodes just the covering frame via a ranged GET; `verify
  --deep` validates frame magic, tiling, and offsets; `cargoship info` prints
  `format_features`. Additive — 2.0 manifests still read.
- **Per-frame content checksums**
  ([#439](https://github.com/scttfrdmn/cargoship/issues/439)). Each frame carries
  the SHA-256 of its compressed bytes, so a random-access or mount reader can
  verify a ranged fetch **before** decoding rather than trusting a weak S3 ETag. A
  new content-integrity contract documents the whole-file / whole-object /
  per-frame hashes and their fallbacks.
- **Magika AI file-type detection is now wired into the scanner**
  ([#30](https://github.com/scttfrdmn/cargoship/issues/30)) — previously dormant;
  content-aware compression now benefits from it.
- **Real congestion control on the upload path**
  ([#424](https://github.com/scttfrdmn/cargoship/issues/424)). `--optimization` /
  `--congestion-control` (bbr, cubic, auto) drive a BBR-fed pacer; an S3 503
  SlowDown feeds back as a loss signal. Fabricated throughput metrics were
  deleted.
- **Resumable uploads**
  ([#119](https://github.com/scttfrdmn/cargoship/issues/119)). `cargoship resume
  <id>` and `upload --resume` reuse a prior run's upload ID to skip
  already-uploaded chunks.
- **Selectable byte-exact torture suite** (`make torture [RUN=<selector>]`) —
  round-trips across hostile paths, 1000-file sets, multipart, all shard
  strategies, congestion, resume, and frames; run green on the Substrate emulator
  and against real S3.

### Changed

- **Manifest format version 2.0 → 2.1** (additive; the reader stays
  version-tolerant and still parses older manifests). The vestigial 1.0 constant
  was retired.
- **`cargoship dashboard` rebuilt on real data**
  ([#435](https://github.com/scttfrdmn/cargoship/issues/435)) — a focused
  Overview / Costs / Uploads view over the local cost ledger and resume state,
  with honest empty states. The fabricated tabs and the `--mock-data` flag were
  removed.
- **`ChunkEntry.CompressedSize` now records the true compressed size**, not the
  uncompressed estimate, so `cargoship info` reports real space savings.
- **Removed the dead `agent` execution context** left over from the v0.20.0
  controller deletion; `local` and `repl` remain.

### Fixed

- **`cargoship sync` uploaded zero bytes** (silent data loss) — its pipeline
  config omitted the real S3 uploader
  ([#425](https://github.com/scttfrdmn/cargoship/issues/425)).
- **Compressed objects uploaded through the transporter were unreadable** by
  standard clients — the transporter never set `Content-Encoding`; a caller can
  now set it explicitly
  ([#353](https://github.com/scttfrdmn/cargoship/issues/353)).
- **lz4 round-trip broke under lz4 4.1.29** — a compressor was closed twice,
  emitting a second end-of-frame marker
  ([#397](https://github.com/scttfrdmn/cargoship/issues/397)).
- **An explicit per-object storage class is now honored** by the base transporter
  ([#352](https://github.com/scttfrdmn/cargoship/issues/352)).
- **The "Pre-built binaries" download commands in the install guide 404'd** — the
  documented asset names never matched goreleaser's output
  ([#406](https://github.com/scttfrdmn/cargoship/issues/406)).

### Removed

- Dead simulated subsystems: the `pkg/monitoring` package and the `performance`
  command ([#429](https://github.com/scttfrdmn/cargoship/issues/429)); the s3opt
  prefetch/ML surface
  ([#431](https://github.com/scttfrdmn/cargoship/issues/431)).

### Security

- Cleared the Go security-scanner findings in `go.mod` (go-git, x/crypto, grpc)
  ([#418](https://github.com/scttfrdmn/cargoship/issues/418)); rebuilt the
  container image on the Go 1.26.8 builder with a runtime `apk upgrade` to clear
  all HIGH image-scan findings
  ([#422](https://github.com/scttfrdmn/cargoship/issues/422)); plus a batch of
  Dependabot updates across the Go, Actions, and Python ecosystems.

### CI / quality

- Two guards keep the "advertised vs wired" gap from reopening: an **anti-theater
  ratchet** blocks new stub/fabricated-metric code
  ([#427](https://github.com/scttfrdmn/cargoship/issues/427)), and a
  **reachability guard** keeps simulated/roadmap packages (e.g. `pkg/multiregion`)
  off the CLI ([#428](https://github.com/scttfrdmn/cargoship/issues/428)).

## [0.23.0] - 2026-08-04

**Key Material & Contracts.** Two breaking changes, both closing a gap between
what CargoShip documented and what it did. `create keys` wrote an **unencrypted**
private key and defaulted its destination to `$TMPDIR` — plaintext key material
in a directory that, on the shared HPC systems CargoShip targets, is often a
cleanup-policy-governed shared filesystem. And every failure exited **`3`**, a
code in no documentation, so a caller could not distinguish a mistyped flag from a
transfer that genuinely failed.

The theme continues v0.22.0's: the interesting failures are in the guards, not the
features. A `--type` flag was accepted and ignored. A test leaked a private key
into `$TMPDIR` on every run. `goreleaser check` had never run in CI, so a
deprecated stanza sat in the release config across six releases — and the same
stanza had been publishing the **wrong software licence** the whole time. A perf
test asserted an ordering between two loops whose margin narrows to 4% under load,
so it failed in CI and never locally.

### Security

- **GPG private keys are now encrypted at rest, and no longer default to
  `$TMPDIR`** ([#399](https://github.com/scttfrdmn/cargoship/issues/399),
  [#398](https://github.com/scttfrdmn/cargoship/issues/398)). `KeyOpts.Passphrase`
  had been declared since the field was introduced but was **read nowhere in the
  repo** — `NewKeyPair` never called `Lock()`, so every private key
  `cargoship create keys` ever produced was plaintext PGP key material.
  Confirmed on a generated key (`IsLocked() == false`), not inferred from the
  code. `cargoship create keys` now prompts for a passphrase (or reads
  `CARGOSHIP_GPG_PASSPHRASE`) and refuses to generate an unprotected key without
  an explicit `--no-passphrase`. There is deliberately no `--passphrase` flag: a
  flag value lands in shell history, `ps` output, and CI logs.

  **If you generated a key pair with an earlier version, its private key is
  unencrypted.** No code change can retroactively protect a file already on
  disk. Note also that archives are encrypted to the *public* key, so a new key
  pair does not protect data already uploaded — anyone holding the old private
  key can still decrypt it. See
  [Rotating a key generated before v0.23.0](https://cargoship.app/guides/features/encryption#rotating-pre-v0230-keys)
  for the full procedure, including what rotation does and does not achieve.

- **Removed an unused plaintext private key from the repository.**
  `pkg/testdata/fakey-private.key` was a 2022 GopenPGP test fixture that nothing
  referenced; its only mention anywhere was a `.gitleaks.toml` entry allowlisting
  all of `pkg/testdata/` so the secret scanner would not flag it. That blanket
  suppression is now narrowed to specific paths, so a private key added to that
  tree in future fails the scan instead of being silently ignored. The fixture
  never protected real data, so its two 2022 commits are allowlisted by exact
  path rather than rewriting public history.

- **`postcss` 8.5.21 → 8.5.25** in `docs/` (GHSA-fxqj-rqcc-2cmp, moderate): an
  attacker-controlled `sourceMappingURL` can read arbitrary `.map` files when
  `from` is unset — an incomplete fix of GHSA-6g55-p6wh-862q. Development-scope
  and transitive via VitePress (`vitepress` → `vite`/`@vue/compiler-sfc`), so it
  affects the docs build only, never a shipped artifact. This clears the **last
  open Dependabot alert on the repository**; the count is now zero across all
  four ecosystems.

### Fixed
- **`TestPerformance_CompetitorComparison` no longer races two loops against each
  other** ([#383](https://github.com/scttfrdmn/cargoship/issues/383)). It asserted
  that basic round-robin out-throughputs CargoShip's region selection, comparing
  two single samples of millions of ops/sec from in-memory loops that both report
  `0.00ms` latency. The sides weren't even shaped alike — CargoShip's helper runs
  at concurrency 10 against a sequential loop — so the assertion required a
  1-goroutine loop to beat a 10-goroutine one. Measured across 30 rounds the
  ratio spanned 1.51x–10.34x idle and 1.04x–9.50x under load: true by a wide
  margin on an idle machine, by 4% on a busy one, which is why it failed in CI and
  full-suite runs but never in isolation. The ordering assertion is gone (the
  throughput floors, which catch real regressions, stay), and the overhead
  comparison moved to `BenchmarkBasicRoundRobinSelection` alongside the existing
  `BenchmarkRegionSelection`, where repeated samples make it meaningful: 1.73
  ns/op vs ~13 ns/op, stable to ±1%.

- **The Homebrew formula and Scoop manifest declared the wrong license.** Both
  said `MIT`; the project is Apache-2.0 (`LICENSE`). Every published formula has
  carried the wrong value, including the tap as it stands today — it will correct
  itself on the next release. No code change, but a licensing statement is not a
  cosmetic field.

- **`.goreleaser.yml` is now validated on every PR**
  ([#381](https://github.com/scttfrdmn/cargoship/issues/381)). `release.yml` pins
  goreleaser to `~> v2`, so an upstream minor release can remove a property that
  only warns today — and with no lane running `goreleaser check`, the first sign
  would have been a **failed release on an already-pushed tag**. A deprecated
  `brews:` sat in the config across six releases for exactly that reason. The new
  check distinguishes a deprecation (schedulable; allowlisted with an issue and a
  reason) from a hard config error (always fatal), so accepting one is a
  reviewable edit rather than a silence.

- **Exit codes now follow the documented `0`/`1`/`2` convention**
  ([#401](https://github.com/scttfrdmn/cargoship/issues/401)). Every failure —
  runtime error, unknown flag, missing required flag, wrong argument count — used
  to exit **`3`**, a code that appears in no documentation and gave callers no way
  to tell a malformed command line from a command that ran and failed. Now `1`
  means it ran and failed, `2` means the invocation was wrong, so a retry loop can
  treat `2` as fatal. Documented in
  [Exit codes](https://cargoship.app/reference/exit-codes).

  `verify` previously reached its documented `1` only by calling `os.Exit(1)`
  mid-command, which skipped `PersistentPostRun` and so left the CPU profile file
  unclosed under `--profile`. It now returns normally and cleanup runs.

  `cargoship create <unknown>` returned the entire multi-line usage block as an
  error *message*, which the logger emitted as one quoted line; it now reports the
  unknown subcommand in one line and exits `2`.

  **Breaking for scripts that check for `3`** — check `1` and `2` instead.

- **`cargoship create keys --type x25519` silently produced an RSA key.** The
  `--type` flag was registered, documented, and completion-enabled, but never
  copied into `KeyOpts`, so the key type was always the `rsa` default. Found
  while fixing [#399](https://github.com/scttfrdmn/cargoship/issues/399); a flag
  that is accepted and ignored is worse than one that is rejected.
- **The `pkg/gpg` test suite leaked a private key into `$TMPDIR` on every run**
  ([#398](https://github.com/scttfrdmn/cargoship/issues/398)).
  `TestNewKeyFilesWithPair` passed `""` as the destination, which returned an
  untracked `os.MkdirTemp` that nothing cleaned up — 16 had accumulated on one
  machine. Now uses `t.TempDir()`.

- **Git provenance in the manifest could describe the wrong repository.**
  `pkg/manifest.gitRun` invoked `git -C <dir>` with the process environment
  inherited unchanged, but `GIT_DIR`/`GIT_WORK_TREE`/`GIT_INDEX_FILE` **override
  `-C`** — and git exports them to everything it spawns. So running CargoShip
  from a git hook, an alias, or `git bisect run` recorded the commit, branch, tag
  and dirty flag of whatever repository git had exported, not the directory being
  archived. The manifest is a trust artifact, so a plausible-but-wrong commit is
  worse than an absent one: it looks authoritative. `gitRun` now strips the eight
  location-overriding `GIT_*` variables so `-C` alone decides.
  Found the hard way — the same defect in `pkg/manifest/git_test.go` and
  `internal/audit/tarloop_test.go` meant that running the suite under the
  pre-commit hook (which is a hook, so `GIT_DIR` is set) had the test helper's
  `git init`/`git commit` operate on the **real checkout**, landing a stray
  "initial commit" and flipping `core.bare`. Both test helpers now filter the
  environment too. Regression test included: two temp repos, `GIT_DIR` aimed at
  the decoy, asserting the archived directory wins — it fails against the
  unfixed `gitRun` by reporting the decoy's SHA.
- **Nested modules no longer break on a root dependency bump.** The modules under
  `examples/library-usage/` and `benchmarks/` `replace` the root module, so their
  `// indirect` pins have to track root `go.mod` — but Dependabot watches only
  `/` for gomod, so it never updates them. Bumping `klauspost/compress`,
  `prometheus/client_golang`, or the aws-sdk group left four example modules
  unresolvable. New `scripts/ci/check-nested-modules.sh`, wired into the test
  workflow, checks this directly and names the directories to `go mod tidy`.
  Previously the only lane that noticed was **govulncheck**, which surfaced it as
  `loading packages: err: … go: updates to go.mod needed` — a vulnerability check
  failing for a reason unrelated to vulnerabilities, on modules containing no
  product code, on exactly the dependency PRs where a red X is most likely to be
  dismissed as noise. Also tidied a pre-existing stale `require` in
  `benchmarks/cargohold/go.mod` (it pinned `cargoship v0.6.0` under a `replace`
  that made the version meaningless).

### Changed

- **`cargoship create keys` writes to the current directory by default**, not an
  auto-generated temp dir ([#399](https://github.com/scttfrdmn/cargoship/issues/399)).
  **Breaking** for anyone parsing the logged path instead of passing
  `--destination`. `$TMPDIR` was the wrong default twice over: it held plaintext
  key material, and on the shared HPC systems CargoShip targets it is often a
  shared filesystem with an undocumented cleanup policy that can delete the key
  out from under its owner. The command also now refuses to overwrite an existing
  `private.key`/`public.key` rather than replacing it silently, since a replaced
  private key is unrecoverable.

- **Dependency bumps from the first working Dependabot run** ([#366](https://github.com/scttfrdmn/cargoship/issues/366)
  fixed a config that had been invalid since July 2025, so this is the first
  batch of configured version updates this repo has ever received). Merged after
  auditing each: `golang.org/x/sync` 0.21.0 → 0.22.0, `klauspost/cpuid/v2`
  2.3.0 → 2.4.0, `go.yaml.in/yaml/v3` 3.0.4 → 3.0.5, `ncruces/go-strftime`
  0.1.9 → 1.0.0, `olekukonko/errors` (pseudo-version) → 1.3.0,
  `prometheus/common` 0.48.0 → 0.70.1, `prometheus/client_golang` 1.19.0 →
  1.24.1, `klauspost/compress` 1.18.0 → 1.19.1, `charmbracelet/colorprofile`
  0.3.1 → 0.4.3. The two major bumps (`go-strftime`, `olekukonko/errors`) are
  transitive-only with zero direct imports, so neither crosses an API we call.
- **`charmbracelet/x/cellbuf` 0.0.13 → 0.0.15**, required *with* the
  `colorprofile` bump rather than independently: colorprofile 0.4.3 drags
  `x/ansi` 0.9.3 → 0.11.6, which changed the `ansi.Style` API (`Italic()` gained
  a parameter, `SlowBlink`/`DoubleUnderline`/`CurlyUnderline` moved), and
  cellbuf 0.0.13 does not compile against it. Bumping colorprofile alone fails
  the build in seven CI lanes. Verified beyond compiling: the TUI tests pass and
  styled `--help` output still renders.
- **The aws-sdk group, unblocked by holding one module back**
  ([#384](https://github.com/scttfrdmn/cargoship/issues/384), unblocks
  [#370](https://github.com/scttfrdmn/cargoship/pull/370)). Nineteen of the
  twenty modules move — notably `service/s3` 1.97.3 → 1.106.0, `config` 1.29.17 →
  1.32.31, `credentials` 1.17.70 → 1.19.30, `service/sts` 1.34.0 → 1.45.0,
  `service/pricing` 1.34.5 → 1.44.3, `aws-sdk-go-v2` 1.41.5 → 1.43.3 and
  `smithy-go` 1.24.2 → 1.27.6. **`feature/s3/manager` stays at v1.17.82**, now
  pinned explicitly in both `go.mod` and `.github/dependabot.yml`.
  v1.22.35 is where AWS annotated the Uploader API `Deprecated: superceded by
  feature/s3/transfermanager`, which becomes 11 blocking `SA1019` findings in
  `pkg/aws/s3` and `pkg/pipeline` — the upload path, where a silent behaviour
  change corrupts archives rather than failing loudly. Measured both ways:
  golangci-lint reports 11 issues with the bump and 0 without, so the breakage is
  purely version-triggered.
  Holding one module rather than the whole group means the security-relevant
  `service/s3`/`credentials`/`smithy-go` updates ship now instead of waiting on a
  migration. The tradeoff is explicit: this pairs `manager` v1.17.82 (which
  declares `service/s3` v1.82.0) against v1.106.0, a combination AWS does not
  test. Validated rather than assumed — full build, `go vet` under all five build
  tags, 0 lint issues, govulncheck clean, `-short` suite, all 43 integration
  suites, the e2e lane, and the race detector on both affected packages.
  The migration itself remains open as #384, and deliberately so: the successor
  is **pre-1.0 (v0.3.9)** and has no `BufferProvider` equivalent for the 64 MB
  pool from Issue #34 Phase 2.2, so it needs real-AWS round-trip validation.

## [0.22.0] - 2026-08-03

**Container Hygiene.** Every finding in this release came from outside: an
external security re-review of v0.21.0 (CSH-021/022/023) plus Dependabot's own
alert feed. Nothing here is a new feature — it is the supply chain and the
release pipeline, which is where the last three releases kept finding that the
*checks themselves* were the weak part. Three of the five items are cases where
an automated guard existed and was quietly doing nothing: an EOL base image no
scanner flags, a Dependabot config invalid for a year, and a signature verified
only after publication.

### Security

- **Three HIGH Python advisories fixed in `dvc-cargoship`** by raising floors in
  `constraint-dependencies` and re-locking: `cryptography` 49.0.0 → 50.0.0,
  `aiohttp` 3.14.1 → 3.14.3, `gitpython` 3.1.56 → 3.1.57. Also clears three
  mediums picked up along the way.
  - `cryptography` GHSA-g6cj-pr64-35w5 — PKCS#7 `EnvelopedData` decryption leaks
    a Bleichenbacher oracle through distinguishable errors and timing.
  - `aiohttp` GHSA-cq5v-8q36-5273 — out-of-bounds heap read in the C HTTP
    response parser's error path on a malformed chunked response; plus request
    smuggling via WebSocket upgrade (GHSA-mfx4-hv73-q22v) and compressed frames
    accepted without negotiated `permessage-deflate` (GHSA-mq44-7p77-q5h7).
  - `gitpython` GHSA-3f7w-8rr8-f37f — unguarded git-option forwarding in
    `IndexFile.checkout()` and `TagReference.create()`; plus a denylist that
    omitted `--add-file`/`--add-virtual-file` (GHSA-539m-9xh6-q6rr). This is the
    **third** round of the same bug class in as many months, which is the
    argument for the floor: without it the resolver walks straight back onto a
    vulnerable version.
  - Worth recording that **Trivy would not have caught any of these.** Its
    HIGH/CRITICAL gate on `dvc-cargoship/uv.lock` reports only a long-known
    diskcache MEDIUM, with a DB refreshed the same day — verified it parses all
    112 packages and reads the right versions, so this is advisory-DB lag, not a
    scan misconfiguration. The Dependabot alerts are what surfaced them, which is
    a concrete argument for keeping both mechanisms rather than treating the
    blocking one as sufficient.
- **Container hygiene: the deployment images ran on an end-of-support base, and
  three more container artifacts sat outside every CI lane.** From an external
  security re-review of v0.21.0 (CSH-021). No exploitable CVE was identified;
  these are hardening and drift fixes. (#358)
  - **All three runtimes moved from `alpine:3.18` (end of support) to
    `alpine:3.24`, digest-pinned**, as is the `golang:1.26-alpine` builder. Worth
    stating plainly, because it is the counter-intuitive part: **a vulnerability
    scan cannot detect this defect.** `alpine:3.18` scans with *zero*
    HIGH/CRITICAL findings even with `--ignore-unfixed` off. End-of-support is a
    support-date fact, not a CVE-count fact — the danger is that future CVEs never
    get patched. The new image scans therefore set `TRIVY_EXIT_ON_EOL`, which is
    the check that actually catches it.
  - **`Dockerfile.synology`, `docker-compose.synology.yml` and
    `docker-compose.qnap.yml` are deleted from the repository root.** All three
    were unreferenced by any Makefile target, script, doc or workflow, dated to a
    single 2025 commit, and still carried every defect #348 removed from
    `docker/` — including the `golang:1.23-alpine` builder that cannot build a
    `go >= 1.26.0` module. #348 missed them because it audited the `docker/`
    directory rather than enumerating container artifacts by pattern. A CI step
    now enumerates by pattern (`git ls-files | grep -iE 'Dockerfile|compose'`) and
    fails on any outside `docker/`, since the workflow's `docker/**` path filter
    means such a file triggers no build at all.
  - **Diagnostic tools removed from the astrapi and QNAP runtimes** — `tcpdump`,
    `iftop`, `htop`, `netcat-openbsd`. A ghost ship is an outbound-only archival
    agent; a packet sniffer in it is worth more to an attacker who lands inside
    the container than to an operator, who can attach a throwaway toolbox
    container or `apk add` at debug time. (`nc` still resolves — `/usr/bin/nc` is
    a busybox symlink in Alpine's base image, so this removes the full-featured
    implementation, not the applet.)
  - **`network_mode: host` removed from `docker-compose.astrapi.yml`.** The
    comment defending it argued the ghost ship listens on nothing, which answers
    the wrong question: the risk is not inbound but what a compromised container
    can reach *out* to. Host networking puts it on the NAS's loopback, exposing
    admin UIs and other containers' debug endpoints. The claimed throughput
    benefit does not survive scrutiny for outbound HTTPS to S3.
  - **The three built images are now scanned with Trivy** (`scan-type: image`,
    HIGH/CRITICAL, blocking). `security.yml` only ever scanned the source tree in
    `fs`/`config` mode, which cannot see OS packages inside an image — which is
    how the EOL base survived unnoticed.
  - **Dependabot's docker ecosystem pointed at `/`, where no Dockerfile lives**,
    so it watched nothing; it now points at `/docker`. That is part of why Alpine
    3.18 survived, and it is what makes digest pinning sustainable rather than
    freezing.
- **The Semgrep SAST job ran a floating container image; it is now
  digest-pinned.** From the external security re-review of v0.21.0 (CSH-022,
  Low). `security.yml` declared `image: semgrep/semgrep` with no tag at all —
  i.e. `:latest` — so whatever the registry served that morning ran in a job with
  the repository checked out. Every *action* in this repo is already SHA-pinned;
  this was the one image the runner pulled on our behalf, and therefore the one
  supply-chain input that pinning did not cover. (#359)
  - Pinned to the **multi-arch index digest** so it resolves on amd64 and arm64
    runners, with the version in a trailing comment, matching the convention used
    for actions. The comment is documentation and not a constraint: verified that
    `semgrep/semgrep:1.100.0@sha256:bdf7013b…` runs **1.171.0**, because Docker
    resolves the digest and ignores the tag. A `:tag@sha256:` form would have
    implied the tag was enforced when it is not.
  - **This pins the engine, not the ruleset.** `--config=auto` fetches rules from
    the Semgrep registry at scan time, so findings can still change between runs
    without the pin moving. Worth stating rather than claiming a reproducibility
    the change does not deliver.
  - No behaviour change: the pinned digest is what `:latest` resolved to when it
    was taken, and the engine scans cleanly from it.

- **Dependabot's config had been invalid since July 2025, so no configured
  dependency update had ever run.** An invalid `security:` group (`dependency-type:
  "all"`, `update-types: ["security"]` — neither is legal for a group) made
  Dependabot **reject the entire file**, and it rejects all of it or none of it.
  None of the three declared ecosystems (`gomod`, `github-actions`, `docker`) ever
  produced a version-update PR. (#366)
  - Found while fixing #358: changing the docker `directory:` caused Dependabot to
    re-parse the file for the first time in a year. It only validates on change, so
    a config that had never worked was indistinguishable from one that did.
  - Security PRs kept arriving throughout, which is what disguised it — those come
    from a **separate mechanism** that works with an unparseable config and ignores
    `groups:` entirely. Every Dependabot PR this repo has received was a security
    update, in ecosystems and directories the config does not even declare. **No
    `github-actions` PR has ever existed**, which is consistent with the Node 20
    action debt in #305/#307 having to be cleared by hand and with the floating
    `semgrep/semgrep` image never being flagged.
  - Removed rather than corrected: `security` is not an update-type, so the group
    was a no-op in intent as well as in syntax.

- **Releases were published *before* their provenance was verified; the release
  is now assembled as a draft, verified, and only then promoted.** From the
  external security re-review of v0.21.0 (CSH-023, Low). The signature check
  #349 added ran after `goreleaser release` had already made the artifacts
  public, so a broken provenance chain could only be reported retroactively —
  a strange property for a check whose purpose is to prevent shipping
  unverifiable artifacts. (#360)
  - **The verification step now downloads the assets back from the draft**
    instead of checking the local `dist/` directory. Verifying `dist/` proves the
    signing step worked; it does *not* prove the uploaded bytes are the same
    bytes. A truncated or mis-mapped upload would pass a `dist/`-only check and
    still hand users an artifact that fails `cosign verify-blob`. Round-tripping
    through the API closes that gap, and it is only possible while the release is
    a draft.
  - `sha256sum --check --ignore-missing` skips the signature bundle, which is not
    itself listed in `checksums.txt` — but it would just as happily skip
    *everything* and still exit 0 if a rename ever desynchronised the names. The
    step now counts verified digests against the line count of `checksums.txt`
    and fails on a mismatch.
  - **`packages: write` removed from the workflow's permissions.** Nothing in
    this release publishes to a package registry: `.goreleaser.yml` has no
    `dockers:`/`kos:`/`nfpms:` stanza, and the Homebrew tap and Scoop bucket push
    to separate repositories with their own PATs. Least privilege matters more
    than usual here, because the same permission block argues for *widening*
    scope with `id-token: write` — an argument only as strong as the claim that
    everything else in the list is justified.
  - Two assumptions about goreleaser were checked rather than trusted, and both
    were **wrong**; the first design was built on them and discarded. There is no
    `goreleaser publish` or `goreleaser continue` subcommand — `goreleaser
    publish --help` prints the *release* help, because the root command falls
    through, exactly as it does for a nonsense subcommand. And
    `release.skip_upload: true` does not make a second `release` run leave the
    GitHub release alone: verified with a dummy token, the log shows `skipped
    http upload` and then `release creation failed … POST /repos/…/releases`,
    i.e. it skips only the **assets** and still creates or replaces the release.
    With `mode: replace` that would have deleted and re-uploaded the assets whose
    signature was just verified — turning a safety measure into the thing that
    breaks the release.
  - The Homebrew tap and Scoop bucket therefore still publish in the draft run.
    That is safe because a formula is correct independently of draft state: it
    pins `releases/download/<tag>/…` URLs and the tag is fixed before the
    workflow starts, so those URLs simply begin resolving on promotion. The
    failure mode is a brief 404 for anyone running `brew install` inside the
    verification window — and if verification fails, a formula pointing at a
    release that was never published is a far better outcome than the previous
    behaviour, where the artifacts themselves were already public.
  - **Honest limit:** the draft → verify → promote sequence cannot be exercised
    without actually publishing a release, so it gets its first real run on the
    next release tag. Every part testable in isolation was tested.

## [0.21.0] - 2026-08-03

**Dead Surface & Provenance.** Removes the last abandoned duplicate in
`pkg/launch`, repairs the Docker deployment images (none of which CI had ever
built), and makes releases verifiable: `checksums.txt` is now signed with cosign
keyless and every archive ships an SPDX SBOM.

### Added

- **Releases are signed, and ship an SBOM.** `checksums.txt` is now signed with
  **cosign keyless signing** (OIDC), and each archive gets an SPDX SBOM from syft.
  Verification is documented in
  [SECURITY.md](SECURITY.md#verifying-a-release). (#349)
  - `checksums.txt` on its own proved neither origin nor much else: it is
    published by the same job, over the same channel, as the artifacts it attests,
    so whoever could alter one could alter both. It answered "did this download
    corrupt?", not "did the CargoShip project build this?" The signature binds it
    to the release workflow's own identity, and since every artifact's SHA-256 is
    *in* that file, **one signature covers the whole release** — verified: the
    signed `checksums.txt` covers all 10 artifacts (5 archives + 5 SBOMs).
  - **Keyless, so there is no private key to leak or rotate.** cosign trades the
    workflow's short-lived OIDC token for a Fulcio certificate and logs the
    signature in Rekor. This requires adding `id-token: write` to `release.yml` —
    a deliberate permissions widening, called out in a comment there. The token is
    job-scoped, expires in minutes, and grants no repository write access; the
    alternative, a long-lived key in a secret, proves only possession rather than
    provenance.
  - **cosign v3 removed `--output-signature` and `--output-certificate`**, so the
    widely-copied goreleaser recipe for this no longer works. The Sigstore
    *bundle* (`checksums.txt.sigstore.json`) is now the keyless output format —
    one file carrying signature, certificate and transparency-log proof.
  - **The release job verifies its own output** with the same command SECURITY.md
    gives users, then re-checks the digests. A signature nobody has verified is an
    assumption; this catches a wrong identity or issuer string immediately rather
    than via a user who cannot verify a release.
  - SBOMs are generated before checksums, so they are covered by the signature
    too. 124 Go modules catalogued per archive — directly useful for answering
    "was this release affected?" when a transitive CVE lands.

### Removed

- **BREAKING: `pkg/launch`'s abandoned agent surface is gone** — `Agent`,
  `LocalArchiver`, `FileWatcher` and `AstrapiLauncher`, along with `AgentConfig`,
  `AgentStatus`, `AgentState`, `ArchiveJob`, `ArchiveConfig`, `HealthConfig`,
  `ArchivalTask`, `FileEvent`, `LaunchRequest`, `LaunchResponse` and
  `ResourceUsage`. `deadcode` reported **57 unreachable functions across four of
  the package's five files**, reachable from no `cmd/` entry point. (#347)
  - This is the **sixth abandoned duplicate**, after #308, #311, #316, #325 and
    #340. `Agent` and `AstrapiLauncher` were each a parallel implementation of
    what `GhostShip` does — watch paths, archive to S3 — sitting beside the one
    that actually runs. `cmd/ghost-ship` calls `NewGhostShip`, never `NewAgent`.
  - **A leaked OS handle on the only path that ships.** `NewGhostShip`
    constructed an `fsnotify` watcher, assigned it, and never read the field
    again — holding an inotify/kqueue handle plus a 1000-element channel for the
    process lifetime while `GhostShip` discovered files by polling on
    `ScanInterval` instead. Both the field and the construction are gone;
    `github.com/fsnotify/fsnotify` drops to an indirect dependency.
  - `GhostShip.GetJobs` is removed. It became unreachable in **#340** — the
    deleted controller was its only caller — and was the sole dead function in
    `ghost_ship.go`.
  - `TestResults` and `NetworkUtilization` are **kept** and moved to a new
    `types.go` with `WatchPath` and `JobState`. They were declared beside the
    astrapi launcher but are built directly by `cmd/cargoship-test`, so only the
    launcher's methods were ever dead.
  - **Autonomous archival is deferred, not retired.** `GhostShip` and
    `cmd/ghost-ship` stay, and this is the surface a future revival builds on —
    which is why the deletion came with the first tests `GhostShip` has ever had,
    rather than leaving the surviving code at 0% while the dead code was the
    tested part. They cover rule matching, brace expansion, candidate scanning,
    config defaulting and status derivation: the logic that decides what gets
    uploaded and, with `DeleteAfterArchive`, what gets removed afterwards.
    Package coverage goes 0% → 29% on a floor of 12.

### Fixed

- **The Docker deployment images build again, and CI now proves it.** All three
  images in `docker/` were unbuildable and none of them had ever been built by
  CI, which is why the rot went unnoticed. (#348)
  - **Every Dockerfile pinned `golang:1.23-alpine` while `go.mod` requires
    `go >= 1.26.0`**, so all three failed at `go build` with
    `running go 1.23.12; GOTOOLCHAIN=local`. A routine toolchain bump had
    silently broken every deployment artifact.
  - **A metrics endpoint that has never existed.** All three Dockerfiles carried
    `EXPOSE 9090` and `HEALTHCHECK curl -f http://localhost:9090/health`, and the
    compose file a `:8080/health` probe. `ghost-ship` binds no port and serves no
    HTTP — so the healthcheck could only ever fail, marking the container
    unhealthy after `retries` and sending anyone debugging it hunting for a
    regression in an endpoint that was never implemented. `curl` is dropped from
    the runtime images with it, as is `inotify-tools` — that was for the
    `FileWatcher` deleted in #347.
  - **`Dockerfile.ghost-ship` could not start at all**: it copied the binary into
    `/root`, which is mode 0700 owned by root, then switched to `USER cargoship`
    (uid 1000). `WORKDIR` moves to `/opt/cargoship`, which the image now chowns.
  - **The compose file discarded every flag it passed.** Its `command:` re-named
    the binary as the first argument, and Go's `flag` package stops parsing at
    the first non-flag argument — so `-config` and `-log-level` were silently
    ignored and the ship sailed on built-in defaults. It also mounted AWS
    credentials at `/root/.aws`, unreadable by uid 1000, and named
    `/etc/cargoship/config.yaml` where the volume mounts `ghost_ship.yaml`.
  - **Seven `CARGOSHIP_*` environment variables read by no code in the repo**
    (`METRICS_ENABLED`, `NETWORK_OPTIMIZE`, `BBR`, `CUBIC`, `PREDICTIVE_MODE`,
    `MAX_CONNECTIONS`, `BUFFER_SIZE`) are gone from the compose file; those
    settings belong under `optimization_config` in the mounted YAML. The
    `prometheus` and `grafana` services go too — they scraped the phantom
    endpoint and bind-mounted a `prometheus.yml` and `grafana-dashboards/` that
    are not in this repo.
  - **`docker/development/` is deleted.** Its compose stack built
    `Dockerfile.test-data-generator` and `Dockerfile.integration-tests`, neither
    of which exists; mounted four missing paths; and its Prometheus config still
    scraped `localstack:4566` after that service was renamed. Integration tests
    run against the in-process Substrate emulator and need no containers.
    `scripts/test-suite.sh` and `scripts/validate-setup.sh` go with it — the
    latter already failed, requiring `pkg/launch/agent.go`, deleted in #347.
  - **`make docker-build` ran `docker build -t cargoship:latest .`** against a
    root `Dockerfile` that does not exist. It now builds all three real images,
    and `docker-scan` scans them.
  - **New `.dockerignore`**, an allowlist. The build context was **667 MB** —
    `.git` 304 MB, `docs/node_modules` 98 MB, a stale 98 MB binary in `bin/` —
    all transferred to the daemon on every build. It is now 4 MB of Go source.
  - **The QNAP guide told you to mount credentials where the container cannot
    read them.** `docs/enterprise/qnap.md` used `-v ~/.aws:/root/.aws:ro`, but the
    image runs as uid 1000 and `/root` is mode 0700 owned by root — verified
    directly: uid 1000 reads `/home/cargoship/.aws/credentials` and cannot read
    `/root/.aws/credentials`. The mount is present and silently unreadable, so the
    SDK just reports no credentials. It also told you to `scp
    docker/nas-config.yaml`, which does not exist; it now points at the shipped
    `configs/astrapi/ghost-ship-production.yaml` template. Two troubleshooting
    rows added, including one for the metrics endpoint people go looking for.
  - **New blocking `docker-build` workflow.** It builds all three images, then
    *runs* each one: a build proves the Go compiles, but only starting the
    container catches the `/root` permission and config-path defects above. Each
    image must reach the archival loop and shut down gracefully on `SIGTERM`, and
    the job fails if any image reintroduces a `HEALTHCHECK` or an `EXPOSE`, or if
    the build context exceeds 64 MB.
- **The integration harness no longer shells out with unquoted paths**, so a
  `TMPDIR` containing a space (or any shell metacharacter) runs the suite instead
  of failing 13 tests in `cmd/cargoship/cmd`. `CreateArchive`, `ExtractArchive`
  and the corrupted-archive test each built a command *string* and handed it to
  `sh -c`, so the shell word-split the path — `tar: could not chdir to
  '/Volumes/External'`. All three now use explicit argv, with an `os.Pipe` for
  the two zstd formats that genuinely pipeline; the other six were being handed
  to a shell for no reason. Test-only; no product code and no behaviour under
  test changes. (#351)
  - The corrupted-archive case was the one that mattered beyond convenience: it
    asserts only that extraction returns *an* error, so a path-quoting failure
    satisfied the assertion for the wrong reason.

## [0.20.0] - 2026-08-03

**Attack surface reduction.** An external security audit rated the *repository*
D / 4.5 while rating the *shipped CLI* B− / 7.2, on the strength of one finding:
an HTTP service that executed arbitrary commands with no authentication at all.
Eight findings were reported; all eight held on verification, and the audit's
central mitigating claim — that the controller code did not ship — turned out to
be wrong. The released CLI imported `pkg/controller` directly, so the
authentication bypass was reachable from the release artifact. Three further
defects the audit did not report were found in the same code.

The response was deletion, not hardening. The subsystem was unfinished
scaffolding — eight empty handler bodies, four "Implementation would" comments,
connection handlers that logged and returned — so there was no defined behavior
to secure; hardening it would have produced a well-guarded stub. Everything
network-facing goes: `cargoship controller`, `cargoship webui`, the
`cargoship-launch` agent, `pkg/controller`, `pkg/launch/central_controller.go`,
and the ghost ship's outbound WebSocket client. Three direct dependencies leave
with them. CargoShip now has **no network-facing authentication surface**: it
accepts no remote commands and dials nothing outside AWS.

This is the fifth abandoned duplicate found in this repo, after #308, #311, #316
and #325, and by far the most expensive — the audit's worst finding is what
leaving one in the tree eventually costs. `pkg/launch` has been added to the
`deadcode` filter.

The one finding that reached users is fixed rather than deleted: `restore` and
`extract` checked destination containment lexically, which stops a hostile
*path* but not a hostile *destination*, so a pre-existing symlink in the
destination directory was followed. Both now write through `os.Root` and refuse
symlinked parents. `pkg/manifest` had traversal tests but not one symlink test,
which is why this survived #282; each new test was watched failing against the
pre-fix tree.

**Breaking:** two shipped subcommands and several exported `pkg/launch`
identifiers are gone. Ghost ships are unaffected — they were built to archive
autonomously and never required a controller.

### Removed

- **BREAKING: the distributed controller subsystem is gone** — `cargoship
  controller`, `cargoship webui`, the `cargoship-launch` agent binary, the
  `cargoship-launch`/`controller`/`launch-server` commands, `pkg/controller`, and
  `pkg/launch/central_controller.go`. An external security audit found
  unauthenticated remote command execution in `cmd/launch-server` and an
  authentication bypass in `pkg/controller`; the subsystem was removed rather than
  hardened. (#340)
  - **It shipped.** The audit judged `pkg/controller` dormant because
    `cmd/controller` used `pkg/launch` instead — but the released CLI imported
    `pkg/controller` directly, from `NewControllerCmd()` and `webuiCmd` in
    `root.go`. `controller` and `webui` both appeared in `cargoship --help`, so
    the auth bypass was reachable from the release artifact. `cmd/launch-server`,
    which carried the RCE, was never built by anything and was in no release.
  - **Hardening it would have secured nothing.** It was unfinished scaffolding:
    eight empty handler bodies, four "Implementation would" comments, connection
    handlers that logged and returned. There was no defined behavior to secure.
  - Three defects the audit did not report died with it: the agent auth token was
    logged in cleartext at two sites (against this repo's own standing rule), the
    bearer-token comparison was not constant-time, and an empty configured token
    disabled auth for every REST route — a fail-open default, latent only because
    both entry points rejected a blank token.
  - **This is the fifth abandoned duplicate** in this repo, after #308, #311, #316
    and #325, and by far the most expensive. `pkg/launch` has been added to the
    `deadcode` filter; `pkg/pipeline`'s absence from that filter is exactly why
    #325 stayed invisible.
  - A **live defect** the audit did not mention, fixed here too: the `controller`
    execution context (`pkg/context`) is applied by the shipped CLI at every
    startup, and would have filtered the command set down to a command that no
    longer exists. A stale cached context now self-heals with a warning.
  - Three direct dependencies go with it: `github.com/golang-jwt/jwt/v5`,
    `github.com/gorilla/mux` and `github.com/gorilla/websocket` were used by
    nothing else, so this is a real supply-chain reduction as well as an
    attack-surface one.
  - **The agent's outbound half went too.** Deleting the server left
    `pkg/launch/controller.go` — a live WebSocket *client*. A ghost ship with
    `controller_url` set still dialed out, sent `Authorization: Bearer <token>`,
    and dispatched `job_assign`, `job_cancel`, `config_update` and `shutdown` from
    whatever answered. Nothing in the project served that endpoint anymore, so the
    only reachable peer was one an attacker stood up; removing the server without
    the client would have left the inbound command path intact and undocumented.
  - **Ghost ships are unaffected** — they were built to archive autonomously and
    never required a controller. `controller_url`, `auth_token` and `tls_config`
    are no longer read at all, nor is `CARGOSHIP_TLS_INSECURE`, which relaxed
    certificate checks on that connection alone. The previously documented
    `CARGOSHIP_AGENT_*`, `CARGOSHIP_CONTROLLER_URL`, `CARGOSHIP_WATCH_PATHS` and
    `CARGOSHIP_DESTINATION` variables were read only by `cargoship-launch` and
    likewise have no effect.
  - `launch.AgentConfig` and `launch.GhostShipConfig` lose their `ControllerURL`,
    `AuthToken` and `TLSConfig` fields, and `launch.TLSConfig`,
    `launch.ControllerConnection`, `launch.MessageType` and the `MsgType*`
    constants are gone — a breaking change for anyone importing `pkg/launch`
    directly. `launch.NewAgent` no longer requires a controller URL or auth token,
    so a config that only watches paths is now valid.

### Fixed

- **`restore` and `extract` no longer write through a symlink in the destination**
  (#341). Both checked containment lexically — `filepath.Join` then a
  `strings.HasPrefix` against the destination — which stops a hostile *path*
  (`../evil`, fixed in #282) but cannot see a hostile *destination*. If the
  destination directory already contained `cache -> /elsewhere`, the entry
  `cache/config.txt` passed every check and the OS followed the link, writing
  outside the destination and truncating whatever it found. (CWE-59)
  - Every write now goes through an `os.Root` opened on the destination, so each
    path component is re-validated at open time. This replaces the check-then-write
    `os.Lstat` walk originally planned: that pattern is racy by construction — it
    can confirm a parent is a real directory and have it swapped for a symlink
    before the write lands. `os.Root` closes the race rather than narrowing it, and
    is portable across every target goreleaser builds.
  - `os.Root` alone was not sufficient. It refuses a symlink leaving the root, but
    one pointing to another path *inside* it is still followed, so
    `dest/cache -> real` silently diverted `cache/config.txt` into `real/`. Parent
    components are now walked one at a time and any symlink refused, so a restored
    path means what it says. In `pkg/extraction` that also closes a two-entry
    archive attack needing no pre-existing state: plant `link -> real` (a legal
    relative symlink), then write `link/payload.txt`.
  - A refused file is counted in `RestoreStats.Failed`, which the CLI already turns
    into a non-zero exit (#336) — so a withheld file cannot read as a clean restore.
  - **The test gap is the finding.** `pkg/manifest` had traversal tests but not one
    symlink test, which is why this survived #282. Added: symlinked parent,
    symlinked leaf, and in-root symlinked parent, across both storage layouts;
    the `pkg/extraction` equivalents plus the planted-symlink case; and an
    end-to-end test driving the real binary, which asserts the exit code as well
    as containment. Each was watched failing against the pre-fix tree. Controls
    that pin the ordinary path — a pre-existing *real* directory in the
    destination must stay writable — accompany each, so a fix that simply refused
    everything could not pass.


- **`SECURITY.md` no longer advertises a version that has not shipped for six
  releases** (#342). Its supported-versions table claimed `0.13.x` while 0.19.0
  was current, telling users a version they were not running was the supported one
  — in the one table in the repo where being wrong is itself a security problem.
  Corrected to `0.19.x`, and `scripts/ci/check-doc-versions.sh` now gates it as a
  fifth check, so it cannot drift again. The check targets the *minor* line, so a
  patch release does not require editing the file.
  - The doc-consistency workflow's path filter did not include
    `internal/version/version.txt`, so a release that bumped only the canonical
    version would have skipped this gate at exactly the moment the tables went
    stale. Added.

### Security

- **The gitleaks binary is now checksum-verified before it runs** (#342). The
  secret-scanning job piped `curl` straight into `tar`, executing whatever the URL
  served — a tampered release asset or a MITM would have run in CI with repository
  access, inside the job whose purpose is to catch leaked secrets. The tarball's
  SHA-256 is now pinned and checked before extraction, keeping the deliberate
  choice of the MIT-licensed binary over the wrapper action, which requires a paid
  license for organizations. The pinned digest was cross-checked against the
  release's own published `checksums.txt` rather than a single local download.
  Auditing the rest of CI found no other unverified download.

## [0.19.0] - 2026-08-03

**Assurance depth.** An external review scored the project 8.9/10 and asked for
depth rather than breadth: prove the promises already made instead of adding new
ones. The work was meant to be verification — qualify an overstated maturity
label, pin each recent defect with a fixture, and check that archives written by
*older releases* still read. The last of those found four live data defects in
`restore`, which is why this is a release and not a test-only chore.

The mechanism is the point. Every other test in the repo writes and reads with
the same build, which proves self-consistency — not the backward readability
archival users depend on. Reading archives produced by real v0.14.0–v0.18.0
binaries broke that symmetry, and the asymmetry is what exposed the bugs: a
prefixed chunked archive that could not be restored at all, a copied archive
whose `verify --deep` certified bytes it never read, `restore` exiting 0 when
every file failed, and a truncated entry landing on disk as a short file with a
success exit code.

All four had passing tests beforehand. Each passed **vacuously**, for a different
reason — a fixture that set no prefix, an e2e that restored by basename, a
partially-tolerant API whose `err == nil` was read as success, and an `io.Copy`
that cannot distinguish a truncated tar entry from EOF. The lesson carried
forward from #308/#311/#325 holds: a test not watched failing against the broken
code is not known to test anything.

Two are severe for a backup tool. A green exit code on a total restore failure is
what deletes someone's only copy, since restore is overwhelmingly scripted; and
an integrity check that reports a copy as intact while reading the original is
the one thing such a check must never do.

No archive-format change. Archives written by every release from v0.14.0 onward
restore identically — now with a committed corpus that says so on every CI run.

### Added

- **Cross-version archive readability tests** — the format spec promises manifest
  v2.0 with v1.0 still readable, and the maturity page tells users their archives
  do not become unreadable on upgrade. Every other test in the repo writes and
  reads with the same build, which proves self-consistency, not the backward
  readability archival users actually depend on. `tests/e2e/crossversion_test.go`
  now serves committed archive fixtures back from the emulator and restores them
  with current code, asserting byte-identity. (#322)
  - Fixtures are captured from **actual released binaries** (v0.14.0 through
    v0.18.0, both the direct and chunked layouts) via
    `scripts/gen-archive-fixtures.sh`, not reconstructed by the current writer. A
    reconstruction shares today's bugs and would pass vacuously; generating from
    the real binary is the only reason this test can catch a format regression.
  - Each fixture records the file paths **verbatim from the old binary's own
    manifest** rather than deriving them. Releases through v0.18.0 record an
    absolute source path, so the recorded string looks odd committed to a repo —
    but `restore --file` matches against it, and deriving it would bake today's
    assumption about path shape into the test whose purpose is to notice when
    that shape changes.
  - v0.14.0/v0.15.0 chunked archives are marked writer-corrupt: those releases
    shipped #275 (unflushed final zstd frame), so the last file in every chunk is
    genuinely truncated in the stored object and no reader could return it. They
    are kept and tested under a different, stronger assertion — that current code
    refuses to hand back a file which looks complete and is not. This independent
    rediscovery of #275 from real binaries is what surfaced #337 and #336 below.

### Fixed

- **A copied, replicated, or renamed archive read from its original location.**
  Every restore and verify path resolved objects against the bucket recorded
  *inside* the manifest at upload time, never the bucket the manifest was just
  read out of — so `cargoship restore s3://archive-copy/…` loaded the manifest
  from `archive-copy` and then fetched every chunk from the original bucket,
  silently, having been handed a bucket it ignored. The 404 is the benign case:
  the dangerous one is a `verify --deep` that reports the copy as intact while
  never touching a byte of it, which is the one thing an integrity check must not
  do. `SelectiveExtractor` and `DeepVerifier` now take a `SetBucket` override, and
  every command wires the bucket it parsed from the user's URL. Omitting the
  override keeps the manifest's own bucket, so embedders are unaffected. `browse`
  also picked up the #336 exit-code fix, which it had missed. (#335)
- **Restoring any prefixed chunked archive by exact path failed outright** with
  `glacier pre-flight check failed: ... HeadObject ... 404`. Manifests record
  `S3Key` relative to `manifest.Prefix`, and the download path resolved it
  through `ResolveObjectKey` while the Glacier pre-flight `HeadObject` used the
  raw value — so the pre-flight 404'd on an object that was present and
  accessible. Both paths now resolve through one helper. Two independent reasons
  the existing tests missed this: the unit fixture set no `Prefix` at all, and
  the e2e quickstart restores by basename, which made the pre-flight check
  vacuous rather than passing. `ChunkKeysForPaths` also resolved targets with
  exact match while `BatchRestore` uses basename/suffix fallback (#228), so the
  two disagreed about which chunks a restore would even touch. (#334)
- **`restore` exited 0 when every requested file failed.** `BatchRestore` is
  deliberately partially tolerant — it counts a per-file failure and continues
  rather than aborting — so `err == nil` even on total failure, and the command
  printed `✅ Restore complete!` above `Files failed: 2`. This is the worst
  failure mode the tool has: restore is overwhelmingly scripted
  (`cargoship restore … && rm -rf ./local`), so a green exit code on an empty
  restore is what deletes someone's only copy. The exit code now agrees with the
  numbers printed beside it, and a partial restore is an error too. (#336)
- **A truncated archive restored as a silently-incomplete file with a success
  exit code.** The unverified extract path used `io.Copy`, for which a tar entry
  cut short mid-stream is indistinguishable from EOF: it returns nil having
  written short. It now uses `io.CopyN` bounded by the manifest's declared size,
  reports the shortfall, and removes the partial file — an absent file is a
  correct, loud outcome; a short one that looks complete is not. This is the path
  taken when no per-file checksum was recorded, which is precisely the case for
  archives written before #270 — and v0.14.0/v0.15.0, which carry the #275
  truncation bug, are exactly those. The archives most likely to be truncated
  took the one path that could not notice. (#337)

### Removed

- **The dead shard subsystem** — `ShardCoordinator`, `ShardPipeline`,
  `ShardProgressRenderer`, and `CalculateIntelligentShardCount` — 1,504 lines of
  non-test code with no production caller, plus the 3,353 lines of tests and two
  benchmark files that exercised only it. This was the fourth abandoned duplicate
  of the same shape as #308 and #311, and the reason v0.18.0's flags looked
  implemented but weren't: it was the only code in the repo that honored a
  compression level, so the flags pointed at an implementation nothing reached.
  With `--compression-level` now handled by the live archiver (#316), the
  subsystem held no remaining capability. (#325)
  - `ShardProgressRenderer` was assessed for salvage rather than assumed dead,
    since it is the per-shard TUI `--interactive` would need. It is not
    salvageable as-is: it takes a `*ShardCoordinator`, reads a per-shard stats
    breakdown the live `Progress` struct does not have, and calls
    `Pause()`/`Resume()`/`IsPaused()`, which exist nowhere outside the deleted
    code. Driving it from the live pipeline means building per-shard progress and
    pause/resume first — a feature, not a salvage. `--interactive` stays hidden
    until that exists.
  - `pkg/pipeline`'s coverage floor drops 57 → 56 in `.coverage-baseline`. The
    deleted code carried more test lines than implementation lines, so removing
    it lowers the package ratio without making anything less tested; the reason
    is recorded in the baseline file. The weekly dead-code audit over
    `pkg/pipeline` goes from 132 findings to 87 — the 45 this subsystem
    contributed. The remainder is a pre-existing backlog of unreachable
    accessors on live types, which is a separate question.
- **`scripts/integration-test.sh`** — 332 lines built entirely around LocalStack
  and port 4566, with no caller anywhere and last touched before the migration to
  the in-process Substrate emulator. It documented a test setup that no longer
  exists. This completes the LocalStack cleanup begun in v0.18.0, which removed
  the stale references from the live pre-commit gates. (#325)

### Changed

- **"Stable" on the maturity page is now defined rather than implied.** It read
  as "battle-tested in production for years," which is not what it meant and not
  what the record supports — v0.16.1 and v0.17.0 fixed a last-file truncation and
  a path traversal in paths labelled stable. It now states what it does mean: the
  interface and format are intended for continued use and are protected by
  release-gating verification against real S3, not that a commercial SLA or long
  production history exists. Beta and experimental are defined too. The published
  verification reports are also listed in one table with direct asset URLs and
  linked from the two places the byte-identity claim is actually made, so a reader
  wanting proof no longer has to open a release and scroll through its assets. A
  new check in `scripts/ci/check-doc-versions.sh` fails if a release lands without
  a row. Also corrected an overstatement found while doing this: `integrity.md`
  said the real-AWS lane runs on merge to main. It does not, and deliberately so —
  it needs real credentials and mutates a shared bucket, so it runs weekly, on
  release tags, and on dispatch. (#320)

### Testing & CI

- **A committed fixture per v0.16/v0.17 defect, each verified against the
  pre-fix code.** All nine were audited; seven were already pinned behaviorally
  and were confirmed to fail by actually reverting the fix, not assumed. The two
  that were not covered now are. Nil-slice manifests had lived only inside a fuzz
  differential with no named test — the new one asserts the **raw JSON** carries
  arrays, which matters because a round trip through `Manifest` hides the
  violation (`null` and `[]` both unmarshal to an empty-reading slice). (#321)
  - #311 gets a *structural* guard rather than a behavioral one, because it was a
    duplicate extraction loop: no test of the shared extractor could have caught
    it, since the vulnerable code never called the shared extractor. What made it
    invisible was that a new tar loop could appear without the containment
    question being re-asked. `internal/audit/tarloop_test.go` inventories every
    non-test `tar.NewReader` site with the reason each is safe and fails on an
    unlisted one — verified against the pre-fix tree, where it flags the exact
    file that carried the traversal. A second test rejects stale entries so the
    allowlist cannot overstate its coverage.
- **The `performance` and `benchmark` test suites did not compile**, and had not
  for an unknown length of time. No CI lane set either tag, and absence of a
  signal reads exactly like success. `performance` called helpers defined only
  behind `//go:build integration` — two tags that are never set together, so the
  caller could never see the callee; those helpers moved to a file tagged
  `integration || performance`. `benchmark` called `Options()` on an `interface{}`
  field that has no methods. Both are repaired, and
  `scripts/ci/check-build-tags.sh` now runs `go vet` for every custom tag as a CI
  job. The tag list is **derived** from `//go:build` lines rather than hardcoded,
  so a new tag is covered the moment it appears — a hardcoded list would rot the
  same way these files did. It immediately found a third unbuilt tag the issue had
  not mentioned (`benchmarks`, plural, distinct from `benchmark`). These suites
  need real credentials to *run*, so the check only compiles them; compiling is
  the part that was regressing. This is the build-tag analogue of the
  #308/#311/#325 duplicate-drift pattern: code nothing compiles stops tracking
  reality. (#329)

## [0.18.0] - 2026-08-02

**CLI contract honesty.** An external review flagged that `cargoship upload`
advertised behavioral controls that never reached the pipeline. Verifying it
found the scope wider than reported — five flags across two commands, plus a
config-file path that rejected its own default.

The stakes are what make this a release rather than a cleanup: a rejected flag
is an inconvenience, but an accepted flag that silently does nothing means a
user who ran `--compression-level 19` for cold archival believed they got it and
did not. The published guides taught these flags, so following the
documentation produced silent non-compliance.

The root cause was not forgetfulness. The flags were wired to a **fourth
abandoned duplicate implementation** — a complete second sharded-upload
subsystem in `pkg/pipeline` with no production caller, which was the only code
in the repo that honored a compression level. Same mechanism as #308 and #311:
a second copy stops being called, stops being reviewed, and silently misses
every fix the live copy receives. The dead-code audit that would have caught it
did not cover `pkg/pipeline`; it does now. The subsystem's own removal is
tracked in #325.

Every test added here was verified to fail against the pre-fix code, by
stashing the fix and watching it go red. Asserting coverage without that step
is how the previous duplicates stayed invisible: the old tests checked that
`--shard-strategy` *defaulted to* `hash`, which passed whether or not the flag
did anything.

No archive-format change; existing archives restore identically.

### Fixed

- **`upload` and `sync` accepted five flags that had no effect.** The CLI parsed
  them, printed some of them back, and then dropped them before the pipeline ran.
  A user who passed `--compression-level 19` for a cold archive got the automatic
  level instead, with nothing to indicate otherwise — following the published
  guides produced silent non-compliance. All five now do what they say. (#316)
  - `--compression-level` is an **override**: an explicitly passed value pins
    every chunk to that level and turns off content-aware per-chunk selection
    (#105/#30). Omitting the flag keeps the automatic behavior — the flag's
    default is *not* forwarded, because doing so would have pinned every existing
    user's uploads to level 3. Levels outside the pre-built encoder tiers (1/3/6/9)
    now get their own encoder rather than silently falling back to 3. Note that
    Go's zstd exposes four internal levels, so 1–22 collapses into four bands;
    the effective setting is printed at upload start.
  - `--shard-strategy` now implements all of its advertised values. `hash` hashes
    the chunk's file identities, `size` picks the least-loaded shard by bytes,
    `type` groups by predominant content type, and `directory` groups by common
    path prefix. The default is now `round-robin`, which is what the archiver has
    always actually done — the flag previously *defaulted* to `hash` while
    behaving as round-robin. Existing archives are unaffected: each chunk's shard
    is recorded in the manifest, so restore never recomputes assignment.
  - `--direct-upload-threshold-mb` and `--direct-upload-workers` are now read.
  - `--interactive` is hidden. Its per-shard TUI exists only in an unreachable
    subsystem, so it stays defined (scripts passing it won't break) but is no
    longer advertised. See #325.
- **A single shard decision.** The S3 key was built from `job.ID % shardCount`
  while `selectOutput` separately computed `job.Chunk.ID % shardCount`; the two
  could disagree. The shard is now chosen once and reused for the key,
  `job.ShardID`, and the output-channel pick. (#316)
- **`cargoship config --validate` rejected `round-robin`** — the actual default
  shard strategy — because `pkg/config` carried its own hardcoded strategy list.
  A cross-package test now pins the two lists together. (#316)
- **Traces were labeled `v0.6.2` regardless of the running binary.** The tracing
  service version now comes from `internal/version`, the single canonical source
  (#260), and defaults to it when unset rather than emitting an unlabeled
  attribute. (#318)
- **The ROADMAP body claimed the current release was v0.13.2** and described
  already-shipped work as upcoming. Version numbers are now stated once at the
  top of the file and omitted from the body, so the body cannot drift. (#319)
- **The shard-count default was documented four different ways** — "8 shards",
  "10 shards", "4–32 adaptive", and an undocumented fallback of 8. Every mention
  now reads: CargoShip automatically selects between 4 and 32 shards when
  `--shard-count` is 0 (the default), falling back to 8 if automatic selection
  fails. (#324)

### Changed

- The archive-layout spec no longer implies readers can recompute a chunk's
  shard. The strategy is an upload-time choice that is not recorded in the
  manifest, so readers must take each chunk's shard from the manifest — a reader
  assuming `chunk.ID % shard_count` addresses the wrong object for any archive
  written with a non-default strategy. (#316)
- The weekly dead-code audit now covers `pkg/pipeline`. The flags above were
  inert because the only code honoring `--compression-level` lived in an
  unreachable fourth duplicate implementation, and `pkg/pipeline` was outside the
  audit's filter — the same duplicate-drift mechanism as #308 and #311. (#316)

## [0.17.1] - 2026-08-02

A docs-infrastructure patch. No changes to the tool itself — same binaries,
same archive format, same behavior as v0.17.0.

Verifying the v0.17.0 release turned up two reasons cargoship.app was showing
the wrong version, both of which needed a tag to fix.

### Fixed

- **The docs site advertised v0.13.2.** The VitePress theme hardcoded the
  release number behind an "update this when cutting a release" comment.
  Nothing checked it, so it went stale by four releases;
  `scripts/ci/check-doc-versions.sh` only greps markdown, so a constant in a
  `.ts` file was outside the guarded set. It now reads
  `internal/version/version.txt` — the single canonical source (#260) the
  release process already bumps — so there is no second copy to forget. (#313)
- **The "these docs track `main`" banner rendered on the released tree too**,
  where it was misinformation rather than merely stale. It is now gated to the
  `/dev/` tree.
- **Release tags could not deploy the docs site at all.** The `github-pages`
  environment's deployment branch policy allow-listed only `main`, so every
  tag-triggered run was rejected before its first step ("Tag ... is not allowed
  to deploy to github-pages due to environment protection rules"). This
  silently failed on v0.16.0, v0.16.1 and v0.17.0. The policy now includes
  `v*`, and the reason is documented in `docs.yml` next to the `environment:`
  key, since nothing in the workflow file reveals a repo-settings dependency.
- **The root docs tree could publish one release behind.** A release pushes the
  version-bump commit to `main` and the tag seconds later, so the main-push
  run's checkout can predate the tag and resolve "latest" to the previous
  release — and, landing second in the `pages` concurrency group, overwrite the
  tag run's output. The resolve step now fetches tags first, making the result
  independent of which run wins the race.

## [0.17.0] - 2026-08-02

A security release. Asking "do we need more fuzz coverage?" led to a survey of
the parse/path surface, and that survey — not a new fuzz target — found **two
more copies of the #282 path traversal**. One was dead code, deleted (#308). The
other was **live**, on the default `cargoship download` path for every chunked
archive (#311), where it had also silently missed verify-on-restore and the
dataset-relative restore layout.

Both had the same cause: a duplicate implementation of an operation that stopped
being called, and so stopped receiving fixes the live copy got. So this release
also adds the two scanners that catch that class — `gosec` (which is what found
#311) and a weekly dead-code audit — and a flag-parity test that fails if
`download` and `restore` diverge again.

Removing `manifest.Extractor` drops exported API, which is why this is a minor
rather than a patch. Every pinned GitHub Action also moved off the deprecated
Node 20 runtime.

### Fixed
- **Path traversal in `cargoship download` on chunked archives (#311).**
  `download` carried its own tar-extraction loop that joined the untrusted tar
  `header.Name` onto the output directory with no containment check, so a
  crafted archive could write outside the destination. This was a third copy of
  the #282 traversal — the first was fixed in `SelectiveExtractor`, the second
  deleted with the dead `manifest.Extractor` (#308) — and the only live one.
  `download` now routes both storage layouts through `SelectiveExtractor`, and
  the duplicate loop is gone.
- **`download` did not verify checksums or preserve restore layout (#311).**
  Because it never went through the shared extractor, `download` also missed
  verify-on-restore (#283) — it would write corrupt bytes where `restore`
  refuses to — and the dataset-relative layout (#287), so the two commands
  disagreed on where files landed. They now behave identically and expose the
  same `--no-verify` and `--flatten` controls.

### Added
- **Restore preserves modification times (#311).** Both `restore` and
  `download` now stamp each restored file with the mtime recorded in the
  manifest, across direct and chunked storage. Previously only `download`'s
  now-removed loop did this, and only for chunked archives.
- **`gosec` runs in CI (#311).** A static-analysis pass over the Go source, in
  the Security workflow alongside govulncheck, gitleaks, Trivy, and Semgrep.
  Its first run is what found the traversal above.
- **Weekly dead-code audit.** A non-blocking scheduled `deadcode` report over
  the trust packages, so unreachable code — which is where the #308 and #311
  traversals survived unfixed — surfaces on its own.

### Removed
- **The superseded `manifest.Extractor` API (#308).** `pkg/manifest/extract.go`
  held the original selective-extraction implementation from #93. It had no
  non-test caller — every restore path (`restore`, `download`, `browse`,
  `shell`, the TUI) reaches `SelectiveExtractor` — and it carried an
  unfixed copy of the #282 path traversal: `getOutputPath` joined an untrusted
  tar `header.Name` onto the output directory with no containment check.
  Deleted rather than patched, so there is one extraction path and one
  sanitizer instead of two that can drift apart. Removed: `Extractor`,
  `NewExtractor`, `Extract`, `EstimateExtractCost`, `ListExtractableFiles`,
  `ExtractRequest`, `ExtractResult`. `S3Downloader` is unchanged and moved to
  `pkg/manifest/s3.go`.

### Changed
- **Every pinned GitHub Action is on the Node 24 runtime (#305, #307).** Node 20
  is deprecated on GitHub-hosted runners. All 15 pins were bumped, still
  SHA-pinned with the exact patch version recorded in a trailing comment. Two
  changes were more than a version bump: `codecov-action` v7 dropped the
  singular `file:` input for `files:` — left alone, coverage upload becomes a
  silent no-op — and `upload-pages-artifact`, though composite, wrapped a
  Node 20 action internally.

## [0.16.1] - 2026-08-02

A correctness patch. Extending fuzzing to the trust/integrity surface (#302)
turned up four ways `verify --deep` and `restore` could resolve a chunk's S3
object key to the *wrong* object, plus a manifest that violated its own
published schema. All were in code with passing table tests — the kind of edge
case invariant fuzzing finds and examples don't.

### Fixed
- **Object keys containing `://` were destroyed (#302).** `ResolveObjectKey`
  matched `://` anywhere in a key, so a legitimately-named object (S3 permits
  `:` in keys) collapsed to the bare prefix and could not be verified or
  restored. Only a scheme in true scheme position is now treated as a URL.
- **A trailing slash on the prefix, or a leading slash on the key, addressed a
  different object (#302).** These produced `prefix//key`, which in S3 is a
  distinct object from `prefix/key` — so verification looked for something that
  was never written. `s3://bucket/archives/` is a shape users type.
- **Key resolution was not idempotent (#302).** A resolved key whose first path
  segment happened to equal the bucket name had that segment stripped on a
  second resolve pass, silently dropping a path component.
- **A URL-shaped key with a leading slash bypassed URL detection entirely
  (#302),** reaching `GetObject` as a URL rather than a key.
- **Manifests with an empty `files`, `chunks`, or `shards` collection violated
  the published schema (#302).** Go marshals a nil slice as `null`, but the
  schema declares all three as required arrays, so an upload producing no chunks
  wrote a non-conforming manifest.

### Added
- **Fuzzing extended to the trust surface (#302).** Three invariant-based fuzz
  targets: the restore path sanitizer (an accepted path always lands inside the
  destination — a security boundary), the S3 key resolver (never a URL, always
  prefix-scoped, idempotent), and a differential check that every manifest
  CargoShip writes validates against its own published schema. All nine crashing
  inputs found are committed as permanent regression corpus. A new weekly
  deep-fuzz workflow runs every target ~40× longer than the per-PR lane.

## [0.16.0] - 2026-07-31

The **Trust & Verifiability** release (#270). CargoShip's core promise is that
what you restore is byte-identical to what you uploaded. This release makes that
claim continuously and independently checkable — a data-level verify, an open
and drift-checked format, an adversarial round-trip run against real S3 every
release, and a published dated verification report — rather than an assurance
you have to take on faith. Along the way this work caught and fixed a data-loss
bug and a path-traversal bug (see Fixed).

### Added
- **Data-level `verify --deep` (#271).** `verify` previously only checked that a
  manifest was internally coherent; it never re-read stored bytes. `--deep` now
  re-downloads each chunk and recomputes its SHA-256 against the manifest, and
  extracts and hashes every file, so checksum verification is a first-class
  PASS/FAIL. Every upload records SHA-256 at two levels: per chunk (the exact
  stored `.tar.zst` bytes) and per file. Per-file checksums are on by default;
  opt out with `upload --no-file-checksums`.
- **Verify-on-restore (#283).** Restore now verifies each file's SHA-256 as it
  writes and refuses to emit corrupt bytes — it fails the file instead of
  silently returning whatever S3 handed back. On by default; `restore
  --no-verify` opts out. Covers both direct and chunked storage paths.
- **Open, machine-checkable archive format (#274).** A JSON Schema for the
  manifest (`pkg/manifest/schema.json`, embedded), a struct↔schema drift guard,
  a dependency-free draft-07 validator that checks the *real* uploaded manifest,
  version-compat fixtures, and an independent-reader test that parses archives
  using only the standard library + zstd — proving the format is not locked to
  CargoShip's own code.
- **Whole-pipeline round-trip property test (#281).** A deliberately hostile
  corpus (empty/large files, incompressible and highly-compressible content,
  deep nesting, unicode / spaces / dotfile names) is uploaded through the real
  pipeline and restored through the real restore path, then compared
  byte-for-byte by SHA-256 — across both direct and chunked storage.
- **Real-AWS integration lane (#279, #290, #291).** The credential-gated
  integration suite now runs against real S3 in a dedicated `cargoship-dev`
  account via GitHub OIDC (no long-lived keys), on a weekly canary, on every
  release tag, and on demand. This is the standing, continuous evidence behind
  the integrity claim.
- **Published per-release verification report (#299).** Each release attaches a
  dated report (`vX.Y.Z-YYYY-MM-DD.md`) to its GitHub Release, stating how many
  files and bytes round-tripped byte-identical across both storage paths and
  which integration suites passed on real S3. It is generated from the exact
  release-gating test run, so the published numbers cannot drift from what
  actually passed. See the new [Integrity model](https://cargoship.app/project/integrity)
  and [Verification reports](https://cargoship.app/project/verification-reports)
  pages.
- **Dataset-relative restore layout + `--flatten` (#287).** Restores now
  reconstruct paths relative to the upload root by default; `--flatten` writes
  basenames into the destination for targeted restores.
- **Staging performance trend & anomaly analysis (#140).** Trend and anomaly
  detection over the upload-outcome corpus introduced in v0.15.0.

### Changed
- Restore writes a consistent, escape-safe layout across direct and chunked
  modes (#282).

### Fixed
- **Data-loss in compressed chunks (#275).** The archiver closed its pipe in the
  wrong order, so the final zstd frame was not flushed and the last file in
  every compressed chunk was silently truncated. The chunk-level checksum did
  not catch it; the new per-file verify did. Fixed the close order and added a
  regression test.
- **Path traversal on restore (#282).** A manifest entry with an absolute path
  or `..` components could escape the restore destination directory. Both write
  paths now sanitize entry paths and verify containment.
- **Chunked restore of full-URL S3 keys (#281, #273).** Chunked restore passed a
  stored full-URL key to `GetObject` verbatim and failed every file; manifest
  S3 keys are now kept portable (prefix-relative), with a defensive normalizer
  for older manifests.
- CI: `go.sum` tidied in the library-usage example modules for govulncheck (#285).

## [0.15.0] - 2026-07-23

### Added
- **Per-upload outcome history — the measurement corpus (#261).** An opt-in,
  durable, append-only record of each completed upload joins its inputs
  (dataset size, file count, file-type mix, chunk/shard counts, compression
  algorithm/level, storage class, region) to its outcomes (actual compression
  ratio, throughput, duration, error count, cost). Off by default; enable with
  `CARGOSHIP_UPLOAD_HISTORY` or `cost_control.upload_history_location`. Metadata
  only — no file content, names, or paths. Inspect it with `cargoship cost
  history` (table or `--json`). This is the substrate later optimization work
  learns from.
- **Persistent staging compression-ratio history (#262).** The staging
  compression predictor's online learner now survives restarts (opt-in via
  `CARGOSHIP_COMPRESSION_HISTORY`), so predictions converge across runs instead
  of starting cold each process. Decay-window pruning and the per-content-type
  cap are honored on load.

### Changed
- **Real exponential & moving-average cost forecasts (#263).** `cargoship cost
  forecast` previously advertised four models but only linear was implemented —
  the other two silently fell back to linear, which also made the "ensemble"
  a linear forecast in disguise. Exponential now uses Holt's double exponential
  smoothing (level + trend); moving average uses an exponentially-weighted
  7-day window; the ensemble genuinely blends the three distinct components.

### Fixed
- CI: regenerated the CLI reference for the #246 budget flags (`--global`,
  `--store`) and made the fuzz lane deterministic (execution-count budget
  instead of a wall-clock deadline that could spuriously time out) (#266).

## [0.14.0] - 2026-07-23

### Added
- **Durable, shareable budgets (#246).** Project spend/volume is now recorded on
  every upload and persisted, so `cargoship budget status` reflects real spend
  across restarts. Budgets can be stored in S3 (`budget --store s3://bucket/prefix`)
  with optimistic-concurrency (ETag/If-Match) writes so a laptop, CI, and
  teammates converge without lost updates. Adds an org/team-wide budget ceiling
  (`budget set --global`) enforced across all projects on top of per-project caps.
- Live AWS Price List API integration for S3 storage & request pricing, replacing the hardcoded-only fallback path (#235)
- First-class VitePress documentation site at cargoship.app, replacing the mkdocs tree (#216)
- Versioned docs: `latest` (root) + `dev` (/dev) trees with a version switcher (#231)
- Benchmark methodology page plus reproducible provenance recorded by the benchmark runner (#230)
- Tutorial: millions of small files & the S3 request-cost problem (#236)

### Fixed
- **S3 request pricing is now storage-class-aware everywhere (#237, #252).**
  Consolidated three drifting fallback price tables into one canonical source
  (`pkg/aws/pricingfallback`), fixing a second live instance of the 10× PUT-price
  bug and correcting archival PUT costs (Glacier/Deep Archive) in both the
  fallback and live Price List API paths.
- Corrected the S3 PUT request fallback price: $0.0005 → $0.005 per 1,000 requests (10× error) (#233)
- Restore & verify now work for direct-upload archives (the documented default path was broken) (#228, #229)
- Project budgets now persist across CLI invocations (#241, superseded by #246)
- `dvc` list_files no longer calls a broken `cargoship list` contract (#219)
- Recorded first-packet send time in the BBR prober (#232)

### Testing & CI
- Integration suite now runs in CI against the in-process Substrate emulator (credential-free); repaired rotted integration tests (#240)
- End-to-end coverage for `estimate`/`cost`/`list`/`download`/`sync`/`dvc`, which surfaced and fixed two bugs (#242)
- Comprehensive test-harness build-out (#238): shared fixture builder + golden files (#251), fuzz targets for the manifest & chunking formats (#249), a scheduled real-AWS integration lane (#248), and a monotonic per-package coverage ratchet enforced in CI (#250)
- Pilot mutation testing (gremlins) on the cost/manifest/chunking packages to surface weak assertions (#256)
- Corrected the large-file memory assertion in `TestIntegration_LargeFiles`: the reported multi-GB usage was an emulator measurement artifact, not a product regression — real-S3 memory is a flat ~12 MB for a 5 GB file (#239, #245)
- Fixed data races in the pipeline progress counter (#234) and the `TestWaitForRestore` mock client (#220)
- CI speedup: dropped the redundant Test job and run integration with `-short` (#243)

## [0.13.2] - 2026-07-07

### CI/CD & Security
- Repaired CI, which had failed on every job since February: integration tests imported the Substrate module root instead of the `github.com/scttfrdmn/substrate/emulator` package, breaking `go mod tidy` and leaving `go.sum` incomplete. Imports now target the emulator package; the local-path `replace` directive was dropped and `substrate` pinned to `v0.71.0`.
- Added `.github/workflows/security.yml`: govulncheck (pinned v1.3.0), gitleaks, Trivy (filesystem + config), and Semgrep, all SHA-pinned. Removed the duplicate govulncheck-only job from `test.yml`.
- SHA-pinned every action across all active workflows; routed `${{ inputs }}` through `env` in `performance.yml` to close a shell-injection vector.
- Added Dependabot cooldown and enabled Dependabot alerts/automated security fixes.
- Added `.gitleaks.toml` and `.semgrepignore` to allowlist documentation/test/example false positives.

### Fixed
- Populate manifest `S3Key`/`ShardID`/`ChunkID` in pipeline direct-upload mode (#205)
- Guard against a nil-pointer panic in `upload.go` when `pipe.Run` returns a nil result on the error path

### Security Hardening
- Bumped `go-git/v5` v5.16.5 → v5.19.1 (resolves 5 CVEs including an RCE, plus GO-2026-5496)
- Bumped `aws-sdk-go-v2/service/s3` v1.82.0 → v1.97.3 (resolves GO-2026-5764 in the eventstream protocol)
- Bumped transitive Python dependencies (cryptography, orjson, urllib3, dulwich) in `dvc-cargoship` via uv `constraint-dependencies`; dropped EOL Python 3.9
- WebSocket upgraders in `pkg/controller` and `pkg/launch` now enforce same-origin checks (CWE-352); dashboard derives `ws`/`wss` from the page scheme
- `Dockerfile.controller` runs as a non-root user; compose services set `no-new-privileges`

## [0.13.1] - 2026-03-18

### Test Infrastructure
- Migrated all remaining integration test packages from LocalStack to in-process Substrate emulator (`github.com/scttfrdmn/substrate`): `cmd/cargoship/cmd`, `pkg/pipeline`, `pkg/manifest`, `pkg/s3optimization`, `tests/integration/dvc`
- All integration tests now run without Docker or external AWS services by default; real-AWS path retained via `CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1`
- Removed LocalStack endpoint hard-codes (`localhost:4566`) from all test files
- Fixed nil-pointer dereferences in manifest integration tests (`aws.ToString` for optional response fields)

## [0.13.0] - 2026-02-19

### DVC Pipeline Auto-Discovery
- `BuildFileStageIndex` in `pkg/manifest`: parses `dvc.yaml` and returns a map of output path → stage name; directory outputs stored with trailing "/" for prefix matching
- `AnnotateFilesWithDVCStages` in `pkg/manifest`: walks `[]FileEntry` and sets `DVCMetadata.Stage` for every file that matches a stage output; graceful no-op when `dvc.yaml` is absent
- `cargoship upload --dvc-auto`: auto-discovers DVC stages from `dvc.yaml` and annotates each `FileEntry` with its stage name; re-uploads manifest to S3 so stage-aware commands work correctly
- `cargoship dvc stages <S3_URL>`: prints stage → file-count table from manifest DVCMetadata
- `cargoship dvc status <LOCAL_PATH> <S3_URL>`: compares local files against manifest by content hash; reports `unchanged`, `modified`, or `missing` per file
- `cargoship dvc export <S3_URL> [OUTPUT_DIR]`: downloads manifest and generates `.dvc` sidecar files via existing `GenerateDVCFiles`

## [0.12.0] - 2026-02-19

### Archive Filesystem Shell (Issue #203)
- `cargoship shell s3://bucket/prefix` — interactive filesystem shell for CargoShip archives
  - Navigate archive structure: `ls`, `cd`, `pwd` — no extraction required
  - Inspect files: `stat` (size, hash, chunk, DVC stage, git commit), `cat`, `head`
  - Search: `find <glob>` searches full path and basename
  - DVC-aware: `stage list` shows all pipeline stages; `stage <name>` lists stage files
  - On-demand extraction: `get <file> [dest]` restores a single file to local disk
  - Falls back to generic CargoShip REPL when called with no arguments
- New `pkg/archivefs` package: virtual filesystem tree built from manifest paths

### Documentation (Issue #204)
- CLI_REFERENCE.md: added Data Retrieval Commands section (restore, restore jobs, browse);
  expanded cargoship shell entry to cover archive filesystem mode; version bumped to v0.11.0
- USER_GUIDE.md: added Retrieving Archived Data section covering shell browsing, selective
  restore, TUI browse, Glacier async workflow, and restore job management
- mkdocs.yml: added Data Retrieval nav entry

## [0.11.0] - 2026-02-19

### Enhanced Data Retrieval (Issues #200–#202)
- S3 Glacier/Deep Archive pre-flight check and restore orchestration (Issue #200)
  - `GlacierRestorer` with `CheckAndRestore` — HeadObject checks, RestoreObject requests, Expedited/Standard/Bulk tiers
  - `WaitForRestore` — polls until all chunks accessible, with progress callback
  - `EstimateRetrievalCost` — approximate USD fees by storage class and tier
  - New `ChunkKeysForPaths`, `ChunkKeysForDVCStage`, `ChunkKeysForCommit`, `AllChunkKeys` helpers on `SelectiveExtractor`
- Quota-aware restore with `--max-restore-cost` flag (Issue #201)
- `cargoship restore` new flags: `--tier`, `--wait`, `--dry-run`, `--max-restore-cost`, `--restore-days`
- `cargoship browse` new flags: `--tier`, `--wait`, `--max-restore-cost`, `--restore-days`
- Restore job management for async Glacier restores (Issue #202)
  - `pkg/restore` — Job persistence layer (`~/.cargoship/restore-jobs/`, XDG_DATA_HOME aware)
  - `cargoship restore jobs list` — tabular view of all queued/in-progress/completed jobs
  - `cargoship restore jobs check [job-id]` — poll S3 and mark jobs ready when chunks accessible
  - `cargoship restore jobs download <job-id>` — download files once Glacier restore completes
  - `cargoship restore jobs clean [--older-than 24h]` — remove old completed/failed jobs
  - When Glacier restore is pending without `--wait`, job is auto-saved with instructions

## [0.10.0] - 2026-02-19

### DVC Integration (Issues #171–#192)
- Core DVC remote interface and Python package (`dvc-cargoship`) (Issue #181)
- DVC `.dvc` file generation for tracked datasets (Issue #180)
- MD5 content hashing with persistent hash cache (Issue #177)
- Git metadata extraction for manifest v2.0 (Issue #178)
- IncrementalScanner with MD5-based change detection (Issue #179)
- Performance helpers for DVC remote — batching and parallel restore (Issue #182)
- Budget integration for DVC operations (Issue #183)
- PyPI publication and integration tests for `dvc-cargoship` (Issue #184)
- DVC pipeline metadata extraction (Issue #185)
- DVC stage and git commit cost tracking (Issue #186)
- Federal compliance report generation for NSF/NIH grants (Issue #187)
- Hash-based manifest query API with DVC-aware lookups (Issue #188)
- Selective chunk extraction and batch restore with LRU cache (Issue #189)
- Interactive TUI file browser for selective restore (Issue #190)
- End-to-end DVC integration test suite (Issue #191)
- DVC performance benchmark suite (Issue #192)

### Security
- Remove `InsecureSkipVerify` from `TLSConfig` struct; restrict to `CARGOSHIP_TLS_INSECURE` env var (Issue #195)
- Add `--` separator in Magika CLI invocation to prevent flag injection (Issue #196)
- Mark `SMTPPassword`, `SlackWebhookURL`, `WebhookURL` with `json:"-"` to prevent credential leakage (Issue #197)
- Validate WebSocket `Origin` header against server `Host` (Issue #198)
- Validate symlink targets in tar extraction stay within output directory (Issue #198)
- Profile output directories use mode `0700` (Issue #199)
- Add `Timeout` to `http.Client` in geo locator (Issue #199)
- Filter job environment variables through security denylist in launch server (Issue #199)

## [0.9.1] - 2026-01-02

### Fixed
- Cost package test flakiness and inconsistent period filtering

## [0.9.0] - 2026-01-02

### Added
- **File Deduplication** — Cross-upload deduplication via content hashing, complete implementation (Issue #108)
  - Pipeline integration, dedup index, manifest export, CLI `--enable-dedup` flag
- **Shard Balance Analysis** — `cargoship balance` command, complete implementation (Issue #109)
  - Analysis, planning, chunk download/extraction, and full execution pipeline
- **Tier-Aware Chunking** — Groups files by storage tier for optimal cost savings (Issue #164)
  - `--tier-strategy tier-aware` flag; cost warning prompts with `--yes` bypass
- **Tier Cost Limits** — `--tier-max` flag prevents automatic selection of restrictive tiers (Issue #168)
- **Archive Tier TCO Modeling** — Total cost of ownership analysis for Glacier/Deep Archive (Issue #169)
- **Cost Benchmarking & Transparency** — ASCII cost comparison charts, chunking cost breakdown (Issue #165)
- **Direct Upload Mode** — Fast path bypassing archiving/compression for small datasets; 3.7× improvement (Issue #166)
  - `--direct-upload`, `--force-direct-upload`, `--direct-upload-threshold-mb` flags
- **S3 Cost Analyzer** — `cargoship analyze` command for existing bucket cost analysis (Issue #170)
  - S3-compatible storage provider support
- **Interactive TUI** — Pause/resume controls and live worker counts (Issue #112)

### Fixed
- Race conditions across multiregion, pipeline, staging, and adaptive controller packages
- Deadlock in `RealTimeLoadBalancer` and congestion control
- CloudWatch publisher timer race condition (Issue #15)
- AWS Open Data bucket configurations for benchmark suite (Issue #166)
- GitHub Actions: updated to Go 1.24, artifact actions v4

## [0.7.3] - 2025-12-17

### Added
- **AWS KMS Encryption** — SSE-KMS for data chunks + envelope encryption for manifests (Issue #163)
  - `--kms-key-id` and `--encrypt-manifest` flags; decrypt support in download/list/info
- **Magika AI File Type Detection** — Optional AI-powered compression type selection (Issue #30)
  - Lazy detection with extension pre-filter; ~1000 files/sec throughput
- **Distributed Tracing** — OpenTelemetry tracing across all pipeline stages (Issue #155)
  - stdout, Jaeger, and OTLP exporters; `--tracing`, `--tracing-exporter`, `--tracing-endpoint` flags
- **Prometheus Metrics** — `--prometheus-addr` flag; per-upload counters and throughput gauges (Issue #155)
- **Adaptive Shard Count** — Auto-tunes 4–32 shards from file count, data size, CPU/memory (Issue #106)
- **Resume Interrupted Uploads** — Local state persistence + auto-detection + `cargoship resume` command (Issue #119)
- **Automatic Storage Tier Selection** — `--auto-tier` selects STANDARD/GLACIER/DEEP_ARCHIVE by file age (Issue #32)
- **Zero-Copy I/O** — Linux splice: BufferedPipe pooling, upload buffer pooling (Issue #153)
- **HTTP/2 and TCP Network Tuning** — 3× throughput improvement on high-latency links (Issue #154)
- **Content-Aware Compression** — Multi-level encoder pools; code/text/binary/media profiles (Issue #105)
- **Adaptive Worker Scaling** — Worker count scales with workload size (Issue #58)
- **Performance Optimizations** — mmap LRU cache, lock-free manifest updates, parallel scanner batching, HTTP connection pooling (Issue #34)
- **CloudWatch Metrics** — CargoHold pipeline operation metrics (Issue #111)
- **`cargoship migrate`** — Archive conversion command (Issue #100)
- **CargoHold config file** — Config file support for CargoHold options (Issue #101)
- **GoReleaser** — Automated multi-platform release builds (Issue #160)
- **Incremental Sync** — Only upload changed files using content hashing (Issue #148)
- **Manifest Enhancements** — Fast in-memory indexing, validation, compression (Issues #88, #91, #92)
- **CargoHold** — Archive format with selective extraction, manifest query API (Issues #89, #90, #93)
- **`upload` command** — Primary upload command with CargoHold sharding support (Issue #95)
- **`download` command** — S3 URL support and auto-compression detection (Issue #96)
- **`verify` command** — Dataset integrity verification (Issue #99)

### Changed
- Staging package refactored: removed Simple* stubs, merged compression types (Issue #16)
- Default S3 upload workers increased from 4 to 8 (Issue #64)
- TLS certificate loading for controller (Issue #141)
- Session key generation for load balancer affinity (Issue #139)

### Fixed
- Critical context propagation bug in pipeline stages (Issue #155)
- BBR packet tracking timing tolerance (Issue #152)
- Monitoring interval configurability for flaky test (Issue #151)
- Goroutine leaks in staging package via `Shutdown()` methods (Issue #142)
- AWS SDK HTTP connection leaks (Issue #65)
- PrefixRouter deadlock on context cancellation
- Platform build issues: mmap, NUMA, SYS_GETCPU cross-compilation
- CloudWatch publisher race condition (Issue #15)

### Issues Closed
- #15, #16, #30, #32, #34, #58, #64, #65, #88–#96, #98–#101, #104–#106, #108–#109
- #111, #114, #119, #138–#142, #148, #151–#155, #157–#160, #163

## [0.6.2] - 2025-12-15

### Added
- Advanced S3 transporters integrated into Pipeline CLI: staging, adaptive, optimized, and basic modes
  - `--transporter` flag: `basic`, `staging`, `adaptive`, `optimized`, `none`
  - `--optimization`, `--congestion-control`, `--disable-staging` flags

### Fixed
- OptimizedTransporter Content-Length bug — switched to S3 manager uploader (Issue #162)

## [0.6.1] - 2025-12-14

### Added
- **Performance Profiling Infrastructure** — Phases 1–4: continuous profiling, regression detection, CI/CD integration (Issue #33)
- **S3 URL support for `info` command** (Issue #98)
- **Upload Failure Cleanup** — Automatic cleanup of partial S3 multipart uploads (Issue #158)
- **Resume Failed Uploads** — Initial resume infrastructure (Issue #157)
- **Manifest Enhancements** — Thread-safe builder, validation, compression, query API (Issues #88–#93)
- **`upload` command** — CargoHold sharding, `--shard-count`, `--shard-strategy` (Issue #95)
- **`download` command** — S3 URL + auto-compression detection (Issue #96)
- **`verify` command** — Dataset integrity verification (Issue #99)
- **`migrate` command** — Archive conversion (Issue #100)
- **CargoHold config** — Config file support (Issue #101)
- **CloudWatch metrics** — Pipeline operation metrics (Issue #111)
- Budget alert notification system (Issue #133)
- HTTP/2 and TCP network tuning (Issue #154)
- Zero-copy I/O optimizations (Issue #153)

### Fixed
- Goroutine leaks in staging package via `Shutdown()` methods (Issue #142)
- AWS SDK HTTP connection leaks (Issue #65)
- BBR packet tracking timing tolerance (Issue #152)
- Monitoring interval configurability (Issue #151)
- Platform build issues: mmap, NUMA cross-compilation

## [0.6.0] - 2025-12-09

### Added
- **Budget & Cost Management System** - Comprehensive enterprise cost tracking and forecasting
  - Dual budget controls: Cost budgets (USD) AND volume quotas (GB) enforced independently
  - Grant period management: 1-3 year budget periods with rollover support
  - Threshold alerts: Warning at 80%, critical at 100%
  - Budget enforcement: Operations blocked if limits would be exceeded
- **Project-Based Cost Tracking** - Each manifest upload ID becomes a project for granular analysis
  - Time period filtering (day/week/month/year/custom date ranges)
  - Multi-dimensional breakdowns (region, storage class, project)
  - Cost summaries with total costs, savings, file counts, data volumes
- **ML-Powered Forecasting** - Budget forecasting and burn rate analysis
  - 4 forecasting models: linear, exponential, moving_average, ensemble
  - Confidence intervals: 90%, 95%, 99% prediction bounds
  - Burn rate analysis: Historical trends, acceleration, volatility tracking
  - Budget exhaustion predictions with exact dates and probability estimates
- **Multi-Channel Alert Notifications** - Production-ready alert system
  - Email (SMTP): TLS 1.2+ encrypted, multiple recipients, Gmail/Office 365/AWS SES support
  - Slack webhooks: Rich message formatting with color-coded attachments
  - Custom webhooks: JSON payload with complete alert metadata
  - CloudWatch integration: Native AWS metrics and alarms
  - 6 alert types: cost_threshold, volume_threshold, cost_over_budget, volume_over_quota, budget_projection, volume_projection
  - 3 severity levels: info, warning, critical
- **Comprehensive CLI Commands** - 20+ subcommands across 3 command groups
  - Budget management: `budget status`, `budget set`, `budget list`, `budget remove`
  - Cost tracking: `cost summary`, `cost projects`, `cost project`, `cost forecast`, `cost burnrate`, `cost exhaustion`
  - Alert configuration: `alerts configure`, `alerts test`, `alerts enable/disable`
- **Comprehensive Documentation** - 2,970+ lines of user and developer docs
  - User guide: `docs/BUDGET_USER_GUIDE.md` (870 lines)
  - API reference: `docs/BUDGET_API.md` (1,100+ lines)
  - Alert setup: `docs/ALERTS_CONFIGURATION.md` (1,000+ lines)

### Changed
- Enhanced cost estimation system for S3 operations with regional pricing support

### Fixed
- Timezone issue in week period calculation (Issue #150)

### Removed
- **Rclone Integration** - CargoShip transitioned to S3-native architecture
  - `--cloud-destination` CLI flag removed (use direct S3 commands instead)
  - `cargoship rclone` command removed (use [rclone](https://rclone.org/) directly for non-S3 providers)
  - Cloud transporter plugin removed (S3-only focus)
  - Rclone configuration sections removed from config files
  - **Migration**: Use `cargoship create upload` with `--bucket` and `--prefix` flags for S3 uploads
  - **Note**: Non-S3 cloud providers are no longer supported; users needing GCS, Azure Blob, etc. should use rclone as a standalone tool

### Technical Details
- **Production Code**: ~140KB across 6 core files
- **Test Code**: ~102KB with 67 tests passing
- **Test Coverage**: pkg/aws/cost 72.5%
- **Quality**: Zero linting issues, zero security vulnerabilities

### Issues Closed
- #3: Define Grant and Project types
- #4: Implement cost estimator for S3 operations
- #5: Implement budget CLI commands
- #6: Implement budget alert system
- #39: Remove rclone integration code (Phase 2)
- #40: Update dependencies (Phase 3)
- #41: Remove configuration and documentation (Phase 4)
- #136: Implement alert notification system (duplicate of #6)
- #147: Budget & Cost Management System (Phase 1-6)
- #148: Incremental sync with manifest-based delta detection
- #149: Project-based cost tracking
- #150: Timezone issue in week period calculation

## [0.5.1] - 2025-11-08

### Added
- **Integration Testing Framework** - Comprehensive testing with real AWS S3 validation
  - 19 new integration tests validating end-to-end workflows
  - Real AWS S3 validation (not just LocalStack simulation)
  - Automatic bucket lifecycle management with proper cleanup
- **Performance Benchmark Suite** - 5 comprehensive benchmarks
  - Compression speed testing (gzip, zstd, bzip2 throughput)
  - S3 throughput validation (upload/download with 10MB-100MB files)
  - Memory efficiency testing (100MB-1GB files)
  - Deduplication overhead analysis
  - End-to-end workflow benchmarking (50 files)
- **Failure Scenario Tests** - 7 production reliability tests
  - S3 bucket not found error handling
  - Corrupted archive detection
  - Invalid permissions handling
  - Network timeout and retry logic
  - Partial upload cleanup validation
  - Concurrent upload race condition testing (10 concurrent)
  - Disk space monitoring and handling
- **Large-Scale Scenario Tests** - 5 comprehensive edge case tests
  - Large directory tree: 10,000 files in 11.38s (11,383 files/sec)
  - Deep nesting: 25 directory levels, 330-char paths
  - Long paths: 484-494 character path validation
  - Special characters: Unicode, emoji, punctuation (7 files)
  - Mixed file sizes: 184 files (1KB-50MB), 855 MB/s compression

### Performance Metrics
- **Compression**: zstd 527.30 MB/s (10.7x faster than gzip 49.14 MB/s)
- **S3 Upload**: 10MB → 32.20 MB/s, 100MB → 23.07 MB/s
- **S3 Download**: 10MB → 64.15 MB/s, 100MB → 89.68 MB/s
- **Memory Efficiency**: 4.21 MB peak for 100MB file (4.21% ratio)
- **Large-Scale**: 10,000 files in 9.26s (133x faster than 20min target)

### Impact Summary
- 19 new integration tests with real AWS S3
- All 7 failure scenarios validated for production readiness
- Comprehensive benchmarks proving 10x+ improvements
- Successfully handles 10,000 files, 25-level nesting, 494-char paths
- Zero linting issues, all tests passing with real AWS validation

## [0.4.1] - 2025-07-27

### Changed
- **Documentation Accuracy**: Corrected ML claims to accurately reflect proven algorithm implementations
- **Performance Transparency**: Updated benchmarks to emphasize BBR congestion control and CUBIC algorithms
- **Test Coverage**: Standardized 95% test coverage reporting across all files
- **Enterprise Messaging**: Aligned all documentation for consistent professional positioning
- **GitHub Pages**: Enhanced site highlighting production-proven network algorithms

### Added
- **Algorithm Transparency**: Clear descriptions of BBR (Google), CUBIC (Linux kernel), and signal processing methods
- **Technical Honesty**: Accurate representation of deterministic algorithms vs future ML capabilities
- **Realistic Roadmap**: Updated roadmap with honest ML implementation timeline (v0.6.0 - September 2026)

### Fixed
- **ML Overclaims**: Removed misleading references to "AI-driven" optimization where deterministic algorithms are used
- **Documentation Inconsistency**: Unified messaging across README, docs, and GitHub Pages
- **Link References**: Corrected documentation cross-references and outdated URLs

### Transparency Note
This release prioritizes honest representation of CargoShip's capabilities. The 4.6x performance improvements are achieved through Google's production-tested BBR algorithm and Linux kernel's CUBIC implementation, not machine learning. Future ML capabilities are planned for v0.6.0 with proper data collection and model training infrastructure.

## [0.4.0] - 2025-07-27

### Added
- **BBR Congestion Control**: Complete implementation of Google's BBR algorithm with bandwidth probing and state machine management
- **CUBIC TCP Algorithm**: Advanced congestion control with cubic function-based window growth and Hystart support
- **RTT Estimation System**: Sophisticated round-trip time analysis with multiple algorithms (Exponential, Kalman, Jacobson-Karels, Adaptive, Ensemble)
- **Loss Detection & Recovery**: Multi-method packet loss detection (timeout, duplicate ACK, SACK, ECN) with comprehensive recovery strategies
- **Bandwidth-Delay Product**: Dynamic BDP calculation with optimization algorithms and adaptive buffer sizing
- **Advanced Network Adaptation**: Real-time parameter optimization with ML integration and predictive algorithms
- **Comprehensive Test Suite**: 95+ test functions across all flow control components with 100% pass rate

### Changed
- **Upload Performance**: Improved from 3x to 4.6x faster uploads with advanced network optimization
- **Memory Efficiency**: Optimized data structures with bounded collections and automatic cleanup
- **Network Intelligence**: Enhanced network condition monitoring and adaptive parameter adjustment
- **Enterprise Features**: Strengthened enterprise-grade observability and monitoring capabilities

### Technical Details
- **Lines of Code**: 8,386+ lines of production-ready network optimization algorithms
- **Components**: 5 major algorithmic components (BBR, CUBIC, RTT, Loss Detection, BDP)
- **Files Created**: 10 new files (5 implementation + 5 comprehensive test files)
- **Static Analysis**: Zero violations with clean compilation across all components
- **Thread Safety**: Full concurrent access patterns with proper locking mechanisms

### Performance Improvements
- **BBR Algorithm**: Optimal bandwidth utilization with sophisticated probing
- **CUBIC Control**: Enhanced congestion window management with TCP-friendly fallback
- **RTT Analysis**: Multi-algorithm estimation with confidence scoring and accuracy tracking
- **Loss Recovery**: Fast, timeout, and congestion-based recovery with adaptive thresholds
- **BDP Optimization**: Dynamic buffer sizing with network condition awareness

## [0.3.2] - 2025-07-13

### Added
- **Multi-Region Stability**: Complete region selection strategy testing with advanced failover scenarios
- **Performance Benchmarking**: Comprehensive throughput, latency, and scalability testing framework
- **Real-World Simulation**: Network partition, data center outage, and load spike testing

### Changed
- **Region Selection**: Enhanced algorithms for round-robin, weighted, latency-based, geographic, and priority-based selection
- **Failover Logic**: Improved cross-region retry scenarios and timeout handling
- **Test Coverage**: Expanded multiregion package testing with realistic failure patterns

## [0.3.1] - 2025-06-28

### Added
- **JWT Authentication**: Complete JWT-based authentication with RSA and HMAC signing support
- **Role-Based Access Control**: Agent, admin, and readonly roles with comprehensive permission management
- **TUI/GUI Interface**: Full Terminal and Graphical User Interface supporting all CargoShip operations
- **Security Framework**: Integrated gosec vulnerability scanning and security best practices
- **LocalStack Integration**: Complete AWS testing framework with LocalStack S3 simulation

### Fixed
- **Resource Management**: Resolved goroutine leaks and improved resource cleanup
- **Memory Usage**: Optimized memory allocation patterns and reduced resource consumption

### Security
- **Vulnerability Scanning**: Integrated gosec for continuous security analysis
- **Access Control**: Implemented comprehensive role-based permission system
- **Secure Authentication**: JWT tokens with configurable signing algorithms

## [0.3.0] - 2024-07-11

### Added
- Multi-region pipeline distribution with intelligent failover
- Advanced failover optimization with circuit breakers and predictive monitoring
- Comprehensive performance benchmarking command
- Production-grade security scanning pipeline
- Complete code signing infrastructure with GPG key management
- Extensive user documentation and security guides

### Changed
- Improved multiregion package coverage from 80% to 85.9%
- Enhanced GPG package test coverage to 88.8%
- Optimized rclone package performance and reliability

### Fixed
- Multiregion coordinator initialization and background services
- Test failures in coordinator validation and health checks
- Memory leaks in connection pooling and health monitoring

## [0.2.0] - 2024-07-10

### Added
- Predictive chunk staging with content analysis
- Network adaptation for optimal transfer performance
- Enhanced staging system with memory-efficient buffering
- Comprehensive test suite with 85%+ coverage
- Advanced compression algorithms (zstd, lz4)
- Multi-threaded upload optimization

### Changed
- Improved staging package coverage from 71.1% to 81.8%
- Enhanced compression package reliability and performance
- Optimized memory usage in chunk staging operations

### Fixed
- Buffer overflow issues in staging operations
- Race conditions in concurrent upload scenarios
- Memory leaks in compression and staging pipelines

## [0.1.0] - 2024-07-09

### Added
- Core AWS S3 integration with native SDK support
- Intelligent cost optimization and storage class selection
- Basic multi-region support and coordination
- Comprehensive AWS configuration and credential management
- Cost estimation and budget tracking
- CloudWatch metrics integration
- Basic CLI interface with survey, estimate, and ship commands

### Changed
- Migrated from rclone to native AWS SDK for improved performance
- Implemented intelligent storage class selection algorithms
- Added comprehensive error handling and retry logic

### Fixed
- S3 multipart upload reliability issues
- AWS credential handling and region selection
- Cost calculation accuracy for different storage classes

---

## Version Schema

CargoShip follows [Semantic Versioning 2.0.0](https://semver.org/):

- **MAJOR** version when you make incompatible API changes
- **MINOR** version when you add functionality in a backwards compatible manner  
- **PATCH** version when you make backwards compatible bug fixes

### Pre-1.0.0 Development

During pre-1.0.0 development:
- **0.MINOR.PATCH** where MINOR may include breaking changes
- **0.x.0** releases may contain significant new features
- **0.x.y** releases contain bug fixes and small improvements

### Release Types

- **Alpha** (`0.x.0-alpha.1`): Early development, unstable API
- **Beta** (`0.x.0-beta.1`): Feature complete, API stabilizing
- **Release Candidate** (`0.x.0-rc.1`): Production ready candidate
- **Stable** (`0.x.0`): Production ready release