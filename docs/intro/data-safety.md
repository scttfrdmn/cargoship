# What is and isn't backed up

A backup tool is only as good as your knowledge of what it leaves out. This page
lists, precisely, what an upload records, what a restore gives back, what each
`verify` mode proves, and what CargoShip does **not** guarantee. It describes the
current release; where earlier releases differ, the page says so.

## What an upload records

| Item | Backed up? | Details |
|---|---|---|
| Regular files' contents | **Yes** | Every byte, with a SHA-256 and an MD5 per file by default (`--no-file-checksums` turns the per-file ones off). |
| Modification time | **Yes** | Recorded and restored. |
| Permission bits | **Yes** | Restored without setuid, setgid or sticky bits. A chunked upload stores them in each file's tar header (restored since v0.44.0). A file archived as `0000` restored as `0644` until v0.48.0, which restores it as `0000`. A file `balance --execute` moved before v0.52.0 restores as `0644`, as balance wrote it into its new chunk with that mode ([#1954](https://github.com/scttfrdmn/cargoship/issues/1954)); since v0.52.0 it keeps the mode, owner and group its source chunk recorded, so a file an earlier balance moved keeps `0644` ([finding them](/reference/recovery#files-a-balance-moved-restore-as-0644)). A [direct upload](/intro/concepts#direct-upload) records them in the manifest's [`mode`](/reference/format/manifest#mode-since-v0-47-0) field since v0.47.0. A direct upload made before v0.47.0 records no mode: its files restore as `0644`, or keep the mode of the file they replace under `--overwrite`, so a `0600` key or a `0755` script in it comes back `0644`. |
| Symbolic links | **No**, except the source itself | A link inside the tree is not scanned, and is named on stderr. A source path that is a link to a directory is followed. See [Symbolic links](#symbolic-links). |
| Empty directories | **No** | Not recorded. Restore creates only the directories that hold files. |
| Hard links | **As copies** | Each name is stored as a separate, full copy and restores as a separate file. The link between them is lost. |
| Ownership (user, group) | **No** | A chunked upload's tar headers carry the uid and gid, but restore never applies them: restored files belong to whoever runs the restore. |
| Extended attributes, ACLs, file flags, macOS resource forks and Finder metadata | **No** | Not read. |
| Sparse files | **At full size** | Holes are read as zeros, stored, and written back as zeros, so a restored sparse file takes its full size on disk. |
| FIFOs, sockets, device nodes | **No** | Not scanned; a warning names each one. |
| A stopped restore's temporary files | **No** | Since v0.55.0, a regular file named exactly `.cargoship-restore-`, 24 lower-case hex digits, `.tmp`, the name a restore or download writes each file under before it renames it into place, is not scanned ([#2660](https://github.com/scttfrdmn/cargoship/issues/2660)). Since v0.56.0 neither are the exact names of the empty probe files a restore makes in its destination ([#2888](https://github.com/scttfrdmn/cargoship/issues/2888)). A warning names each one, and `--json` counts them in `skipped.restore_temp_files`. Rename a file of yours with such a name to back it up. See [A stopped restore's temporary files](#a-stopped-restore-s-temporary-files). |
| Files deleted while the scan runs | **No** | Not scanned: the scan doesn't find them, so the manifest doesn't record them, and the exit code doesn't change. |
| Files that vanish, are replaced or change while the upload reads them | **Left out, and the upload exits 1** | Since v0.53.0 the upload stores and records every other file and writes its manifest, which doesn't list them. It names each on stderr and in `--json`'s `skipped_files`, and exits 1; the next run stores them as they are then. A sync or fleet cycle's heartbeat shows a warning, not a failure. More than half the files left out (sync's `--max-delete-percent`) still fails the upload. See [Files that change during the upload](#files-that-change-during-the-upload). |
| Files that can't be read | **The upload fails** | For example, permission denied. It exits 1 and writes no final manifest. |
| Names that aren't valid UTF-8 | **The upload fails** | Each one is named on stderr, and the run writes no final manifest (since v0.44.0). Storing such names losslessly is tracked in [#1049](https://github.com/scttfrdmn/cargoship/issues/1049). |

"Not scanned" and "left out" differ: an entry not scanned is never part of a
backup and doesn't on its own change the exit code, while a file left out was found and
couldn't be stored as it was, so the run exits 1. In `--json`, `skipped` counts
the first and `skipped_files` lists the second
([the `--json` result](/reference/commands/upload#the-json-result-upload-sync)).

### Files that change during the upload

CargoShip doesn't snapshot your filesystem. It stats each open file again once
it has read it, and a file that changed during the read isn't stored as read:

- A file uploaded as its own object is sent again when its size or modification
  time changed ([#1015](https://github.com/scttfrdmn/cargoship/issues/1015)),
  up to three times in all. Since v0.53.0 its status change time is checked
  too ([#2235](https://github.com/scttfrdmn/cargoship/issues/2235)), and since
  v0.54.0 on Windows, as NTFS's and ReFS's ChangeTime
  ([#2418](https://github.com/scttfrdmn/cargoship/issues/2418)). The calls
  that set a file's times (`utimes`, and `SetFileTime` on Windows) don't set
  it, so a same-size rewrite in place whose writer reset the modification time
  is caught. A writer that sets the clock back, or on Windows sets ChangeTime
  itself through `SetFileInformationByHandle`, can still keep it. Before, its torn bytes could be stored with their
  own checksum.
- A file archived in a chunk is checked for its size, its modification time and
  its status change time
  ([#2200](https://github.com/scttfrdmn/cargoship/issues/2200); on Windows
  since v0.54.0, [#2418](https://github.com/scttfrdmn/cargoship/issues/2418)).
  In a chunk of three or more files it is read again, up to three reads in
  all. A file in a chunk of one or two files is streamed into the chunk as it
  is read, so it can't be read again. Before v0.53.0 a file rewritten in place while a chunk
  read it, such as a database or a VM image, could be stored torn, and
  `verify --deep` passed it.

Since v0.53.0 ([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)) a
file that changed on each of its reads or uploads is **left out** of the
upload, and so is one that was deleted, or that another file was renamed over
(see below), after the scan found it. The upload stores and records every
other file and writes its manifest, which doesn't list the files it left out:

- It names each on stderr, and in the `skipped_files` of `upload --json` and
  `sync --json` (`path`, `reason`: `vanished`, `replaced` or `changed`, and
  `detail`), and exits 1, so a script sees that the backup isn't complete.
  `create upload` and `migrate` exit 1 the same way, and `migrate
  --delete-original` keeps the original.
- The next run finds the files as they are then, and stores them. A sync's
  version doesn't record a file it left out as deleted, so the version before
  it still restores its copy.
- A `sync` or `ghostship run` cycle's heartbeat shows it as a warning beside a
  healthy source (amber), not as a failure: `fleet status` and the dashboard
  show the writer healthy, with the warning. `ghostship run --once` exits 1.
  Since v0.54.0 `fleet monitor` alerts on the warning, and `fleet monitor
  --once` exits 1; before, the monitor only logged it
  ([#2327](https://github.com/scttfrdmn/cargoship/issues/2327); see
  [What fleet monitor alerts on](/enterprise/ghost-ship#what-fleet-monitor-alerts-on)).
- Nothing the manifest lists holds bytes read while the file changed. A chunk
  that streamed a file can't take its bytes back: the chunk keeps them as a tar
  member the manifest doesn't name, which `restore` and `verify --deep` pass
  over. A file uploaded as its own object, any of whose uploads S3 stored, or
  may have, has that object deleted once the manifest is stored, or, for a
  fleet writer, whose role can't delete, named on stderr and counted by the
  budget. Before v0.54.0 only the last upload was looked at, so an object an
  earlier one stored stayed, neither deleted nor counted
  ([#2311](https://github.com/scttfrdmn/cargoship/issues/2311)). No manifest
  names that object, so removing it loses nothing; see
  [The object of a file left out](/reference/recovery#the-object-of-a-file-left-out).
- **A large share still fails.** A run that leaves out more than half of the
  files it counts (the source's, for a sync) writes no manifest and exits 1,
  as a source that was unmounted, or deleted, while the run read it looks like
  files that vanished one by one. `sync --max-delete-percent`, and a watch
  path's `max_delete_percent`, set the share, as they do the share of files a
  sync may record deleted; 100 turns the check off.
- A part of a split file, a file a link was swapped in for on its path, one
  that can't be read (permission denied), and a source root that is gone still
  fail the upload.

Before v0.53.0 each of these failed the upload: no manifest, and the files
already stored deleted, so a busy share's every sync cycle failed.

A change within the file system's timestamp resolution isn't seen, nor, on a
volume that keeps no status change time, a same-size rewrite whose writer sets
the modification time back: there both modes compare only the size and
modification time. On Windows, FAT and exFAT volumes keep none, and nor do
some network file systems; NTFS and ReFS keep one, which CargoShip reads
since v0.54.0 ([#2418](https://github.com/scttfrdmn/cargoship/issues/2418)).
For data that changes during a backup, upload from a filesystem snapshot at a
fixed path or from an application's dump, or pause the writers; see
[Backing up live data](/guides/backing-up-live-data).

### Symbolic links

- **Links inside the tree aren't followed.** Neither the link nor what it points
  to is stored; the target is stored only if it is itself a regular file inside
  the tree. Since v0.47.0 each skipped link is named in a warning on stderr (past
  20, a count).
- **A link that appears after the scan isn't followed either.** A file, or a
  directory on its path, that is replaced by a link between the scan and the
  read is refused, naming the path and the link: the upload fails (exit 1)
  rather than store another file under the scanned name. Before v0.52.0 a
  directory replaced by a link to another directory of the tree was followed,
  so a file the upload excluded could be stored under the scanned file's name
  ([#1711](https://github.com/scttfrdmn/cargoship/issues/1711)).
- **Nor is a file renamed over the scanned one.** The scan records each file's
  identity: its device and inode, or on Windows its volume and file ID. On
  Linux's ext2/3/4, xfs, btrfs and tmpfs, which set a file's birth time once,
  when it is created, the identity carries that too, so a new file given a
  removed one's inode number isn't taken for it. A read that opens a file
  with another identity is refused, and since v0.53.0 the file is left out
  of the upload, which exits 1
  ([Files that change during the upload](#files-that-change-during-the-upload));
  before, the upload failed. This covers a file, or a directory on its path,
  moved into the scanned one's place.
  - Elsewhere the birth time isn't used. On overlayfs a write to a file in a
    lower layer (a `touch`, an append, a `chmod`) copies it up with a new
    one, and an SMB server can carry a removed file's creation time over to
    a new file given its name.
  - On a Linux SMB (cifs) mount with `serverino`, the default, the inode
    number is the server's file ID. With `noserverino` the client makes
    inode numbers up, and can give the same file another one, so there the
    identity is the device only. On such a mount the check is effectively
    off: a file renamed over the scanned one isn't caught.
  - An overlay mounted with `xino=off` whose layers are on different file
    systems can change the device and inode of a file a write copies up (the
    kernel's `Documentation/filesystems/overlayfs.rst`), so a file copied up
    there between the scan and the read is left out, loudly (exit 1).
  - Some FUSE file systems give the same file another inode number once the
    kernel forgets it, which leaves the file out loudly too, and past the
    share above fails the run; see
    [Troubleshooting](/reference/troubleshooting).
  - The default `rclone mount` numbers a file by a hash of its directory's
    inode number and its name. That gives no false mismatch, but a file
    renamed over the scanned one gets the scanned one's number there, so the
    check can't see the rename.
  - If the mount table (`/proc/self/mountinfo`) can't be read, an SMB mount
    is taken to make its inode numbers up, and a warning names its device.
  - macOS and FreeBSD keep a birth time too, but setting a file's
    modification time before it moves it back, so it isn't used there.
  - The scan reads each identity in the directory it holds open, without
    following a link, so a directory swapped for a link while the scan runs
    can't give it another file's. It takes the size and times it records
    from the same stat.
  - The check of what to compress opens the file the same way.
  - Before v0.52.0 a rename was read and stored under the scanned name, and
    that check opened the path itself, following links and waiting on a FIFO.
  - On Windows the scan opens each file once more, for its attributes only,
    to read its file ID.
- **A source that holds only links**, or only FIFOs, sockets and devices, fails
  with exit 1, "nothing to upload", and writes no manifest. Before v0.47.0 it
  finished with 0 files. An empty directory still uploads as an empty manifest.
- **A source path that is itself a link to a directory is followed** by `upload`,
  `create upload` and `sync` since v0.48.0, as `find -H` does. They back up the
  directory it points to, the manifest records the link as `source_link`, and a
  dataset belongs to the directory, not to the link (see
  [Incremental sync](/guides/sync#a-source-that-is-a-symbolic-link)). Only the
  source path is followed. A source link that doesn't resolve, or points at a
  file, fails with exit 1 and names its target. On Windows a junction or a
  volume mount point as the source path is followed the same way since v0.53.0
  ([#2235](https://github.com/scttfrdmn/cargoship/issues/2235)).
- **A fleet watch path that is a link** is followed only when the config sets
  `follow_root_symlink: true` on that path. The agent then backs up the directory
  it points to (its manifests record the link as `source_link` too), pins it on
  the first cycle, and refuses the path once the link points anywhere else (see
  [Fleet mode](/enterprise/ghost-ship#a-watch-path-that-is-a-symbolic-link)).
  Without the key each cycle fails, naming the directory the link points to and
  the key.
- **Earlier releases:** in v0.47.0, all of these refused a symlinked source with
  "nothing to upload"; before v0.47.0, `sync` and `ghostship` reported no changes
  and stored nothing.

### A stopped restore's temporary files

A restore or download writes each file to a temporary file beside where it goes,
named `.cargoship-restore-` followed by 24 lower-case hex digits and `.tmp`, and
renames it into place once it is whole. A restore stopped before it removed one,
killed say, leaves it there, full-size or part-written. Before v0.55.0 an
`upload` or `sync` of that directory stored it as a source file, and billed for
it ([#2660](https://github.com/scttfrdmn/cargoship/issues/2660)).

Since v0.55.0 every scan leaves a regular file of exactly that name out:
`upload` (and `upload --incremental`), `sync`, a fleet cycle, `create upload`,
`estimate`, and the counts that size an upload. Each is named on stderr:

`⚠️  Not backing up "…/.cargoship-restore-….tmp": its name is that of a temporary file a stopped restore or download left; if it is yours, rename it to back it up (#2660)`

`--json` counts them in `skipped.restore_temp_files`, and a fleet cycle names
each in its heartbeat's warning, every cycle, until it is gone. Nothing broader
is left out: a name with 23 or 25 digits, upper-case digits, another suffix, or
no leading dot is any file's and is backed up, as is a directory of that name
and what is in it. No flag turns the rule off. A file of yours with such a name
is backed up once you rename it, and only a file of that exact name is left out.

A restore also makes an empty probe file in its destination to learn what the
file system does with names, and removes it once it has looked. Its name has
one of three forms:

- `.cargoship-case-probe-`, 12 lower-case hex digits, `-Aa` (does it ignore case?);
- `.cargoship-norm-probe-`, 12 lower-case hex digits, `-é` (does it ignore
  Unicode normalization?). The `é` is either the decomposed form the probe
  makes (`e` and U+0301), or the composed U+00E9 that a file system storing
  names composed gives back;
- on Windows, `.cargoship-restore-probe-`, 24 lower-case hex digits, `.tmp`
  (does it make 8.3 short names?).

A restore stopped between making one and removing it leaves the probe there.
Before v0.56.0 an `upload` or `sync` of that directory stored it as a source
file without a word ([#2888](https://github.com/scttfrdmn/cargoship/issues/2888)).
Since v0.56.0 these exact names are left out as the temporary files are, by
the same rule and with the same warning. A probe counts in
`skipped.restore_temp_files` and in the refusal below.

A source that holds nothing but such files, alone or with links and special
files, is refused as a source of links is: `upload`, `sync` and a fleet cycle
fail with `nothing to upload: N temporary files of a stopped restore or download
skipped, and … holds nothing else`, exit 1, and write nothing. `sync` and a
fleet cycle refuse it even with `--allow-empty-source` (`allow_empty_source`),
since the source isn't empty. An `upload --incremental` whose only changes are
such files has no changes, exit 0, as for a new link.

A version an earlier release stored may hold such a file. A `sync
--track-deletes` after v0.55.0 records it deleted, as it records a file an
exclude pattern now matches, and after v0.56.0 so for a probe. Without
`--track-deletes` the dataset keeps it.
A restore of a version that holds one writes it back under that name. Unless it
is a file of yours, delete it once no restore or download into that directory is
running.

### Paths and privacy

The manifest records each file's **absolute** source path (for example
`/home/alice/projects/run1/data.csv`), the source directory, and the host name
of the machine that uploaded it. Restore recreates files at their paths relative
to the uploaded directory, so the absolute path doesn't leak into where files
land. But a plaintext manifest is readable by anyone who can read the bucket, so
user names, host names and directory names are visible to them. A direct upload
also puts each relative path in an object key (`uploads/<id>/files/<path>`).

`--encrypt-manifest` (with `--kms-key-id`) envelope-encrypts the manifest and
always packs files into chunks, so no object key or readable object names a file.
See [Encryption](/guides/features/encryption).

## What restore gives back

- **Files at their relative paths** under the output directory, with their
  modification times. Absolute paths and `..` can't escape the output directory.
- **Only verified bytes.** Each file's SHA-256 is checked as it is written. A
  file with no checksum of its own is checked through its chunk's (or frame's)
  checksum before it is kept. `--no-verify` turns this off.
- **Atomically.** Each file is written to a `0600` temporary file in the same
  directory and renamed into place only when it is complete and has matched. A
  failed restore leaves any existing file as it was.
- **Nothing replaced silently.** If a file to be written already exists, the
  whole restore is refused before anything is written, unless you pass
  `--overwrite` or `--skip-existing`. Two files of one version whose names would
  become one file on the destination (`README` and `readme` on a case-insensitive
  filesystem such as macOS or Windows, or two Unicode forms of `café` on macOS) are
  refused too. So are two such names from different versions of a dataset, which
  could be a rename or two files, unless you pass `--newest-name-wins` to keep
  only the newer one. Since v0.55.0, when the version that stores a file renamed
  only in case (`a.txt` to `A.txt`) records that its source ignores case, the
  old and the new name are one place there, so the dataset's latest version holds
  only the new name, in a dataset upgraded from before v0.54.0 too. That
  version's scan would have recorded that the source keeps case had it found
  both names in one directory. The old name's data stays in the older versions:
  `restore --version <N>` of one restores it.

## What `verify` proves

| Check | Reads your data? | A pass means |
|---|---|---|
| `verify --quick` | No | The manifest's version, metadata and shard counts are present. |
| `verify` | No | The manifest is internally consistent: shard, chunk and file counts, references and size totals agree, and it says which checksums it records. |
| `verify --deep` | Yes, every stored object | Every chunk and file in S3 hashes to the checksum the manifest recorded at upload. An object that is missing, corrupted, or still in Glacier or Deep Archive fails the check. |
| `restore` | Yes, what it restores | The files it wrote match their recorded checksums. |

Plain `verify` and `--quick` can't detect a missing, damaged or replaced chunk:
only `--deep` (or a restore) reads the data. `--deep` costs a GET request per
object and the transfer of the whole upload.

A pass proves the stored bytes match the **manifest**. A plaintext manifest isn't
signed (`info` and `verify` say `plaintext (not authenticated)`), so someone who
can write to the bucket could replace both data and manifest consistently. An
envelope-encrypted manifest is authenticated by its KMS key, in the sense that
only someone allowed to use that key could have written it. When the data is
stored under a KMS key, `verify --deep` and every command that reads data
(`restore`, `download`, `browse`, the archive shell) also refuse a plaintext
manifest that isn't stored under that key, and plain `verify` warns about one.
That is what replacing an encrypted manifest without the key leaves behind (see
[Verifying](/guides/verifying#a-plaintext-manifest-beside-kms-encrypted-data)).
Neither check tells CargoShip's manifest from one written by anyone else
allowed to use the key, such as a fleet writer in its own prefix (see
[Plaintext manifests over KMS-encrypted data](/project/security#plaintext-manifests-over-kms-encrypted-data)).
To protect history against tampering, use S3 Versioning and Object Lock.

## What CargoShip guarantees

- **Failures are loud.** An unreadable file, a failed chunk, a scan error or an
  unstorable name fails the upload with a non-zero exit, and no final manifest is
  written, so nothing later mistakes a partial upload for a complete one. A failed
  new upload deletes the objects it had uploaded.
- **`sync` doesn't silently start over.** If the previous version's manifest
  exists but can't be read, `sync` fails instead of re-uploading everything as a
  new dataset. `--force` does a full upload on purpose.
- **`delete` doesn't strand other versions.** It refuses to delete an upload that
  a newer version or another upload depends on, or when it can't read a manifest
  under the prefix, unless you override that check by name.
- **Restore is atomic per file and refuses to replace files**, as above, and exits
  `75` rather than `0` while Glacier data is still being retrieved.
- **The format stays readable from the [format freeze](/project/maturity#format-freeze) on**
  (planned for v0.59.0, before beta): from then, archives written since the
  freeze restore with later releases. Until then, a release may refuse data
  written by an older one; see [Upgrading](/start/upgrading).

## What CargoShip does not guarantee

- **Versioned buckets keep deleted data.** On a bucket with S3 Versioning, `delete`,
  `scuttle` and `dataset prune` only add delete markers: the old versions remain,
  and are billed, until a lifecycle rule removes them.
- **One writer per dataset.** `sync` finds the previous version by the source's
  absolute path, not by machine. Two machines syncing the same path (say `/data`)
  to one prefix build one mixed dataset, and two syncs of one source running at
  once fork it. Give each machine its own prefix, or its own `--writer-id`.
- **Leftover multipart uploads.** An upload that is interrupted with Ctrl-C or
  SIGTERM aborts the multipart uploads it has in flight. One that can't (a
  crash, `kill -9`, a power cut, or a network that's down when it tries) can
  leave incomplete multipart uploads. Their parts are billed,
  invisible to `aws s3 ls`, and not removed by `delete`, `scuttle` or
  `aws s3 rm --recursive`. Every CargoShip [lifecycle template](/guides/cost/lifecycle)
  adds a rule that aborts them; otherwise see
  [Orphaned multipart uploads](/reference/recovery#orphaned-s3-multipart-uploads).
- **Your KMS key is your data.** Objects stored under `--kms-key-id`, and every
  `--encrypt-manifest` manifest, can't be read without that key. If the key is
  deleted (after its waiting period) or you lose access to it, the data is
  unrecoverable. Without `--kms-key-id`, objects get only the bucket's default
  encryption.
- **Edits that keep size and modification time.** `sync` compares only size and
  modification time, so it misses such an edit. `--force` re-uploads everything.
  Since v0.54.0 a resume re-reads what the interrupted run stored, compares
  each file with its recorded checksum, and stores again one edited while the
  upload was stopped. An edit during the resume is caught by the file's
  identity and status change time (on Windows, NTFS's and ReFS's ChangeTime,
  [#2418](https://github.com/scttfrdmn/cargoship/issues/2418)). On a volume
  that keeps no change time, such as FAT or exFAT, an in-place edit made
  after the re-read reached the file, which keeps its size and sets its last
  write time back, keeps the old bytes. On any system, an
  edit finer than the file system's time granularity can go unseen, and so
  can one an NFS or SMB client's attribute cache hides. An upload made with
  `--no-file-checksums` has no checksums to compare: its resume goes by size
  and modification time, and a file rewritten that way while the upload was
  stopped keeps the bytes stored before
  ([resuming](/guides/resuming), [#2369](https://github.com/scttfrdmn/cargoship/issues/2369)).
- **Fleet writers can overwrite their own history.** A ghostship agent's identity
  can't delete or read other writers' data, but it can overwrite objects in its
  own prefix. Turn on S3 Versioning and Object Lock if that history must be
  tamper-proof; `cargoship fleet lock-status` checks.
- **Cold data needs a thaw.** Objects in GLACIER, DEEP_ARCHIVE or an
  INTELLIGENT_TIERING archive tier can't be verified or restored until a
  retrieval completes.

## See also

- [Costs & safety guarantees](/intro/costs-and-safety) — what you pay for, and the
  destructive commands.
- [Integrity model](/project/integrity) — the checksums behind `verify --deep` and
  restore.
- [Verifying integrity](/guides/verifying) and [Restoring files](/guides/restoring).
