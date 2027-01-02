# Resuming interrupted uploads

Large uploads can be interrupted: a Ctrl-C, a crash, a closed SSH session, a
laptop lid. CargoShip checkpoints an upload's progress as it goes, so the next run
can skip the chunks already in S3 instead of starting over. The `cargoship resume`
command manages those saved states. The full flag list lives in the
[command reference](/reference/commands/upload).

This page is about `cargoship upload`. A `sync` that fails has nothing to resume:
it writes no version, and the next `sync` compares against the last good version
and uploads whatever is still missing. Since v0.54.0, a `sync` stopped by a
signal is different: its error says how to continue, most often with
`cargoship resume <upload-id>`, plus any `--trust-manifest-key` or
`--trust-plaintext-manifest` the sync was run with (see
[How it works](#how-it-works)).

## In short

When an upload stops, run the same command again with `--resume`:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --resume   # skips the chunks already stored
cargoship resume list                                          # the uploads you can resume
cargoship resume clean --completed                             # remove the states of finished uploads
```

In a terminal, the same command without `--resume` asks whether to resume; in a
script it starts a new upload instead, so pass `--resume` there
([Re-run the same command](#re-run-the-same-command)). If a resume is refused,
its message says why and what to run: see
[A resume is refused](/reference/recovery#a-resume-is-refused). The rest of
this page is the detail: how a resume works, what it keeps and checks, and how
to clean up.

## How it works

While an upload runs, CargoShip saves two checkpoints, first as soon as the first
chunk is stored and then **every 30 seconds**:

- a small local state file in `~/.cargoship/state/`, keyed by upload ID, holding the
  source, destination and upload settings, and how far the upload got: the files
  and bytes the scan found, and those in chunks already stored. It names the KMS
  key and the source's files, so only you can read it: since v0.51.0 the
  directory is `0700` and each file `0600` (they were `0755` and `0644`; the next
  save tightens a directory and a file an older version made). Since v0.54.0 a
  mode the save can't set, as on a directory another user owns, is a warning,
  `the resume state of upload … is saved, but other users of this machine may be
  able to read it`, once a run; before, the save failed and the run kept no
  state to resume ([#1440](https://github.com/scttfrdmn/cargoship/issues/1440));
- a **partial manifest** in S3 next to the chunks
  (`uploads/<id>/manifest.partial.json.gz`, or `manifest.partial.encrypted.json.gz`
  for an encrypted upload) recording which chunks are stored.

**Ctrl-C (`SIGINT`) or `SIGTERM`** stops the upload cleanly: it saves both
checkpoints as they are at that moment, keeps the chunks already stored, and exits
`130` (`SIGINT`) or `143` (`SIGTERM`) with a message naming `--resume`. A second
Ctrl-C ends it at once. Saving can take up to 60 seconds: a save of the partial
manifest in flight at the signal finishes first, then the upload saves its own,
each bounded at 30 seconds. Under a supervisor that kills after a grace period,
allow at least that ([Docker](/start/install#docker)). Before v0.47.0 the first checkpoint waited for the first
30-second tick and a signal saved nothing, so an upload killed early had nothing to
resume.

A signal before the upload's first write, as it checks that its upload ID is
unused, stores nothing and saves no resume state. Since v0.54.0 the error says
so, `… interrupted by SIGTERM before it stored anything: nothing is kept …`, and
that running the same command again is all it takes
([#2392](https://github.com/scttfrdmn/cargoship/issues/2392)). One that stored
something but couldn't save its local resume state (its state directory isn't
writable, say) still continues from its partial manifest, if that was saved:
`create upload --resume` finds the upload by it, and the error names that
command. `upload --resume` needs the local state, so `upload`'s error says it
can't continue the upload, and that `create upload --resume` of the same
source and destination can. With neither saved, the error says `--resume`
can't continue it, and names `cargoship delete` for what it stored. Each still
exits `130` or `143`. Before, each named `--resume`, which then found nothing
to continue. This holds for `upload` and `create upload`.

A signal that lands while the final manifest is being written is an interrupt
too: the checkpoints are kept and `--resume` writes the manifest. If the manifest
was stored before the signal, the upload is complete. Before v0.51.0 such a signal
ran the failed-upload cleanup and removed the local state, so `--resume` started
over.

S3 can still store a write it got and didn't answer, so when the signal
stops that write, the error says the manifest may yet be stored, and gives
its URL: `upload <upload-id> interrupted by SIGINT as it wrote its final manifest, which S3 may yet store at s3://...`.
That manifest would name every object the run stored, so no command's advice
then says to delete the upload. `--resume` (or `cargoship resume <upload-id>`
for `sync` and `resume`) writes the manifest if it isn't stored, and says the
upload already completed if it is. With no local resume state and no partial
manifest, the error says to wait 15 minutes, until no request of the run can
still be stored, and then run `cargoship verify` on the upload: if it finds
the manifest, the upload is complete, and only if it doesn't does the error
name `cargoship delete`. A `ghostship run` cycle stopped there says the same,
and its next cycle builds on the version if S3 stored the manifest, or stores
the changes again if it didn't. A writer whose role can't read its manifests
lists the manifest's key for that. Before, each of these was an ordinary
interruption: the cycle stored the change again, as a second version, when
the write landed, and the advice could name `cargoship delete`, which then
removed what the manifest names
([#3182](https://github.com/scttfrdmn/cargoship/issues/3182)).

A signal that lands as a run ends on its own doesn't change how it ended. An
upload that completed is complete: the command warns that the signal arrived
after it, and exits `0`. One that failed on its own reports its own error and
exits `1`, with a line saying the signal arrived too, and keeps what that
failure keeps without a signal. This holds for `upload`, `cargoship resume`,
`create upload` and `balance --execute`, and since v0.54.0 for `sync` and
`migrate`. Before v0.52.0 only `upload` caught a
signal, and such a signal could go unreported there, or turn its failure into
an interruption: exit `130` or `143`, saying the resume state was kept and to
run `--resume`. The other three caught none, so a signal ended them at once.

Since v0.52.0, `cargoship resume <upload-id>` stops on Ctrl-C or `SIGTERM` as an
upload does. It saves the partial manifest and the upload's local resume state,
exits `130` or `143`, and names the command that continues it. A resume that
fails lists the errors that failed it, and keeps what it stored. Before v0.52.0
a signal killed it mid-run, and a failure said only `resume did not complete
successfully`.

Since v0.52.0, `create upload` stops on Ctrl-C or `SIGTERM` as `upload` does,
and `create upload --resume` continues it. Each directory of a run of several is
its own upload, and `--resume` takes one, so the message names the directory to
resume alone, the ones that completed, and the ones not started, which a run
without `--resume` uploads. A signal between two directories' uploads, or as
one completes, stops the run before the next directory. `create upload
--resume` without `--upload-id` finds the upload by its local resume state too,
as `upload --resume` does, so a run stopped before it recorded a chunk, which
saves no partial manifest, is found. Before v0.52.0 a signal killed `create
upload` mid-run without saving either checkpoint, so its resume started from
the last periodic save.

Since v0.54.0, `sync` and `migrate` stop on Ctrl-C or `SIGTERM` as `upload`
does ([#2314](https://github.com/scttfrdmn/cargoship/issues/2314)). Each keeps
what it stored, saves its partial manifest and its local resume state, aborts
its open multipart uploads, and exits `130` or `143`. Neither takes
`--resume`, so the error names the way on:

- **`sync`**: `cargoship resume <upload-id>` continues it, skipping what it
  stored. A sync stopped once it started, but before it stored anything in
  S3, keeps only its local resume state, and its error says so:
  `cargoship resume <upload-id>` starts the upload over, as running the sync
  again does, and `cargoship resume clean <upload-id>` removes the state.
  Before v0.55.0 that error said it kept what it stored and its partial
  manifest, which `cargoship delete` removes
  ([#2627](https://github.com/scttfrdmn/cargoship/issues/2627)). A sync with `--writer-id`, the fleet's layout, saves no partial
  manifest, since a writer's role can't delete one, so its resume uploads the
  changes again. Running the sync again instead uploads the changes as a new
  upload, and leaves the interrupted one's objects until `cargoship delete`
  removes them. A signal before the sync's first write, as it checks that its
  upload ID is unused, stores nothing and saves no resume state, and the error
  says that running the sync again is all it takes. A sync run with
  `--trust-manifest-key` or `--trust-plaintext-manifest` that builds on a
  version names them in each `cargoship resume` command its error gives, as
  `cargoship resume <upload-id> --trust-manifest-key OLD_KEY_ARN`: the resume
  judges that version again, and the resume state records no trust, so pass
  the flags again
  ([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)). Before, the
  error named `cargoship resume <upload-id>` alone, which refused the version
  the sync was told to trust, and said it took no `--trust-manifest-key`.
- **`migrate`**: the extracted files it uploads from are removed, so the
  upload can't be resumed, and its local resume state is removed with them,
  so `cargoship resume list` doesn't offer it. Run the migration again, and
  remove the interrupted upload with `cargoship delete`. With `--keep-temp`
  the extracted files are kept, the error names their directory, and
  `cargoship resume <upload-id>` finishes the upload from them. The original
  archive is kept either way, `--delete-original` or not. A signal before the
  upload stores anything, while the archive is downloaded and extracted or as
  the upload starts, stops the migration with nothing stored. Past the
  extraction, `--keep-temp` keeps the files then too, and the error names
  their directory. A signal while the upload's final manifest is being
  written, which S3 may still store, keeps the extracted files and the
  resume state, `--keep-temp` or not, and the error says
  `migration interrupted by SIGINT as it wrote the final manifest of upload <upload-id>, which S3 may yet store`:
  run `cargoship resume <upload-id>`, which writes the manifest if it isn't
  stored and says the upload already completed if it is, then remove the
  directory the error names. Don't delete the upload: the manifest S3 stores
  names what the delete removed. Before v0.58.0 the error said to run the
  migration again and `cargoship delete` the upload, and without
  `--keep-temp` removed the files and the state
  ([#3160](https://github.com/scttfrdmn/cargoship/issues/3160)).

Before v0.54.0 a signal killed both mid-run. Neither saved a checkpoint, the
multipart upload of a chunk in flight was left open, billing its parts, and
`migrate` left its extraction directory behind. A `cargoship resume` of the
sync found no saved progress and uploaded everything again.

A `cargoship ghostship run` agent's cycle stops the same way on the agent's
signal, but the agent doesn't resume it: its next cycle backs up the changes
again as a new upload. The cycle's failure says so. Before v0.54.0 it said
only `upload interrupted: context canceled`. Since v0.54.0 a `--once` run whose
cycle the signal stopped exits `130` or `143`, where it exited `1`; the daemon
exits `0`, as systemd expects of a stop, and logs `ghostship stopped`
([exit codes](/reference/exit-codes)). Either way the heartbeat of the cycle
the signal stopped is written, with up to 10 seconds of its own, so `fleet
status` shows the interruption; before v0.54.0 it failed with `context
canceled`, and the status kept the cycle before it.

Since v0.54.0 the interrupted run's own line no longer says "run the same
command with `--resume`". It said that for every command, though only
`upload` and `create upload` take `--resume`; each command's error names its
own way on.

A second Ctrl-C or `SIGTERM` gets the default action and ends the command at
once, as systemd's `SIGKILL` does once its stop timeout passes. Either can cut
short the save of the checkpoint, or the cost record of an upload that
completed.

On Windows, Ctrl-C and Ctrl-Break stop `upload`, `create upload`,
`cargoship resume`, `sync` and `migrate` the same way, and exit `130`. Closing
the console window reaches them as `SIGTERM`, with about 5 seconds to save the checkpoint before
Windows ends the process. A logoff or a shutdown usually ends the process
without a signal, unless it runs as a service, so stop a long upload with
Ctrl-C or Ctrl-Break first.

Resuming reads the partial manifest, skips those chunks, and uploads the rest.
After a crash or `kill -9`, up to 30 seconds of work is done again. When the upload
completes, the partial manifest and the local state are removed.

**A resume re-reads what it would skip.** It treats a chunk, or in direct
mode a file, as already stored when each file in it has the size and
modification time the partial manifest records. With per-file checksums, the
default, that isn't enough: before the scan, the resume re-reads each file the
interrupted run stored and compares its SHA-256 with the checksum the partial
manifest records. A file whose bytes changed while the upload was stopped is
stored again, as a file whose size or modification time changed is, even when
the rewrite kept both, as `touch -r`, `rsync --times` or a tool that restores
times leaves it ([#2369](https://github.com/scttfrdmn/cargoship/issues/2369)).
Before v0.54.0 the resume skipped such a file and kept its old bytes: it
exited `0`, `verify --deep` passed the file, since the stored bytes match the
checksum recorded for them, and a restore returned the old content.

The re-read also records which file it read: its identity (device and inode,
or volume and file ID on Windows) and its status change time. Before the
resume skips the file, it checks the file is still that one, unchanged since.
So a rewrite made during the resume, after the re-read reached the file, is
stored again too: a file replaced by a rename over it (as `rsync` and an
editor's save do) has another identity, and one rewritten in place has
another status change time, which the calls that set a file's times
(`utimes`, and `SetFileTime` on Windows) don't set. A rewrite during the
resume can still be missed in these cases:

- **In place, on a volume that keeps no change time.** On Windows the
  status change time is NTFS's and ReFS's ChangeTime, which CargoShip reads
  from the open file, since Go's `os.Stat` doesn't expose it
  ([#2418](https://github.com/scttfrdmn/cargoship/issues/2418)). FAT and
  exFAT keep none, nor do some network file systems. There a file rewritten
  in place during the resume, at the same size and with its last write time
  set back, keeps the old bytes.
- **A rename, on a Linux SMB mount without `serverino`.** With `noserverino`
  the client makes inode numbers up, so a file's identity there is its
  device alone, and only its status change time shows a rename over it.
- **On NFS and SMB, through the attribute cache.** The client caches a
  file's attributes (`acregmax`, `actimeo`), so for a change made on another
  machine it can give the old size, modification time and status change
  time until the cache expires.
- **Within the time granularity.** On any system, a change finer than the
  file system's time granularity can go unseen.
- **By a writer that keeps the change time.** One that sets the system clock
  back, or on Windows sets ChangeTime itself through
  `SetFileInformationByHandle` or stops its handle updating it, keeps the
  change time its rewrite would have given.

A change made after the resume has skipped the file is like one made after
an upload completes: the resumed upload doesn't hold it. The next full
upload stores it, and so does `upload --incremental`, which compares a
same-size file's MD5. A `sync` compares only size and modification time, so
it misses an edit that kept both; `sync --force` uploads every file again.

The re-read costs one read of everything the interrupted run stored, in path
order, with as many readers as the upload has archive workers. A file whose
size or modification time already changed isn't read, since it is stored
again anyway. A long re-read says so as it starts, and each says what it
read, in a line such as `🔎 Re-read 1000 files (3.9 MiB) the interrupted run
stored, in 50ms, to check them against their checksums: none changed`.
`--quiet` drops both lines. A stored file that can't be read now, as a
`chmod 000` file or one another program has locked can't be, is stored again
rather than trusted, with a warning naming it. If it can't be read for the
upload either, the resume fails on it, where before v0.54.0 it skipped it.

An upload made with `--no-file-checksums` records no checksum to compare, so
its resume still goes by size and modification time alone. A file rewritten
that way while such an upload was stopped keeps the bytes stored before. If
that may have happened, start a new upload instead of resuming, then
`cargoship delete` the stopped one and remove its resume state with
`cargoship resume clean <upload-id>`; for a sync, run `sync --force`, which
uploads every file again.

Before it skips a chunk, or in direct mode a file, the resume checks that S3
still holds its object, at the size the partial manifest records. One that is
gone, or holds another size, is uploaded again. Since v0.53.0 every resume
checks: `cargoship resume`, `upload --resume` and `create upload --resume`
([#2201](https://github.com/scttfrdmn/cargoship/issues/2201)). Before v0.53.0
only `create upload --resume --skip-existing` did, so a resume after a
`cargoship delete` that removed some of the upload's objects and then stopped
completed with a manifest naming objects that were gone. `--skip-existing`,
deprecated since then, is gone since v0.58.0: passing it is an unknown flag,
exit `2`.

In direct mode the object must also be the one the interrupted run stored:
since v0.55.0 the partial manifest records the ETag S3 returned for each
file's PUT (`object_etag`), and the resume skips a file only while S3 lists
its object at that ETag
([#2700](https://github.com/scttfrdmn/cargoship/issues/2700)). An object
stored over since, at the same size, holds other bytes. That is what a resume
stopped before it saved its progress leaves when it had sent a changed file
again and the file was then put back. Such a file is stored again, with a
warning, once a resume: `⚠️  "PATH": the object the interrupted run stored for
it has the ETag "…", not the ETag "…" that run recorded, so something stored
over it since; this run stores the file again, and any other it finds stored
over (#2700)`. Where the listing gives the object no ETag, the warning says it
has `no ETag`. Before v0.55.0 the resume skipped it: it exited `0`, and the
completed upload named an object holding other bytes, which only
`verify --deep` and a restore found. A partial manifest saved before v0.55.0
records no ETag, so its files are judged by their size alone, as before.
Chunks don't need the check: a resume never stores a chunk under a key the
partial manifest records.

The check lists the upload's `uploads/<upload-id>/` once, with
`ListObjectsV2`, at one request per 1,000 objects, on the first object the
resume would skip
([#2270](https://github.com/scttfrdmn/cargoship/issues/2270)). It needs
`s3:ListBucket` on the upload's prefix, which a resume needs anyway, and no
`s3:GetObject` on the data. A `--write-only` fleet writer's role may list its
own prefix but not read its chunks or files, so it can resume a failed cycle.
Only that root is listed, as the partial manifest's keys have it: a resume
state saved before v0.44.0 with a prefix typed with a trailing slash (`p/`)
lists `p//uploads/<upload-id>/`, where its chunks are, and a direct upload
stored before v0.52.0 under a prefix with an interior `//`, or a `.` or `..`
segment, lists the root under the prefix cleaned, where its files are.

A listing that fails, a `503 SlowDown` still failing after the SDK's
retries for one, is made again, up to three times a root in all, after
waiting 1 s, then 2 s. Only one that fails all three is warned of, once a resume,
`⚠️  Could not list what the upload stored, to check the objects this resume
skips (…, 3 times)`, and the resume then checks each object it would skip
with one `HeadObject` instead, which needs `s3:GetObject` on it. A HEAD that
fails too, for any reason but a `404`, fails the resume (exit `1`,
`check stored chunk …` or `check stored file …`, naming both errors) rather
than skip an object it couldn't check. So a `--write-only` role's resume
fails only where every listing does: run it again. A key in the listing
that can't be decoded matches no object, so the object it names, if any, is
stored again. A direct file recorded at a key with no `uploads/<upload-id>/`
in it is checked with a HEAD alone.

Such a run can also leave objects under the upload that no manifest names: a
chunk, or in direct mode a file's object, stored after the last save, and the
multipart upload of a chunk it was storing. Since v0.52.0 a resume that
completes removes them once its final manifest is stored, by
`cargoship delete`'s rules
([#2004](https://github.com/scttfrdmn/cargoship/issues/2004)). Before v0.52.0
they stayed, billed and reported nowhere, until a `cargoship delete` of the
whole upload:

- It deletes a data object under the upload's own `uploads/<upload-id>/` that
  its manifest doesn't name and that S3 dates before the resume started.
- It aborts a multipart upload there that was initiated before the resume
  started and has received no part for 15 minutes. One that received a part
  since stays, named on stderr: `⚠️  Left the multipart upload of
  s3://<bucket>/<key>: it received a part <age> ago, so a run may still be
  storing it. …`.
- It leaves an object, or a multipart upload, in an upload root below its
  own that holds an upload's manifest. That is another upload, stored at a
  prefix inside the first one's `files/`, such as
  `…/uploads/<upload-id>/files/sub/uploads/<other-id>/`. Since v0.54.0 a
  file of yours named `manifest.…` with no `json` part, such as
  `…/files/src/vendor/uploads/v1/manifest.txt`, makes no root another
  upload's: only an object with a manifest object's name does, and a file
  of yours with one, such as `manifest.json`, still does
  ([manifest objects](/reference/format/archive-layout#s3-key-scheme),
  [#2169](https://github.com/scttfrdmn/cargoship/issues/2169)).
- Since v0.54.0 it keeps an object that another upload's manifest under
  the prefix names, final or partial, as `cargoship delete` does
  ([#2381](https://github.com/scttfrdmn/cargoship/issues/2381)). A version
  `dataset prune` compacted names the objects of the versions it removed,
  which a resume under such a version's ID finds in its root. Such an object
  is named on stderr, `⚠️  Kept <n> objects (<size>) under
  s3://<bucket>/<prefix>/uploads/<upload-id>/ that this upload's manifest
  doesn't name: upload <id> names them, …`, and the budget doesn't book it
  with this upload: it is that upload's. When the manifests can't all be
  read, the sweep deletes none of the objects it would take for a stopped
  run's, names each on stderr (`⚠️  Kept <n> objects (<size>) a stopped run
  may have left under …: the manifests of the uploads under … couldn't all be
  read …`), and the budget counts them. The same check runs first on two
  sets whose warnings say you can delete them: the objects the sweep keeps
  in an upload root below its own, and the second copies under a prefix
  `path.Join` cleans (both below). One that another upload's manifest names
  is kept as that upload's. When the manifests can't all be read, each is
  kept and counted, and none is said to be deletable
  ([#2422](https://github.com/scttfrdmn/cargoship/issues/2422)). The resume
  reads the manifests once, before it stores anything (see the refusals
  below), and the sweep uses that read. It reads an encrypted one with KMS, whatever the upload's own
  encryption. Before v0.54.0 it deleted such an object, and the version that
  names it no longer restored.
- If such a root can't be listed:
  - every object in a root below the upload's own is kept, named on stderr,
    `⚠️  Kept <n> objects (<size>) a stopped run left under …: the resume
    couldn't check whether an upload's manifest is stored in a root they are
    in (…)`, and counted by the budget;
  - a multipart upload there is left, named on stderr, `⚠️  Left the
    multipart upload of s3://<bucket>/<key>, which a stopped run may have
    left open: the resume couldn't check …`, and the budget counts its parts
    ([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)).
- An object in a root below its own that holds no manifest is kept too,
  named on stderr (`⚠️  Kept <n> objects (<size>) a stopped run left under
  …: each is in an upload root below this upload's that holds no manifest.
  …`), and counted by the budget. The upload stored there may have stored its
  manifest under another spelling of its prefix, which S3 keys apart. A
  direct upload before v0.52.0 to `…/files/s/./t` stored its files under
  `…/files/s/t/uploads/<other-id>/` and its manifest under
  `…/files/s/./t/uploads/<other-id>/`, and nothing the sweep can list from
  the file finds that manifest. Such a root is also where a file of the
  upload's own from under a source directory named `uploads/` is stored, as
  in `wp-content/uploads/2024/05/`. The warning says so: if no upload is
  stored at that prefix, the file is a stopped run's of this upload, and you
  can delete it. A multipart upload there is aborted, by the rules above
  ([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)).
- Anything S3 dates from the second the resume started on stays, so another
  run of the same upload keeps what it writes. Since v0.53.0 that second is
  S3's: the resume works out S3's clock at its start from the `Date` S3 sends
  its listing with, which is to the second, so the second can be up to one
  early. Before v0.53.0 it was this host's, so a host clock behind S3's left
  a stopped run's last objects, and one ahead of it could date a concurrent
  run's objects before the cutoff
  ([#2203](https://github.com/scttfrdmn/cargoship/issues/2203)). What stays
  for its date, or for having none, is named on stderr, and counted by the
  budget: `⚠️  Kept <n> objects (<size>) a stopped run left under …: S3 dates
  them from <time> on, the second this resume started by S3's clock, or
  gives them no date, so they may be a run's that started meanwhile. …`, or
  `⚠️  Left the multipart upload of s3://<bucket>/<key>: S3 dates its start
  from <time> on, …`. Before v0.53.0 they stayed with no word, and the budget
  didn't count them.
- It says what it removed: `🧹 Removed <n> objects (<size>) and <k> open
  multipart uploads (<size> of parts) that a stopped run left under
  upload <upload-id>, which no manifest names`.
- What S3 refuses to delete or abort stays billed. The resume still completes
  and names each one on stderr (`⚠️  Could not delete s3://<bucket>/<key>,
  which a stopped run stored and no manifest names: …`, or `⚠️  Could not
  abort the multipart upload of s3://<bucket>/<key>, which a stopped run left
  open: …`). The budget records it with the upload, as it does an open
  multipart upload left because it is still receiving parts, so the record
  errs high, not low.
- An object it deletes from a class with a minimum storage duration
  (`GLACIER_IR`, `GLACIER`, `DEEP_ARCHIVE`, `STANDARD_IA`, `ONEZONE_IA`) is
  billed by S3 for the rest of that duration. The budget books it as
  `cargoship delete` does: `💰 Budget store: closed 1 accrual entry of the
  objects the resume removed, booking $… of early deletion …`. The minimum
  is counted from the resume, not from when the stopped run stored the
  object, so the booking errs high. It books what S3 stores of the object:
  the size S3 lists it at, or, for a chunk whose files the resume stored
  again, the size S3 answers when the resume reads its storage class. Where
  S3 answers none, it books the size the chunk's entry records, or else its
  files' bytes. Where the upload's class is priced on its raw size, as an
  upload whose stored size isn't known is, the objects deleted are closed at
  their raw size, and the class stays priced on it until
  `cargoship budget reconcile --apply` measures it. That correction books as
  deleted only objects that are gone, never the difference between the raw
  size and what S3 stores
  ([#2110](https://github.com/scttfrdmn/cargoship/issues/2110)).
- A resume interrupted once its final manifest is stored (a Ctrl-C after
  S3's answer to that write was lost) doesn't look for what a stopped run
  left. It says so in one line, `⚠️  Interrupted before it looked under
  upload <upload-id> for objects a stopped run left there …`; anything left
  stays billed until a `cargoship delete` of the upload.
- A resume state saved before v0.44.0 can carry a prefix typed with a
  trailing slash (`p/`). The resume keeps each chunk its manifest names
  however the store lists it, so on a store that maps keys onto a
  filesystem, which lists `p//uploads/…` as `p/uploads/…`, it doesn't take
  them for a stopped run's. On S3, which keeps `p//uploads/<upload-id>/`
  apart from `p/uploads/<upload-id>/`, it sweeps both
  ([#2049](https://github.com/scttfrdmn/cargoship/issues/2049)).
- An upload whose resume state or partial manifest records a prefix that
  starts with `/` or ends in `//` keys its chunks where `cargoship delete`
  doesn't remove them. No release before v0.52.0 reads them there, and
  v0.52.0 reads them only for a prefix such as `/x`, as below.
  Releases before v0.44.0 saved such a prefix for an upload to
  `s3://b//x` (`/x`) or `s3://b/x///` (`x//`, as they trimmed one trailing
  slash), and `create upload` before v0.45.0 saved its `--prefix` as typed
  (`--prefix /x`, `--prefix x//`). The stopped run stored its chunks under the
  prefix as saved, such as `/x/uploads/<upload-id>/` or
  `x///uploads/<upload-id>/`. A direct run stored its files under the prefix
  with each `//` collapsed, such as `x/uploads/<upload-id>/` for `x//`. If
  v0.44.0 or later saved its progress, its partial manifest is at
  `x/uploads/<upload-id>/manifest.partial.json.gz`, or
  `manifest.partial.encrypted.json.gz` with `--encrypt-manifest`.
  Since v0.52.0 `cargoship resume` and `create upload --resume`, with or
  without `--upload-id`, refuse such an upload, exit `1`, before writing
  anything ([#2132](https://github.com/scttfrdmn/cargoship/issues/2132)).
  Before, `cargoship resume` stored its chunks under the prefix as saved, and
  `create upload --resume` stored the ones the partial manifest doesn't record
  under `x/uploads/<upload-id>/`. Either stored the manifest under
  `x/uploads/<upload-id>/` and reported the upload complete, though no
  release before v0.52.0 could restore it if it was chunked or its prefix
  started with `/`. v0.52.0 restores one whose prefix is `/x`, with one slash
  before it and none after
  ([#2132](https://github.com/scttfrdmn/cargoship/issues/2132)), and a direct
  one whose prefix has a `//` or a `.` or `..` segment, such as `/x//y`, whose
  files that resume stored under the prefix as `path.Join` collapsed it, at
  `/x/y/uploads/<upload-id>/files/`. `cargoship delete` and `dataset prune`
  refuse such an upload while objects of it are there, and so does a
  `scuttle` of `x//y`. For `/x/..`, which `path.Join` joined to the bucket root,
  the files are under `/uploads/<upload-id>/files/`. Those aren't read, and
  `delete` and `dataset prune` refuse the upload while objects are there
  ([#2143](https://github.com/scttfrdmn/cargoship/issues/2143)). Since
  v0.54.0 a `scuttle` of `x`, and a `ghostship scuttle --purge-data` of a
  writer whose data prefix holds such an upload, refuse too while objects of
  it are under `/x/uploads/<upload-id>/` or `/x//uploads/<upload-id>/`,
  naming them and what to run first: `cargoship delete
  s3://b/x/uploads/<upload-id>`, which deletes them too and records that in
  the budget store, for one whose manifest is its own (not one copied or
  moved from another upload ID) and records `/x`, when S3 listed the root
  and it is one the delete deletes (`/x/uploads/<upload-id>/`, or
  `/x//uploads/<upload-id>/` for a manifest that records `/x/`), or else the
  scuttle of that root
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). One whose
  prefix ends in `/`, such as `x//` or `/`, or starts with `//`, still can't
  be restored.
  `create upload --resume --upload-id` of a
  state v0.43.1 saved stored the whole upload again under
  `x/uploads/<upload-id>/` instead, and removed the state, the last record of
  the stopped run's objects. (`upload --resume` never matches such a state:
  it starts a new upload.) Start the upload again with
  `cargoship upload <source> s3://b/x`, then remove the state with
  `cargoship resume clean <upload-id>`. The stopped run's objects stay billed
  until you remove them, as
  [Removing what a stopped run stored under a stray prefix](#removing-what-a-stopped-run-stored-under-a-stray-prefix)
  describes. The refusal names each place they can be.
- Before v0.52.0 a direct upload to a prefix that cleans to the bucket root
  (`s3://b/x/..`), which the commands that write an upload refuse since
  v0.52.0, stored its files at the bucket root's
  `uploads/<upload-id>/files/…`, apart from its manifest under
  `x/../uploads/<upload-id>/`. Nothing tells such a file from a bucket-root
  upload's, so restore and `verify` don't read it there.
  `cargoship resume <upload-id>`, on the host that started the upload, still finishes it from
  its local state, and stores each file that run stored again, under
  `x/../uploads/<upload-id>/files/…`, so the upload restores whole. The first
  run's copies stay at the bucket root, billed. The resume deletes only the
  copy of a file the source no longer has, as it deletes any stored object
  its manifest leaves out
  ([#1959](https://github.com/scttfrdmn/cargoship/issues/1959)). The sweep
  and `cargoship delete` leave the rest. They may be your only copy of those
  files: see [Copies at the bucket root from before
  v0.52.0](#copies-at-the-bucket-root-from-before-v0-52-0) before you remove
  them ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)).
- Before v0.52.0 a direct upload to a prefix with an interior `//`, or a `.`
  or `..` segment (`s3://b/x//y`), stored its files under the prefix cleaned,
  `x/y/uploads/<upload-id>/files/…`, apart from its manifest under
  `x//y/uploads/<upload-id>/`, so the sweep never saw a stopped run's files.
  They are stored beside the manifest now. A resume of a run from before the
  upgrade skips each file that run stored, where it stored it
  ([#2052](https://github.com/scttfrdmn/cargoship/issues/2052)). Under
  `--auto-tier` the budget records each such file in the class S3 holds it
  in, as for any other skipped file
  ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)). The sweep
  lists `x/y/uploads/<upload-id>/files/` too, for the files that run stored
  before its first partial-manifest save, or after its last, and so never
  recorded ([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)).
  That prefix holds the uploads stored there, so the sweep deletes such a
  file, as it deletes one under the upload's own root (dated before the
  resume, named by no manifest), only when no upload's manifest is stored in
  any upload root the file's key is in, the rule `cargoship delete` follows
  there. That is `x/y/uploads/<upload-id>/`, any `…/uploads/<id>/` below it,
  and any above it when the prefix has an `uploads/<id>/` segment of its
  own. A key with a `.`, `..` or empty segment below that root is kept. So
  is a file in a root below `x/y/uploads/<upload-id>/` that holds no
  manifest, named on stderr (`…: each is in an upload root below this
  upload's that holds no manifest. …`) and counted by the budget. An upload
  stored at `x//y/uploads/<upload-id>/files/s` keeps the `//` of its parent,
  so a direct run of it before v0.52.0 stored its files under
  `x/y/uploads/<upload-id>/files/s/uploads/<other-id>/`, and its manifest
  under `x//y/…/s/uploads/<other-id>/`, where nothing listed from the file
  looks ([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)). Or it
  is the upload's own, from under a source directory named `uploads/`, which
  you can delete if no upload is stored at that prefix, as above. It
  aborts a multipart upload a stopped run left open there by the same rules,
  except that one in a root below that holds no manifest is aborted, and by
  the rules above for one under the upload's own root: initiated before the
  resume, and quiet for 15 minutes.
  A file in an upload root there that holds an object named like a
  manifest is kept, named on stderr (`…: each is in an upload root that
  holds an object named like a manifest, s3://…, which may be another
  upload's, and no name tells whether they are this upload's files or that
  upload's. …`), and counted by the budget, which errs high where it is that
  upload's. A multipart upload there is left, named, and the budget counts
  its parts. The name is no proof of whose they are: a planted
  `manifest.json.gz` would make the upload's own files look like another
  upload's. Before v0.55.0 the sweep left them out, and the budget didn't
  count them
  ([#2821](https://github.com/scttfrdmn/cargoship/issues/2821)).
  If a root can't be checked for a manifest, the upload is left, named on
  stderr, and the budget counts its parts. The sweep
  keeps the stopped run's copy of each file the resume stored again, under
  `x//y/uploads/<upload-id>/files/`. The two keys are one with their slashes
  collapsed, and a store can hold them as one object, so deleting the copy
  could delete the resume's file. It names those copies on stderr,
  `⚠️  Kept <n> files (<size>) a stopped run left in s3://<bucket>/x/y/uploads/<upload-id>/files/,
  … each has the key, its slashes collapsed, of a file this upload stores in
  …`, and the budget counts them. S3 keeps the two keys apart, so there each
  copy is a second one, billed. Delete them with `aws s3 rm` once you know
  your store keeps the keys apart, as S3 does. Since v0.52.0 `cargoship
  delete` removes them with the upload, and `cargoship dataset prune` with
  each version it prunes. Their dry runs list them. Each removes a copy only
  when no upload's manifest is stored in an upload root its key is in, as for
  any object at an earlier release's key. A file and its copy may be one
  object, so they go or stay together. `delete` refuses an upload another
  upload's manifest depends on, as it always has; with `--allow-dependents`
  it removes each copy with its file. `dataset prune` never removes the copy
  of a file another upload's manifest names, or that a version it keeps
  reads. Each keeps a copy in an upload root below
  `x/y/uploads/<upload-id>/`, as the sweep does, and names what it keeps
  ([#2126](https://github.com/scttfrdmn/cargoship/issues/2126)). Where S3
  denies listing `x/y/uploads/<upload-id>/files/`, as it does a role whose
  `s3:ListBucket` has an `s3:prefix` condition on `x//y`, it leaves the
  copies, with a warning on stderr, and deletes the rest. The warning names
  each copy it would have removed, since once the manifest is gone nothing
  names them: answer no at the prompt, allow `s3:ListBucket` on `x/y/`, and
  run it again. After a `--yes` or `--force`, check that
  `x/y/uploads/<upload-id>/` holds no `manifest…` object, then remove them
  by hand, as for [the copies at the bucket
  root](#copies-at-the-bucket-root-from-before-v0-52-0). With a budget
  store, it doesn't record that upload's deletion, and says so, and `budget
  reconcile --apply` keeps its entries open while that root holds objects,
  or S3 denies listing it (see [Budgets](/guides/cost/budgets)). A lifecycle
  rule on `x//y` doesn't reach them (see [Lifecycle
  policies](/guides/cost/lifecycle#tagging-data-that-s-already-uploaded)).
  If the root can't be listed,
  the resume warns and the files stay. If the root's manifests can't be
  listed, the files are kept, named, and counted. A cycle's resume names and
  counts what it would delete there, in its one line (below).
- A direct upload from v0.31.0 through v0.43.x stored each file at
  `uploads/<upload-id>/<path>`, without the `files/` segment
  ([#1020](https://github.com/scttfrdmn/cargoship/issues/1020)), and saved
  no partial manifest
  ([#1318](https://github.com/scttfrdmn/cargoship/issues/1318)). Nothing
  records which files a stopped run of one stored, so its resume says
  `📦 No saved progress for <upload-id> in S3 — starting a fresh upload.`
  and stores every file again, under `files/` or in chunks. The stopped
  run's copies stay where they are: the resume deletes none of them, those
  under `files/` or `shard-<n>/` included (the next item). Since v0.54.0 it
  says them on stderr, once its manifest is
  stored, `⚠️  Kept <n> objects (<size> in <class>) under
  s3://<bucket>/<prefix>/uploads/<upload-id>/ at keys a direct upload before
  v0.44.0 stored its files at, which no manifest names (#2312). …`, lists
  their keys in `~/.cargoship/legacy-copies/<upload-id>.txt`, and gives them
  in the summary (`Kept, pre-v0.44.0: …`) and in `--json` as `legacy_kept`
  ([#2312](https://github.com/scttfrdmn/cargoship/issues/2312)). Before
  v0.54.0 nothing said them. They stay billed until you remove them, and the
  budget doesn't count them. See [Copies a direct upload before v0.44.0
  left](#copies-a-direct-upload-before-v0-44-0-left) to remove them. A
  ghostship cycle's resume says them the same way. The resume doesn't say:
  - an object at the upload's root whose name starts with `manifest.`, such
    as a copy of a source file named `manifest.json`: one of the upload's
    manifests can be at that key;
  - the copies under a prefix with an interior `//`, or a `.` or `..`
    segment (`x//y`), but for those under `files/`: such a run stored them
    under the prefix cleaned, `x/y/uploads/<upload-id>/<path>`, which the
    resume doesn't list for them. Look for them there, outside `files/`, as
    the section below describes.
- **Such a run's copy under `files/` or `shard-<n>/`.** That run stored a
  source file whose path starts with `files/` or `shard-`, from a top-level
  directory named `files` or under a top-level entry named `shard-…`, at
  `uploads/<upload-id>/files/…` or `uploads/<upload-id>/shard-…`, where a
  release since v0.44.0 stores its own files and chunks, so nothing in its
  key tells it from what a stopped run of this release left. Since v0.54.0
  the resume HEADs each object there that it would delete, or that it
  would keep for another reason, as a second copy of one of its files or
  one in an upload root below its own, and keeps one that carries the
  `cargoship-file-path` metadata such a run gave each copy: it is said,
  listed and counted with the others (the item above), one in an upload
  root below after the keys file's `# check first` line. Under a prefix
  with an interior `//`, or a `.` or `..` segment, the same goes for one
  under `x/y/uploads/<upload-id>/files/`. One whose HEAD fails, for any
  reason but a 404, is kept too, said in a warning of its own, and counted
  by the budget as an object the resume couldn't delete. Before it stores
  anything, the resume also refuses to store a file or chunk at the key of
  such a copy, or of an object whose HEAD fails, which would replace it, as
  when the source holds both `a.txt` and `files/a.txt`: `refusing to resume
  upload <upload-id> (#2312): 1 object is a copy a direct upload before
  v0.44.0 stored of a file, … (where it would store a.txt)`. Copy that copy
  out, delete it, and resume again. For an object whose HEAD S3 denied,
  grant the run `s3:GetObject` on it, which a HEAD needs, or check its
  credentials, as a HEAD's 403 has no body to tell expired ones apart;
  for one whose HEAD failed otherwise, as on `SlowDown`, resume again. If the upload's
  root can't be listed for that check, the resume warns and goes on. The
  check HEADs, 16 at a time, each object there that no partial manifest
  names at a key this resume stores a file or chunk at. A stopped direct
  upload from v0.44.0 through v0.46.x saved no partial manifest, so its
  resume HEADs each file it stored whose source file is still there: at S3
  Standard's $0.0004 per 1,000 requests, about $0.20 and some minutes for
  500,000 files, before it stores anything. A copy that another upload's
  manifest names, as a version `cargoship dataset prune` compacted names
  the objects of the versions it removed, is that upload's data: the
  resume keeps it and says so, as for its other objects (above), and
  lists it neither in the warning of copies to remove by hand nor in the
  keys file. It refuses to store
  over one, by the rule above: `refusing to resume upload <upload-id>
  (#2381): upload <id> names 1 object stored under its ID, …`. When those
  manifests can't all be read, it keeps and counts every copy instead, and
  its refusal says to check that none names a copy before you delete it.
  A resume before v0.54.0 deleted such a copy, or stored a file over it,
  with no word. A ghostship cycle's resume deletes
  nothing, and names and counts them in its one line; it doesn't check
  before it stores, as its writer's role can't HEAD what it stored.
- A resume of a `cargoship ghostship run` cycle deletes and aborts nothing,
  not even its own partial manifest or the stored chunks it left out of its
  manifest (below), since the writer's role can't, by design. It names what it
  leaves in one line, `⚠️  This writer's role can't delete, by design, what
  upload <upload-id> leaves under …`, and the budget records the objects
  ([Ghost Ship](/enterprise/ghost-ship#lifecycle-hygiene-the-agent-never-cleans-up)).
  Every cycle's state records that it is a cycle's, and which: since v0.58.0
  a state that records a version it builds on, or files deleted since it,
  and neither a cycle nor the upload's `--allow-mixed-roots` is refused
  ([below](#a-state-that-can-t-be-used)), and no longer resumed as an
  upload's ([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)).

A resume that completes stores what an uninterrupted run of the source as it is
then would store. A stored chunk whose files changed is uploaded again. Since
v0.52.0 a file deleted from the source before the resume is left out of the
version, though the interrupted run stored it
([#1959](https://github.com/scttfrdmn/cargoship/issues/1959)):

- The chunk that held it isn't skipped, so its other files are uploaded again
  in new chunks. Once the final manifest is stored, the old chunk is deleted;
  in direct mode, the file's own object is. Before v0.52.0 the version listed
  the deleted file and kept the chunk, so its other files were stored, and
  billed, twice. A chunk replaced because its files changed is deleted the
  same way. One deleted from a class with a minimum storage duration is
  booked as the sweep's deletions are (above), in the same `💰 Budget store:
  closed …` line ([#2049](https://github.com/scttfrdmn/cargoship/issues/2049)).
  Its class is the one S3 lists it in, with or without `--auto-tier`, so a
  chunk a lifecycle rule moved since it was stored, to `GLACIER` after 90 days
  for one, is booked there. The resume reads it with one `HeadObject` of each
  object it deletes, before the delete, on a bound of its own. If a read
  fails, is denied or runs out of time, it warns once and books the class
  configured, and the delete still goes out; if a lifecycle rule moved the
  object, S3 may then bill more than is booked. The warning names the first
  error S3 denied, if it denied any, so a policy to fix isn't hidden, and
  once the bound runs out no more reads are sent. An object S3 doesn't hold
  (a 404) is booked as nothing.
- A version built on another (`upload --incremental`, or a sync resumed with
  `cargoship resume`) leaves it out too. If the sync tracks deletes
  (`--track-deletes`), the version records the file deleted, as a sync of the
  source would, so the dataset no longer has it. Otherwise the dataset keeps
  the copy of the version it builds on, as after an incremental run, which
  records no deletions. Before v0.52.0 the dataset had the deleted copy.
- An object the resume can't delete stays billed, and no manifest lists it.
  The resume names it on stderr,
  `⚠️  Could not delete s3://<bucket>/<key>, …: … it stays billed until you
  delete it; the budget counts it`, and the budget records it with the
  upload, so the record errs high, not low. Delete it with
  `aws s3 rm s3://<bucket>/<key>`. Before v0.52.0 the line was on stdout, and
  the budget didn't count the object. A resume of a `cargoship ghostship run`
  cycle doesn't try: it names such objects in its one line about what it
  leaves (above), and the budget counts them the same way.
- The resume reads each object's key from the partial manifest, and deletes
  only the upload's own objects: a chunk under its
  `uploads/<id>/shard-<n>/`, or a file under its `uploads/<id>/files/`
  ([#2113](https://github.com/scttfrdmn/cargoship/issues/2113)). Any other
  object an entry names is kept. That covers another upload's file or chunk,
  an object outside every upload, and a key with a `.`, `..` or empty
  segment below the root: `⚠️  Kept s3://<bucket>/<key>, …: it isn't a chunk
  or file in upload <id>'s own root, …`. It also covers an object in the
  upload's root that isn't one of its chunks or files there, such as its
  manifest: `⚠️  Kept s3://<bucket>/<key>, …: it is in upload <id>'s root,
  …, but isn't one of its chunks or files there`. The budget counts neither.
  A file that a run before v0.52.0 stored under the prefix as `path.Join`
  cleaned it (above) is deleted there unless an upload's manifest is stored
  in its root, the rule `cargoship delete` follows there. So is one stored at
  the bucket root for a prefix that cleans to it, such as `x/..` (below),
  which `cargoship delete` leaves. If that root can't be listed, the file is
  kept, and the budget counts it. A ghostship cycle's line leaves out the
  objects that aren't the upload's own too, so it never asks for another
  upload's object to be deleted.
- Each file left out is named on stderr: `⚠️  <n> files upload <id> stored
  are not in <source> now, so the resume leaves them out of the upload:`,
  then the first ten paths, relative to the source, and `and <k> more`. A
  version that tracks deletes adds `, and records them deleted`.

Since v0.52.0 that holds on every resume
([#1959](https://github.com/scttfrdmn/cargoship/issues/1959)):

- **The files to store are worked out again.** `cargoship resume` and
  `create upload --resume` of an upload that builds on another version
  (`upload --incremental`, or a sync) compare the source with that version
  when they start, as `upload --resume --incremental` does, instead of taking
  the files the interrupted run planned to store. A file added, changed or
  renamed since the interruption is stored. A file the interrupted run
  planned that is still in the source stays in, so a change only
  `sync --checksum` found isn't lost. When the plan differs, the resume says
  so on stderr: `📝 <source> changed since upload <id> was interrupted: …`.
  If the version it builds on can't be read, the resume exits `1`, names that
  version, and stores nothing. Before v0.52.0 a file renamed since the
  interruption was left out under its old name and not stored under its new
  one, so the version held its content under neither name. A full upload's
  resume scans the whole tree, as it did. Since v0.53.0 the plan leaves out
  what a sync's `--exclude` patterns match, as the sync's own scan does, and
  doesn't read an excluded directory
  ([#2197](https://github.com/scttfrdmn/cargoship/issues/2197)). Before, it
  counted the excluded files, said the source had changed when only they
  had, and was refused by an excluded directory it couldn't read; none of
  them was stored.
- **So are the deletions of a sync that tracks them.** With `--track-deletes`,
  the version records the files deleted from the source as it is now: one
  deleted since the interruption is recorded deleted, and one the
  interrupted run recorded deleted that is back in the source isn't. Before
  v0.52.0 the resume recorded the interrupted run's deletions, so a file put
  back dropped out of the version, and the old name of a file renamed since
  stayed in it. The deletions are held to the guard the sync ran with
  (`--max-delete-percent`, `--allow-empty-source`), which the resume state
  saves: over the cap, the resume exits `1` before it stores or deletes
  anything, and keeps its state. Check the source, then run the resume
  again. If the files are really gone, remove the state with
  `cargoship resume clean <upload-id>`, delete what the upload stored with
  `cargoship delete s3://<bucket>/<prefix>/uploads/<upload-id>` once nothing
  under it has been written for 15 minutes (`delete` refuses sooner), and run
  the sync again with a higher `--max-delete-percent`, which records them
  deleted. A state saved before v0.52.0 records no guard, so the default 50%
  cap applies. Nor does it record whether the sync tracked deletes: one
  that records deletions resumes as a sync that tracks them, but one from a
  `--track-deletes` sync that had recorded none resumes as a sync that
  doesn't, as it did before v0.52.0. A file deleted since the interruption
  then stays in that version, and the next `--track-deletes` sync records it
  deleted.
- **The source as the upload records it.** A resume given the source by
  another spelling of the same directory, a case variant on a file system
  that ignores case or a path through a symbolic link, scans it as the upload
  recorded it. Before v0.52.0 it found none of the stored files, deleted the
  objects that held them, and stored them again under paths a restore wrote
  out in full (`Volumes/Data/src/a.dat` under the restore directory).
- **A source with none of the stored files is refused.** If the interrupted
  run stored at least one file and the source holds none of them now, as a
  volume that isn't mounted or another directory doesn't, the resume exits
  `1` before it stores or deletes anything, and keeps its resume state. The
  message names the source the upload records. Check that the volume is
  mounted and that it is the directory the upload is of, then run the same
  command again. If the source really no longer has those files, the upload
  has nothing to finish: remove its state with
  `cargoship resume clean <upload-id>`, delete what it stored with
  `cargoship delete s3://<bucket>/<prefix>/uploads/<upload-id>`, and start a
  fresh upload. `cargoship resume`, `create upload --resume` and
  `upload --resume --incremental` of an incremental upload refuse the same way
  when none of the files it was storing is in the source and nothing else
  changed since the version it builds on. For a sync that tracks deletes,
  the message says how many files of that version are gone too; if they
  really are, remove the state and delete what the upload stored as above,
  then run the sync again, which records them deleted. Before v0.52.0 such a
  resume left every stored file out of the version, deleted the objects that
  held them, and exited 0.
- **So is one with most of them gone** (since v0.53.0,
  [#2204](https://github.com/scttfrdmn/cargoship/issues/2204)). If more of
  the files the interrupted run stored are gone than sync's deletion cap
  allows, the resume exits `1` the same way, before it stores or deletes
  anything, and keeps its state. The message says how many are gone and names
  the first five, relative to the source:
  `refusing to resume upload <id>: <n> of the <m> files it stored from <source> are not there now, over the default 50% cap: …`.
  A source that is partly missing, such as a share with one sub-mount gone,
  looks like this.
  The cap is the `--max-delete-percent` the sync ran with, or a watch path's
  `max_delete_percent` for a `cargoship ghostship run` cycle, which the resume
  state saves; one set to `100` turns the cap off, as for sync. Since v0.54.0
  an `upload --incremental` run with `--max-delete-percent` saves its cap too,
  and the message names it as the upload's. For any other upload, or a state
  saved before v0.52.0, it is 50%, fixed: a resume takes no flag to change it.
  Check that the source is whole and run the resume again. If the files
  really are gone, clean up and start a fresh upload or sync as above. Up to
  the cap the resume goes ahead and leaves out the files that are gone (above).
  Before v0.53.0 only a source with none of them was refused: with one there,
  the resume left the rest out of the upload, deleted the objects that held
  them, and exited 0.

## Re-run the same command

Run the **same** `cargoship upload` command again (same source, same destination).
What happens next depends on where it runs:

- **In a terminal**, CargoShip shows the interrupted upload and asks
  `Resume this upload? [Y/n]`. A "no" starts a new upload, whatever the
  command's flags. After a "yes", the flags are checked against what the
  resume keeps (see [What a resume keeps](#what-a-resume-keeps)). If they
  can't resume it, it exits `2`, and since v0.52.0 the message says that
  answering no starts a new upload instead. With `--resume` there is no
  prompt, and the flags are checked at once.
- **In a script, cron job or CI** (no terminal on stdin), it doesn't ask and
  doesn't resume. It prints `Non-interactive terminal detected - skipping resume
  prompt and starting a fresh upload`, names `--resume`, and starts a **new**
  upload with a new ID. The partial upload stays in S3, and is billed, until you
  resume or delete it.

So in automation, always pass `--resume`:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --resume
```

`--resume` resumes a matching interrupted upload without prompting, and is harmless
when there is none: it says `--resume: no interrupted upload of … to resume;
starting a new upload` and starts one. The prompt is also skipped, and a fresh upload started, when
the saved state is older than 7 days or less than 1% complete; `--resume` still
resumes those. When the saved states can't be read at all, as from a state
directory (`~/.cargoship/state`) the user can't read, `--resume` can't tell
whether there is an upload to resume, so it exits `1` and uploads nothing
(since v0.54.0, [#2385](https://github.com/scttfrdmn/cargoship/issues/2385)).
Before, it warned and started a new upload of every file. So too when a state
file can't be read, as a corrupt one, and it may be the upload's: no readable
state of the upload is found, or the one found completed, or the skipped file
was saved after the one found was last saved, so it may be a later run of the
same upload. The message names each file, to fix, move aside, or remove with
`cargoship resume clean <upload-id>`. An interrupted state of the upload is
resumed beside a skipped file saved before it, with a warning.

::: warning States saved before v0.51.0
A state saved before v0.51.0 recorded 0 files and 0 bytes in total, so it always
looked 0% complete: re-running the command never offered to resume it, and
`cargoship resume` checked the budget for 0 bytes. Resume such an upload with
`--resume` or `cargoship resume <upload-id>`.
:::

::: warning A failed upload is not resumable
Resume is for an upload that was **killed**. An upload that fails on its own (a
chunk that couldn't be uploaded, a file it couldn't read, a scan error) deletes the
objects it uploaded and exits non-zero, so the next run starts over. A resumed run
that fails keeps the chunks earlier runs stored, so you can resume it again.
Since v0.52.0 `✅ Cleanup complete: <n> objects deleted` counts only the objects
S3 held; before, it also counted a chunk whose upload never landed
([#2004](https://github.com/scttfrdmn/cargoship/issues/2004)). Every key S3
refuses to delete is still named. One that the upload's listing didn't show,
such as a chunk whose upload landed after it, is counted apart: `S3 refused to
delete <n> more that its listing didn't show, which a PUT that landed since
may have stored`. Since v0.58.0 the cleanup deletes nothing when a final
manifest of the upload is stored, or when S3 won't say whether one is (see
[One run of an upload at a time](#one-run-of-an-upload-at-a-time)).
:::

### A state that can't be used

Since v0.58.0 a resume state has one schema, the one v0.58.0 saves, and a
field every state records is required
([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)). A state that
lacks one isn't read as an older release's: it is refused. That is a state
that records:

- no key that every state records, at any depth: one whose field has no
  `omitempty` in the state's JSON, such as `encrypt_manifest`,
  `settings.file_checksums`, `settings.frame_size` or a shard's `shard_id`.
  Read as `false` or `0`, a missing `encrypt_manifest` resumed an
  `--encrypt-manifest` upload with a plaintext manifest;
- no `settings`;
- a `settings.cycle` other than `sync` or `ghostship`;
- files deleted since the version it builds on (`settings.deleted_paths`),
  and no `settings.cycle`: only a sync or an agent's cycle records them;
- a `settings.cycle` and no `settings.track_deletes`, which every cycle
  records: a resume took such a state for one that tracks deletes when it
  recorded a deletion, and for one that doesn't otherwise;
- a version it builds on (`settings.previous_upload_id`), and neither
  `settings.cycle` nor `settings.allow_mixed_roots`, which
  `upload --incremental` records;
- a `settings.frame_size` other than `0` below 64 KiB.

CargoShip saves none of these, so such a state was damaged or edited by
hand. `cargoship resume <upload-id>`, `upload --resume` and `create upload
--resume` of its upload exit `1`, and so do `resume list` and the `resume
clean` forms without an ID, once they have listed or cleaned the rest. Each
names the state file and the field, and the way on, once:

```text
the resume state of upload <upload-id> can't be used: its file, ~/.cargoship/state/<upload-id>.json, records a settings.frame_size of 16 bytes, which is neither 0 nor at least 64 KiB; `cargoship resume clean <upload-id>` removes it
```

A run that only looks for a state to resume, such as `upload` without
`--resume`, warns of it and passes over it. Nothing deletes or writes over
the file: since v0.58.0 each save of a state, and each removal of one,
reads it first, and keeps one a read refuses for any reason but that it
isn't there, one that isn't JSON or can't be read included, as it is
([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)). A resume
whose state becomes so before its first save is refused, and a ghostship agent
keeps such a state of a failed cycle, and says so.
`cargoship resume clean <upload-id>` removes it, with its parent
snapshot; what the upload stored stays in S3 until you
[delete it](#deleting-an-interrupted-upload).

A parent snapshot that lacks a key every snapshot records, or that holds a
final manifest it records no ETag of and nothing else of, isn't refused:
`resume clean` would remove the upload's progress with it. The resume warns,
naming its file and what it lacks, and takes the snapshot anew, as it does
for one it can't read ([below](#what-a-resume-keeps)), so it can't see a
rewrite of the version it builds on made before then. A parent snapshot is a
cache of the version's listing, so the new snapshot replaces the file, and
the resume says so once, naming it. So does one that isn't JSON. One the
file system won't read is kept: the new snapshot isn't saved over it, and
the upload's state is kept with it when it would be removed, until you
remove the file the warning names, or run `cargoship resume clean
<upload-id>`. A resume refuses one the format floor refuses, a later
release's included, before it writes anything.

### What a resume keeps

- **Encryption.** A resume uses the KMS key and `--encrypt-manifest` setting the
  upload started with, so you needn't repeat them. A resume that would change
  them exits `2`: a different `--kms-key-id` (or `storage.kms_key_id` in the config
  file), a key or `--encrypt-manifest` added to an upload that started without
  one, or `--kms-key-id ""` or `--encrypt-manifest=false` on one that started
  with it. Use `--force-restart` to start a new upload instead. Before v0.51.0 a
  key or `--encrypt-manifest` added at resume was taken, so the chunks stored
  before the resume and after it were encrypted differently. `create upload
  --resume` follows the same rules for `--kms-key-id`, against the key the
  upload's partial manifest records; run it without `--resume` to start a new
  upload instead. Before v0.52.0 it stored the rest of the chunks without the
  key when `--kms-key-id` wasn't repeated, while the manifest recorded the key.
  The key is compared as written: an alias, key ID or ARN of the same key counts
  as another, so leave `--kms-key-id` out to take the upload's own, unless
  `storage.kms_key_id` names another key. A key from
  `storage.kms_key_id` isn't dropped by leaving the flag out, so that refusal
  names `--kms-key-id <the upload's key>` (or `--kms-key-id ""` for an upload
  started without one), which overrides the config file.
  `security.require_encryption` is checked against the key the resume takes,
  by `upload --resume`, `create upload --resume` and `cargoship resume` alike.
  So a resume without `--kms-key-id` of an upload that has a key isn't
  refused. A resume of an upload started without a key exits `2`, since a
  resume can't add one, and the message names how to start a new upload with
  a key. Before v0.52.0 `upload --resume` checked the key its flags gave: it
  refused the first, and told the second to pass a key that the resume then
  refused.
  A resume of another source's upload is refused for that first, whether the
  partial manifest or the local resume state records the source. A partial
  manifest that records no encryption is resumed with the key the local resume
  state records, and one whose encryption the local state contradicts is
  refused (exit `1`). An upload started with `--encrypt-manifest` is refused
  (exit `2`), naming `cargoship resume <upload-id>`, on the host that started it
  when only its encrypted partial manifest is there. Without the local state,
  only the partial manifest, if there is one, records the key, and anyone who
  may write to the bucket can store that, so the objects the upload stored show
  it: since v0.54.0 `create upload --resume` reads how up to 8 of them are
  encrypted, the oldest chunks first, and exits `2` when one is under a KMS key
  the run wouldn't store the rest under (the key it takes, or, with no key, the
  bucket's default encryption), naming that key
  ([#2364](https://github.com/scttfrdmn/cargoship/issues/2364)). When they
  can't be checked, it exits `1`, naming what the check takes (`s3:ListBucket`,
  `s3:GetObject`, `s3:GetEncryptionConfiguration` or `kms:DescribeKey`) and any
  object it read under a KMS key, unless `--kms-key-id` names the key (`""` for
  none, which is right only if that key is the bucket's default). Pass it only
  for an upload started without `--encrypt-manifest`: `create upload` writes its
  manifest in plaintext, and nothing here tells whether it was. Before, it
  started the upload afresh under its ID and stored its chunks again without
  the key. A local resume state that
  can't be read (a corrupt file), or a HEAD of the encrypted partial manifest
  that S3 refuses, fails the resume (exit `1`) rather than counting as none:
  for the state, remove it with `cargoship resume clean <upload-id>` (since
  v0.53.0; before, remove the file under `~/.cargoship/state/`), or run
  without `--resume`. An `--upload-id` that can't name an upload (`..` or a `/` in
  it) exits `2` before any request. Since v0.52.0, `create upload` with
  `--upload-id` and no `--resume` exits `2` as well, before any request: it
  applies only to a resume, and the run was a new upload under a new ID
  ([#1648](https://github.com/scttfrdmn/cargoship/issues/1648)). An empty
  `--upload-id` asks for nothing, so it is accepted
  ([#1834](https://github.com/scttfrdmn/cargoship/issues/1834)).
  `--skip-existing`, deprecated since v0.53.0 when every resume began to check
  the objects it skips
  ([#2201](https://github.com/scttfrdmn/cargoship/issues/2201)), is gone since
  v0.58.0: an unknown flag, exit `2`.
- **Storage class** (since v0.52.0). `upload --resume` stores the rest of the
  upload in the storage class it started with, as `cargoship resume` does,
  whatever `--storage-class` or the config file defaults to now. An
  `--auto-tier` upload resumes with `--auto-tier`, and tiers the rest by the
  `--tier-hot-days`, `--tier-cold-days`, `--tier-archive-days`, `--tier-max`
  and `--tier-strategy` it started with, not by the flags' defaults. These
  exit `2`: a `--storage-class` that names another class, a `--tier-*` flag
  with another value, `--auto-tier` added to an upload that started without
  it, and `--auto-tier` left off one that started with it. Use
  `--force-restart` to start a new upload instead. Before v0.52.0 the rest went
  to the flag's default class, beside chunks stored in another, and an
  `--auto-tier` resume tiered by the flags as given.

  `create upload --resume` keeps the class too, from the upload's local resume
  state, and checks the budget and records the cost in it
  ([#1887](https://github.com/scttfrdmn/cargoship/issues/1887)). A
  `--storage-class` that names another class exits `2`; run it without
  `--resume` to start a new upload instead. It resumes an `--auto-tier` upload
  tiered, and `--storage-class` on one exits `2`. It checks that upload's budget
  at the dearest class the tiers can reach, and records the cost per class.
  Before v0.52.0 the rest went to `--storage-class`'s class, `STANDARD` by
  default, and the budget and the ledger priced it there.

  Without the local state (on another host), `create upload --resume` finds the
  upload by its partial manifest, which records no class. So it lists the
  objects the upload stored, one request per 1,000 objects, and keeps the class
  they are in ([#1896](https://github.com/scttfrdmn/cargoship/issues/1896)).
  The listing shows the class each object is in now, though, and a lifecycle
  rule moves objects to colder classes: CargoShip's own templates move chunks
  to `GLACIER_IR` at 30 days and `DEEP_ARCHIVE` at 180. So a stalled upload's
  objects can be in classes it wasn't started in:
  - Without `--storage-class`, objects in one class are kept in it. If that
    class isn't `STANDARD`, the resume warns that a lifecycle rule may have
    moved them there, and to pass `--storage-class` naming the class the upload
    was started in.
  - A `--storage-class` from which a lifecycle rule can have moved objects
    into every class listed is kept, so the rest is stored in it. S3's rules
    move objects only to colder classes, and not to every colder one
    ([supported lifecycle transitions](https://docs.aws.amazon.com/AmazonS3/latest/userguide/lifecycle-transition-general-considerations.html#supported-lifecycle-transitions)):
    `STANDARD` moves to any; `STANDARD_IA` to `INTELLIGENT_TIERING`,
    `ONEZONE_IA`, `GLACIER_IR`, `GLACIER` and `DEEP_ARCHIVE`;
    `INTELLIGENT_TIERING` to `ONEZONE_IA`, `GLACIER_IR`, `GLACIER` and
    `DEEP_ARCHIVE`; `ONEZONE_IA` and `GLACIER_IR` to `GLACIER` and
    `DEEP_ARCHIVE` only, so neither to the other; `GLACIER` to `DEEP_ARCHIVE`.
    The resume warns of the listed classes that aren't `--storage-class`'s: a
    lifecycle rule may have moved those objects, or the upload was started
    with `--auto-tier`.
  - A `--storage-class` that no lifecycle rule moves objects from into the
    listed class, such as `GLACIER` for objects in `STANDARD`, exits `2`.
  - Objects in more than one class, without a `--storage-class` that explains
    them, exit `2`. They are an `--auto-tier` upload's, or lifecycle moved some
    of them. The message names the `--storage-class` that resumes the upload if
    lifecycle moved them: the listed class a rule moves objects from into the
    others, such as `STANDARD` for objects in `STANDARD` and `GLACIER_IR`. When
    no listed class is one, as for `GLACIER_IR` and `ONEZONE_IA`, it names the
    coldest class that is (`INTELLIGENT_TIERING` there), or a warmer one. The
    class named is the coldest the upload can have been started in: pass the
    class it was started in if that was warmer. Only the objects an upload
    stored count, not its manifests, which are always in `STANDARD`.
    `create upload` takes no `--auto-tier`, and only the local state records an
    `--auto-tier` upload's tiers, so resume one with
    `cargoship resume <upload-id>` on the host that started it, or start a new upload.
  - With nothing stored yet, the rest goes to `--storage-class`'s class.
  - If the listing fails (no `s3:ListBucket`), the resume exits `1`, unless
    `--storage-class` names the class. Then it goes on in that class and warns
    that the class wasn't checked.

  A tiered upload whose stored objects are all in one class so far can't be told
  from an untiered one, and the rest goes to that class. Before v0.52.0 the rest
  went to `--storage-class`'s class.

  A config file whose `storage.default_storage_class` isn't a storage class
  still stops `upload --resume` (exit `2`), though the resume doesn't use it.
  Fix the file, pass the upload's own `--storage-class`, or resume it with
  `cargoship resume <upload-id>`, which doesn't read that setting.
- **Settings.** `cargoship resume <upload-id>` rebuilds every upload setting from the
  saved state, including per-file checksums, exclude patterns and `--tag-chunks`.
  Since v0.53.0 that includes the `--git-metadata` and `--dvc-stage` provenance
  the upload extracted when it started, which `create upload --resume` restores
  too, and `upload --resume` when it isn't given those flags again (given them,
  it records what it extracts now)
  ([#2202](https://github.com/scttfrdmn/cargoship/issues/2202)). Before, the
  manifest of a resumed upload recorded neither, so `restore --git-commit`
  found none of its files. A state saved by an earlier version records
  neither, so its resume still records none.
  Since v0.54.0 `upload --resume` keeps the `--tag-chunks`, `--enable-dedup`
  and `--no-file-checksums` settings the upload started with, as
  `cargoship resume` and `create upload --resume` do, so you needn't repeat
  them ([#2313](https://github.com/scttfrdmn/cargoship/issues/2313)). A flag
  that asks for another value exits `2`: `--tag-chunks` on an upload started
  without it, or `--tag-chunks=false` on one started with it, and so for the
  other two. Use `--force-restart` to start a new upload instead. To tag an
  upload started without `--tag-chunks`, resume it without the flag, and run
  `cargoship lifecycle tag-existing` once it completes. Before, `upload
  --resume` took these from its flags, so a resume without `--tag-chunks` of
  a `--tag-chunks` upload stored the rest of its chunks untagged, which a
  lifecycle rule never moves, and exited `0`. A state saved before v0.44.0
  records none of them, so the flags' are taken. An upload the resume finds
  already completed is held to them too: `upload --resume --tag-chunks` of a
  completed upload stored without the tag exits `2`, rather than saying there
  is nothing to upload while none of its chunks is tagged.
  `upload --resume` keeps the `--compression-level`, `--shard-strategy` and
  `--frame-size` the upload started with in the same way
  ([#2386](https://github.com/scttfrdmn/cargoship/issues/2386)). One that asks
  for another value exits `2`, for example `--compression-level 9` on an upload
  started content-aware, or `--frame-size 1MiB` on one started at the 16 MiB
  default; resume it without the flag, or with the upload's own value. Before,
  `upload --resume` took these from its flags, so a resume without them of a
  `--compression-level 19 --frame-size 64KiB` upload wrote the rest of its
  chunks content-aware at 16 MiB frames. Restore read each chunk either way, but
  the upload's recorded settings didn't describe all of its chunks. A state saved
  before v0.44.0 records none of them, so the flags' are taken. These three only
  shape how chunks are written, so an upload the resume finds already completed
  isn't held to them.
  Since v0.52.0 `create upload --resume` does too, from the upload's local state
  ([#1740](https://github.com/scttfrdmn/cargoship/issues/1740)). Before, it
  resumed with its own settings, so an interrupted `upload --incremental`
  stored the whole tree, not its change set. Without the local state (another
  host), an upload that is a version after its dataset's first exits `2`,
  naming `cargoship resume <upload-id>` on the host that started it: only the
  state records the files the version changes.
- **Budgets.** A resume checks the upload's project budget for the whole
  upload (`--ignore-budget` skips that): what is left to upload, priced from
  now, and what the interrupted runs stored, priced from when the first run
  started, since S3 has billed it from then. Before v0.53.0 `cargoship resume`
  checked only what was left, and `upload --resume` and `create upload
  --resume` priced the whole source from now
  ([#2199](https://github.com/scttfrdmn/cargoship/issues/2199)), so a resume
  may now be refused where it passed. An interrupted upload records no
  cost, so a resume that completes it (`cargoship resume`, `upload --resume` or
  `create upload --resume`) records the whole upload: the bytes of the files
  its objects hold, each once. Before v0.51.0 it left out the chunks the
  resumed run skipped as already stored. Before v0.52.0 it was the manifest's
  total, which counts each file `--enable-dedup` stored once as a duplicate of
  another; it is now what the same upload, uninterrupted, records
  ([#1837](https://github.com/scttfrdmn/cargoship/issues/1837)).
  Since v0.53.0 the record's accrual entry starts when the first run did, and
  books what the interrupted runs stored from then, so the storage between
  the interruption and the resume is no longer left out
  ([Budgets](cost/budgets.md#where-budgets-are-stored)). Since v0.57.0 it
  books the whole upload from when the resume itself began storing, not
  from its record, so the resume's own run isn't left out either
  ([#3011](https://github.com/scttfrdmn/cargoship/issues/3011),
  [Budgets](cost/budgets.md#when-an-upload-s-entry-starts)).
  `cargoship resume` finishes an upload started with
  `--auto-tier` tiered, with the thresholds its saved state records. Since
  v0.52.0 it checks the budget at the dearest storage class `--auto-tier` can
  reach, and records the cost per class, as `upload --auto-tier` does
  ([#1607](https://github.com/scttfrdmn/cargoship/issues/1607)). Each class is
  recorded at the size of the files its chunks hold, including the chunks
  stored before the interruption. Before v0.52.0 it priced the whole upload at
  the upload's one storage class.

  Since v0.52.0 every resume checks the budget of, and records the cost under,
  the project the upload was started under, which its local resume state
  records ([#1896](https://github.com/scttfrdmn/cargoship/issues/1896)). That
  holds for `cargoship resume`, `upload --resume` and `create upload --resume`.
  A `--project` that names another exits `2`. Resume without `--project`, or
  with the upload's own. A state that records no project takes `--project`'s:
  - an upload started without `--project`;
  - a resume without the local state (`create upload --resume` on another
    host);
  - a state that `create upload`, `sync` or a `ghostship run` cycle saved
    before v0.52.0, which didn't record it;
  - a `ghostship run` cycle's state on an agent with no budget store, as
    below.

  Since v0.52.0 a sync cycle's state records its project as well
  ([#1897](https://github.com/scttfrdmn/cargoship/issues/1897)), so
  `cargoship resume` of an interrupted cycle checks the budget of, and records
  the upload under, the project the cycle records its cost under:
  - `sync --project P`'s, `P`;
  - a `ghostship run` cycle's, its writer id, when a budget store exists. A
    cycle records its cost only into a store that exists, so an agent with no
    budget doesn't start one. Its state then records no project, and the
    resume, finding no store either, records nothing.

  Before v0.52.0 a cycle's state recorded none, so `cargoship resume` of an
  interrupted `sync --project P` or ghostship cycle checked only the global
  ceiling, and recorded the upload under no project, where the project's or
  the writer's budget didn't count it.

  The `--tag` values follow the project. A resume of a state that records a
  project records the cost with the `--tag` values the upload was started
  with, and a `--tag` that names others exits `2`. With no project in the
  state, the resume's own `--tag` values are taken. `create upload` takes no
  `--tag`, and records the state's.

  `create upload` now records its `--project`. `create upload --resume` of a
  state that records none records the resume's `--project` in the state it
  saves, so the next resume keeps it. A resume without the state records no
  tags. Before v0.52.0, `upload --resume` and `create upload --resume` recorded
  the whole upload under the resume's `--project`, or none, and with the
  resume's `--tag` values, or none. `cargoship resume` of an interrupted
  `create upload` recorded under no project.
- **Transfer mode** (since v0.47.0). An upload that started as
  [direct objects](/intro/concepts#direct-upload) resumes as direct objects, and
  one packed into chunks resumes into chunks, whatever the tree or the flags would
  choose now. Passing `--direct-upload` or `--force-direct-upload` to resume a
  chunked upload, or `--direct-upload=false` to resume a direct one, exits `2`;
  use `--force-restart` to start a new upload instead. Before v0.47.0 the mode
  was chosen again, which could leave the first run's chunks or objects stored
  but referenced by no file. A `create upload --resume` of a direct upload with
  `--shards` or `--chunk-size-mb`, which shape chunks, exits `2`. Since v0.52.0
  it does so also when only the objects the upload stored show the mode: it
  was interrupted before its first partial-manifest save, and its local resume
  state isn't on this host
  ([#1856](https://github.com/scttfrdmn/cargoship/issues/1856)), or records no
  mode, as every state v0.46.0 and earlier saved
  ([#2022](https://github.com/scttfrdmn/cargoship/issues/2022)). An `upload
  --resume` of a direct upload whose state records no mode, with a flag that
  shapes chunks, such as `--shard-count`, exits `2` too, whether its partial
  manifest or only its objects show the mode. Before, that resume said it
  packed every file into chunks, and resumed direct. When only its objects
  show it, the resume lists them once, and keeps the mode that listing shows.
  A direct upload before v0.52.0 to a prefix with an interior `//`, or a `.`
  or `..` segment, stored its files under the prefix cleaned
  (`x/y/uploads/<upload-id>/files/` for `s3://b/x//y`), so when the upload's
  own folder shows neither files nor chunks, the resume lists that folder
  too. Before, it found no mode: a resume with those flags packed such an
  upload into chunks, and one without them chose the mode afresh
  ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)). If
  the listing fails (`s3:ListBucket` denied, or S3 still failing after its
  retries), nothing tells the mode, so a resume with those flags exits `1`,
  naming the error, and stores nothing: resume without the flags, or fix the
  listing and run the command again. Without the flags, the resume warns
  that it couldn't list the upload, and chooses the mode afresh, as before.
  Before, a listing that failed refused nothing. With the listing denied, the
  resume packed a direct upload's rest into chunks, and the object the
  interrupted run had stored was named by no manifest, and billed. With a
  burst of errors that ended, a second listing found the object, and the
  resume went direct, ignoring the flags.
- **Shard count** (since v0.51.0). A resume uses the shard count the upload
  started with, not the automatic choice, which can differ on another host. A
  `--shard-count` that disagrees exits `2`. Before v0.51.0 the count was chosen
  again, and a resume with a larger one wrote a manifest `verify` rejected
  ("invalid shard ID"). Since v0.52.0 a `create upload --resume` with a
  `--shards` that disagrees exits `2` too
  ([#1887](https://github.com/scttfrdmn/cargoship/issues/1887)), against the
  count the local resume state records, or, with no state on this host, the
  one the partial manifest records. Before, it kept the upload's count and
  ignored the flag.
- **Chunk size** (since v0.52.0). An upload started with `create upload
  --chunk-size-mb N` resumes with chunks of `N` MB, on every resume, so the
  resume packs the files as the first run did and skips the chunks it stored
  ([#1968](https://github.com/scttfrdmn/cargoship/issues/1968)). One started
  without it resumes with adaptive sizes. A `create upload --resume` whose
  `--chunk-size-mb` names another size, or any size for an adaptive upload,
  exits `2`. With only the partial
  manifest (on another host, or with the local resume state lost), nothing
  records the size, so the flag's is taken: pass the first run's
  `--chunk-size-mb` again, or the resume sizes the chunks adaptively and
  stores every file again. Such a resume without `--chunk-size-mb` warns that
  the chunks it stored are found only if it was started with adaptive sizes.
  Before v0.52.0 only `cargoship resume` kept the size: `upload --resume` and
  `create upload --resume` sized the chunks adaptively, matched none of the
  stored ones, and stored every file again.
- **Frame size** (since v0.52.0). `cargoship resume` and `create upload
  --resume` frame the chunks they store at the size the upload's state
  records, and since v0.54.0 so does `upload --resume`
  ([#2386](https://github.com/scttfrdmn/cargoship/issues/2386)). Since
  v0.58.0 a state that records a size other than `0` below the 64 KiB
  minimum `--frame-size` has had since v0.52.0
  ([#1627](https://github.com/scttfrdmn/cargoship/issues/1627)) is refused
  ([below](#a-state-that-can-t-be-used), [#3170](https://github.com/scttfrdmn/cargoship/issues/3170)). Before, the resume
  framed the rest at the 16 MiB default, and warned
  ([#2100](https://github.com/scttfrdmn/cargoship/issues/2100)).
  Before v0.54.0 `upload --resume` framed at its own `--frame-size`, and said
  nothing. Before v0.52.0 `cargoship resume` framed at the
  recorded size, however small, and `create upload --resume` at 16 MiB, as it
  took none of the state's settings.
- **The version it builds on** (since v0.52.0). An upload started with
  `--incremental` resumes as a version of the upload its `--prev-manifest`
  named, and a full upload resumes as a full one. An `upload --resume` whose
  `--incremental` or `--prev-manifest` disagrees exits `2`: a full upload resumed
  with `--incremental`, an incremental one resumed without it, or one resumed
  with the manifest of another upload. Re-run the command the upload was started
  with, use `cargoship resume <upload-id>` (which takes the version it builds
  on from the saved state, and works the change set out again against it), or
  start a new upload with `--force-restart`. Before v0.52.0
  these resumes exited 0. A full upload resumed with `--incremental` was
  recorded with no parent, holding only some of its files.
  - An interrupted `cargoship sync` saves its state the same way, with the
    files it deleted. `upload --resume` can't carry those deletions, so it
    exits `2` for such an upload: resume it with `cargoship resume <upload-id>`.
    Before, the version was recorded without them, and a restore brought the
    deleted files back.
  - If nothing has changed since the version an interrupted `--incremental`
    upload builds on, an `upload --resume` has nothing left to upload. It
    exits `1`, removes the upload's local state, and names the
    `cargoship delete s3://<bucket>/<prefix>/uploads/<upload-id>` that removes
    what it stored. Before, it exited 0 as "No changes" and left both behind,
    so the next run found the upload again. A file it was uploading that the
    source no longer has is no change either, since an incremental upload
    records no deletion; the message says how many there are. If none of the
    files it was uploading is in the source at all, as when the volume isn't
    mounted, it exits `1` and keeps the state instead, as
    [How it works](#how-it-works) describes for a source with none of the
    stored files.
- **The saved state, once complete.** A completed resume removes the local state
  it was started from, also when it found no saved progress in S3 and ran as a
  new upload under the same ID (before v0.51.0 that state stayed, and the next
  `--resume` refused the completed upload).

A completed upload can't be resumed: CargoShip checks for its final manifest and
refuses, because a resumed run would overwrite its chunks and manifest. Since
v0.52.0 that check comes before the checks below. So a completed upload whose
local state was left behind (the run stopped just after its manifest was
stored) is refused as completed, and its state is kept. The checks below no
longer judge it as an interrupted upload, and none of them tells you to delete
it.

Since v0.54.0 two more resumes are refused, exit `1`, before they store
anything ([#2381](https://github.com/scttfrdmn/cargoship/issues/2381)). Most
took a stale or mistyped `--upload-id` on a host without the upload's local
state, and ran as a new upload under its ID:

- **A version `dataset prune` removed.** Prune removes a version's manifest
  and keeps the objects of it that a later version reads, which the version it
  compacted names. A resume under the removed version's ID found no manifest,
  so it stored its files and chunks at those keys, over objects the later
  version reads, and its sweep deleted the rest its own manifest doesn't
  name. The later version no longer restored. A prune before v0.52.0 left
  the removed version's partial manifest, and a resume of it then resumed
  it as interrupted: it stored a changed file over an object the later
  version reads, and deleted the files it replaced, which that version reads
  too. Every resume reads the other manifests under the prefix, and refuses
  when one names an object stored under the upload's ID:
  `refusing to resume upload <upload-id>: none of its manifests is stored
  under s3://<bucket>/<prefix>/uploads/, but upload <id> names <n> objects
  stored under its ID, …`, or `… its partial manifest is stored under …`.
  Start a new upload instead, without `--resume` and `--upload-id`, and
  remove any local resume state of the upload with
  `cargoship resume clean <upload-id>`. For a ghostship cycle or a `cargoship sync`, which
  `cargoship resume` resumes, remove the state: the agent's next cycle, or
  the next sync, starts afresh. A manifest it can't read refuses a resume
  with no partial manifest too, since that manifest may name such an object,
  and such a run stored little or nothing: `… and the manifests stored there
  couldn't all be read …`. Fix the access and retry. A resume with a partial
  manifest only warns then, `⚠️  Could not read the manifests stored under
  …`, as for the other checks of an interrupted upload, and so does a sync's,
  which saves no partial manifest however much it stored. Once its manifest
  is stored, such a resume reads those manifests again. It keeps each object
  that one of them names, of those its sweep would take for a stopped run's
  (above) and those it would delete as left out of its manifest. If they
  still can't all be read, it keeps every such object, says it, and the
  budget counts it. It reads an encrypted manifest with KMS,
  whatever the upload's own encryption. To check, the resume lists the
  objects under the prefix's `uploads/` once, one LIST request per 1,000
  objects, and reads each other upload's manifest once, in the form it is
  stored in. If that read failed, it reads them again once its own manifest
  is stored, up to twice more: before it deletes what it left out of its
  manifest, if it left any out, and in its sweep, unless that read
  succeeded. The first read has a bound of its own, and the second shares
  the sweep's. A signal cuts either short, and the resume then keeps every
  such object, and the budget counts it. A ghostship cycle's resume is checked the same way, but a
  manifest it can't read only warns, since its writer's role may not read the
  others, by design.
- **Another spelling of the prefix.** S3 keys `x//y` and `x/y` apart, and
  `path.Join` cleans both to one path. A direct upload before v0.52.0 to
  `x//y` stored its files under `x/y/uploads/<upload-id>/files/`, apart from
  its manifest under `x//y`, and a store that maps keys onto a filesystem
  holds the objects of the two prefixes as one. The check for a completed
  upload looked only under the prefix as the resume spells it, so a resume
  under the other spelling stored its files where the upload's are, and its
  sweep deleted those its own manifest doesn't name. The resume looks under
  the prefix as `path.Join` cleans it too (the bucket root for `x/..`), and
  under that path with a `./` before it, a `/.` after it, or one `//` or `/./`
  between two of its segments, but for the spelling typed: `x/y`, `./x/y`,
  `x/y/.` and `x/./y` for `x//y`, and `./top` and `top/.` for `top`. For the
  bucket root it looks under `.`. It refuses an upload with
  a manifest there:
  `refusing to resume upload <upload-id> under s3://<bucket>/x/y: it is complete
  under s3://<bucket>/x//y, another spelling of this prefix …`, or, for one with
  only a partial manifest there, `… it was started under s3://<bucket>/x//y,
  …; resume it under s3://<bucket>/x//y, the prefix it was started with`. A
  spelling with more than one such segment, or with a `..` segment, isn't
  looked under. The listings S3 denies are said on stderr, in one line
  that names each spelling, and don't stop the resume. Any other failure, such as a throttle, refuses it, since it says
  nothing of the upload: retry. A ghostship cycle's prefix is its signed
  config's, and isn't checked.

An upload started with `--incremental` builds on another version, and its resume
checks that version as the upload did. Since v0.52.0 that includes
`cargoship resume <upload-id>` and `create upload --resume`, and all three
resumes check it the same way
([#1625](https://github.com/scttfrdmn/cargoship/issues/1625),
[#1740](https://github.com/scttfrdmn/cargoship/issues/1740)). A version the
check refuses unless it is trusted, a plaintext manifest or one sealed under
another key, needs the trust given again, since the resume state records none.
`upload --resume --incremental` takes `--trust-plaintext-manifest` and
`--trust-manifest-key`, and since v0.55.0 so does `cargoship resume`, whose
refusal names them
([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)). The trust
covers the whole chain the resume works its change set out on, not only the
version it builds on. Each `cargoship resume` command a resume names, when it
is interrupted, fails or is refused, repeats the trust flags it was given. For an upload
that builds on no version, `cargoship resume` refuses either flag (exit `2`).
`create upload --resume` takes neither. Its refusal names
`cargoship resume <upload-id>` with the flag, which resumes the same upload
from the same local resume state, since v0.55.0
([#2664](https://github.com/scttfrdmn/cargoship/issues/2664)): run that. Before,
it named `cargoship upload --resume --incremental`, which also needs the
version's manifest as `--prev-manifest`. Before v0.55.0,
`cargoship resume` took neither, and its refusal named that `upload` form
too. The resume checks the version:

- **Compared with the version as the upload found it.** When it starts, the
  upload saves a snapshot of that version (its manifest and data objects, by
  ETag) beside its local state, and the resume compares the version with it.
  Some S3-compatible stores, and proxies in front of S3, give no ETags in
  their listings. On such a store the snapshot holds the ETag a HEAD of the
  version's manifest gave, and the resume HEADs the manifest again: another
  ETag is a rewrite, and so is a HEAD that fails. Where the role may not read
  the manifest, the snapshot holds its size and the time the listing gave as
  its last modified, and the resume compares both: a manifest written over it
  is listed as modified later, even at the same size, and an older one made
  current again, as deleting the current version in a versioned bucket does,
  is listed as modified earlier. Either is refused. Only where the store's
  listings give no times either can one of the same size not be told from
  it, and the resume warns that it can't. A store that lists every object at
  one time, such as the Unix epoch, gives no time either. On a store that
  lists times to the second, a manifest written in the same second as the
  one it replaces can't be told either. A store that lists ETags by the time
  of the resume isn't taken for a rewrite. For a manifest the snapshot holds
  an ETag of, the resume compares that ETag with the one listed. The
  version's other objects, which the snapshot holds no ETag of, are compared
  as on a store that lists none. Before, the resume compared the two listings' empty ETags, and
  saw no rewrite at all
  ([#2081](https://github.com/scttfrdmn/cargoship/issues/2081)).
  The other way round, a store that lists no ETags by the time of the resume,
  though it did when the snapshot was taken, isn't taken for a rewrite either:
  the resume HEADs the manifest and compares the ETag with the one the snapshot
  holds, and refuses a HEAD that gives none as a store that reports no ETags
  now. It refuses one the role may not send too, as nothing then shows the
  manifest unchanged. A check that can't run when the resume starts, as
  there, or when a HEAD of a manifest no listing gives an ETag of is denied
  or gives none, says so: `… couldn't be checked when this resume started,
  before it stored anything: …`. Nothing was deleted and the local state is
  kept, and the refusal names the command to run once the check can run.
  The check at the write compares the same way, and warns, as the resume
  does, of a manifest of its size that it can't tell, unless the resume already
  did. A resume that takes a snapshot afresh, as its upload saved none, holds a
  manifest the role may not read as the upload does
  ([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)).
  An interrupted cycle of `cargoship sync` or of a `cargoship ghostship run`
  agent saves one too
  ([#1773](https://github.com/scttfrdmn/cargoship/issues/1773)). A
  `cargoship sync` that couldn't save it prints a note on stderr when it
  starts, so a sync that completes shows it too. An agent's cycle that couldn't
  save it, and failed leaving a state to resume from, ends its heartbeat
  `last_error` with the note: "…; the snapshot of the version this cycle
  builds on (upload …) couldn't be saved (…), so a resume of this cycle
  (upload …) doesn't see a rewrite of it made before the resume, by `dataset
  prune` or `balance --execute`"
  ([#1848](https://github.com/scttfrdmn/cargoship/issues/1848)). An agent's
  cycle that completes leaves nothing to resume, even when it could neither
  delete its state nor mark it completed, so its heartbeat doesn't carry the
  note. The agent logs it at info instead
  ([#1906](https://github.com/scttfrdmn/cargoship/issues/1906)), so a state
  directory that stays broken still shows. A cycle that failed and left no
  state to resume from either logs it at warn ("…; the cycle failed, and left
  no local resume state either"): every interrupted cycle then uploads again
  what it stored. A state saved
  before v0.52.0 has no snapshot, and neither has one whose upload or cycle
  couldn't list the version or save the snapshot. The warning says which. For
  a state saved since v0.52.0, it says the upload, or the cycle it names,
  couldn't list the version or save the snapshot. A state saved before then
  doesn't record which command started it. One that recorded
  deleted files was a cycle's, so the warning names `cargoship sync` and a
  ghostship cycle. One that recorded none may be an upload's too, so the
  warning names all three: `upload --incremental`, `cargoship sync` and a
  ghostship cycle
  ([#1848](https://github.com/scttfrdmn/cargoship/issues/1848)). A snapshot that can't be read,
  that lacks a key every snapshot records, that holds a final manifest it
  records no ETag of and nothing else of
  ([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)), or that is of
  another version, counts as none. For those the resume takes a
  snapshot when it starts, saves it for a resume after this one, and warns
  that it can't see a rewrite made before then. A later resume that compares
  with that snapshot repeats the warning. It still sees a version whose
  manifest is gone, and any change after the resume starts. Since v0.52.0 it
  also sees a version whose data objects a `cargoship delete` removed: it
  checks the version's manifest in the destination against the objects it
  lists, as `upload --incremental` does when it starts
  ([#1746](https://github.com/scttfrdmn/cargoship/issues/1746)). A version
  built on it would record files as stored that don't restore. If S3 or KMS
  refuses to read the manifest, `upload --resume` checks the `--prev-manifest`
  file it was given instead, as `upload --incremental` does; a refusal then
  can't tell a rebalance from a delete, so it keeps the local state and
  deletes nothing. `cargoship resume`, which takes no file, gets a warning
  and no check. A refusal of a version missing its data keeps the local
  state, and names two deletes, in order: first what the interrupted upload
  stored, since a delete of the version is refused while that upload's
  partial manifest names it; then, if a delete of the version was
  interrupted, the version.
- **Changed before the resume.** If the version was deleted, lost objects, or
  was rewritten by `dataset prune`, the resume exits `1` without uploading
  anything, and keeps the local state: no refusal before the resume writes
  anything removes it. The interrupted upload can't be completed. Delete what
  it stored with `cargoship delete`, and its local state with
  `cargoship resume clean <upload-id>`, as the message says. Then upload again
  with `cargoship upload --incremental`, passing the
  dataset's current manifest as `--prev-manifest`. For a `cargoship sync`
  cycle, run the same sync again instead, and for a `cargoship ghostship run`
  agent's, let the agent run its next cycle: a cycle builds on the dataset's
  current version and records the files the source no longer has, which an
  upload doesn't, so a restore would bring them back. A state saved before
  v0.52.0 doesn't record which command started it. One that recorded deleted
  files was a cycle's, so the message names both cycles' ways on. One that
  recorded none may be an upload's too, so the message names all three
  ([#1848](https://github.com/scttfrdmn/cargoship/issues/1848)).
  `upload --resume` refused a deleted version sooner, as a `--prev-manifest`
  missing from the destination, and exited `2`.
- **Changed while the resume runs.** The new version isn't recorded. What the
  upload stored is deleted, and so is its local state. A resume of a
  `cargoship ghostship run` agent's cycle deletes nothing, since the writer's
  role can't, and keeps the local state: it names what the upload stored, and
  the budget counts it
  ([#2039](https://github.com/scttfrdmn/cargoship/issues/2039), see
  [Ghost Ship](/enterprise/ghost-ship#lifecycle-hygiene-the-agent-never-cleans-up)).
- **Refused before.** An agent's cycle whose version was refused, or a resume
  of one, marks the upload's local state refused, and so does a cycle whose
  check couldn't run. So does a resume of a `cargoship sync` or an
  `upload --incremental` whose version is refused, when its delete of what
  the upload stored fails, as under a policy without `s3:DeleteObject`: the
  state is kept, and the budget counts what is left. Since v0.52.0 a resume
  of it exits `1` before it writes anything, whether or not the state has a
  snapshot, and keeps the local state. It says why the version was refused,
  or that the check couldn't run and nothing showed a change, and what to run
  instead: let the agent run its next cycle, or run the sync or upload again.
  An `upload` of the source doesn't offer to resume a marked state: it starts
  a new upload, and leaves the state for `cargoship resume clean`.
  Before, a resume of one with no snapshot couldn't see the version change,
  and completed the upload on that version as it is now. It would also count
  what the first run stored in the budget a second time
  ([#2055](https://github.com/scttfrdmn/cargoship/issues/2055),
  [#2060](https://github.com/scttfrdmn/cargoship/pull/2060)). A build before
  v0.52.0 ignores the mark.
- **Couldn't be checked.** If listing the version fails just before the
  manifest is written (a `503 SlowDown`, a timeout), nothing shows it changed.
  The version isn't recorded, but nothing is deleted and the local state is
  kept: run the resume again.
- **Its version number taken.** Another upload may have become the version
  this one would be, or a later one, since it started. The resume would then
  give the dataset two versions with one number, so it exits `2`. Delete what
  the upload stored and its local state, and upload again, or run the cycle
  again, as above. A full version of a dataset past its first, saved before
  v0.52.0, was a cycle's: `sync --force` and a ghostship full re-upload saved
  one, and no upload does, since an upload numbers a version only on the
  version it builds on. Its message names both cycles' ways on
  ([#1848](https://github.com/scttfrdmn/cargoship/issues/1848)). The check
  runs before the resume uploads anything, which keeps the local state, and
  again just before its manifest is written, which removes it. A version whose
  dataset can't be determined
  (a legacy chain with a missing ancestor) is taken as its own dataset's, as
  numbering a new version takes it, and the resume names it in a warning. The
  versions are read with KMS, so an encrypted version holds its number whether
  or not the upload resumed is encrypted. Before the resume uploads anything:
  - if listing the versions is denied, the resume exits `1` without uploading
    anything, names the permission the check needs (`s3:ListBucket` on the
    destination's `<prefix>/uploads/` and on the legacy `<prefix>//uploads/`,
    where versions before v0.44.0 stored some manifests), and
    keeps the local state: grant it, then run the resume again;
  - if the listing fails otherwise (a `503 SlowDown`, a timeout), or some
    versions can't be read, it warns and goes on.

  Just before the manifest is written, the check runs again. A version that
  holds the number, among those it reads, exits `2` as above. Otherwise, if
  the listing fails, or a manifest stored since the resume started can't be
  read, the version isn't recorded, nothing is deleted, and the local state
  is kept, as under **Couldn't be checked**: run the resume again. A manifest
  that couldn't be read before the resume started stays a warning, so one
  broken manifest doesn't block every resume.

- **Its version chain.** Once the checks above pass, the resume judges the
  chain of versions the upload builds on as a restore reads it, as
  `upload --incremental` judges its `--prev-manifest`'s. A chain a restore
  would refuse, or one that doesn't resolve (an ancestor's manifest deleted),
  exits `1` before the resume uploads anything, and the local state is kept:
  fix the chain and resume again, or start a new full upload, as the message
  says. A role that can't read the version's manifest gets a warning, and the
  chain isn't judged.
- **Its encryption.** The resume holds the upload's encryption, the one it
  started with, to the version it builds on and to every version of the
  dataset numbered at or after that one, which the upload would follow as the
  newest, as `upload --incremental` does when it starts. A manifest under the
  destination that can't be read counts as one of those, at the encryption
  its HEAD shows. A plaintext upload on version 1, numbered 3 after an
  encrypted version 2 (as v0.51.1 started one), exits `2` before the resume
  uploads anything, and the local state is kept. Start a new upload with the
  key, or a full one, as the message says. Before v0.52.0 only
  `upload --resume` made this check.
- **Its source root** (since v0.52.0,
  [#1827](https://github.com/scttfrdmn/cargoship/issues/1827)). The resume
  checks the directory it uploads against the version it builds on, and that
  version's chain, as `upload --incremental` checks its `--prev-manifest`
  ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)). It applies the
  `--allow-mixed-roots` the upload was run with, which its local state records.
  So a version of another directory, or a chain that already has two roots,
  exits `2` before the resume uploads anything, and the local state is kept,
  when the upload was run without the flag. When it was run with it, the
  resume warns and goes on. So does a resume of a `cargoship sync` or
  `cargoship ghostship run` cycle, which takes no `--allow-mixed-roots`; the
  warning says which it is. Since v0.58.0 a state of an upload that builds
  on a version records the flag, or a cycle, and one that records neither
  is refused ([below](#a-state-that-can-t-be-used), [#3170](https://github.com/scttfrdmn/cargoship/issues/3170)). `upload --resume --incremental` takes
  `--allow-mixed-roots` itself as well. Before, the resumes didn't check the
  root, and `upload --resume` checked it under its own flags only.

Before v0.52.0, `cargoship resume` and `create upload --resume` recorded the
version chained to one that was gone, or numbered as another version already
was, and exited 0. Neither judged the chain. `upload --resume` took a new
snapshot of the version, so it missed a change made before the resume.

## One run of an upload at a time

Two runs of one upload store at the same keys, so one's failure cleanup could
delete chunks the other's manifest names: the other run reported success, and
its upload couldn't be restored. Since v0.58.0 two rules keep that from
happening ([#3137](https://github.com/scttfrdmn/cargoship/issues/3137)):

- **A lock on each upload, per state directory.** A run of an upload holds a
  lock on it, `~/.cargoship/state/<upload-id>.lock`, until its command is
  done with the upload: past the run, through the delete a refused version
  makes, as every delete of what the upload stored holds it. The lock is a
  file in the state directory, so it keeps out only the runs under that
  directory, the ones with the same home directory. See
  [what the lock excludes](#what-the-lock-excludes). A second
  run of the same upload under this state directory, an `upload --resume`
  or a `cargoship resume` started while the first still runs, is refused,
  exit `1`, before it reads or stores anything:
  `upload <upload-id> is already running under this state directory (/home/<user>/.cargoship/state): another process (pid <n> on host <host>, started <time>) holds its lock, <path>. …`.
  Let that run finish, or stop it, and run the command again. A run that
  crashed or was killed holds no lock, since the system releases it as the
  process exits. It may leave the lock file, which is a few bytes and is
  taken by the next run of that upload, or removed with its state by
  [`resume clean`](#cleaning-up). If the message names a process that
  isn't running, the state directory is on a file system that keeps a lock
  past its process, as some network file systems do: remove the file, as the
  message says, and run the command again. A refusal that names no process
  may mean a run is taking the lock right now: run the command again in a
  moment. Every run takes the lock, or is refused, exit `1`, before it
  stores anything: a new upload, a resume (`cargoship resume`,
  `upload --resume`, `create upload --resume`), and one that finds no saved
  progress and starts the upload over under its ID. So when the lock can't
  be taken, as when the state directory can't be searched, written or made
  (a run under `sudo` made it root's, or this user can't write the home
  directory), or there is no home directory to find it in (`HOME` unset, as
  for a systemd system service), the run is refused:
  `refusing to run upload <upload-id>, so nothing was stored: the lock that keeps a second run of it under this state directory (/home/<user>/.cargoship/state) out (#3137) can't be taken: …`.
  A run without the lock would leave no lock file, so a delete that took
  the lock once the directory was fixed could delete what the run was
  still storing. `cargoship delete` of the upload takes the lock too,
  so it doesn't delete what a run of the upload under this state directory
  is storing: while a run holds it, the delete is refused, and its dry run
  says it would be, exit `1`, naming that run's process and host:
  `refusing to delete upload <upload-id>, so nothing was deleted: a run of it under this state directory (/home/<user>/.cargoship/state) is going, as another process (pid <n> on host <host>, started <time>) holds the lock of its runs, …`.
  With `--allow-nested-uploads` it also takes the lock of each upload
  stored in a root nested in its own, whose objects it deletes with its
  own. A delete takes the lock or is refused, exit `1`, whatever the reason
  it can't take it: a state directory that can't be searched, written or
  made, one that is there but isn't a directory (as a symbolic link to
  nothing), no home directory, or any other fault:
  `refusing to delete upload <upload-id>, so nothing was deleted: the lock of the runs of it under this state directory (/home/<user>/.cargoship/state) can't be taken, so whether one is going can't be told: … Check that no cargoship process of upload <upload-id> is running, as any user, and run the delete again once that is fixed`.
  The run's refusal and the delete's name the directory and its fix at its
  own path (for `~/.cargoship/state`: `sudo mkdir -p ~/.cargoship/state`,
  then `sudo chown -R "$USER" ~/.cargoship`, then
  `chmod 700 ~/.cargoship ~/.cargoship/state`), or say to set `HOME`. A
  lock file that is there but can't be opened, as one left by a run of the
  upload as root under `sudo`, refuses the run, the resume or the delete,
  because such a run may still be going. Check that no cargoship process of
  the upload is running, as any user, then remove the file, as the message
  says. A lock file that this user can't open, and that is gone when it
  looks again, or whose create is denied and that is gone when it is opened
  to read, is one a run released as it looked: the run or the delete tries
  the lock once more, and when that finds the same, it is refused. A dry
  run of the delete takes each lock as the delete does, and releases it at
  once, so the two reach the same verdict, with one difference: the dry run
  makes no state directory, as one it made under `sudo` with `HOME` kept
  would be root's, and refuse every later run of the user. Where the state
  directory isn't there, and the delete could make it, the dry run says
  `ℹ️  No lock file of upload <upload-id>'s runs was found under this state directory (/home/<user>/.cargoship/state): it doesn't exist. The delete would create it, then create the lock file there and take the lock. A run of the upload whose state directory was moved or removed while it runs isn't detected`
  and goes on; the delete makes the directory and takes the lock there.
  Where the delete couldn't make it, the dry run is refused as the delete
  is, with its message: under a home directory that isn't there, in one
  this user can't write (as `HOME=/nonexistent`), in a home directory or
  `~/.cargoship` this user can't write, or under a `~/.cargoship` that isn't
  a directory. On Windows the dry run can't tell an access control list
  that keeps this user from making the directory, so there the delete may
  still be refused. A dry run leaves no lock file: a lock
  file that a run left when it crashed, which no process holds, it takes
  and removes, as a run takes it. A run of the upload that starts as the
  dry run holds the lock is refused, naming the dry run's process: run it
  again. `cargoship dataset prune` takes the lock of each version it
  prunes the same way ([#3186](https://github.com/scttfrdmn/cargoship/issues/3186)),
  and the lock of each version it keeps whose manifest it stores again:
  one it compacts, and one it stores again recording the time a read by
  date counts it from. With `--allow-nested-uploads` it also takes the lock
  of each upload stored in a root nested in a pruned version's root whose
  objects it deletes with them. It takes them in one order, sorted by
  upload ID, as delete does, so of two prunes, or a prune and a delete,
  that need the same locks, one goes on and the other is refused. A run
  that holds one, or a lock it can't take, refuses the prune, exit `1`,
  before it compacts, stores or deletes anything:
  `refusing to prune dataset <dataset-id>, so nothing was changed: a run of upload <upload-id>, a version it prunes, under this state directory (/home/<user>/.cargoship/state) is going, …`,
  or `… a version it keeps, which it compacts, …`, or
  `… a version it keeps, which it stores again, …`. A resume of a kept
  version writes that version's manifest, which can name the objects of
  the versions the prune deletes. Its dry run takes the same locks,
  without making the state directory, and is refused the same way.
- **A failed run's cleanup checks for a final manifest first.** Before it
  deletes anything, a failed upload's cleanup checks whether a final
  manifest of the upload is stored. If one is, another run of the upload,
  from any host, completed it while this one ran, and its objects are at
  this run's keys: the cleanup deletes nothing, and says
  `cleanup skipped: a final manifest of upload <upload-id> is stored, …`.
  That run may be a resume on another host, or one that found no saved
  progress and started the upload again under its ID while the interrupted
  run still went on. The check looks at every key a final manifest may
  have, compressed or not, plaintext or encrypted, at the current and the
  legacy location, as a resume's check of a completed upload does. If S3
  refuses or fails the check, the cleanup deletes nothing either. S3 refuses
  a `HeadObject` with 403 to a role without `s3:GetObject`, or one a bucket
  policy denies it, and one of a missing key to a role without
  `s3:ListBucket`. The cleanup keeps the partial manifest and the local
  state, and says
  `cleanup skipped: whether a final manifest of upload <upload-id> is stored can't be told (…)`.
  A resume makes the same check before it writes anything, and is refused
  while it can't tell either, so for a 403 the message names `s3:GetObject`
  and `s3:ListBucket` on the bucket: grant them, or run from a role that
  has them, and the `cargoship resume <upload-id>` it names continues the
  upload. For a throttle, a 5xx or a timeout it says to wait until S3
  answers; for any other answer, to fix what S3 says first. It names that
  resume only when the run held the upload's lock and its local state is
  saved. Without them, as with no home directory to find the state
  directory in, it says what is left under `uploads/<upload-id>/`, that the
  state directory must be fixed first, and the
  `cargoship delete s3://<bucket>/<prefix>/uploads/<upload-id> --dry-run`
  that tells whether another run completed the upload. If it says
  `Will delete upload: <upload-id>`, the upload is completed, by another
  run: don't delete it, since `cargoship delete` deletes a completed upload
  at once. Delete only one it says is interrupted
  (`Will delete interrupted upload: <upload-id>` or
  `Will delete upload with no manifest: <upload-id>`). A run of the upload
  on another host, or under another home directory on this one, can still
  complete it between the dry run and the delete;
  [#3112](https://github.com/scttfrdmn/cargoship/issues/3112) closes that
  window. The same rule holds
  when the check just before an incremental resume's manifest refuses its
  version, as when the version it builds on was deleted while it ran: what
  it stored is deleted only once S3 answers that no final manifest of the
  upload is stored. Otherwise it says
  `Nothing was deleted: a final manifest of upload <upload-id> is stored, …`,
  or `Nothing was deleted: whether a final manifest of upload <upload-id> is stored can't be told (…)`,
  With a final manifest stored, it names the `cargoship resume <upload-id>`
  its kept local state takes up, which finds the upload completed, and its
  budget reservation names the same resume; with no local state, the
  delete's dry run, as the reservation then does. When it can't tell, it
  counts what it keeps in the budget, as a delete that fails counts what it
  leaves, marks its kept local state refused, so no resume completes the
  upload, and names the delete's dry run, as a reservation left then does.

### What the lock excludes

The lock is per state directory, not per machine
([#3210](https://github.com/scttfrdmn/cargoship/issues/3210)). It is a file
in `~/.cargoship/state`, the state directory under the home directory of
the process (`HOME`, or `USERPROFILE` on Windows), so it keeps out only the
runs that share that directory. Its messages name the directory:
`… under this state directory (/home/<user>/.cargoship/state) …`. Runs of
the same upload under another home directory are not excluded, whether
they are on this host or another:

- another user on this host;
- a run under `sudo` that uses root's home directory;
- another container, each with its own home directory;
- a run on another host.

A delete or a failed run's cleanup under one home directory can then
remove objects that a run under another will name in its manifest. Nor does
the lock see a run whose state directory was moved aside or removed while
the run went on. That run holds the lock on its open file, so a delete
makes a new lock file, takes it, and deletes what the run stores. Don't move
or remove `~/.cargoship/state` while a run uses it. Don't run one upload
from two home directories, or two hosts, at once. Runs that share no lock
file are fenced in S3 from v0.59.0
([#3112](https://github.com/scttfrdmn/cargoship/issues/3112)). Until then,
the final-manifest check above keeps a failed run under one home directory
from deleting what a completed run under another stored, except when the
other completes between the check and the cleanup's deletes.

## Managing saved states

```bash
# Show resumable uploads and their progress
cargoship resume list

# Resume a specific interrupted upload by ID, without re-typing source and destination
cargoship resume 20260721-a1b2c3d4e5f60718

# Clean up state files older than a week
cargoship resume clean --older-than 7d
```

`cargoship resume list` reads `~/.cargoship/state/` and prints, for each saved
upload, its ID, source and destination, progress (percentage, files and bytes),
when it started and was last saved, and its status. An upload is complete only once
its final manifest is written. One that stored every file but was interrupted
before that shows `Every file stored; resume writes the final manifest`: resume it
to write the manifest.

A resumed run, whether `cargoship resume` or `upload --resume`, keeps saving the
upload's local state as it goes, so `resume list` shows how far the latest run
got. The state keeps the settings and start time the upload was started with,
and a save never records less progress than the state already holds. Before
v0.52.0 a resumed run saved no local state, so `resume list`, and the prompt's
1% rule, showed the first run's progress however far later runs got.

A run that stored every file but whose final manifest's write failed with
nothing stored, as when S3 answers `AccessDenied` to each attempt, keeps its
state too since
v0.52.0, when its cleanup is off (`create upload --cleanup-on-failure=false`,
or a [`ghostship`](/enterprise/ghost-ship) cycle) or it is itself a resumed
run ([#1899](https://github.com/scttfrdmn/cargoship/issues/1899)). It says
`Upload incomplete: every file was stored, but the final manifest was not written; resuming the upload writes it`.
Fix the cause, for example grant `s3:PutObject` on
`uploads/<upload-id>/manifest.json.gz`, then run `cargoship resume <upload-id>`.
A write S3 got and didn't refuse, whose answer was lost or was a `5xx`,
`412` or `409`, may yet be stored though nothing is at the key when the run
reads it back. A write whose every attempt failed to connect sent nothing, and
is cleaned up as a refused one is. Since
v0.58.0 such a run keeps its state and everything it stored, whatever its
cleanup setting, and says the manifest "may yet appear"
([#3136](https://github.com/scttfrdmn/cargoship/issues/3136)); the resume
finds the manifest if it has, and writes it if not.
See [the final manifest's write failed](/reference/recovery#may-or-may-not-be-stored-the-final-manifest-s-write-failed).

## Cleaning up

State files are small, but they accumulate. `cargoship resume clean` removes them:

```bash
# Default: remove every state older than 24h
cargoship resume clean

# Remove states older than a week
cargoship resume clean --older-than 7d

# Remove only fully completed uploads
cargoship resume clean --completed

# Remove one upload's state, whatever its age
cargoship resume clean 20260721-a1b2c3d4e5f60718
```

- `--older-than` — age threshold as a Go duration (`24h`, `168h`) or in days (`7d`,
  `1d12h`).
- `--completed` — clean only uploads that finished successfully, whatever their
  age. A completed upload removes its own state, so this finds only a state that
  couldn't be removed then; the upload marks that state completed instead. A run
  killed before it could do either left a state not marked completed. Since
  v0.52.0 a resume of that upload finds it completed, exits `0` and marks the
  state, so `--completed` removes it then
  ([#1756](https://github.com/scttfrdmn/cargoship/issues/1756)). Once the source
  changes, `upload --resume` and `create upload --resume` start a new upload
  and remove that state instead
  ([Recovery](/reference/recovery#already-completed-nothing-to-resume)).

- an upload ID — remove that upload's state alone, and its parent snapshot,
  whatever its age (since v0.52.0). Most resumes refused before they write
  anything keep the state, and name this once what the upload stored is
  deleted. One isn't: an `upload --resume --incremental` whose files are as
  the version it builds on has them again has nothing left to upload, and
  removes the state itself. Since v0.53.0 it removes a state file that can't
  be read or parsed too, such as one a full disk truncated, and says so on
  stderr: `⚠️  The local resume state of upload <id> can't be read (…); removing it anyway`
  ([#2211](https://github.com/scttfrdmn/cargoship/issues/2211)).
  `--older-than` and `--completed` skip such a file, and every command that
  lists states warns of it in a line that ends by naming the remedy:
  `cargoship resume clean <id>` removes it.
  Before, `resume clean <id>` failed on it (exit `1`), so nothing but
  deleting the file by hand was rid of it.

Give one of the three. Since v0.51.0, `--completed` with `--older-than` is
refused (exit `2`); `--older-than` used to be ignored with it. An upload ID
with either is refused too.

Since v0.58.0 each form removes the lock file of each upload whose state it
removes, `~/.cargoship/state/<upload-id>.lock`
([#3159](https://github.com/scttfrdmn/cargoship/issues/3159)). A run that
crashed leaves that file, which no process holds, until the upload runs
again ([One run of an upload at a time](#one-run-of-an-upload-at-a-time)).
The clean takes each upload's lock before it removes the state, as a run
takes it, and makes no state directory. Releasing the lock once the state is
removed removes the file, and no run of the upload starts while the clean
holds it. Removing a lock file a run holds would let a second run of the
upload in, so:

- **A lock a run under this state directory holds** keeps the upload's state and its
  lock file. The clean says so on stderr, naming the run's process:
  `⚠️  Kept the resume state of upload <upload-id>: a run of it under this state directory (/home/<user>/.cargoship/state) is going, as another process (pid <n> on host <host>, started <time>) holds the lock of its runs, <path>, …`.
  `resume clean ID` of it fails (exit `1`). Let that run finish, or stop it,
  and run the clean again.
- **A lock it can't take**, as for a lock file this user can't open, which a
  run under `sudo` left, can't tell whether a run holds it. The clean keeps
  that state and its lock file too, says
  `… the lock of its runs under this state directory (/home/<user>/.cargoship/state) can't be taken, so whether a run of it is going can't be told: …`
  with the way on, and fails (exit `1`), as for a state it couldn't remove.

Once it holds an upload's lock, the clean reads that upload's state again,
and decides from that read alone what it does. The listing only finds the
candidates. A run can complete the upload, or store its state again,
between the listing and the take. The clean then judges the state as that
run left it. A state just completed is removed as a completed one, and its
budget reservation isn't marked as one whose unfinished state is gone. A
state that no longer meets the form's test, completed for `--completed`,
completed or of age for the others, is kept. So is one removed in the
meantime. Both are skipped silently. `resume clean ID` of a state removed in
the meantime fails with `remove the resume state of upload <upload-id>: it was removed meanwhile: …`.
A state it can't read again it keeps, with
`⚠️  Kept the resume state of upload <upload-id>: it can't be read again under the lock of its runs: …`.

A run that stopped after it stored data leaves a budget reservation for 7
days, saying to resume the upload, and the default clean removes its state
after 24 hours. Without the state that resume fails. Since v0.57.0, a clean
that removes the state of an unfinished upload first marks the reservation a
run on this machine left for it as one no resume can finish, with where the
state says the upload is stored. It says so on stderr, and the refusals and
`budget status` then give the ways on of such an upload: check what it
stored at that location, delete it, and then release the reservation
([#3004](https://github.com/scttfrdmn/cargoship/issues/3004)). It marks only:

- a reservation the run left;
- one that names this machine's hostname, so machines that share a hostname,
  as containers can, are taken as one;
- one of the upload, at its location, made after its first run began, and in
  its project where the state records one. A state that records no project,
  as one resumed with `--project` does, is matched on the upload, the host and
  the location.

The clean keeps the state of an upload whose reservation a run on this
machine still holds, or stopped renewing, as a run that crashed or can't
reach the budget store leaves it: that reservation says to resume the upload,
and its run may still be storing. It says so on stderr, naming the
reservation, and `resume clean ID` of it fails (exit `1`). Once no run of the
upload is running, `cargoship resume ID` finishes it. To give it up instead,
delete what it stored (`cargoship budget status` says how), run `cargoship
budget release ID`, and then the clean again.

If the budget store can't be reached to make the mark, or this machine's
hostname can't be had, the clean removes no state and fails (exit `1`), since
a reservation would otherwise go on saying to resume an upload whose state is
gone. Run it again once the store can be reached. A state the clean marked
and then couldn't remove has its mark cleared again, so its reservation says
to resume it; if the clear fails too, the clean says so. A state counts as
removed only once its removal succeeded, so a state directory the clean
can't search keeps its marks cleared. The clear takes off only the marks
this clean made. It finds each reservation by its ID, its upload's, its
host and when it was made, which a renewal doesn't change. Another
reservation with the same ID, marked earlier by its own run's cleanup, keeps
its mark. If the reservation it marked can't be found, but one with its ID is
still marked, the clean fails and names that reservation. The states it marks
are exactly the ones it removes, chosen once.

Since v0.52.0 both also remove an `--incremental` upload's parent snapshot
(`<upload-id>.parent`) whose state is gone, as when the upload was killed before
its first save. `--older-than` removes one older than its threshold, and
`--completed` one older than a day. A newer one may be a running upload's, which
saves its state only once its first chunk is stored. A `cargoship ghostship run`
agent removes them too, since an agent doesn't run `resume clean`: at its first
cycle and once a day after, every such snapshot more than a day old
([#1848](https://github.com/scttfrdmn/cargoship/issues/1848)). It leaves resume
states alone: an interrupted cycle's is kept for `cargoship resume`.

::: warning `resume clean` can orphan a partial upload
Without `--completed`, `resume clean` also removes the state of **interrupted**
uploads. Their chunks and partial manifest stay in S3, still billed, and can no
longer be resumed by re-running the command. Delete them with
`cargoship delete` if you don't need them, or use `--completed`.
:::

## Deleting an interrupted upload

`cargoship delete` removes an interrupted upload by its URL, as it does a
complete one:

```bash
cargoship delete s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 --dry-run
cargoship delete s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718
```

It reads the partial manifest, since there is no final one, and says so
(`Will delete interrupted upload`). It deletes everything under the upload's own
`uploads/<id>/`, the chunks stored after the last save included, and the partial
manifest last. An object there that another upload's manifest names is kept.
Since v0.56.0 it refuses when another upload may be stored inside that root,
unless `--allow-nested-uploads`, as
[Clean up](/start/cleanup#delete-one-upload) describes
([#2877](https://github.com/scttfrdmn/cargoship/issues/2877)).

Under a cost budget (or, since v0.57.0, a volume quota), the interrupted run
left its budget reservation, which every upload that shares the budget store
counts for 7 days. A resume records the upload and replaces it. Neither
`delete` nor `resume clean` removes it: after the delete, once a second dry
run of the same URL says `nothing else is stored under its
uploads/<upload-id>/`, after a first that listed the upload's objects,
`cargoship budget release <upload-id>` does. If the first dry run already says
nothing is stored, see
[A run stopped in its first chunk](/guides/cost/budgets#a-run-stopped-in-its-first-chunk)
before you release anything.

A direct upload that a release from v0.31.0 to v0.51.1 made to a prefix with
an interior `//`, or a `.` or `..` segment (`s3://b/x//y`), stored its files
under the prefix as `path.Join` cleaned it, under `x/y/uploads/<upload-id>/`
(in its `files/` from v0.44.0), apart from its partial manifest under
`x//y/uploads/<upload-id>/`. A release before v0.31.0 stored them at
`x/y/<path>`, which `delete` doesn't take: the plan says `Not looked at:` of
them. Since v0.54.0 `delete` deletes the files under `x/y/uploads/<upload-id>/`
too, as it does a completed upload's:

- the files the partial manifest names (`Collapsed prefix:` in the plan);
- the copies of them a resume kept (`Copies:`);
- the files the run stored in `x/y/uploads/<upload-id>/files/` after it last
  saved the partial manifest, which names none of them (`Not in manifest:`),
  by the rule a resume's sweep deletes those by. It looks there whenever the
  partial manifest may be a direct upload's, as one saved before the run
  stored a file names none;
- the multipart uploads a stopped run left open where it stored the files:
  in that `files/`, or directly in `x/y/uploads/<upload-id>/` for a release
  before v0.44.0, which stored them there. It aborts them (`Incomplete:`).

It keeps each object in an upload root that holds an upload's manifest, as
that upload's, and each the partial manifest doesn't name in an upload root
below `x/y/uploads/<upload-id>/`, or that another upload's manifest names. It
leaves open each multipart upload in either kind of upload root, or anywhere
else there, as it may be another upload's. The plan says which, and why
(`Kept:`, and `Not aborted:` for a multipart upload). A file there written in
the last 5 minutes, or a multipart upload there that received a part in the
last 15, refuses the delete, as one under `x//y/uploads/<upload-id>/` does:
the run may still be storing them. If S3 denies listing
`x/y/uploads/<upload-id>/` while the partial manifest names a file there, it
deletes nothing, and names that prefix: allow `s3:ListBucket` on it, and run
`delete` again. If S3 denies it while the partial manifest names none there,
or the partial manifest can't be read (`--allow-unreadable`), the plan says
`Not looked at:` of that prefix, and nothing there is deleted. A run that
stopped before it first saved the partial manifest left only its files there:
`delete` of its ID says where they are, and deletes nothing, as no manifest
says they are its.

A delete of an upload whose manifest records `/x//y`, as a release before
v0.44.0 recorded one it made to `s3://b//x//y`, aborts the multipart uploads
under `/x/y/uploads/<upload-id>/` by the same rule, whether or not it was
interrupted, and names the others `Not aborted:`. The keys the manifest
records say where its files are there: directly under that root, as that
release stored them, or in its `files/`, as a v0.44.0–v0.51.1 resume of one
stored them.

Before v0.54.0, `delete` deleted only what was under the upload's own roots,
left those files stored and billed, and said `Deletion complete!`; v0.53.0
counted the files the partial manifest names as `Already gone`
([#2568](https://github.com/scttfrdmn/cargoship/issues/2568)).

If you deleted such an upload before, its files are still under
`x/y/uploads/<upload-id>/`. No manifest names them now, so a `delete` of it
names that root and deletes nothing. They are laid out as the release that
stored them laid them out:

- in the root's `files/`, `x/y/uploads/<upload-id>/files/<path>`, for a
  release from v0.44.0;
- directly under the root, `x/y/uploads/<upload-id>/<path>`, for a release
  from v0.31.0 to v0.43.x.

A v0.44.0–v0.51.1 resume of an upload such a release started can leave both.

Remove them key by key, with the commands in [Removing what a stopped run
stored under a stray prefix](#removing-what-a-stopped-run-stored-under-a-stray-prefix),
for the root `x/y/uploads/<upload-id>/`. That root is in the `uploads/` tree
of `x/y`, another dataset's, and no manifest of an upload to `s3://b/x//y` is
stored there: its manifests are under `x//y/uploads/<upload-id>/`. So the rule
to stop is stricter than that section's:

- If the listing shows any `manifest…` object directly in
  `x/y/uploads/<upload-id>/`, a `manifest.partial…` one included, STOP: that
  root holds an upload to `s3://b/x/y`. Delete nothing under it.
- Leave each key in an upload root below it,
  `x/y/uploads/<upload-id>/<dir>/uploads/<other-id>/…`, unless you know the
  source had that path: it may be another upload's, as [Copies a direct upload
  before v0.44.0 left](#copies-a-direct-upload-before-v0-44-0-left) says.

The objects are the files themselves, stored as they were. If the source is
gone, they may be your only copy, so copy out any you want first.

A copy of an interrupted upload under another upload ID keeps a partial
manifest that records the original's ID, and `delete --allow-relocated`
deletes only the copy's own objects. Since v0.54.0 the line names the copy,
and the upload it was copied from:
`Will delete interrupted upload: <copy's ID> (its partial manifest was copied or moved from upload <original's ID>, which is not touched)`
([#2521](https://github.com/scttfrdmn/cargoship/issues/2521)). So does a
failure to list or check the copy's objects, and, for a copy under another
prefix too, the warning before it, `Upload <copy's ID>'s partial manifest
records prefix "…" and upload <original's ID>, but it was read from "…"`.
Before, each named only the original, as if that were the upload deleted.
The original's data objects, which the copy's partial manifest names, aren't
looked for: since v0.54.0 the plan says so (`Not looked at:`), where it
counted them as `Already gone`, though they were in S3.

A running upload has no final manifest either, so `delete` refuses an upload
whose partial manifest was saved less than 5 minutes ago (a running upload saves
it every 30 seconds): its final manifest would name chunks that are gone. Since
v0.52.0 it also refuses while anything else under the upload's `uploads/<id>/`
was written in the last 5 minutes: a running upload whose partial manifest can't
be saved shows only by the chunks it stores. Before, such an upload looked
interrupted, and `delete` removed the chunks it was still storing. It
checks again just before deleting, and refuses an upload that was resumed, or
completed, in the meantime. Before v0.51.0, `delete` read only the final
manifest, so it failed with `NoSuchKey` for every interrupted upload.

A run that stopped before it saved any manifest leaves only its objects: a
`sync` that crashed before its first save (one stopped by a signal saves its
partial manifest since v0.54.0; before, no sync saved one), a failed
`ghostship` cycle (a fleet writer can't delete), or an upload that crashed
before its first save. Since v0.51.0 `delete` finds them by
listing the upload's `uploads/<id>/` and says so (`Will delete upload with no
manifest`). With nothing to show such a run is alive, it refuses while anything
under that prefix was written in the last 15 minutes.

A run that stopped while it stored a chunk also leaves that chunk's multipart
upload open, and S3 bills its parts until it is aborted. Since v0.52.0 `delete`
aborts the ones under the upload's `uploads/<id>/`, whichever kind of upload it
is, and counts them (`Incomplete:` in the plan, `Aborted:` in the summary). It
refuses while one of them received a part in the last 15 minutes, since a run
may still be storing it. It aborts them before it deletes any object, so if S3
refuses an abort (a role without `s3:AbortMultipartUpload`), `delete` stops
with nothing deleted, says which ones it couldn't abort, and exits `1`. Before
v0.52.0 it left them open and reported success.

### Copies at the bucket root from before v0.52.0

Before v0.52.0 a direct upload to a prefix that cleans to the bucket root
(`s3://b/x/..`, `s3://b/.`) stored each file under the bucket root's
`uploads/<upload-id>/`, the key `path.Join` gave it, apart from its manifests
under `x/../uploads/<upload-id>/`. They are laid out as the release that
stored them laid them out:

- in its `files/`, `uploads/<upload-id>/files/<path>`, for a release from
  v0.44.0;
- directly under it, `uploads/<upload-id>/<path>`, for a release from v0.31.0
  to v0.43.x.

A v0.44.0–v0.51.1 resume of an upload such a release started can leave both.
A release before v0.31.0 stored each file at `<path>` itself, at the bucket
root, which these steps don't cover.

Nothing tells such a key from a bucket-root upload's, so `restore` and
`verify` look for the file under the prefix as typed, and don't find it
([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)). These copies
are left by:

- an interrupted direct upload. `cargoship resume <upload-id>` stores each
  file again under the prefix as typed, so the upload restores whole, and
  deletes the copy of each file the source no longer has
  ([#1959](https://github.com/scttfrdmn/cargoship/issues/1959)). It doesn't
  delete that copy if a `manifest…` object is in `uploads/<upload-id>/`, a
  bucket-root upload with the same ID, which it names as kept
  ([#2113](https://github.com/scttfrdmn/cargoship/issues/2113)). It keeps the
  others;
- a direct upload that completed there, which can't be restored;
- each direct version of a dataset synced there, each under its own upload ID.

`cargoship delete` of any of them removes what is under
`x/../uploads/<upload-id>/`, and leaves the copies at the bucket root, still
billed.

The copies are the files themselves, stored as they were. If the source is
gone, they may be your only copy.
`aws s3 cp s3://b/uploads/<upload-id>/files/ <dir> --recursive` downloads
those a release from v0.44.0 stored, each at its path in the source, and
`aws s3 cp s3://b/uploads/<upload-id>/ <dir> --recursive` those a release
from v0.31.0 to v0.43.x stored.

To remove them, for each upload ID:

1. Make sure the files are stored elsewhere first. `cargoship verify --deep`
   must pass on the resumed upload, or on a new upload of the files to the
   prefix you meant (from the source, or from the copies you downloaded).
2. List what is there, one key per line:
   `aws s3api list-objects-v2 --bucket b --prefix 'uploads/<upload-id>/' --query 'Contents[].[Key]' --output text > keys.txt`.
   A bucket-root upload with the same ID is unlikely, but possible, so the
   rule to stop is strict:
   - If the listing shows any `manifest…` object directly in
     `uploads/<upload-id>/`, a `manifest.partial…` one included, STOP: a
     bucket-root upload is stored there too. Remove nothing under it.
   - Leave each key in an upload root below it,
     `uploads/<upload-id>/<dir>/uploads/<other-id>/…`, unless you know the
     source had that path: delete its line from `keys.txt`. It may be
     another upload's, as [Copies a direct upload before v0.44.0
     left](#copies-a-direct-upload-before-v0-44-0-left) says.

   The rest are the copies: under `files/` for a release from v0.44.0, and
   directly under `uploads/<upload-id>/` for one from v0.31.0 to v0.43.x.
3. Remove them key by key, each exactly as listed:

   ```bash
   while IFS= read -r key; do
     aws s3api delete-object --bucket b --key "$key"
   done < keys.txt
   ```

4. On a versioned bucket, `delete-object` adds a delete marker, and each
   object stays as a noncurrent version, still billed.
   `aws s3api list-object-versions --bucket b --prefix 'uploads/<upload-id>/' --query 'Versions[].[Key,VersionId]' --output text`
   lists the versions, and
   `aws s3api delete-object --bucket b --key <key> --version-id <version-id>`
   deletes one, after the same check. A lifecycle rule with
   `NoncurrentVersionExpiration` expires them instead.

### Copies a direct upload before v0.44.0 left

A direct upload from v0.31.0 through v0.43.x stored each file at
`uploads/<upload-id>/<path>`, and saved no partial manifest. A resume of one
stores every file again, and keeps the copies the stopped run stored, which
no manifest names (see [What a resume keeps](#what-a-resume-keeps)). It
deletes none, since nothing ties them to the source it resumed: a `create upload --resume --upload-id` that names
another upload's ID, on a host without that upload's state, finds that
upload's copies there. Nor can it tell them from the objects of a run of
that release that is still storing the upload on another host, whose
manifest would name them
([#2312](https://github.com/scttfrdmn/cargoship/issues/2312)).

Such a run's copy of a file whose path starts with `files/` or `shard-`,
at `uploads/<upload-id>/files/…` or `uploads/<upload-id>/shard-…`, is
among them: the resume tells it from its own objects there by the
`cargoship-file-path` metadata such a run gave each copy. When one of this
resume's files or chunks would be stored at such a copy's key, the resume
refuses before it stores anything, naming the key: copy it out (step 2),
delete it, and resume again. When it refuses because a HEAD failed, the
object may be the stopped run's own: don't delete it, but grant the run
`s3:GetObject` on it, or check its credentials, if S3 denied the HEAD, and
resume again. When it refuses because another upload's manifest names the
object, don't delete it either: it is that upload's data. A resume
before v0.54.0 deleted such a copy,
or stored a file over it; a versioned bucket keeps it as a noncurrent
version, which `aws s3api list-object-versions` lists, and an unversioned
one doesn't.

The resume lists the keys of the copies it keeps, one per line, in
`~/.cargoship/legacy-copies/<upload-id>.txt`, and the warning names the
file. To remove them, in bucket `b`:

1. Make sure no run of the upload by a release before v0.44.0 is still
   going, on any host. Such a run writes its manifest when it finishes,
   naming the copies, and the upload then restores only with them.
2. Copy out any you want. Each copy is the file as that run read it:
   `aws s3 cp 's3://b/<key>' <dir>/` downloads one. If the upload ID was
   another upload's, the copies are that upload's files, which may be the
   only copy of them.
3. Check each key the file lists after its line `# check first: …`. Each
   is in an upload root below this one,
   `…/uploads/<upload-id>/<dir>/uploads/<other-id>/…`, that held no
   manifest, or that the resume couldn't check for one, so it may be
   another upload's. The warning names those apart too. Leave any whose root
   holds a `manifest…` object, and remove the others by hand.
4. Remove the rest, each exactly as listed. This loop stops at the
   `# check first` line, so it leaves the keys of step 3:

```bash
while IFS= read -r key; do
  case $key in '# check first'*) break ;; esac
  aws s3api delete-object --bucket b --key "$key"
done < ~/.cargoship/legacy-copies/<upload-id>.txt
```

On a versioned bucket each stays as a noncurrent version, still billed,
until you delete that version or a `NoncurrentVersionExpiration` rule
expires it, as for [the copies at the bucket
root](#copies-at-the-bucket-root-from-before-v0-52-0). A key with a line
break in it isn't in the file; the warning says how many there are. When the
file couldn't be written, the warning says why. List the keys then with
`aws s3api list-objects-v2 --bucket b --prefix '<prefix>/uploads/<upload-id>/'
--query 'Contents[].[Key]' --output text`, and leave out every name at the
root that starts with `manifest.`, and every key under `files/` or
`shard-<n>/` but those the warning names: the rest there are the upload's
own. When the warning ends `and <n> more`, a key there is a copy when its
object carries the `cargoship-file-path` metadata, which `aws s3api
head-object --bucket b --key <key> --query Metadata` shows. Check that way
too each key under `files/` or `shard-<n>/` that a warning of its own says
the resume kept: one whose HEAD failed, one S3 dates from the second the
resume started on, and one in a root it couldn't check for a manifest. It
can't tell those apart by a HEAD. Check a key in an upload root below this
one as step 3 says, and leave one that another upload's manifest names, as
the warning that keeps it says.

Under a prefix with an interior `//`, or a `.` or `..` segment, the resume
lists only the copies under `files/`: such a run stored the rest under the
prefix cleaned, `x/y/uploads/<upload-id>/` under `x//y`. List that root the
same way, first checking that it holds no `manifest…` object, and leave out
the keys under `files/`: the copies there are in the keys file, but for
those a warning of its own names, which you check as above, and the rest
are the upload's own.

### Removing what a stopped run stored under a stray prefix

`cargoship resume` and `create upload --resume` refuse an upload whose prefix
starts with `/` or ends in `//`
([#2132](https://github.com/scttfrdmn/cargoship/issues/2132), see
[What a resume keeps](#what-a-resume-keeps)). The refusal names where the
stopped run's objects can be, in bucket `b`:

- under the prefix as saved, such as `/x/uploads/<upload-id>/` for `/x`, or
  `x///uploads/<upload-id>/` for `x//`: a chunked run's chunks, and a
  partial manifest a release before v0.44.0 saved;
- for a direct upload, when the prefix has a `//` that `path.Join`
  collapses, under the collapsed root, such as `x/uploads/<upload-id>/` for
  `x//`, `/uploads/<upload-id>/` for `/`, or `/x/y/uploads/<upload-id>/` for
  `/x//y`. Releases before v0.52.0 keyed a direct upload's files that way;
- the partial manifest a release since v0.44.0 saved, at
  `x/uploads/<upload-id>/manifest.partial.json.gz`, or
  `manifest.partial.encrypted.json.gz` with `--encrypt-manifest`.

`cargoship delete` doesn't remove them when no manifest of the upload is
stored under `x/uploads/<upload-id>/`: since v0.54.0 it looks under the
upload's rooted roots, and refuses to delete one that has objects there,
naming the root, since nothing names them
([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). Remove them
with `aws s3api`, which sends each key exactly as given. For each root the
refusal names, copied from the message as printed:

```bash
# 1. List the root, one key per line.
aws s3api list-objects-v2 --bucket b --prefix '/x/uploads/<upload-id>/' --query 'Contents[].[Key]' --output text
# 2. If that lists manifest.json.gz or manifest.encrypted.json.gz, STOP:
#    that root holds a stored upload. Delete nothing under it.
# 3. Delete exactly the keys it listed, each as printed.
aws s3api delete-object --bucket b --key '/x/uploads/<upload-id>/shard-0/chunk-0.tar.zst'
# 4. Abort each multipart upload the stopped run left under the root.
aws s3api list-multipart-uploads --bucket b --prefix '/x/uploads/<upload-id>/' --query 'Uploads[].[Key,UploadId]' --output text
aws s3api abort-multipart-upload --bucket b --key '<Key>' --upload-id '<UploadId>'
```

Delete a partial manifest the refusal names by its own key, the same way.

- **A final manifest means stop.** A root that holds `manifest.json.gz` or
  `manifest.encrypted.json.gz` belongs to a completed upload. To remove one
  under `/x/uploads/<upload-id>/`, run `cargoship delete
  s3://b/x/uploads/<upload-id>`: since v0.54.0 it lists and deletes such an
  upload's objects under both roots
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). A direct
  upload's collapsed root can be `x/uploads/<upload-id>/`, where an upload
  under `x` keeps everything. For example, after a v0.43.1 direct run to
  `s3://b/x///` stopped, a `create upload --resume --upload-id` of it by a
  release before v0.52.0 stored the whole upload again there, with a final
  manifest.
- **A root under the prefix cleaned is stricter.** For an interior `//`, `.`
  or `..`, `delete` can name a root such as `x/y/uploads/<upload-id>/` for
  `x//y`. No manifest of the upload is stored there: they are under
  `x//y/uploads/<upload-id>/`.
  - So a `manifest.partial…` object directly in that root means stop too. It
    is an upload's to `x/y`.
  - Leave each key in an upload root below it.
  - Its files are in its `files/` or, for a release from v0.31.0 to v0.43.x,
    directly under it. See [Deleting an interrupted
    upload](#deleting-an-interrupted-upload).
- `--output text` prints each key as stored, one per line, and `None` when
  there is none. The default JSON output escapes a key that holds `"`, `\` or
  a control character. A delete of the escaped key matches nothing, though S3
  still answers it with success, so the object stays billed. `--output text`
  also overrides an `output` of `table` or `yaml` in your AWS CLI config.
- Write each key inside single quotes, as above. Write each `'` in a key as
  `'\''`.
- On a bucket with S3 Versioning, `delete-object` without `--version-id`
  only writes a delete marker, and the object's versions stay billed until
  you delete each by its version ID, after the same check:

  ```bash
  aws s3api list-object-versions --bucket b --prefix '<root>' --query 'Versions[].[Key,VersionId]' --output text
  # If that lists manifest.json.gz or manifest.encrypted.json.gz, STOP:
  # that root holds a stored upload. Delete nothing under it.
  aws s3api delete-object --bucket b --key '<Key>' --version-id '<VersionId>'
  ```

- Under Git Bash or MSYS on Windows, set `MSYS_NO_PATHCONV=1` for each
  command. MSYS rewrites an argument that starts with `/`, such as
  `--prefix '/x/uploads/<upload-id>/'`, into a Windows path.
- `aws s3 rm --recursive` isn't given here. In AWS CLI v2 it can pick the
  CRT transfer client, and how that client sends a key that starts with or
  holds `//` hasn't been checked.

## Starting fresh

To deliberately ignore a saved state and re-upload everything, run the upload
with `--force-restart`. This bypasses resume detection and starts a new upload:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --force-restart
```

Use it when the source data changed substantially, or when you want a clean
baseline rather than continuing a stale, partial upload. The old partial upload
stays in S3 until you delete it.

`--force-restart` and `--resume` ask for opposite things, so since v0.56.0 an
upload given both is refused with exit `2`, before any request
([#2894](https://github.com/scttfrdmn/cargoship/issues/2894)). Before, the
`--resume` was dropped. A new upload started, and the interrupted one's chunks
and state stayed, still billed. Either flag set to `false` beside the other
(`--resume=false`) is no conflict.

## Best practices

::: tip
- **Pass `--resume` in scripts.** Without a terminal, a re-run doesn't resume on
  its own.
- **Check `resume list`** after a crash to confirm progress before re-running.
- **Reach for `--force-restart`** only when you truly want to discard prior
  progress.
- **Use `resume clean --completed`** for routine tidying, so interrupted uploads
  stay resumable.
- **Add an abort rule for incomplete multipart uploads** (every
  [lifecycle template](/guides/cost/lifecycle) has one): `delete` aborts those
  under the upload it deletes, but a killed upload you never delete keeps its
  parts billed.
:::

## See also

- [Uploading data](/guides/uploading).
- [Incremental sync](/guides/sync) — only transfer new or changed files.
- Reference: [Uploading & sync commands](/reference/commands/upload).
