---
title: Upgrading and behaviour changes
description: What changed for users in each release from v0.40 to v0.51, and what to do about it.
---

# Upgrading and behaviour changes

CargoShip is pre-1.0, so a minor release can change behaviour. Most changes from
v0.42 on make a command **refuse** something that used to lose data, cost money,
or do nothing. This page lists, per release, every change you can notice and what
to do about it. The [changelog](https://github.com/scttfrdmn/cargoship/blob/main/CHANGELOG.md)
has the full detail.

::: tip Before you upgrade
- **Read the sections between your version and the new one.** Scripts are what
  usually break: a new refusal, a new exit code, or a flag that now does something.
- **Archives stay readable.** Every release reads archives written by earlier ones.
  Going back is the risky direction: some archives written by v0.44.0 and later
  aren't found by older releases (see [v0.44.0](#v0-44-0)).
- **Fleet mode, v0.51.0: check each agent before you upgrade it**
  ([v0.51.0](#v0-51-0)). An agent that hits one of these stops backing up:
  - `ghostship run SOURCE_DIR S3_URL` without a writer id exits `2`. Add
    `--writer-id`. Its data then goes under `S3_URL/writers/<id>/`, so its first
    cycle there uploads everything.
  - An agent whose `~/.cargoship.yaml` sets `security.require_encryption` needs a
    KMS key (`--kms-key-id`, `storage.kms_key_id`, or the ghostship config's
    `s3_config.kms_key_id`), or it exits `2`.
  - A watch path reached through a symbolic link in a parent directory needs
    `follow_root_symlink: true`, signed with `allow_scope_expansion: true`, or it
    fails every cycle.
  - Sign `allow_empty_source` or `max_delete_percent` into a watch path only once
    every agent that reads the config runs v0.51.0. An older agent doesn't know
    the keys: it ignores them, and under `--strict` refuses the config.
  - `fleet monitor --once` exits `1` for an unhealthy writer, and for a fleet with
    no writers unless `--allow-empty`. Check what a cron job does with that.
  - Regenerate each write-only writer's policy (`ghostship iam-policy
    --write-only`) and attach it, so the writer can read its own manifests
    ([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)). With a policy
    from before v0.51.0 it has no `s3:GetObject` on them: it diffs against its
    manifest cache, and a lost response to its final-manifest write is still
    reported as "taken by another upload".
- **A role that runs `sync` needs `s3:DeleteObject` from v0.51.0**
  ([#1563](https://github.com/scttfrdmn/cargoship/issues/1563)). A failed sync
  deletes the objects it stored; without the permission they stay, billed, until
  `cargoship delete` removes them.
- **Fleet agents that run `ghostship run --strict`: fix their configs before you
  upgrade them** ([v0.50.0](#sign-config-refuses-include-patterns-min-age-and-recursive-710)).
  From v0.50.0 such an agent refuses a config that sets `include_patterns`,
  `min_age` or `recursive` on a watch path, and refuses the saved copy of it too,
  so it has no config to fall back to. Remove the keys, bump `version`, re-sign,
  and let every agent adopt the new config; then upgrade.
- **Fleet mode: upgrade the agents first**, then re-sign their configs
  ([v0.46.0](#v0-46-0)), after fixing the keys `ghostship validate-config`
  names ([v0.47.0](#v0-47-0)).
- **Budgets are enforced on net from v0.49.0**
  ([v0.49.0](#contract-pricing-discounts-and-price-overrides-1391)). Without
  `cost_control.pricing`, nothing changes. With it, an upload a cost budget refused
  at list price may now go through. Set the same contract pricing on every machine
  that shares a budget store, so they all enforce the same figure.
- **Budgets shared between machines: upgrade them all together**
  ([v0.47.0](#v0-47-0)).
- **Run `cargoship config --validate` on each machine before upgrading to
  v0.47.0**: from v0.47.0, a config file that can't be parsed stops every
  command.
:::

## Upgrade checklist

Find the release you run now, and do everything on that row and the rows above it.

| You run | Do this before or right after upgrading |
|---------|------------------------------------------|
| v0.50.x | Check each fleet agent against the v0.51.0 items above (writer id, `require_encryption`, symlinked parents, the new watch-path keys, `fleet monitor --once`, the writer policy). Give `s3:DeleteObject` to roles that run `sync`. Update scripts that treat a declined `delete`, `scuttle` or `dataset prune` prompt, or a refused `delete --dry-run`, as success: each now exits `1`. A mistyped subcommand and many flag mistakes now exit `2`. Drop `--shard-count` from resumes, and `--kms-key-id`/`--encrypt-manifest` added to a resume. Then [check your data](#check-your-existing-data-once) for the v0.51.0 rows. |
| v0.49.x | Fix the configs of `--strict` fleet agents first (above). Update scripts that parse the `fleet status` table: it gains `VERSION` and `CONFIG` columns. Re-run `analyze` on buckets you decided about from its numbers. |
| v0.48.x | Add `--offline-pricing` to `estimate` runs that have no AWS credentials. If you have negotiated prices, set them under `cost_control.pricing`. If you have DEEP_ARCHIVE uploads and a cost budget, check their [recorded spend](#deep-archive-spend-recorded-before-v0-49-0). |
| v0.47.x | A source that is a symbolic link to a directory is now followed; a fleet watch path that is one needs `follow_root_symlink` ([v0.48.0](#v0-48-0)). Scripts that read the upload ID under `--quiet` must use `--json`. |
| v0.46.x or earlier | Read the [v0.47.0 upgrade notes](#v0-47-0) first: validate every config file, upgrade all machines that share a budget store together, and fix the fleet config keys `validate-config` names. |
| Any release before the one you install | [Check your existing data once](#check-your-existing-data-once), for the rows that apply. |

## Check your existing data once

Several fixes don't repair data already in S3. If you uploaded with an earlier
release, check these once:

| If you uploaded before | Check | Fix |
|------------------------|-------|-----|
| v0.42.0 | Run `cargoship verify --deep` on uploads that were **resumed**, or that saw S3 errors (500, 503 `SlowDown`) or files changing during the run. A retried chunk could be stored empty (#901), resume could bind files to the wrong chunks (#904), and a changing file could be archived at the wrong size (#910). | Upload again any upload that fails. |
| v0.43.0, with `--kms-key-id` | `aws s3api head-object` on an object of each direct, `--transporter none` or resumed upload: `SSEKMSKeyId` should be your key (#946). | Upload again, or copy the objects in place: `aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive --sse aws:kms --sse-kms-key-id KEY --metadata-directive COPY` (add the objects' `--storage-class`; a copy otherwise lands in STANDARD). |
| v0.43.0, with `--encrypt-manifest` | Look for a plaintext `manifest.partial.json.gz` beside a completed upload's manifest (#913). | Delete it. |
| v0.44.0, with `--storage-class` | `aws s3api head-object` on a chunk: `StorageClass` should be the class you asked for (#1000). | Re-class the chunks (below). |
| v0.47.0, in direct mode | A [direct upload](/intro/concepts#direct-upload) (`cargoship info` shows `Storage: direct (one object per file)`) made before v0.47.0 records no file modes, so its files restore as `0644` (#1241): a `0600` key comes back readable by every user, and a `0755` script loses `+x`. | After restoring, `chmod` the files that need it; or upload the tree again with v0.47.0, which records the modes. |
| v0.47.0, in direct mode, with a `..` directory | A direct upload of a tree with a directory directly under the source whose name starts with `..`, such as the `..data/` or `..2026_01_01_…/` of a Kubernetes ConfigMap or Secret mount, stored each file in it under its file name alone (#1335). Such a file could overwrite another file of that name, or be overwritten by it, while the upload reported success. Every release with direct mode before v0.47.0 has this bug. Run `cargoship verify --deep` on each such upload: an overwritten file reports CORRUPTED. A file the manifest holds no checksum for (an upload with `--no-file-checksums`, or one made before v0.29.1) reports UNVERIFIABLE, so the check can't clear it. | If `verify --deep` fails, upload the tree again with v0.47.0, which keys each file by its own path. |
| v0.47.0, and a run failed or was killed | A direct upload that **failed** left the files it had stored under `uploads/ID/` (#1338), and an upload killed by Ctrl-C or `SIGTERM` in its first 30 seconds left its chunks (#1244). Neither wrote a manifest, so `delete` can't find these objects, and they are still billed. List `s3://BUCKET/PREFIX/uploads/`: a folder with no `manifest.json.gz`, `manifest.encrypted.json.gz` or partial manifest, which no run is still using, is such a leftover. | Delete the folder: `aws s3 rm s3://BUCKET/PREFIX/uploads/ID/ --recursive`. |
| v0.49.0, to DEEP_ARCHIVE, with a cost budget | Spend recorded by v0.14.0–v0.48.0 for a DEEP_ARCHIVE upload may be **21 times too high** (#1391). | See [below](#deep-archive-spend-recorded-before-v0-49-0). |
| v0.51.0, and an upload was interrupted | Ctrl-C or `SIGTERM` left open the multipart uploads of the chunks in flight (#1437). Their parts are billed and don't show in `aws s3 ls`: `aws s3api list-multipart-uploads --bucket BUCKET --prefix PREFIX/uploads/`. | Abort them, or add an `AbortIncompleteMultipartUpload` lifecycle rule; see [Orphaned multipart uploads](/reference/recovery#orphaned-s3-multipart-uploads). |
| v0.51.0, and a sync failed or an upload was interrupted | A failed `sync` left the objects it stored, with no manifest (#1563), and an interrupted upload you won't resume left its chunks and partial manifest (#1534). Both are billed. List `s3://BUCKET/PREFIX/uploads/` for folders with no `manifest.json.gz` or `manifest.encrypted.json.gz`. | `cargoship delete s3://BUCKET/PREFIX/uploads/ID --dry-run`, then again without `--dry-run`. Since v0.51.0 `delete` removes such a folder, keeping any object another upload names, and so it also removes the v0.47.0 leftovers above. |
| v0.51.0, with `create upload --resume` | A `create upload --resume DIR` could finish the newest interrupted upload under the prefix even when it was an upload of another directory (#1435). `cargoship info` shows the `Source:` an upload records; compare it with the directory you resumed from. | Upload the first directory again: that upload lacks the files the interrupted run hadn't stored, and holds the other directory's. |
| v0.51.0, resumed with an added KMS key | A resume could add `--kms-key-id` (or `storage.kms_key_id`) or `--encrypt-manifest` to an upload started without it (#1527), so the chunks stored before the resume aren't under the key. `aws s3api head-object` on its chunks: some lack `SSEKMSKeyId`. | Upload it again. |
| v0.51.0, on Windows | A writable file uploaded on Windows recorded mode 0666 (#1439), so it restores world-writable on Unix. | `chmod` such files after restoring. |
| v0.51.0, resumed, with a budget | A completed resume recorded only what it uploaded, not the chunks the interrupted run had stored (#1438), so `budget status` reads low by those. `cargoship info` gives the upload's full size. | No command corrects a record; lower the project's limits by the shortfall if it matters. |
| v0.51.0, with `--auto-tier` and a budget | Each `--auto-tier` upload was recorded as one STANDARD entry at STANDARD's rate (#1497), whatever classes its chunks went to. | Nothing; those records stay as they were, and later uploads are recorded per class. |

To re-class chunks stored as STANDARD by mistake (#1000), copy them in place and
leave the manifests in STANDARD. Add `--sse aws:kms --sse-kms-key-id KEY` for a
KMS upload:

```bash
aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive \
  --exclude '*' --include '*.tar.zst' --include '*.tar' \
  --storage-class DEEP_ARCHIVE --metadata-directive COPY
```

### DEEP_ARCHIVE spend recorded before v0.49.0

From v0.14.0 through v0.48.0, with credentials allowed `pricing:GetProducts`, live
pricing charged DEEP_ARCHIVE storage at Deep Archive's *staging* rate, $0.021 per
GB-month, 21 times the class's $0.00099. So the budget gate overstated DEEP_ARCHIVE
uploads: it could refuse one that fit a cost budget, and alerts fired early. It
never undercounted. Credentials without that permission, including the write-only
fleet-agent role, priced from the table, correctly. **Upgrading doesn't repair
records already written.**

**Find them.** A DEEP_ARCHIVE record whose `cost` ÷ `size_gb` is about `0.021` was
priced at the staging rate; one priced correctly is nearer `0.0015`. The records
are in the budget store: the `records` array of `~/.cargoship/budgets.json` for
the default store (`$XDG_DATA_HOME/cargoship/budgets.json` when `XDG_DATA_HOME`
is set; use that path below), or of an S3 store's `projects/<project>.json` and
`global.json` objects. For the default store:

```bash
jq -r '.records[] | select(.storage_class == "DEEP_ARCHIVE" and .size_gb > 0)
  | [.project_id, .timestamp, .size_gb, .cost, (.cost / .size_gb)] | @tsv' \
  ~/.cargoship/budgets.json
```

`cargoship cost project P --json` shows a project's `by_storage_class` spend and
`average_cost_per_gb`, which tells you whether a project is affected, but not
which records.

**What you can do.** No command reprices or removes a record: `budget remove`
removes a project's limits and keeps its spend, and deleting an upload doesn't
lower it. So either:

- **raise the limits** by the overstatement, about 95% of each affected record's
  cost: `cargoship budget set P --cost NEW`, and `budget set --global --cost NEW`
  for the global ceiling; or
- **start a new store** (point `cost_control.budget_store_location` somewhere new,
  or move the local file aside) and set the budgets again. A new store has no
  recorded spend, so it counts nothing of what is already stored.

## v0.51.0

| Change | What to do |
|--------|------------|
| **`sync` and `ghostship run` refuse an empty source** (#1450). An unmounted share's mount point, or the directory Docker creates for a missing bind-mount source, is empty. With `--track-deletes` such a sync recorded every file deleted and exited `0`, and a later `dataset prune` then deleted all of the data; without it, every run reported no changes while backing up nothing. Now a sync whose source holds no files fails with exit `1` when the previous version holds files, and so does a first sync of an empty directory, which used to report everything up to date and store nothing. A `ghostship` cycle fails the same way, every interval until the source is back. See [An empty or shrinking source is refused](/guides/sync#an-empty-or-shrinking-source-is-refused). | Where an empty directory is expected, pass `sync --allow-empty-source`, or set `allow_empty_source: true` on the watch path. Upgrade agents before you sign a config with the key: an older agent's `--strict` refuses it as unknown. |
| **A sync that records more than half the files deleted is refused** (#1450). Under `--track-deletes`, a version that would record more than 50% of the previous version's files deleted fails with exit `1`, as rsync's `--max-delete` refuses, since a partly mounted source looks like a mass deletion. | When the deletions are real, pass `--max-delete-percent 100` for that run (or a higher cap), or set `max_delete_percent` on the watch path. A small dataset reaches the cap quickly: replacing both files of a two-file tree deletes 100% of it. |
| **An interrupted upload aborts its open multipart uploads** (#1437). Ctrl-C or `SIGTERM` during an upload left every chunk that was part way through a multipart upload open: the abort was sent on the context the interrupt had cancelled, so it never reached S3. Their parts stayed billed, and no object listing (`aws s3 ls`, `delete`, `scuttle`) shows them. The abort now runs on a context of its own, bounded at 30 seconds. A crash, `kill -9` or power cut still can't abort anything. | Check each bucket you upload to once for leftovers: `aws s3api list-multipart-uploads --bucket BUCKET --prefix PREFIX/uploads/`. Abort the ones no running upload owns ([Orphaned multipart uploads](/reference/recovery#orphaned-s3-multipart-uploads)), and add the abort rule every [lifecycle template](/guides/cost/lifecycle) has. |
| **`ghostship run` and `fleet monitor` re-read the budget store** (#1441). Both built their budget view once, at startup. An agent never enforced a budget set or lowered after it started, and counted only its own spend plus what the store held when it started, so N agents sharing a ceiling could spend up to N times it; `fleet monitor` never saw the spend the agents recorded, so its budget alerts never fired. Now every budget check before an upload or sync cycle, and every `fleet monitor` pass, reads the store first. A store that can't be read then refuses the cycle, as one that can't be loaded at startup does, and fails the monitor pass. Two cycles that check at the same moment can still both pass: the check isn't a reservation. | Nothing. Restarting agents to pick up a new budget is no longer needed. |
| **An upload copied to another upload ID is refused** (#1426). A manifest records the upload ID it was written as, and every key it names is under that upload's `uploads/<id>/`. An upload copied or moved to a new ID (`uploads/A/` to `uploads/B/`) kept A's manifest, so B read A's objects: `verify --deep B` checked A's data and passed after B's own was deleted, and `delete B` deleted A's chunks. Now `verify`, `restore`, `download`, `browse`, `info`, `list` and `delete` refuse a manifest that records another upload ID than the one in its URL, naming both, with exit `1`. Each takes a new `--allow-relocated` (delete already had it, for a copy at another prefix): the copy's keys under `uploads/A/` are then read under `uploads/B/`, so it reads, verifies and deletes its own objects, never A's. A chain whose ancestor records another ID is refused too. `delete`'s safety check now looks for other uploads that name the objects of the upload being deleted, not of the one its manifest records, so deleting a copy that shares objects with its original (a legacy direct upload's) is refused. Listings (`dataset`, `restore --dataset-id`, `sync`, `delete`'s and `prune`'s checks) count such a copy as a manifest they can't read: `sync`, `prune` and deleting another upload under that prefix refuse until it is dealt with. | If you copied uploads to new IDs under the same prefix, pass `--allow-relocated` to read or delete the copies, or delete them with `delete --allow-relocated`. A copy to another prefix that keeps the upload ID is unchanged. |
| **A resume refuses another source's upload** (#1435). `create upload --resume DIR` took the newest partial manifest under the prefix, whichever directory it was an upload of, from the first 1,000 keys only. It finished that upload with DIR's files in it, while the files of the first directory it hadn't stored yet went missing, and exited 0. Now it lists every page and picks the newest unfinished upload of DIR to this bucket and prefix. An upload with an encrypted manifest (`--encrypt-manifest`) is never picked, since `create upload` can't read its source, but the warning or error names it. Every resume (`create upload --resume`, `upload --resume`, `cargoship resume`) now refuses an upload whose partial manifest records another source, bucket or prefix, naming what it records. | If a `create upload --resume` now fails with "no interrupted upload of DIR", there is nothing of DIR's to resume: run it without `--resume`. If you ever resumed with `create upload` from a directory other than the one the upload was started from, upload the first directory again: that upload lacks the files the interrupted run hadn't stored, and holds the other directory's. |
| **`verify --deep` checks each frame's uncompressed span, and restore no longer trusts it** (#1427). A framed chunk's index records, for each frame, where its bytes sit in the compressed object and in the uncompressed archive. `--deep` checked only the compressed half (tiling, frame magic, frame checksum), and restoring one file sliced its frame's decoded bytes by the uncompressed half. A frame index whose uncompressed offset was off passed `--deep`, and restore wrote the wrong bytes for a file with no checksum of its own (the default, #548), reporting it restored. Now `--deep` decodes each frame, which must give exactly its recorded uncompressed size, and the frames' uncompressed spans must tile the archive from 0; a chunk that fails is `CORRUPTED`. A chunk whose frames record no checksum is still `STRUCTURE ONLY` when its spans check out. Restore takes a file from its frame only when the file's own tar header sits right before its data and names it, with its size. Otherwise it restores the file from the whole chunk, which finds it by name. | Nothing. A restore of a file whose tar header is in an earlier frame than its data, or whose name or size is in a PAX record, now downloads its whole chunk. `verify --deep` decodes each framed chunk twice, so it takes more CPU. |
| **`restore` and `browse` count every retrieval fee** (#1442). The retrieval estimate that `--max-restore-cost` and `--dry-run` use priced only the per-GB fee of GLACIER and DEEP_ARCHIVE chunks. It left out the restore request each chunk bills (per 1,000: GLACIER $10 expedited and $0.05 standard; DEEP_ARCHIVE $0.10 standard and $0.025 bulk), and the per-GB fee S3 bills on reads from GLACIER_IR ($0.03) and STANDARD_IA and ONEZONE_IA ($0.01), which it counted as free. Now both are in the estimate, net of `cost_control.pricing`, and the cap is compared with the total. 1,000 GLACIER chunks of 10 MiB at `expedited` went from $0.29 to $10.29, and 100 GiB of GLACIER_IR from $0.00 to $3.00. The text adds an `including $X for N restore request(s)` line under the estimate when the requests cost anything. | A script with a `--max-restore-cost` set from the old estimates may now abort: run `--dry-run` and raise the cap if the new total is what you expect to pay. |
| **A `ghostship` watch path reached through a symbolic link in a parent directory needs `follow_root_symlink`, and is pinned** (#1417). Only a watch path that was itself a link was checked, so `/x/share/docs`, where `share` is a link, was followed without the key and never pinned: repointing `share` made the next cycle back up the other directory under the same dataset, exit 0 and report the writer healthy. Now a link anywhere in the path counts as a followed link: without the key each cycle is refused, naming the link and the directory the path resolves to; with it, the first cycle pins that directory and a later cycle is refused once the path resolves anywhere else. This includes system links such as macOS's `/tmp` → `/private/tmp` and `/var` → `/private/var`. `ghostship run SOURCE_DIR S3_URL` refuses such a `SOURCE_DIR`. | Watch the directory the error names, or set `follow_root_symlink: true` on the path and publish that version with `allow_scope_expansion: true`. With `SOURCE_DIR S3_URL`, pass the resolved directory. |
| **`restore --dataset-id` and `browse --dataset-id` refuse to pick the newest version while a manifest can't be read** (#1428). They skipped any manifest under the prefix they couldn't read (corrupt, a KMS denial, an S3 5xx after retries). With the newest version's manifest unreadable, `restore --dataset-id` said `restoring v1`, restored the older version and exited `0`. Now the newest version (no `--version`), and the newest by a date (`--as-of`), are refused with exit `1`, naming each manifest that can't be read, as `sync` already does. `--version N` naming a version that can be read still runs, with a `WARNING:` that names them; a `--version` that isn't found says it may be one of them. `dataset diff` follows the same rule for `--from` and `--to`, `dataset list` refuses, and `dataset versions` lists what it can read with a warning on stderr. | Fix access to the manifests named (or delete an upload that is beyond repair), or pass `--version`. |
| **A failed Price List lookup is retried after 15 minutes** (#1443). When a live price lookup failed (a network blip, a throttle), the price from the built-in table was cached for the whole pricing cache duration, 24 hours by default. A long-running `ghostship run` priced every cycle from the table for a day, and with `cost_control.require_live_pricing` refused every cycle for that day. Now the table price stands for 15 minutes, as a failed lookup does elsewhere, then the live price is tried again. | Nothing. |
| **Forecasts and the burn rate count idle days** (#1443). `cost forecast`, `cost burnrate` and `cost exhaustion` indexed only the days with recorded spend, as if they were consecutive: $10 on three days 30 days apart forecast $330 for the next 30 days, and the burn rate read $10 a day. Now every calendar day from the first record through yesterday counts, a day with no upload at $0, and today counts once it has an upload. That example now forecasts $31 (linear) and burns $0.49 a day. `historical_days` is the number of calendar days. | Forecasts for projects that upload in bursts drop. Re-check any budget decision made from one. |
| **A cost that can't be saved to the budget store is reported** (#1443). When writing the budget store failed after an upload (S3 AccessDenied, or a store that kept changing across every retry), the spend was lost behind one log line. `upload` and `sync` now print `⚠️  cost tracking failed: the upload's cost was not saved to the budget store …`, and `ghostship run` logs `cost tracking failed` for the cycle. The upload itself still succeeds. | Fix the store's permissions if you see it: that spend isn't counted against your budgets. |
| **Restore checks a frame's checksum even when the endpoint ignores `Range`** (#1429). Restoring one file from a framed chunk fetches just its frame, and checks it against the frame's checksum before decoding (#439). An S3-compatible endpoint that ignores the `Range` header returns the whole object; restore then skipped the checksum and decoded the whole object, so a tampered frame restored. Now it cuts the frame out of the whole object, checks it, and decodes only it. A frame that lies outside the object returned, or a ranged answer of the wrong length, fails that file's restore. | Nothing. Against such an endpoint a restore still downloads the whole object for each frame, as before. |
| **An upload never writes over another with the same upload ID** (#1436). A new upload's ID was the date plus 32 random bits, and nothing checked whether `uploads/ID/` was already in use: one that drew an earlier upload's ID replaced its chunks and manifest and orphaned the rest, and both runs reported success. An agent uploading every 5 minutes under one prefix had about a 0.35% chance of that a year. A new upload now lists `uploads/ID/` before its first write and refuses an ID in use, and writes its final manifest with `If-None-Match: *`, so it fails rather than replace a manifest that appeared while it ran. A sync version that only records deletions is written the same way. **Upload IDs are now the date plus 16 hex digits** (64 random bits), such as `20261203-9f3a6c2e1b0d4f57`. IDs of uploads made before, with 8 hex digits, stay valid everywhere. | A script that matches upload IDs with exactly 8 hex digits, such as `[0-9]{8}-[0-9a-f]{8}`, must accept 16 as well. An upload refused with "upload ID … is already in use" wrote nothing: run it again, and it draws a new ID. The check is one LIST of the prefix (`s3:ListBucket`); an identity that may not list it, such as a write-only agent, skips the check, and the conditional manifest write still applies. |
| **`ghostship run --config-url` refuses a pulled config it can't save as its baseline** (#1419). When the baseline directory couldn't be written, the agent adopted the config anyway with one warning ("a restart will check the next config against an older one"). With nothing saved, every restart was in fact a first start, so rollback, unbound-signature and scope-widening protection were all gone: an older config replayed into the control prefix was adopted, with an empty `config_error` and exit 0. Now such a config is refused like any other refused config: the agent keeps running the config it saved last and reports the refusal in `config_error` (`fleet status`, `fleet monitor`), and `--once` exits 1. With no saved config to fall back to, the run exits 1 and backs nothing up. A followed watch path whose pin can't be saved fails that source's cycle instead of being backed up. | Make the baseline directory (`--config-baseline-dir`, default `~/.cargoship/fleet-baseline`) writable by the agent's user; the error names it. In a container, check that the state volume is owned by the user the agent runs as. |
| **A scope widening adopted at startup is logged** (#1425). Only a refresh logged `adopted config that widens scope (allow_scope_expansion=true)`, so under `--once` (cron) no widening was ever logged. The startup path now logs it too, with the config `version`. | Nothing. A log alert on that message now also fires for cron agents. |
| **Decoding a frame is bounded by its recorded size** (#1430). Restoring one file from a framed chunk decodes just its frame into memory, and that decode was bounded only by the library's 64 GiB default: a frame of a few KB recorded as 2,048 bytes decoded to the 256 MiB it held, and the restore still succeeded. The decode now stops a little past the frame's recorded uncompressed size (never below 8 MiB, the window the encoder declares), and a frame that decodes to any other length fails that file's restore. `balance --execute`, which holds each file it moves in memory, now reads a file only to the size the manifest records, and refuses a file whose tar header records another size. | Nothing. |
| **`verify` passes on pruned datasets** (#1451). After `dataset prune`, verify failed on the version prune rewrote self-contained, and on every later version: `Duplicate chunk (shard 0, id 0)`, or `invalid shard ID 0` when the newest kept version only recorded deletions. The data was fine. Restore and sync worked all along. | Nothing. If you stopped verifying pruned datasets, run verify on them again. |
| **`dataset prune` accepts a chunked dataset with a deletion-only version** (#1452). A `--track-deletes` sync whose only change was deletions stores no files and no chunks, and prune counted it as a direct upload. So it refused every chunked dataset that had one, saying the dataset "mixes direct-upload and chunked versions". | Run the prune again. |
| `fleet monitor --once` exits 1 and alerts when a writer checks in but is unhealthy (a `config_error`, a source with no successful backup for longer than `--threshold`, no sources, or a clock more than 5m ahead of S3's), and when it finds no writers at all (#1420, #1421, #1418). | Expect cron monitors to start failing on fleets with long-failing sources. If one finds no writers, point it at the bucket root for `--config-url` agents (it prints the URL), or pass `--allow-empty` for a fleet whose agents haven't reported yet. Fix the clock (NTP) on any writer reported as running ahead of S3's. |
| **`sync` builds on the chain head, not on the version with the newest timestamp** (#1453). Timestamps come from the writer's clock. After the clock stepped back (an NTP correction, a NAS booting with a stale clock), sync built on the parent version instead. The dataset forked, a version number repeated, and every change since the parent was uploaded again. | Nothing. A dataset that already forked this way still restores its HEAD (the highest version). `dataset versions` shows the fork. |
| **`cost upload`, `migrate --dry-run` and `lifecycle --estimate-size` use CargoShip's prices** (#1443). Each had a price table of its own that never read live prices, never said so, and ignored `cost_control.pricing`. `cost upload` priced everything as STANDARD at $0.023. `migrate --dry-run` priced storage as STANDARD whatever `--storage-class` said, and charged $0.005 per shard for the upload. `lifecycle --estimate-size` had GLACIER at $0.004, INTELLIGENT_TIERING at $0.0225 and GLACIER_IR at STANDARD's price. Now each prices live from the AWS Price List where your credentials allow, else from the built-in table with a warning on stderr, net of your contract pricing. `cost upload` reads each object's storage class with `HeadObject`. | `cost upload` needs `s3:GetObject` on the upload's objects (it HEADs them). Expect lower figures for archive classes. |
| **`--auto-tier` is budget-checked at its dearest class** (#1443). The pre-upload budget gate priced an `--auto-tier` upload as STANDARD. It now prices the dearest class the tiers can reach under `--tier-max`, since which class each chunk lands in isn't known until it is uploaded. For many small files stored directly, that is DEEP_ARCHIVE's PUTs, ten times STANDARD's. The cost recorded afterwards is per class (#1497, below). | An `--auto-tier` upload of many small files can now be refused by a tight cost budget. Raise the budget, or cap with `--tier-max`. |
| **`cost estimate` no longer claims compression savings** (#1443). The text printed a "compressed at 22%" size and an "Estimated Compression Savings" block that weren't modelled. | Nothing. |
| **The resume state records real totals** (#1438). The local state an interrupted upload leaves (`~/.cargoship/state/`) recorded 0 total files and 0 total bytes, and counted the files of chunks that failed or were cancelled as completed. So re-running `upload` never offered to resume it: it started a new upload and left the interrupted one's chunks and partial manifest billed. The budget check of `cargoship resume` (#991) checked 0 bytes and never refused, `resume list` showed 0%, and `resume clean --completed` matched nothing. The totals are now the scan's, and only stored files and their bytes count as completed. A completed resume (`cargoship resume`, `upload --resume`, `create upload --resume`) records the whole upload in the budget, at its final manifest's `total_bytes`. Before, it left out the chunks it skipped as already stored. A state is complete only once its final manifest is written, not when every file is stored: a state that stored every file but has no manifest is one for `cargoship resume` to finish. | Nothing, for new uploads. A state saved by an earlier release still has zero totals, so `upload` won't offer to resume it. Resume it with `--resume` or `cargoship resume ID`. If you track budgets, an upload you resumed before this release was recorded short by the chunks the resume skipped. `cargoship budget status` reads low by that much; `cargoship info` gives the upload's full size. |
| `ghostship sign-config` refuses, and `validate-config`/`run` warn about, the settings only the legacy `ghost-ship` daemon reads (#1462): `s3_config.use_transfer_acceleration`, `concurrency`, `multipart_threshold`, `multipart_chunk_size`, `http_transport`, `optimization_config`, `max_concurrent_jobs`, `worker_pool_size`, `reporting_enabled`, `report_interval`. `ghostship run` never read them. A config signed earlier still verifies and runs, with a warning per key; `--strict` refuses it. | Remove the keys from each fleet config, bump `version` and re-sign. Configs based on the shipped examples carry most of them. |
| **`sync --force` keeps the dataset** (#1454). The full version is the dataset's newest version: it gets the next version number and builds on nothing. `restore --dataset-id` reaches it as HEAD, and `prune` removes the older versions when you ask. Before, it started a new dataset, so `restore --dataset-id` with the old ID returned the data from before the forced sync. A `ghostship` writer's full cycle after its 30-day manifest cache expires does the same. | Nothing. A directory already split by an earlier `--force` keeps its two datasets; `dataset list` shows both. |
| **`--version N` in a forked dataset** (#1454) picks the version HEAD descends from, or refuses and names each candidate's upload ID. Before, it used whichever was listed first. `dataset diff --from/--to` also take an upload ID. | If a restore is refused, name the version by its upload: `s3://BUCKET/PREFIX/uploads/UPLOAD_ID`. |
| **exFAT modification times** (10 ms) count as unchanged (#1454), so a tree restored onto an exFAT drive isn't uploaded again. | Nothing. |
| **`dataset prune` counts objects that exist** (#1454). It used to report every name an object may have had. | Nothing. |
| `ghostship run SOURCE_DIR S3_URL` needs a writer id (`--writer-id`, `--writer-id auto`, or `CARGOSHIP_WRITER_ID`), and exits `2` without one (#1448). Without one it used to write to `S3_URL` itself, where `fleet status` and `fleet monitor` never look. | Add `--writer-id` to any such agent. Its next cycle is then a full backup under `S3_URL/writers/<id>/`. The versions it wrote under `S3_URL/uploads/` stay where they are, readable with `cargoship dataset list S3_URL`. |
| `fleet status`/`monitor` take a writer's id from its `writers/<id>/` key; a heartbeat whose `writer_id` names another writer is shown as unusable and alerted on as stale (#1423). A fleet base with a `writers` segment (`s3://B/writers`, `s3://B/writers/x`, `s3://B/a/writers`) is refused by `ghostship init`, `sign-config --config-url`, `run --config-url` and `iam-policy`, and the writer ids `fleet` and `writers` are reserved (#1424). | Nothing, for a fleet whose base has no `writers` segment and no writer named `fleet` or `writers`. Otherwise, move the fleet to a new base, or rename the writer: provision it with `ghostship init` under the new base or id, re-sign its config, and `scuttle` the old one. |
| **`ghostship run` honours the config file's encryption settings** (#1459). An agent whose `~/.cargoship.yaml` sets `security.require_encryption: true` but which has no KMS key (no `--kms-key-id`, no `s3_config.kms_key_id` in its ghostship config, no `storage.kms_key_id` in the file) now refuses to start, or refuses a pulled config and keeps its last-good one, where it used to upload under the bucket's default encryption. An agent whose config file sets `storage.kms_key_id` now encrypts with that key when nothing else names one. | Before upgrading such an agent, give it a key, or remove `require_encryption` if it isn't meant to apply to the agent. |
| **A config boolean that isn't `true` or `false` stops every command** (#1460). `security.require_encryption`, `storage.sse_encryption` and `cost_control.require_live_pricing` set to a quoted `"true"`, a number, or an empty value now exit 2 naming the key. A quoted or numeric `require_encryption` used to be treated as unset, so encryption wasn't enforced. | Write the value as `true` or `false`, without quotes. `cargoship config --validate` points at it. |
| **`delete` removes everything under the upload's own prefix** (#1432). `delete` now also removes objects under `uploads/<id>/` that the manifest doesn't name, such as a leftover partial manifest or orphan chunks. An object there that another upload's manifest names is kept and listed as `Kept`. | Nothing, unless you store your own objects under a CargoShip upload's `uploads/<id>/`. Move them first, and check with `delete --dry-run`. |
| **A dedup duplicate restores with the mode it records** (#1431). Restore used to give a chunked `--enable-dedup` duplicate the mode of the file it duplicates. A duplicate that records its own mode now gets that one. | Nothing. Manifests written so far record no mode for duplicates and restore as before. |
| **`create upload --chunk-size-mb` takes effect** (#1492). It used to be accepted and ignored, so chunks were always sized adaptively. Its default is now `0` (adaptive), so a default upload is unchanged. A set value (5-5120) fixes the chunk size, and packs even a small tree into chunks. Any other value exits 2. | Scripts that passed `--chunk-size-mb` now get that size; drop the flag to keep adaptive sizing. Interrupted uploads from earlier releases resume adaptive, as they ran. |
| **A resume keeps the upload's shard count; Windows uploads record 0644** (#1439). `upload --resume` uses the shard count the interrupted upload started with, and a `--shard-count` that disagrees exits 2. A writable file uploaded on Windows records mode 0644 instead of 0666 (read-only stays 0444). | Drop `--shard-count` from a resume, or pass the original count. Files from an earlier Windows upload restore world-writable on Unix: `chmod` them after restoring. |
| **More command-line mistakes exit 2, before any AWS call** (#1463). Flags that can't be combined, an unknown `--storage-class` on `upload`/`sync`/`create upload`/`migrate`, an unknown `--format`, `--transporter`, `--tracing-exporter`, `--provider`, `--period`, `--severity`, alert channel or context, a malformed S3 URL, an out-of-range budget limit or `migrate --shard-count`, and a negative `restore`/`browse --version` exited 1, some after reaching S3. `alerts test --severity bogus` exited 0. `--storage-class` is now case-insensitive and takes `-` for `_`. | A script that treated these as retryable (`1`) should fix the command line instead. Nothing to do for a correct invocation. |
| **`multipart_threshold` takes effect; `use_transfer_acceleration: true` is refused** (#1493). `S3Config.MultipartThreshold` now sets when a `pkg/aws/s3` upload goes multipart (0 keeps the 16 MiB default). `UseTransferAcceleration: true` used to be accepted and ignored. It now fails `S3Config.Validate`, the `cargoship-cost` config load (exit 2) and ghost ship config validation, since CargoShip doesn't support S3 Transfer Acceleration. | Remove `use_transfer_acceleration: true`, or set it to `false`. A library caller that wants acceleration can set `UseAccelerate` on its own S3 client. Check any `multipart_threshold` you set, since it now applies. |
| **A file without a checksum of its own is refused when its archived size differs from the manifest's** (#1434). Files with a checksum were already refused (#985). | Re-run with `--no-verify` to restore such a file as archived. |
| **Restore retrieves chunks in INTELLIGENT_TIERING's archive tiers** (#1434). It used to request no retrieval, and the download failed with InvalidObjectState. Archive Access is retrieved like GLACIER, and Deep Archive Access like DEEP_ARCHIVE (no `--tier expedited`). | Nothing. `--restore-days` doesn't apply to these chunks, because a restored object moves back to the Frequent Access tier. |
| **`lifecycle --estimate-size` estimates only** (#1446). It used to apply the template and then print the estimate. Without `--template` it was ignored. Now it prints the estimate for the bucket's region, net of your contract pricing, and writes nothing to the bucket. Without `--template`, or combined with `--remove`, `--export`, `--import` or `--list-templates`, it exits 2. | A script that relied on `--estimate-size` to apply a template must drop the flag, or run the command again without it. |
| **Cost estimates price GLACIER and DEEP_ARCHIVE's per-object overhead as S3 bills it** (#1445). S3 adds 40 KB to every GLACIER and DEEP_ARCHIVE object, 8 KB at STANDARD's price and 32 KB at the class's. `estimate --show-comparison`, `analyze` and `cost upload` priced it as a 40 KB minimum at the class's price. 1,000 DEEP_ARCHIVE objects of 4 KB went from $0.000038 to about $0.00021 a month. Each price taken from the built-in table now gets its own stderr warning per class and component (storage, requests, …), not one per class. `estimate` on an empty directory says "No files found to archive" instead of pricing 0 GB (or failing with `--format json`). | Expect higher archive-class figures for small objects, and more fallback warning lines when the Price List is unreachable. |
| **Mistyped subcommands exit 2** (#1461). Under a group command (`cost`, `fleet`, `ghostship`, `restore jobs`, …) a mistyped subcommand printed the group's help and exited 0; it's now exit 2 with a suggestion, and so is any argument to `config`. | Fix the subcommand name in any script that relied on the exit 0. |
| **Chunk flags pack into chunks** (#1461). `--compression-level`, `--shard-count`, `--shard-strategy`, `--enable-dedup` and `--frame-size` were silently dropped when a small tree went direct; setting one now packs the tree into chunks. With `--direct-upload`, `--force-direct-upload`, or on the resume of a direct-mode upload, they're exit 2. | Drop the chunk flags where you want direct objects. |
| **`create upload --progress-format json` keeps stdout JSON** (#1461). Everything but the result lines goes to stderr; `text` prints a progress line every 5 s. `balance --format json` with `--dry-run` or `--execute` is exit 2. | Read the human output from stderr. Use `balance --format json` without `--dry-run`/`--execute`. |
| **One selection, one operation** (#1461). Two of `download --files/--pattern/--shard-ids`, or two of `lifecycle --list-templates/--template/--export/--import/--remove`, are exit 2; the first used to win. | Give one. |
| **Cost commands use your profile and region** (#1461). `cost …` and the dashboard's cost views ignored the config file's `aws.profile` and `aws.region` and `AWS_REGION`, always loading the default profile in us-east-1. | If you relied on that, pass `--region` explicitly. |
| **`alerts test` fails when nothing is delivered** (#1461). It also fails when an enabled channel couldn't be tried (e.g. a Slack or webhook URL not in the environment), naming why. | Set `CARGOSHIP_SLACK_WEBHOOK_URL` / `CARGOSHIP_WEBHOOK_URL` where you run it, or disable the channel. |
| **`restore jobs check` exit status** (#1461). It exits 1 when a check fails and 75 while a job still waits; it always exited 0. | Treat 75 as "try again later", as for `restore`. |
| **`upload --dvc-stage` naming no stage is exit 2** (#1461). `--git-metadata` outside a repository warns and records no metadata. | Fix the stage name, or run from a DVC project. |
| **`cost_control.upload_history_location` is read** (#1464). Set to a path, or `true`, it turns on the per-upload history. Before, it did nothing, and a relative path is now refused. | If the key is set and you don't want the history, remove it. Use an absolute or `~/` path. |
| **A bad `magika:` value refuses every command** (#1464). A wrong type or a bad `timeout` used to turn detection off silently. A misspelt key is now listed as unread. | Fix the value that `cargoship config --validate` names. |
| **Flags that don't apply are refused** (#1464). For example: `upload --tier-max` without `--auto-tier`, `--fail-on` without `--check-access`, `create upload --shards 0`, `resume clean --completed --older-than`, `cost report --period` with `--format compliance`, `--context bogus`. Each exits 2. | Remove the flag, or add the one it depends on. |
| **A declined `delete`, `scuttle` or `dataset prune` prompt exits 1** (#1464), and so does a `delete --dry-run` that would be refused. Each used to exit 0. | A script that treats a declined prompt or a refused dry run as success should accept 1. |
| **`upload` and `create upload` print their failure reports on stderr** (#1464). They used to go to stdout. | Read stderr for them. |
| **`cost upload` takes the upload URL, and `--prefix` defaults to the bucket root** (#1449). `cost upload s3://BUCKET/PREFIX/uploads/UPLOAD_ID` now works. `--prefix` used to default to `cargoship`; it now defaults to `""`, as on every other command. | If you relied on the old default, add `--prefix cargoship`, or use the URL. |
| **`estimate` no longer shows an unmeasured network condition** (#1449). Without `--bandwidth`, the "Network Condition" and "Confidence Level" lines are gone, the duration says it assumes 5 MB/s, and JSON's `upload_optimization.network_condition` is `"not measured"` instead of `"poor"`. | Pass `--bandwidth MB/s` for a duration and condition based on your link. Scripts that read `network_condition` should expect `"not measured"`. |
| **`cost benchmark-compare` is net of contract pricing** (#1449). Its storage and PUT costs now apply `cost_control.pricing` discounts and overrides. Before, they were list prices. | Nothing, unless you compared its figures with list prices. |
| **Next steps suggest `verify --deep`** (#1449). upload and migrate now print `cargoship verify URL --deep`, which downloads and re-hashes the data. | Nothing. Plain `verify` still checks only the manifest. |
| **--auto-tier uploads are recorded per storage class** (#1497). The budget ledger records one entry for each class an upload stored in, at that class's rate, instead of one STANDARD record. | Nothing; records written before stay as they were. |
| **The manifest format is 2.3, and a reader refuses a feature it doesn't know** (#1504). A manifest lists in `required_features` the format features a reader must understand: `frames`, `direct` and `encrypted-manifest`. `direct` and `encrypted-manifest` are new names in `format_features` too. A reader refuses a manifest that requires a feature it doesn't know, with "this archive needs a newer cargoship" (exit `1`). Unknown names in `format_features` are still ignored. | Nothing for existing archives: this release knows every feature they use. Readers up to v0.50 check only the major format version and ignore `required_features`, so they still read a 2.3 manifest. The protection starts with this release, and a future feature those readers would misread still needs a major format bump. A script that reads `format_features` should expect the two new names and ignore names it doesn't know. |
| **A manifest in a newer major format version is refused with `this archive needs a newer cargoship:`** (#1582), as the refusal of an unknown format feature is. The rest of the message is unchanged. | Nothing, unless a script matches the start of the old message. |
| **`verify --deep`, `restore` and `restore jobs download` refuse a plaintext manifest not stored under its data's KMS key** (#1560). Such a manifest, written since v0.44.0's release, may have replaced an encrypted one, so they exit `1`. One written before then gets a warning. | Nothing for uploads made by CargoShip v0.44.0 or later, or before its release. For a genuine manifest written since then by an older CargoShip, or edited by hand, pass `--trust-plaintext-manifest`. |
| **`download`, `browse` and the archive shell refuse a plaintext manifest not stored under its data's KMS key** (#1581), as `restore` does since #1560. That covers `download` (and the DVC remote, which runs it), `browse`, and the shell's `get`, `cat` and `head`. `download` and `browse` exit `1` and write nothing from it. | If the manifest is genuine (written after the v0.44.0 release by an older CargoShip, or rewritten by hand), pass `--trust-plaintext-manifest`. The DVC remote can't pass the flag: restore such an upload with `cargoship download --trust-plaintext-manifest` or `cargoship restore --trust-plaintext-manifest` instead. |
| **Plain `verify` warns when `--deep` would refuse the manifest** (#1581). `verify` and `verify --quick` HEAD one data object, and the manifest object too when that data is under a KMS key. The exit code doesn't change. | Nothing. A script that greps verify's output may see the new `⚠️  The manifest is not trusted` line. |
| **A lost response to the final manifest's PUT no longer fails the upload** (#1515). When the create-only PUT gets `412`, `upload` (and `sync`'s deletion record) reads the object back. One that is byte for byte what it sent, from a retried PUT whose first response was lost, counts as success. Before v0.51.0 the run failed with "upload ID … was taken by another upload". The read-back needs `s3:GetObject` on the manifest key. | Nothing for most setups. A write-only fleet writer has no `s3:GetObject`, so it still reports the `412` as taken, and the message now gives the read-back error. Check that upload's manifest before you re-upload. |
| **`upload --resume` refuses a change of encryption** (#1527). It exits `2` when the resume adds a `--kms-key-id` (or `storage.kms_key_id` in the config file) or `--encrypt-manifest` to an upload started without it. It also exits `2` for an explicit `--kms-key-id ""` or `--encrypt-manifest=false` on an upload started with them, and for another key, which exited `1` before. Before v0.51.0 an added key or `--encrypt-manifest` was taken, and the upload's chunks were encrypted differently before and after the resume. | Resume without the encryption flags (the saved ones are used), or pass `--force-restart` to upload again with the new encryption. An upload resumed with an added key before v0.51.0 has chunks stored without it: `aws s3api head-object` on its chunks shows which. Upload it again to encrypt it all. |
| **The local resume state is private** (#1440). `~/.cargoship/state/` is `0700` and each state file `0600`; they were `0755` and `0644`. The next save tightens an existing directory. | Nothing. A state file saved before v0.51.0 stays `0644` until that upload saves again; `chmod 600 ~/.cargoship/state/*.json` tightens them now. |
| **`upload --frame-size` of 8 EiB or more exits `2`** (#1440). Before, it wrapped negative and turned framing off without a word. | Use a frame size below 8 EiB, or `0` to turn framing off. |
| **A resume drops and deletes a stored chunk it replaced** (#1440). When a resume re-uploads a stored chunk because one of its files changed, it leaves the old chunk out of the final manifest and deletes its object. Before v0.51.0 the old chunk stayed listed, unreferenced, and billed. | Nothing. An identity without `s3:DeleteObject` (a write-only fleet writer), or an object-locked bucket, gets a warning that names the object instead. An upload resumed before v0.51.0 may list such a chunk: no file in the manifest has its `s3_key`, and its object can be deleted. |
| **Uploads record a dedup duplicate's own mode** (#1431). With `--enable-dedup`, a file whose content duplicates another's now records its own permission bits, so a 0600 copy of a 0644 file restores 0600. Uploads made before this record none, and their duplicates still restore with the original's mode. | Nothing. To fix an older upload's duplicates, upload again, or set their modes after restoring. |
| **A manifest records the compression the upload achieved** (#1447). `compression_ratio` is the chunks' stored bytes over their files' bytes, and `compression_level` the level most chunks used (`0` when none was compressed). Before v0.51.0 every manifest recorded `3` and `1.0`, so `info`, `list` and `cost upload` showed 100% and level 3. | Nothing. `info` and `list` work out the share for an older upload from its chunk sizes, and show its level as "not recorded". A script that reads `compression_ratio` from the manifest JSON should treat `3` with `1.0` as unknown, and should not assume the ratio is at most `1.0`: incompressible data comes out a little over. |
| **`cost upload` shows the compression the upload achieved** (#1447). Its `--json` `compression_ratio` is the achieved ratio, and the "Stored As" line now ends "(X% of original)" instead of "(X% compression)". For an upload made before v0.51.0 it works the ratio out from the chunk sizes; before, it showed the placeholder 1.0, "100.0%". | A script that parses the "Stored As" line should match "of original". A script that reads `--json` `compression_ratio` needs no change. |
| **A `sync` or ghostship cycle fails when the version it builds on is deleted or rewritten while it runs** (#1506), for example by a concurrent `cargoship delete`, or a `dataset prune` that compacts it. It records no version, and deletes the objects it stored. It used to record a version chained to a manifest that was gone, which didn't restore. | Run the sync again. It builds on the dataset as it is now. |
| **`upload --incremental` fails when the version it builds on changes while it runs** (#1562). It checks that version again just before it writes its manifest. If the version was deleted, or rewritten by `dataset prune`, while the upload ran, the upload fails, deletes what it stored, and records no version, as `sync` does since #1506. | Download the dataset's current manifest, and run the upload again with it as `--prev-manifest`. A role that can't list the destination skips the check, with a warning. |
| **`upload --incremental` numbers the new version after the dataset's newest version** (#1562). If `--prev-manifest` names an older version, the upload still builds on it, and warns. Before v0.51.0 it was numbered after `--prev-manifest`'s version, so it could repeat a number the dataset already had. | Nothing. A dataset that already has two versions with one number keeps them; `dataset versions` lists both. |
| **A ghostship cycle diffs against its manifest cache only when every unreadable manifest is an access denial** (#1455). A cycle whose previous-manifest read fails with an access denial for one manifest and another error for a different one now fails, instead of diffing against the manifest cache. | Nothing, unless the cycle now fails: fix the unreadable manifest the error names, or run `sync --force` once for the source and writer. |
| **A sync on a chain from before dataset versioning keeps the chain's dataset** (#1455). A sync on top of a chain written before v0.31.0 (#521) puts the new version in the chain root's dataset, even when a read fails part way. | Nothing. |
| **A write-only `ghostship` writer refuses a manifest cache entry a newer CargoShip wrote** (#1582). Such an entry has a newer cache schema, a manifest format feature this version doesn't know, or a newer major format version, and the sync fails, naming which. Before v0.51.0 the writer uploaded everything again as a new dataset beside the existing one. This only happens after a downgrade. | Run the CargoShip version that wrote the entry. To start a new dataset on purpose instead, run `cargoship sync --force` once for that source and writer. |
| **A write-only fleet writer reads its own manifests, and sees when `delete` removed the version it builds on** (#1561). The policy `ghostship init` and `ghostship iam-policy --write-only` emit now grants `s3:GetObject` on the writer's own manifests by exact name (`writers/<id>/uploads/*/manifest.json.gz` and the five other manifest names; a direct upload's files are denied, and the only data still readable is a file of a pre-v0.44.0 direct upload named exactly like one), so the agent diffs against the chain in S3 and reads back a manifest whose PUT response was lost. A writer that diffs against its cache (`encrypt_manifest: true`, or a policy from an earlier release) lists the cached version first; when a delete removed it, the cycle uploads a full version in the same dataset, and the heartbeat's new `warning` says so (`fleet status` shows it). A role that can't list its own prefix gets that warning every cycle. `cargoship delete` warns when the writer's heartbeat, checked in within 2h, names the upload as the version a source builds on. | To grant the read to an existing writer, regenerate its policy with `cargoship ghostship iam-policy s3://BUCKET/BASE --writer-id ID --write-only [--kms-key-arn …]` and make it the attached policy; for a writer made with `--mint`, that's a new default version of the managed policy `cargoship-writer-<id>` (path `/cargoship/`). Re-running `init --mint` refuses a writer that exists. Until then the writer works as before, and already sees a deleted HEAD. Stop a writer before deleting the version it builds on. |
| **`cargoship delete` removes an interrupted upload, one with only a partial manifest** (#1534). It used to fail with `NoSuchKey`. It deletes the upload's objects under its own `uploads/<id>/`, and keeps any object another upload names. It refuses an upload whose partial manifest was saved less than 5 minutes ago, since the upload may still be running. | To clean up an interrupted upload you won't resume, run `cargoship delete s3://BUCKET/PREFIX/uploads/<id> --dry-run`, then run it again without `--dry-run`. Wait 5 minutes after stopping the upload. |
| **`cargoship delete` removes an upload that saved no manifest** (#1563), such as an interrupted or crashed sync, or a failed ghostship cycle, by listing `uploads/<id>/`. It refuses while anything there was written, or a multipart upload there received a part, in the last 15 minutes. | To clear the orphans earlier failed syncs left, run `cargoship delete s3://BUCKET/PREFIX/uploads/<id> --dry-run`, then run it again without `--dry-run`. A bare `<id>` is a usage error (exit `2`). If delete refuses, wait 15 minutes after the run stopped. Stale multipart uploads are listed, not aborted. |
| **A failed `cargoship sync` deletes the objects it stored** (#1563). A ghostship cycle doesn't: the fleet writer role has no `s3:DeleteObject`. | Nothing; the next sync uploads the delta again. A role that runs `sync` needs `s3:DeleteObject` on the prefix for this cleanup. Without it, the cleanup is denied and logged, and the objects stay for `delete`. |
| **`create upload`, `migrate` and `ghostship run` apply `storage.default_storage_class`** (#1532). It is now their `--storage-class` default, as it was for `upload` and `sync`. The flag still wins, and for `ghostship run` so do the ghostship config's `s3_config.storage_class` and a watch path's `storage_class`. They used to store in `STANDARD` whatever the file said. A class S3 doesn't have, in the file or in `ghostship run --storage-class`, now stops the command with exit `2`. | If the file sets a class, these commands now store in it (and the budget gate prices in it). To keep `STANDARD` for one of them, pass `--storage-class STANDARD`. |
| **`upload` and `sync` report a bad `storage.default_storage_class` by its key** (#1565). They name the key and the config file, as the other writers do, instead of reporting `invalid --storage-class`. The exit code is still `2`. | Nothing, unless a script matches the old message. |
| **`dashboard --profile` and `--region` need an S3 target** (#1533). They apply only to the target's views (Inventory, Analyze, Fleet). Without a target they did nothing, and now they're refused with exit `2`. The cost views use the credentials and region the budget gates use, as before. | Drop `--profile` and `--region` from a `dashboard` run that has no `s3://` target. |
| **`ghostship validate-config --strict`'s summary counts every warning** (#1533): `--strict: N warning(s) (U unknown key(s), I unimplemented key(s)) and W scope-widening(s)`. The exit code is unchanged. | Update anything that parses the old `--strict:` message. |
| **`--auto-tier` tiers the shard estimate's sample files by their age** (#1539). With the automatic shard count, `--auto-tier` now tiers the up to 20 files the shard estimate samples by their access times from before the estimate read them. Before, on Linux and macOS, those files went to STANDARD whatever their age. | Nothing for new uploads. An earlier `--auto-tier` upload without `--shard-count` may hold in STANDARD up to one file per extension, among the first 20 files of the tree, that belongs in a colder class. Re-upload it if the cost matters. |
| **On Linux, uploads don't update source files' access times** (#1516). CargoShip reads source files with `O_NOATIME`, for files the process owns or when it runs as root. | If something on the host counts reads through access times (tmpwatch, an HSM or ILM policy), CargoShip's reads no longer count. On macOS and Windows, and for files the process doesn't own, reads can still update them, and a later `--auto-tier` upload sees them as accessed. |
| **On Linux, the `--prev-manifest`, DVC and `--enable-dedup` hashes leave access times alone** (#1551). The `--prev-manifest` / DVC MD5 and the `--enable-dedup` hashes no longer update source files' access times, where the process owns the file or has `CAP_FOWNER`. | Nothing. A later `--auto-tier` upload no longer sees hashed files as just accessed. |
| **On Linux, `--dvc-stage` and `--dvc-auto` read `dvc.yaml` and `dvc.lock` without updating their access times** (#1551), as CargoShip's other reads of source files do. Before v0.51.0, `--dvc-stage --auto-tier` could tier both files as just accessed. `--git-metadata` runs `git`, which still updates the access times of what it reads. | Nothing. To keep `--auto-tier` away from git's reads, leave out `--git-metadata`, or upload a tree without `.git`. |
| **A resumed `tier-aware` upload skips the chunks the interrupted run stored** (#1516). It groups each file the interrupted run stored in the class S3 lists it in, instead of uploading those chunks again in a warmer class. | Nothing. |
| **`cost report` and `cost project --period` windows are whole local calendar days** (#1528). On a DST-change day, `today` and `yesterday` now cover the full 23 or 25 hours, and a custom `YYYY-MM-DD_to_YYYY-MM-DD` range uses local dates, not UTC ones. The daily breakdown groups records by local date. | Nothing. A report on a DST-change day, a custom range, or a breakdown of UTC-stamped fleet records may differ from an earlier release's by the hours at the window's edges. |
| **`cost burnrate --days` and the forecasts' history start on a calendar day** (#1565). `cost burnrate --days N`, the forecasts' 90-day history, and their partial-history note start N (or 90) calendar days back, at the same time of day, across a DST change too. Within N days of a DST change they used to start an hour off, so a record from that hour was counted wrongly. | Nothing. |
| **The budget gate's Price List lookups time out after 30 s** (#1528). Each lookup that doesn't answer in time falls back to the built-in table (warning `unreachable`). They used to wait indefinitely. | Nothing. With `cost_control.require_live_pricing`, a Price List that doesn't answer within 30 s now refuses the upload instead of hanging it. |
| **The budget gate bills GLACIER and DEEP_ARCHIVE's per-object overhead as S3 does** (#1528). The gate and the recorded cost bill the 40 KB on every object, 8 KB of it at STANDARD's price, where it was a 40 KB minimum at the class's price. Archive uploads of objects over 40 KB now count a little more, and an archive upload also reads STANDARD's storage price (one more fallback warning line without `pricing:GetProducts`). | Nothing. With `require_live_pricing`, credentials that can read the archive class's price can read STANDARD's. |
| **Upload requests are counted as S3 bills them** (#1528): one PUT per object under 16 MiB, otherwise a create, one part per 64 MiB and a complete. DEEP_ARCHIVE's create and parts are priced at its part rate. It was one PUT per 100 MB. | Nothing; request costs in new estimates and records change slightly. |
| **`cost estimate --objects N` and `cargoship-cost -objects N` price N stored objects** (#1528). Without it they assume one per 100 MiB, and say so. The estimate JSON (`cost estimate --json`, `cargoship-cost -format json`) gains `objects` and `objects_assumed`. | For many small files in a direct upload, or for INTELLIGENT_TIERING, give the count. |
| **Go API: `cost.Manager.RecordOperationCost` takes an object count** (#1528): an `objects int64` after `sizeBytes` (0 = not known). | Callers pass the object count, or 0. |
| **`estimate` prices and times every object `upload` would store** (#1529): the chunks it packs the files into (each a PUT, or a multipart upload of 64 MiB parts), or the files of a tree it stores direct (a PUT each). The upload cost was always one PUT and the duration one archive's, so both are now higher for most trees. | Re-run estimates you kept. Scripts reading `archive_count` get the object count, not 1. |
| **`estimate --format json` gains `cost_estimate.upload_requests` and `cost_estimate.upload_mode`** (#1529), `chunked` or `direct`. The text shows the request count, and `Objects: N` replaces `Archives: 1`. `--show-comparison` uses upload's chunk count, not 100 files per chunk. | Nothing. |
| **`estimate` refuses a tree `upload` would refuse** (#1529). A tree with a name that isn't valid UTF-8 now fails as `upload` does (#1003). A tree of only symbolic links or special files reports nothing to archive, with the reason. | Rename the files, as you would for `upload`. |
| **An `s3://` budget store is read and written with the command's AWS credentials** (#1564): the config file's `aws.profile`, or `AWS_PROFILE`. That applies to `CARGOSHIP_BUDGET_STORE` and `cost_control.budget_store_location`. It used the default credential chain whatever `aws.profile` said. | If `aws.profile` names a profile that can't read and write the store's bucket, give it access, or point the store at a bucket it can use. Nothing changes when `aws.profile` is unset. |
| **Retrieval from INTELLIGENT_TIERING's archive tiers is reported as no fee** (#1535). A restore or browse from those tiers says its $0 retrieval is "no fee, verified 2026-12-04", instead of warning that it was priced from the built-in table. The summary prints its `Retrieval cost` line at $0 with that note, the `--json` dry run adds `retrieval_no_fee`, and a `--max-restore-cost` refusal names the classes counted at $0. | Nothing. Scripts that grep stderr for `⚠️  pricing:` no longer see a line for INTELLIGENT_TIERING retrieval; it's now `ℹ️  pricing:`. |
| **`balance --execute` keeps the source chunks' storage class** (#1531). It used to write the new chunks in STANDARD whatever the upload's class. | Nothing. `--dry-run` now reports the class. |
| **`balance --execute` refuses archived and mixed-class chunks** (#1531), before writing anything. That is an upload whose chunks it reads are in GLACIER, DEEP_ARCHIVE or an INTELLIGENT_TIERING archive tier, or in more than one class (an `--auto-tier` upload). | Restore archived chunks first, then rebalance while the restored copies last. Mixed-class uploads can't be rebalanced yet. |
| **`balance --execute` asks before an early-deletion charge** (#1531). It asks before deleting chunks younger than their class's minimum storage duration (STANDARD_IA and ONEZONE_IA 30 days, GLACIER_IR and GLACIER 90, DEEP_ARCHIVE 180). With no terminal it refuses (exit `2`). | Pass the new `--yes` in scripts that rebalance such uploads. |
| **The `balance --dry-run` summary gives the imbalance the plan leaves** (#1571); it repeated the current ratio. It also gives the real number of shards files move from and to (both were half the shards affected), worded "shard(s)". | If a script parses the summary line, check the new wording. |
| **Go API: `pipeline.RebalanceConfig.StorageClass` is removed** (#1531). The class comes from the source chunks. | Library callers drop the field. `RebalanceConfig.Confirm` is the new hook before anything is written. |
| **Go API: `pipeline.RebalanceConfig.MinShardSize` is removed** (#1571). Nothing read it. | Library callers drop the field. |
| **The fleet image upgrades its Alpine packages at build time** (#1422), so the next published `ghcr.io/scttfrdmn/cargoship` has the fixed busybox, ssl_client, libssl3 and libcrypto3. The images up to 0.50.0 carry 7 HIGH findings in them, since fixed. The Go binary doesn't use libssl, so exposure was limited to the image's shell utilities. | Pull the new image when it's released. |

## v0.50.0

### `analyze` and the dashboard's Analyze view price like `estimate` (#1397)

They priced every AWS cost from the built-in table, and requests and the
INTELLIGENT_TIERING monitoring fee from flat rates of their own: one GET price
($0.0004 per 1,000) and one LIST and PUT price ($0.005) for every class, which no
contract pricing or warning reached. Now every AWS price comes from the AWS Price
List first (with `--profile`'s credentials; `pricing:GetProducts`), the built-in
table second (said on stderr, once per class and reason), and is net of
`cost_control.pricing`.

**The numbers change without contract pricing too:**

- GETs are priced at each class's rate (STANDARD_IA and ONEZONE_IA $0.001,
  GLACIER_IR $0.01 per 1,000);
- the migration's PUTs at each class's PUT rate (DEEP_ARCHIVE $0.05, GLACIER $0.03,
  GLACIER_IR $0.02);
- GLACIER_IR objects as GLACIER_IR ($0.004 per GB-month, 128 KB minimum), not as
  GLACIER;
- the monitoring fee only for objects of 128 KB or more;
- outside us-east-1, storage at the region's live prices.

On a us-east-1 bucket of 6.7 million objects across five classes, the monthly cost
went from $88.71 to $89.45, and the one-time migration cost from $5.69 to $21.32.
On 1 million INTELLIGENT_TIERING objects of 64 KB, the monthly cost went from $3.99
to $1.49 and the claimed saving from 64% to 4%: AWS doesn't charge those objects
the monitoring fee that `analyze` counted. See
[how analyze prices a bucket](/guides/cost/analyze#how-analyze-prices-a-bucket).

**What to do:** re-run `analyze` on buckets you decided about from its numbers,
especially ones of small INTELLIGENT_TIERING objects.

### List, net and savings in `analyze` and the Analyze view (#1397)

With contract pricing configured, or savings to show, `analyze`'s text adds the
list price and the savings beside each net cost, a `Discounts applied` line, and
the CargoShip saving at list prices. Its text always ends the current costs with a
`Prices:` line. `analyze --format json` gains a `*_list_net` object of `list_cost`,
`net_cost` and `savings` beside each cost (for example
`current_costs.total_monthly_cost_list_net` and
`migration_cost.total_cost_list_net`), plus `discounts_applied`, `price_sources`
and `fallback_table_verified_on`; the existing fields hold the net cost. The
dashboard's Analyze view shows the same, and where its prices came from.

**What to do:** a script that reads `analyze`'s text sees the new lines. Read
`*_list_net` for the list figures.

### `sign-config` refuses `include_patterns`, `min_age` and `recursive` (#710)

The agent has never implemented these watch-path keys: it backs up every file
under the path, whatever they say. `validate-config` reported such a config valid
and `sign-config` signed it, so it looked like it filtered. Now:

- `validate-config` prints a `WARNING:` for each key, naming its YAML path, its
  line and the watch path; `--strict` fails on them with exit `1`;
- `sign-config` refuses the config, with exit `1`;
- they count whatever their value, `recursive: true` included;
- `ghostship run` warns about each one, as it warns about `archival_rules`, and
  `ghostship run --strict` refuses the config;
- a config signed earlier that sets them still verifies and runs, with the
  warning. The example configs no longer set them.

**What to do:** remove the three keys from each watch path, bump `version` and
re-sign. Use `exclude_patterns` to leave files out. **If an agent runs with
`--strict`, do this before you upgrade it:** the upgraded agent refuses a config
that sets them, and the saved copy of it too, so it has no config to fall back to.

### `fleet status` shows each writer's `VERSION` and `CONFIG` (#706)

Two new columns after `HOST`: the cargoship release the agent runs, and the fleet
config version it runs (`v7`, or `-` when it has no versioned config), both from
the heartbeat. A writer with no usable heartbeat has `-` in both. The dashboard's
Fleet view gains a `Version` column beside `Cfg`. `--json` is unchanged: it already
had `cargoship_version` and `config_version`. When a prefix below the bucket root
has no writers, `fleet status` now adds a hint to run it on the bucket root, where
agents run with `--config-url` report (#958); with `--json` the hint goes to
stderr and stdout stays `[]`.

**What to do:** a script that parses the `fleet status` table by column position
must add the two columns, or read `--json` instead.

### `ghostship init`'s `compose.yaml` sets `hostname:` and quotes `--writer-id` (#703)

Without `hostname:`, the agent's heartbeat recorded the container id, so
`fleet status` showed it as HOST, and it changed every time the container was
recreated. The compose file now sets `hostname:` to the writer id. Docker takes
only a valid host name, so `_` becomes `-` and a leading or trailing `-` is
dropped. The `--writer-id` argument is now quoted: a writer id that YAML reads as
a number, such as `007`, gave a compose file that `docker compose` refused
(`command.N must be a string`).

**What to do:** for a bundle made by an earlier `init`, add
`hostname: "<writer-id>"` under `ghostship:` in its `compose.yaml` and recreate the
container. Its HOST in `fleet status` then changes from the container id to that
name.

### Smaller changes

| Change | What to do |
|--------|------------|
| **`analyze --provider` says how it is priced** (#1397). For `wasabi`, `b2` and `minio`, `analyze` prices from CargoShip's own flat rates, as before, and now says so on the `Prices:` line and in `provider_rates` in the JSON. Contract pricing never applies to them. `--provider custom` had storage at $0 and AWS's flat request and monitoring rates; CargoShip has no rates for it, so it is now $0 throughout, and says so. | Check the provider's rates against your bill. |
| **A LIST is priced at STANDARD's rate** (#1397), as S3 bills it whatever the class. `estimate --show-comparison`'s `list_request_cost_saved` for the other classes was up to 10 times too high (DEEP_ARCHIVE). A `put_per_1000` override for STANDARD now prices every LIST. | Nothing. |
| **`sync --checksum` exits `2`** (#1402), not `1`, with a `usage error:` prefix: the flag is unimplemented (#678). | Drop the flag. Change detection is size and modification time only; use `--force` for a full re-upload. |

## v0.49.0

### Live pricing no longer charges DEEP_ARCHIVE at the staging rate (#1391)

The budget gate, the `cost` commands and `estimate --real-time-pricing` priced
DEEP_ARCHIVE at $0.021 per GB-month: Amazon S3's Price List has only Deep
Archive's staging charge, 21 times the class's $0.00099. DEEP_ARCHIVE storage and
PUTs are now priced live from the Amazon S3 Glacier Deep Archive service, and data
transfer out to the internet from AWS Data Transfer (its first tier, $0.09 per GB
in us-east-1). GLACIER, which was always priced from the table, is now priced live
(`Amazon Glacier`, $0.0036).

The built-in table now matches the Price Lists recorded on 2026-12-03:

- GLACIER storage $0.0036 (was $0.004), INTELLIGENT_TIERING $0.023 (was $0.0225);
- DEEP_ARCHIVE restore requests $0.10 per 1,000 standard (was $0.025) and $0.025
  bulk (was $0.0025);
- GLACIER bulk restore requests free (were $0.025).

`cost pricing --json` reports GLACIER's and DEEP_ARCHIVE's storage source as
`aws_pricing_api` when the API answers.

**What to do:** an upload to DEEP_ARCHIVE that the budget gate refused may now go
through: check `cargoship budget status PROJECT` against your limits. Spend
already recorded for a DEEP_ARCHIVE upload stays at the old, higher figure; see
[DEEP_ARCHIVE spend recorded before v0.49.0](#deep-archive-spend-recorded-before-v0-49-0).
`estimate --show-comparison`'s DEEP_ARCHIVE restore scenarios cost more.

### Contract pricing: discounts and price overrides (#1391)

Two new config-file keys for negotiated prices, under `cost_control.pricing`:

- `discounts`, a list of `{name, percent, storage_classes, components}`, taken off
  AWS's list prices one after another (8% then 15% is 21.8% off);
- `price_overrides`, fixed rates per storage class, which take no discount on top.

`estimate`, `cost estimate`, `cost pricing`, the spend readers and the budget gate
of `upload`, `sync`, `create upload`, `migrate`, `resume` and `ghostship run` all
price through them. Each cost is the **net** cost, with the list cost and the
savings beside it, and **budgets are enforced on net**. Each new cost record keeps
its list cost (`original_cost`), net cost (`cost`), savings (`discount_applied`)
and the discounts' names (`discounts`); records from earlier releases read as
list = net. A value CargoShip can't use (a percent outside [0, 100), a missing name
or percent, an unknown class or component, a negative rate) stops every command
with exit `2`.

**What to do:** nothing, unless you have negotiated prices: then add them (see
[contract pricing](/guides/cost/estimate#contract-pricing)) on every machine that
shares a budget store. An upload that a cost budget refused at list price may now
go through at net. Records already written keep the prices they were recorded at.

### GDEW egress waiver: `cost_control.pricing.egress_waiver` (#1391)

A new config-file key, `{program: gdew, percent: 100}`, for an account covered by
AWS's Global Data Egress Waiver. `percent` defaults to 100; set it lower if your
payer passes on only part of the credit. Internet egress is then priced at list
(gross), net (gross × (1 − percent/100)) and savings, labelled
`waived under GDEW (applied at the payer account; credit expected next month)`.

AWS applies GDEW at the master payer account, as a credit on the next month's
bill, which may not be allocated back to your account. CargoShip can't check
eligibility (at least 80% of egress over an approved NREN, institutional accounts,
an approved Region, some kinds of egress excluded) or the cap: the setting is your
word. A `program` other than `gdew` or `none`, or a `percent` outside 0 to 100,
stops every command with exit `2`.

**What to do:** if your institution is covered, set it. Expect the credit on the
payer's bill, not your account's, a month later.

### A price from the built-in table says so, with its date (#1391)

The built-in price table is dated: its prices were last checked against the AWS
Price List on 2026-12-03. Every price taken from it instead of the Price List now
prints a warning on stderr, once per run for each storage class:

```
⚠️  pricing: STANDARD storage priced from CargoShip's built-in table (verified 2026-12-03, N days old): …
```

and the reason (live pricing refused, unreachable, a region the Price List has no
S3 prices for, a price it doesn't list, or `--offline-pricing`). That is
`estimate`, `analyze`, `cost estimate`, `cost pricing`, the retrieval estimate of
`restore` and `browse`, and the budget gate of `upload`, `sync`, `create upload`,
`migrate`, `resume` and `ghostship run`. It replaces the single
`pricing API unavailable` log warning (#657). `estimate --format json` and
`cost estimate --json` gain `price_sources` (each price's `aws_pricing_api` or
`fallback_pricing`) and `fallback_table_verified_on`; `cost pricing --json` gains
`fallback_table_verified_on`. CI fails once the table is more than 90 days past
its date.

**What to do:** nothing; stdout and the existing JSON fields are unchanged. A
script that reads stderr sees the new lines. To price only from the table, pass
`estimate --offline-pricing`: its warnings say so instead.

### `cost_control.require_live_pricing` (#1391)

A new config-file key, off by default. When `true` and a cost budget applies, the
budget gate refuses an upload whose cost estimate takes any price from the
built-in table, or whose estimate fails, with exit `1`, instead of enforcing the
budget on it (or letting it through). The INTELLIGENT_TIERING monitoring fee,
which no Price List CargoShip reads gives, doesn't count. A value other than
`true` or `false` stops every command with exit `2`. The
`cost_control keys (not read)` warning no longer names it.

**What to do:** to use it, give the credentials `pricing:GetProducts` and set
`require_live_pricing: true` under `cost_control:`. `--ignore-budget` still skips
the check.

### `restore` and `browse` estimate data transfer out (#1391)

The dry run's summary, and the summary of a finished `restore` or `browse` that
downloaded chunks, add a `Data transfer out` line: downloading the data to a
machine outside AWS, at AWS's internet egress price (live from the AWS Data
Transfer Price List when the credentials allow `pricing:GetProducts`, else the
built-in table, said on stderr), first tier, net of any egress discount and
waiver. It says it assumes the data leaves AWS: on EC2 in the bucket's region it
transfers nothing billable. The lookup waits at most 10 seconds, so a restore from a
network that can't reach the Price List waits that long once.
`restore --dry-run --json` gains `egress_cost_usd`, `egress`,
`retrieval_cost_list_net` and `discounts_applied`; a finished restore's JSON gains
`egress_cost_usd`. Restore costs are not recorded in the budget ledger.

**What to do:** a script that parses the text summary sees the new line. To skip
the Price List lookup, deny `pricing:GetProducts`; the estimate then comes from the
table.

### List, net and savings in every cost output (#1391)

With contract pricing configured, or savings recorded, the text of `estimate`,
`cost estimate`, `cost project`, `cost projects`, `cost report`, `budget status`
and the email and Slack budget alerts adds the list price and the savings beside
each net figure, and `estimate` adds `Monthly List` and `Savings` columns. The
JSON gains, beside each figure, a `*_list_net` object of `list_cost`, `net_cost`
and `savings` (for example `total_monthly_cost_list_net`, `total_cost_list_net`,
`by_region_list_net`, `current_spend_list_net`, `projects_list_net`), and
`discounts_applied`; `cost pricing --json` gains `storage_per_gb_month_net` and
`requests_net`. The existing fields are unchanged, and hold the net figure.
Without contract pricing, list and net are equal and the text is as before.
`cost estimate`'s `Discounts Applied` block, which no CLI run could print, is now
`Contract Pricing`.

**What to do:** a script that reads the text output of these commands sees the
added notes when contract pricing is configured. Read `*_list_net` for the list
figures.

### Smaller changes

| Change | What to do |
|--------|------------|
| **`estimate` prices live by default** (#1391), as the budget gate and the `cost` commands already did. `--real-time-pricing` is deprecated, with a notice on stderr. A new `--offline-pricing` prices from the table without calling the API; without `pricing:GetProducts`, `estimate` still runs, from the table. | Add `--offline-pricing` to a script that runs `estimate` without AWS credentials, or that needs the same numbers every run. Drop `--real-time-pricing`; replace `--real-time-pricing=false` with `--offline-pricing`. |
| **`estimate` prices every region as itself** (#1391). It looked live prices up by location name from a table of 11 regions, and priced any other region as us-east-1 without a word; it now filters on the region code. When the Price List returned no prices, it used to add 10% to the table outside the US and report them as live; it now uses the table as is, and warns. | Re-run estimates for regions outside us-east-1, us-east-2, us-west-1, us-west-2, eu-west-1, eu-west-2, eu-west-3, eu-central-1, ap-northeast-1, ap-southeast-1 and ap-southeast-2. |
| **GLACIER PUTs priced live, and GLACIER bulk retrieval free** (#1391). PUTs come from the Amazon Glacier service's upload rate, $0.03 per 1,000, the S3 GLACIER class's rate too (Amazon S3's own Price List, as recorded, has no GLACIER request product). Bulk retrieval is free in the table (was $0.0025 per GB), as AWS made it, so a GLACIER bulk restore's retrieval estimate is $0. | Nothing. |
| **The retrieval estimate is net of contract pricing** (#1391): a `retrieval_per_gb` override or a `retrieval` discount, with list and savings beside. **`--max-restore-cost` compares the net cost.** | A cap set against the list price now allows that much more retrieval under your discounts. |
| **`cost project` no longer subtracts the savings twice** (#1391). The `Effective Cost` line is gone; `Total Cost` is the net cost, beside a new `List Cost` line. | Nothing. |
| **The old discount keys are gone** (#1391): `cost_control.pricing.global_discount`, `service_discounts`, `custom_pricing`, `reserved_instance_discounts`, `savings_plans_discounts` and `enterprise_discount`, which no release read from the config file. As coded, they subtracted each discount from the original cost instead of compounding them. A file that sets one is warned about on each run, with what replaces it. (Reserved Instances and Savings Plans don't apply to S3.) The internal `cargoship-cost` tool now refuses them. | Move a discount into `cost_control.pricing.discounts`, and a `custom_pricing` rate into `price_overrides`. |

## v0.48.0

| Change | What to do |
|--------|------------|
| **`--quiet` drops the `✅ Manifest uploaded: …` line** (#1300) on `upload`, `sync`, `create upload` and `migrate`, and the `✅ Encrypted manifest uploaded: …` line under `--encrypt-manifest`. v0.47.0 kept it because dvc-cargoship before v0.47.0 read the upload ID from it; the plugin now reads `upload --json`. A successful `--quiet` run now prints nothing on stdout. Without `--quiet` the line still prints, and `--json` output is unchanged. | A script that reads the upload ID from that line under `--quiet` must change. On `upload` and `sync`, use `--json` instead: `upload_id` and `manifest_key` in the result object. On `create upload`, use `--progress-format json`, one line per directory with its `upload_id`. `migrate` has no JSON output: drop `--quiet` to keep its summary, which names the new upload. Or find an upload later with `aws s3 ls s3://BUCKET/PREFIX/uploads/`. Upgrade a dvc-cargoship older than v0.47.0: it runs `upload --quiet` and reads the upload ID from that line. |
| **`upload --quiet` writes no INFO log line** (#1382). Every upload logged `INFO … created basic S3 transporter bucket=… chunk_size=… concurrency=…` on stderr, `--quiet` included. That line, and the matching ones for `--transporter staging`, `adaptive` and `optimized`, log at debug level now, so a normal upload no longer prints it either. The `🚀 Advanced Transporter: …` line on stdout, which `--quiet` drops, is unchanged. | Nothing, unless something reads that log line: run with `--verbose` to see it. |
| **The `linear` forecast's confidence intervals are wider, and `cost exhaustion` is less sure** (#1382). The interval is now the textbook least-squares prediction interval. The old one measured the horizon from the last day of history rather than from its middle, so it came out too narrow, the more so the further out: on 30 days of history, 23% narrower 30 days out and 42% narrower 90 days out. The exhaustion probability takes its spread from that interval, so it now sits closer to 50% around the exhaustion date. Both are still approximate, and forecasting is still experimental: see [Cost management](/guides/cost/management#forecast-future-spend). The exhaustion date is now that many calendar days from today: across a daylight-saving change it could come out a day late or a day early. | Nothing, unless you compare forecasts or exhaustion probabilities with ones from an earlier release. |
| **A failed upload says when its cleanup left objects behind** (#1359). When S3 refused some of the cleanup's deletes (`DeleteObjects` answers 200 and lists them), cleanup counted them as deleted and printed `✅ Cleanup complete: N objects deleted`. It now counts only real deletions and prints `⚠️  Could not delete s3://…: CODE: message` for each refused object. The upload's error (`upload`, `create upload`, `migrate`) ends with `cleanup incomplete: deleted X of N objects; K left: …`, under `--json` too. The exit code is still 1. Separately, resuming an upload whose state was saved by v0.46.0 or earlier, and which has nothing recorded as stored, now lists the upload's keys once to find how its files are stored. It then keeps that mode, so the object a first PUT stored before the interrupt isn't orphaned. | To remove what a failed upload left, see [Recovery](/reference/recovery#cleanup-incomplete-a-failed-upload-left-objects-behind). That resume needs `s3:ListBucket` on the prefix. Without it, the resume warns and chooses the mode as before. |
| **`upload`, `create upload` and `sync` follow a source that is a symbolic link to a directory** (#1359), as `find -H` does. v0.47.0 refused it with "nothing to upload" (#1336). Only the source path is followed; links inside the tree are still skipped. The manifest's `source_path` is the directory the link points to, and a new optional `source_link` field records the link. A `sync` matches earlier versions on the directory, so a dataset belongs to the directory, not to the link: when a `latest` link moves from `run-42` to `run-43`, the next sync warns, names both, and starts (or continues) run-43's dataset rather than adding run-43's files to run-42's. A source link that doesn't resolve, or points at a file, still fails with exit `1`, now naming its target. A `ghostship` watch path that is a link is followed only with the new `follow_root_symlink` key (next row). | Nothing, unless a script relied on the refusal. A manifest with `source_link` reads in older releases, which ignore the field. If a link's target sits under a path with another link in it (macOS's `/tmp` → `/private/tmp`), the sync resolves it fully, so a directory synced earlier as `/tmp/run-42` isn't continued through a link to it: sync it by the same path as before, or start its dataset afresh. |
| **A `ghostship` watch path that is a symbolic link can be followed, pinned** (#1359). A new per-path config key, `follow_root_symlink: true`, lets the agent back up a `path` that is a link to a directory. Its versions record the directory as `source_path` and the watch path as `source_link`, as `sync`'s do. The first cycle pins the directory it resolves to, saved in the writer's baseline in pull mode, and every later cycle is refused once the link points anywhere else; the error names both directories. Without the key a symlinked watch path still fails each cycle, as in v0.47.0, but the error now names the directory it points to and the key to set, instead of "nothing to upload". Turning the key on for a path already watched is a scope widening. `ghostship run SOURCE_DIR S3_URL` still refuses a `SOURCE_DIR` that is a link. | Upgrade the agents before signing a config with the key: an older agent reports it as an unknown key and ignores it, and `sign-config` from an older release refuses it. Publish the version that turns it on with `allow_scope_expansion: true`. To let a writer follow a link that moved, publish a config version with `allow_scope_expansion: true`: it pins the link afresh. |

## v0.47.0

The docs overhaul: checking every page against the CLI found flags, config keys
and budget stores that were accepted and then ignored, output that scripts
couldn't parse, and two data-loss bugs. Many fixes change what a script sees.

::: warning Upgrade notes
- **Upgrade every machine that shares a budget store at the same time** (#1275).
  Once a store holds more than 10,000 spend records, the oldest are folded into a
  carried-forward total per project. A cargoship older than v0.47.0 drops those
  totals when it saves the store, and trims old records without carrying them,
  so the project's recorded spend and volume go down and its budget stops less
  than it should. That covers every machine and fleet agent using one S3 store
  (`CARGOSHIP_BUDGET_STORE=s3://…` or `budget --store`), and any older binary
  still run against a local store. See [Where budgets are stored](/guides/cost/budgets#where-budgets-are-stored).
- **Scripts that read stdout change.** The error line, log lines and flag
  deprecation notices move to stderr (#894, #1341), and `upload`, `sync` and
  `list` gain `--json` (#1279, #1300). Many command-line mistakes now exit `2`,
  not `1` (#1309, #1331, #1348). See [Output and scripts](#output-and-scripts).
- **A config file that can't be parsed stops every command** (#1349), with exit
  `2` naming the file and the parse error. It used to be ignored with a warning,
  dropping every key in it, `security.require_encryption` included. Run
  `cargoship config --validate` on each machine, fleet agents too, before you
  upgrade. A missing file still means defaults.
- **`--quiet` no longer gets past the `--auto-tier` prompt** (#1242). Add `--yes`.
- **The dvc-cargoship plugin needs this release** (#1279): it reads the new
  upload's ID from `cargoship upload --json`.
- **Direct uploads made before v0.47.0 restore every file as `0644`** (#1241).
  See [Check your existing data once](#check-your-existing-data-once).
- **Fleet operators: `ghostship sign-config` refuses a config with a key nothing
  reads** (#1306): fix the keys `ghostship validate-config` names, then re-sign.
  An agent refuses a different config at the `version` it already runs (#1337),
  so bump `version` on every change. `fleet lock-status` exits `1` on a
  `CRITICAL` finding (#1308). See [Fleet, DVC and other commands](#fleet-dvc-and-other-commands).
- **`budget set` changes only the limits you pass** (#1307); it used to reset the
  rest. **`budget --store` and `cost_control.budget_store_location` are now
  honoured by the budget gates** (#1330), so a budget kept in a store the gates
  didn't read is enforced, and an upload that used to go through can be refused.
  See [Budgets and cost](#budgets-and-cost).
- **Two data-loss bugs: check your uploads.** A direct upload of a tree with a
  directory whose name starts with `..`, such as a Kubernetes ConfigMap or Secret
  mount's `..data/`, could store two files on one object (#1335). This is in every
  earlier release with direct mode: run `cargoship verify --deep` on those uploads (see
  [Check your existing data once](#check-your-existing-data-once)). And `sync` or
  `ghostship run` of a source that is a symbolic link to a directory backed up
  nothing, reporting "No changes detected" (#1336): point it at the directory
  itself and sync again.
:::

### Uploads and sync

| Change | What to do |
|--------|------------|
| **A source with nothing to upload fails** (#1239). An `upload` or `sync` of a directory that holds only symbolic links, or only FIFOs, sockets and devices, exits `1` with "nothing to upload" and writes no manifest. Before, `upload` stored a 0-file upload and `sync` reported no changes. A `ghostship run` cycle over such a watch path fails too. Each skipped link or special file is named on stderr. | Point CargoShip at the directory that holds the files themselves: it stores regular files only and doesn't follow symbolic links. |
| **Direct uploads record and restore file modes** (#1241). New direct-mode uploads write each file's `mode` to the manifest, and a restore gives the file those permission bits instead of `0644` (never setuid, setgid or sticky). A direct upload made before v0.47.0 still restores as `0644`. | Check older direct uploads [once](#check-your-existing-data-once). |
| **`--direct-upload=false` and `--direct-upload-threshold-mb 0` turn direct mode off** (#1243). `=false` packs every file into chunks, even for a small tree, and a threshold of `0` turns the automatic choice off. Before, both behaved as if unset (`0` meant the 500 MB default). A negative threshold, or `--direct-upload=false` with `--force-direct-upload`, exits `2`. | Scripts that passed either now get the chunked uploads they asked for. |
| **The direct-mode choice counts dotfiles** (#1283), as the upload stores them, so "Files: N" in the workload analysis matches. A tree that crosses a direct-mode threshold (such as 1,000 files) once its dotfiles are counted is now packed into chunks. A dataset whose next version flips mode becomes a mixed chain: every version still restores, but `dataset prune` refuses it. A source holding a FIFO no longer hangs the shard calculation. | On `upload`, pin the mode with `--direct-upload` or `--direct-upload=false`. `sync` has no such flag. |
| **Ctrl-C or `SIGTERM` saves the upload's resume state** (#1244). `upload` keeps the chunks stored so far, saves its state, and exits `130` (SIGINT) or `143` (SIGTERM) with a message naming `--resume`. Before, it stopped with nothing saved. The state is first saved right after the first chunk is stored, not after 30 seconds. A failed new upload no longer leaves a state file behind, and a completed resume removes its own. An `upload` started with SIGINT ignored, such as a background job of a non-interactive shell, now stops on SIGINT too. `sync` has no resume and is unchanged. | Treat `130` and `143` as "interrupted", and continue with the same command plus `--resume`. See [exit codes](/reference/exit-codes). |
| **A resumed upload keeps its transfer mode** (#1282). It continues direct or chunked, as it started. `upload --resume` with a mode flag that contradicts the saved upload exits `2`; it used to switch modes half way, leaving the objects already stored referenced by nothing, billed and never restored. A state saved by an earlier release records no mode, so its resume keeps the mode of the objects already stored (#1338), whatever mode flag it is given. | Drop mode flags from resume commands, or make them match. |
| **`--auto-tier` needs `--yes` when there is no terminal** (#1242). `--auto-tier` can store GLACIER and DEEP_ARCHIVE objects, so it asks first. `--quiet` no longer skips that prompt, and piping an answer (`echo y \| cargoship upload --auto-tier …`) no longer works, since stdin isn't a terminal. Without `--yes`, a non-interactive run exits `2` (it used to exit `1`) and uploads nothing. | Add `--yes`, or keep data out of the archive classes with `--tier-max STANDARD_IA`. |
| **`--compression-level` defaults to `0`, content-aware** (#1254), on `upload`, `sync` and `migrate`. Leaving the flag unset was already content-aware; the help said `3`. An explicit `0` is now accepted, and an out-of-range value exits `2`, not `1`. `1`–`22` still pins every chunk to one level. | Nothing. |
| **`magika.batch_size` and `magika.use_mime_type` take effect** (#1322). Magika runs on at most `batch_size` files at a time (100 by default), each run with its own `timeout`; it used to run once per scanner batch of up to 1,000 files. The MIME type (`magika_mime`) is recorded only with `use_mime_type: true`; it used to be recorded whenever Magika reported one, and the default is `false`. | Set `use_mime_type: true` if you read `magika_mime` from manifests. Raise `batch_size` or `timeout` if Magika runs time out. |
| **`--quiet` drops the pipeline's informational lines** (#1254) on `upload`, `sync`, `create upload` and `migrate`, such as the direct-mode and dedup lines. Warnings and the `✅ Manifest uploaded: …` line, which names the upload, still print. | Read the upload ID from `--json` instead of that line. |
| **A direct upload keys each file by its own path, even under a directory whose name starts with `..`** (#1335), such as the `..data/` of a Kubernetes ConfigMap or Secret mount. Those files used to be stored under their file name alone, so one could overwrite another file of that name while the upload reported success. A direct upload in which two files would still share a key now fails before the second is sent. `migrate` now extracts a mount's `x.txt -> ..data/x.txt` links, which it refused. | Check earlier direct uploads of such trees [once](#check-your-existing-data-once). |
| **`sync` refuses a source that is a symbolic link to a directory** (#1336), as `upload` does: it exits `1` with "nothing to upload" and names the link on stderr. It used to exit `0` with "No changes detected" and store nothing, on every run, and a `ghostship run` cycle on such a watch path kept a healthy heartbeat. A `sync` source that is a regular file now fails with "not a directory". | Point `sync` and fleet watch paths at the directory itself, and sync again: a dataset synced from a link holds nothing. |
| **A failed direct upload deletes what it stored** (#1338): its file objects and partial manifest, as a failed chunked upload already did. They used to stay in S3, billed, with no manifest for `delete` to find. An interrupted upload still keeps everything for `--resume`. | Remove leftovers of earlier failures [once](#check-your-existing-data-once). |
| **A resumed direct upload sends only the files it hadn't stored** (#1318). A direct upload now saves `manifest.partial.json.gz` after its first file, periodically and on an interrupt; it used to save none, so a resume sent every file again. | Nothing. |

### Restore, download and other readers

| Change | What to do |
|--------|------------|
| **`restore`, `download`, `browse`, `shell` and the `dvc` commands read their URL as `info` does** (#1238). The bucket-root URL `upload` prints, `s3://BUCKET/uploads/ID`, now works; it used to 404. A URL without `uploads/ID`, such as `s3://BUCKET/PREFIX` or the bare `s3://BUCKET/ID`, is a usage error (exit `2`); it was read as an upload ID. A malformed URL now exits `2`, not `1`. | Use the URL `upload` prints. With `--dataset-id`, `S3_URL` is still the bucket and prefix. A restore job saved before v0.43.0 with a bare `s3://BUCKET/ID` URL can't be downloaded; run the restore again with the upload's URL. |
| **`download --files` matches as `restore --file` does** (#1250): the recorded path, a unique path suffix, or a unique file name. A path that matches more than one file is refused (exit `1`) before anything downloads; it used to be skipped with "not found". | Give a longer path where a name is ambiguous. |
| **`restore` needs exactly one mode** (#1254): `--all`, `--file` (repeatable), `--hash`, `--git-commit` or `--dvc-stage`. Two modes, or none, are refused before anything is read. Before, all but the first were ignored, or the run failed after downloading the manifest. The refusal exits `2` (#1309). | Pass one mode per restore. |
| **With `XDG_DATA_HOME` set, restore jobs live in `$XDG_DATA_HOME/cargoship/restore-jobs`** (#1245), as documented; they were saved in `$XDG_DATA_HOME/restore-jobs`. The first `restore` or `restore jobs` command moves the jobs saved there. | Nothing. |
| **An upload URL is split at its last `/uploads/`** (#1340), so an upload under a prefix with an `uploads` segment of its own (`s3://BUCKET/team/uploads/uploads/ID`) works in every command that reads one upload. Restore and `verify --deep` used to fail on it, and `delete` called it relocated. A URL plus a `--bucket`, `--prefix` or `--upload-id` that disagrees with it exits `2`; the flag used to win, so `delete s3://b/p/uploads/A --upload-id B` deleted `B`. A path that continues past the ID is an error. `balance` accepts the bucket-root URL `s3://BUCKET/uploads/ID`. | Drop flags that repeat the URL, or make them match it. |
| **Direct uploads are reported as one object per file** (#1310), not as chunks and shards. `verify` no longer warns about missing chunk checksums or empty shards, and reports per-file checksum coverage. `info`, `list`, the upload summary, restore, browse and download count files and objects. For every upload, `delete` counts and deletes only the objects that exist, "Space freed" is the size of what it deleted, and it needs its listing to succeed. `list --json` gains `direct` and `stored_bytes`, and `estimate --show-comparison` an `Upload Mode` line (`upload_mode` and `packed_upload_cost` with `--format json`). | Update scripts that read chunk or shard counts for a direct upload. |
| **Plain `verify` no longer warns about a healthy chunked upload** (#1329). Every framed upload got "No chunk checksums present (integrity verification unavailable)", and each empty shard "Shard N has no chunks". A manifest that truly records no checksums still gets the warning. The summary gains a `Checksums:` line. | Don't read the old warnings as a sign of damage. |
| **`verify --deep` reports a framed chunk with no frame checksums as `STRUCTURE ONLY`** (#1334), not OK: only its frame layout could be checked. PASS, FAIL and the exit code are unchanged. | Nothing. |

### Output and scripts

| Change | What to do |
|--------|------------|
| **The error line and log lines go to stderr** (#894), not stdout, so `2>/dev/null` hides them and they no longer land in `--json` output or shell completions. With `--json`, `restore`, `balance --format json` and `analyze --format json` print their progress on stderr too, and `restore --json --dry-run` prints JSON. Flag deprecation notices go to stderr too (#1341), so `--json` stdout holds only the JSON object. A command's own progress and most of its `⚠️` notices still print to stdout without `--json`. | Read the error from stderr. See [exit codes](/reference/exit-codes#notes). |
| **`upload --json` and `sync --json`** (#1279) print one JSON result object on stdout when the run ends: the upload ID, bucket, prefix, manifest key, file, byte and chunk counts, whether it was direct, the storage class and the skipped entries; `sync` adds the dataset ID and version. Everything else goes to stderr. A failure prints `{"error", "exit_code"}`, with the same exit code as without `--json`. | Read the upload ID from `--json` rather than parsing the `Manifest uploaded` line. See the [upload reference](/reference/commands/upload). |
| **`CARGOSHIP_COMPRESSION_HISTORY` is gone** (#1256), and an environment variable named after a config key (such as `CARGOSHIP_AWS.REGION`, or `MAGIKA`) no longer overrides the config file. No command used the history file. | Remove these variables. Set the key in the config file, or use `--region` / `AWS_REGION`. |
| **`dataset list` FILES and SIZE are the whole dataset** (#1254), in text and `--json`. They used to be the newest version's changes only. | Update scripts that read them. |
| **More command-line mistakes exit `2`, not `1`** (#1309, #1331, #1348), each with a `usage error:` prefix. Among them: `budget set` or `budget status` with no project and no `--global`, or with both; `upload --encrypt-manifest` without `--kms-key-id`; a malformed S3 URL, including one that names no bucket (`s3://`, `s3:///p`), which used to reach S3 with an empty bucket name; `cost report --format compliance` without `--budget`; `lifecycle` without `--bucket`; `dataset`'s missing `--dataset-id` or `--from`, or a `--keep-last` below 1; an invalid `--writer-id` (`upload`, `sync`, `ghostship run`, `ghostship scuttle`), `--frame-size` or `--shard-strategy`; `upload`'s `--tier-max`, `--tier-strategy` and `--tag` mistakes and `--auto-tier` with `--storage-class`, now caught before any AWS call; `ghostship run --config-url` with `--config`, with positional arguments, without `--public-key` or without a writer id, and `--config` with an invalid config; `ghostship scuttle --purge-data` without `--yes` or without the fleet base; and the `cost` subcommands' flag mistakes (`--size`, `--storage-class`, `--model`, `--days`, `--budget`, `summary`'s flags). `cost estimate` and `cost benchmark-compare` now accept `GLACIER_IR`. `cost report` now refuses a `--format` other than `compliance` and an `--agency` other than `NSF` or `NIH` (exit `2`): `--agency DOE` used to produce an NSF report, and `--format csv` the standard report. | Treat these as fatal in retry loops ([exit codes](/reference/exit-codes)). |
| **`cost report` with no `--period` reports the current month** (#1297), as its help says; it used to fail with `unsupported period: all`. `cost project` still defaults to `all`. | Nothing. |
| **`list` gains `--json`** (#1300): one object with the upload's totals and a `files` array. Under `--encrypt-manifest`, `upload`'s summary now names the encrypted manifest it wrote, not `manifest.json.gz`. | Use `list --json` rather than parsing the table. |
| **`cost pricing` names its real source** (#1300). `source` is where the prices actually came from: `aws_pricing_api`, `fallback_pricing` (the built-in table), `custom_pricing`, or `mixed`. GLACIER always comes from the table, so a healthy live run reports `mixed`. It used to say `aws_pricing_api` even after every lookup fell back to the table. `--json` gains `price_sources`, and table rows are labelled when the source is mixed. | Don't read `aws_pricing_api` from an earlier release as proof of live prices. |
| **`cargoship help` and shell completion list every command** (#1298), in every context. The `local` context used to hide `upload`, `sync`, `restore`, `info` and most other commands from both. `man` and `mddocs` no longer appear. | Nothing. |
| **`--context` applies to one command** (#1315), as documented. It used to switch the stored context for every later command too, and `cargoship shell` left it at `repl`. `context`, `context list` and `context show` mark an override, `context show` adds a `Stored:` line, and `cargoship --context NAME context …` with an unknown `NAME` exits `2`. `CARGOSHIP_REPL_MODE` was never read, and is no longer documented. | Use `cargoship context switch` to change the stored context. |
| **`benchmark` shows real throughput** (#1246). `SPEED (MB/s)` and `Fastest` were wrong; `EFFICIENCY SCORE` is now 10 × ratio + MB/s, so `Best Overall` can name a different entry. Progress goes to stderr, so `--format json` stdout is valid JSON. | Re-run benchmarks you compared. |

### Budgets and cost

| Change | What to do |
|--------|------------|
| **`budget status` reports the cumulative totals it enforces** (#1247), over the project's whole history, with no monthly period. The burn rate and the 30-day projection come from that history, so a project with older spend no longer reads `WILL EXCEED` because of it. `budget_projection` and `volume_projection` alerts fire when the projection passes the limit. | Nothing; enforcement was already cumulative. |
| **Totals never drop at the 10,000-record cap** (#1275). The oldest records are carried forward as totals, so spend, volume, `budget status`, `cost projects` and compliance reports keep them. `cost project` breakdowns show a `(carried forward)` line, and the `--json` of forecasts, burn rates, `cost report` and DVC stage summaries gains `partial_history` (#1291). | Upgrade every machine that shares the store together ([upgrade notes](#v0-47-0)). |
| **`create upload` and `migrate` are budget-gated** (#1249). They refuse to write past the global ceiling or the `--project`'s budget or quota, and refuse when the budget store exists but can't be loaded. `migrate` checks after it has downloaded and extracted the source, so a refused migration has read the archive but writes nothing. With `--project`, or whenever a store exists, both record what they stored. | Pass `--ignore-budget` where a migration must go ahead. |
| **An upload without `--project` counts toward the global budget** when a budget store exists (#1211), and `budget status --global` shows the volume ceiling. | Check `cargoship budget status --global`. |
| **Cost estimates and the budget gate count more of the bill, so they go up** (#1276, #1291): S3's minimum billable object size for small objects (128 KB in STANDARD_IA, ONEZONE_IA and GLACIER_IR; 40 KB in GLACIER and DEEP_ARCHIVE), the Intelligent-Tiering monitoring fee, and per-class GET and LIST prices. With live pricing (the AWS Pricing API, which the budget gate and `cost` commands use when they can reach it, and `estimate --real-time-pricing`), request prices are read per request rather than per 1,000 (#1252), DEEP_ARCHIVE PUTs are priced at the Deep Archive rate (#1253), Glacier Instant Retrieval at its own tier (#1208), and each class gets its own storage price (#1289). | A budget can be reached sooner, a DEEP_ARCHIVE one most of all. Re-run estimates you rely on, and check `cargoship budget status PROJECT` against your limits. |
| **A direct-mode run is priced by the objects it stores** (#1294). The budget gate and the recorded cost used to model one object per 100 MB. They now count one object per file in direct mode (and the real chunk count otherwise), each paying its class's minimum size and at least one PUT, which is what S3 bills. So many small files cost more against a budget than before, and the gate can refuse an upload, sync or fleet cycle it used to allow. With a budget store, the gate walks the source tree once more to count the files. | Check the budgets that many-small-file uploads and syncs run against. |
| **The budget gates enforce from the configured store** (#1330). `upload`, `create upload`, `migrate`, `sync`, `resume` and `ghostship run` read `CARGOSHIP_BUDGET_STORE`, else the config file's `cost_control.budget_store_location` (which used to be ignored), else the default store. A budget set with `budget set --store X` was never enforced unless the environment variable named `X`. Now `budget --store X` says on stderr when the gates read another store. A relative path in `budget_store_location` is a usage error. | Set `budget_store_location` or `CARGOSHIP_BUDGET_STORE` to the store you set budgets in. |
| **`budget --store PATH` uses that file** (#1317). A local path used to be ignored: `budget --store ./team.json set …` wrote to the default store (or `CARGOSHIP_BUDGET_STORE`'s file), and `team.json` was never created. A `gs://`, `S3://` or `file://` store, or `s3://` with no bucket, exits `2`; it used to write a local file named after the URL. With `CARGOSHIP_BUDGET_STORE=s3://…`, the offline copy goes to the default local file, not to `./s3:/…`. | Budgets set earlier with a local `--store` are in the default store. Set them again in the file you meant, and set `budget_store_location` or `CARGOSHIP_BUDGET_STORE` to it so the gates read it. |
| **`budget set` changes only the limits you pass** (#1307), on a project or `--global`. It used to reset every limit you left out to its default, so raising the cost budget removed the volume quota and put the alert threshold back to 0.8, and it dropped the budget's description. On an existing budget, `budget set PROJECT` with no flags now prints its limits and changes nothing; it used to reset the budget to unlimited. Two `budget set` runs that overlap on one budget both apply (#1339); the later save used to revert the earlier one. A new budget is created as before. | To remove a limit, set it to `0` (unlimited). Check budgets you raised with an earlier release: `cargoship budget status PROJECT`. |
| **The `cost` reports, `dashboard` and `fleet monitor` read the same store** (#1347). `cost projects`, `cost project`, `cost report`, `cost forecast`, `cost burnrate`, `cost exhaustion`, `cost summary`, the dashboard's cost views and `fleet monitor` used to read only the local default file. With an `s3://` store or `budget_store_location`, they reported from a different store than the one budgets are enforced from. With an S3 store they now need S3 access. | Nothing, unless a machine reads cost reports without access to the shared S3 store. |
| **CloudWatch gets the projection alerts** (#1248). With CloudWatch alerts on, `budget_projection` and `volume_projection` alerts publish `BudgetProjectedPercent` and `VolumeProjectedPercent`; they used to fail. A webhook's projection alert gains `projected_spend` or `projected_volume_gb`. | Add CloudWatch alarms on the new metrics if you want them. |

### Fleet, DVC and other commands

| Change | What to do |
|--------|------------|
| **Fleet heartbeats are stored SSE-KMS under the fleet key** (#1212). Reading them (`fleet status`, `fleet monitor`, the dashboard's Fleet view) needs `kms:Decrypt` on the key. A heartbeat that exists but can't be read is reported, not skipped: `fleet status` lists the readable writers, then exits `1`, and `fleet monitor` fails the pass. | For a fleet with a KMS key, grant every control-side identity that reads the fleet `kms:Decrypt` on the fleet key. The writers' own policies need no change. |
| **`balance --execute` refuses an upload copied to another bucket** (#1209); it used to overwrite the original's manifest. | Rebalance the original, in its own bucket. |
| **Fleet-config keys that nothing reads are reported, and `sign-config` refuses them** (#1306). A misspelled or stale key, such as `exclude_pattern` for `exclude_patterns`, used to be dropped silently, so the files it meant to exclude were backed up. `ghostship validate-config` prints a `WARNING:` naming each such key by its YAML path and line, with a "did you mean" hint for a likely misspelling; with `--strict` it fails (exit `1`). `sign-config` refuses a config with any unknown key (exit `1`, no `.sig` written). `ghostship run` warns about each one; its new `--strict` flag refuses the config instead, and a refused pulled config falls back to the last-good one. A config signed before v0.47.0 that has unknown keys still verifies and runs, with a warning. | Run `ghostship validate-config` on each config, and fix or remove the keys it names before you re-sign. Configs based on the legacy examples carry keys nothing reads, such as `s3_config.region`, `s3_config.timeout`, `optimization_config.chunk_size_mb` and `optimization_config.network_optimization`. |
| **`fleet lock-status` exits `1` on any `CRITICAL` finding** (#1308), such as a fleet bucket without versioning or Object Lock; it used to exit `0`. It still prints the report first (on stdout with `--json`). The new `--fail-on critical\|unknown\|warn` (default `critical`) sets the lowest severity that fails: `unknown` also fails on a check that couldn't complete, such as one denied access, and `warn` on anything that isn't `OK`. | Scripts that ran it only for the report must accept exit `1`, or read the `--json` report. See [exit codes](/reference/exit-codes#notes). |
| **An agent refuses a different config at the version it already runs** (#1337), an unversioned (`version: 0`) config edited in place included. It keeps running its last-good config and reports `config_error`. A saved config that can no longer run, because of a new validation rule, `--strict` or a rotated signing key, still guards: a pulled rollback, unbound signature or widening is refused, and with nothing runnable the agent exits non-zero. A damaged or unreadable saved-config file makes the agent refuse the pulled config and name the file; it used to be ignored. Re-signing the same bytes still works. | Bump `version` whenever you change a config. After rotating the signing key, re-sign each config at the writer's current `version` or above. To recover from a damaged saved config, remove the file once you trust the control prefix. |
| **`ghostship validate-config --baseline` exits `1` for what an agent would refuse** (#1354): a rollback, a different config at the baseline's `version` (two different unversioned configs included), or an unbound signature after a bound one. It used to report only scope widening. `sign-config` warns about an unversioned config. | Run `validate-config NEW.yaml --baseline DEPLOYED.yaml` before deploying, and give every config a `version`. |
| **The dvc-cargoship plugin drives the real CLI** (#1240). Listing a remote works, pulls work, small files are staged as hard links or copies rather than symbolic links, and a push that records fewer files than it staged fails. A large file is stored at its cache key (`files/md5/ab/cdef…`). The plugin needs CargoShip v0.47.0 or later (#1279). | Upgrade CargoShip and the plugin together. Push again anything pushed with an earlier plugin: it couldn't be read back through it. |
| **Generated `.dvc` files record `hash: md5`** (#1189), so DVC 3 no longer reports CRLF text files as modified. | Regenerate sidecars made earlier with `dvc export --force`. |
| **`dvc export --cache-dir` and `upload --dvc-cache-dir` are deprecated** (#1188). They never had an effect; they now print a notice and are gone from `--help`. | Remove them from scripts. |
| **`dvc status` prints each file's local path** (#1254); `--json` adds `local_path` beside the recorded `path`. | Nothing. |

## v0.46.0

::: details What changed in v0.46.0
Documented features that silently did nothing now work, which means settings you
wrote down long ago can start to take effect.

| Change | What to do |
|--------|------------|
| **Region** (#986). Commands no longer default to us-west-2 (some) or us-east-1 (others). The region is `--region`, else `AWS_REGION` / `AWS_DEFAULT_REGION` / the profile, else the config file's `aws.region`, else the bucket's own region. A wrong region is corrected with a note. | Nothing, usually. If `AWS_REGION` is set in your environment, it now applies to every command. |
| **The config file is read** (#989): `aws.region`, `aws.profile`, `storage.default_storage_class`, `storage.kms_key_id` and `security.require_encryption`. Each run lists the keys it doesn't read. | Run `cargoship config --validate`. A `storage.kms_key_id` now encrypts uploads, a `default_storage_class` now sets the class, and `require_encryption: true` now refuses unencrypted uploads and syncs. |
| **`sync` and fleet agents can use KMS** (#990): `--kms-key-id`, `--encrypt-manifest`, and `kms_key_id` / `encrypt_manifest` in a fleet config. Dropping encryption from an encrypted dataset needs `--force`. | Fleet writers provisioned earlier: **regenerate their IAM policy** (`ghostship iam-policy … --write-only --kms-key-arn …`) before adding a key; the old one lacks `kms:Decrypt` through S3. |
| **Signed fleet configs are bound to the writer and control prefix** (#1027). `ghostship sign-config` needs `--config-url`. Agents keep their last-good config across restarts and refuse a rolled-back `version`. | **Upgrade every agent before re-signing** its config: an older agent can't verify a bound signature. Old-format signatures are accepted, with a warning, until a writer adopts a bound one. |
| **Writer IDs are allow-listed** (#1028): `A-Z a-z 0-9 . _ -`; `.`, `*` and `?` are refused. | Rename any writer whose ID used other characters. |
| **Budgets cover `sync`, `resume` and every fleet cycle** (#991). `sync` gains `--project` and `--ignore-budget`. | A budget can now stop a sync. Check `cargoship budget status PROJECT` (or `--global`). |
| **New uploads record each file's MD5** (#987), so `restore --hash`, `dvc export`, `dvc status` and `--generate-dvc-files` work. | These features don't work for uploads made earlier, which have no MD5. Upload again if you need them. |
| **`list` and `delete` take the `s3://…/uploads/<id>` URL** (#994). | Nothing; the flag form still works. |
| **`estimate` prices the headline in `--storage-class`** and models GLACIER_IR (#995). An unknown class exits `2`. | Re-run estimates you relied on. |
| **`lifecycle --export` writes the real rules**, and `--import` merges them back (#996). | Exports from earlier releases are empty; take a new one. |
| **`--tier bulk` and `--tier expedited` are honoured** (#998). Before, they were sent and priced as Standard. Expedited on DEEP_ARCHIVE is refused. `--older-than` takes days (`7d`). | Expect bulk restores to be slower and cheaper, as asked. |
| **Failures exit `1`** (#1029, #1045): `delete` and `scuttle` with keys S3 refused, `fleet monitor --once` with stale writers, `migrate` when it kept the original, `config --edit` with an invalid file. | Scripts that ignored these cases now see a failure. |
| **`ghostship iam-policy` scopes data like `init`** (#997): `writers/<id>/` at the bucket root, or under the base with `--data-under-base`. `ghostship run --shard-count` must be 1–100. | Regenerate policies made with `iam-policy` for a `--config-url` agent. |
:::

## v0.45.0

::: details What changed in v0.45.0
`verify` and restore say exactly what they checked, and refuse more lookalikes.

| Change | What to do |
|--------|------------|
| **`verify` says what it checks** (#1153). Plain `verify` reads only the manifest; `--deep` reads and re-hashes the data. A missing bucket or upload ID, or a bad S3 URL, exits `2`. | Use `verify --deep` where you meant to check the data. |
| **`verify --deep` reports more accurately** (#1033, #1040, #980, #1046): a size mismatch is CORRUPTED, an unthawed Glacier object is ARCHIVED (not MISSING), a healthy sync chain no longer reports CORRUPTED. | Update scripts that parse its counts. |
| **Restore resolves a case- or normalization-only rename across versions newest-wins** (#1043), reporting the older name as `superseded`. `--as-of YYYY-MM-DD` is a local day, through its last instant. | Nothing. |
| **Restore refuses NFC/NFD name collisions** on macOS (#981). | Restore on a filesystem that keeps both names (such as Linux ext4), or restore the two files separately. |
| **A plaintext manifest that claims to be encrypted is refused** (#1039). | Nothing; it guards against a downgrade. |
| **An over-limit manifest fails the upload** (#1035), rather than leaving one readers reject. | Split very large trees into several uploads; see [Limits and sizing](/reference/limits#manifest-size). |
| **`upload --incremental` refuses a `--prev-manifest` the destination doesn't hold** (exit `2`, #1087). | Use a previous manifest from the same bucket and prefix, or use `sync`. |
| **Flags that did nothing are wired, refused or deprecated** (#1044): `--direct-upload=false` is accepted, but until v0.47.0 it behaved as if unset, so a small tree was still sent direct (#1243); `--shard-count` is validated (sync 1–100, upload 0–32); `--tracing` produces spans; `--transporter staging` and `adaptive` and `--disable-staging` are deprecated (they behave as `basic`, now the default); `--tag` without `--project` warns; `create --destination` moved to `create keys`. | Remove deprecated flags from scripts; fix any out-of-range `--shard-count`. |
| **`--auto-tier` picks each direct-mode object's class** (#1014), so small uploads can land in GLACIER or DEEP_ARCHIVE. | Restoring them now needs a thaw. |
| **`create upload dirA dirB` makes one upload per directory** (#1017). | Expect several upload IDs. |
| **Archives made on Windows use `/` names** (#1047). Files too large for S3's part or object limits are refused or re-planned before any bytes are sent. | Nothing. |
:::

## v0.44.0

:::: details What changed in v0.44.0
The first audit-2 release: data loss, money, and security.

::: warning Upgrade notes
- **Chunks uploaded with `--storage-class` may be stored as STANDARD** (#1000).
  Check and re-class them; see [the table above](#check-your-existing-data-once).
- **Upgrade before restoring an archive synced to a trailing-slash prefix**
  (`s3://bucket/prefix/`). Its chunks were stored at `prefix//uploads/…`, and only
  v0.44.0 and later restore them (#1105).
- **Lifecycle templates now tier only tagged chunks** (#1077). Tagging is opt-in:
  upload with `--tag-chunks` (needs `s3:PutObjectTagging`), and tag data uploaded
  earlier once with `cargoship lifecycle tag-existing s3://bucket/prefix` (try
  `--dry-run` first).
- **Two key layouts change for new uploads.** Direct-upload objects move under
  `uploads/<id>/files/` (#1020), which earlier releases still read. A bucket-root
  upload's manifest moves from `/uploads/` to `uploads/` (#1012), which **earlier
  releases don't find**, so don't read new bucket-root uploads with an older
  binary.
:::

| Change | What to do |
|--------|------------|
| **`delete --force` no longer bypasses safety guards** (#1026). `--yes`/`-y` skips the prompt; `--allow-dependents` and `--allow-unreadable` override one guard each. `--force` is a deprecated alias for `--yes`. A failed listing is always fatal. | Replace `delete --force` with `--yes`, and add an `--allow-…` flag only where you mean it. |
| **`delete` refuses a copied or moved upload** unless `--allow-relocated` (#1023). Prune and `balance --execute` refuse relocated data. | Delete copies with `--allow-relocated`, which removes only the copy. |
| **`sync` fails on an unreadable previous manifest** (#992) instead of re-uploading everything. Fleet agents fail the cycle, and use the manifest cache only when S3 denies access (#1024). | Fix the access, or run `sync --force` for a deliberate full sync. |
| **`restore` and `browse` exit `75` while chunks are still in Glacier** (#979); `--json` prints a `pending` status. | Treat `75` as "try later" in scripts; see [exit codes](/reference/exit-codes). |
| **Files restored from a chunked upload keep their archived permissions** (#974): executables keep `+x`, and private files stay private. A [direct upload](/intro/concepts#direct-upload)'s files still restored as `0644` until v0.47.0 (#1241). | Nothing for chunked uploads. For direct uploads, see [Check your existing data once](#check-your-existing-data-once). |
| **File names that aren't valid UTF-8 are refused** (#1003); the run fails and names them. | Rename them before uploading. |
| **No hidden $1000/month budget** (#988). With no budget configured, uploads are never refused, and `0` means unlimited. A budget store that exists but can't be read stops `upload` and `ghostship run` (#1078). | Set real limits with `cargoship budget set`; use `--ignore-budget` to override. |
| **Lifecycle templates never archive manifests** (#993), and apply to your `--prefix`. | Re-apply templates set up earlier; their rules archived `manifest.json.gz` too. |
| **`--encrypt-manifest` never uses direct upload** (#1037), so object keys don't reveal file names. Combining it with `--direct-upload` is a usage error. | Drop `--direct-upload` from encrypted uploads. |
| **Manifest objects are stored SSE-KMS under `--kms-key-id`** (#1016). | Readers need `kms:Decrypt` on that key. |
| **`upload --incremental` requires `--prev-manifest`** (#1002), and uploads nothing when nothing changed. | Pass it, or use `sync`. |
| **`s3://b/p/` and `s3://b/p` are the same location** (#1012). | Nothing. |

**v0.44.1** changes no product code.
::::

## v0.43.0

::: details What changed in v0.43.0
Finishes the first data-loss audit (#900).

| Change | What to do |
|--------|------------|
| **Restore doesn't replace existing local files** (#915): `restore`, `download`, `browse`, `restore jobs download` and shell `get` refuse before writing anything. | Restore into an empty directory, or pass `--overwrite` or `--skip-existing` (shell: `get -f`). |
| **`delete` and `dataset prune` refuse when a manifest can't be read** (#919). | Fix the access. `delete --allow-unreadable` (v0.44.0 and later) overrides. |
| **Resuming an encrypted upload without its KMS settings is refused** (#913), and resume carries `--kms-key-id` and `--encrypt-manifest`. | Resume with the same key. |
| **`ghostship scuttle --purge-data` needs the fleet base** (`s3://BUCKET/BASE`) (#920). | Pass the base. |
| **`migrate --delete-original` deletes the original only if the new upload holds the whole archive** (#911), and exits `1` otherwise. | Check the printed reason. |
| **`lifecycle` merges** with the bucket's rules, and `--remove` removes only `cargoship-*` rules. `scuttle --prefix backup` no longer matches `backup-2024/` (#920). | Check other teams' lifecycle rules if you applied a template earlier: it replaced them. |
| **`--kms-key-id` now encrypts every data object** (#946). | Check older uploads ([above](#check-your-existing-data-once)). |
| **A 3.x manifest is refused** with "upgrade cargoship"; an ambiguous `restore --file` fails and names the candidates (#921). | Give a longer path suffix. |

**v0.43.1** changes no product code.
:::

## v0.42.0

::: details What changed in v0.42.0
Fixes the ten critical and high findings of the data-loss audit (#900).

| Change | What to do |
|--------|------------|
| **Restore fails loudly** when a requested file is missing, truncated or short, and refuses when two files would land on the same output path (`--flatten`, or case-only differences on macOS and Windows) (#905, #908). | Investigate failures; they used to exit `0`. |
| **Resuming a completed upload is refused**, and `--skip-existing` no longer skips a chunk just because an object exists at its key (#904). | Clear stale state with `cargoship resume clean --completed`. |
| **A failed upload writes no final manifest** (#902). `upload` deletes what the run stored; `sync` exits non-zero. | Re-run. In scripts, add `--resume` so an interrupted run is continued. |
| **`balance --execute` refuses encrypted uploads** (#903). | `--dry-run` still works. |
| **`setup` needs a typed `yes` or `--force` to update an existing config**, and `--non-interactive` refuses without `--force` (#909). | Add `--force` to automated `setup` runs. |
:::

## v0.41.1

::: details What changed in v0.41.1
| Change | What to do |
|--------|------------|
| **`config --show` no longer rewrites your config file** (#891). Earlier, it deleted comments and unknown keys, including any `cost_control:` block. | If you ran it, check your config file. Budgets belong in `cargoship budget set` (the file's `cost_control:` keys aren't read). |
| **Config files are YAML only** (#890). A non-YAML `.cargoship.*` is ignored with a warning, and `config --file x.toml` exits `2`. | Convert TOML or JSON configs to YAML. |
:::

## v0.41.0

::: details What changed in v0.41.0
| Change | What to do |
|--------|------------|
| **On Linux, `--congestion-control auto` (the default) uses BBR** when the kernel offers it (#881). An unknown value exits `2`. | Pass `--congestion-control cubic` to keep CUBIC. |
:::

## v0.40.0

::: details What changed in v0.40.0
| Change | What to do |
|--------|------------|
| **macOS binaries are signed and notarized** (#381), so a downloaded binary runs. | Remove any quarantine-stripping (`xattr`) step from install scripts. |
| **Homebrew installs a cask** instead of a formula; existing installs move on `brew upgrade`. Homebrew 7 needs `brew trust scttfrdmn/tap` first. | Run `brew tap scttfrdmn/tap && brew trust scttfrdmn/tap`. See [Install](/start/install). |
:::

## See also

- [Recovery & operations runbook](/reference/recovery) — every refusal message and what to do.
- [Project maturity](/project/maturity) and [versioning](/project/versioning).
- [Verification reports](/project/verification-reports) — the real-S3 result for each release.
