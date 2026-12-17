---
title: Backing up live data
description: Back up databases, VM images and logs that are being written, from a snapshot at a fixed path, a dump, or with the writers paused.
---

# Backing up live data

CargoShip doesn't snapshot your file system. It checks each file again once it
has read it, and since v0.53.0 a file that changed while it was read is **left
out** of the run, not stored torn
([#1766](https://github.com/scttfrdmn/cargoship/issues/1766),
[#2200](https://github.com/scttfrdmn/cargoship/issues/2200),
[#2235](https://github.com/scttfrdmn/cargoship/issues/2235)). So a database, a
VM image or a log that is being written while `upload` or `sync` runs is left
out whenever it is busy, and the run exits `1`
([Files that change during the upload](/intro/data-safety#files-that-change-during-the-upload)).

To back such a file up, give CargoShip a copy that holds still. There are three
ways:

- [a filesystem snapshot, at a fixed path](#a-snapshot-at-a-fixed-path);
- [a dump made by the application](#an-application-dump);
- [the writers paused](#pause-the-writers) while the run reads the files.

## What `skipped_files` tells you

With `--json`, a run that left files out prints its result with
`skipped_files`, and names the same files on stderr. Each entry has a `path`,
a `detail` and a `reason`:

| `reason` | What happened | What to do |
|----------|---------------|------------|
| `changed` | The file changed during each of its reads (a chunk) or each of its PUTs (a direct upload): its size, its modification time or its status change time (on Windows since v0.54.0, but on FAT, exFAT and some network file systems, which keep none). The status change time moves on a change to the file's metadata too, so on Windows a change of its attributes alone during the read, as a backup agent's clearing of the archive bit, gives `changed`. | It is being written. Back it up from a snapshot or a dump, or pause its writer. If only its attributes change, upload it when the program changing them is done. |
| `vanished` | The file was deleted after the scan found it. | Usually a temporary file. If it is one, exclude it with `--exclude`. |
| `replaced` | Another file was renamed over it after the scan found it, as an editor or a database does when it saves. | Back it up from a snapshot. If it is a temporary file, exclude it with `--exclude`. |

The rest of the run was stored: the exit `1` means "stored without these
files". A file left out run after run is written all the time, and only the
ways below back it up. A run that leaves out more than half of its files
(more than `--max-delete-percent` for a sync, and since v0.54.0 for an
`upload --incremental` given it) writes no manifest at all, since
a source unmounted while it is read looks the same.

## A snapshot at a fixed path

A snapshot freezes the whole file system at one moment, so nothing in it
changes while CargoShip reads it. A database in it looks as it would after a
power cut, which most databases recover from. Check what yours documents, or
use [a dump](#an-application-dump).

**The snapshot must be at the same path every time.** `sync` finds the version
it builds on by the source's absolute path, and has no flag to name another
([How sync finds the previous version](/guides/sync#how-sync-finds-the-previous-version)). A snapshot reached at a
new path each night starts a new dataset each night and uploads everything.
That includes a ZFS snapshot named by its date (`/tank/data/.zfs/snapshot/2026-12-14`),
a new LVM mount point, and a Windows shadow copy's
`\\?\GLOBALROOT\Device\HarddiskVolumeShadowCopy7` path. A symbolic link, or on
Windows a junction, to the snapshot doesn't help: sync resolves the link, and
the dataset belongs to the directory it points to
([A source that is a symbolic link](/guides/sync#a-source-that-is-a-symbolic-link)).

So give each snapshot the same name, or mount it at the same place, and sync
that path. A snapshot keeps each file's size and modification time, so each
sync still uploads only what changed since the last one. The nightly job is:

1. Take the snapshot and make it readable at the fixed path.
2. Run `cargoship sync FIXED_PATH s3://BUCKET/PREFIX`.
3. Release the snapshot.

The examples below use each platform's own tools, which CargoShip neither runs
nor tests. They run as root (Administrator on Windows). Check them against
your system's documentation before you schedule them.

### ZFS

Give the snapshot the same name each night, so its path under `.zfs/snapshot/`
doesn't change. Here the dataset `tank/data` is mounted at `/tank/data`:

```bash
zfs destroy tank/data@cargoship 2>/dev/null
zfs snapshot tank/data@cargoship
cargoship sync /tank/data/.zfs/snapshot/cargoship s3://my-bucket/archives --quiet
```

The snapshot stays until the next night's run destroys it, so last night's
state is also there locally.

### btrfs

Make a read-only snapshot of the subvolume at the same path each night. It must
be on the same btrfs file system, here under `/.snapshots`:

```bash
btrfs subvolume delete /.snapshots/data-cargoship 2>/dev/null
btrfs subvolume snapshot -r /data /.snapshots/data-cargoship
cargoship sync /.snapshots/data-cargoship s3://my-bucket/archives --quiet
```

### LVM

Mount the snapshot volume at the same mount point each night, and remove it
afterwards. `--size` is the space the snapshot has for the changes made to the
volume while it exists. An XFS file system also needs `-o ro,nouuid` to mount
beside its origin:

```bash
#!/usr/bin/env bash
lvcreate --snapshot --size 10G --name data-cargoship vg0/data || exit 1
trap 'umount /mnt/cargoship-src; lvremove -y vg0/data-cargoship' EXIT
mount -o ro /dev/vg0/data-cargoship /mnt/cargoship-src || exit 1
/usr/local/bin/cargoship sync /mnt/cargoship-src s3://my-bucket/archives --quiet
```

The script exits with the sync's code, and the `trap` releases the snapshot
however the sync ends.

### APFS (macOS)

Take a local snapshot with `tmutil localsnapshot`, which snapshots the APFS
volumes Time Machine backs up, then mount it at the same mount point. The
process needs root, and on recent macOS Full Disk Access:

```bash
#!/usr/bin/env bash
tmutil localsnapshot || exit 1
snap=$(tmutil listlocalsnapshots /System/Volumes/Data | tail -1)
mkdir -p /Volumes/cargoship-src
mount_apfs -o ro -s "$snap" /System/Volumes/Data /Volumes/cargoship-src || exit 1
trap 'umount /Volumes/cargoship-src' EXIT
/usr/local/bin/cargoship sync /Volumes/cargoship-src/Users/me/my-data s3://my-bucket/archives --quiet
```

`tmutil listlocalsnapshots` lists the oldest first, so `tail -1` is the one just
taken. macOS removes local snapshots on its own after about a day, or sooner
when the disk is short of space.

### Windows (Volume Shadow Copy)

Expose the shadow copy at the same drive letter each time, and back up that
drive. On Windows Server, `diskshadow` does it with a script such as
`C:\cargoship\shadow.dsh`:

```text
set context persistent nowriters
add volume C: alias data
create
expose %data% B:
```

```bat
diskshadow /s C:\cargoship\shadow.dsh
cargoship sync B:\Data s3://my-bucket/archives --quiet
echo delete shadows exposed B: > C:\cargoship\release.dsh
diskshadow /s C:\cargoship\release.dsh
```

Windows client editions have no `diskshadow`; `vshadow` from the Windows SDK
can expose a shadow copy at a drive letter in the same way. A symbolic link or
junction to the shadow copy's `\\?\GLOBALROOT\…` path starts a new dataset
each time, since sync resolves it. If you can't expose the snapshot at a fixed
path on your platform, say so on
[the issue tracker](https://github.com/scttfrdmn/cargoship/issues): a sync
option that names the dataset's source path would cover it.

## An application dump

A dump is a consistent copy the application makes itself, while it keeps
running. Write it to a directory of its own, and back that directory up:

```bash
pg_dump --format=custom --file=/srv/dumps/app.dump app
sqlite3 /var/lib/app/app.db ".backup '/srv/dumps/app.db'"
cargoship sync /srv/dumps s3://my-bucket/dumps --quiet
```

Each new dump has a new modification time, so each sync uploads it again in
full.
Exclude the live files from the sync of their own directory, so that they
aren't left out, and reported, every night:

```bash
cargoship sync /var/lib/app s3://my-bucket/app --exclude 'app.db*' --quiet
```

Pass the same `--exclude` on every sync of that source: a sync without it backs
the excluded files up as new files.

## Pause the writers

If the application can stop for as long as the run takes, stop it, back up, and
start it again:

```bash
#!/usr/bin/env bash
systemctl stop app || exit 1
trap 'systemctl start app' EXIT
/usr/local/bin/cargoship sync /var/lib/app s3://my-bucket/app --quiet
```

For a VM image, shut the VM down, or use the hypervisor's own snapshot and back
that up at a fixed path, as above.

## Scheduled backups

A snapshot, dump or pause fits in the cron job or timer that runs the sync
([Put it on a schedule](/start/keep-it-current#put-it-on-a-schedule)). If a run
still exits `1` with `skipped_files`, a file outside the snapshot, the dump or
the paused service is being written: the `path` says which.

A fleet agent's watch path can be a snapshot's fixed path too. Replace the
snapshot between cycles, not during one: a cycle that finds its watch directory
replaced while it runs stores nothing
([#2206](https://github.com/scttfrdmn/cargoship/issues/2206)), and the next
cycle backs up the new snapshot.

## See also

- [What is and isn't backed up](/intro/data-safety): what CargoShip checks
  while it reads, and on which platforms.
- [Incremental sync](/guides/sync): how a sync finds the version it builds on.
- [Exit codes](/reference/exit-codes): telling a left-out file from a failure in
  a script.
