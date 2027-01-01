# CargoShip correctness contract and assurance profile (M0)

## Status

- **What this is.** Stage M0 of the formal-assurance epic (#3130), issue #3131. It
  states the properties a model of CargoShip's archival semantics is to specify and
  the code is to keep. Each claim and decision is a **proposal** for the
  maintainer until its sign-off box is ticked. Signed off on 2026-12-31: D1, D2,
  D3 (amended), the profile, the invariant map and claims CS-01 to CS-15, CS-04
  with its narrowing and CS-13 with (b) revised. A claim's current state is not
  signed off: it records what the code does, and changes as the code does.
- **Model version: none.** M0 comes before any model. No Lean model is in this
  repository; the proof of concept is imported by #3132 (v0.59.0), and the models
  that would discharge these claims are #3133 (M1–M2) and #3134 (M3). Nothing in
  this document is established by a proof.
- **"Current state"** says what the code on `main` does today, checked against the
  code. "Met" means the code keeps the claim as stated, as far as this review
  could check, with the evidence named. It is not a proof, and it holds only
  under the claim's assumptions.
- **Code baseline.** `main` at `238785d31` (2026-12-31). Every `file:line` refers
  to that commit. They were checked again at `0e0e7a4ce`, which changes none of the
  cited files. Paths are relative to the repository root.
- **Source.** The external review of `main` at `9bcdf60a5` (2026-12-30) proposed
  CS-01 to CS-14 and a risk register. Its statements about the code were treated
  as hypotheses and checked against `238785d31`. Section 9 lists where the code
  contradicts the review. CS-15 is added here, not taken from the review.
- **Assumptions** are cited by ID (`A-…`) and defined in
  [ASSUMPTIONS.md](ASSUMPTIONS.md), each tagged as enforced by the code, tested,
  external, or UNTIED.

## Contents

1. How a claim is written
2. Definitions
3. Outcome classes
4. Decisions (D1 dataset, D2 live source, D3 success)
5. The assurance profile
6. Invariant map (#3120)
7. Claims CS-01 to CS-15
8. Evidence each claim is to get
9. Where the code contradicts the review
10. What this contract does not claim

## 1. How a claim is written

Each claim has:

- **ID.** `CS-nn/INV-x`. The review's number is kept; the suffix is the #3120
  invariant the claim primarily serves (section 6). Further invariants it serves
  are listed under it. An ID never changes meaning: a changed statement gets a
  new revision line under the claim, reviewed like an API change (#3130).
- **Statement.** What must hold, in the terms of section 2.
- **Assumptions.** IDs into ASSUMPTIONS.md.
- **Outcome classes.** Which of the classes in section 3 the claim's operations
  report, exactly as #3131 lists them.
- **Current state.** One verdict, met / partly met / not met / pending a named
  issue, with the code that supports it, at `file:line`.
- **Maintainer sign-off: ☐.** Ticked (☑, dated) once the maintainer signs the
  claim off. On 2026-12-31 the maintainer signed off D1, D2, D3 (amended), the
  profile, the map and every claim. The box signs off the statement, its
  assumptions and its outcome classes, not the current state.

## 2. Definitions

- **Source root `R`.** The directory an upload or sync reads, as the run holds it
  open (`pkg/pipeline/pipeline.go:800`).
- **Path.** A file's path relative to `R`, slash-separated and valid UTF-8,
  compared byte for byte. The manifest records absolute paths; readers map them
  to this form against the manifest's source root
  (`RelativeToSource`, `pkg/manifest/sync.go:108`; a restore's `restorePath`,
  `pkg/manifest/batch_restore.go:620`).
- **Scan.** The walk of `R` under the run's exclusions. It emits regular files
  only (`pkg/pipeline/scanner.go:584`).
- **Intended inventory `I(r)`.** For a run `r` whose scan completed: the regular
  files the scan emitted, after exclusions. A run whose scan fails publishes
  nothing (`pkg/pipeline/pipeline.go:1326`), so `I(r)` is defined for every run
  that publishes.
- **Excluded entries `X(r)`.** What D1 excludes from a dataset and the scan
  skips: symbolic links, FIFOs, sockets, device nodes, directories as entries,
  and the temporary files of a stopped restore. They are not omissions.
- **Accepted inventory `A(r)`.** The paths whose bytes the run's version holds:
  read in this run under D2, or inherited from the version it builds on under
  D2's inheritance rule.
- **Omissions `O(r) = I(r) \ A(r)`.** Each with a reason: `vanished`,
  `replaced` or `changed` (`pkg/pipeline/skipped_files.go:24-41`).
- **Upload, version.** An upload is everything stored under one
  `<prefix>/uploads/<id>/`. A **version** `v` is an upload whose final manifest
  `M(v)` is published (D3). A partial manifest is not a version.
- **Chain.** `chain(v) = [v, parent(v), …]`, following `PreviousManifestID`
  until a version that has none (a full version).
- **Dataset `D(v)`.** The finite map from path to (bytes, claimed metadata) that
  the effective view of `chain(v)` gives (CS-09), with the metadata D1 claims.
- **Dependency closure `Ref(v)`.** The manifests of `chain(v)` and every object
  the effective view names: chunks, direct-file objects, and the objects
  deduplicated copies point at.
- **Object identity.** `(bucket, key, generation)`. S3 has no generation unless
  bucket versioning is on, and CargoShip doesn't use it. In the profile the
  generation is fixed by assumption: nothing overwrites a key a retained
  version names (A-S3-09, A-U-01). The code records an ETag for manifests
  (`pkg/manifest/write_once.go:155-166`) and direct files (#2700), not for chunks.
- **Available(o).** Object `o` is durable and can be read, given the storage and
  KMS assumptions (A-S3-03, A-S3-08, A-KMS-01). **Online(o)**: it can be read
  now, without a restore from an archival storage class.
- **Retained set `V`.** The versions not deleted or pruned.
- **Commit predicate.** `v` is published exactly when the object stored at
  `M(v)`'s key is byte-identical to the bytes the writer sent (D3).

## 3. Outcome classes

These are the classes #3131 lists. Each operation reports one class in each
dimension it touches. The mapping to today's code states is given so the model
and the code can be compared; the code has no structured field for any of them
yet (#3123).

### 3.1 Publication: published / refused / unknown / competing

| Class | Meaning | Code state today |
|---|---|---|
| **published** | The bytes at the final manifest's key are the bytes this run sent. | The create-only PUT returned success (`pkg/pipeline/pipeline.go:1511`, `:1520`), or the read-back after a failed write found this run's bytes (`storedOurs`, `pkg/pipeline/pipeline.go:1773-1782`; `pkg/manifest/write_once.go:394-410`). |
| **refused** | No attempt of the write stored anything, and none can. | Every HTTP attempt was refused with a 4xx other than 412/409, or a 501, or none was sent (`WriteAttempts.RefusedEach`, `pkg/pipeline/write_attempts.go:59-67`, `:163-169`; `storedNone`, `pkg/pipeline/pipeline.go:1854-1855`). Cleanup may run. |
| **unknown** | An attempt storage did not refuse may still be stored, or the key can't be read. | `storedPending` and `storedUnknown` (`pkg/pipeline/pipeline.go:1690-1702`, `:1787-1789`, `:1860-1862`). The run is interrupted, deletes nothing and keeps its resume state (`ManifestUnconfirmedError`, `:1874-1900`). |
| **competing** | Another object is at the key: another upload's manifest, or another run's of this one. | `storedOther` and `ErrManifestExists` (`pkg/pipeline/pipeline.go:1790-1797`; `pkg/pipeline/upload_id_check.go:40-47`). Nothing is deleted (`pkg/pipeline/pipeline.go:495`). |

### 3.2 Capture: complete / omissions listed

| Class | Meaning | Code state today |
|---|---|---|
| **complete** | The scan completed and `O(r)` is empty. | `Result.SkippedFiles` empty for a published run. |
| **omissions listed** | `O(r)` is not empty, and every member is listed with its path and reason. | `Result.SkippedFiles` (`pkg/pipeline/pipeline.go:1234-1236`), printed on stderr and in `--json` `skipped_files` (`cmd/cargoship/cmd/skipped_files.go:20-38`; `cmd/cargoship/cmd/json_result.go:116-120`). **Not recorded in the manifest** (pending #3123). |

A run whose omissions exceed the skip cap publishes nothing; its publication
class is refused (`pkg/pipeline/skipped_files.go:362-390`). A run whose scan
fails publishes nothing either (`pkg/pipeline/pipeline.go:1326-1333`), so there
is no "capture unknown" class for a published version.

### 3.3 Integrity: verified / unverifiable / unavailable / mismatch

| Class | Meaning | Code state today |
|---|---|---|
| **verified** | The stored bytes hash to a SHA-256 the manifest records, for the file itself or for a chunk or every frame that covers it. | `ok` and `covered-by-chunk` (`pkg/manifest/deep_verify.go:36`, `:46-60`). |
| **unverifiable** | No SHA-256 the reader can recompute covers the bytes. | `unverifiable` and `structure-only` (`pkg/manifest/deep_verify.go:42-44`, `:69-75`, `:1450-1453`). |
| **unavailable** | The object can't be read now. | `archived` (`pkg/manifest/deep_verify.go:62-66`). Today `missing` (`:40-41`, `:1455-1458`, `:2275-2282`) covers both an object that is absent and any other failed fetch (403, 5xx, timeout, a KMS refusal). The contract proposes splitting "absent" from "temporarily unavailable". |
| **mismatch** | The bytes differ from the recorded digest, or don't decode as the manifest describes. | `mismatch` (`pkg/manifest/deep_verify.go:37-39`, `:2287-2292`). |

Until a `verify --deep` or a restore with verification on reads the objects, a
published version's integrity is not checked: an upload doesn't read its chunks
back (A-S3-03), and a plain `verify` doesn't download the stored objects or
recompute their checksums (`cmd/cargoship/cmd/verify.go:434`).

## 4. Decisions

### D1. What a "dataset" is (signed off 2026-12-31)

**Proposal.** A dataset is a finite map from path (section 2) to:

1. **Bytes.** The file's exact content, as read under D2.
2. **Permission bits.** The nine `rwx` bits (`mode & 0o777`), claimed for a POSIX
   source restored to a POSIX destination.
   - Recorded: the permission bits plus setuid, setgid and sticky
     (`pkg/manifest/direct_file.go:86-106`; `pkg/manifest/types.go:466-474`; the
     tar header, `pkg/pipeline/archiver.go:1398-1401`).
   - Restored: `mode & 0o777` only, so a restore never makes a setuid file
     (`pkg/manifest/batch_restore.go:987-1013`).
   - Not claimed: setuid, setgid and sticky (recorded, never restored), and the
     mode of a file read on Windows, which is derived (`pkg/manifest/direct_file.go:93-95`).
3. **Modification time.** Claimed to whole-second precision. The manifest
   records it at the precision the source's `stat` gives
   (`pkg/manifest/types.go:395`; `pkg/pipeline/scanner.go:779`). A destination
   whose file system is coarser (FAT's 2 s) gets its own precision. Sub-second
   digits are recorded but not claimed.

**Proposed rule for metadata failures.** Today restore applies the mode and the
time best-effort and ignores a failure: `chmod` (`pkg/manifest/batch_restore.go:1186-1192`,
`:1210`) and `Chtimes` (`:714-719`). The proposal is that a restore reports, per
file, a failure to apply claimed metadata, as an outcome separate from the bytes'
integrity class. Until then, the mode and the time are "recorded exactly, applied
best-effort", and the contract's restore claims (CS-03) cover bytes and paths only.
Pending #3209.

**Excluded, never claimed:**

- ownership: uid, gid and user and group names. The tar header of a chunked file
  records them, as `archive/tar`'s `FileInfoHeader` fills them
  (`pkg/pipeline/archiver.go:1398`); restore doesn't apply them;
- extended attributes, ACLs, resource forks, file flags, Windows attributes;
- symbolic links: not followed, skipped and counted (`pkg/pipeline/scanner.go:663-675`);
  no CLI path sets `FollowSymlinks`;
- empty directories, and every directory's own mode and time: only regular files
  are stored (`pkg/pipeline/scanner.go:584`);
- hard-link identity: each link is stored as its own file;
- sparse layout: holes are read, stored and restored as zero bytes;
- access time, status-change time and birth time (restore sets the access time
  to the modification time, `pkg/manifest/batch_restore.go:718`);
- FIFOs, sockets and device nodes: skipped and counted (`pkg/pipeline/scanner.go:682-685`);
- the temporary files of a stopped restore (`pkg/pipeline/scanner.go:692-695`);
- names that aren't valid UTF-8: the scan fails rather than store them
  (`pkg/pipeline/scanner.go:701-708`).

**Case.** On a source that ignores case, two names that differ only in case are
one file in the source. A restore that would write two paths to one name is
refused before anything is written (CS-12).

Maintainer sign-off: ☑ (2026-12-31)

### D2. What a live source means (signed off 2026-12-31)

**Proposal.** CargoShip claims per-file stable reads and a listed omission set.
It claims a whole-tree snapshot only when the operator freezes the source
externally.

1. **Stable read of one file.** The bytes a version records for path `p` read in
   this run are the bytes of one read of `p`:
   - from the file the scan found, by identity: a file renamed over `p` is
     `replaced` (`pkg/pipeline/source_open.go:70-100`);
   - with `fstat` before and after the read equal in size, modification time and
     status-change time (`pkg/pipeline/archiver.go:687-697`; direct uploads
     `pkg/pipeline/direct_uploader.go:729-743`). A file that fails this is left
     out as `changed`. The archiver's parallel path reads it again first, up
     to 3 reads in all (`pkg/pipeline/archiver.go:622-646`). Its streaming
     path has already written the tar member and can't read again
     (`:627-631`); the member stays in the chunk, and the manifest doesn't
     name it;
   - a file gone by the time it is opened is `vanished`.
   Any other read failure, such as permission denied or a symbolic link
   swapped in at the path, fails the run (`pkg/pipeline/skipped_files.go:76-79`).
2. **Omission set.** `O(r)` is the set of files left out, each with its reason.
   It is listed with the run's result, and a run whose omissions exceed the cap
   (default 50 %, `pkg/pipeline/skipped_files.go:305`; `pkg/manifest/sync.go:1140`)
   publishes nothing. **Proposal:** record `O(r)` in the manifest (#3123), so the
   omission set survives the run.
3. **An omission in an incremental version.** The version lists no entry for the
   file and records no tombstone (`pkg/pipeline/pipeline.go:1446-1454`), so its
   view inherits the earlier version's copy. **Proposal:** `D(v)(p)` is then the
   earlier bytes, and `O(r)` names `p`, so the version doesn't claim that copy is
   the source as it is now.
4. **Inheritance.** An incremental version or a sync inherits an unread file's
   entry when its size and modification time are unchanged
   (`pkg/manifest/change_rule.go:23-25`; `pkg/pipeline/incremental.go:285-293`), or
   when its MD5 matches (`pkg/pipeline/incremental.go:261-279`, #3141). The claim
   for an inherited file rests on A-OS-07. The documented exception is an edit
   that keeps both size and time (`docs/guides/sync.md:244-246`; #678).
   **Proposal:** the MD5 rule goes (#3141), and A-OS-07 stays a stated limit until
   a content-comparison mode exists.
5. **No whole-tree snapshot.** Files are read at different times during the run,
   so a version is a set of per-file reads, not a point-in-time image of `R`. A
   whole-tree snapshot is claimed only under A-OS-08: the operator reads a frozen
   source, such as a file-system snapshot, or one nothing writes during the run.
   CargoShip doesn't detect whether that holds.

Maintainer sign-off: ☑ (2026-12-31)

### D3. What "success" means (signed off 2026-12-31)

**Proposal.**

1. **Three dimensions.** Publication, capture completeness and integrity are
   reported separately, each with the classes of section 3. None implies another:
   a published version can have omissions, and its integrity is not yet checked.
2. **The commit predicate is publication.** A version exists exactly when its
   final manifest is published: the bytes at its key are the bytes the writer
   sent, shown by the create-only write's success or by an exact read-back. None
   of these is a commit: a partial manifest, the local resume state, every chunk
   stored, the exit code, or a progress line.
3. **The exit code is not the commit predicate.** Today exit 1 covers refused,
   unknown, competing, published with omissions, and published with a failed
   post-step such as a DVC step (`cmd/cargoship/cmd/exitcode.go:105-131`;
   `cmd/cargoship/cmd/skipped_files.go:40-54`); 0 is published and complete; 130
   and 143 are a signal. A caller decides by the structured result, not the exit
   code. Today `--json` has `manifest_key`, `skipped_files`, `error` and
   `exit_code` (`cmd/cargoship/cmd/json_result.go:60-130`), but no field for the
   publication class: pending #3123.
4. **Integrity is a later observation.** An upload doesn't read its chunks back
   (A-S3-03). "Verified" is what a `verify --deep` or a restore reports
   afterwards (CS-11).

Maintainer sign-off: ☑ (2026-12-31, with the amendment below)

**Amendment (maintainer, 2026-12-31).** A version that is published but
incomplete, with omissions or a failed post-step, gets its own exit code, 3.
Exit 1 stays "nothing published": refused, unknown or competing. It ships
with #3123 in v0.59.0 (#3218). The exit code is still not the commit predicate; it
now tells a script whether a version exists.

## 5. The assurance profile

### 5.1 The precondition

After the v0.58.0 reset (#3111) CargoShip has one profile, **P**. The model
(#3133, #3134) covers an execution only if every element of P holds for its
whole duration. An execution outside P is either refused by the code (5.3), so
the model never has to cover it, or not covered (5.4). The model's theorems are
to be stated as "if P, then …", and each element of P is an obligation on the
code or a documented limit.

### 5.2 Elements

The first five are #3131's. P6 to P9 are added here, because the model needs
them too.

| # | Element | `main` at `238785d31` | Made true by |
|---|---|---|---|
| P1 | **One key layout.** Every object of an upload is at `<p>/uploads/<id>/<name>`, where `<p>` is a canonical prefix (P2), with an optional `writers/<writer-id>` segment (`pkg/pipeline/writer.go:30-39`), and `<name>` is one of: `manifest.json.gz` or `manifest.encrypted.json.gz` (final); `manifest.partial.json.gz` or `manifest.partial.encrypted.json.gz` (partial, `pkg/manifest/partial_encryption.go:22-26`); `shard-<n>/chunk-<m>.tar[.zst]` (`pkg/pipeline/archiver.go:997-1012`); `files/<path>` (`pkg/pipeline/direct_uploader.go:859`). Readers resolve only this layout, by the key the manifest records. | **Not met.** Readers also try the pre-#1012 location (`pkg/manifest/keys.go:47-59`, `:342-354`), the rooted layout (`pkg/manifest/keys.go:72-245`), cleaned-prefix direct files (`pkg/manifest/direct_key_cleaned.go`), full-URL and bucket-qualified chunk keys (`pkg/manifest/deep_verify.go:325-345`), and the uncompressed manifest names, 4 names at 2 locations (`pkg/manifest/keys.go:365-373`). | #3167, #3168. One final-manifest name per upload: #3112. |
| P2 | **Canonical prefixes.** The prefix an upload is stored under has no leading or trailing `/` and no empty, `.` or `..` segment. | **Not met.** `x//y`, `x/./y` and `x/../y` are stored as typed (`cmd/cargoship/cmd/root_detour_prefix.go:34-35`). Refused today: a prefix that cleans to the bucket root or above it (`:36-51`), and a writer-id upload whose prefix has a `.` or `..` segment (`:62-77`). | #3167 |
| P3 | **Conditional writes enforced, failing closed.** Every final-manifest write is `If-None-Match: *`; every manifest rewrite is `If-Match` on the ETag read, or `If-None-Match` on a key a read tries first. A store that doesn't implement them, or a read with no ETag, fails the write; nothing is sent without its condition. | **Met for manifests.** Final: `pkg/pipeline/pipeline.go:1511`, `:1520`; deletion-only version: `cmd/cargoship/cmd/sync_deletions.go:79`. Rewrites: `cmd/cargoship/cmd/upload.go:4645-4647`, `cmd/cargoship/cmd/dataset.go:1324`, `:1360`, `:2679`, `:2687`, `:2762`, `cmd/cargoship/cmd/balance.go:1659`, `:1728`, `:1740`, `cmd/cargoship/cmd/balance_repair.go:446`, `:520`. Compaction backup copy: `cmd/cargoship/cmd/dataset.go:1545-1552`. A 501 fails closed: `pkg/manifest/write_once.go:387-389` (#3138, merged). A read with no ETag fails closed: `pkg/manifest/write_once.go:303-310` (#3150, merged). Data objects and partial manifests (`pkg/pipeline/pipeline.go:2302-2335`) are unconditional PUTs; P6 covers them. | Merged: #3138, #3150 |
| P4 | **SHA-256 coverage required.** Every chunk carries a whole-object SHA-256 or a SHA-256 on every frame; every direct file carries its own; `checksum_algorithm` is `sha256`; a reader refuses a manifest that lacks any of these. | **Not met.** Writer: every chunk is covered (`pkg/pipeline/s3_multiprefix_uploader.go:615-617`; `pkg/pipeline/archiver.go:853-855`), but `--no-file-checksums` (`cmd/cargoship/cmd/upload.go:2119`) leaves a direct file with none (`pkg/pipeline/direct_uploader.go:640`, `:676`). Reader: checksums are optional (`pkg/manifest/validate.go:786`), an empty algorithm counts as sha256 on restore (`pkg/manifest/manifest.go:80-83`), and an entry with no digest is restored unverified (`pkg/manifest/batch_restore.go:587`, `:4571`). | #3166 removes "" meaning sha256; #3207 requires SHA-256 coverage (the writer's opt-out and a reader's refusal). |
| P5 | **No legacy readers.** A reader accepts only data written at or after the v0.58.0 floor. | **Not met.** Formats 2.0–2.2 are read (`pkg/manifest/manifest.go:24-32`; `manifestAtLeast`, `pkg/manifest/batch_restore.go:4024`); a version with no parseable major is accepted (`pkg/manifest/manifest.go:1546-1553`); `binding_version` 0 is decrypted unbound (`pkg/encryption/kms.go:219-227`); the storage guard compares S3 `Last-Modified` with release dates (`pkg/manifest/source.go:360`, `:368`, `:4043`, `:5128`; `pkg/manifest/partial_encryption.go:192`); an ancestor with no dataset ID is followed (`pkg/manifest/effective.go:125-128`). | #3166 (the floor, in progress), #3167, #3168, #3169, #3170, #3171, #3173 |
| P6 | **One writer per upload.** At most one run of an upload ID writes at a time, on any host. | **Partly met.** Per user state directory: an exclusive lock for the command's lifetime, taken before anything is stored; `delete` takes it too (`pkg/pipeline/one_run.go:36-47`; `pkg/resume/lock.go:118`; #3137, merged). The lock file is `<id>.lock` in `GetStateDir()`, which is `$HOME/.cargoship/state` (`pkg/resume/state.go:33-38`), so it excludes only runs that share a HOME. A failed run's cleanup deletes nothing while any final manifest of the upload is stored (`pkg/pipeline/one_run.go:123-153`). **Not met for two state directories, on one host or on two:** two users, `sudo` with another HOME, or two containers each with its own HOME don't exclude each other. Data keys are not attempt-unique, and the window between the cleanup's check and its deletes remains (#3155). | #3112 (fencing) |
| P7 | **No overrides.** The run uses none of: `restore --no-verify` (`cmd/cargoship/cmd/restore.go:560`), `upload --no-file-checksums` (`cmd/cargoship/cmd/upload.go:2119`), `--allow-dependents`, `--allow-unreadable`, `--allow-outside-objects`, `--allow-nested-uploads`, `--allow-relocated`, `--allow-dropping-files`, `--allow-undated-replacement`, `--accept-unresolved` (`cmd/cargoship/cmd/delete.go:1123-1147`; `cmd/cargoship/cmd/dataset.go:622-660`), `--allow-mixed-roots` and `--allow-relocated` on reads (`cmd/cargoship/cmd/restore.go:943-955`), `--trust-plaintext-manifest` and `--trust-manifest-key` (`cmd/cargoship/cmd/verify.go:672-685`), and `--max-delete-percent 100` on a `sync`, a `ghostship run` watch path, or an `upload --incremental`, which turns the skip cap off (`cmd/cargoship/cmd/sync.go:982`; `cmd/cargoship/cmd/upload.go:1407-1412`, `:2151`, `:4132-4144`; `pkg/pipeline/skipped_files.go:335-351`, `:364`). A plain `upload` has no opt-in, and its cap is 50 %. | Each is opt-in today. | (a choice of scope, not an issue) |
| P8 | **A stable environment.** No other principal writes, overwrites or deletes an upload's keys, and no lifecycle rule expires them (A-S3-09). The bucket has versioning and Object Lock off, so a delete removes the object (A-S3-07). The KMS keys stay usable (A-KMS-01). | Not checked by the code; external. `cargoship lifecycle` can install a rule that deletes every object after 2555 days, and says so (`pkg/aws/lifecycle/manager.go:151`, `:225-234`). `cargoship fleet lock-status` rates versioning that is off as Critical and recommends versioning and Object Lock (`pkg/fleet/immutability.go:137-158`). A fleet that follows that advice is outside P (G-12). | (operator obligation) |
| P9 | **No destructive maintenance concurrent with publication.** No prune, delete or balance of a dataset runs while a version of it is being published. | **Not met.** A version published during a delete or prune is named after the deletes, not prevented (`cmd/cargoship/cmd/removed_needed_3139.go:169-195`; #3139, merged). | #3112, #3134 |

Maintainer sign-off on the profile: ☑ (2026-12-31)

### 5.3 Cases the code refuses

The model never has to cover these. Each is refused before it can change stored
data, unless noted.

| # | Case | Refused at |
|---|---|---|
| R-01 | A manifest that requires a format feature this build doesn't know. A duplicate or case-variant key can hide the requirement (G-13). | `pkg/manifest/manifest.go:1346`, `:1462-1490`; also when it doesn't decode, `:1414-1427` |
| R-02 | A manifest of a newer major format version. A duplicate or case-variant key can hide the version (G-13). | `pkg/manifest/manifest.go:1343`, `:1546-1559` |
| R-03 | A manifest with more entries than the safety limits | `pkg/manifest/manifest.go:1351`; `pkg/manifest/limits.go:117-125` |
| R-04 | A manifest whose unstored entries name an object or no placeable path | `pkg/manifest/manifest.go:1354`, `:1365-1394` |
| R-05 | A manifest read as upload X that records another upload ID (without `--allow-relocated`) | `pkg/manifest/source.go:159-164` |
| R-06 | A chain with a cycle, deeper than 10,000 versions, with a missing ancestor, or with an ancestor that records another upload ID or dataset ID | `pkg/manifest/effective.go:21`, `:129-176` |
| R-07 | A conditional manifest write the store answers 501 NotImplemented | `pkg/manifest/write_once.go:387-389` |
| R-08 | A manifest rewrite whose read got no ETag, or was of another bucket, or of a key a read doesn't try after the one written | `pkg/manifest/write_once.go:295-322` |
| R-09 | An `--encrypt-manifest` upload that can't be encrypted (no plaintext fallback) | `pkg/pipeline/pipeline.go:1498-1517` |
| R-10 | A fresh upload whose ID already has an object under it. **Passes without a word** when listing is denied (`pkg/manifest/upload_id.go:87-89`). | `pkg/manifest/upload_id.go:82-99` |
| R-11 | A second run of an upload that shares the first run's state directory (the same HOME), or a run that can't take the upload's lock | `pkg/pipeline/one_run.go:36-47`; `pkg/resume/state.go:33-38` |
| R-12 | A failed run's cleanup while any final manifest of the upload is stored, or whether one is can't be told | `pkg/pipeline/one_run.go:123-153`; `pkg/manifest/final_stored.go:27-37` |
| R-13 | File splitting (a library caller's `EnableFileSplitting`) | `pkg/pipeline/pipeline.go:87-90` |
| R-14 | A source name that isn't valid UTF-8 (the scan fails; no manifest) | `pkg/pipeline/scanner.go:701-708` |
| R-15 | A run whose omissions exceed the skip cap (no manifest) | `pkg/pipeline/skipped_files.go:362-390` |
| R-16 | A destination prefix that cleans to the bucket root or above it; a writer-id upload whose prefix has a `.` or `..` segment | `cmd/cargoship/cmd/root_detour_prefix.go:36-51`, `:62-77` |
| R-17 | An identity-bound encrypted manifest read without the expected upload identity | `pkg/encryption/kms.go:221-224` |
| R-18 | A checksum algorithm other than sha256 (fails closed). Restore also accepts an empty algorithm as sha256; deep verify reports it unverifiable. | `pkg/manifest/manifest.go:80-83`; `pkg/manifest/batch_restore.go:590`, `:4575`; `pkg/manifest/deep_verify.go:1344-1353` |
| R-19 | A restore path outside the destination, or through a symbolic link in it | `pkg/manifest/batch_restore.go:620-660`, `:742-753`, `:810-840` |
| R-20 | A restore over an existing file, under the default policy | `pkg/manifest/batch_restore.go:472-476` |
| R-21 | A restore whose entries would land on one name (flatten, case, short names) | `pkg/manifest/batch_restore.go:2484-2486` |
| R-22 | A delete of a version others depend on (without `--allow-dependents`) | `cmd/cargoship/cmd/delete.go:3132-3163`; `pkg/manifest/effective.go:182` |

### 5.4 Accepted today, outside the profile

The model doesn't cover these, and the code doesn't refuse them yet. Each is
listed with what removes it.

| # | Case | Where | Removed by |
|---|---|---|---|
| G-01 | Non-canonical prefixes (`x//y`, `x/./y`, `x/../y`) | `cmd/cargoship/cmd/root_detour_prefix.go:34-35` | #3167 |
| G-02 | Legacy key layouts and alternate keys | P1 row | #3167, #3168 |
| G-03 | Formats 2.0–2.2, unbound encrypted manifests, date-based trust excuses, nil-field chain rules | P5 row | #3166, #3170, #3173 |
| G-04 | Manifests without SHA-256 coverage; `--no-file-checksums` | P4 row | #3166 (part), #3207 |
| G-05 | Two runs of one upload with different state directories: on two hosts, or on one host under two HOMEs (two users, `sudo` with another HOME, two containers) | P6 row | #3112 |
| G-06 | A prune, delete or balance of a dataset while a version of it is published | P9 row | #3112, #3134 |
| G-07 | Two final-manifest names stored for one upload (create-only holds per key, not per upload) | `pkg/manifest/keys.go:365-373` | #3112 |
| G-08 | Trust decisions on evidence weaker than SHA-256: the incremental MD5 skip, balance writes not read back, `migrate --delete-original` by size | `pkg/pipeline/incremental.go:261-279`; `pkg/pipeline/rebalance.go:1342-1353`; `pkg/migration/verify.go:63-75` | #3141 |
| G-09 | A manifest with split-file entries (`TotalParts > 1`): no writer makes one, and no reader refuses one | `pkg/pipeline/pipeline.go:87-90`; not refused on read (not found) | (no issue) |
| G-10 | Library-only paths: the single-prefix uploader and `FollowSymlinks` | `pkg/pipeline/pipeline.go:145-148`; `pkg/pipeline/scanner.go:663` | not reachable from the CLI |
| G-11 | The overrides of P7 | P7 row | (a choice of scope) |
| G-12 | A bucket with versioning or Object Lock on, as `cargoship fleet lock-status` recommends. CargoShip deletes by key only (no delete in `pkg/` or `cmd/` names a version ID), so on such a bucket a delete leaves the object as a noncurrent version behind a delete marker, still stored and billed. A delete that named a locked version would fail. Retention and deletion then follow the bucket's rules, which the model doesn't describe. | `pkg/fleet/immutability.go:137-158`; A-S3-07 | (a choice of scope; the model would need object versions) |
| G-13 | A malformed manifest that `encoding/json` decodes leniently: duplicate keys (the last wins) and keys that differ only in case. `{"required_features":["x"],"REQUIRED_FEATURES":[]}` passes the required-features check. | `pkg/manifest/manifest.go:1337`, `:1346`; A-U-03 | #3208 |

### 5.5 Excluded by the dataset definition

These are skipped, named on stderr and counted, not refused and not omissions:
symbolic links, FIFOs, sockets, device nodes, the temporary files of a stopped
restore (`pkg/pipeline/scanner.go:527-569`, `:663-695`). See D1.

## 6. Invariant map (#3120)

| Invariant | ID suffix | Claims |
|---|---|---|
| Completeness | `INV-COMPLETE` | CS-01 |
| Byte identity | `INV-BYTES` | CS-03, CS-05, CS-11; also CS-01, CS-02, CS-04 |
| Namespace integrity | `INV-NAMES` | CS-02, CS-04, CS-09; also CS-12 |
| Failure atomicity | `INV-ATOMIC` | CS-06; also CS-07, CS-08 |
| Non-destructiveness | `INV-NONDESTRUCT` | CS-07, CS-08, CS-12, CS-14; also CS-10 |
| Retention integrity | `INV-RETAIN` | CS-10; also CS-09 |
| Compatibility | `INV-COMPAT` | CS-13 |
| Independent recovery | `INV-RECOVER` | CS-15 (added here: no review claim covers it); also CS-02 |

Maintainer sign-off on the map: ☑ (2026-12-31)

## 7. Claims

### CS-01/INV-COMPLETE — Capture accounts for every intended file

Also serves: Byte identity.

**Statement.** For a run `r` that publishes version `v`:
(a) every path in `I(r)` is in `A(r)` or in `O(r)` with a reason;
(b) the bytes `v` records for each path read in `r` are a stable read of it (D2.1);
(c) an inherited path is inherited only under D2.4;
(d) `O(r)` is reported with the result, and with the version once #3123 lands;
(e) if `O(r)` exceeds the cap, `v` is not published;
(f) the claim is per file; no whole-tree snapshot is claimed except under A-OS-08.

**Assumptions.** A-OS-01, A-OS-02, A-OS-07, A-OS-08 (for (f) only), A-C-01, A-C-02,
A-C-03, A-C-04, A-C-05, A-C-06.

**Outcome classes.** Capture: complete / omissions listed. Publication: refused,
when over the cap.

**Current state: partly met.**
- (a), (b) enforced: `pkg/pipeline/archiver.go:622-646`, `:687-697`;
  `pkg/pipeline/direct_uploader.go:729-743`; `pkg/pipeline/source_open.go:70-100`;
  `pkg/pipeline/skipped_files.go:80-125`. Any other read error fails the run
  (`pkg/pipeline/skipped_files.go:76-79`).
- (c) partly: inheritance by size and time, or by MD5 (D2.4; #3141).
- (d) partly: in `Result.SkippedFiles`, stderr and `--json`
  (`cmd/cargoship/cmd/skipped_files.go:20-38`), exit 1
  (`cmd/cargoship/cmd/exitcode.go:121-124`). The manifest drops the entries
  (`pkg/pipeline/pipeline.go:1454`) but doesn't list them: pending #3123.
- (e) enforced: `pkg/pipeline/skipped_files.go:362-390`.
- A failed scan publishes nothing (`pkg/pipeline/pipeline.go:1326-1333`).
- Tested (unit): `TestArchive_LeavesOutFilesThatVanishAreReplacedOrChangeWhileRead`
  (`pkg/pipeline/skipped_files_1766_test.go:112`); (emulator)
  `TestUpload_LeavingOutMoreThanTheCapFailsTheRun`
  (`pkg/pipeline/skipped_files_1766_integration_test.go:383`).

**Pending:** #3123, #3141.

Maintainer sign-off: ☑ (2026-12-31)

### CS-02/INV-NAMES — A manifest a reader accepts is well formed

Also serves: Byte identity, Independent recovery.

**Statement.** A manifest a reader accepts as `M(v)`:
- records the upload ID it was read as, and the same dataset ID as every
  version of its chain;
- requires only format features the reader knows, and is of a major version it
  reads;
- has entry counts within the limits;
- names each path at most once;
- names, for each stored entry, one object key in P1's layout, under its upload's
  root or the root of the upload a deduplicated copy points at;
- places each chunked file's bytes at `[archive_offset, archive_offset + size)` of
  its chunk's decoded tar stream, inside one member whose header names its path
  and size;
- has frames that tile its chunk's compressed object and its decoded stream, each
  from offset 0 without gaps or overlaps;
- has no split-file entry (`TotalParts > 1`);
- has deduplicated copies that each point at a stored original, without cycles;
- meets P4's SHA-256 coverage.

**Assumptions.** A-R-01, A-R-02, A-R-03, A-R-04, A-CRY-02, A-U-03.

**Outcome classes.** Integrity: unverifiable or mismatch for a manifest that
fails a check made at read time.

**Current state: partly met.**
- Checked when the manifest is parsed: the major version
  (`pkg/manifest/manifest.go:1343`), required features (`:1346`), entry counts
  (`:1351`), unstored entries (`:1354`).
- Checked when the manifest is read as an upload: the upload ID
  (`pkg/manifest/source.go:159-164`), and the chain's dataset ID
  (`pkg/manifest/effective.go:157-165`).
- Checked only when the data is read, not at parse time:
  - frame tiling (`pkg/manifest/deep_verify.go:69-75`, `:1472-1483`);
  - member name and size (`pkg/manifest/batch_restore.go:4640-4656`).
- Not checked:
  - a path named twice in one manifest is tolerated (`pkg/manifest/batch_restore.go:2765`);
  - split-file entries are not refused on read (G-09);
  - checksums are optional (`pkg/manifest/validate.go:744-787`; #3207);
  - a JSON key given twice, or in two cases, is decoded leniently, so each check
    above reads only the value `encoding/json` kept (`pkg/manifest/manifest.go:1337`;
    A-U-03, G-13).
- Tested (unit): `TestFromJSON_RequiredFeatures`
  (`pkg/manifest/required_features_1504_test.go:36`), `TestValidateManifestCounts`
  (`pkg/manifest/limits_test.go:121`), `TestDeepVerify_FrameUncompressedSpans`
  (`pkg/manifest/frame_span_test.go:39`).

**Pending:** #3166, #3170, #3207, #3208, and the format model, #3133.

Maintainer sign-off: ☑ (2026-12-31)

### CS-03/INV-BYTES — A full restore returns the dataset's bytes exactly

**Statement.** For a published `v` in `V` with every object of `Ref(v)` Available,
a full restore with verification on either writes `D(v)(p).bytes` at the path D1
maps `p` to, or fails `p` with an integrity, availability or refusal outcome. It
never writes, at a final name, bytes that the recorded SHA-256 refutes.

**Assumptions.** A-S3-03, A-S3-09, A-KMS-01, A-CRY-01, A-T-02, A-R-05, A-R-06, A-R-08.

**Outcome classes.** Integrity: verified / unverifiable / unavailable / mismatch,
per file.

**Current state: partly met.**
- A file's own SHA-256 is checked before it is published
  (`pkg/manifest/batch_restore.go:585-604`).
- A frame's SHA-256 is checked before it is decoded (`:4569-4585`).
- A file with no SHA-256 of its own is held until its chunk's digest is proved
  (`:4993-4997`).
- Files are written to a temporary name and renamed into place (`:1164-1260`).
- Tested (emulator): `TestRoundTripProperty`
  (`pkg/pipeline/roundtrip_property_test.go:54`), direct and chunked.
- Outside P, accepted:
  - `restore --no-verify` (`cmd/cargoship/cmd/restore.go:560`);
  - an entry with no digest at all is restored unverified
    (`pkg/manifest/batch_restore.go:587`, `:4571`, `:4958-4974`). That is reachable
    on `main` for a direct upload made with `--no-file-checksums` (P4).

**Pending:** P4 (#3166, #3207).

Maintainer sign-off: ☑ (2026-12-31)

### CS-04/INV-NAMES — A selective restore is a projection of the full one

Also serves: Byte identity.

**Statement.** For any set `S` of paths, a restore of `S` from `v` writes, for each
`p` in `S ∩ dom D(v)`, the same bytes at the same path as a full restore, and
writes nothing for a path outside `D(v)`.

**Narrowing (signed off 2026-12-31).** The statement is made only for a `v` whose
full restore to the destination is not refused as a whole. A full restore can
be refused where a selective one writes: the collision check compares only the
files being restored (`pkg/manifest/batch_restore.go:2480-2486`). With `A.txt`
and `a.txt` in `D(v)` and a destination that ignores case, a full restore is
refused, and `restore --file A.txt` writes `A.txt`. The same holds for the existing-file
refusal (`:472-476`), which also looks only at the files being restored.

**Assumptions.** As CS-03.

**Outcome classes.** Integrity, per file, as CS-03.

**Current state: partly met.** The narrowed statement is met on the evidence of an
emulator test, with no model. The statement without the narrowing is not met, for
the reason above.
- Selective and full restores share one per-entry routine
  (`pkg/manifest/batch_restore.go:1979-1990`).
- The physical route can differ, a frame or the whole chunk
  (`frameFor`, `:4421-4438`), and each route checks its digests.
- Tested (emulator): the selective half of `TestRoundTripProperty`
  (`pkg/pipeline/roundtrip_property_test.go:156-184`). Its sources don't hold two
  names that differ only in case.
- Not checked in this review: how a requested path absent from `D(v)` is
  answered.

Maintainer sign-off: ☑ (2026-12-31, with the narrowing above)

### CS-05/INV-BYTES — The physical layout doesn't change the dataset

**Statement.** Two publications of one accepted dataset that differ only in
physical arrangement have the same `D(v)`. Physical arrangement means: direct or
chunked, how files are packed into chunks, the shard count and strategy, the
frame size, the compression level and the worker schedule.

**Assumptions.** A-T-01, A-T-02.

**Outcome classes.** None of its own.

**Current state: partly met.**
- Restore reads each entry by the key the manifest records
  (`ObjectKeys.Key`, `pkg/manifest/deep_verify.go:768`). It doesn't recompute the
  key from IDs.
- Tested for direct against chunked (`TestRoundTripProperty`).
- Not tested across shard strategies, frame sizes or compression levels.
- The readers' legacy key shapes (`pkg/manifest/deep_verify.go:325-345`) are
  outside P1.

**Pending:** #3168 for the key shapes.

Maintainer sign-off: ☑ (2026-12-31)

### CS-06/INV-ATOMIC — A published version's dependencies are durable

**Statement.** In every execution in P:
- if `M(v)` is published, every object in `Ref(v)` is Available at that moment,
  and stays Available while `v` is retained (CS-10);
- a writer that observes "published", by an acknowledgement or an exact
  read-back, observes a published manifest;
- a run whose publication is refused never becomes a version. A run whose
  publication is unknown may still become one, when a write it can't see
  lands, so it is treated as one that may (CS-07).

**Assumptions.** A-S3-01, A-S3-02, A-S3-03, A-S3-05, A-S3-09, A-W-01, A-W-02, A-W-03,
A-W-04, A-W-06, A-W-10, A-W-11, A-W-12, A-U-01, A-U-04.

**Outcome classes.** Publication: published / refused / unknown / competing.

**Current state: partly met.**
- The final manifest is written only after every chunk job succeeded and the scan
  completed, under the cap, and only by a run that wasn't cancelled
  (`pkg/pipeline/pipeline.go:1315-1374`).
- An entry is recorded only after its object's PUT succeeded
  (`pkg/pipeline/s3_multiprefix_uploader.go:505-560`;
  `pkg/pipeline/direct_uploader.go:579-588`).
- Entries the run left out, unscanned, or bound to no stored file are removed
  before the write (`pkg/pipeline/pipeline.go:1441-1467`).
- The write is create-only, and its outcome is settled by an exact read-back
  (`pkg/pipeline/pipeline.go:1712-1729`).
- An encrypted manifest never falls back to plaintext
  (`pkg/pipeline/pipeline.go:1498-1517`).
- A resume reuses a stored chunk by its key and size (CS-08).
- **Not met for two runs with different state directories**, on two hosts or
  under two HOMEs on one host. The lock is per user state directory (P6), and the
  second run of the upload ID writes the same data keys.
- Tested (emulator):
  - `TestUpload_UnansweredManifestWriteThatLandsLateKeepsItsData`
    (`pkg/pipeline/unanswered_manifest_3136_integration_test.go:99`);
  - `TestUpload_ServerErrorOnAStoredManifestIsReadBack`
    (`pkg/pipeline/manifest_write_rejected_1622_integration_test.go:168`).
- Tested (unit): `TestCreateOnly_LostResponseIsOurs`
  (`pkg/manifest/write_once_lost_response_test.go:111`).

**Pending:** #3112.

Maintainer sign-off: ☑ (2026-12-31)

### CS-07/INV-NONDESTRUCT — An unknown publication never authorizes deletion

Also serves: Failure atomicity.

**Statement.** While the publication of a candidate manifest is unknown or
competing, no object it would name is deleted. A write is settled as refused only
when no attempt that storage didn't refuse exists: the write is quiescent and
absent.

**Assumptions.** A-S3-01, A-S3-04, A-W-05, A-W-08, A-W-09, A-W-10, A-U-01, A-U-02, A-U-04.

**Outcome classes.** Publication: refused / unknown / competing.

**Current state: partly met.**
- A write is "refused" only when every attempt was refused
  (`pkg/pipeline/write_attempts.go:59-67`, `:163-169`). Nothing at the key after an
  attempt that wasn't refused is unknown (`storedPending`,
  `pkg/pipeline/pipeline.go:1849-1872`).
- An unknown run is interrupted and deletes nothing
  (`pkg/pipeline/pipeline.go:1787-1789`, `:476-501`).
- A competing run deletes nothing (`pkg/pipeline/pipeline.go:495`).
- A failed run's cleanup first HEADs every final-manifest key
  (`pkg/pipeline/pipeline.go:2879`; `pkg/pipeline/one_run.go:123-153`).
- Remaining:
  - a final manifest that lands between that HEAD and the deletes (#3155;
    pending #3112);
  - `cargoship delete` of an interrupted upload waits 5 minutes after its partial
    manifest was saved (`cmd/cargoship/cmd/delete.go:3400`), or 15 minutes with no
    write for one that saved none (`:3733`). A write storage accepts later than
    that is not excluded (A-U-02).
- A resume's sweep, which runs once the resume's manifest is published, has no
  quiet period for data objects. It deletes a data object no manifest names only
  when S3 dates it before the resume started (`pkg/pipeline/resume_sweep.go:102-109`;
  `sweepCutoff`, `:417-422`). Its 15-minute quiet period applies only to
  aborting multipart uploads (`:29`, `:110-112`). So the sweep doesn't delete an
  object that a stopped run's PUT stores after the resume started. Such an
  object is kept and named by no manifest. No quiet period excludes the late
  PUT itself (A-U-02); CS-08 covers one that lands at a key the resume wrote.
  The argument also rests on one final-manifest name per upload (P1, G-07): the
  resume's create-only write then settles the stopped run's manifest write,
  which can't land at that key afterwards.
- Tested (emulator): `TestUpload_ManifestWriteAnsweredWithAServerErrorThenRefusedIsUnconfirmed`
  and `TestUpload_ManifestWriteRefusedAtEachAttemptIsCleanedUp`
  (`pkg/pipeline/unanswered_manifest_3136_integration_test.go:155`, `:194`);
  `TestCleanup_DeletesNothingWhenTheFinalManifestCantBeChecked`
  (`pkg/pipeline/one_run_per_upload_3137_integration_test.go:283`).

**Pending:** #3112.

Maintainer sign-off: ☑ (2026-12-31)

### CS-08/INV-NONDESTRUCT — Retries and resumes preserve retained versions

Also serves: Failure atomicity.

**Statement.** Retries, checkpoints (partial manifests, local state) and resumes
change no retained version's `D(v)` or `Ref(v)`. A resume reuses a stored object
for a path only when:
- the source file is evidenced unchanged since its bytes were stored, and
- the stored object is evidenced to be the one recorded.

**Assumptions.** A-S3-06, A-S3-07, A-S3-09, A-W-10, A-OS-07, A-CRY-01, A-U-01, A-U-02.

**Outcome classes.** Publication, as CS-06.

**Current state: partly met.**
- A partial manifest is written only at its own key
  (`pkg/pipeline/pipeline.go:2302`), never at a final one.
- One run per upload per user state directory (`pkg/pipeline/one_run.go:36-47`;
  `pkg/resume/state.go:33-38`). Two HOMEs on one host, or two hosts, aren't
  excluded (P6).
- A PUT of a stopped run that lands late, at a chunk key the resume also stored
  (keys are `shard-<n>/chunk-<m>`, `pkg/pipeline/archiver.go:997-1012`), replaces
  the resume's object. When the late object's bytes differ from the resume's,
  the resume's manifest then records a digest the object doesn't match, and
  `verify --deep` or a restore with verification on detects it (CS-11). A plain
  `verify` doesn't, because it doesn't download the stored objects or recompute
  their checksums (`cmd/cargoship/cmd/verify.go:434`). Nothing prevents the
  replacement (A-U-01, A-U-02).
- A-S3-07: on a bucket with versioning on (G-12), a key that a resume deletes or
  overwrites keeps its old bytes as a noncurrent version. Listings, and so a
  resume's evidence, see only current versions.
- Source evidence:
  - a resume re-reads each stored file that has a checksum, by SHA-256
    (`pkg/pipeline/resume_recheck.go:25-67`);
  - one stored without a checksum is judged by size and time.
- Stored-object evidence:
  - a chunk by key and size from a listing (`pkg/pipeline/resume_skip.go:205-229`),
    with no digest or ETag;
  - a direct file by its recorded ETag (`:517-536`), or by size when none is
    recorded (#3170 makes it required).
- An incremental upload reuses a file whose MD5 matches (#3141).
- A resume with no saved progress starts over under the same ID
  (`pkg/pipeline/resume_open.go:173`). The part of #3137 that gives it a new ID is
  deferred (#3155).
- Tested (unit): `TestRecheckStored_AChangeAsItIsReadIsStoredAgain_2369`
  (`pkg/pipeline/resume_recheck_round2_2369_test.go:97`),
  `TestDirectFileStored_AnObjectStoredOverAtItsSize`
  (`pkg/pipeline/resume_stored_over_2700_test.go:22`). Tested (emulator):
  `TestResume_ALosingRunsCleanupKeepsTheWinnersChunks`
  (`pkg/pipeline/one_run_per_upload_3137_integration_test.go:168`).

**Pending:** #3112, #3141, #3170.

Maintainer sign-off: ☑ (2026-12-31)

### CS-09/INV-NAMES — The effective view of a chain

Also serves: Retention integrity.

**Statement.** `D(v)` is, for each path, decided by the newest version in
`chain(v)` that mentions the path:
- a stored entry gives its bytes;
- a tombstone (a recorded deletion) removes the path;
- a version that doesn't mention the path inherits it.

A full version's view depends on no earlier version. A compaction replaces a
chain's head by a self-contained manifest with the same `D(v)`.

**Assumptions.** A-R-04, A-W-07, A-T-04.

**Outcome classes.** None of its own; a chain that can't be resolved is refused (R-06).

**Current state: partly met.**
- Resolution: `pkg/manifest/effective.go:129-176`. Merge: newest wins, with
  tombstones (`:373-375`, `:441`).
- Legacy rules outside P5:
  - an ancestor with no dataset ID is followed (`:125-128`);
  - the nil `TrackDeletes` branches remain (#3170).
- A compaction rewrites a kept manifest in place, conditionally and after a backup
  (`cmd/cargoship/cmd/dataset.go:1545-1552`, `:2762`). Immutable manifests are
  #3112's.
- A fleet full version without `track_deletes` drops files deleted locally
  (#1757, #1765).
- Tested (unit): `TestResolveEffective_*` (`pkg/manifest/effective_test.go:27-197`).

**Pending:** #3170, #1757, #1765, #3112.

Maintainer sign-off: ☑ (2026-12-31)

### CS-10/INV-RETAIN — Destructive operations keep every retained version's closure

Also serves: Non-destructiveness.

**Statement.** Every set of objects that prune, delete, balance, a failed run's
cleanup or a run's post-publication cleanup deletes is disjoint from:
- `Ref(v)` of every `v` in `V`;
- the dependencies of every manifest whose publication is unknown;
- every pinned backup.

A prune or a balance leaves `D(v)` unchanged for every retained `v`.

**Assumptions.** A-S3-01, A-S3-07, A-S3-09, A-D-01, A-D-02, A-D-03, A-D-04, A-W-07, A-U-01, A-U-02, A-U-05.

**Outcome classes.** Publication, for the manifests these operations rewrite.

**Current state: partly met; not met under concurrency.**
- At plan time: a prune deletes only keys no kept view references
  (`pkg/manifest/prune.go:546-560`), and a delete refuses a version others depend
  on (`cmd/cargoship/cmd/delete.go:3132-3163`).
- After publication, a run deletes only what its manifest doesn't name
  (`pkg/pipeline/pipeline.go:1543-1555`). A resume's sweep deletes such a data
  object only when S3 dates it before the resume started
  (`pkg/pipeline/resume_sweep.go:102-109`, `:417-422`). No quiet period applies
  to data objects. A run of the same upload with another state directory that is
  still writing has the objects it stored before the cutoff deleted (A-U-01).
- A-S3-07: "deleted" here means removed from the bucket. On a bucket with
  versioning on (G-12), every delete leaves a noncurrent version, so a deleted
  object is still stored and billed, and only the current-version view is as
  this claim describes.
- **Concurrency: not met.** A version published during a delete or prune is named
  after the deletes, not prevented (`cmd/cargoship/cmd/removed_needed_3139.go:169-195`).
- A balance deletes vacated chunks without reading back the new ones
  (`pkg/pipeline/rebalance.go:1342-1353`; #3141).
- Tested (emulator): `TestDelete_AVersionPublishedDuringItsDeletesIsNamed`,
  `TestPrune_AVersionPublishedDuringItsDeletesIsNamed`
  (`cmd/cargoship/cmd/removed_needed_3139_integration_test.go:97`, `:658`).
  Tested (unit): `TestPlanKeepLast` (`pkg/manifest/prune_test.go:36`),
  `TestDependentUploads` (`pkg/manifest/effective_test.go:216`).

**Pending:** #3112, #3134, #3141.

Maintainer sign-off: ☑ (2026-12-31)

### CS-11/INV-BYTES — Verification is never overstated

**Statement.** `verify --deep` and restore report a file or object as verified
only when its stored bytes hashed to a SHA-256 the manifest records, for the file
or for a chunk or every frame that covers it. Every other case is unverifiable,
unavailable or mismatch, and none of those passes.

**Assumptions.** A-CRY-01, A-R-05, A-R-10, A-S3-08.

**Outcome classes.** Integrity: verified / unverifiable / unavailable / mismatch.

**Current state: partly met.**
- Pass rules: `pkg/manifest/deep_verify.go:161-163`, `:1871-1873`.
- Being covered by a chunk is reported under its own name
  (`:46-60`, `:1878-1881`).
- An unknown algorithm is unverifiable (`:1352`, `:1450-1453`). Structure-only
  doesn't pass (`:69-75`), nor does an archived object (`:62-66`).
- Gap: `missing` covers every failed fetch (`:1455-1458`, `:2275-2282`), so
  "absent" and "temporarily unavailable" can't be told apart.
- The states aren't machine-readable yet (#3123).
- Tested (unit): `TestDeepVerifyPassed` (`cmd/cargoship/cmd/verify_verdict_test.go:14`),
  `TestDeepVerify_UnknownAlgorithm_Unverifiable` (`pkg/manifest/deep_verify_test.go:141`).

**Pending:** #3123.

Maintainer sign-off: ☑ (2026-12-31)

### CS-12/INV-NONDESTRUCT — A restore writes only where it was asked to, atomically

Also serves: Namespace integrity.

**Statement.** A restore:
- writes only below its destination root;
- makes a file appear at its final name only by a rename, once its bytes are
  complete and verified (CS-11);
- leaves an existing file at a name unchanged when it fails or refuses that file;
- never replaces an existing file under the default policy;
- refuses, before writing anything, entries that would land on one name.

**Assumptions.** A-OS-03, A-OS-04, A-OS-05, A-OS-06, A-R-07, A-R-08, A-R-09.

**Outcome classes.** Integrity, per file; a refusal is reported per file or for the
whole restore.

**Current state: met as stated.**
- Lexical containment (`pkg/manifest/batch_restore.go:620-660`), and `os.Root`
  (`:742-753`).
- A symbolic link in a parent or at the leaf is refused (`:810-840`).
- Temporary file, sync, rename (`:1164-1260`).
- The default policy refuses (`:472-476`); collisions are refused (`:2484-2486`).
- Not claimed:
  - a rename's durability across a crash (the directory isn't synced, A-OS-03);
  - metadata, which is best-effort (D1; pending #3209).
- Tested (unit):
  - `TestBatchRestore_FailedRestoreKeepsExistingFile` and `TestAtomicFile_AbortAndCommit`
    (`pkg/manifest/restore_atomic_test.go:58`, `:105`);
  - `TestBatchRestore_TraversalIsContained` and `TestBatchRestore_SymlinkedParentDirect`
    (`pkg/manifest/batch_restore_test.go:947`, `:1339`);
  - `TestBatchRestore_CaseOnlyCollision` (`pkg/manifest/restore_collision_test.go:75`).

Maintainer sign-off: ☑ (2026-12-31)

### CS-13/INV-COMPAT — Format compatibility

**Statement.**
(a) A reader refuses a manifest that requires a feature it doesn't know, or is of a
newer major format, and never acts on such a manifest.
(b) Before the format freeze (#3112), a command that acts on data, state or config
without the v0.58.0 floor refuses it with exit 1, before its first write, naming
the file or object and the floor, with a way on that works for that kind (#3111,
#3166). It never skips it, reads around it or deletes it on that account. A
command that only passes over it, as `upload` passes over another upload's resume
state, warns of it in the same terms and acts on nothing it holds. What a later
release wrote is refused with the advice to upgrade, and nothing removes or writes
over it.
(c) After the freeze, every archive in the frozen format stays readable by newer
releases. A supported relocation or conversion keeps `D(v)` and the archive's
trust context.

**Assumptions.** A-R-01, A-KMS-02, A-CRY-02, A-U-03.

**Outcome classes.** Refusal: the reader names the file or object and the floor.

**Current state:**
- (a) **partly met; pending #3208.** The checks are at
  `pkg/manifest/manifest.go:1335-1358`, `:1414-1427`, `:1462-1490` and
  `:1546-1559`, but they read the struct `encoding/json` fills
  (`:1337`, `:1343`, `:1346`). That decoder folds case and keeps the last of a
  duplicated key, so `{"required_features":["x"],"REQUIRED_FEATURES":[]}` passes
  `checkRequiredFeatures`, and a version can be hidden the same way (G-13). A
  version whose major number doesn't parse is accepted (`:1552-1553`).
- (b) **not met; pending #3166.** See P5.
- (c) **pending #3112.** No format is frozen yet. Relocation is by
  `--allow-relocated` (`cmd/cargoship/cmd/restore.go:943-947`); there is no
  converter.
- Tested (unit): `TestFromJSON_RequiredFeatures`
  (`pkg/manifest/required_features_1504_test.go:36`).

Maintainer sign-off: ☑ (2026-12-31, with (b) revised)

**Revision (maintainer, 2026-12-31, before sign-off).** (b) said "refused with one
message naming the release that can read it". The refusal #3166 decides states one
fact, that the floor is missing, and each kind adds its own way on: restoring with
the old release and uploading again works for a manifest, not for a heartbeat or a
cache record. (b) didn't cover what a later release wrote. The outcome class named
the release; it names the file or object and the floor.

### CS-14/INV-NONDESTRUCT — No source is destroyed on uncertain evidence

**Statement.** CargoShip deletes a source (`migrate --delete-original`) only when:
- the new version is published, not unknown;
- it covers every source file exactly;
- every covered file's stored bytes are verified against digests taken from the
  source (CS-11).

Any other outcome keeps the source. Objects expire only by an explicit lifecycle
rule the operator installed.

**Assumptions.** A-CRY-01, A-S3-09.

**Outcome classes.** Publication, and integrity per file.

**Current state: not met; pending #3141.**
- `migrate --delete-original` checks that each extracted file is in the new
  manifest with a key and a matching size, and compares no bytes
  (`pkg/migration/verify.go:21-80`; gated at `pkg/migration/migrator.go:242-257`).
- Lifecycle: `cargoship lifecycle`'s compliance template deletes every object
  after 2555 days, and its description says so
  (`pkg/aws/lifecycle/manager.go:151`, `:225-234`).

Maintainer sign-off: ☑ (2026-12-31)

### CS-15/INV-RECOVER — Recovery without the CargoShip executable (added here)

Not in the review; added because #3120's independent-recovery invariant has no
claim of its own.

**Statement.** Every retained version in P can be restored to `D(v)` by a reader
that uses only:
- the documented format (`docs/reference/format/`);
- a standard library (gzip, tar, JSON, SHA-256);
- a zstd decoder;
- for a sealed manifest, KMS `Decrypt` with the documented encryption context.

**Assumptions.** A-T-03, A-U-03, A-KMS-01.

**Outcome classes.** Integrity, as CS-03.

**Current state: partly met.**
- Tested (unit): `TestIndependentReader` (`pkg/manifest/independent_reader_test.go:27`).
- A reader against archives written by released binaries is #3122 (v0.59.0).

**Pending:** #3122, #3208 (A-U-03).

Maintainer sign-off: ☑ (2026-12-31)

## 8. Evidence each claim is to get

Per #3120's comment, each piece of evidence is labelled with its kind. None of it
exists for the model yet.

| Kind | Where | Claims |
|---|---|---|
| Proof against a model | #3133 (format, publish, recovery), #3134 (version graph, destructive operations) | CS-02, CS-03, CS-06, CS-07, CS-08 (#3133); CS-09, CS-10 (#3134) |
| Release-blocking suite | #3120 | every claim |
| Trace conformance of the Go code to the model | #3135 | CS-06, CS-07, CS-08, CS-10 |

## 9. Where the code contradicts the review

The review was of `9bcdf60a5`; these were checked at `238785d31`.

1. **Split files** (review §1, CS-02). The review describes split-file entries as
   part of the format, with tiling obligations. The code refuses file splitting on
   write: the archiver stores each file whole (`pkg/pipeline/pipeline.go:82-90`). So
   no current writer makes a split entry. A reader doesn't refuse one (G-09).
2. **The NotImplemented fallback** (review §4, P0). It was removed by #3138. A 501
   now fails the write (`pkg/manifest/write_once.go:387-389`).
3. **The one-frame comment** (review §4, P1). It was corrected by #3140: a file can
   span frames (`pkg/manifest/types.go:750-751`).
4. **MD5** (review §1: "for DVC interoperability only"). `upload --incremental`
   also skips a file on an MD5 match (`pkg/pipeline/incremental.go:261-279`; #3141).
5. **Same-ID writers** (review §4, P0: "a concurrency risk to test, not a
   demonstrated data-loss exploit"). It was demonstrated (#3137) and fixed for runs
   that share a user state directory (one HOME). It is still open for two HOMEs
   on one host and for two hosts (P6).
6. **Settling a write by absence** (review §2, step 6: "definite refusal/absence
   ⇒ failure"). Since #3136, absence after an attempt that storage didn't refuse is
   unknown, not failure (`pkg/pipeline/pipeline.go:1849-1872`).
7. **Resume evidence** (review §3: "uses stored size/ETag/listing where
   supported"). A chunk is reused by key and size only; only a direct file is
   checked by ETag (`pkg/pipeline/resume_skip.go:205-229`, `:517-536`).
8. **Verifier statuses** (review §1: "differentiates missing, mismatch,
   unverifiable, …"). `missing` covers every failed fetch, not just an absent
   object (`pkg/manifest/deep_verify.go:1455-1458`).
9. **The omission set** (review CS-01: "I = accepted + explicit omissions"). The
   omissions are explicit only in the run's result. The manifest doesn't list them
   (`pkg/pipeline/pipeline.go:1454`).

## 10. What this contract does not claim

- That any of these properties is proven. There is no model yet (section 8).
- That the Go code implements the model. That is #3135's conformance work, and
  it is empirical evidence, not a proof.
- Availability: that storage, KMS or credentials stay up. Availability is a
  separate, conditional property for a later model.
- Protection against an administrator or another principal who deletes or
  overwrites objects (A-S3-09), or against a compromised key.
- Any property of the physical cloud, of the Go runtime, or of zstd, tar or gzip
  beyond what A-T-02 tests.
- That SHA-256 has no collisions. A-CRY-01 is a computational assumption.
- File-system fidelity beyond D1.
- Authentication of a manifest stored in plaintext. A principal with write
  access to the bucket can replace it, and server-side encryption of the object
  (SSE-S3 or SSE-KMS) doesn't authenticate it. Only a sealed, identity-bound
  manifest is authenticated (A-KMS-02, A-CRY-02); for the rest, A-S3-09 is
  assumed.
- Liveness under permanent faults: that an operation finishes while storage,
  KMS or credentials stay unavailable.
- Budget and cost results. Never use them as evidence of archive integrity.
- Multi-region. It is not wired into the CLI (`pkg/multiregion`, experimental).
